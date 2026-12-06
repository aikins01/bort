//go:build !windows

package fork

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/aikins01/bort/internal/dockerrun"
)

// The watchdog is the same binary in its own session, connected to Bort by a
// pipe on its stdin, so it survives a killed Bort, a closed terminal and
// laptop sleep. Bort writes "thawed" once it has unpaused the writers and
// "done" once the capture's Postgres sessions are closed. If the pipe closes
// before "done", the watchdog thaws the writers and terminates the sessions;
// if the deadline passes before "thawed", it thaws the writers.
type watchdogHandle struct {
	cmd   *exec.Cmd
	pipe  io.WriteCloser
	ended bool
}

func (e *Engine) armWatchdog(recordPath string) (*watchdogHandle, error) {
	name, args := e.watchdogArgs(recordPath)
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdout = io.Discard
	log, err := os.OpenFile(recordPath+".log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err == nil {
		cmd.Stderr = log
		defer log.Close()
	}
	pipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start the freeze watchdog: %w", err)
	}
	// The watchdog outlives Bort by design; reap it in the background so a
	// normal exit leaves no zombie.
	go func() { _ = cmd.Wait() }()
	return &watchdogHandle{cmd: cmd, pipe: pipe}, nil
}

func (w *watchdogHandle) pid() int { return w.cmd.Process.Pid }

func (w *watchdogHandle) send(message string) {
	if w == nil || w.ended {
		return
	}
	_, _ = io.WriteString(w.pipe, message+"\n")
}

func (w *watchdogHandle) thawed() { w.send("thawed") }

// abandon closes the pipe without "done", so the watchdog thaws the writers
// and ends the sessions itself.
func (w *watchdogHandle) abandon() {
	if w == nil || w.ended {
		return
	}
	_ = w.pipe.Close()
	w.ended = true
}

// done tells the watchdog Bort finished cleanly, then closes the pipe.
func (w *watchdogHandle) done() {
	if w == nil || w.ended {
		return
	}
	w.send("done")
	_ = w.pipe.Close()
	w.ended = true
}

// RunWatchdog is the watchdog process. It reads the freeze record at
// recordPath and its instructions from stdin.
func RunWatchdog(recordPath string, stdin io.Reader, stderr io.Writer) error {
	var record FreezeRecord
	if err := readJSON(recordPath, &record); err != nil {
		return fmt.Errorf("watchdog: read freeze record: %w", err)
	}
	runner := dockerrun.Local{Host: record.Endpoint}
	lines := make(chan string)
	go func() {
		scanner := bufio.NewScanner(stdin)
		for scanner.Scan() {
			lines <- strings.TrimSpace(scanner.Text())
		}
		close(lines)
	}()
	frozen := true
	deadline := time.NewTimer(time.Until(record.Deadline))
	defer deadline.Stop()
	for {
		select {
		case line, ok := <-lines:
			switch {
			case !ok:
				fmt.Fprintln(stderr, "watchdog: Bort exited before finishing the capture; thawing and ending its Postgres sessions")
				if frozen {
					markThawed(recordPath, "watchdog-exit")
					thaw(runner, record, stderr, watchdogThawAttempts)
				}
				terminateSessions(runner, record, stderr)
				return nil
			case line == "thawed":
				frozen = false
				deadline.Stop()
			case line == "done":
				return nil
			}
		case <-deadline.C:
			if frozen {
				fmt.Fprintln(stderr, "watchdog: freeze deadline passed; thawing")
				markThawed(recordPath, "watchdog-deadline")
				thaw(runner, record, stderr, watchdogThawAttempts)
				frozen = false
			}
		}
	}
}

// markThawed records that the watchdog thawed, so Bort knows the capture is
// invalid.
func markThawed(recordPath, by string) {
	var record FreezeRecord
	if readJSON(recordPath, &record) == nil {
		record.ThawedBy = by
		_ = writeJSONAtomic(recordPath, record)
	}
}

// thaw unpauses one container at a time, so one that already runs or is
// gone does not stop the others. Other failures are usually the daemon
// briefly unavailable, so up to attempts passes retry what is still paused,
// with backoff.
func thaw(runner dockerrun.Runner, record FreezeRecord, stderr io.Writer, attempts int) {
	pending := record.Containers
	for attempt, wait := 0, time.Second; len(pending) > 0 && attempt < attempts; attempt, wait = attempt+1, wait*2 {
		if attempt > 0 {
			time.Sleep(wait)
		}
		var failed []string
		for _, id := range pending {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			err := runner.Run(ctx, nil, nil, "unpause", id)
			cancel()
			if err != nil && !strings.Contains(err.Error(), "is not paused") && !strings.Contains(err.Error(), "No such container") {
				fmt.Fprintf(stderr, "watchdog: unpause %s: %v\n", id, err)
				failed = append(failed, id)
			}
		}
		pending = failed
	}
}

func terminateSessions(runner dockerrun.Runner, record FreezeRecord, stderr io.Writer) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, backend := range record.Backends {
		sql := fmt.Sprintf("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE pid = %d AND application_name = %s", backend.PID, quoteLiteral(backend.ApplicationName))
		if err := runner.Run(ctx, nil, nil, "exec", backend.Container, "psql", "-X", "-q", "-A", "-t", "-U", backend.User, "-d", backend.Database, "-c", sql); err != nil {
			fmt.Fprintf(stderr, "watchdog: end Postgres session %d: %v\n", backend.PID, err)
		}
	}
}

// reapFreezes thaws and removes freeze records whose watchdog is gone, the
// backstop for a watchdog that was itself killed.
func (e *Engine) reapFreezes(ctx context.Context) {
	dir := filepath.Join(e.dir, "freezes")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		var record FreezeRecord
		if readJSON(path, &record) != nil || record.APIVersion != freezeAPIVersion {
			continue
		}
		if processAlive(record.WatchdogPID) || processAlive(record.BortPID) {
			continue
		}
		markThawed(path, "reaper")
		e.emit(Event{Event: "phase", Phase: "reap", Capture: record.CaptureID, Message: "thawing containers left frozen by an interrupted capture " + record.CaptureID})
		// One pass only: a fork command must not stall on a daemon the
		// record's own watchdog already retried.
		thaw(e.docker, record, io.Discard, 1)
		terminateSessions(e.docker, record, io.Discard)
		_ = os.Remove(path)
		_ = os.Remove(path + ".log")
	}
}

// watchdogThawAttempts gives the watchdog about four minutes of retries.
const watchdogThawAttempts = 8

var errWatchdogThawed = errors.New("the freeze watchdog thawed the writers before the copy finished, so the capture is not aligned; raise --max-freeze or reduce the data copied during the freeze")
