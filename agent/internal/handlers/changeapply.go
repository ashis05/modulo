package handlers

import (
	"github.com/ashis05/modulo/agent/internal/changeapply"
	"github.com/ashis05/modulo/agent/internal/configsync"
	"github.com/ashis05/modulo/agent/internal/deps"
)

// newChangeApply builds the change_apply handler with the config_sync reader, so
// a push request of a connected repo reads modulo.yml with the same code (and the
// same refusals) as the sync did.
func newChangeApply(d deps.Deps) *changeapply.Service {
	s := changeapply.New(d)
	s.Files = configsync.New(d)
	return s
}
