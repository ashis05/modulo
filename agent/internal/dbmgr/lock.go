package dbmgr

import "github.com/google/uuid"

// YmlProjectLockKey is the advisory-lock key EnsureFromSpec takes (as a
// transaction lock) before it reads or creates a project's databases. Whoever
// else creates databases from a modulo.yml in the same project (the
// change_apply job) takes the same key inside its own transaction, so the
// per-day cap and the name checks cannot be raced.
func YmlProjectLockKey(projectID uuid.UUID) string {
	return "modulo:yml-databases:" + projectID.String()
}
