package events

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/ashis05/modulo/agent/internal/authz"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Who pushed. The signed webhook's sender id is
// matched to a user's GitHub account. Commit authors are never used. Anything
// unclear means "no user", and a person with no user is a member.

// Pusher is what is known about who pushed.
type Pusher struct {
	// GithubID and Login come from the payload (kept for the request, never trusted for a role).
	GithubID int64
	Login    string
	// User is the matched Modulo user; invalid when nothing trustworthy matched.
	User uuid.NullUUID
}

// PusherStore is what ResolvePusher and CanApprove read.
type PusherStore interface {
	GetUserIDByGithubAccount(ctx context.Context, githubID string) (uuid.UUID, error)
	GetUserAccessKinds(ctx context.Context, id uuid.UUID) ([]string, error)
	GetMembershipRole(ctx context.Context, arg db.GetMembershipRoleParams) (db.GetMembershipRoleRow, error)
	IsPlatformAdmin(ctx context.Context, id uuid.UUID) (bool, error)
}

var _ PusherStore = (*db.Queries)(nil)

// ResolvePusher maps a push payload to a user, failing closed: a missing sender,
// a sender that is not a plain user (bot, app, organization), the "ghost" login,
// a pusher name that differs from the sender's login, no matching account, or a
// user who does not pass the sign-in gate (blocked, or no longer allowed) all
// give no user. A database error is returned (the job retries); it is never
// turned into a role.
func ResolvePusher(ctx context.Context, q PusherStore, e PushEvent) (Pusher, error) {
	p := Pusher{GithubID: e.Sender.ID, Login: e.Sender.Login}
	switch {
	case e.Sender.ID <= 0 || e.Sender.Login == "":
		return p, nil
	case e.Sender.Type != "User":
		return p, nil
	case strings.EqualFold(e.Sender.Login, "ghost") || strings.HasSuffix(e.Sender.Login, "[bot]"):
		return p, nil
	case e.Pusher.Name != e.Sender.Login:
		return p, nil
	}
	uid, err := q.GetUserIDByGithubAccount(ctx, strconv.FormatInt(e.Sender.ID, 10))
	if errors.Is(err, pgx.ErrNoRows) {
		return p, nil
	}
	if err != nil {
		return p, fmt.Errorf("find pusher account: %w", err)
	}
	access, err := authz.CheckSignIn(ctx, q, uid)
	if err != nil {
		return p, err
	}
	if access != authz.AccessAllowed {
		return p, nil
	}
	p.User = uuid.NullUUID{UUID: uid, Valid: true}
	return p, nil
}

// CanApprove says whether the user holds deploy.approve in the project right now
// (platform admins included). No user, a blocked user and an unknown role all
// mean no. A database error is returned, never turned into "yes".
func CanApprove(ctx context.Context, q PusherStore, user uuid.NullUUID, projectID uuid.UUID) (bool, error) {
	if !user.Valid {
		return false, nil
	}
	access, err := authz.CheckSignIn(ctx, q, user.UUID)
	if err != nil {
		return false, err
	}
	if access != authz.AccessAllowed {
		return false, nil
	}
	role, admin := "", false
	m, err := q.GetMembershipRole(ctx, db.GetMembershipRoleParams{ProjectID: projectID, UserID: user.UUID})
	switch {
	case err == nil:
		role, admin = m.Role, m.IsPlatformAdmin
	case errors.Is(err, pgx.ErrNoRows):
		if admin, err = q.IsPlatformAdmin(ctx, user.UUID); err != nil {
			return false, fmt.Errorf("check platform admin: %w", err)
		}
	default:
		return false, fmt.Errorf("check role: %w", err)
	}
	return authz.Allowed(role, admin, "deploy.approve"), nil
}
