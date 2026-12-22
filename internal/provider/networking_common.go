package provider

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/hashicorp/terraform-plugin-framework/schema/validator"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// The networking API scopes every request by the account's numeric ID, while
// the provider identifies accounts by their public ID. Resolve once per
// account and provider process; the mapping never changes for an account.
var accountNumbers sync.Map // public account ID -> int64

func accountNumber(ctx context.Context, c *client.Client, accountID string) (int64, error) {
	if cached, ok := accountNumbers.Load(accountID); ok {
		return cached.(int64), nil
	}
	var account client.Account
	if err := c.Do(ctx, http.MethodGet, "/v1/accounts/"+client.Escape(accountID), nil, &account, ""); err != nil {
		return 0, fmt.Errorf("resolve account %s: %w", accountID, err)
	}
	if account.NumericID <= 0 {
		return 0, fmt.Errorf("the VAppCloud API did not return a numeric ID for account %s; "+
			"networking resources need an API version that includes numericId on /v1/accounts", accountID)
	}
	accountNumbers.Store(accountID, account.NumericID)
	return account.NumericID, nil
}

// networkingPath appends the account scope (and any extra query values) the
// networking API expects on every route.
func networkingPath(path string, account int64, extra url.Values) string {
	query := url.Values{}
	for key, values := range extra {
		query[key] = values
	}
	query.Set("account_id", strconv.FormatInt(account, 10))
	return path + "?" + query.Encode()
}

func listSecurityGroups(ctx context.Context, c *client.Client, account int64) ([]client.SecurityGroup, error) {
	var out client.SecurityGroupList
	err := c.Do(ctx, http.MethodGet, networkingPath("/networking/security-groups", account, nil), nil, &out, "")
	return out.SecurityGroups, err
}

func findSecurityGroup(ctx context.Context, c *client.Client, account int64, id string) (client.SecurityGroup, bool, error) {
	groups, err := listSecurityGroups(ctx, c, account)
	if err != nil {
		return client.SecurityGroup{}, false, err
	}
	for _, group := range groups {
		if group.ID == id {
			return group, true, nil
		}
	}
	return client.SecurityGroup{}, false, nil
}

func findNamedCIDR(ctx context.Context, c *client.Client, account int64, id string) (client.NamedCIDR, bool, error) {
	var out client.NamedCIDRList
	if err := c.Do(ctx, http.MethodGet, networkingPath("/networking/named-cidrs", account, nil), nil, &out, ""); err != nil {
		return client.NamedCIDR{}, false, err
	}
	for _, item := range out.NamedCIDRs {
		if item.ID == id {
			return item, true, nil
		}
	}
	return client.NamedCIDR{}, false, nil
}

func findCIDRPool(ctx context.Context, c *client.Client, account int64, id string) (client.CIDRPool, bool, error) {
	var out client.CIDRPoolList
	if err := c.Do(ctx, http.MethodGet, networkingPath("/networking/cidr-pools", account, nil), nil, &out, ""); err != nil {
		return client.CIDRPool{}, false, err
	}
	for _, item := range out.Pools {
		if item.ID == id {
			return item, true, nil
		}
	}
	return client.CIDRPool{}, false, nil
}

// Proto enum names on the wire, short lowercase names in HCL.
var (
	poolPurposes = map[string]string{
		"vmm": "CIDR_POOL_PURPOSE_VMM", "vapp_endpoint": "CIDR_POOL_PURPOSE_VAPP_ENDPOINT",
		"vapp_service": "CIDR_POOL_PURPOSE_VAPP_SERVICE",
	}
	ruleDirections = map[string]string{"ingress": "SECURITY_RULE_DIRECTION_INGRESS", "egress": "SECURITY_RULE_DIRECTION_EGRESS"}
	ruleProtocols  = map[string]string{
		"all": "SECURITY_RULE_PROTOCOL_ALL", "tcp": "SECURITY_RULE_PROTOCOL_TCP",
		"udp": "SECURITY_RULE_PROTOCOL_UDP", "icmp": "SECURITY_RULE_PROTOCOL_ICMP",
	}
	peerTypes = map[string]string{
		"cidr": "SECURITY_PEER_TYPE_CIDR", "named_cidr": "SECURITY_PEER_TYPE_NAMED_CIDR",
		"security_group": "SECURITY_PEER_TYPE_SECURITY_GROUP", "zone": "SECURITY_PEER_TYPE_ZONE",
		"label": "SECURITY_PEER_TYPE_LABEL",
	}
	attachmentTypes = map[string]string{
		"vmm": "SECURITY_ATTACHMENT_TYPE_VMM", "application_instance": "SECURITY_ATTACHMENT_TYPE_APPLICATION_INSTANCE",
	}
)

// fromWire maps a proto enum name (or an already-short name) back to HCL.
func fromWire(values map[string]string, wire string) string {
	for short, long := range values {
		if long == wire || short == strings.ToLower(wire) {
			return short
		}
	}
	return strings.ToLower(wire)
}

// canonicalCIDR reports whether value is an IPv4 CIDR in network form; the API
// canonicalizes host bits away, which would otherwise cause permanent diffs.
func canonicalCIDR(value string) (string, error) {
	ip, network, err := net.ParseCIDR(value)
	if err != nil || ip.To4() == nil {
		return "", fmt.Errorf("%q is not an IPv4 CIDR", value)
	}
	if !ip.Equal(network.IP) {
		return network.String(), fmt.Errorf("%q has host bits set; use %q", value, network.String())
	}
	return network.String(), nil
}

func errorOrNotFound(err error) string {
	if err == nil {
		err = errors.New("the resource no longer exists")
	}
	return err.Error()
}

// cidrValidator requires IPv4 CIDRs in canonical network form.
type cidrValidator struct{}

func (cidrValidator) Description(context.Context) string {
	return "must be an IPv4 CIDR in network form"
}

func (v cidrValidator) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (cidrValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if _, err := canonicalCIDR(req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid CIDR", err.Error())
	}
}
