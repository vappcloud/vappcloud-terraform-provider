package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// redisPollInterval is a variable so tests do not wait for real time.
var redisPollInterval = 5 * time.Second

type redisResource struct{ resourceBase }

type redisResourceModel struct {
	ID              types.String      `tfsdk:"id"`
	AccountID       types.String      `tfsdk:"account_id"`
	Name            types.String      `tfsdk:"name"`
	Profile         types.String      `tfsdk:"profile"`
	EvictionPolicy  types.String      `tfsdk:"eviction_policy"`
	NodePoolID      types.String      `tfsdk:"node_pool_id"`
	PasswordVersion types.Int64       `tfsdk:"password_version"`
	EngineVersion   types.String      `tfsdk:"engine_version"`
	Status          types.String      `tfsdk:"status"`
	Host            types.String      `tfsdk:"host"`
	Port            types.Int64       `tfsdk:"port"`
	Username        types.String      `tfsdk:"username"`
	Password        types.String      `tfsdk:"password"`
	CACertificate   types.String      `tfsdk:"ca_certificate"`
	CreatedAt       types.String      `tfsdk:"created_at"`
	Timeouts        operationTimeouts `tfsdk:"timeouts"`
}

func NewRedisResource() resource.Resource { return &redisResource{} }

func (r *redisResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_redis"
}

func (r *redisResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A managed Redis-compatible cache (Valkey engine) on a node pool (`vappcloud_node_pool`). " +
			"Clients connect over TLS from the account's private network. A cache holds no durable data: replacing it " +
			"starts an empty one.",
		Attributes: map[string]schema.Attribute{
			"id":         computedID(),
			"account_id": immutableString("Owning account ID. Changing it replaces the cache."),
			"name": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Cache name. Changing it replaces the cache.",
				Validators: []validator.String{stringvalidator.RegexMatches(regexp.MustCompile(`^[a-z][a-z0-9-]{2,39}$`),
					"use 3-40 lowercase letters, numbers or hyphens, starting with a letter")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"profile": immutableString("Size from the platform catalog, such as `cache-small` (1 vCPU, 512 MiB), " +
				"`cache-medium` (1 vCPU, 1 GiB) or `cache-large` (2 vCPU, 4 GiB). Changing it replaces the cache."),
			"eviction_policy": schema.StringAttribute{
				Optional: true, Computed: true,
				MarkdownDescription: "What happens when the cache is full, such as `allkeys-lru` or `noeviction`. " +
					"Unset uses the platform's recommended policy. Changing it replaces the cache.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(), stringplanmodifier.RequiresReplaceIfConfigured(),
				},
			},
			"node_pool_id": immutableString("ID of the node pool that runs the cache. Changing it replaces the cache."),
			"password_version": schema.Int64Attribute{
				Optional: true,
				MarkdownDescription: "Change this number to get a new generated password. The cache restarts and the " +
					"old password stops working.",
				Validators: []validator.Int64{int64validator.AtLeast(1)},
			},
			"engine_version": computedString("Engine version the cache runs."),
			"status":         computedString("Cache status, such as `ready` or `unavailable`."),
			"host":           immutableComputedString("Private DNS name to connect to; also the TLS server name."),
			"port": schema.Int64Attribute{
				Computed: true, MarkdownDescription: "TLS port.",
				PlanModifiers: []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
			},
			"username": immutableComputedString("User name to connect with."),
			"password": schema.StringAttribute{
				Computed: true, Sensitive: true,
				MarkdownDescription: "Generated password. The platform shows each password once, so the provider reads it " +
					"when it is created or changed and keeps it in the state; protect the state accordingly. Null after " +
					"import: set or change `password_version` to get a new one. Reading it needs `redis:RevealPassword`.",
			},
			"ca_certificate": immutableComputedString("PEM certificate of the account's private CA. Clients must trust it."),
			"created_at":     immutableComputedString("Creation timestamp in RFC3339 format."),
			"timeouts":       timeoutAttributes(ctx, operationTimeout),
		},
	}
}

func (r *redisResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

// ModifyPlan keeps the password known unless this plan changes it.
func (r *redisResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || req.State.Raw.IsNull() || len(resp.RequiresReplace) > 0 {
		return
	}
	var plan, state redisResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if !resp.Diagnostics.HasError() && !rotatesRedisPassword(plan, state) {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("password"), state.Password)...)
	}
}

// rotatesRedisPassword: removing password_version changes nothing.
func rotatesRedisPassword(plan, state redisResourceModel) bool {
	return !plan.PasswordVersion.IsNull() && !plan.PasswordVersion.Equal(state.PasswordVersion)
}

func redisPath(id, action, accountID string) string {
	return "/v1/redis/" + client.Escape(id) + action + "?" + url.Values{"account_id": {accountID}}.Encode()
}

// waitRedis polls the cache until the operation ends. The cache is the only
// place its operations can be read.
func (r *redisResource) waitRedis(ctx context.Context, accountID, id, operationID string, timeout time.Duration) (client.Redis, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var last client.Redis
	for {
		var current client.Redis
		if err := r.client.Do(ctx, http.MethodGet, redisPath(id, "", accountID), nil, &current, ""); err != nil {
			if ctx.Err() == nil || last.ID == "" {
				return last, err
			}
		} else {
			last = current
		}
		for _, operation := range last.Operations {
			if operation.ID != operationID {
				continue
			}
			switch operation.State {
			case "succeeded":
				return last, nil
			case "failed", "cancelled":
				return last, fmt.Errorf("%s %s: %s %s", operation.Kind, operation.State, operation.ErrorCode, operation.ErrorMessage)
			}
		}
		select {
		case <-ctx.Done():
			reason := last.PoolMessage
			if reason == "" {
				reason = last.StatusReason
			}
			return last, fmt.Errorf("the cache did not finish within %s (status %q): %s", timeout, last.Status, reason)
		case <-time.After(redisPollInterval):
		}
	}
}

// readSecrets fetches the one-time password and the CA certificate. The cache
// already exists, so a refusal is a warning and leaves the value null.
func (r *redisResource) readSecrets(ctx context.Context, accountID, id string, state *redisResourceModel, diagnostics *diag.Diagnostics) {
	state.Password = types.StringNull()
	key := createMutationKey(diagnostics, "vappcloud_redis.reveal")
	var secret client.RedisPassword
	payload := map[string]any{"account_id": accountID}
	if err := r.client.Do(ctx, http.MethodPost, "/v1/redis/"+client.Escape(id)+"/credentials/reveal", payload, &secret, key); err != nil {
		diagnostics.AddWarning("The cache password could not be read",
			err.Error()+"\n\nThe cache is ready, but password is null. Change password_version to get a new password.")
	} else {
		state.Password = types.StringValue(secret.Password)
	}
}

func (r *redisResource) readCACertificate(ctx context.Context, accountID, id string, state *redisResourceModel, diagnostics *diag.Diagnostics) {
	var ca client.RedisCACertificate
	if err := r.client.Do(ctx, http.MethodGet, redisPath(id, "/tls/ca", accountID), nil, &ca, ""); err != nil {
		diagnostics.AddError("Unable to read the cache CA certificate", err.Error())
		return
	}
	state.CACertificate = types.StringValue(ca.PEM)
}

func (r *redisResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan redisResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	timeout := createTimeout(ctx, plan.Timeouts, operationTimeout, &resp.Diagnostics)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_redis.create")
	if resp.Diagnostics.HasError() {
		return
	}
	account := plan.AccountID.ValueString()
	payload := map[string]any{
		"account_id":      account,
		"name":            plan.Name.ValueString(),
		"profile":         plan.Profile.ValueString(),
		"eviction_policy": plan.EvictionPolicy.ValueString(),
		"node_pool_id":    plan.NodePoolID.ValueString(),
	}
	var created client.RedisMutation
	if err := r.client.Do(ctx, http.MethodPost, "/v1/redis", payload, &created, key); err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "create Redis", err)
		return
	}
	id := created.Resource.ID
	if id == "" {
		resp.Diagnostics.AddError("Unable to create VAppCloud resource", "The API accepted the cache but returned no ID.")
		return
	}
	// Saved now, so a failed or interrupted create stays in state as tainted.
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), account)...)
	setResourceIdentity(ctx, resp.Identity, id, account, &resp.Diagnostics)
	current, err := r.waitRedis(ctx, account, id, created.OperationID, timeout)
	if err != nil {
		resp.Diagnostics.AddError("The Redis cache was not created", err.Error())
		return
	}
	redisToState(current, &plan)
	r.readCACertificate(ctx, account, id, &plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	r.readSecrets(ctx, account, id, &plan, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *redisResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state redisResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	account, id := state.AccountID.ValueString(), state.ID.ValueString()
	setResourceIdentity(ctx, resp.Identity, id, account, &resp.Diagnostics)
	var current client.Redis
	if !readResource(ctx, r.client, redisPath(id, "", account), &current, &resp.State, &resp.Diagnostics) {
		return
	}
	redisToState(current, &state)
	if state.CACertificate.IsNull() && current.Connection != nil {
		r.readCACertificate(ctx, account, id, &state, &resp.Diagnostics)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	setResourceIdentity(ctx, resp.Identity, id, account, &resp.Diagnostics)
}

// Update only ever changes the password; everything else replaces the cache.
func (r *redisResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state redisResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	timeout := updateTimeout(ctx, plan.Timeouts, operationTimeout, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	account, id := state.AccountID.ValueString(), state.ID.ValueString()
	plan.CACertificate = state.CACertificate
	setResourceIdentity(ctx, resp.Identity, id, account, &resp.Diagnostics)
	if !rotatesRedisPassword(plan, state) {
		var current client.Redis
		if err := r.client.Do(ctx, http.MethodGet, redisPath(id, "", account), nil, &current, ""); err != nil {
			resp.Diagnostics.AddError("Unable to read VAppCloud resource", err.Error())
			return
		}
		redisToState(current, &plan)
		plan.Password = state.Password
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		return
	}
	key := createMutationKey(&resp.Diagnostics, "vappcloud_redis.rotate")
	if resp.Diagnostics.HasError() {
		return
	}
	var rotated client.RedisMutation
	if err := r.client.Do(ctx, http.MethodPost, "/v1/redis/"+client.Escape(id)+"/credentials/rotate",
		map[string]any{"account_id": account}, &rotated, key); err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "change password of Redis", err)
		return
	}
	current, err := r.waitRedis(ctx, account, id, rotated.OperationID, timeout)
	if err != nil {
		resp.Diagnostics.AddError("The Redis password was not changed", err.Error())
		return
	}
	redisToState(current, &plan)
	r.readSecrets(ctx, account, id, &plan, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *redisResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state redisResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	timeout := deleteTimeout(ctx, state.Timeouts, operationTimeout, &resp.Diagnostics)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_redis.delete")
	if resp.Diagnostics.HasError() {
		return
	}
	account, id := state.AccountID.ValueString(), state.ID.ValueString()
	var deleted client.RedisMutation
	err := r.client.Do(ctx, http.MethodDelete, redisPath(id, "", account), nil, &deleted, key)
	if client.IsNotFound(err) {
		return
	}
	if err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "delete Redis", err)
		return
	}
	if _, err := r.waitRedis(ctx, account, id, deleted.OperationID, timeout); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("The Redis cache was not deleted", err.Error())
	}
}

func (r *redisResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID == "" {
		importCompositeIdentity(ctx, req, resp)
		return
	}
	accountID, id, ok := compositeImportID(req.ID, "Redis", &resp.Diagnostics)
	if !ok {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
	setResourceIdentity(ctx, resp.Identity, id, accountID, &resp.Diagnostics)
}

func redisToState(item client.Redis, state *redisResourceModel) {
	state.ID = types.StringValue(item.ID)
	state.Name = types.StringValue(item.Name)
	state.Profile = types.StringValue(item.Profile)
	state.EvictionPolicy = types.StringValue(item.EvictionPolicy)
	state.NodePoolID = types.StringValue(item.NodePoolID)
	state.EngineVersion = types.StringValue(item.Engine.Version)
	state.Status = types.StringValue(item.Status)
	state.CreatedAt = types.StringValue(item.CreatedAt)
	state.Host, state.Port, state.Username = types.StringNull(), types.Int64Null(), types.StringNull()
	if item.Connection != nil {
		state.Host = types.StringValue(item.Connection.Host)
		state.Port = types.Int64Value(item.Connection.Port)
		state.Username = types.StringValue(item.Connection.Username)
	}
}

var (
	_ resource.Resource                = &redisResource{}
	_ resource.ResourceWithConfigure   = &redisResource{}
	_ resource.ResourceWithIdentity    = &redisResource{}
	_ resource.ResourceWithImportState = &redisResource{}
	_ resource.ResourceWithModifyPlan  = &redisResource{}
)
