//go:build !windows

package fork

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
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
	// Old lists services that run or mount the source's copy of an image the
	// project builds, and OldStores those whose captured data needs theirs.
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
// stores, and leaves unchanged ones to Docker's build cache. It points those
// services, and any that reuse or mount a built image, at the fork's images.
func planBuilds(rendered renderedCompose, fork string, services []string, stores map[string]storeMount, images map[string]string, noBuild bool) (buildPlan, error) {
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
		case !built:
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
					old = true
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
		warnings = append(warnings, fmt.Sprintf("not built from the current code: %s; the fork runs the source's image, which may be older", strings.Join(p.Old, ", ")))
	}
	if len(p.OldStores) > 0 {
		warnings = append(warnings, fmt.Sprintf("not built from the current code: %s; its captured data needs the source's image", strings.Join(p.OldStores, ", ")))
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
			if path, _ := value.(string); filepath.IsAbs(path) && isWithin(repo, realPath(path)) {
				warnings = append(warnings, fmt.Sprintf("%s is built from %s, which contains the main checkout, so it uses the code there, including uncommitted changes", service, path))
			}
		}
	}
	return warnings
}

// buildLogLines is how much of the end of a failed build's log the error
// shows, after what docker wrote to stderr.
const buildLogLines = 20

// buildImages builds everything in a build file. The project directory and
// env files are the ones the file was rendered with, because compose leaves
// the value of a secret read from the environment out of what it renders.
func (e *Engine) buildImages(ctx context.Context, fork, path, workingDir string, envFiles, services []string, sourceRuns bool) error {
	if err := e.checkComposeBuilds(ctx, path, sourceRuns); err != nil {
		return err
	}
	e.phase("build", "building "+strings.Join(services, ", ")+" from the fork's code")
	// A build can take minutes. Until it ends, Ctrl-C returns an error, so
	// the caller removes what the fork created.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	args := append(composeArgs(forkProject(fork), workingDir, []string{path}, envFiles), "--progress", "plain", "build")
	// Some Compose releases may read secrets and Dockerfiles outside the build
	// context only under the current directory.
	runner := e.docker
	if local, ok := runner.(localDocker); ok {
		local.Dir = filepath.Join(e.forkDir(fork), "worktree")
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
		hint := "To run the source's images instead, pass --no-build"
		if !sourceRuns {
			hint = "To run the project's existing images instead, start it and pass --no-build"
		}
		return refuse("build_failed", "build %s from the fork's code: %v\n%s\nThe worktree holds only committed files and the ignored ones Bort copies. %s", strings.Join(services, ", "), err, strings.Join(log, "\n"), hint)
	}
	return nil
}

// checkComposeBuilds refuses a build file that uses another service's image
// when Compose is too old: 2.33 ignores such a context without an error, so
// the build would use the source's old image.
func (e *Engine) checkComposeBuilds(ctx context.Context, path string, sourceRuns bool) error {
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
	for _, name := range sortedKeys(file.Services) {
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
				hint := "or pass --no-build"
				if !sourceRuns {
					hint = "or start the project and pass --no-build"
				}
				return refuse("compose_too_old", "%s is built on another service's image, which needs Docker Compose 2.34 or later, not %s; upgrade Compose, %s", name, version, hint)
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
		if _, err := os.Stat(file); file == "" || err == nil || !isWithin(file, ws.Path) {
			continue
		}
		rel, _ := filepath.Rel(ws.Path, file)
		source := filepath.Join(ws.Repo, rel)
		missing = append(missing, source, realPath(source))
	}
	copied, err := copyIgnored(ctx, ws.Repo, ws.Path, missing)
	ws.CopiedPaths = append(ws.CopiedPaths, copied...)
	return err
}
