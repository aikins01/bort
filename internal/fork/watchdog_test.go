//go:build !windows

package fork

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The test binary doubles as the watchdog and as a Bort process that arms
// it, so the test can kill a real parent.
func TestMain(m *testing.M) {
	switch os.Getenv("BORT_FORK_TEST_ROLE") {
	case "watchdog":
		_ = RunWatchdog(os.Args[len(os.Args)-1], os.Stdin, os.Stderr)
		os.Exit(0)
	case "parent":
		e := newEngine(nil, "", "", os.TempDir())
		e.watchdogArgs = func(path string) (string, []string) {
			return os.Args[0], []string{"-test.run=^$", path}
		}
		os.Setenv("BORT_FORK_TEST_ROLE", "watchdog")
		handle, err := e.armWatchdog(os.Args[len(os.Args)-1])
		if err != nil {
			fmt.Println("error", err)
			os.Exit(1)
		}
		fmt.Println(handle.pid())
		time.Sleep(time.Hour)
	}
	os.Exit(m.Run())
}

// startParent runs a Bort stand-in that arms a watchdog for the record and
// then waits to be killed. A fake docker on PATH logs what the watchdog
// runs.
func startParent(t *testing.T, record FreezeRecord) (*exec.Cmd, string, string) {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "docker.log")
	bin := filepath.Join(dir, "bin")
	os.MkdirAll(bin, 0o755)
	os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho \"$@\" >> "+logPath+"\n"), 0o755)
	recordPath := filepath.Join(dir, "freeze.json")
	if err := writeJSONAtomic(recordPath, record); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^$", recordPath)
	cmd.Env = append(os.Environ(), "BORT_FORK_TEST_ROLE=parent", "PATH="+bin+":"+os.Getenv("PATH"))
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.HasPrefix(line, "error") {
		t.Fatalf("parent did not arm the watchdog: %q %v", line, err)
	}
	return cmd, logPath, recordPath
}

func waitForLog(t *testing.T, path string, want ...string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		data, _ := os.ReadFile(path)
		found := 0
		for _, w := range want {
			if strings.Contains(string(data), w) {
				found++
			}
		}
		if found == len(want) {
			return string(data)
		}
		if time.Now().After(deadline) {
			t.Fatalf("fake docker log lacks %q:\n%s", want, data)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func testFreezeRecord(deadline time.Duration) FreezeRecord {
	return FreezeRecord{
		APIVersion: freezeAPIVersion,
		CaptureID:  "c-test",
		Endpoint:   "unix:///fake.sock",
		Containers: []string{"writer-a", "writer-b"},
		Backends:   []BackendSession{{Container: "pg-id", PID: 77, ApplicationName: "bort-capture-c-test", User: "app", Database: "shop"}},
		Deadline:   time.Now().Add(deadline),
	}
}

func TestWatchdogThawsAndEndsSessionsWhenBortIsKilled(t *testing.T) {
	parent, logPath, _ := startParent(t, testFreezeRecord(time.Hour))
	if err := parent.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	log := waitForLog(t, logPath, "unpause writer-a", "unpause writer-b", "pg_terminate_backend")
	if !strings.Contains(log, "pid = 77 AND application_name = 'bort-capture-c-test'") {
		t.Fatalf("session terminate does not filter on both PID and application_name:\n%s", log)
	}
	if strings.Index(log, "unpause") > strings.Index(log, "pg_terminate_backend") {
		t.Fatalf("writers must thaw before sessions end:\n%s", log)
	}
}

func TestWatchdogThawsAtTheDeadline(t *testing.T) {
	_, logPath, recordPath := startParent(t, testFreezeRecord(300*time.Millisecond))
	log := waitForLog(t, logPath, "unpause writer-a", "unpause writer-b")
	if strings.Contains(log, "pg_terminate_backend") {
		t.Fatalf("the deadline must not end sessions while Bort still runs:\n%s", log)
	}
	var record FreezeRecord
	if err := readJSON(recordPath, &record); err != nil || record.ThawedBy != "watchdog-deadline" {
		t.Fatalf("freeze record = %+v, %v; Bort must learn the watchdog thawed", record, err)
	}
}
