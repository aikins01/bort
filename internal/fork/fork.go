//go:build !windows

package fork

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aikins01/bort/internal/analyzer"
	"github.com/aikins01/bort/internal/manifest"
	"github.com/aikins01/bort/internal/pgdump"
)

const (
	KindWorkspace = "workspace"
	KindStack     = "stack"

	StateAuto  = "auto"
	StateLive  = "live"
	StateEmpty = "empty"
)

// ExitBusy is the exit code for capture_busy and fork_busy, EX_TEMPFAIL from
// sysexits.
const ExitBusy = 75

// ForkOptions are the inputs of `bort fork`.
type ForkOptions struct {
	Name string
	// Path is the repository or compose project directory to fork.
	Path string
	// Project picks a compose project by name when several match Path.
	Project string
	// State is auto, live, empty or capture:<id>.
	State string
	// MaxCaptureAge lets a fork reuse a ready capture this young. Negative
	// means the default for the fork's kind.
	MaxCaptureAge         time.Duration
	MaxFreeze             time.Duration
	WaitTimeout           time.Duration
	AcceptExternalWriters bool
	// NoBuild runs the source's images instead of building the fork's code.
	NoBuild bool
	// Images replaces runtime images by service name. Other builds may still need their Dockerfiles.
	Images map[string]string
}

// View is what `bort fork` and `bort forks --json` report about one fork.
type View struct {
	Name      string         `json:"name"`
	Kind      string         `json:"kind"`
	Status    string         `json:"status"`
	Project   string         `json:"project"`
	State     StateInfo      `json:"state"`
	Workspace *WorkspaceView `json:"workspace,omitempty"`
	Services  []ServiceView  `json:"services"`
	Warnings  []string       `json:"warnings,omitempty"`
	Recorded  bool           `json:"recorded"`
}

type WorkspaceView struct {
	Path                 string `json:"path"`
	Branch               string `json:"branch"`
	Ahead                int    `json:"ahead"`
	Dirty                bool   `json:"dirty"`
	DiscardKeepsWorktree bool   `json:"discardKeepsWorktree"`
}

type ServiceView struct {
	Name    string      `json:"name"`
	Kind    string      `json:"kind,omitempty"`
	URL     string      `json:"url,omitempty"`
	Connect ConnectInfo `json:"connect"`
}

// ConnectInfo gives agents explicit connection details, because not every
// resolver maps *.localhost to loopback. Passwords are never included.
type ConnectInfo struct {
	Host       string `json:"host"`
	Port       int    `json:"port,omitempty"`
	HostHeader string `json:"hostHeader,omitempty"`
	User       string `json:"user,omitempty"`
	Database   string `json:"database,omitempty"`
}

// Fork creates a fork and starts it.
func (e *Engine) Fork(ctx context.Context, opts ForkOptions) (View, error) {
	if err := ValidateName(opts.Name); err != nil {
		return View{}, err
	}
	path, err := filepath.Abs(opts.Path)
	if err != nil {
		return View{}, err
	}
	path = realPath(path)
	if opts.State == "" {
		opts.State = StateAuto
	}
	captureRef, pinnedCapture := strings.CutPrefix(opts.State, "capture:")
	if !pinnedCapture && opts.State != StateAuto && opts.State != StateLive && opts.State != StateEmpty {
		return View{}, refuse("invalid_state", "--state must be auto, live, empty or capture:<id>, not %q", opts.State)
	}
	// Held until the fork runs or is rolled back. A build can take minutes, and
	// a discard in that time would remove files this command still uses.
	lock, err := e.lockFork(opts.Name)
	if err != nil {
		return View{}, err
	}
	defer lock.Release()
	if err := e.reserve(ctx, opts.Name); err != nil {
		return View{}, err
	}
	b := &forkBuild{e: e, opts: opts, path: path}
	view, err := b.run(ctx, captureRef, pinnedCapture)
	if err != nil {
		b.rollback(context.WithoutCancel(ctx))
		return View{}, err
	}
	return view, nil
}

func (e *Engine) lockFork(name string) (*fileLock, error) {
	lock, err := tryLock(e.lockPath("fork-"+name), true)
	if errors.Is(err, errLockBusy) {
		return nil, &Error{Code: "fork_busy", Message: fmt.Sprintf("another command is creating, rebuilding or discarding fork %s; stop it or wait for it", name), RetryAfterSeconds: 30, ExitCode: ExitBusy}
	}
	return lock, err
}

// reserve claims the fork name under the engine lock, so two concurrent
// forks never share one.
func (e *Engine) reserve(ctx context.Context, name string) error {
	return e.withEngineLock(ctx, func() error {
		if _, ok, err := e.readFork(name); err != nil || ok {
			if err != nil {
				return err
			}
			return refuse("fork_exists", "a fork named %s already exists; discard it or pick another name", name)
		}
		for _, kind := range []string{"container", "volume", "network"} {
			found, err := e.labelled(ctx, kind, labelFork+"="+name)
			if err != nil {
				return err
			}
			if len(found) > 0 {
				return refuse("fork_exists", "Docker still has %ss labelled %s=%s; run `bort discard %s` first", kind, labelFork, name, name)
			}
		}
		if images, err := e.forkImages(ctx, name); err != nil {
			return err
		} else if len(images) > 0 {
			return refuse("fork_exists", "Docker still has images named %s; run `bort discard %s` first", forkProject(name), name)
		}
		if _, err := os.Stat(e.forkDir(name)); err == nil {
			var reserved struct{ PID int }
			if readJSON(filepath.Join(e.forkDir(name), "reserved"), &reserved) == nil && processAlive(reserved.PID) {
				return refuse("fork_exists", "a fork named %s is being created by process %d", name, reserved.PID)
			}
			return refuse("fork_exists", "an interrupted fork named %s left files behind; run `bort discard %s` first", name, name)
		}
		if err := os.MkdirAll(filepath.Dir(e.forkDir(name)), 0o700); err != nil {
			return err
		}
		if err := os.Mkdir(e.forkDir(name), 0o700); err != nil {
			return err
		}
		return writeJSONAtomic(filepath.Join(e.forkDir(name), "reserved"), map[string]any{"pid": os.Getpid(), "at": e.now().UTC()})
	})
}

type forkBuild struct {
	e    *Engine
	opts ForkOptions
	path string
	// started is when the source was first scanned.
	started  time.Time
	record   ForkRecord
	capture  *CaptureRecord
	captured bool
	// captureLock is the capture's shared lock, held from choosing the
	// capture until its volumes are cloned, so garbage collection cannot
	// remove it in between.
	captureLock *fileLock
}

func (b *forkBuild) run(ctx context.Context, captureRef string, pinnedCapture bool) (View, error) {
	e := b.e
	name := b.opts.Name
	repo, current, err := checkoutRoots(ctx, b.path)
	if err != nil {
		return View{}, err
	}
	existing := current != repo
	if existing {
		parent := filepath.Dir(current)
		// Another engine or state directory may own this checkout, even
		// before its first fork record is written.
		managed := filepath.Base(current) == "worktree" && filepath.Base(filepath.Dir(parent)) == "forks" && strings.HasPrefix(filepath.Base(filepath.Dir(filepath.Dir(parent))), "engine-")
		if managed || isWithin(current, realPath(e.forkDir(""))) {
			return View{}, refuse("managed_worktree", "another fork can remove %s; run from the main checkout or a separate Git worktree", current)
		}
		rel, err := filepath.Rel(current, b.path)
		if err != nil {
			return View{}, err
		}
		b.path = filepath.Join(repo, rel)
	}
	kind := KindStack
	if repo != "" {
		kind = KindWorkspace
	}
	b.record = ForkRecord{APIVersion: forkAPIVersion, Name: name, Kind: kind, Project: forkProject(name), CreatedAt: e.now().UTC(), Endpoint: e.endpoint, EngineID: e.id}

	e.phase("discover", "looking for the running compose project")
	b.started = e.now()
	m, err := e.scan(ctx)
	if err != nil {
		return View{}, err
	}
	app, found, err := b.findSource(m, repo)
	if err != nil {
		return View{}, err
	}
	var src *sourceProject
	if found {
		if src, err = classify(m, app); err != nil {
			return View{}, err
		}
		if len(src.Services) == 0 {
			src = nil
		} else if err := e.resolveStores(ctx, src); err != nil {
			return View{}, err
		}
	}
	if kind == KindStack && src == nil {
		return View{}, refuse("no_running_stack", "no running compose project has its working directory at %s, and it is not a git repository; start the stack or fork from a repository", b.path)
	}

	// Decide where state comes from.
	maxAge := b.opts.MaxCaptureAge
	if maxAge < 0 {
		maxAge = 0
		if kind == KindWorkspace {
			maxAge = 10 * time.Minute
		}
	}
	state := StateInfo{}
	var candidates []CaptureRecord
	switch {
	case pinnedCapture:
		capture, lock, err := e.lockReadyCapture(captureRef)
		if err != nil {
			return View{}, err
		}
		b.capture, b.captureLock = capture, lock
		state = StateInfo{Source: "capture", CaptureID: capture.ID, Level: "aligned"}
	case b.opts.State == StateEmpty:
		state = StateInfo{Source: "empty", Reason: "requested with --state empty"}
	case src != nil:
		state = StateInfo{Source: "capture", Level: "aligned"}
	case b.opts.State == StateLive:
		return View{}, refuse("no_running_stack", "--state live needs a running compose project for %s", b.path)
	case existing:
		// A project started with -p need not be named after either checkout.
		captures, err := e.listCaptures()
		if err != nil {
			return View{}, err
		}
		for _, c := range captures {
			if c.Status != captureReady || e.now().Sub(c.FrozenAt) > maxAge {
				continue
			}
			match, err := inCheckout(c.SourceDir, repo)
			if err != nil {
				return View{}, err
			}
			if !match {
				continue
			}
			if len(candidates) > 0 {
				first := candidates[0]
				if first.SourceProject != c.SourceProject || first.SourceDir != c.SourceDir || !slices.Equal(first.ConfigFiles, c.ConfigFiles) || !slices.Equal(first.EnvFiles, c.EnvFiles) {
					return View{}, refuse("ambiguous_project", "different Compose inputs: %s (%s in %s, files %v, env %v) and %s (%s in %s, files %v, env %v); choose with --state capture:<id>", first.ID, first.SourceProject, first.SourceDir, first.ConfigFiles, first.EnvFiles, c.ID, c.SourceProject, c.SourceDir, c.ConfigFiles, c.EnvFiles)
				}
			}
			candidates = append(candidates, c)
		}
		if len(candidates) == 0 {
			return View{}, refuse("no_running_stack", "no running compose project or usable capture within %s for %s; start the main checkout's stack or pass --state empty", maxAge, repo)
		}
		state = StateInfo{Source: "capture", Level: "aligned"}
	}

	// Code and definition.
	workingDir, configFiles, envFiles := b.path, []string(nil), []string(nil)
	sourceName := ""
	if src != nil {
		workingDir, configFiles, envFiles, sourceName = src.WorkingDir, slices.Clone(src.ConfigFiles), slices.Clone(src.EnvFiles), src.Name
	} else if existing {
		definition := b.capture
		if len(candidates) > 0 {
			definition = &candidates[0]
		}
		if definition != nil {
			match, err := inCheckout(definition.SourceDir, repo)
			if err != nil {
				return View{}, err
			}
			if match {
				workingDir, sourceName = definition.SourceDir, definition.SourceProject
				configFiles, envFiles = slices.Clone(definition.ConfigFiles), slices.Clone(definition.EnvFiles)
			}
		}
	}
	if len(envFiles) == 0 {
		// Compose's own default, made absolute because the build runs in
		// another directory.
		for _, file := range splitList(os.Getenv("COMPOSE_ENV_FILES")) {
			if path, err := filepath.Abs(file); err == nil {
				envFiles = append(envFiles, path)
			}
		}
	}
	workspaceRoot := ""
	if kind == KindWorkspace {
		wt, branch := current, forkBranch(name)
		var base string
		if existing {
			b.record.APIVersion = linkedForkVersion
			e.phase("workspace", "using existing worktree "+wt)
			branch, err = git(ctx, wt, "rev-parse", "--abbrev-ref", "HEAD")
			if err != nil {
				return View{}, err
			}
			base, err = git(ctx, wt, "rev-parse", "HEAD")
		} else {
			wt = filepath.Join(e.forkDir(name), "worktree")
			e.phase("workspace", "creating worktree on branch "+branch)
			base, err = addWorktree(ctx, repo, wt, name)
		}
		if err != nil {
			return View{}, err
		}
		b.record.Workspace = &WorkspaceRecord{Repo: repo, Path: wt, Branch: branch, BaseCommit: base, Existing: existing}
		// Record the worktree at once, so discard can find it even if this
		// command is killed before the fork starts.
		if err := writeJSONAtomic(e.forkRecordPath(name), b.record); err != nil {
			return View{}, err
		}
		toWorktree := func(path string) string {
			if existing {
				return b.record.Workspace.linkedPath(ctx, path)
			}
			if real := realPath(path); real == repo || isWithin(real, repo) {
				rel, _ := filepath.Rel(repo, real)
				return filepath.Join(wt, rel)
			}
			return path
		}
		var copyCandidates []string
		for _, file := range append([]string{filepath.Join(workingDir, ".env")}, envFiles...) {
			if existing && isWithin(file, wt) {
				rel, _ := filepath.Rel(wt, file)
				file = filepath.Join(repo, rel)
			}
			// Compose skips a .env that is a directory, such as a Python
			// environment.
			if info, err := os.Stat(file); err != nil || info.IsDir() {
				continue
			}
			// Compose is given what a link leads to, and git may carry the
			// link without its target.
			copyCandidates = append(copyCandidates, file, realPath(file))
		}
		if src != nil && !existing {
			for _, service := range src.Services {
				for _, mount := range service.Mounts {
					// A store's data directory is replaced by its captured
					// volume, so copying it would be wasted and may be
					// unreadable.
					if mount.Type == "bind" && mount.Target != service.DataTarget {
						copyCandidates = append(copyCandidates, realPath(mount.Source))
					}
				}
			}
		}
		copied, err := b.record.Workspace.copyIgnored(ctx, copyCandidates)
		b.record.Workspace.CopiedPaths = copied
		if err != nil {
			return View{}, err
		}
		workingDir = toWorktree(workingDir)
		for i := range configFiles {
			configFiles[i] = toWorktree(configFiles[i])
		}
		for i := range envFiles {
			envFiles[i] = toWorktree(envFiles[i])
		}
		workspaceRoot = wt
		if dirty, _ := git(ctx, repo, "status", "--porcelain", "--untracked-files=no"); dirty != "" {
			b.record.Warnings = append(b.record.Warnings, "uncommitted changes in the main checkout are not carried into the worktree")
		}
	}
	if sourceName == "" && b.capture != nil {
		// The capture's volumes are matched by the names of its project.
		sourceName = b.capture.SourceProject
	}
	if sourceName == "" {
		// Compose names a project after its directory unless told otherwise,
		// and the worktree's directory has another name.
		if original, err := e.renderCompose(ctx, "", b.path, nil, nil, false); err == nil {
			sourceName, _ = original["name"].(string)
		}
	}
	if existing {
		// A normal render resolves env_file into values and loses the paths.
		// If Compose lacks this option, the normal render names missing files.
		definition, _ := e.renderCompose(ctx, sourceName, workingDir, configFiles, envFiles, true, "--no-env-resolution")
		services, _ := definition["services"].(map[string]any)
		var paths []string
		for _, name := range sortedKeys(services) {
			service, _ := services[name].(map[string]any)
			files, _ := service["env_file"].([]any)
			for _, entry := range files {
				file, _ := entry.(map[string]any)
				path, _ := file["path"].(string)
				path = unescapeCompose(path)
				if isWithin(path, current) {
					rel, _ := filepath.Rel(current, path)
					paths = append(paths, filepath.Join(repo, rel))
				}
			}
		}
		copied, err := b.record.Workspace.copyIgnored(ctx, paths)
		if err != nil {
			return View{}, err
		}
		b.record.Workspace.CopiedPaths = append(b.record.Workspace.CopiedPaths, copied...)
	}
	// A build can start from the image of a service behind a profile.
	rendered, err := e.renderCompose(ctx, sourceName, workingDir, configFiles, envFiles, kind == KindWorkspace)
	if err != nil && kind == KindWorkspace {
		problem := err
		if rendered, err = e.renderCompose(ctx, sourceName, workingDir, configFiles, envFiles, false); err == nil {
			b.record.Warnings = append(b.record.Warnings, fmt.Sprintf("services behind inactive profiles were ignored, so an image built from one may be older than the code: %v", problem))
		}
	}
	if err != nil {
		return View{}, err
	}
	if sourceName == "" {
		sourceName, _ = rendered["name"].(string)
	}
	b.record.SourceProject = sourceName
	if kind == KindStack {
		if err := e.checkDrift(ctx, src); err != nil {
			return View{}, err
		}
	}
	if state.Source == "" {
		// auto with no running stack: reuse a young ready capture, or start
		// empty and say why.
		capture := e.youngestCapture(sourceName, "", maxAge, time.Time{})
		var lock *fileLock
		if capture != nil && b.opts.State == StateAuto {
			capture, lock, err = e.lockReadyCapture(capture.ID)
			var problem *Error
			if errors.As(err, &problem) && problem.Code == "capture_incomplete" {
				return View{}, err
			}
		}
		if capture != nil && lock != nil {
			b.capture, b.captureLock = capture, lock
			state = StateInfo{Source: "capture", CaptureID: capture.ID, Level: "aligned"}
		} else {
			state = StateInfo{Source: "empty", Reason: fmt.Sprintf("no running compose project for %s and no capture newer than %s", b.path, maxAge)}
			if err != nil {
				state.Reason = fmt.Sprintf("no running compose project for %s, and its newest capture is unusable: %v", b.path, err)
			}
		}
	}

	// The fork's services, images, volumes and routes.
	var services []string
	kinds := map[string]string{}
	images := map[string]string{}
	if src != nil {
		for _, svc := range sortedKeys(src.Services) {
			services = append(services, svc)
			kinds[svc] = src.Services[svc].Kind
			images[svc] = src.Services[svc].ImageID
		}
	} else {
		services = defaultServices(rendered)
		kinds = renderedKinds(rendered, services, nil)
	}
	if len(candidates) > 0 {
		b.capture, b.captureLock, err = e.lockCompatibleCapture(candidates, rendered, services, kinds)
		if err != nil {
			return View{}, err
		}
		state.CaptureID = b.capture.ID
	}
	storeMounts := map[string]storeMount{}
	if state.Source == "capture" {
		stores := map[string]CaptureStore{}
		if b.capture != nil {
			for _, store := range b.capture.Stores {
				stores[store.Service] = store
			}
		}
		for _, svc := range services {
			store, captured := stores[svc]
			if captured && store.Kind != kinds[svc] {
				return View{}, refuse("store_mismatch", "capture %s has %s data for %s, but the service has changed; take a new capture with --state live", b.capture.ID, store.Kind, svc)
			}
			if kinds[svc] != kindPostgres && kinds[svc] != kindRedis {
				continue
			}
			if b.capture != nil && !captured {
				return View{}, refuse("capture_incomplete", "capture %s has no data for %s; take a new capture with --state live", b.capture.ID, svc)
			}
			target, pgdata := store.Target, store.PGData
			if existing && captured && target == "" {
				return View{}, refuse("incompatible_capture", "capture %s lacks a matching %s store for %s; select another capture or pass --state empty", b.capture.ID, kinds[svc], svc)
			}
			if existing && b.capture != nil && kinds[svc] == kindRedis && stores[svc].RedisDir == "" {
				return View{}, refuse("incompatible_capture", "capture %s predates Redis settings for %s; take a new capture from the main checkout", b.capture.ID, svc)
			}
			if src != nil {
				target = src.Services[svc].DataTarget
				pgdata = firstText(src.Services[svc].Env["PGDATA"], target)
			} else {
				images[svc] = store.ImageID
			}
			if kinds[svc] == kindRedis {
				pgdata = ""
			} else {
				pgdata = firstText(renderedEnv(rendered, svc)["PGDATA"], pgdata)
				if filepath.Clean(pgdata) != filepath.Clean(target) && !isWithin(pgdata, target) {
					return View{}, refuse("store_mismatch", "PGDATA for %s is outside mount %s; start the source with the new mount before forking", svc, target)
				}
			}
			storeMounts[svc] = storeMount{Target: target, Volume: "bort-store-" + svc, PGData: pgdata}
		}
	}
	replacements := renderedKinds(rendered, sortedKeys(b.opts.Images), b.opts.Images)
	for _, svc := range sortedKeys(b.opts.Images) {
		if _, ok := slices.BinarySearch(services, svc); !ok {
			return View{}, refuse("unknown_service", "--image names %s, which is not in this fork; choose one of %s", svc, strings.Join(services, ", "))
		}
		ref := b.opts.Images[svc]
		out, err := e.docker.Output(ctx, "image", "inspect", "--format", "{{.Id}}", "--", ref)
		if err != nil {
			return View{}, refuse("no_image", "cannot use %s for %s; pull or build the image locally first: %v", ref, svc, err)
		}
		id := strings.TrimSpace(string(out))
		// An ID or local alias can name the same image without identifying its engine.
		if existing && state.Source == "empty" && replacements[svc] == "" && (kinds[svc] == kindPostgres || kinds[svc] == kindRedis) {
			original := images[svc]
			if original == "" {
				if out, err := e.docker.Output(ctx, "image", "inspect", "--format", "{{.Id}}", "--", serviceImage(rendered, svc)); err == nil {
					original = strings.TrimSpace(string(out))
				}
			}
			if id == original {
				replacements[svc] = kinds[svc]
			}
		}
		if kinds[svc] == kindRedis && state.Source == "capture" && b.capture == nil && id != images[svc] {
			return View{}, refuse("store_mismatch", "Bort cannot verify Redis data on a different image; omit --image for %s", svc)
		}
		images[svc] = id
	}
	if existing {
		defs, _ := rendered["services"].(map[string]any)
		defined := renderedKinds(rendered, services, nil)
		var paths []string
		for _, svc := range services {
			def, _ := defs[svc].(map[string]any)
			isStore := kinds[svc] == kindRedis || kinds[svc] == kindPostgres || defined[svc] != "" || replacements[svc] != ""
			if isStore && def["volumes_from"] != nil {
				return View{}, refuse("volumes_from", "%s inherits mounts that can hide its data; declare the store's mounts directly", svc)
			}
			if store, ok := storeMounts[svc]; ok {
				for _, kind := range []string{"configs", "secrets"} {
					files, _ := def[kind].([]any)
					for _, entry := range files {
						file, _ := entry.(map[string]any)
						target, _ := file["target"].(string)
						if target == "" {
							target, _ = file["source"].(string)
						}
						if kind == "secrets" && !filepath.IsAbs(target) {
							target = filepath.Join("/run/secrets", target)
						}
						target = filepath.Join("/", target)
						if target == store.Target || isWithin(target, store.Target) {
							return View{}, refuse("overlapping_mount", "%s mounts %s at %s over captured data; remove that mount", svc, kind, target)
						}
					}
				}
				tmpfs, _ := def["tmpfs"].([]any)
				for _, entry := range tmpfs {
					target, _, _ := strings.Cut(fmt.Sprint(entry), ":")
					if filepath.Clean(target) == store.Target || isWithin(target, store.Target) {
						return View{}, refuse("overlapping_mount", "%s mounts tmpfs at %s over captured data; remove that mount", svc, target)
					}
				}
			}
			mounts, _ := def["volumes"].([]any)
			for _, entry := range mounts {
				mount, _ := entry.(map[string]any)
				target, _ := mount["target"].(string)
				if store, ok := storeMounts[svc]; ok && isWithin(target, store.Target) {
					return View{}, refuse("overlapping_mount", "%s mounts %s inside its captured data at %s; remove the nested mount", svc, target, store.Target)
				}
				path, _ := mount["source"].(string)
				path = unescapeCompose(path)
				if mount["type"] == "bind" && state.Source == "empty" && isStore && mount["read_only"] != true {
					return View{}, refuse("writable_bind", "%s mounts %s writable; use a named volume for an empty store", svc, path)
				}
				if mount["type"] == "bind" && mount["target"] != storeMounts[svc].Target && isWithin(path, current) {
					rel, _ := filepath.Rel(current, path)
					paths = append(paths, filepath.Join(repo, rel))
				}
			}
		}
		copied, err := b.record.Workspace.copyIgnored(ctx, paths)
		if err != nil {
			return View{}, err
		}
		b.record.Workspace.CopiedPaths = append(b.record.Workspace.CopiedPaths, copied...)
	}
	// A stack fork has no worktree to build from.
	builds, err := planBuilds(rendered, name, services, storeMounts, images, b.opts.Images, b.opts.NoBuild || kind == KindStack)
	if err != nil {
		return View{}, err
	}
	b.record.Warnings = append(b.record.Warnings, builds.warnings()...)
	volumes := map[string]string{}
	for _, svc := range services {
		for key, target := range serviceVolumeKeys(rendered, svc) {
			if store, ok := storeMounts[svc]; ok && store.Target == target {
				continue
			}
			volumes[key] = "bort-fork-" + name + "-" + rand.Text()
		}
	}
	for svc, store := range storeMounts {
		if _, exists := volumes[store.Volume]; exists {
			return View{}, refuse("store_mismatch", "volume %s conflicts with the fork's data volume for %s", store.Volume, svc)
		}
		volumes[store.Volume] = "bort-fork-" + name + "-" + rand.Text()
	}
	// Linked worktrees check binds against both images before selecting routes.
	if existing && state.Source == "empty" {
		for svc := range b.opts.Images {
			kinds[svc] = replacements[svc]
		}
	}
	routes := planRoutes(rendered, services, kinds)
	for i := range routes {
		if routes[i].Kind != kindPostgres {
			continue
		}
		creds := renderedPgCreds(rendered, routes[i].Name)
		routes[i].User, routes[i].Database = creds.User, creds.Database
	}
	plan := rewritePlan{Fork: name, SourceProject: sourceName, Services: services, Images: images, Volumes: volumes, StoreMounts: storeMounts, WorkspaceRoot: workspaceRoot, ExistingWorktree: existing, Routes: routes, DockerSockets: e.dockerSockets(), Platform: e.platform}
	compose, err := rewriteCompose(rendered, plan)
	if err != nil {
		return View{}, err
	}

	// Build before the capture, so a broken build never pauses the source.
	if ws := b.record.Workspace; ws != nil && len(builds.Build) > 0 {
		mapPath := forkPaths(ws.Repo, ws.Path, e.dir)
		if ws.Existing {
			mapPath = func(path string) string {
				mapped := ws.linkedPath(ctx, unescapeCompose(path))
				return strings.ReplaceAll(mapped, "$", "$$")
			}
		}
		build, warnings, err := buildFile(rendered, name, builds.Build, mapPath)
		if err != nil {
			return View{}, err
		}
		b.record.Warnings = append(b.record.Warnings, append(warnings, sharedContexts(build, ws.Repo)...)...)
		if err := copyBuildSecrets(ctx, ws, build); err != nil {
			return View{}, err
		}
		// If this command is killed during the build, discard must know
		// which files in the worktree are copies.
		if err := writeJSONAtomic(e.forkRecordPath(name), b.record); err != nil {
			return View{}, err
		}
		buildPath := filepath.Join(e.forkDir(name), "build.json")
		if err := writeJSONAtomic(buildPath, build); err != nil {
			return View{}, err
		}
		hint := "To run the source's images instead, pass --no-build."
		if src == nil {
			hint = "To run the project's existing images instead, start it and pass --no-build."
		}
		note := "The worktree holds only committed files and the ignored ones Bort copies."
		if existing {
			note = ""
		}
		if err := e.buildImages(ctx, name, buildPath, ws.Path, workingDir, envFiles, sortedKeys(build["services"].(map[string]any)), note, hint); err != nil {
			return View{}, err
		}
	}

	// State: capture or join, then clone under the capture's shared lock.
	if state.Source == "capture" && b.capture == nil {
		capture, lock, joined, err := b.captureOrJoin(ctx, src, maxAge)
		if err != nil {
			return View{}, err
		}
		b.capture, b.captureLock = capture, lock
		b.captured = !joined
		state.CaptureID = capture.ID
	}
	defer b.captureLock.Release()
	b.record.State = state
	b.record.Volumes = volumes
	b.record.Services = routes
	composePath := filepath.Join(e.forkDir(name), "compose.json")
	b.record.ComposeFile = composePath
	empty, err := e.cloneVolumes(ctx, rendered, plan, b.capture)
	if err != nil {
		return View{}, err
	}
	if len(empty) > 0 {
		b.record.Warnings = append(b.record.Warnings, fmt.Sprintf("capture %s has no data for %s, which started empty; a service may have been stopped when it was taken", b.capture.ID, strings.Join(empty, ", ")))
	}
	b.captureLock.Release()
	// Compose leaves the value of a secret read from the environment out of
	// what it renders, so it needs the env files again. It must not get the
	// project directory: a fork run from the worktree would then take this
	// fork for its source.
	if disabled, _ := strconv.ParseBool(os.Getenv("COMPOSE_DISABLE_ENV_FILE")); len(envFiles) == 0 && !disabled {
		path := filepath.Join(workingDir, ".env")
		// Compose skips a default .env that is a directory, such as a Python
		// environment, but refuses one it is given.
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			envFiles = []string{path}
		}
	}
	b.record.WorkingDir, b.record.EnvFiles = workingDir, envFiles
	if err := writeJSONAtomic(composePath, compose); err != nil {
		return View{}, err
	}
	// Keep interrupted restores discardable without advertising an aligned fork.
	pending := b.record
	for _, mount := range storeMounts {
		if mount.SystemID != "" {
			pending.State.Level, pending.ComposeFile = "unverified", ""
			pending.Services = nil
			pending.Warnings = append(slices.Clone(pending.Warnings), "Postgres restore verification has not finished; discard and retry if the fork was interrupted")
			break
		}
	}
	if err := writeJSONAtomic(e.forkRecordPath(name), pending); err != nil {
		return View{}, err
	}
	e.phase("start", "starting "+forkProject(name))
	if err := e.docker.Run(ctx, nil, nil, append(composeArgs(forkProject(name), "", []string{composePath}, envFiles), "up", "-d")...); err != nil {
		return View{}, fmt.Errorf("start the fork: %w", err)
	}
	for svc, mount := range storeMounts {
		if mount.SystemID == "" {
			continue
		}
		verify, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		out, err := e.docker.Output(verify, "ps", "-q", "--filter", "label="+labelFork+"="+name, "--filter", "label="+labelService+"="+svc)
		if err != nil {
			return View{}, fmt.Errorf("find restored Postgres %s: %w", svc, err)
		}
		if len(strings.Fields(string(out))) != 1 {
			return View{}, refuse("store_mismatch", "cannot find one running Postgres container for restored service %s", svc)
		}
		container := strings.TrimSpace(string(out))
		creds := pgdump.CredsFromEnv(renderedEnv(rendered, svc))
		creds.Database = "template1"
		if err := pgdump.WaitReady(verify, e.docker, container, creds, 2*time.Minute, 500*time.Millisecond); err != nil {
			return View{}, fmt.Errorf("start restored Postgres %s: %w", svc, err)
		}
		data, err := pgdump.Query(verify, e.docker, container, creds, e.dir, systemIDQuery)
		cancel()
		if err != nil {
			return View{}, fmt.Errorf("identify running Postgres %s: %w", svc, err)
		}
		if len(data) != 1 || data[0] != mount.SystemID {
			return View{}, refuse("store_mismatch", "Postgres %s started on a different cluster than the one restored at %s", svc, mount.PGData)
		}
	}
	if existing && b.capture != nil {
		for _, store := range b.capture.Stores {
			if store.Kind == kindRedis && kinds[store.Service] == kindRedis {
				if err := e.verifyRedis(ctx, name, store); err != nil {
					return View{}, err
				}
			}
		}
	}
	var started forkCompose
	if err := readJSON(composePath, &started); err != nil {
		return View{}, err
	}
	// A service missing from the fingerprints only restarts on the next
	// rebuild, so an image Docker failed to inspect needs no error here.
	b.record.Started, _ = e.startedImages(ctx, name, started)
	if err := writeJSONAtomic(e.forkRecordPath(name), b.record); err != nil {
		return View{}, err
	}
	_ = os.Remove(filepath.Join(e.forkDir(name), "reserved"))
	return e.view(ctx, b.record), nil
}

// dockerSockets lists the resolved endpoint's socket and the default one,
// as given and with symlinks resolved.
func (e *Engine) dockerSockets() []string {
	var sockets []string
	for _, path := range []string{strings.TrimPrefix(e.endpoint, "unix://"), "/var/run/docker.sock"} {
		sockets = append(sockets, filepath.Clean(path))
		if real := realPath(path); real != filepath.Clean(path) {
			sockets = append(sockets, real)
		}
	}
	return sockets
}

func (b *forkBuild) findSource(m manifest.Manifest, repo string) (manifest.App, bool, error) {
	if b.opts.Project != "" {
		app, ok := findProjectByName(m, b.opts.Project)
		if !ok {
			return manifest.App{}, false, refuse("project_not_found", "no compose project named %s is running", b.opts.Project)
		}
		return app, true, nil
	}
	apps, err := findProjects(m, firstText(repo, b.path), repo != "")
	if err != nil {
		return manifest.App{}, false, err
	}
	switch len(apps) {
	case 0:
		return manifest.App{}, false, nil
	case 1:
		return apps[0], true, nil
	}
	var names []string
	for _, app := range apps {
		names = append(names, strings.TrimPrefix(app.ID, "compose:"))
	}
	return manifest.App{}, false, refuse("ambiguous_project", "several compose projects run from %s (%s); pick one with --project", b.path, strings.Join(names, ", "))
}

// captureOrJoin waits for the source lock, then reuses a capture that covers
// src and froze after this command first scanned the source or within maxAge;
// otherwise it takes its own. It returns the capture's shared lock, taken
// before the source lock is released so garbage collection cannot remove the
// capture before the clone.
func (b *forkBuild) captureOrJoin(ctx context.Context, src *sourceProject, maxAge time.Duration) (*CaptureRecord, *fileLock, bool, error) {
	e := b.e
	waitCtx, cancel := context.WithTimeout(ctx, b.opts.WaitTimeout)
	defer cancel()
	sourceLock, err := waitLock(waitCtx, e.lockPath("source-"+src.Name), true, func() {
		e.emit(Event{Event: "waiting", Message: "another capture of " + src.Name + " is running; waiting to join it"})
	})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return nil, nil, false, &Error{Code: "capture_busy", Message: fmt.Sprintf("another capture of %s held the source lock for longer than --wait-timeout %s", src.Name, b.opts.WaitTimeout), RetryAfterSeconds: 30, ExitCode: ExitBusy}
		}
		return nil, nil, false, err
	}
	defer sourceLock.Release()
	if src, err = e.rescan(ctx, src); err != nil {
		return nil, nil, false, err
	}
	if capture := e.youngestCapture(src.Name, realPath(src.WorkingDir), maxAge, b.started); capture != nil && capture.covers(src) {
		if capture, lock, err := e.lockReadyCapture(capture.ID); err == nil {
			e.emit(Event{Event: "joined", Capture: capture.ID, Message: "using capture " + capture.ID})
			return capture, lock, true, nil
		}
	}
	capture, lock, err := e.capture(ctx, src, src.anonymous, captureOptions{MaxFreeze: b.opts.MaxFreeze, AcceptExternalWriters: b.opts.AcceptExternalWriters, Implicit: true})
	if err != nil {
		return nil, nil, false, err
	}
	return &capture, lock, false, nil
}

// A join needs matching Compose inputs, stores and named volumes. A capture
// taken while a store was stopped could otherwise start that store empty.
func (c *CaptureRecord) covers(src *sourceProject) bool {
	if !slices.Equal(c.ConfigFiles, src.ConfigFiles) || !slices.Equal(c.EnvFiles, src.EnvFiles) {
		return false
	}
	for name, service := range src.Services {
		if service.Kind != kindWriter && !slices.ContainsFunc(c.Stores, func(store CaptureStore) bool {
			return store.Service == name && store.ImageID == service.ImageID && store.Target == service.DataTarget &&
				(service.Kind != kindPostgres || store.PGData == firstText(service.Env["PGDATA"], service.DataTarget)) && (service.Kind != kindRedis || store.RedisDir != "")
		}) {
			return false
		}
	}
	for _, volume := range captureVolumes(src, src.anonymous, "") {
		if !slices.ContainsFunc(c.Volumes, func(captured CaptureVolume) bool { return captured.Source == volume.Source }) {
			return false
		}
	}
	return true
}

// rescan reads the source again just before it is captured or a capture of it
// is joined. The build and the wait for the source lock can take minutes. A
// writer that started since the first scan would not be paused, and another
// fork may have captured containers that replaced the ones scanned.
func (e *Engine) rescan(ctx context.Context, src *sourceProject) (*sourceProject, error) {
	m, err := e.scan(ctx)
	if err != nil {
		return nil, err
	}
	now := &sourceProject{}
	if app, ok := findProjectByName(m, src.Name); ok {
		if now, err = classify(m, app); err != nil {
			return nil, err
		}
	}
	if changed := changedServices(src, now); len(changed) > 0 {
		return nil, refuse("source_changed", "%s in %s started, stopped or was replaced while the fork was being prepared; fork again", strings.Join(changed, ", "), src.Name)
	}
	for name, service := range now.Services {
		service.DataTarget = src.Services[name].DataTarget
	}
	return now, nil
}

// changedServices names the services that do not run in the same container in
// both scans.
func changedServices(before, after *sourceProject) []string {
	changed := map[string]bool{}
	for name, service := range before.Services {
		if now := after.Services[name]; now == nil || now.ContainerID != service.ContainerID {
			changed[name] = true
		}
	}
	for name := range after.Services {
		if before.Services[name] == nil {
			changed[name] = true
		}
	}
	return sortedKeys(changed)
}

// lockReadyCapture takes a capture's shared lock and then confirms, under
// the lock, that the capture still exists and is ready.
func (e *Engine) lockReadyCapture(id string) (*CaptureRecord, *fileLock, error) {
	lock, err := tryLock(e.lockPath("capture-"+id), false)
	if err != nil {
		return nil, nil, &Error{Code: "capture_busy", Message: fmt.Sprintf("capture %s is being removed", id), RetryAfterSeconds: 5, ExitCode: ExitBusy}
	}
	capture, ok, err := e.readCapture(id)
	if err != nil || !ok || capture.Status != captureReady {
		lock.Release()
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, refuse("capture_not_found", "no ready capture %s on this Docker engine; run `bort captures` to list them", id)
	}
	for _, store := range capture.Stores {
		if store.Kind == kindPostgres && (len(store.Databases) == 0 || store.PGData == "") {
			lock.Release()
			return nil, nil, refuse("capture_incomplete", "capture %s lacks the Postgres database list or data directory; start the source project and fork with --state live --max-capture-age 0 to take a new one", id)
		}
	}
	return &capture, lock, nil
}

// Offline, compare candidates with the worktree definition before building or
// cloning. A more recent capture may have been taken with a service stopped.
func (e *Engine) lockCompatibleCapture(candidates []CaptureRecord, rendered renderedCompose, services []string, kinds map[string]string) (*CaptureRecord, *fileLock, error) {
	pgdata := map[string]string{}
	for svc, kind := range kinds {
		if kind == kindPostgres {
			pgdata[svc] = renderedEnv(rendered, svc)["PGDATA"]
		}
	}
	var firstErr, mismatch error
next:
	for _, candidate := range candidates {
		volumes := make(map[string]bool, len(candidate.Volumes))
		for _, v := range candidate.Volumes {
			volumes[v.Source] = true
		}
		stores := map[string]CaptureStore{}
		for _, store := range candidate.Stores {
			stores[store.Service] = store
		}
		for _, svc := range services {
			store := stores[svc]
			if store.Kind != kinds[svc] || (store.Kind == kindRedis && store.RedisDir == "") {
				continue next
			}
			if path := pgdata[svc]; path != "" && filepath.Clean(path) != filepath.Clean(store.Target) && !isWithin(path, store.Target) {
				if mismatch == nil {
					mismatch = refuse("no_running_stack", "PGDATA=%s for %s is outside capture %s's mount %s; choose a directory inside the mount or pass --state empty", path, svc, candidate.ID, store.Target)
				}
				continue next
			}
			for key, target := range serviceVolumeKeys(rendered, svc) {
				if target == store.Target {
					continue
				}
				name := composeVolumeName(rendered, key)
				if !volumes[name] {
					continue next
				}
			}
		}
		capture, lock, err := e.lockReadyCapture(candidate.ID)
		if err == nil {
			return capture, lock, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return nil, nil, firstErr
	}
	if mismatch != nil {
		return nil, nil, mismatch
	}
	return nil, nil, refuse("no_running_stack", "no recent capture matches the worktree's stores and volumes; match the main stack's mounts and capture again or pass --state empty")
}

// Live joins require a directory match. Offline forks from the main checkout
// retain project-name lookup, including captures made before SourceDir existed.
func (e *Engine) youngestCapture(project, dir string, maxAge time.Duration, since time.Time) *CaptureRecord {
	captures, err := e.listCaptures()
	if err != nil {
		return nil
	}
	for _, capture := range captures {
		if capture.SourceProject != project || (dir != "" && capture.SourceDir != dir) || capture.Status != captureReady {
			continue
		}
		if (!since.IsZero() && !capture.FrozenAt.Before(since)) || e.now().Sub(capture.FrozenAt) <= maxAge {
			c := capture
			return &c
		}
		return nil
	}
	return nil
}

// cloneVolumes copies prepared volumes unless the selected Postgres image
// or data layout changed. Image tags alone cannot tell us the major version.
func (e *Engine) cloneVolumes(ctx context.Context, rendered renderedCompose, plan rewritePlan, capture *CaptureRecord) (empty []string, err error) {
	name, volumes := plan.Fork, plan.Volumes
	sources := map[string]string{}
	restores := map[string]CaptureStore{}
	if capture != nil {
		byName := map[string]string{}
		for _, volume := range capture.Volumes {
			byName[volume.Source] = volume.Capture
		}
		for key := range volumes {
			if from := byName[composeVolumeName(rendered, key)]; from != "" {
				sources[key] = from
			}
		}
		for _, store := range capture.Stores {
			mount, ok := plan.StoreMounts[store.Service]
			if !ok {
				continue
			}
			image := plan.Images[store.Service]
			if image == store.ImageID && mount.Target == store.Target && store.PGData == mount.PGData {
				sources[mount.Volume] = store.Capture
				continue
			}
			if store.Kind != kindPostgres {
				return nil, refuse("store_mismatch", "Redis service %s needs the image and mount %s from capture %s; restore the original configuration or take a new capture with --state live --max-capture-age 0", store.Service, store.Target, capture.ID)
			}
			store.ImageID, store.Target, store.Capture = image, mount.Target, volumes[mount.Volume]
			store.PGData = mount.PGData
			restores[mount.Volume] = store
		}
		if plan.ExistingWorktree {
			for _, key := range sortedKeys(volumes) {
				if _, restoring := restores[key]; !restoring && sources[key] == "" {
					return nil, refuse("no_running_stack", "capture %s lacks volume %s required by this worktree; match the main stack's mounts and capture again or pass --state empty", capture.ID, key)
				}
			}
		}
		message := fmt.Sprintf("copying %d volume(s) and restoring %d Postgres server(s) from %s", len(sources), len(restores), capture.ID)
		if capture.SizeBytes > 0 {
			message += fmt.Sprintf(", about %s per fork", humanBytes(capture.SizeBytes))
		}
		e.emit(Event{Event: "cloning", Capture: capture.ID, Bytes: capture.SizeBytes, Message: message})
	}
	for _, key := range sortedKeys(volumes) {
		labels := map[string]string{labelFork: name}
		labels["bort.creation"] = rand.Text()
		if capture != nil {
			labels[labelForkCapture] = capture.ID
		}
		if err := e.createVolume(ctx, volumes[key], labels); err != nil {
			return nil, err
		}
		if store, ok := restores[key]; ok {
			e.phase("restore", "restoring "+store.Service+" from capture "+capture.ID+" on the fork's image")
			service := &sourceService{Name: store.Service, Env: renderedEnv(rendered, store.Service)}
			service.Env["PGDATA"] = store.PGData
			mount := plan.StoreMounts[store.Service]
			mount.Creation = labels["bort.creation"]
			if err := e.preparePostgres(ctx, e.forkDir(name), labelFork+"="+name, service, store, &mount); err != nil {
				return nil, fmt.Errorf("restore %s from capture %s: %w", store.Service, capture.ID, err)
			}
			plan.StoreMounts[store.Service] = mount
		} else if err := e.checkForkVolume(ctx, volumes[key], labels["bort.creation"]); err != nil {
			return nil, err
		} else if from := sources[key]; from != "" {
			if err := e.copyVolume(ctx, from, volumes[key], map[string]string{labelFork: name}); err != nil {
				return nil, fmt.Errorf("clone %s: %w", key, err)
			}
		} else if capture != nil {
			empty = append(empty, strings.TrimPrefix(key, "bort-store-"))
		}
	}
	return empty, nil
}

// Rollback removes only worktrees created by the failed fork.
func (b *forkBuild) rollback(ctx context.Context) {
	e := b.e
	e.removeStack(ctx, b.opts.Name, filepath.Join(e.forkDir(b.opts.Name), "compose.json"))
	if ws := b.record.Workspace; ws != nil {
		_ = removeWorktree(ctx, *ws)
	}
	b.captureLock.Release()
	_ = os.RemoveAll(e.forkDir(b.opts.Name))
	if b.capture != nil && b.captured {
		if _, err := e.gcCapture(ctx, b.capture.ID); err != nil {
			e.phase("rollback", err.Error())
		}
	}
}

func (e *Engine) removeStack(ctx context.Context, name, composePath string) {
	if _, err := os.Stat(composePath); err == nil {
		_ = e.docker.Run(ctx, nil, nil, "compose", "-p", forkProject(name), "-f", composePath, "down", "-v", "--remove-orphans", "-t", "10")
	}
	label := labelFork + "=" + name
	if ids, _ := e.labelled(ctx, "container", label); len(ids) > 0 {
		_, _ = e.docker.Output(ctx, append([]string{"rm", "-f", "-v"}, ids...)...)
	}
	if names, _ := e.labelled(ctx, "volume", label); len(names) > 0 {
		_, _ = e.docker.Output(ctx, append([]string{"volume", "rm", "-f"}, names...)...)
	}
	if ids, _ := e.labelled(ctx, "network", label); len(ids) > 0 {
		_, _ = e.docker.Output(ctx, append([]string{"network", "rm"}, ids...)...)
	}
	if images, _ := e.forkImages(ctx, name); len(images) > 0 {
		_, _ = e.docker.Output(ctx, append([]string{"image", "rm", "-f"}, images...)...)
	}
	// Images a rebuild replaced have no tag to find them by.
	if record, ok, _ := e.readFork(name); ok {
		e.removeUnused(ctx, record.Replaced)
	}
}

// DiscardResult reports what discard removed and what it kept.
type DiscardResult struct {
	Name             string `json:"name"`
	StackRemoved     bool   `json:"stackRemoved"`
	WorktreeKept     bool   `json:"worktreeKept"`
	ExistingWorktree bool   `json:"existingWorktree,omitempty"`
	Worktree         string `json:"worktree,omitempty"`
	Branch           string `json:"branch,omitempty"`
	Reason           string `json:"reason,omitempty"`
	CaptureRemoved   string `json:"captureRemoved,omitempty"`
	// CaptureError says why Bort could not check or remove the fork's
	// capture, which another fork may still use.
	CaptureError string `json:"captureError,omitempty"`
}

// Discard removes a fork's stack by label and its images by name. It deletes
// the worktree only when it holds nothing that exists nowhere else, unless
// forceWorktree. Capture volumes are never touched here, except by garbage
// collection of an implicit capture no fork uses any more.
func (e *Engine) Discard(ctx context.Context, name string, forceWorktree bool) (DiscardResult, error) {
	// Docker would read a wildcard in the name as other forks' images.
	if err := ValidateName(name); err != nil {
		return DiscardResult{}, err
	}
	lock, err := e.lockFork(name)
	if err != nil {
		return DiscardResult{}, err
	}
	defer lock.Release()
	record, ok, err := e.readFork(name)
	if err != nil {
		return DiscardResult{}, err
	}
	if ok && record.Endpoint != e.endpoint {
		return DiscardResult{}, refuse("engine_mismatch", "fork %s was created through %s, but Docker now points at %s; switch back before discarding", name, record.Endpoint, e.endpoint)
	}
	if !ok {
		found := false
		for _, kind := range []string{"container", "volume", "network"} {
			if ids, _ := e.labelled(ctx, kind, labelFork+"="+name); len(ids) > 0 {
				found = true
			}
		}
		if images, _ := e.forkImages(ctx, name); len(images) > 0 {
			found = true
		}
		if !found {
			if _, err := os.Stat(e.forkDir(name)); err != nil {
				return DiscardResult{}, refuse("fork_not_found", "no fork named %s on this Docker engine", name)
			}
		}
	}
	result := DiscardResult{Name: name, StackRemoved: true}
	captureID := record.State.CaptureID
	e.removeStack(ctx, name, filepath.Join(e.forkDir(name), "compose.json"))
	if ws := record.Workspace; ws != nil && ws.Existing {
		result.WorktreeKept, result.ExistingWorktree = true, true
		result.Worktree, result.Branch, result.Reason = ws.Path, ws.Branch, "Bort did not create this worktree"
	} else if ws != nil {
		status, err := inspectWorktree(ctx, *ws)
		if err != nil {
			return result, err
		}
		if reason := status.keepReason(); reason != "" && !forceWorktree {
			result.WorktreeKept, result.Worktree, result.Branch, result.Reason = true, ws.Path, ws.Branch, reason
			// Keep the record so a later discard can finish once the work
			// is pushed, but drop what it said about the removed stack.
			_ = os.Remove(record.ComposeFile)
			record.ComposeFile, record.Services, record.Volumes = "", nil, nil
			record.State = StateInfo{Source: "discarded", Reason: "the stack was discarded; the worktree was kept: " + reason}
			if err := writeJSONAtomic(e.forkRecordPath(name), record); err != nil {
				return result, err
			}
		} else if err := removeWorktree(ctx, *ws); err != nil {
			return result, err
		}
	}
	if !result.WorktreeKept || result.ExistingWorktree {
		if err := os.RemoveAll(e.forkDir(name)); err != nil {
			return result, err
		}
	}
	if captureID != "" {
		removed, err := e.gcCapture(ctx, captureID)
		if removed {
			result.CaptureRemoved = captureID
		}
		if err != nil {
			result.CaptureError = err.Error()
		}
	}
	return result, nil
}

// gcCapture removes an implicit capture once no fork record and no fork
// volume refers to it, and an exclusive lock proves no clone is running.
// Reference counts are derived, never stored.
func (e *Engine) gcCapture(ctx context.Context, id string) (removed bool, err error) {
	err = e.withEngineLock(ctx, func() error {
		capture, ok, err := e.readCapture(id)
		if err != nil || !ok || !capture.Implicit {
			return err
		}
		if refs, err := e.captureRefs(ctx, id); err != nil || len(refs) > 0 {
			return err
		}
		lock, err := tryLock(e.lockPath("capture-"+id), true)
		if err != nil {
			return nil
		}
		defer lock.Release()
		err = e.deleteCapture(ctx, capture)
		removed = err == nil
		return err
	})
	return removed, err
}

// captureRefs returns the forks that use a capture, from fork records and
// from fork volumes labelled with the capture.
func (e *Engine) captureRefs(ctx context.Context, id string) (map[string]bool, error) {
	records, err := e.listForkRecords()
	if err != nil {
		return nil, err
	}
	refs := map[string]bool{}
	for _, record := range records {
		if record.State.CaptureID == id {
			refs[record.Name] = true
		}
	}
	out, err := e.docker.Output(ctx, "volume", "ls", "--filter", "label="+labelForkCapture+"="+id, "--format", `{{.Label "bort.fork"}}`)
	if err != nil {
		return nil, err
	}
	for _, name := range trimLines(out) {
		refs[name] = true
	}
	return refs, nil
}

// List reports every fork on this engine: recorded ones, and unrecorded
// ones found by label or image name.
func (e *Engine) List(ctx context.Context) ([]View, error) {
	records, err := e.listForkRecords()
	if err != nil {
		return nil, err
	}
	views := []View{}
	seen := map[string]bool{}
	for _, record := range records {
		seen[record.Name] = true
		views = append(views, e.view(ctx, record))
	}
	var found []string
	for _, kind := range []string{"ps", "volume"} {
		args := []string{"ps", "-a", "--filter", "label=" + labelFork, "--format", `{{.Label "bort.fork"}}`}
		if kind == "volume" {
			args = []string{"volume", "ls", "--filter", "label=" + labelFork, "--format", `{{.Label "bort.fork"}}`}
		}
		out, err := e.docker.Output(ctx, args...)
		if err != nil {
			return nil, err
		}
		found = append(found, trimLines(out)...)
	}
	images, err := e.forkImages(ctx, "*")
	if err != nil {
		return nil, err
	}
	for _, image := range images {
		name, _, _ := strings.Cut(strings.TrimPrefix(image, forkProject("")), ":")
		found = append(found, name)
	}
	for _, name := range found {
		if !seen[name] {
			seen[name] = true
			views = append(views, View{Name: name, Kind: "unknown", Project: forkProject(name), Status: e.status(ctx, name), Services: []ServiceView{}})
		}
	}
	sort.Slice(views, func(i, j int) bool { return views[i].Name < views[j].Name })
	return views, nil
}

func (e *Engine) status(ctx context.Context, name string) string {
	out, err := e.docker.Output(ctx, "ps", "-a", "--filter", "label="+labelFork+"="+name, "--format", "{{.State}}")
	if err != nil {
		return "unknown"
	}
	states := trimLines(out)
	running := 0
	for _, state := range states {
		if state == "running" {
			running++
		}
	}
	switch {
	case len(states) == 0:
		return "stopped"
	case running == len(states):
		return "running"
	case running == 0:
		return "stopped"
	}
	return "partial"
}

func (e *Engine) view(ctx context.Context, record ForkRecord) View {
	view := View{Name: record.Name, Kind: record.Kind, Project: record.Project, State: record.State, Warnings: record.Warnings, Recorded: true, Services: []ServiceView{}}
	view.Status = e.status(ctx, record.Name)
	if record.State.Level == "unverified" {
		view.Status = "unverified"
	} else if record.ComposeFile == "" && record.Workspace != nil {
		view.Status = "worktree-only"
	}
	if view.State.CaptureID != "" {
		if capture, ok, _ := e.readCapture(view.State.CaptureID); ok && !capture.FrozenAt.IsZero() {
			view.State.AgeSeconds = int64(e.now().Sub(capture.FrozenAt).Seconds())
		}
	}
	if ws := record.Workspace; ws != nil {
		status, _ := inspectWorktree(ctx, *ws)
		view.Workspace = &WorkspaceView{Path: ws.Path, Branch: ws.Branch, Ahead: status.Ahead, Dirty: len(status.Dirty) > 0, DiscardKeepsWorktree: ws.Existing || status.keepReason() != ""}
	}
	ports := e.ingressPorts(ctx, record.Name)
	for _, service := range record.Services {
		port := ports[service.IngressPort]
		sv := ServiceView{Name: service.Name, Kind: service.Kind, Connect: ConnectInfo{Host: "127.0.0.1", Port: port}}
		if service.Entrypoint == httpEntrypoint {
			sv.Connect.HostHeader = hostname(service.Name, record.Name)
			if port > 0 {
				sv.URL = fmt.Sprintf("http://%s:%d", hostname(service.Name, record.Name), port)
			}
		} else {
			sv.Connect.User, sv.Connect.Database = service.User, service.Database
		}
		view.Services = append(view.Services, sv)
	}
	return view
}

// ingressPorts maps the ingress's container ports to the loopback ports
// Docker assigned.
func (e *Engine) ingressPorts(ctx context.Context, name string) map[int]int {
	ports := map[int]int{}
	out, err := e.docker.Output(ctx, "ps", "-q", "--filter", "label="+labelFork+"="+name, "--filter", "label="+labelService+"="+ingressService)
	if err != nil || len(trimLines(out)) == 0 {
		return ports
	}
	var inspected []struct {
		NetworkSettings struct {
			Ports map[string][]struct {
				HostIP   string `json:"HostIp"`
				HostPort string `json:"HostPort"`
			}
		}
	}
	if err := e.inspectJSON(ctx, &inspected, "inspect", trimLines(out)[0]); err != nil || len(inspected) == 0 {
		return ports
	}
	for spec, bindings := range inspected[0].NetworkSettings.Ports {
		container := toInt(strings.TrimSuffix(spec, "/tcp"))
		for _, binding := range bindings {
			if host := toInt(binding.HostPort); host > 0 {
				ports[container] = host
				break
			}
		}
	}
	return ports
}

// Use the requested image names because the pinned IDs carry no store names.
func renderedKinds(rendered renderedCompose, services []string, overrides map[string]string) map[string]string {
	defs, _ := rendered["services"].(map[string]any)
	app := manifest.App{}
	for _, name := range services {
		definition, _ := defs[name].(map[string]any)
		image, _ := definition["image"].(string)
		image = firstText(overrides[name], image)
		repo, _, _ := strings.Cut(familiarImage(image), "@")
		repo, _, _ = strings.Cut(repo, ":")
		if repo == "prometheuscommunity/postgres-exporter" || repo == "oliver006/redis_exporter" {
			continue
		}
		app.Services = append(app.Services, manifest.Service{Name: name, Image: image, Labels: map[string]string{"com.docker.compose.service": name}})
	}
	kinds := map[string]string{}
	for _, store := range analyzer.AnalyzeApp(app).DataStores {
		switch store.Kind {
		case "postgres":
			kinds[store.Service] = kindPostgres
		case "redis":
			kinds[store.Service] = kindRedis
		}
	}
	return kinds
}

type pgIdentity struct{ User, Database string }

func renderedEnv(rendered renderedCompose, service string) map[string]string {
	defs, _ := rendered["services"].(map[string]any)
	definition, _ := defs[service].(map[string]any)
	env := map[string]string{}
	if raw, ok := definition["environment"].(map[string]any); ok {
		for key, value := range raw {
			if value != nil {
				env[key] = unescapeCompose(fmt.Sprint(value))
			}
		}
	}
	return env
}

func renderedPgCreds(rendered renderedCompose, service string) pgIdentity {
	env := renderedEnv(rendered, service)
	user := firstText(env["PGUSER"], env["POSTGRES_USER"], "postgres")
	return pgIdentity{User: user, Database: firstText(env["PGDATABASE"], env["POSTGRES_DB"], user)}
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// Marshal is a helper for callers printing one JSON document.
func Marshal(value any) ([]byte, error) { return json.MarshalIndent(value, "", "  ") }
