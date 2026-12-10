package cli

import (
	"github.com/koficodedat/idem/internal/hub/server"
	"github.com/koficodedat/idem/internal/hub/validate"
)

// hubValidator is the deep check `idem hub run` hands the server: the parts' own when they set one, else the real one.
// A hub must never accept a push without it, whatever the parts builder forgot.
func hubValidator(set server.Validator) server.Validator {
	if set != nil {
		return set
	}
	return validate.Validator{}
}
