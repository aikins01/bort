// Package dockerrun runs the local docker CLI for commands that share code
// across migration and fork: the runner interface and an endpoint-aware
// runner. Migration keeps its own strict runner in target/dokploy.
package dockerrun

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/aikins01/bort/internal/dockercli"
)

// Runner is the small surface Bort needs from the docker CLI, split from
// os/exec so tests can stub command output.
type Runner interface {
	Output(ctx context.Context, args ...string) ([]byte, error)
	Run(ctx context.Context, stdin io.Reader, stdout io.Writer, args ...string) error
}

// Local runs docker against Host, an endpoint from dockercli.ResolveEndpoint,
// with the caller's environment otherwise intact so compose interpolation
// sees the same variables as the user's own `docker compose`.
type Local struct {
	Path string
	Host string
	// Dir is the working directory for commands; empty means the current one.
	Dir string
}

const composeStopTimeout = 10 * time.Second

func (l Local) command(ctx context.Context, args []string) *exec.Cmd {
	path := l.Path
	if path == "" {
		path = "docker"
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = dockercli.EndpointEnvironment(os.Environ(), l.Host)
	cmd.Dir = l.Dir
	if len(args) > 0 && args[0] == "compose" {
		// Compose is a separate process that docker starts. Killing docker
		// can leave it running with its output still open, and Wait would
		// then never return, so let docker stop it first.
		cmd.Cancel = func() error {
			if cmd.Process.Signal(os.Interrupt) != nil {
				return cmd.Process.Kill()
			}
			return nil
		}
		cmd.WaitDelay = composeStopTimeout
	}
	return cmd
}

func (l Local) Output(ctx context.Context, args ...string) ([]byte, error) {
	var stdout bytes.Buffer
	if err := l.Run(ctx, nil, &stdout, args...); err != nil {
		return nil, err
	}
	return stdout.Bytes(), nil
}

func (l Local) Run(ctx context.Context, stdin io.Reader, stdout io.Writer, args ...string) error {
	cmd := l.command(ctx, args)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if text := strings.TrimSpace(stderr.String()); text != "" {
			return fmt.Errorf("docker %s: %w: %s", summarize(args), err, text)
		}
		return fmt.Errorf("docker %s: %w", summarize(args), err)
	}
	return nil
}

// Start starts a long-lived docker command with piped stdin and stdout, such
// as an interactive psql session.
func (l Local) Start(ctx context.Context, args ...string) (*exec.Cmd, io.WriteCloser, io.ReadCloser, *bytes.Buffer, error) {
	cmd := l.command(ctx, args)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, nil, nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, nil, nil, nil, err
	}
	return cmd, stdin, stdout, &stderr, nil
}

func summarize(args []string) string {
	if len(args) > 3 {
		args = args[:3]
	}
	return strings.Join(args, " ")
}
