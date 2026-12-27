//go:build !windows

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestForkRejectsInvalidImageFlags(t *testing.T) {
	for _, args := range [][]string{{"--image", "db"}, {"--image", "db="}, {"--image", "=postgres"}, {"--image", "db=postgres:17", "--image", "db=postgres:18"}} {
		err := runFork(context.Background(), args, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "--image") {
			t.Errorf("fork %v: %v, want an --image error", args, err)
		}
		var stdout bytes.Buffer
		var reply struct{ Error struct{ Code string } }
		err = runFork(context.Background(), append(args, "--json"), &stdout, io.Discard)
		if err == nil || json.Unmarshal(stdout.Bytes(), &reply) != nil || reply.Error.Code != "invalid_image" {
			t.Errorf("fork %v --json: %v, %s", args, err, stdout.String())
		}
	}
}

// capturesDocker is an engine whose capture volumes are the files in
// $VOLUMES. Removing c-stuck fails.
const capturesDocker = `#!/bin/sh
case "$*" in
version*) echo 28.0.0 ;;
info*) echo engine ;;
*bort.fork.capture*) ;;
"volume ls -q"*) id=${5##*=}; [ ! -e "$VOLUMES/$id" ] || echo "$id" ;;
"volume ls"*) for id in $(ls "$VOLUMES"); do echo "$id \"laptop:/gone\""; done ;;
"volume rm c-stuck") echo "volume is in use" >&2; exit 1 ;;
"volume rm"*) rm "$VOLUMES/$3" ;;
esac
`

func TestCapturesPruneOrphansRemovesOnlyNamedCaptures(t *testing.T) {
	bin, volumes, state := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(capturesDocker), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("DOCKER_HOST", "unix:///stub.sock")
	t.Setenv("BORT_STATE_DIR", state)
	t.Setenv("VOLUMES", volumes)
	for _, id := range []string{"c-a", "c-b", "c-own", "c-stuck"} {
		if err := os.WriteFile(filepath.Join(volumes, id), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Plain prune would remove this one, so --orphans must not run it.
	own := filepath.Join(state, "engine-engine", "captures", "c-own")
	if err := os.MkdirAll(own, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(own, "capture.json"), []byte(`{"apiVersion":"bort.capture/v1alpha1","id":"c-own","status":"ready"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	type document struct {
		Orphans []struct{ ID, Owner string }
		Removed []string
		Error   struct{ Code, Message string }
	}
	run := func(args ...string) (document, error) {
		t.Helper()
		var stdout bytes.Buffer
		runErr := runCaptures(context.Background(), append(args, "--json"), &stdout, io.Discard)
		var doc document
		if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
			t.Fatalf("captures %v printed %q: %v", args, stdout.String(), err)
		}
		return doc, runErr
	}
	left := func() string {
		names, err := filepath.Glob(filepath.Join(volumes, "*"))
		if err != nil {
			t.Fatal(err)
		}
		for i, name := range names {
			names[i] = filepath.Base(name)
		}
		return strings.Join(names, ",")
	}

	doc, err := run("prune", "--orphans")
	if err != nil || len(doc.Orphans) != 3 || doc.Orphans[0].ID != "c-a" || doc.Orphans[0].Owner != "laptop:/gone" {
		t.Fatalf("list = %+v, %v", doc, err)
	}
	if got := left(); got != "c-a,c-b,c-own,c-stuck" {
		t.Fatalf("listing orphans left only %s", got)
	}

	doc, err = run("prune", "--orphans", "c-a", "c-stuck")
	if err == nil || strings.Join(doc.Removed, ",") != "c-a" || doc.Error.Code != "prune_incomplete" || !strings.Contains(doc.Error.Message, "c-stuck") {
		t.Fatalf("partial failure = %+v, %v", doc, err)
	}
	if got := left(); got != "c-b,c-own,c-stuck" {
		t.Fatalf("captures left = %s", got)
	}

	if err := runCaptures(context.Background(), []string{"prune", "c-b"}, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "usage:") {
		t.Fatalf("prune with an ID but no --orphans = %v", err)
	}
	doc, err = run("prune")
	if err != nil || strings.Join(doc.Removed, ",") != "c-own" || left() != "c-b,c-stuck" {
		t.Fatalf("plain prune = %+v, %v, left %s", doc, err, left())
	}
}
