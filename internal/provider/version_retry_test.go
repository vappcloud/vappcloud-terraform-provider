package provider

import (
	"errors"
	"net/http"
	"testing"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// A delete the API refuses with FAILED_PRECONDITION (for example a compute
// whose managed-device destroy is already running) must be sent once, not
// re-read and re-sent with a new idempotency key.
func TestMutateWithVersionRetryDoesNotRepeatFailedPrecondition(t *testing.T) {
	calls := 0
	refused := &client.APIError{StatusCode: http.StatusBadRequest, Code: "FAILED_PRECONDITION", Message: "destroy in progress"}
	err := mutateWithVersionRetry(1, func() (client.Version, error) { return 2, nil }, func(client.Version) error {
		calls++
		return refused
	})
	if calls != 1 || !errors.Is(err, refused) {
		t.Fatalf("calls = %d, err = %v; want 1 call returning the refusal", calls, err)
	}
	calls = 0
	conflict := &client.APIError{StatusCode: http.StatusConflict, Code: "ABORTED"}
	_ = mutateWithVersionRetry(1, func() (client.Version, error) { return 2, nil }, func(v client.Version) error {
		calls++
		if v == 1 {
			return conflict
		}
		return nil
	})
	if calls != 2 {
		t.Fatalf("version conflict: calls = %d, want 2 (retry at the re-read version)", calls)
	}
}
