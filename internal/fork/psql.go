//go:build !windows

package fork

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"github.com/aikins01/bort/internal/dockerrun"
)

// lineSession is a long-lived process driven line by line, such as
// `docker exec -i <pg> psql`.
type lineSession interface {
	Send(text string) error
	// ReadLine returns the next stdout line, or io.EOF once the process
	// exits.
	ReadLine() (string, error)
	// Close ends input and waits for the process.
	Close() error
	Stderr() string
}

type processSession struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	stderr *bytes.Buffer
}

func startProcessSession(ctx context.Context, runner dockerrun.Local, args ...string) (lineSession, error) {
	cmd, stdin, stdout, stderr, err := runner.Start(ctx, args...)
	if err != nil {
		return nil, err
	}
	return &processSession{cmd: cmd, stdin: stdin, stdout: bufio.NewReader(stdout), stderr: stderr}, nil
}

func (p *processSession) Send(text string) error {
	_, err := io.WriteString(p.stdin, text)
	return err
}

func (p *processSession) ReadLine() (string, error) {
	line, err := p.stdout.ReadString('\n')
	if err != nil {
		if line != "" && errors.Is(err, io.EOF) {
			return strings.TrimRight(line, "\r\n"), nil
		}
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func (p *processSession) Close() error {
	_ = p.stdin.Close()
	// A docker client does not exit while its daemon hangs.
	timer := time.AfterFunc(endSessionsTimeout, func() { _ = p.cmd.Process.Kill() })
	defer timer.Stop()
	return p.cmd.Wait()
}

func (p *processSession) Stderr() string { return p.stderr.String() }

var errLockTimeout = errors.New("lock timeout")

// pgSession runs SQL through a psql started with -X -A -t -v ON_ERROR_STOP=1.
// After each statement it echoes a numbered marker, so the output belonging
// to one statement is everything before its marker. Any SQL error makes
// psql exit, which rolls back the open transaction.
type pgSession struct {
	s lineSession
	n int
}

func (p *pgSession) query(sql string) ([]string, error) {
	p.n++
	marker := fmt.Sprintf("__bort_done_%d__", p.n)
	if err := p.s.Send(strings.TrimSpace(sql) + "\n\\echo " + marker + "\n"); err != nil {
		return nil, p.failure(err)
	}
	var rows []string
	for {
		line, err := p.s.ReadLine()
		if err != nil {
			return nil, p.failure(err)
		}
		if line == marker {
			return rows, nil
		}
		if line != "" {
			rows = append(rows, line)
		}
	}
}

func (p *pgSession) failure(err error) error {
	// psql has exited or is about to; waiting for it also finishes copying
	// its stderr, so reading it below does not race the copy.
	_ = p.s.Close()
	stderr := strings.TrimSpace(p.s.Stderr())
	if strings.Contains(stderr, "lock timeout") {
		return fmt.Errorf("%w: %s", errLockTimeout, stderr)
	}
	if stderr != "" {
		return fmt.Errorf("psql: %s", stderr)
	}
	return fmt.Errorf("psql: %w", err)
}

func (p *pgSession) close() { _ = p.s.Close() }

// quoteLiteral quotes a SQL string literal.
func quoteLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}
