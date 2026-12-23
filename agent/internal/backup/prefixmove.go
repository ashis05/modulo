package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// backup_prefix_move: move one backup target's objects from its current
// prefix to another one, in the same bucket.
//
//  1. Hold RunGate, so no backup (project or system) runs meanwhile.
//  2. List the objects under the old prefix; for each, server-side CopyObject to
//     the same key under the new prefix (no download, user metadata kept), then
//     compare size and ETag.
//  3. In ONE transaction set the target's prefix and rewrite the object keys the
//     database stores.
//
// The old objects are never deleted here (an operator removes them after a restore check
// from the new prefix). A failure before step 3 leaves the old prefix in
// force, and the job can simply run again: an object that is already copied and
// equal is skipped.
//
// ETags: a single-part object's ETag is the MD5 of its content, so a copy must
// have the same one. An object uploaded in parts has an ETag with a "-" that is
// not a content hash, and S3 stores a server-side copy as one part, so its ETag
// legitimately differs: for those only the size is compared. That is every backup
// this agent makes (they are streamed in parts), so size is the check that counts;
// the sha256 the database keeps for each backup is of the same bytes and is
// verified at restore.

// moveStore is the part of the S3 client the move uses.
type moveStore interface {
	List(ctx context.Context, prefix string, max int) ([]string, error)
	Head(ctx context.Context, key string) (ObjectInfo, error)
	Copy(ctx context.Context, from, to string) error
}

// moveDB switches the saved prefix and the stored keys in one transaction.
type moveDB interface {
	SwitchPrefix(ctx context.Context, scope contracts.BackupMoveScope, projectID uuid.UUID, from, to string) (keys int64, err error)
}

var prefixRe = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*/$`)

// ValidPrefix is the saved-prefix rule: ends in "/", no leading "/", no "..", no "//", at most 128.
func ValidPrefix(p string) bool {
	return len(p) <= 128 && prefixRe.MatchString(p) && !strings.Contains(p, "..")
}

// PrefixMove is the backup_prefix_move job. The queue has already checked the
// requester is a platform admin right now (authz.PlatformAdminJob).
func (s *Service) PrefixMove(ctx context.Context, job db.Job) error {
	// The queue skips the admin re-check for a job with no requester (the agent's
	// own schedule). This job is never scheduled, so a missing requester is refused
	// here, as database_rename does.
	if !job.RequestedBy.Valid {
		return queue.Permanent(errors.New("backup_prefix_move needs a requester who is a platform admin"))
	}
	var p contracts.BackupPrefixMovePayload
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		return queue.Permanent(errors.New("bad backup_prefix_move payload"))
	}
	if !ValidPrefix(p.ToPrefix) {
		return queue.Permanent(errors.New("backup_prefix_move: the new prefix is not valid"))
	}
	var (
		store moveStore
		from  string
		pid   uuid.UUID
	)
	switch p.Scope {
	case contracts.BackupMoveProject:
		id, err := uuid.Parse(p.ProjectID)
		if err != nil {
			return queue.Permanent(errors.New("backup_prefix_move: bad project id"))
		}
		pid = id
		t, _, err := LoadTarget(ctx, s.Q, s.Open, s.net(), id)
		if err != nil {
			return s.moveLoadErr(err)
		}
		defer t.Close()
		store, from = t.Store, t.Row.Prefix
		if s.moveStore != nil {
			store = s.moveStore
		}
	case contracts.BackupMoveSystem:
		st, _, err := s.loadSystem(ctx)
		if err != nil {
			return s.moveLoadErr(err)
		}
		defer st.Close()
		store, from = st.Store, st.Row.Prefix
		if s.moveStore != nil {
			store = s.moveStore
		}
	default:
		return queue.Permanent(errors.New("backup_prefix_move: unknown scope"))
	}
	if from == p.ToPrefix {
		return nil // already there
	}
	// One prefix inside the other would make a copy land inside the set being copied.
	if strings.HasPrefix(p.ToPrefix, from) || strings.HasPrefix(from, p.ToPrefix) {
		return queue.Permanent(errors.New("backup_prefix_move: the old and the new prefix must not contain each other"))
	}

	wait := s.BusyWait
	if wait == 0 {
		wait = time.Minute // a move is rare: a short wait, then the job retries
	}
	release, err := RunGate.AcquireWithin(ctx, wait)
	if err != nil {
		return err
	}
	defer release()

	copied, skipped, err := copyAll(ctx, store, from, p.ToPrefix)
	if err != nil {
		return err
	}

	mover := s.mover
	if mover == nil {
		mover = poolMover{s}
	}
	rows, err := mover.SwitchPrefix(ctx, p.Scope, pid, from, p.ToPrefix)
	if err != nil {
		return fmt.Errorf("switch the prefix: %w", err)
	}
	s.log().Info("backup prefix moved", "scope", p.Scope, "copied", copied, "already_there", skipped, "keys_rewritten", rows)
	s.auditMove(ctx, job, p, copied+skipped)
	return nil
}

// copyAll copies every object under from to the same key under to, skipping one
// that is already there and equal, refusing (before any copy) when one is there
// and differs, and checks each copy. Nothing is deleted. A copy
// that differs from its original ends the job for good (the old prefix stays in force).
func copyAll(ctx context.Context, store moveStore, from, to string) (copied, skipped int, err error) {
	keys, err := store.List(ctx, from, 0)
	if err != nil {
		return 0, 0, fmt.Errorf("list the old prefix: %s", CodeOf(err))
	}
	// Pass 1, before anything is written: an object already at the destination
	// that is not identical to its source is somebody else's data (or a different
	// backup under the same key). Never overwrite it: refuse the whole move.
	type pair struct {
		key, dest string
		src       ObjectInfo
		there     bool
	}
	plan := make([]pair, 0, len(keys))
	for _, k := range keys {
		dest := to + strings.TrimPrefix(k, from)
		src, err := store.Head(ctx, k)
		if err != nil {
			return 0, 0, fmt.Errorf("stat an object: %s", CodeOf(err))
		}
		p := pair{key: k, dest: dest, src: src}
		switch dst, err := store.Head(ctx, dest); {
		case err == nil:
			if !sameObject(src, dst) {
				return 0, 0, queue.Permanent(errors.New("backup_prefix_move: the new prefix already holds an object that differs from the one it would receive; nothing was copied and the old prefix is unchanged"))
			}
			p.there = true
		case !errors.Is(err, ErrNotFound):
			return 0, 0, fmt.Errorf("stat a copy: %s", CodeOf(err))
		}
		plan = append(plan, p)
	}
	// Pass 2: copy what is not there yet and check each copy.
	for _, p := range plan {
		if p.there {
			skipped++
			continue
		}
		if err := store.Copy(ctx, p.key, p.dest); err != nil {
			return copied, skipped, fmt.Errorf("copy an object: %s", CodeOf(err))
		}
		dst, err := store.Head(ctx, p.dest)
		if err != nil {
			return copied, skipped, fmt.Errorf("check a copy: %s", CodeOf(err))
		}
		if !sameObject(p.src, dst) {
			return copied, skipped, queue.Permanent(errors.New("backup_prefix_move: a copy differs from its original in size or ETag; the old prefix is unchanged"))
		}
		copied++
	}
	return copied, skipped, nil
}

// sameObject is the copy check described above.
func sameObject(a, b ObjectInfo) bool {
	if a.Size != b.Size {
		return false
	}
	if strings.Contains(a.ETag, "-") || strings.Contains(b.ETag, "-") {
		return true // a multipart ETag is not a content hash: size is all there is
	}
	return a.ETag == b.ETag
}

// moveLoadErr maps a load failure to retry or give up. Settings that are missing
// or unreadable will not fix themselves.
func (s *Service) moveLoadErr(err error) error {
	switch CodeOf(err) {
	case contracts.BackupErrNotConfigured, contracts.BackupErrRecipientInvalid, contracts.BackupErrCredentialsUnreadable:
		return queue.Permanent(fmt.Errorf("backup_prefix_move: %s", CodeOf(err)))
	}
	return err
}

func (s *Service) auditMove(ctx context.Context, job db.Job, p contracts.BackupPrefixMovePayload, objects int) {
	if s.DB == nil {
		return
	}
	meta, _ := json.Marshal(map[string]any{"objects": objects, "to": p.ToPrefix})
	pid := uuid.NullUUID{}
	if id, err := uuid.Parse(p.ProjectID); err == nil {
		pid = uuid.NullUUID{UUID: id, Valid: true}
	}
	err := s.DB.InsertAudit(ctx, db.InsertAuditParams{
		ActorID: job.RequestedBy, ProjectID: pid, Action: "backup.prefix_moved",
		Target: pgText(string(p.Scope)), Metadata: meta,
	})
	if err != nil {
		s.log().Error("backup prefix move audit entry failed", "err", err)
	}
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

func pgText(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }

// poolMover is the real moveDB.
type poolMover struct{ s *Service }

func (m poolMover) SwitchPrefix(ctx context.Context, scope contracts.BackupMoveScope, projectID uuid.UUID, from, to string) (int64, error) {
	if m.s.Pool == nil || m.s.DB == nil {
		return 0, errors.New("no database")
	}
	tx, err := m.s.Pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := m.s.DB.WithTx(tx)
	var set, keys int64
	if scope == contracts.BackupMoveProject {
		set, err = q.MoveBackupTargetPrefix(ctx, db.MoveBackupTargetPrefixParams{ProjectID: projectID, FromPrefix: from, ToPrefix: to})
		if err == nil && set == 1 {
			keys, err = q.RewriteBackupObjectKeys(ctx, db.RewriteBackupObjectKeysParams{ProjectID: projectID, FromPrefix: from, ToPrefix: to})
		}
	} else {
		set, err = q.MoveSystemBackupPrefix(ctx, db.MoveSystemBackupPrefixParams{FromPrefix: from, ToPrefix: to})
		if err == nil && set == 1 {
			keys, err = q.RewriteSystemBackupObjectKeys(ctx, db.RewriteSystemBackupObjectKeysParams{FromPrefix: from, ToPrefix: to})
		}
	}
	if err != nil {
		return 0, err
	}
	if set != 1 {
		// The prefix was changed by someone while the copy ran: change nothing.
		return 0, errors.New("the saved prefix changed while the objects were copied")
	}
	return keys, tx.Commit(ctx)
}
