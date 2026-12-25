//go:build !windows

package fork

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// pgMonitor watches one server for table locks that wait behind the capture.
// The app's own queries queue behind such a wait, so after blockedPolls polls
// in a row it ends the capture's sessions, which fails the capture. Postgres
// would not do this itself, even for a schema change that waits for the
// capture's session while pg_dump waits for the schema change.
type pgMonitor struct {
	session *pgSession
	stop    chan struct{}
	done    chan struct{}
	// kill ends the session's process, for a query that does not return.
	kill context.CancelFunc
	// blocked and lost are set before done closes, so they are read after
	// halt. lost is why the monitor could not go on watching.
	blocked bool
	lost    error
}

const (
	blockedPolls = 3
	// endSessionsTimeout bounds each attempt to end a capture's sessions.
	endSessionsTimeout = 30 * time.Second
)

func (e *Engine) startMonitor(ctx context.Context, session *pgSession, kill context.CancelFunc, backend BackendSession) *pgMonitor {
	m := &pgMonitor{session: session, stop: make(chan struct{}), done: make(chan struct{}), kill: kill}
	capture := "SELECT pid FROM pg_stat_activity WHERE application_name = " + quoteLiteral(backend.ApplicationName)
	watch := "SELECT count(*) FROM pg_locks WHERE NOT granted AND locktype = 'relation' AND pid NOT IN (" + capture + ") AND pg_blocking_pids(pid) && ARRAY(" + capture + ");"
	go func() {
		defer close(m.done)
		polls := 0
		for {
			select {
			case <-m.stop:
				return
			case <-time.After(e.monitorInterval):
			}
			if !m.blocked && m.lost == nil {
				rows, err := session.query(watch)
				switch {
				case err != nil:
					// Unwatched, the capture could block the app for as long
					// as its dumps take, so it ends here too.
					m.lost = err
				case len(rows) != 1:
					m.lost = fmt.Errorf("unexpected reply %q", rows)
				case rows[0] == "0":
					polls = 0
				default:
					polls++
					m.blocked = polls == blockedPolls
				}
			}
			if (m.blocked || m.lost != nil) && m.end(ctx, e, backend) == nil {
				return
			}
		}
	}()
	return m
}

// end ends the capture's other sessions over the monitor's own connection,
// because the queries that wait may have used up every free one, and opening
// another writes a password file, which a full disk prevents.
func (m *pgMonitor) end(ctx context.Context, e *Engine, backend BackendSession) error {
	if m.lost == nil {
		timer := time.AfterFunc(endSessionsTimeout, m.kill)
		defer timer.Stop()
		_, err := m.session.query(endSessionsSQL(backend) + ";")
		if err == nil {
			return nil
		}
		m.lost = err
	}
	return e.endSessions(ctx, backend)
}

// halt stops watching. It keeps the session for end, unless a query hangs; it
// then kills the session, and end opens a new one.
func (m *pgMonitor) halt() {
	select {
	case <-m.stop:
		return
	default:
	}
	close(m.stop)
	select {
	case <-m.done:
	case <-time.After(endSessionsTimeout):
		m.kill()
		<-m.done
	}
}

func (m *pgMonitor) close() {
	m.halt()
	m.session.close()
	m.kill()
}

// explain names the monitor's part in a failed capture. Call it after halt.
func (m *pgMonitor) explain(service string, err error) error {
	switch {
	case m.blocked:
		return refuse("capture_lock_timeout", "a schema change or another exclusive table lock in %s was waiting for the capture, so Bort stopped to let it through; fork again once it is done", service)
	case m.lost != nil && !errors.Is(err, errLockTimeout):
		return fmt.Errorf("%w; Bort ended the capture because it lost the session that watches for blocked queries in %s: %v", err, service, m.lost)
	}
	return err
}
