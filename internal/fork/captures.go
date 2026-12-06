//go:build !windows

package fork

import (
	"context"
	"os"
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

// Prune removes every capture no fork uses, including failed captures and
// capture volumes whose record is gone. A capture still being taken or
// cloned is skipped, because its lock is held.
func (e *Engine) Prune(ctx context.Context) ([]string, error) {
	var removed []string
	err := e.withEngineLock(ctx, func() error {
		records, err := e.listCaptures()
		if err != nil {
			return err
		}
		ids := map[string]bool{}
		for _, record := range records {
			ids[record.ID] = true
		}
		out, err := e.docker.Output(ctx, "volume", "ls", "--filter", "label="+labelCapture, "--format", `{{.Label "bort.capture"}}`)
		if err != nil {
			return err
		}
		for _, id := range trimLines(out) {
			ids[id] = true
		}
		for _, id := range sortedKeys(ids) {
			if refs, err := e.captureRefs(ctx, id); err != nil || len(refs) > 0 {
				if err != nil {
					return err
				}
				continue
			}
			record, ok, _ := e.readCapture(id)
			if ok && record.Status == captureCapturing && e.sourceBusy(record.SourceProject) {
				continue
			}
			lock, err := tryLock(e.lockPath("capture-"+id), true)
			if err != nil {
				continue
			}
			e.removeCaptureResources(ctx, id)
			_ = os.RemoveAll(e.captureDir(id))
			lock.Release()
			_ = os.Remove(e.lockPath("capture-" + id))
			removed = append(removed, id)
		}
		return nil
	})
	return removed, err
}

func (e *Engine) sourceBusy(project string) bool {
	lock, err := tryLock(e.lockPath("source-"+project), true)
	if err != nil {
		return true
	}
	lock.Release()
	return false
}
