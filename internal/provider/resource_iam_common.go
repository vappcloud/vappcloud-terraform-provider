package provider

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

const iamPolicyVersion = "2026-08-01"

func readIAMPolicyVersions(ctx context.Context, c *client.Client, policyID string) ([]client.IAMPolicyVersion, error) {
	var page client.Page[client.IAMPolicyVersion]
	err := c.Do(ctx, http.MethodGet, "/v1/iam/policies/"+client.Escape(policyID)+"/versions", nil, &page, "")
	return page.Items, err
}

func readIAMAttachments(ctx context.Context, c *client.Client) ([]client.IAMPolicyAttachment, error) {
	var page client.Page[client.IAMPolicyAttachment]
	err := c.Do(ctx, http.MethodGet, "/v1/iam/attachments", nil, &page, "")
	return page.Items, err
}

func readIAMGroups(ctx context.Context, c *client.Client) ([]client.IAMGroup, error) {
	var page client.Page[client.IAMGroup]
	err := c.Do(ctx, http.MethodGet, "/v1/iam/groups", nil, &page, "")
	return page.Items, err
}

func readIAMGroupMembers(ctx context.Context, c *client.Client, groupID string) ([]string, error) {
	var result client.IAMGroupMembers
	err := c.Do(ctx, http.MethodGet, "/v1/iam/groups/"+client.Escape(groupID)+"/members", nil, &result, "")
	sort.Strings(result.PrincipalIDs)
	return result.PrincipalIDs, err
}

func removeIAMState(ctx context.Context, state interface{ RemoveResource(context.Context) }) {
	state.RemoveResource(ctx)
}

func iamMutationKey(diagnostics *diag.Diagnostics, operation, id string, payload any) string {
	key := mutationKey(diagnostics, operation, id, payload)
	if diagnostics.HasError() {
		return ""
	}
	return key
}

func splitIAMImportID(value string, count int, description string) ([]string, error) {
	parts := strings.Split(value, "/")
	if len(parts) != count {
		return nil, fmt.Errorf("expected %s", description)
	}
	for _, part := range parts {
		if strings.TrimSpace(part) == "" {
			return nil, fmt.Errorf("expected %s", description)
		}
	}
	return parts, nil
}

func stringSet(ctx context.Context, values []string, diagnostics *diag.Diagnostics) types.Set {
	result, diags := types.SetValueFrom(ctx, types.StringType, values)
	diagnostics.Append(diags...)
	return result
}
