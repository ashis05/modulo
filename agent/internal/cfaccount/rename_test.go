package cfaccount

import (
	"context"
	"testing"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/queue"
)

// A cf_tunnel_rename with no requester is the agent's own schedule as far as the
// queue's admin re-check goes, so the handler refuses it itself.
func TestRenameTunnelRefusesNoRequester(t *testing.T) {
	err := (&Service{}).RenameTunnel(context.Background(), db.Job{})
	if err == nil || !queue.IsPermanent(err) {
		t.Fatalf("err = %v", err)
	}
}
