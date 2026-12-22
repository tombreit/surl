package auth

import (
	"context"
	"errors"
	"strings"

	"github.com/tombreit/surl/internal/model"
)

// Chain tries each backend in turn.
//
// The order is the point: local administrator accounts come first, so they
// still work when the directory does not. A backend that has never heard of the
// name defers to the next one; a backend that knows the name and refuses it
// ends the attempt, so an account in the directory cannot be used to sign in
// past a local account of the same name.
type Chain []Authenticator

func (c Chain) Authenticate(ctx context.Context, identifier, password string, reserve Reserve) (model.User, error) {
	for _, backend := range c {
		user, err := backend.Authenticate(ctx, identifier, password, reserve)
		if errors.Is(err, errUnknownAccount) {
			continue
		}
		return user, err
	}
	// Every backend disclaimed the name. Say only that the credentials were not
	// accepted: which directory a name is absent from is not the caller's
	// business.
	return model.User{}, ErrInvalidCredentials
}

// Insecure gathers whatever the backends want the user warned about.
func (c Chain) Insecure() string {
	var warnings []string
	for _, backend := range c {
		if w := backend.Insecure(); w != "" {
			warnings = append(warnings, w)
		}
	}
	return strings.Join(warnings, " ")
}
