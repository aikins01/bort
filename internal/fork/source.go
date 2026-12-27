//go:build !windows

package fork

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aikins01/bort/internal/analyzer"
	"github.com/aikins01/bort/internal/manifest"
	"github.com/aikins01/bort/internal/pgdump"
	"github.com/aikins01/bort/internal/source"
	"github.com/aikins01/bort/internal/source/localdocker"
)

const (
	kindWriter   = "writer"
	kindPostgres = "postgres"
	kindRedis    = "redis"
)

// sourceProject is a running compose project as the localdocker scanner and
// the analyzer see it.
type sourceProject struct {
	Name        string
	WorkingDir  string
	ConfigFiles []string
	EnvFiles    []string
	Services    map[string]*sourceService
	// externalUsers maps a volume name to projects outside this one that
	// mount it.
	externalUsers map[string][]string
	// anonymous holds volumes Docker created for a VOLUME or an unnamed
	// mount; forks start those fresh, as compose would.
	anonymous map[string]bool
}

type sourceService struct {
	Name        string
	ContainerID string
	ImageID     string
	Kind        string
	Status      string
	ConfigHash  string
	Env         map[string]string
	Mounts      []manifest.Mount
	// DataTarget is the mount holding a store's data, which the capture
	// replaces with a prepared volume. Empty for writers.
	DataTarget string
}

func (e *Engine) scan(ctx context.Context) (manifest.Manifest, error) {
	scanner := localdocker.NewScanner()
	scanner.Host = e.endpoint
	scanner.SkipVolumeSizes = true
	// The scan lists every container and volume and then inspects them, and
	// fails if one is removed in between, as those of other forks often are.
	for attempt := 1; ; attempt++ {
		m, err := scanner.Scan(ctx, source.ScanOptions{IncludeEnvValues: true})
		for _, warning := range m.Warnings {
			// Without volumes, writers outside the project go unnoticed.
			if err == nil && warning.Code == "docker.volume_inspect_failed" && strings.Contains(strings.ToLower(warning.Message), "no such") {
				err = errors.New(warning.Message)
			}
		}
		if err == nil || attempt == 10 || !strings.Contains(strings.ToLower(err.Error()), "no such") {
			return m, err
		}
	}
}

// findProjects returns the compose projects in m whose working directory is
// dir or, when within is true, a subdirectory of the same checkout.
func findProjects(m manifest.Manifest, dir string, within bool) ([]manifest.App, error) {
	var apps []manifest.App
	for _, app := range m.Apps {
		if !strings.HasPrefix(app.ID, "compose:") {
			continue
		}
		wd := realPath(app.Labels["com.docker.compose.project.working_dir"])
		match := wd == dir
		if within {
			var err error
			match, err = inCheckout(wd, dir)
			if err != nil {
				return nil, err
			}
		}
		if match {
			apps = append(apps, app)
		}
	}
	return apps, nil
}

func findProjectByName(m manifest.Manifest, name string) (manifest.App, bool) {
	for _, app := range m.Apps {
		if app.ID == "compose:"+name {
			return app, true
		}
	}
	return manifest.App{}, false
}

// classify builds the source model: running Postgres and Redis services are
// stores, every other running service is a writer, and any other database
// kind is refused.
func classify(m manifest.Manifest, app manifest.App) (*sourceProject, error) {
	project := &sourceProject{
		Name:          strings.TrimPrefix(app.ID, "compose:"),
		WorkingDir:    app.Labels["com.docker.compose.project.working_dir"],
		ConfigFiles:   splitList(app.Labels["com.docker.compose.project.config_files"]),
		EnvFiles:      splitList(app.Labels["com.docker.compose.project.environment_file"]),
		Services:      map[string]*sourceService{},
		externalUsers: map[string][]string{},
		anonymous:     map[string]bool{},
	}
	kinds := map[string]string{}
	var refused []string
	for _, store := range analyzer.AnalyzeAppInManifest(m, app).DataStores {
		switch store.Kind {
		case "postgres":
			kinds[store.Service] = kindPostgres
		case "redis":
			if store.Engine != "redis" {
				refused = append(refused, fmt.Sprintf("%s (%s)", store.Service, store.Engine))
				continue
			}
			kinds[store.Service] = kindRedis
		case "cache", "sqlite":
			// Paused with the writers and copied as files: memcached holds
			// nothing durable, and a paused SQLite file is crash-consistent.
		default:
			if serviceRunning(app, store.Service) {
				refused = append(refused, fmt.Sprintf("%s (%s)", store.Service, store.Label()))
			}
		}
	}
	if len(refused) > 0 {
		sort.Strings(refused)
		return nil, refuse("unsupported_store", "compose project %s runs data stores Bort cannot capture yet: %s; release 1 captures Postgres and Redis only", project.Name, strings.Join(refused, ", "))
	}
	for _, service := range app.Services {
		name := service.Labels["com.docker.compose.service"]
		if name == "" || service.Labels["com.docker.compose.oneoff"] == "True" {
			continue
		}
		if service.Status != "running" && service.Status != "paused" {
			continue
		}
		if existing := project.Services[name]; existing != nil {
			return nil, refuse("scaled_service", "service %s in %s runs more than one container; forks of scaled services are not supported yet", name, project.Name)
		}
		kind := kinds[name]
		if kind == "" {
			kind = kindWriter
		}
		env := map[string]string{}
		for _, variable := range service.Environment {
			env[variable.Name] = variable.Value
		}
		project.Services[name] = &sourceService{
			Name:        name,
			ContainerID: service.ID,
			ImageID:     service.ImageID,
			Kind:        kind,
			Status:      service.Status,
			ConfigHash:  service.Labels["com.docker.compose.config-hash"],
			Env:         env,
			Mounts:      service.Mounts,
		}
	}
	for _, volume := range m.Volumes {
		if _, ok := volume.Labels["com.docker.volume.anonymous"]; ok {
			project.anonymous[volume.Name] = true
		}
		for _, user := range volume.UsedBy {
			if user != app.Name {
				project.externalUsers[volume.Name] = append(project.externalUsers[volume.Name], user)
			}
		}
	}
	return project, nil
}

func serviceRunning(app manifest.App, name string) bool {
	for _, service := range app.Services {
		if service.Labels["com.docker.compose.service"] == name && service.Status == "running" {
			return true
		}
	}
	return false
}

// resolveStores finds where each store keeps its data: the mount holding
// PGDATA for Postgres, and the mount holding Redis's configured dir.
func (e *Engine) resolveStores(ctx context.Context, src *sourceProject) error {
	for _, service := range src.Services {
		switch service.Kind {
		case kindPostgres:
			service.DataTarget = service.pgDataTarget()
		case kindRedis:
			out, err := e.redis(ctx, service, "CONFIG", "GET", "dir")
			if err != nil {
				return fmt.Errorf("read the Redis data directory in %s: %w", service.Name, err)
			}
			lines := trimLines([]byte(out))
			if len(lines) != 2 {
				return fmt.Errorf("read the Redis data directory in %s: unexpected reply %q", service.Name, out)
			}
			service.DataTarget = service.mountTargetFor(lines[1])
		}
	}
	return nil
}

func (s *sourceService) pgCreds() pgdump.Creds { return pgdump.CredsFromEnv(s.Env) }

// pgDataTarget is the mount that holds PGDATA, which the official images set
// in the container environment.
func (s *sourceService) pgDataTarget() string {
	pgdata := s.Env["PGDATA"]
	if pgdata == "" {
		pgdata = "/var/lib/postgresql/data"
	}
	best := ""
	for _, mount := range s.Mounts {
		if (mount.Target == pgdata || isWithin(pgdata, mount.Target)) && len(mount.Target) > len(best) {
			best = mount.Target
		}
	}
	if best == "" {
		return pgdata
	}
	return best
}

// mountTargetFor returns the deepest mount containing path, or path itself
// when no mount holds it.
func (s *sourceService) mountTargetFor(path string) string {
	best := ""
	for _, mount := range s.Mounts {
		if (mount.Target == path || isWithin(path, mount.Target)) && len(mount.Target) > len(best) {
			best = mount.Target
		}
	}
	if best == "" {
		return path
	}
	return best
}

// renderedCompose is `docker compose config --format json`.
type renderedCompose map[string]any

// renderCompose renders the project's services, and with profiles also those
// behind a profile that is not active.
func (e *Engine) renderCompose(ctx context.Context, project, workingDir string, configFiles, envFiles []string, profiles bool, flags ...string) (renderedCompose, error) {
	args := composeArgs(project, workingDir, configFiles, envFiles)
	if profiles {
		args = append(args, "--profile", "*")
	}
	args = append(args, "config", "--format", "json")
	out, err := e.docker.Output(ctx, append(args, flags...)...)
	if err != nil {
		return nil, fmt.Errorf("render compose project %s: %w", project, err)
	}
	var rendered renderedCompose
	if err := json.Unmarshal(out, &rendered); err != nil {
		return nil, fmt.Errorf("parse rendered compose project %s: %w", project, err)
	}
	return rendered, nil
}

// checkDrift compares the hash compose computes for the definition on disk
// with the hash each running container was created from.
func (e *Engine) checkDrift(ctx context.Context, src *sourceProject) error {
	args := composeArgs(src.Name, src.WorkingDir, src.ConfigFiles, src.EnvFiles)
	out, err := e.docker.Output(ctx, append(args, "config", "--hash", "*")...)
	if err != nil {
		return fmt.Errorf("hash compose project %s: %w", src.Name, err)
	}
	hashes := map[string]string{}
	for _, line := range trimLines(out) {
		if service, hash, ok := strings.Cut(line, " "); ok {
			hashes[service] = strings.TrimSpace(hash)
		}
	}
	var drifted []string
	for _, name := range sortedKeys(src.Services) {
		if service := src.Services[name]; hashes[name] != service.ConfigHash {
			drifted = append(drifted, name)
		}
	}
	if len(drifted) > 0 {
		return refuse("compose_drift", "the compose files for %s no longer match the running containers (%s); run `docker compose up -d` or revert the change before forking", src.Name, strings.Join(drifted, ", "))
	}
	return nil
}

func composeArgs(project, workingDir string, configFiles, envFiles []string) []string {
	args := []string{"compose", "-p", project}
	if workingDir != "" {
		args = append(args, "--project-directory", workingDir)
	}
	for _, file := range configFiles {
		args = append(args, "-f", file)
	}
	for _, file := range envFiles {
		args = append(args, "--env-file", file)
	}
	return args
}

func splitList(value string) []string {
	var items []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}
	return items
}

func realPath(path string) string {
	if path == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

// isWithin reports whether path is strictly inside dir.
func isWithin(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, "../") && !filepath.IsAbs(rel)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
