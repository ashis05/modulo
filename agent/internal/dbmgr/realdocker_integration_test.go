//go:build integration

package dbmgr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/ashis05/modulo/agent/internal/dockerx"
)

// realDocker is the real dockerx client (what the agent runs) plus two helpers
// that run the docker CLI, used only to inspect what Docker really made and to
// clean up. Nothing the code under test calls goes through the CLI.
type realDocker struct {
	*dockerx.Client
}

func newRealDocker() (*realDocker, error) {
	c, err := dockerx.New()
	if err != nil {
		return nil, err
	}
	return &realDocker{Client: c}, nil
}

func (c *realDocker) docker(ctx context.Context, stdin io.Reader, env []string, args ...string) (int, string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = stdin
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), out.String(), nil
	}
	return 0, out.String(), err
}

func (c *realDocker) must(ctx context.Context, args ...string) (string, error) {
	code, out, err := c.docker(ctx, nil, nil, args...)
	if err != nil {
		return out, err
	}
	if code != 0 {
		return out, fmt.Errorf("docker %s: exit %d: %s", args[0], code, strings.TrimSpace(out))
	}
	return out, nil
}
