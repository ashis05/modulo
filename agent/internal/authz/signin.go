package authz

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// Access is the verdict of the sign-in gate, with the same names as the panel's
// (panel/src/server/gate.ts).
type Access string

const (
	AccessAllowed        Access = "allowed"
	AccessBlocked        Access = "blocked"
	AccessNotAllowlisted Access = "not_allowlisted"
)

// KindsStore is the one query the gate needs (db.Queries.GetUserAccessKinds):
// the kinds of every access rule that matches the user.
type KindsStore interface {
	GetUserAccessKinds(ctx context.Context, id uuid.UUID) ([]string, error)
}

// CheckSignIn says whether the user still passes the panel's sign-in gate, from
// what is stored: any matching block rule refuses, otherwise a matching allow
// rule admits, otherwise (no rule, or the user is gone) refuses. Platform admins
// get no exemption, exactly as in gate.ts: their way in is the allow rule that
// MODULO_ADMINS writes at sign-in. A query error comes back as an error and the
// verdict is never "allowed" with it, so callers cannot let a user through on a
// failed check.
func CheckSignIn(ctx context.Context, q KindsStore, userID uuid.UUID) (Access, error) {
	kinds, err := q.GetUserAccessKinds(ctx, userID)
	if err != nil {
		return AccessBlocked, fmt.Errorf("check access rules: %w", err)
	}
	allowed := false
	for _, k := range kinds {
		switch k {
		case "block":
			return AccessBlocked, nil
		case "allow":
			allowed = true
		}
	}
	if allowed {
		return AccessAllowed, nil
	}
	return AccessNotAllowlisted, nil
}
