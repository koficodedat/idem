package cli

import (
	"context"
	"testing"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/validate"
)

type stubValidator struct{}

func (stubValidator) Validate(context.Context, api.Run) error { return nil }

// The hub always runs the deep checks: a parts builder that sets none gets the real validator, and one that sets its
// own keeps it.
func TestHubValidatorDefaultsToTheRealOne(t *testing.T) {
	if _, ok := hubValidator(nil).(validate.Validator); !ok {
		t.Errorf("got %T, want validate.Validator", hubValidator(nil))
	}
	if _, ok := hubValidator(stubValidator{}).(stubValidator); !ok {
		t.Error("a validator the parts set must be kept")
	}
}
