package obs

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// KeySealer is the real Sealer: it opens inputs with the agent's private key and
// seals answers to the request's public key.
type KeySealer struct{ Svc *secrets.Service }

var _ Sealer = KeySealer{}

func (s KeySealer) OpenInput(sealed []byte, keyID string) ([]byte, error) {
	sec, err := s.Svc.OpenSealed(sealed, keyID)
	if err != nil {
		return nil, err
	}
	return []byte(sec.Value()), nil
}

func (KeySealer) SealTo(publicKey []byte, plain []byte) ([]byte, error) {
	return secrets.Seal(publicKey, plain)
}

// NotImplemented is the placeholder handler for logs_query, metrics_query and
// logs_tail for a build that has no real one wired in handlers.go. It is safe
// to deploy: the request row is finished as failed with a fixed code (so the
// panel never waits for it) and the job fails once, with no retry. It reads no
// input, touches no backend and logs ids only.
func NotImplemented(d deps.Deps, t contracts.JobType) queue.Handler {
	return func(ctx context.Context, job db.Job) error {
		var p contracts.ObsRequestPayload
		if json.Unmarshal(job.Payload, &p) == nil {
			if id, err := uuid.Parse(p.RequestID); err == nil {
				code := contracts.ObsErrNotImplemented
				if !d.Config.ObsConfigured() {
					code = contracts.ObsErrNotConfigured
				}
				_, _ = d.Q.FinishObsRequest(ctx, db.FinishObsRequestParams{
					Status: StatusFailed, ErrorCode: textOf(code), ID: id,
				})
			}
		}
		return queue.Permanent(fmt.Errorf("job type %q is not implemented yet (job %d)", t, job.ID))
	}
}
