package provider

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

const (
	registryPath             = "/v1/registry"
	registryRepositoriesPath = "/v1/registry/repositories"
	registryKeysPath         = "/v1/registry/keys"

	registryReady    = "ready"
	registryFailed   = "failed"
	registryDeleting = "deleting"
)

// Formats mirror apps/clouds managed-registry-rules.ts.
var registryFormat = stringvalidator.OneOf("npm", "nuget", "cargo")

func registryAccountPath(endpoint, accountID string) string {
	return endpoint + "?account_id=" + url.QueryEscape(accountID)
}

// getRegistry returns the account's registry, or nil when it has none.
func getRegistry(ctx context.Context, c *client.Client, accountID string) (*client.Registry, error) {
	var out client.RegistryState
	if err := c.Do(ctx, http.MethodGet, registryAccountPath(registryPath, accountID), nil, &out, ""); err != nil {
		return nil, err
	}
	if out.Registry == nil || out.Registry.ID == "" {
		return nil, nil
	}
	return out.Registry, nil
}

func listRegistryRepositories(ctx context.Context, c *client.Client, accountID string) ([]client.RegistryRepository, error) {
	var out client.RegistryRepositoryList
	err := c.Do(ctx, http.MethodGet, registryAccountPath(registryRepositoriesPath, accountID), nil, &out, "")
	return out.Items, err
}

func findRegistryRepository(ctx context.Context, c *client.Client, accountID, name string) (client.RegistryRepository, bool, error) {
	items, err := listRegistryRepositories(ctx, c, accountID)
	if err != nil {
		return client.RegistryRepository{}, false, err
	}
	for _, item := range items {
		if item.Name == name {
			return item, true, nil
		}
	}
	return client.RegistryRepository{}, false, nil
}

// refusedByState reports a refusal that comes from what exists already, not
// from the request. The registry API sends it as FAILED_PRECONDITION, which the
// edge turns into HTTP 400. It has several reasons, so callers look which one
// applies instead of reading the message.
func refusedByState(err error) bool {
	var apiErr *client.APIError
	return client.IsFailedPrecondition(err) || errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict
}

// registryDeletionProtection guards what holds published packages. The
// platform keeps no backup of them, so a destroy, or a change that replaces
// the resource, has to be asked for twice.
func registryDeletionProtection(what string) schema.BoolAttribute {
	return schema.BoolAttribute{
		Optional: true, Computed: true, Default: booldefault.StaticBool(true),
		MarkdownDescription: "Refuse to destroy or replace the " + what + " while `true` (the default), because its packages " +
			"cannot be brought back. Enforced by this provider only. To delete the " + what + ", first apply `false`.",
	}
}

// refuseProtected reports whether deletion protection stops the action.
func refuseProtected(protection types.Bool, what string, diagnostics *diag.Diagnostics) bool {
	if !protection.ValueBool() {
		return false
	}
	diagnostics.AddAttributeError(path.Root("deletion_protection"), "Deletion protection is on",
		"This would delete the "+what+" and every package in it; there is no backup. To continue, set deletion_protection = false "+
			"and apply that change first. If the "+what+" is only marked as tainted, `terraform untaint` keeps it.")
	return true
}
