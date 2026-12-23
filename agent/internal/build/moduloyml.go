package build

import (
	"context"
	"fmt"

	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/moduloyml"
)

// moduloYml is the build step that creates and links the databases modulo.yml
// declares. It returns a one-line failure for the build row (the full list is
// already in the build log), or an error for an infrastructure fault.
func (r *runState) moduloYml(ctx context.Context, repoDir string) (string, error) {
	row := r.row
	res, err := dbmgr.ApplyModuloYml(ctx, r.h.d.Pool, repoDir, dbmgr.YmlApp{
		ID: row.AppID, ProjectID: row.ProjectID, Slug: row.AppSlug,
		RootDir: row.RootDir, ProductionBranch: row.ProductionBranch, RepoID: row.RepoID,
	}, dbmgr.YmlBuild{
		BuildID: row.BuildID, CommitSHA: r.sha,
		// Every build clones the production branch: there are no preview deploys.
		Branch:      row.ProductionBranch,
		RequestedBy: row.RequestedBy,
	})
	if err != nil {
		return "", fmt.Errorf("%s: %w", moduloyml.FileName, err)
	}
	// A file was found, so the log always says which one was used.
	if res.File != "" || len(res.Lines) > 0 || len(res.Problems) > 0 {
		name := res.File
		if name == "" {
			name = moduloyml.FileName
		}
		r.sink.Write("==> " + name)
	}
	for _, l := range res.Lines {
		r.sink.Write(l)
	}
	for _, p := range res.Problems {
		r.sink.Write(p)
	}
	if len(res.Problems) > 0 {
		return res.Problems[0], nil
	}
	return "", nil
}
