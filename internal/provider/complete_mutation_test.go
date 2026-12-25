package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// A create response carries the resource as accepted ("creating", no default
// VMM yet). After the operation succeeds the provider must store the finished
// resource, not that snapshot. Found by the first live compute apply on stage.
func TestCompleteMutationRereadsInlineSnapshot(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/compute-operations/op-cmp-1":
			_ = json.NewEncoder(w).Encode(client.Operation{ID: "op-cmp-1", State: "succeeded", ResourceID: "cmp_1"})
		case "/v1/compute-instances/cmp_1":
			_ = json.NewEncoder(w).Encode(client.ComputeInstance{ID: "cmp_1", State: "ready", DefaultVMMID: "vmm-1"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	result := client.Mutation[client.ComputeInstance]{
		Resource:  client.ComputeInstance{ID: "cmp_1", State: "creating"},
		Operation: client.Operation{ID: "op-cmp-1", State: "running"},
	}
	var diagnostics diag.Diagnostics
	ok := completeMutation(context.Background(), providerTestClient(t, server.URL), &result, time.Minute,
		func(c client.ComputeInstance) string { return c.ID },
		func(id string) string { return "/v1/compute-instances/" + client.Escape(id) },
		&diagnostics,
	)
	if !ok || diagnostics.HasError() {
		t.Fatalf("completeMutation failed: %v", diagnostics)
	}
	if result.Resource.State != "ready" || result.Resource.DefaultVMMID != "vmm-1" {
		t.Fatalf("stored stale snapshot: state=%q default_vmm_id=%q", result.Resource.State, result.Resource.DefaultVMMID)
	}
}

// An account vended by a CI role may be created but not yet readable by it.
// The created ID must survive the failed read so the resource is kept
// (tainted) and later destroyed, not forgotten. Found by the staging journey
// on a GitHub-hosted runner, which leaked such an account.
func TestCompleteMutationKeepsCreatedIDWhenReadFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/operations/op-acc-1":
			_ = json.NewEncoder(w).Encode(client.Operation{ID: "op-acc-1", State: "succeeded", ResourceID: "acc_new"})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":5,"message":"account not found"}`))
		}
	}))
	defer server.Close()

	result := client.Mutation[client.Account]{Operation: client.Operation{ID: "op-acc-1", State: "running"}}
	var diagnostics diag.Diagnostics
	ok := completeMutation(context.Background(), providerTestClient(t, server.URL), &result, time.Minute,
		func(a client.Account) string { return a.ID },
		func(id string) string { return "/v1/accounts/" + client.Escape(id) },
		&diagnostics,
	)
	if ok || !diagnostics.HasError() {
		t.Fatalf("a failed read must fail the create: ok=%v diagnostics=%v", ok, diagnostics)
	}
	if result.Operation.ResourceID != "acc_new" {
		t.Fatalf("created ID lost after the failed read: %q", result.Operation.ResourceID)
	}
}
