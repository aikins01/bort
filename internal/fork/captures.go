//go:build !windows

package fork

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// CaptureView is one row of `bort captures`.
type CaptureView struct {
	ID            string    `json:"id"`
	SourceProject string    `json:"sourceProject"`
	Status        string    `json:"status"`
	Implicit      bool      `json:"implicit"`
	FrozenAt      time.Time `json:"frozenAt,omitempty"`
	AgeSeconds    int64     `json:"ageSeconds,omitempty"`
	FreezeMs      int64     `json:"freezeMs,omitempty"`
	SizeBytes     int64     `json:"sizeBytes,omitempty"`
	Reflink       bool      `json:"reflink"`
	Forks         int       `json:"forks"`
	Error         string    `json:"error,omitempty"`
}

func (e *Engine) Captures(ctx context.Context) ([]CaptureView, error) {
	records, err := e.listCaptures()
	if err != nil {
		return nil, err
	}
	views := []CaptureView{}
	for _, record := range records {
		refs, err := e.captureRefs(ctx, record.ID)
		if err != nil {
			return nil, err
		}
		view := CaptureView{ID: record.ID, SourceProject: record.SourceProject, Status: record.Status, Implicit: record.Implicit, FreezeMs: record.FreezeMs, SizeBytes: record.SizeBytes, Reflink: record.Reflink, Forks: len(refs), Error: record.Error}
		if !record.FrozenAt.IsZero() {
			view.FrozenAt = record.FrozenAt
			view.AgeSeconds = int64(e.now().Sub(record.FrozenAt).Seconds())
		}
		views = append(views, view)
	}
	return views, nil
}

// Prune removes every recorded capture no fork uses, including failed ones. A
// capture still being taken or cloned is skipped, because its lock is held.
// Capture volumes without a record here are left to PruneOrphans, because
// another state directory on the same Docker engine may be using them.
func (e *Engine) Prune(ctx context.Context) ([]string, error) {
	var removed []string
	var failed []error
	err := e.withEngineLock(ctx, func() error {
		records, err := e.listCaptures()
		if err != nil {
			return err
		}
		for _, record := range records {
			if refs, err := e.captureRefs(ctx, record.ID); err != nil || len(refs) > 0 {
				if err != nil {
					return pruneError(append(failed, err))
				}
				continue
			}
			if record.Status == captureCapturing && e.sourceBusy(record.SourceProject) {
				continue
			}
			lock, err := tryLock(e.lockPath("capture-"+record.ID), true)
			if err != nil {
				continue
			}
			if err := e.deleteCapture(ctx, record); err != nil {
				failed = append(failed, err)
			} else {
				removed = append(removed, record.ID)
			}
			lock.Release()
		}
		return pruneError(failed)
	})
	return removed, err
}

// captureLabels mark a capture's volumes with the machine and state directory
// that record it, so that Orphans can say where a capture came from.
func (e *Engine) captureLabels(id string) map[string]string {
	host, _ := os.Hostname()
	return map[string]string{labelCapture: id, labelCaptureOwner: host + ":" + e.dir}
}

// OrphanView is one row of `bort captures prune --orphans`.
type OrphanView struct {
	ID string `json:"id"`
	// Owner is the machine and state directory that made the capture, empty
	// when an older build did.
	Owner string `json:"owner,omitempty"`
	// Blocked says why Bort will not remove the capture.
	Blocked string `json:"blocked,omitempty"`
}

// Orphans lists the captures on this engine that Bort finds no record of, in
// this state directory or the one in their owner label. One whose record cannot
// be checked is listed as blocked. Having no record does not prove they are
// unused: the named directory may have moved, be on an unmounted disk, or
// belong to another machine or container, and older builds named none. Only the
// user can tell, so nothing removes them unasked.
func (e *Engine) Orphans(ctx context.Context) ([]OrphanView, error) {
	// A capture's record is written before its volumes, so listing the volumes
	// first never mistakes a new capture for an orphan.
	owners, err := e.captureOwners(ctx)
	if err != nil {
		return nil, err
	}
	orphans := []OrphanView{}
	for _, id := range sortedKeys(owners) {
		orphan, recordedIn, err := e.checkOrphan(ctx, id, owners[id])
		if err != nil {
			return nil, err
		}
		if recordedIn == "" {
			orphans = append(orphans, orphan)
		}
	}
	return orphans, nil
}

// PruneOrphans removes the named orphans and returns the ones it removed.
func (e *Engine) PruneOrphans(ctx context.Context, ids []string) ([]string, error) {
	var removed []string
	err := e.withEngineLock(ctx, func() error {
		owners, err := e.captureOwners(ctx)
		if err != nil {
			return err
		}
		var failed []error
		seen := map[string]bool{}
		for _, id := range ids {
			if seen[id] {
				continue
			}
			seen[id] = true
			owner, ok := owners[id]
			if !ok {
				failed = append(failed, fmt.Errorf("no volumes of a capture %s on this Docker engine; run `bort captures prune --orphans` to list the orphaned ones", id))
				continue
			}
			// Checked right before its removal, because removing the ones
			// before it can take long enough for a fork to start using it.
			orphan, recordedIn, err := e.checkOrphan(ctx, id, owner)
			switch {
			case err != nil:
				failed = append(failed, fmt.Errorf("check capture %s: %w", id, err))
			case recordedIn != "":
				failed = append(failed, fmt.Errorf("capture %s was kept: it is not orphaned, %s records it", id, recordedIn))
			case orphan.Blocked != "":
				failed = append(failed, fmt.Errorf("capture %s was kept: %s", id, orphan.Blocked))
			default:
				if err := e.removeCaptureResources(ctx, id); err != nil {
					failed = append(failed, fmt.Errorf("remove capture %s: %w", id, err))
				} else {
					removed = append(removed, id)
				}
			}
		}
		return pruneError(failed)
	})
	return removed, err
}

// captureOwners returns the owner label of every capture with a volume on this
// engine.
func (e *Engine) captureOwners(ctx context.Context) (map[string]string, error) {
	out, err := e.docker.Output(ctx, "volume", "ls", "--filter", "label="+labelCapture, "--format", `{{.Label "bort.capture"}} {{json (.Label "bort.capture.owner")}}`)
	if err != nil {
		return nil, err
	}
	owners := map[string]string{}
	for _, line := range trimLines(out) {
		id, quoted, _ := strings.Cut(line, " ")
		var owner string
		if err := json.Unmarshal([]byte(quoted), &owner); err != nil {
			return nil, fmt.Errorf("read the owner of capture %s: %w", id, err)
		}
		owners[id] = owner
	}
	return owners, nil
}

// checkOrphan returns the state directory that records a capture, or what
// keeps the capture from being removed when none does.
func (e *Engine) checkOrphan(ctx context.Context, id, owner string) (orphan OrphanView, recordedIn string, err error) {
	orphan = OrphanView{ID: id, Owner: owner}
	dirs := []string{e.dir}
	if _, dir, ok := strings.Cut(owner, ":"); ok {
		dirs = append(dirs, dir)
	}
	for _, dir := range dirs {
		_, err := os.Stat(filepath.Join(dir, "captures", id, "capture.json"))
		if err == nil {
			return orphan, dir, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			orphan.Blocked = fmt.Sprintf("its record cannot be checked: %v", err)
		}
	}
	refs, err := e.captureRefs(ctx, id)
	if err != nil {
		return orphan, "", err
	}
	if len(refs) > 0 {
		orphan.Blocked = "used by fork " + strings.Join(sortedKeys(refs), ", ")
	}
	return orphan, "", nil
}

// pruneError reports every capture a prune could not remove under one code.
func pruneError(failed []error) error {
	if len(failed) == 0 {
		return nil
	}
	return refuse("prune_incomplete", "%v", errors.Join(failed...))
}

// deleteCapture removes a capture's Docker resources, then its record. The
// caller holds the capture's lock exclusively. The record outlives anything
// Docker could not remove, so a later prune finds it again, and it is marked
// failed first so that no fork clones what is left. A full disk can prevent
// that mark but must not stop the removal that frees it. When both fail, the
// record goes instead, which leaves an orphan that no fork can clone.
func (e *Engine) deleteCapture(ctx context.Context, record CaptureRecord) error {
	var markErr error
	if record.Status != captureFailed {
		record.Status, record.Error = captureFailed, "removal did not finish"
		markErr = e.writeCapture(record)
	}
	if err := e.removeCaptureResources(ctx, record.ID); err != nil {
		retry := "bort captures prune"
		if markErr != nil {
			dropErr := os.RemoveAll(e.captureDir(record.ID))
			if dropErr == nil {
				retry += " --orphans " + record.ID
			}
			err = errors.Join(err, markErr, dropErr)
		}
		return fmt.Errorf("remove capture %s: %w; run `%s` to retry", record.ID, err, retry)
	}
	if err := os.RemoveAll(e.captureDir(record.ID)); err != nil {
		return err
	}
	_ = os.Remove(e.lockPath("capture-" + record.ID))
	return nil
}

func (e *Engine) sourceBusy(project string) bool {
	lock, err := tryLock(e.lockPath("source-"+project), true)
	if err != nil {
		return true
	}
	lock.Release()
	return false
}
