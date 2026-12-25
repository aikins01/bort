//go:build !windows

package fork

import (
	"bufio"
	"context"
	"encoding/json"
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
	"github.com/aikins01/bort/internal/pgdump"
)

// The watchdog is the same binary in its own session, connected to Bort by a
// pipe on its stdin, so it survives a killed Bort, a closed terminal and
// laptop sleep. Bort writes "thawed" once it has unpaused the writers and
// "done" once the capture's Postgres sessions are closed. If the pipe closes
// before "done", the watchdog ends the sessions, after thawing the writers if
// it has not read "thawed". If the deadline passes before "thawed", it thaws
// the writers.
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

// abandon closes the pipe without "done", so the watchdog ends the sessions
// itself, after thawing the writers unless Bort reported "thawed".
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
	thawed := false
	deadline := time.NewTimer(time.Until(record.Deadline))
	defer deadline.Stop()
	for {
		select {
		case line, ok := <-lines:
			switch {
			case !ok:
				fmt.Fprintln(stderr, "watchdog: Bort exited before finishing the capture; thawing and ending its Postgres sessions")
				var pending []string
				if !thawed {
					updateFreeze(recordPath, func(record *FreezeRecord) { record.ThawedBy = "watchdog-exit" })
					thaw(context.Background(), runner, record.Containers, stderr, watchdogThawAttempts)
					// A docker pause that Bort started before it died may
					// land after the first pass, so look again.
					time.Sleep(orphanedPauseDelay)
					pending = thaw(context.Background(), runner, record.Containers, stderr, watchdogThawAttempts)
				}
				settleFreeze(recordPath, record, pending, terminateSessions(context.Background(), runner, record, filepath.Dir(recordPath), stderr))
				return nil
			case line == "thawed":
				thawed = true
				deadline.Stop()
			case line == "done":
				return nil
			}
		case <-deadline.C:
			if !thawed {
				fmt.Fprintln(stderr, "watchdog: freeze deadline passed; thawing")
				updateFreeze(recordPath, func(record *FreezeRecord) { record.ThawedBy = "watchdog-deadline" })
				thaw(context.Background(), runner, record.Containers, stderr, watchdogThawAttempts)
			}
		}
	}
}

// updateFreeze changes the freeze record, unless Bort has already removed it.
func updateFreeze(recordPath string, change func(*FreezeRecord)) {
	var record FreezeRecord
	if readJSON(recordPath, &record) == nil {
		change(&record)
		_ = writeJSONAtomic(recordPath, record)
	}
}

// thaw unpauses one container at a time, so one that already runs or is
// gone does not stop the others. Other failures are usually the daemon
// briefly unavailable, so up to attempts passes retry what is still paused,
// with backoff. It returns the containers that may still be paused.
func thaw(parent context.Context, runner dockerrun.Runner, pending []string, stderr io.Writer, attempts int) []string {
	for attempt, wait := 0, time.Second; len(pending) > 0 && attempt < attempts; attempt, wait = attempt+1, wait*2 {
		if attempt > 0 {
			time.Sleep(wait)
		}
		var failed []string
		for _, id := range pending {
			ctx, cancel := context.WithTimeout(parent, 30*time.Second)
			err := runner.Run(ctx, nil, nil, "unpause", id)
			cancel()
			if err != nil && !notPaused(err) {
				fmt.Fprintf(stderr, "watchdog: unpause %s: %v\n", id, err)
				failed = append(failed, id)
			}
		}
		pending = failed
	}
	return pending
}

// notPaused reports whether unpause failed because the container already
// runs, has stopped or is gone, so nothing is left to thaw.
func notPaused(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "is not paused") || strings.Contains(err.Error(), "No such container"))
}

// settleFreeze removes a freeze record once nothing in it is left to recover,
// and otherwise cuts it down to what is, so a later reap neither forgets a
// container nor resumes one the user has paused since.
func settleFreeze(recordPath string, record FreezeRecord, pending []string, sessions []BackendSession) {
	if len(pending) == 0 && len(sessions) == 0 {
		_ = os.Remove(recordPath)
		_ = os.Remove(recordPath + ".log")
		return
	}
	record.Containers, record.Backends = pending, sessions
	_ = writeJSONAtomic(recordPath, record)
}

// terminateSessions ends the capture's Postgres sessions and returns those it
// could not. A session cannot outlive its container.
func terminateSessions(parent context.Context, runner dockerrun.Runner, record FreezeRecord, dir string, stderr io.Writer) []BackendSession {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	var left []BackendSession
	for _, backend := range record.Backends {
		if err := endSessions(ctx, runner, backend, dir); err != nil && !strings.Contains(err.Error(), "No such container") && !strings.Contains(err.Error(), "is not running") {
			fmt.Fprintf(stderr, "watchdog: end the Postgres sessions in %s: %v\n", backend.Container, err)
			left = append(left, backend)
		}
	}
	return left
}

// endSessions ends every session of one capture on one server, including a
// pg_dump that outlived Bort. The password comes from the container, because
// the freeze record must not hold it.
func endSessions(ctx context.Context, runner dockerrun.Runner, backend BackendSession, dir string) error {
	out, err := runner.Output(ctx, "container", "inspect", "-f", "{{json .Config.Env}}", backend.Container)
	if err != nil {
		return err
	}
	var env []string
	_ = json.Unmarshal(out, &env)
	creds := pgdump.Creds{User: backend.User, Password: pgdump.CredsFromEnv(pgdump.EnvMap(env)).Password, Database: backend.Database}
	_, err = pgdump.Query(ctx, runner, backend.Container, creds, dir, endSessionsSQL(backend))
	return err
}

func endSessionsSQL(backend BackendSession) string {
	return "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE pid <> pg_backend_pid() AND application_name = " + quoteLiteral(backend.ApplicationName)
}

// endSessions ends the sessions even when ctx is already cancelled.
func (e *Engine) endSessions(ctx context.Context, backend BackendSession) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endSessionsTimeout)
	defer cancel()
	return endSessions(ctx, e.docker, backend, e.dir)
}

// reapFreezes thaws what freeze records whose watchdog is gone left paused,
// the backstop for a watchdog that was itself killed. It keeps a record until
// nothing in it is paused and its Postgres sessions have ended. heldSource names the project whose source lock the
// caller holds, or is empty when it holds none. Any other record is skipped
// while its source lock is taken, because a newer capture may have frozen the
// same containers.
func (e *Engine) reapFreezes(ctx context.Context, heldSource string) {
	// Listing forks must not stall on a daemon that does not answer.
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	dir := filepath.Join(e.dir, "freezes")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		e.reapFreeze(ctx, filepath.Join(dir, entry.Name()), heldSource)
	}
}

func (e *Engine) reapFreeze(ctx context.Context, path, heldSource string) {
	var record FreezeRecord
	if readJSON(path, &record) != nil || record.APIVersion != freezeAPIVersion {
		return
	}
	if processAlive(record.WatchdogPID) || processAlive(record.BortPID) {
		return
	}
	if record.SourceProject == "" {
		// Records from before SourceProject existed; the capture knows it.
		capture, _, _ := e.readCapture(record.CaptureID)
		record.SourceProject = capture.SourceProject
	}
	if heldSource == "" || record.SourceProject != heldSource {
		lock, err := tryLock(e.lockPath("source-"+record.SourceProject), true)
		if err != nil {
			return
		}
		defer lock.Release()
		// Whoever held the lock may have settled the record.
		if readJSON(path, &record) != nil {
			return
		}
	}
	e.emit(Event{Event: "phase", Phase: "reap", Capture: record.CaptureID, Message: "cleaning up after the interrupted capture " + record.CaptureID})
	// One pass only: a fork command must not stall on a daemon the record's
	// own watchdog already retried.
	pending := thaw(ctx, e.docker, record.Containers, io.Discard, 1)
	settleFreeze(path, record, pending, terminateSessions(ctx, e.docker, record, e.dir, io.Discard))
	if len(pending) > 0 {
		e.emit(Event{Event: "phase", Phase: "reap", Capture: record.CaptureID, Message: "could not resume " + strings.Join(pending, ", ") + "; the next fork command tries again"})
	}
}

// orphanedPauseDelay is how long a pause already sent may take to land.
const orphanedPauseDelay = 2 * time.Second

// watchdogThawAttempts gives each of the watchdog's passes about four minutes of retries.
const watchdogThawAttempts = 8

var errWatchdogThawed = errors.New("the freeze watchdog thawed the writers before the copy finished, so the capture is not aligned; raise --max-freeze or reduce the data copied during the freeze")
