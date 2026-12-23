package cfaccount

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func textOf(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }

func (s *Service) auditDomain(ctx context.Context, d db.Domain, actor uuid.NullUUID, action string, extra map[string]string) {
	if !actor.Valid {
		actor = d.CreatedBy
	}
	meta := map[string]string{"hostname": d.Hostname, "mode": d.Mode}
	for k, v := range extra {
		meta[k] = v
	}
	b, _ := json.Marshal(meta)
	err := s.Q.InsertAudit(ctx, db.InsertAuditParams{
		ActorID: actor, ProjectID: uuid.NullUUID{UUID: d.ProjectID, Valid: true},
		Action: action, Target: textOf(d.Hostname), Metadata: b,
	})
	if err != nil {
		s.log().Error("domain audit entry failed", "action", action, "domain_id", d.ID, "err", err)
	}
}

// queueVerify queues a domain_verify (system job) so an active domain's route file is rewritten.
func (s *Service) queueVerify(ctx context.Context, d db.Domain) {
	payload, _ := json.Marshal(contracts.DomainPayload{DomainID: d.ID.String()})
	_, err := s.Q.InsertDomainJobIfNoneQueued(ctx, db.InsertDomainJobIfNoneQueuedParams{
		Type: string(contracts.JobDomainVerify), Payload: payload, ProjectID: d.ProjectID, DelaySecs: verifyAfterSyncFailure.Seconds(),
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		s.log().Error("could not queue a route rewrite", "domain_id", d.ID, "err", err)
	}
}
