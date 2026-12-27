//go:build !windows

package fork

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
)

const (
	forkAPIVersion = "bort.fork/v1alpha1"
	// Older discard commands assume ownership of every recorded worktree.
	linkedForkVersion = "bort.fork/v1alpha2"
	captureAPIVersion = "bort.capture/v1alpha1"
	freezeAPIVersion  = "bort.freeze/v1alpha1"
)

// Docker is the source of truth for what a fork owns; records are an index
// that can be rebuilt from it. Labels mark everything but the images built for
// a fork, which are found by name (see forkImages).
const (
	labelFork          = "bort.fork"
	labelForkCapture   = "bort.fork.capture"
	labelSourceProject = "bort.fork.source-project"
	labelService       = "bort.service"
	labelCapture       = "bort.capture"
	labelCaptureOwner  = "bort.capture.owner"
)

// StateDir resolves where fork records live: $BORT_STATE_DIR, otherwise the
// platform's per-user state location.
func StateDir(env func(string) string, goos string) (string, error) {
	if dir := env("BORT_STATE_DIR"); dir != "" {
		return filepath.Abs(dir)
	}
	home := env("HOME")
	if home == "" {
		return "", errors.New("cannot resolve the Bort state directory: HOME is not set; set BORT_STATE_DIR")
	}
	if goos == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "bort"), nil
	}
	if xdg := env("XDG_STATE_HOME"); xdg != "" && filepath.IsAbs(xdg) {
		return filepath.Join(xdg, "bort"), nil
	}
	return filepath.Join(home, ".local", "state", "bort"), nil
}

func defaultStateDir() (string, error) {
	return StateDir(os.Getenv, runtime.GOOS)
}

// engineDir namespaces records by Docker engine, because switching between
// OrbStack and Docker Desktop changes which volumes exist.
func engineDir(stateDir, engineID string) string {
	return filepath.Join(stateDir, "engine-"+safeSegment(engineID))
}

var unsafeSegment = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func safeSegment(value string) string {
	return unsafeSegment.ReplaceAllString(value, "_")
}

var forkNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)

// ValidateName keeps fork names usable as a DNS label, a compose project
// suffix and a git branch component.
func ValidateName(name string) error {
	if !forkNamePattern.MatchString(name) {
		return &Error{Code: "invalid_name", Message: fmt.Sprintf("fork name %q must be 1-40 lowercase letters, digits or dashes, starting and ending with a letter or digit", name)}
	}
	return nil
}

// Error is a refusal or failure with a stable code that --json output and
// agents can match on.
type Error struct {
	Code              string `json:"code"`
	Message           string `json:"message"`
	RetryAfterSeconds int    `json:"retryAfterSeconds,omitempty"`
	ExitCode          int    `json:"-"`
}

func (e *Error) Error() string { return e.Message }

func refuse(code, format string, args ...any) error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// ForkRecord is fork.json.
type ForkRecord struct {
	APIVersion    string           `json:"apiVersion"`
	Name          string           `json:"name"`
	Kind          string           `json:"kind"`
	Project       string           `json:"project"`
	SourceProject string           `json:"sourceProject,omitempty"`
	CreatedAt     time.Time        `json:"createdAt"`
	Endpoint      string           `json:"endpoint"`
	EngineID      string           `json:"engineId"`
	State         StateInfo        `json:"state"`
	Workspace     *WorkspaceRecord `json:"workspace,omitempty"`
	ComposeFile   string           `json:"composeFile"`
	// WorkingDir is the project directory a rebuild builds in. EnvFiles are
	// the env files its build and restart need again, because compose leaves
	// secrets read from the environment out of what it renders.
	WorkingDir string   `json:"workingDir,omitempty"`
	EnvFiles   []string `json:"envFiles,omitempty"`
	// Started fingerprints, for each service that runs or mounts an image
	// built for the fork, the images it last started on. A rebuild restarts
	// the services whose images no longer match.
	Started map[string]string `json:"started,omitempty"`
	// Replaced lists images a rebuild replaced that Bort has not removed yet,
	// because a container still used them or the restart failed.
	Replaced []string          `json:"replaced,omitempty"`
	Services []ServiceRecord   `json:"services,omitempty"`
	Volumes  map[string]string `json:"volumes,omitempty"`
	Warnings []string          `json:"warnings,omitempty"`
}

type StateInfo struct {
	Source     string `json:"source"`
	CaptureID  string `json:"captureId,omitempty"`
	Level      string `json:"level,omitempty"`
	AgeSeconds int64  `json:"ageSeconds,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

type WorkspaceRecord struct {
	Existing    bool     `json:"existing,omitempty"`
	Repo        string   `json:"repo"`
	Path        string   `json:"path"`
	Branch      string   `json:"branch"`
	BaseCommit  string   `json:"baseCommit"`
	CopiedPaths []string `json:"copiedPaths,omitempty"`
}

// ServiceRecord says how the ingress reaches one fork service.
type ServiceRecord struct {
	Name string `json:"name"`
	Kind string `json:"kind,omitempty"`
	// Port is the service's own port; IngressPort is the ingress
	// entrypoint's container port that Docker publishes on loopback.
	Port        int    `json:"port"`
	Entrypoint  string `json:"entrypoint"`
	IngressPort int    `json:"ingressPort"`
	User        string `json:"user,omitempty"`
	Database    string `json:"database,omitempty"`
}

// CaptureRecord is capture.json.
type CaptureRecord struct {
	APIVersion    string          `json:"apiVersion"`
	ID            string          `json:"id"`
	SourceProject string          `json:"sourceProject"`
	SourceDir     string          `json:"sourceDir,omitempty"`
	ConfigFiles   []string        `json:"configFiles,omitempty"`
	EnvFiles      []string        `json:"envFiles,omitempty"`
	Status        string          `json:"status"`
	Implicit      bool            `json:"implicit"`
	CreatedAt     time.Time       `json:"createdAt"`
	FrozenAt      time.Time       `json:"frozenAt,omitempty"`
	FreezeMs      int64           `json:"freezeMs,omitempty"`
	Reflink       bool            `json:"reflink"`
	Volumes       []CaptureVolume `json:"volumes,omitempty"`
	Stores        []CaptureStore  `json:"stores,omitempty"`
	SizeBytes     int64           `json:"sizeBytes,omitempty"`
	Error         string          `json:"error,omitempty"`
}

const (
	captureCapturing = "capturing"
	captureReady     = "ready"
	captureFailed    = "failed"
)

// CaptureVolume maps a compose volume key to the sealed volume holding its
// copy.
type CaptureVolume struct {
	Key     string `json:"key"`
	Source  string `json:"source"`
	Capture string `json:"capture"`
}

// CaptureStore is one data store captured logically and prepared into a
// ready-to-start volume.
type CaptureStore struct {
	Service   string `json:"service"`
	Kind      string `json:"kind"`
	ImageID   string `json:"imageId"`
	Target    string `json:"target"`
	PGData    string `json:"pgData,omitempty"`
	RedisDir  string `json:"redisDir,omitempty"`
	RedisFile string `json:"redisFile,omitempty"`
	RedisAOF  bool   `json:"redisAOF,omitempty"`
	Capture   string `json:"capture"`
	// Dump is the Redis save, or the Postgres server's roles.
	Dump string `json:"dump,omitempty"`
	// Databases holds every database of a Postgres server.
	Databases []CaptureDatabase `json:"databases,omitempty"`
	WALLSN    string            `json:"walLsn,omitempty"`
	LastSave  int64             `json:"lastSave,omitempty"`
}

type CaptureDatabase struct {
	Name     string `json:"name"`
	Snapshot string `json:"snapshot"`
	Dump     string `json:"dump"`
	SHA256   string `json:"sha256,omitempty"`
}

// FreezeRecord is written before any container is paused, so a watchdog or
// a later command can always thaw what this capture froze.
type FreezeRecord struct {
	APIVersion string `json:"apiVersion"`
	CaptureID  string `json:"captureId"`
	// SourceProject names the source lock that guards these containers.
	SourceProject string           `json:"sourceProject"`
	Endpoint      string           `json:"endpoint"`
	Containers    []string         `json:"containers"`
	Backends      []BackendSession `json:"backends,omitempty"`
	Deadline      time.Time        `json:"deadline"`
	WatchdogPID   int              `json:"watchdogPid,omitempty"`
	// BortPID is the capturing process; a record is live while it or the
	// watchdog runs.
	BortPID  int    `json:"bortPid,omitempty"`
	ThawedBy string `json:"thawedBy,omitempty"`
}

// BackendSession names a capture's sessions on one Postgres server. The
// application_name holds the capture ID, so it matches no other session.
type BackendSession struct {
	Container       string `json:"container"`
	ApplicationName string `json:"applicationName"`
	User            string `json:"user"`
	Database        string `json:"database"`
}

func writeJSONAtomic(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func readJSON(path string, value any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}

func (e *Engine) forkDir(name string) string     { return filepath.Join(e.dir, "forks", name) }
func (e *Engine) captureDir(id string) string    { return filepath.Join(e.dir, "captures", id) }
func (e *Engine) freezePath(id string) string    { return filepath.Join(e.dir, "freezes", id+".json") }
func (e *Engine) forkRecordPath(n string) string { return filepath.Join(e.forkDir(n), "fork.json") }

func (e *Engine) readFork(name string) (ForkRecord, bool, error) {
	var record ForkRecord
	if err := readJSON(e.forkRecordPath(name), &record); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ForkRecord{}, false, nil
		}
		return ForkRecord{}, false, err
	}
	if record.APIVersion != forkAPIVersion && record.APIVersion != linkedForkVersion {
		return ForkRecord{}, false, fmt.Errorf("fork record %s has unsupported apiVersion %q", e.forkRecordPath(name), record.APIVersion)
	}
	if record.APIVersion == linkedForkVersion && (record.Workspace == nil || !record.Workspace.Existing) {
		return ForkRecord{}, false, fmt.Errorf("linked fork %s lacks its existing worktree record", name)
	}
	return record, true, nil
}

func (e *Engine) listForkRecords() ([]ForkRecord, error) {
	entries, err := os.ReadDir(filepath.Join(e.dir, "forks"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var records []ForkRecord
	for _, entry := range entries {
		record, ok, err := e.readFork(entry.Name())
		if err != nil {
			return nil, err
		}
		if ok {
			records = append(records, record)
		}
	}
	return records, nil
}

func (e *Engine) readCapture(id string) (CaptureRecord, bool, error) {
	var record CaptureRecord
	if err := readJSON(filepath.Join(e.captureDir(id), "capture.json"), &record); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return CaptureRecord{}, false, nil
		}
		return CaptureRecord{}, false, err
	}
	if record.APIVersion != captureAPIVersion {
		return CaptureRecord{}, false, fmt.Errorf("capture record %s has unsupported apiVersion %q", id, record.APIVersion)
	}
	return record, true, nil
}

func (e *Engine) writeCapture(record CaptureRecord) error {
	return writeJSONAtomic(filepath.Join(e.captureDir(record.ID), "capture.json"), record)
}

func (e *Engine) listCaptures() ([]CaptureRecord, error) {
	entries, err := os.ReadDir(filepath.Join(e.dir, "captures"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var records []CaptureRecord
	for _, entry := range entries {
		record, ok, err := e.readCapture(entry.Name())
		if err != nil {
			return nil, err
		}
		if ok {
			records = append(records, record)
		}
	}
	sort.Slice(records, func(i, j int) bool { return records[i].CreatedAt.After(records[j].CreatedAt) })
	return records, nil
}

func trimLines(out []byte) []string {
	var lines []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}
