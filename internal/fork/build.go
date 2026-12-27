//go:build !windows

package fork

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// forkImage names the image a fork builds for a service. The service is the
// tag, because a tag may hold capitals and a fork name cannot hold a colon,
// so no two forks or services share one.
func forkImage(fork, service string) string { return forkProject(fork) + ":" + service }

// forkImages lists the images built for a fork, or for every fork when name
// is "*". It goes by name, not by label, because an image the user builds
// from a fork's image would inherit the label.
func (e *Engine) forkImages(ctx context.Context, name string) ([]string, error) {
	out, err := e.docker.Output(ctx, "image", "ls", "--filter", "reference="+forkProject(name)+":*", "--format", "{{.Repository}}:{{.Tag}}")
	if err != nil {
		return nil, err
	}
	return trimLines(out), nil
}

// buildPlan says which services to build and which run an older image.
type buildPlan struct {
	Build []string
	// Old names runtime images and image mounts skipped by --no-build.
	// OldStores names services whose captured data needs the source image.
	Old, OldStores []string
}

func serviceDefinition(rendered renderedCompose, service string) map[string]any {
	definitions, _ := rendered["services"].(map[string]any)
	definition, _ := definitions[service].(map[string]any)
	return definition
}

func buildDefinition(rendered renderedCompose, service string) map[string]any {
	build, _ := serviceDefinition(rendered, service)["build"].(map[string]any)
	return build
}

// familiarImage drops what Docker implies in an image name, so two spellings
// of one image compare equal.
func familiarImage(name string) string {
	name = strings.TrimPrefix(strings.TrimPrefix(name, "index.docker.io/"), "docker.io/")
	return strings.TrimSuffix(strings.TrimPrefix(name, "library/"), ":latest")
}

// imageBuilders maps each image name the project builds to the service that
// builds it, preferring one the fork runs.
func imageBuilders(rendered renderedCompose, running []string) map[string]string {
	definitions, _ := rendered["services"].(map[string]any)
	builders := map[string]string{}
	for _, service := range sortedKeys(definitions) {
		build := buildDefinition(rendered, service)
		if build == nil {
			continue
		}
		names := []string{serviceImage(rendered, service)}
		tags, _ := build["tags"].([]any)
		for _, tag := range tags {
			text, _ := tag.(string)
			names = append(names, familiarImage(text))
		}
		for _, name := range names {
			if other, taken := builders[name]; !taken || !slices.Contains(running, other) && slices.Contains(running, service) {
				builders[name] = service
			}
		}
	}
	return builders
}

// serviceImage is the image compose runs a service from.
func serviceImage(rendered renderedCompose, service string) string {
	name, _ := serviceDefinition(rendered, service)["image"].(string)
	if name == "" {
		project, _ := rendered["name"].(string)
		name = project + "-" + service
	}
	return familiarImage(name)
}

// planBuilds decides which services to build. Compose does not record which
// code an image was built from, so Bort cannot tell whether a service
// changed. Unless noBuild is set it builds every service except captured
// stores and explicit replacements. Other services can still need those
// builds as a base image or an image mount.
func planBuilds(rendered renderedCompose, fork string, services []string, stores map[string]storeMount, images, replacements map[string]string, noBuild bool) (buildPlan, error) {
	builders := imageBuilders(rendered, services)
	var plan buildPlan
	use := func(builder string) string {
		if !slices.Contains(plan.Build, builder) {
			plan.Build = append(plan.Build, builder)
		}
		return forkImage(fork, builder)
	}
	for _, service := range services {
		builder, built := builders[serviceImage(rendered, service)]
		hasBuild := buildDefinition(rendered, service) != nil
		if hasBuild {
			builder = service
		}
		_, store := stores[service]
		old := false
		switch {
		case !built || replacements[service] != "":
		case store:
			plan.OldStores = append(plan.OldStores, service)
		case !noBuild:
			images[service] = use(builder)
		case hasBuild && images[service] == "":
			return buildPlan{}, refuse("no_image", "--no-build runs the images of a running project, and %s has none; start the project or fork without --no-build", service)
		default:
			old = true
		}
		mounts, _ := serviceDefinition(rendered, service)["volumes"].([]any)
		for _, entry := range mounts {
			mount, _ := entry.(map[string]any)
			source, _ := mount["source"].(string)
			if builder, built := builders[familiarImage(source)]; mount["type"] == "image" && built {
				if noBuild {
					plan.Old = append(plan.Old, fmt.Sprintf("%s (mount %s)", service, source))
				} else {
					mount["source"] = use(builder)
				}
			}
		}
		if old {
			plan.Old = append(plan.Old, service)
		}
	}
	return plan, nil
}

func (p buildPlan) warnings() []string {
	var warnings []string
	if len(p.Old) > 0 {
		warnings = append(warnings, fmt.Sprintf("not built from the current code: %s; these images may be older", strings.Join(p.Old, ", ")))
	}
	if len(p.OldStores) > 0 {
		warnings = append(warnings, fmt.Sprintf("not built from the current code: %s; the fork uses the source's image for captured data", strings.Join(p.OldStores, ", ")))
	}
	return warnings
}

// buildFile returns a compose file that only builds: the given services and
// every service whose image they build on, each under the fork's own tag.
// Keeping it apart from the fork's compose file lets it hold services the
// fork does not run. toFork maps a path to where the fork reads it. The
// warnings name builds that may still use code older than the fork's.
func buildFile(rendered renderedCompose, fork string, services []string, toFork func(string) string) (file map[string]any, warnings []string, err error) {
	builders := imageBuilders(rendered, services)
	out := map[string]any{}
	secrets := map[string]any{}
	var add func(service string, users []string) error
	add = func(service string, users []string) error {
		if out[service] != nil {
			return nil
		}
		source := buildDefinition(rendered, service)
		if source == nil {
			return refuse("build_context", "%s builds on service %s, which has no build section Bort can read", users[len(users)-1], service)
		}
		users = append(slices.Clone(users), service)
		build := deepCopy(source).(map[string]any)
		// The build must not touch the source's tags or its shared cache.
		delete(build, "tags")
		delete(build, "cache_to")
		// `compose build` builds every platform listed; the fork runs one.
		if platforms, _ := build["platforms"].([]any); len(platforms) > 1 {
			delete(build, "platforms")
		}
		if context, _ := build["context"].(string); filepath.IsAbs(context) {
			build["context"] = toFork(context)
			// Compose leaves a Dockerfile's path relative to the context, but
			// it can lead somewhere that maps differently.
			if dockerfile, _ := build["dockerfile"].(string); dockerfile != "" {
				if !filepath.IsAbs(dockerfile) {
					dockerfile = filepath.Join(context, dockerfile)
				}
				if path := toFork(dockerfile); path != filepath.Join(toFork(context), build["dockerfile"].(string)) {
					build["dockerfile"] = path
				}
			}
		}
		contexts, _ := build["additional_contexts"].(map[string]any)
		if contexts == nil {
			contexts = map[string]any{}
		}
		for _, name := range sortedKeys(contexts) {
			value, _ := contexts[name].(string)
			if image, ok := strings.CutPrefix(value, "docker-image://"); ok {
				if builder, built := builders[familiarImage(image)]; built && !slices.Contains(users, builder) {
					value = "service:" + builder
				} else if built && builder != service {
					warnings = append(warnings, oldBase(service, familiarImage(image)))
				}
			}
			if target, ok := strings.CutPrefix(value, "service:"); ok {
				if slices.Contains(users, target) {
					return refuse("build_context", "the builds of %s and %s need each other", service, target)
				}
				if err := add(target, users); err != nil {
					return err
				}
			}
			contexts[name] = toFork(value)
		}
		// A FROM that names an image the project builds would find the
		// source's old one, so point it at the fork's. An image built on an
		// earlier one of the same name keeps that base.
		text, err := dockerfileText(build)
		images, stages, understood := dockerfileImages(build, text)
		if err != nil || !understood {
			for _, image := range sortedKeys(builders) {
				if builders[image] != service {
					warnings = append(warnings, fmt.Sprintf("Bort cannot tell what the Dockerfile of %s is built on; if that is an image of this project, it may be older than the code", service))
					break
				}
			}
		}
		for _, image := range images {
			builder, built := builders[image]
			if !built || contexts[image] != nil || builder == service {
				continue
			}
			// BuildKit would also replace a stage of that name, dropping its
			// steps, and it refuses builds that need each other.
			if stages[strings.ToLower(image)] || slices.Contains(users, builder) {
				warnings = append(warnings, oldBase(service, image))
				continue
			}
			if err := add(builder, users); err != nil {
				return err
			}
			contexts[image] = "service:" + builder
		}
		if len(contexts) > 0 {
			build["additional_contexts"] = contexts
		}
		entries, _ := build["secrets"].([]any)
		for _, entry := range entries {
			reference, _ := entry.(map[string]any)
			name, _ := reference["source"].(string)
			all, _ := rendered["secrets"].(map[string]any)
			secret, ok := deepCopy(all[name]).(map[string]any)
			if !ok {
				continue
			}
			if file, ok := secret["file"].(string); ok {
				secret["file"] = toFork(file)
			}
			secrets[name] = secret
		}
		keys, _ := build["ssh"].([]any)
		for i, entry := range keys {
			text, _ := entry.(string)
			if id, path, ok := strings.Cut(text, "="); ok {
				keys[i] = id + "=" + toFork(path)
			}
		}
		definition := map[string]any{"image": forkImage(fork, service), "build": build}
		if platform := serviceDefinition(rendered, service)["platform"]; platform != nil {
			definition["platform"] = platform
		}
		out[service] = definition
		return nil
	}
	for _, service := range services {
		if err := add(service, nil); err != nil {
			return nil, nil, err
		}
	}
	return map[string]any{"name": forkProject(fork), "services": out, "secrets": secrets}, warnings, nil
}

func oldBase(service, image string) string {
	return fmt.Sprintf("%s is built on the source's %s image, which may be older than the code", service, image)
}

// dockerfileText returns a build's Dockerfile. It fails for one in a remote
// context.
func dockerfileText(build map[string]any) (string, error) {
	if inline, _ := build["dockerfile_inline"].(string); inline != "" {
		return unescapeCompose(inline), nil
	}
	path, _ := build["dockerfile"].(string)
	path = cmp.Or(path, "Dockerfile")
	if !filepath.IsAbs(path) {
		context, _ := build["context"].(string)
		path = filepath.Join(context, path)
	}
	path = unescapeCompose(path)
	data, err := os.ReadFile(path)
	if dir, name := filepath.Split(path); err != nil && name == "Dockerfile" {
		// BuildKit accepts this spelling too.
		data, err = os.ReadFile(filepath.Join(dir, "dockerfile"))
	}
	return string(data), err
}

type dockerfileStage struct {
	name string
	// base is the stage or image it starts from, and from those it copies
	// from or mounts.
	base string
	from []string
}

// heredoc matches a whole word, as BuildKit does, so shell text such as
// $((1<<20)) or <<<word is not one.
var heredoc = regexp.MustCompile(`^\d*<<-?["']?([^<"'\s]+)["']?$`)

// platformArg matches the arguments that BuildKit sets.
var platformArg = regexp.MustCompile(`^(TARGET|BUILD)(PLATFORM|OS|ARCH|VARIANT)$|^TARGETSTAGE$`)

// shellWord matches a word with its quotes, so quoted text stays one word.
var shellWord = regexp.MustCompile(`(?:\\.|"(?:\\.|[^"\\])*"|'[^']*'|[^\s"'\\])+`)

// dockerfileStages reads what each stage builds on. Defaults in FROM lines
// come only from arguments declared before the first FROM, and COPY and RUN
// take no arguments in the names they copy or mount from. It reports false
// when it does not understand the file, so the stages may be wrong.
func dockerfileStages(text string, args map[string]any) (stages []dockerfileStage, understood bool) {
	understood = true
	declared, defaults := map[string]bool{}, map[string]string{}
	expand := func(value string) string {
		return strings.Trim(os.Expand(value, func(name string) string {
			name, fallback, _ := strings.Cut(name, ":-")
			// os.Expand ends a nested default at the wrong brace.
			understood = understood && !strings.Contains(fallback, "$")
			value, ok := args[name].(string)
			if !ok || !declared[name] {
				value, ok := defaults[name]
				value = cmp.Or(value, fallback)
				understood = understood && (ok || fallback != "" && !platformArg.MatchString(name))
				return value
			}
			return cmp.Or(unescapeCompose(value), fallback)
		}), `"'`)
	}
	pending := ""
	var heredocs []string
	for _, line := range strings.Split(strings.TrimPrefix(text, "\ufeff"), "\n") {
		trimmed := strings.TrimSpace(line)
		if len(heredocs) > 0 {
			if trimmed == heredocs[0] {
				heredocs = heredocs[1:]
			}
			continue
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		line = strings.TrimRight(line, " \t\r")
		if head, more := strings.CutSuffix(line, "\\"); more && !strings.HasSuffix(head, "\\") {
			pending += head
			continue
		}
		fields := strings.Fields(pending + line)
		pending = ""
		instruction, fields := strings.ToUpper(fields[0]), fields[1:]
		var flags []string
		for len(fields) > 0 && strings.HasPrefix(fields[0], "--") {
			flags, fields = append(flags, fields[0]), fields[1:]
		}
		switch instruction {
		case "ARG":
			if len(stages) > 0 {
				continue
			}
			for _, field := range fields {
				name, value, ok := strings.Cut(field, "=")
				if ok {
					defaults[name] = expand(value)
				}
				declared[name] = true
			}
		case "FROM":
			if len(fields) == 0 {
				continue
			}
			stage := dockerfileStage{base: expand(fields[0])}
			if len(fields) > 2 && strings.EqualFold(fields[1], "AS") {
				stage.name = strings.ToLower(fields[2])
			}
			stages = append(stages, stage)
		case "ONBUILD":
			// It runs in the builds that start from this image, not here.
			understood = understood && !strings.Contains(strings.Join(fields, " "), "from=")
		case "COPY", "ADD", "RUN":
			for _, word := range shellWord.FindAllString(strings.Join(fields, " "), -1) {
				if match := heredoc.FindStringSubmatch(word); match != nil {
					heredocs = append(heredocs, match[1])
				}
			}
			if len(stages) == 0 {
				continue
			}
			last := &stages[len(stages)-1]
			for _, flag := range flags {
				for _, option := range strings.Split(strings.TrimPrefix(strings.TrimPrefix(flag, "--"), "mount="), ",") {
					if from, ok := strings.CutPrefix(option, "from="); ok {
						last.from = append(last.from, strings.Trim(from, `"'`))
					}
				}
			}
		}
	}
	return stages, understood && pending == "" && len(heredocs) == 0
}

// dockerfileImages lists the images that a build's target needs, and the
// names of all stages in its Dockerfile. It reports false when the list may
// be wrong.
func dockerfileImages(build map[string]any, text string) (images []string, names map[string]bool, understood bool) {
	args, _ := build["args"].(map[string]any)
	stages, understood := dockerfileStages(text, args)
	names = map[string]bool{}
	for _, stage := range stages {
		names[stage.name] = true
	}
	// find returns the stage a reference means, looking only before limit,
	// or -1 for an image.
	find := func(reference string, limit int) int {
		for i := limit - 1; i >= 0; i-- {
			if stages[i].name != "" && stages[i].name == strings.ToLower(reference) {
				return i
			}
		}
		if i, err := strconv.Atoi(reference); err == nil && i >= 0 && i < limit {
			return i
		}
		return -1
	}
	seen := map[int]bool{}
	var visit func(int)
	visit = func(i int) {
		if i < 0 || seen[i] {
			return
		}
		seen[i] = true
		use := func(reference string, limit int) {
			if stage := find(reference, limit); stage >= 0 {
				visit(stage)
			} else if image := familiarImage(reference); !slices.Contains(images, image) {
				images = append(images, image)
			}
		}
		// FROM sees only earlier stages, but COPY and RUN see all of them.
		use(stages[i].base, i)
		for _, reference := range stages[i].from {
			use(reference, len(stages))
		}
	}
	target := len(stages) - 1
	if name, _ := build["target"].(string); name != "" {
		target = find(name, len(stages))
	}
	visit(target)
	return images, names, understood
}

// unescapeCompose undoes the doubling of dollar signs in rendered compose.
func unescapeCompose(value string) string { return strings.ReplaceAll(value, "$$", "$") }

// forkPaths maps a path in the rendered compose files to where the fork's
// build reads it: paths in the repository move to the worktree, and relative
// paths that led out of the repository, which compose resolved against the
// worktree instead, lead out of the repository again.
func forkPaths(repo, worktree, stateDir string) func(string) string {
	return func(path string) string {
		if !filepath.IsAbs(path) || path == worktree || isWithin(path, worktree) {
			return path
		}
		if path == stateDir || isWithin(path, stateDir) {
			rel, _ := filepath.Rel(worktree, path)
			path = filepath.Join(repo, rel)
		}
		if real := realPath(path); real == repo || isWithin(real, repo) {
			rel, _ := filepath.Rel(repo, real)
			return filepath.Join(worktree, rel)
		}
		return path
	}
}

// sharedContexts warns about builds that read the main checkout because one of
// their contexts is a directory that contains the whole repository.
func sharedContexts(build map[string]any, repo string) []string {
	services, _ := build["services"].(map[string]any)
	var warnings []string
	for _, service := range sortedKeys(services) {
		build := services[service].(map[string]any)["build"].(map[string]any)
		paths := []any{build["context"]}
		contexts, _ := build["additional_contexts"].(map[string]any)
		for _, name := range sortedKeys(contexts) {
			paths = append(paths, contexts[name])
		}
		for _, value := range paths {
			path, _ := value.(string)
			path = unescapeCompose(path)
			if filepath.IsAbs(path) && isWithin(repo, realPath(path)) {
				warnings = append(warnings, fmt.Sprintf("%s is built from %s, which contains the main checkout, so it uses the code there, including uncommitted changes", service, path))
			}
		}
	}
	return warnings
}

// buildLogLines is how much of the end of a failed build's log the error
// shows, after what docker wrote to stderr.
const buildLogLines = 20

// buildImages builds services of a build file, and the services they build
// on. The project directory and env files are the ones the file was rendered
// with, because compose leaves the value of a secret read from the environment
// out of what it renders. hint ends the error when the build fails or is
// refused; note comes before it when the build fails.
func (e *Engine) buildImages(ctx context.Context, fork, path, worktree, workingDir string, envFiles, services []string, note, hint string) error {
	if err := e.checkComposeBuilds(ctx, path, services, hint); err != nil {
		return err
	}
	e.phase("build", "building "+strings.Join(services, ", ")+" from the fork's code")
	// A build can take minutes. Until it ends, Ctrl-C returns an error, so
	// the caller can clean up: a fork removes what it created, and a rebuild
	// leaves the running containers as they are.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	args := append(append(composeArgs(forkProject(fork), workingDir, []string{path}, envFiles), "--progress", "plain", "build"), services...)
	// Some Compose releases may read secrets and Dockerfiles outside the build
	// context only under the current directory.
	runner := e.docker
	if local, ok := runner.(localDocker); ok {
		local.Dir = worktree
		runner = local
	}
	var output bytes.Buffer
	err := runner.Run(ctx, nil, &output, args...)
	if ctx.Err() != nil {
		return errors.New("the build was interrupted")
	}
	if err != nil {
		// What the failing command printed is at the end of the log.
		log := trimLines(output.Bytes())
		log = log[max(0, len(log)-buildLogLines):]
		return refuse("build_failed", "build %s from the fork's code: %v\n%s\n%s", strings.Join(services, ", "), err, strings.Join(log, "\n"), strings.TrimSpace(note+" "+hint))
	}
	return nil
}

// checkComposeBuilds refuses to build services that use another service's
// image when Compose is too old: 2.33 ignores such a context without an error, so
// the build would use the source's old image.
func (e *Engine) checkComposeBuilds(ctx context.Context, path string, services []string, hint string) error {
	var file struct {
		Services map[string]struct {
			Build struct {
				Contexts map[string]string `json:"additional_contexts"`
			}
		}
	}
	if err := readJSON(path, &file); err != nil {
		return err
	}
	for _, name := range services {
		for _, value := range file.Services[name].Build.Contexts {
			if !strings.HasPrefix(value, "service:") {
				continue
			}
			out, err := e.docker.Output(ctx, "compose", "version", "--short")
			if err != nil {
				return err
			}
			version := strings.TrimSpace(string(out))
			var major, minor int
			if n, _ := fmt.Sscanf(strings.TrimPrefix(version, "v"), "%d.%d", &major, &minor); n == 2 && (major < 2 || major == 2 && minor < 34) {
				return refuse("compose_too_old", "%s is built on another service's image, which needs Docker Compose 2.34 or later, not %s. Upgrade Compose. %s", name, version, hint)
			}
			return nil
		}
	}
	return nil
}

// copyBuildSecrets brings the build secrets and SSH keys that git does not
// track into the worktree. A running container need not mount them, so copying
// its bind mounts can miss them.
func copyBuildSecrets(ctx context.Context, ws *WorkspaceRecord, build map[string]any) error {
	var files, missing []string
	secrets, _ := build["secrets"].(map[string]any)
	for _, name := range sortedKeys(secrets) {
		file, _ := secrets[name].(map[string]any)["file"].(string)
		files = append(files, file)
	}
	services, _ := build["services"].(map[string]any)
	for _, service := range sortedKeys(services) {
		keys, _ := services[service].(map[string]any)["build"].(map[string]any)["ssh"].([]any)
		for _, entry := range keys {
			text, _ := entry.(string)
			_, file, _ := strings.Cut(text, "=")
			files = append(files, file)
		}
	}
	for _, file := range files {
		if ws.Existing {
			file = unescapeCompose(file)
		}
		if _, err := os.Stat(file); file == "" || err == nil || !isWithin(file, ws.Path) {
			continue
		}
		rel, _ := filepath.Rel(ws.Path, file)
		source := filepath.Join(ws.Repo, rel)
		missing = append(missing, source, realPath(source))
	}
	copied, err := ws.copyIgnored(ctx, missing)
	ws.CopiedPaths = append(ws.CopiedPaths, copied...)
	return err
}

// RebuildResult reports what a rebuild built and which services it restarted.
type RebuildResult struct {
	Name  string   `json:"name"`
	Built []string `json:"built"`
	// Restarted lists the services that got new containers on the same
	// volumes: those whose images differ from the ones they started on, and
	// those that share their network, IPC or PID namespace or volumes.
	Restarted []string `json:"restarted"`
}

// forkCompose is what a rebuild reads from a fork's compose file.
type forkCompose struct {
	Services map[string]struct {
		Image   string `json:"image"`
		Volumes []struct {
			Type   string `json:"type"`
			Source string `json:"source"`
		} `json:"volumes"`
		NetworkMode string   `json:"network_mode"`
		IPC         string   `json:"ipc"`
		PID         string   `json:"pid"`
		VolumesFrom []string `json:"volumes_from"`
	}
}

// imageContent is what an image runs: its config and layers. Its ID also
// covers BuildKit's provenance record, which differs on every build.
func (e *Engine) imageContent(ctx context.Context, ref string) (id, content string, err error) {
	out, err := e.docker.Output(ctx, "image", "inspect", "--format", "{{.Id}} {{json .Config}}{{json .RootFS.Layers}}", ref)
	id, content, _ = strings.Cut(strings.TrimSpace(string(out)), " ")
	return id, content, err
}

// startedImages fingerprints, for each service that runs or mounts an image
// built for the fork, the content of those images. A service whose images it
// could not inspect is left out, so a rebuild restarts it, and the error
// says why.
func (e *Engine) startedImages(ctx context.Context, name string, compose forkCompose) (map[string]string, error) {
	prefix := forkProject(name) + ":"
	fingerprints := map[string]string{}
	var failed error
	for _, service := range sortedKeys(compose.Services) {
		definition := compose.Services[service]
		refs := []string{definition.Image}
		for _, mount := range definition.Volumes {
			if mount.Type == "image" {
				refs = append(refs, mount.Source)
			}
		}
		hash := sha256.New()
		used, ok := false, true
		for _, ref := range refs {
			if strings.HasPrefix(ref, prefix) {
				_, content, err := e.imageContent(ctx, ref)
				if err != nil {
					ok, failed = false, cmp.Or(failed, err)
				}
				fmt.Fprintf(hash, "%s=%s\n", ref, content)
				used = true
			}
		}
		if used && ok {
			fingerprints[service] = hex.EncodeToString(hash.Sum(nil))
		}
	}
	return fingerprints, failed
}

// removeUnused removes the images that no tag names. It returns the ones it
// could not check or remove, such as one a container runs, to try again
// later. An image that has a tag now is no longer the fork's to remove.
func (e *Engine) removeUnused(ctx context.Context, ids []string) []string {
	var kept []string
	for _, id := range ids {
		out, err := e.docker.Output(ctx, "image", "inspect", "--format", "{{len .RepoTags}}", id)
		if err != nil {
			if !strings.Contains(err.Error(), "No such image") {
				kept = append(kept, id)
			}
			continue
		}
		if strings.TrimSpace(string(out)) != "0" {
			continue
		}
		if _, err := e.docker.Output(ctx, "image", "rm", id); err != nil {
			kept = append(kept, id)
		}
	}
	return kept
}

// Rebuild builds a service of a workspace fork again from the fork's worktree,
// with every service it builds on or that builds on them, and restarts the
// services whose images differ from the ones they started on. Volumes stay as
// they are. It uses the build definition the fork was made with, so a change
// to the compose files needs a new fork.
func (e *Engine) Rebuild(ctx context.Context, name, service string) (RebuildResult, error) {
	if err := ValidateName(name); err != nil {
		return RebuildResult{}, err
	}
	lock, err := e.lockFork(name)
	if err != nil {
		return RebuildResult{}, err
	}
	defer lock.Release()
	record, ok, err := e.readFork(name)
	if err != nil {
		return RebuildResult{}, err
	}
	if !ok {
		return RebuildResult{}, refuse("fork_not_found", "no fork named %s on this Docker engine", name)
	}
	if record.Endpoint != e.endpoint {
		return RebuildResult{}, refuse("engine_mismatch", "fork %s was created through %s, but Docker now points at %s; switch back before rebuilding", name, record.Endpoint, e.endpoint)
	}
	if record.State.Level == "unverified" {
		return RebuildResult{}, refuse("not_built", "Postgres verification was interrupted for %s; discard the fork and retry", name)
	}
	if record.Workspace == nil {
		return RebuildResult{}, refuse("not_built", "%s is a stack fork and has no code of its own to build", name)
	}
	if record.ComposeFile == "" {
		return RebuildResult{}, refuse("not_built", "fork %s has no stack to rebuild: it was discarded, or bort fork stopped before starting it", name)
	}
	buildPath := filepath.Join(e.forkDir(name), "build.json")
	var build struct {
		Services map[string]struct {
			Build struct {
				Contexts map[string]string `json:"additional_contexts"`
			}
		}
	}
	if err := readJSON(buildPath, &build); err != nil && !errors.Is(err, os.ErrNotExist) {
		return RebuildResult{}, err
	}
	if _, ok := build.Services[service]; !ok {
		built := strings.Join(sortedKeys(build.Services), ", ")
		if built == "" {
			built = "none, because it runs images it did not build, as with --no-build"
		}
		return RebuildResult{}, refuse("not_built", "fork %s does not build %s from its code. The services it builds: %s", name, service, built)
	}
	if record.WorkingDir == "" {
		return RebuildResult{}, refuse("fork_too_old", "fork %s was made by an older Bort, which did not record how to rebuild it; discard it and fork again", name)
	}
	// A service built on another's image is built with it: some Compose
	// releases cannot build it alone, others rebuild the base anyway. And
	// every service built on a rebuilt one must be built again, or it keeps
	// the old base.
	built := []string{service}
	for grew := true; grew; {
		grew = false
		for _, other := range sortedKeys(build.Services) {
			for _, value := range build.Services[other].Build.Contexts {
				target, ok := strings.CutPrefix(value, "service:")
				if _, buildsTarget := build.Services[target]; !ok || !buildsTarget {
					continue
				}
				if slices.Contains(built, other) != slices.Contains(built, target) {
					missing := target
					if !slices.Contains(built, other) {
						missing = other
					}
					built, grew = append(built, missing), true
				}
			}
		}
	}
	slices.Sort(built)
	var compose forkCompose
	if err := readJSON(record.ComposeFile, &compose); err != nil {
		return RebuildResult{}, err
	}
	// The build moves the tags, so the images they name now are recorded
	// first, to be removed once nothing uses them.
	for _, service := range built {
		if id, _, _ := e.imageContent(ctx, forkImage(name, service)); id != "" && !slices.Contains(record.Replaced, id) {
			record.Replaced = append(record.Replaced, id)
		}
	}
	if err := writeJSONAtomic(e.forkRecordPath(name), record); err != nil {
		return RebuildResult{}, err
	}
	// A fork made without env files must not read a .env added since.
	envFiles := record.EnvFiles
	if len(envFiles) == 0 {
		empty := filepath.Join(e.forkDir(name), "empty.env")
		if err := os.WriteFile(empty, nil, 0o600); err != nil {
			return RebuildResult{}, err
		}
		envFiles = []string{empty}
	}
	if err := e.buildImages(ctx, name, buildPath, record.Workspace.Path, record.WorkingDir, envFiles, built, "", "The fork keeps running its current images."); err != nil {
		return RebuildResult{}, err
	}
	// Restarts follow what each service started on, not what this build
	// changed, so a rebuild after a failed or interrupted one still restarts
	// what that one left behind.
	now, err := e.startedImages(ctx, name, compose)
	if err != nil {
		return RebuildResult{}, fmt.Errorf("inspect the new images: %w; the fork keeps running its current ones, so run the rebuild again", err)
	}
	result := RebuildResult{Name: name, Built: built, Restarted: []string{}}
	for _, service := range sortedKeys(now) {
		if now[service] != record.Started[service] {
			result.Restarted = append(result.Restarted, service)
		}
	}
	// A container that joins a restarted one's namespaces or takes its
	// volumes would keep the old container's: Compose recreates it only when
	// it is named.
	for grew := len(result.Restarted) > 0; grew; {
		grew = false
		for _, other := range sortedKeys(compose.Services) {
			if slices.Contains(result.Restarted, other) {
				continue
			}
			definition := compose.Services[other]
			joins := []string{definition.NetworkMode, definition.IPC, definition.PID}
			for _, from := range definition.VolumesFrom {
				if !strings.HasPrefix(from, "container:") {
					source, _, _ := strings.Cut(from, ":")
					joins = append(joins, "service:"+source)
				}
			}
			for _, join := range joins {
				if target, ok := strings.CutPrefix(join, "service:"); ok && slices.Contains(result.Restarted, target) {
					result.Restarted, grew = append(result.Restarted, other), true
					break
				}
			}
		}
	}
	slices.Sort(result.Restarted)
	if len(result.Restarted) == 0 {
		return result, nil
	}
	// Compose may remove a container before it fails to start the new one,
	// so until the restart succeeds no restarted service matches its record,
	// and a rebuild after this one restarts it even if the code is reverted.
	for _, service := range result.Restarted {
		delete(record.Started, service)
		if !strings.HasPrefix(compose.Services[service].Image, forkProject(name)+":") {
			continue
		}
		out, _ := e.docker.Output(ctx, "ps", "-a", "-q", "--filter", "label=com.docker.compose.project="+forkProject(name), "--filter", "label=com.docker.compose.service="+service)
		for _, container := range strings.Fields(string(out)) {
			out, _ := e.docker.Output(ctx, "inspect", "--format", "{{.Image}}", container)
			if id := strings.TrimSpace(string(out)); id != "" && !slices.Contains(record.Replaced, id) {
				record.Replaced = append(record.Replaced, id)
			}
		}
	}
	if err := writeJSONAtomic(e.forkRecordPath(name), record); err != nil {
		return result, err
	}
	e.phase("start", "restarting "+strings.Join(result.Restarted, ", ")+" on the new images")
	// --no-deps leaves every other container, and so the data stores, alone.
	// --force-recreate also replaces a container whose image mount kept its
	// tag, which some Compose releases would leave running.
	args := append(composeArgs(forkProject(name), "", []string{record.ComposeFile}, envFiles), "up", "-d", "--no-deps", "--force-recreate")
	if err := e.docker.Run(ctx, nil, nil, append(args, result.Restarted...)...); err != nil {
		return result, refuse("restart_failed", "restart %s on the new images: %v\nThe images are built, and some of those services may be stopped. Fix the cause and run bort rebuild %s %s again to restart them.", strings.Join(result.Restarted, ", "), err, name, service)
	}
	if record.Started == nil {
		record.Started = map[string]string{}
	}
	maps.Copy(record.Started, now)
	var current []string
	for _, service := range built {
		if id, _, _ := e.imageContent(ctx, forkImage(name, service)); id != "" {
			current = append(current, id)
		}
	}
	record.Replaced = e.removeUnused(ctx, slices.DeleteFunc(record.Replaced, func(id string) bool { return slices.Contains(current, id) }))
	if err := writeJSONAtomic(e.forkRecordPath(name), record); err != nil {
		return result, err
	}
	return result, nil
}
