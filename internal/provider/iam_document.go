package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// IAM documents are modelled as typed statement blocks rather than opaque
// JSON strings, so invalid structure is caught at plan time and plan diffs
// show the statement that changed. The provider renders the API's JSON
// document internally.

// iamDocumentKind selects the statement target: permission policies grant
// actions on resources; trust policies name the principals that may assume
// a role.
type iamDocumentKind int

const (
	iamPermissionDocument iamDocumentKind = iota
	iamTrustDocument
)

func (k iamDocumentKind) targetField() string {
	if k == iamTrustDocument {
		return "Principal"
	}
	return "Resource"
}

func (k iamDocumentKind) targetAttribute() string {
	if k == iamTrustDocument {
		return "principals"
	}
	return "resources"
}

var (
	iamConditionOperators = []string{"StringEquals", "StringNotEquals", "StringLike", "IpAddress", "DateLessThan", "Bool"}
	iamTrustActions       = []string{"sts:AssumeRole", "sts:AssumeRoleWithWebIdentity", "sts:AssumeInstanceRole"}
	iamConditionKeys      = []string{
		"vapp:accountId", "s3:prefix", "vapp:PrincipalType", "vapp:PrincipalArn", "vapp:SourceIp", "vapp:VmmId",
		"vapp:DeviceTrustTier", "vapp:CurrentTime", "vapp:WebIdentityIssuer", "vapp:WebIdentitySubject",
		"vapp:WebIdentityAudience",
	}
	iamConditionKeyPattern = regexp.MustCompile(`^vapp:(AccountTag|WebIdentityClaim)/[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)
	iamSidPattern          = regexp.MustCompile(`^[A-Za-z0-9]{1,128}$`)
	iamActionPattern       = regexp.MustCompile(`^(\*|[a-z0-9-]+:[A-Za-z0-9*]+)$`)
	iamOIDCProviderPattern = regexp.MustCompile(`^arn:vapp:iam::[0-9]+:oidc-provider/[^*?]+$`)
	iamPinnedSubject       = regexp.MustCompile(`^repo:[^*?:/]+/.+$`)
	iamWebIdentityPinKeys  = []string{
		"vapp:WebIdentitySubject", "vapp:WebIdentityClaim/repository_id", "vapp:WebIdentityClaim/repository_owner_id",
	}
)

type iamConditionModel struct {
	Operator types.String `tfsdk:"operator"`
	Key      types.String `tfsdk:"key"`
	Values   types.Set    `tfsdk:"values"`
}

type iamPolicyStatementModel struct {
	Sid        types.String        `tfsdk:"sid"`
	Effect     types.String        `tfsdk:"effect"`
	Actions    types.Set           `tfsdk:"actions"`
	Resources  types.Set           `tfsdk:"resources"`
	Conditions []iamConditionModel `tfsdk:"condition"`
}

type iamTrustStatementModel struct {
	Sid        types.String        `tfsdk:"sid"`
	Effect     types.String        `tfsdk:"effect"`
	Actions    types.Set           `tfsdk:"actions"`
	Principals types.Set           `tfsdk:"principals"`
	Conditions []iamConditionModel `tfsdk:"condition"`
}

// iamStatement is the engine-neutral form used for rendering, parsing and
// validation. Values may be unknown during planning; validation skips them.
type iamStatement struct {
	Sid        string
	Effect     string
	Actions    []string
	Targets    []string
	Conditions []iamCondition
	unknown    bool
}

type iamCondition struct {
	Operator string
	Key      string
	Values   []string
	unknown  bool
}

func iamStatementBlock(kind iamDocumentKind, description string, extra []planmodifier.List) schema.ListNestedBlock {
	targetDescription := "Resource ARNs or ARN patterns the statement applies to."
	actionValidators := []validator.String{stringvalidator.RegexMatches(iamActionPattern, "must be `service:Action`, a wildcard pattern, or `*`")}
	if kind == iamTrustDocument {
		targetDescription = "Principal ARNs allowed to assume the role (for example an `oidc-provider` ARN)."
		actionValidators = []validator.String{stringvalidator.OneOf(iamTrustActions...)}
	}
	return schema.ListNestedBlock{
		MarkdownDescription: description,
		Validators:          []validator.List{listvalidator.IsRequired(), listvalidator.SizeAtLeast(1)},
		PlanModifiers:       extra,
		NestedObject: schema.NestedBlockObject{
			Attributes: map[string]schema.Attribute{
				"sid": schema.StringAttribute{
					Optional:            true,
					MarkdownDescription: "Statement identifier, 1-128 alphanumeric characters, unique within the document.",
					Validators:          []validator.String{stringvalidator.RegexMatches(iamSidPattern, "must be 1-128 alphanumeric characters")},
				},
				"effect": schema.StringAttribute{
					Optional: true, Computed: true, Default: stringdefault.StaticString("Allow"),
					MarkdownDescription: "`Allow` (default) or `Deny`. An explicit deny overrides every allow.",
					Validators:          []validator.String{stringvalidator.OneOf("Allow", "Deny")},
				},
				"actions": schema.SetAttribute{
					Required: true, ElementType: types.StringType,
					MarkdownDescription: "Actions the statement covers.",
					Validators:          []validator.Set{setvalidator.SizeAtLeast(1), setvalidator.ValueStringsAre(actionValidators...)},
				},
				kind.targetAttribute(): schema.SetAttribute{
					Required: true, ElementType: types.StringType,
					MarkdownDescription: targetDescription,
					Validators:          []validator.Set{setvalidator.SizeAtLeast(1), setvalidator.ValueStringsAre(stringvalidator.LengthAtLeast(1))},
				},
			},
			Blocks: map[string]schema.Block{
				"condition": schema.SetNestedBlock{
					MarkdownDescription: "Condition that must hold for the statement to apply. All conditions must match.",
					NestedObject: schema.NestedBlockObject{
						Attributes: map[string]schema.Attribute{
							"operator": schema.StringAttribute{
								Required:            true,
								MarkdownDescription: "One of `" + strings.Join(iamConditionOperators, "`, `") + "`.",
								Validators:          []validator.String{stringvalidator.OneOf(iamConditionOperators...)},
							},
							"key": schema.StringAttribute{
								Required: true,
								MarkdownDescription: "Condition key, for example `vapp:accountId`, `vapp:WebIdentitySubject` or " +
									"`vapp:WebIdentityClaim/repository_id`.",
							},
							"values": schema.SetAttribute{
								Required: true, ElementType: types.StringType,
								MarkdownDescription: "Accepted values. Use `\"true\"` / `\"false\"` with the `Bool` operator.",
								Validators:          []validator.Set{setvalidator.SizeAtLeast(1)},
							},
						},
					},
				},
			},
		},
	}
}

func setStrings(ctx context.Context, value types.Set, diagnostics *diag.Diagnostics) ([]string, bool) {
	if value.IsNull() || value.IsUnknown() {
		return nil, value.IsUnknown()
	}
	// Check elements before converting: a known set may still contain unknown
	// elements (e.g. an ARN interpolated from a variable during validate or
	// plan), and converting those into Go strings is an error.
	for _, element := range value.Elements() {
		if element.IsUnknown() {
			return nil, true
		}
	}
	var out []string
	diagnostics.Append(value.ElementsAs(ctx, &out, false)...)
	sort.Strings(out)
	return out, false
}

func conditionsFromModel(ctx context.Context, models []iamConditionModel, diagnostics *diag.Diagnostics) []iamCondition {
	conditions := make([]iamCondition, 0, len(models))
	for _, model := range models {
		values, unknown := setStrings(ctx, model.Values, diagnostics)
		conditions = append(conditions, iamCondition{
			Operator: model.Operator.ValueString(), Key: model.Key.ValueString(), Values: values,
			unknown: unknown || model.Operator.IsUnknown() || model.Key.IsUnknown(),
		})
	}
	return conditions
}

func policyStatementsFromModel(ctx context.Context, models []iamPolicyStatementModel, diagnostics *diag.Diagnostics) []iamStatement {
	statements := make([]iamStatement, 0, len(models))
	for _, model := range models {
		actions, actionsUnknown := setStrings(ctx, model.Actions, diagnostics)
		targets, targetsUnknown := setStrings(ctx, model.Resources, diagnostics)
		statements = append(statements, iamStatement{
			Sid: model.Sid.ValueString(), Effect: effectOrDefault(model.Effect), Actions: actions, Targets: targets,
			Conditions: conditionsFromModel(ctx, model.Conditions, diagnostics),
			unknown:    actionsUnknown || targetsUnknown || model.Sid.IsUnknown(),
		})
	}
	return statements
}

func trustStatementsFromModel(ctx context.Context, models []iamTrustStatementModel, diagnostics *diag.Diagnostics) []iamStatement {
	statements := make([]iamStatement, 0, len(models))
	for _, model := range models {
		actions, actionsUnknown := setStrings(ctx, model.Actions, diagnostics)
		targets, targetsUnknown := setStrings(ctx, model.Principals, diagnostics)
		statements = append(statements, iamStatement{
			Sid: model.Sid.ValueString(), Effect: effectOrDefault(model.Effect), Actions: actions, Targets: targets,
			Conditions: conditionsFromModel(ctx, model.Conditions, diagnostics),
			unknown:    actionsUnknown || targetsUnknown || model.Sid.IsUnknown(),
		})
	}
	return statements
}

func effectOrDefault(value types.String) string {
	if value.IsNull() || value.IsUnknown() || value.ValueString() == "" {
		return "Allow"
	}
	return value.ValueString()
}

func conditionModels(ctx context.Context, conditions []iamCondition, diagnostics *diag.Diagnostics) []iamConditionModel {
	if len(conditions) == 0 {
		return nil
	}
	models := make([]iamConditionModel, 0, len(conditions))
	for _, condition := range conditions {
		models = append(models, iamConditionModel{
			Operator: types.StringValue(condition.Operator),
			Key:      types.StringValue(condition.Key),
			Values:   stringSet(ctx, condition.Values, diagnostics),
		})
	}
	return models
}

func optionalSid(sid string) types.String {
	if sid == "" {
		return types.StringNull()
	}
	return types.StringValue(sid)
}

func policyStatementModels(ctx context.Context, statements []iamStatement, diagnostics *diag.Diagnostics) []iamPolicyStatementModel {
	models := make([]iamPolicyStatementModel, 0, len(statements))
	for _, statement := range statements {
		models = append(models, iamPolicyStatementModel{
			Sid: optionalSid(statement.Sid), Effect: types.StringValue(statement.Effect),
			Actions:    stringSet(ctx, statement.Actions, diagnostics),
			Resources:  stringSet(ctx, statement.Targets, diagnostics),
			Conditions: conditionModels(ctx, statement.Conditions, diagnostics),
		})
	}
	return models
}

func trustStatementModels(ctx context.Context, statements []iamStatement, diagnostics *diag.Diagnostics) []iamTrustStatementModel {
	models := make([]iamTrustStatementModel, 0, len(statements))
	for _, statement := range statements {
		models = append(models, iamTrustStatementModel{
			Sid: optionalSid(statement.Sid), Effect: types.StringValue(statement.Effect),
			Actions:    stringSet(ctx, statement.Actions, diagnostics),
			Principals: stringSet(ctx, statement.Targets, diagnostics),
			Conditions: conditionModels(ctx, statement.Conditions, diagnostics),
		})
	}
	return models
}

// renderIAMDocument produces the API JSON document. Lists are sorted so the
// rendering is deterministic; Bool condition values become JSON booleans.
func renderIAMDocument(kind iamDocumentKind, statements []iamStatement) (string, error) {
	rendered := make([]map[string]any, 0, len(statements))
	for index, statement := range statements {
		if statement.unknown {
			return "", fmt.Errorf("statement %d contains values that are not known yet", index)
		}
		entry := map[string]any{
			"Effect":           statement.Effect,
			"Action":           sortedCopy(statement.Actions),
			kind.targetField(): sortedCopy(statement.Targets),
		}
		if statement.Sid != "" {
			entry["Sid"] = statement.Sid
		}
		if len(statement.Conditions) > 0 {
			block := map[string]map[string]any{}
			for _, condition := range statement.Conditions {
				if condition.unknown {
					return "", fmt.Errorf("statement %d has a condition that is not known yet", index)
				}
				if block[condition.Operator] == nil {
					block[condition.Operator] = map[string]any{}
				}
				if condition.Operator == "Bool" {
					values := make([]bool, 0, len(condition.Values))
					for _, value := range sortedCopy(condition.Values) {
						values = append(values, value == "true")
					}
					block[condition.Operator][condition.Key] = values
				} else {
					block[condition.Operator][condition.Key] = sortedCopy(condition.Values)
				}
			}
			entry["Condition"] = block
		}
		rendered = append(rendered, entry)
	}
	encoded, err := json.Marshal(map[string]any{"Version": iamPolicyVersion, "Statement": rendered})
	return string(encoded), err
}

// parseIAMDocument converts an API document back into statements, accepting
// both the scalar and array JSON forms the API stores.
func parseIAMDocument(kind iamDocumentKind, document string) ([]iamStatement, error) {
	var raw struct {
		Version   string           `json:"Version"`
		Statement []map[string]any `json:"Statement"`
	}
	if err := json.Unmarshal([]byte(document), &raw); err != nil {
		return nil, fmt.Errorf("decode IAM document: %w", err)
	}
	if len(raw.Statement) == 0 {
		return nil, errors.New("IAM document has no statements")
	}
	statements := make([]iamStatement, 0, len(raw.Statement))
	for index, entry := range raw.Statement {
		for field := range entry {
			switch field {
			case "Sid", "Effect", "Action", "Condition", kind.targetField():
			default:
				return nil, fmt.Errorf("statement %d uses %s, which this resource cannot represent", index, field)
			}
		}
		statement := iamStatement{Effect: "Allow"}
		if sid, ok := entry["Sid"].(string); ok {
			statement.Sid = sid
		}
		if effect, ok := entry["Effect"].(string); ok && effect != "" {
			statement.Effect = effect
		}
		var err error
		if statement.Actions, err = jsonStringList(entry["Action"]); err != nil {
			return nil, fmt.Errorf("statement %d Action: %w", index, err)
		}
		if statement.Targets, err = jsonStringList(entry[kind.targetField()]); err != nil {
			return nil, fmt.Errorf("statement %d %s: %w", index, kind.targetField(), err)
		}
		if rawCondition, ok := entry["Condition"]; ok {
			operators, ok := rawCondition.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("statement %d Condition must be an object", index)
			}
			for operator, rawKeys := range operators {
				keys, ok := rawKeys.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("statement %d Condition.%s must be an object", index, operator)
				}
				for key, rawValues := range keys {
					values, err := jsonScalarList(rawValues)
					if err != nil {
						return nil, fmt.Errorf("statement %d Condition.%s.%s: %w", index, operator, key, err)
					}
					statement.Conditions = append(statement.Conditions, iamCondition{Operator: operator, Key: key, Values: values})
				}
			}
			sort.Slice(statement.Conditions, func(i, j int) bool {
				if statement.Conditions[i].Operator == statement.Conditions[j].Operator {
					return statement.Conditions[i].Key < statement.Conditions[j].Key
				}
				return statement.Conditions[i].Operator < statement.Conditions[j].Operator
			})
		}
		statements = append(statements, statement)
	}
	return statements, nil
}

func jsonStringList(value any) ([]string, error) {
	switch typed := value.(type) {
	case string:
		return []string{typed}, nil
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			text, ok := item.(string)
			if !ok {
				return nil, errors.New("must contain only strings")
			}
			out = append(out, text)
		}
		sort.Strings(out)
		return out, nil
	default:
		return nil, errors.New("must be a string or string array")
	}
}

func jsonScalarList(value any) ([]string, error) {
	items, ok := value.([]any)
	if !ok {
		items = []any{value}
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		switch typed := item.(type) {
		case string:
			out = append(out, typed)
		case bool:
			out = append(out, fmt.Sprintf("%t", typed))
		default:
			return nil, errors.New("values must be strings or booleans")
		}
	}
	sort.Strings(out)
	return out, nil
}

func sortedCopy(values []string) []string {
	out := append([]string{}, values...)
	sort.Strings(out)
	return out
}

// validateIAMStatements mirrors the API's document rules that the schema
// cannot express. Unknown values are skipped until apply.
func validateIAMStatements(kind iamDocumentKind, block string, statements []iamStatement, diagnostics *diag.Diagnostics) {
	sids := map[string]bool{}
	for index, statement := range statements {
		at := path.Root(block).AtListIndex(index)
		if statement.Sid != "" {
			if sids[statement.Sid] {
				diagnostics.AddAttributeError(at.AtName("sid"), "Duplicate statement sid", "Statement sid values must be unique within the document.")
			}
			sids[statement.Sid] = true
		}
		seen := map[string]bool{}
		for _, condition := range statement.Conditions {
			if condition.unknown {
				continue
			}
			pair := condition.Operator + " " + condition.Key
			if seen[pair] {
				diagnostics.AddAttributeError(at.AtName("condition"), "Duplicate condition",
					fmt.Sprintf("Combine the values of %s %s into one condition block.", condition.Operator, condition.Key))
			}
			seen[pair] = true
			if !validConditionKey(condition.Key) {
				diagnostics.AddAttributeError(at.AtName("condition"), "Unsupported condition key",
					fmt.Sprintf("%q is not a supported VAppCloud condition key.", condition.Key))
			}
			if condition.Operator == "Bool" {
				for _, value := range condition.Values {
					if value != "true" && value != "false" {
						diagnostics.AddAttributeError(at.AtName("condition"), "Invalid Bool condition value",
							fmt.Sprintf("%s values must be \"true\" or \"false\", got %q.", condition.Key, value))
					}
				}
			}
		}
		if kind == iamTrustDocument && !statement.unknown && statement.Effect == "Allow" &&
			containsString(statement.Actions, "sts:AssumeRoleWithWebIdentity") {
			validateWebIdentityTrust(statement, at, diagnostics)
		}
	}
}

// validateWebIdentityTrust applies the API's guardrail at plan time: the
// web-identity audience is shared by every customer, so an Allow must name
// an exact OIDC provider and pin the workload.
func validateWebIdentityTrust(statement iamStatement, at path.Path, diagnostics *diag.Diagnostics) {
	for _, principal := range statement.Targets {
		if !iamOIDCProviderPattern.MatchString(principal) {
			diagnostics.AddAttributeError(at.AtName("principals"), "Web identity trust needs an exact OIDC provider",
				fmt.Sprintf("%q must be an exact arn:vapp:iam::<org>:oidc-provider/<issuer> ARN without wildcards.", principal))
		}
	}
	pinned := false
	for _, condition := range statement.Conditions {
		if condition.unknown {
			return
		}
		switch {
		case condition.Operator == "StringEquals" && containsString(iamWebIdentityPinKeys, condition.Key):
			if allLiteral(condition.Values) {
				pinned = true
			}
		case condition.Operator == "StringLike" && condition.Key == "vapp:WebIdentitySubject":
			ok := len(condition.Values) > 0
			for _, value := range condition.Values {
				ok = ok && iamPinnedSubject.MatchString(value)
			}
			pinned = pinned || ok
		}
	}
	if !pinned {
		diagnostics.AddAttributeError(at.AtName("condition"), "Web identity trust must pin the workload",
			"Add a StringEquals condition on vapp:WebIdentityClaim/repository_id, "+
				"vapp:WebIdentityClaim/repository_owner_id or vapp:WebIdentitySubject, or a StringLike condition "+
				"on vapp:WebIdentitySubject with a fixed owner (repo:<owner>/...). The audience alone matches "+
				"workflows from every GitHub account.")
	}
}

func validConditionKey(key string) bool {
	return containsString(iamConditionKeys, key) || iamConditionKeyPattern.MatchString(key)
}

func allLiteral(values []string) bool {
	if len(values) == 0 {
		return false
	}
	for _, value := range values {
		if strings.TrimSpace(value) == "" || strings.ContainsAny(value, "*?") {
			return false
		}
	}
	return true
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
