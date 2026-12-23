package configsync

import (
	"context"
	"errors"
	"fmt"

	"github.com/ashis05/modulo/agent/internal/changeapply"
	"github.com/ashis05/modulo/contracts"
	"github.com/jackc/pgx/v5"
)

// ReadFile is the change_apply job's way to read modulo.yml at a commit: the
// same clone and the same readFile the sync used, so the same refusals apply.
func (h *Handler) ReadFile(ctx context.Context, repoID int64, branch, sha string) (changeapply.File, error) {
	repo, err := h.d.Q.GetRepoForSync(ctx, repoID)
	if errors.Is(err, pgx.ErrNoRows) {
		return changeapply.File{Problems: []string{"the repository is gone"}}, nil
	}
	if err != nil {
		return changeapply.File{}, fmt.Errorf("load repository: %w", err)
	}
	res, err := h.readFile(ctx, repo, branch, sha)
	if errors.Is(err, ErrUnreachable) {
		return changeapply.File{Problems: []string{err.Error()}}, nil
	}
	if errors.Is(err, ErrBranchMoved) {
		return changeapply.File{}, changeapply.ErrBranchMoved
	}
	if err != nil {
		return changeapply.File{}, err
	}
	switch {
	case res.spec != nil:
		return changeapply.File{Spec: res.spec}, nil
	case res.v1:
		return changeapply.File{Version1: true}, nil
	case res.status == contracts.ConfigMissing:
		return changeapply.File{Missing: true}, nil
	}
	return changeapply.File{Problems: res.problems}, nil
}
