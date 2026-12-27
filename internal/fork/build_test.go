//go:build !windows

package fork

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aikins01/bort/internal/manifest"
)

func parseRendered(t *testing.T, text string) renderedCompose {
	t.Helper()
	var rendered renderedCompose
	if err := json.Unmarshal([]byte(text), &rendered); err != nil {
		t.Fatal(err)
	}
	return rendered
}

func TestPlanBuilds(t *testing.T) {
	load := func() renderedCompose {
		return parseRendered(t, `{"name": "shop", "services": {
			"admin":  {"image": "docker.io/library/shop-tools:latest"},
			"assets": {"image": "alpine:3", "volumes": [{"type": "image", "source": "app", "target": "/a"}]},
			"db":     {"build": {"context": "/w/db"}},
			"plain":  {"image": "alpine:3"},
			"tagged": {"image": "app:dev"},
			"tools":  {"build": {"context": "/w/tools"}},
			"web":    {"build": {"context": "/w", "tags": ["app:dev"]}, "image": "app"},
			"worker": {"image": "app:latest"}}}`)
	}
	// The source runs everything but tools, and db holds captured data.
	services := []string{"admin", "assets", "db", "plain", "tagged", "web", "worker"}
	stores := map[string]storeMount{"db": {}}
	running := func() map[string]string {
		images := map[string]string{}
		for _, service := range services {
			images[service] = "sha256:" + service
		}
		return images
	}

	images, rendered := running(), load()
	plan, err := planBuilds(rendered, "try", services, stores, images, nil, false)
	if err != nil || fmt.Sprint(plan) != "{[tools web] [] [db]}" {
		t.Fatalf("plan = %v, %v", plan, err)
	}
	if want := "map[admin:bort-fork-try:tools assets:sha256:assets db:sha256:db plain:sha256:plain tagged:bort-fork-try:web web:bort-fork-try:web worker:bort-fork-try:web]"; fmt.Sprint(images) != want {
		t.Fatalf("images = %v, want %s", images, want)
	}
	if mount := serviceDefinition(rendered, "assets")["volumes"].([]any)[0].(map[string]any); mount["source"] != "bort-fork-try:web" {
		t.Fatalf("image mount = %v, want the fork's build", mount)
	}

	// A runtime override belongs to one service, even if another service
	// still needs its build.
	images = running()
	images["web"] = "sha256:replacement"
	plan, err = planBuilds(load(), "try", services, stores, images, map[string]string{"web": "release:2"}, false)
	if err != nil || images["web"] != "sha256:replacement" || images["worker"] != "bort-fork-try:web" || !slices.Contains(plan.Build, "web") {
		t.Fatalf("plan with a replacement = %v, %v, images %v", plan, err, images)
	}

	images = running()
	plan, err = planBuilds(load(), "try", services, stores, images, nil, true)
	if err != nil || fmt.Sprint(plan) != "{[] [admin assets (mount app) tagged web worker] [db]}" || fmt.Sprint(images) != fmt.Sprint(running()) {
		t.Fatalf("plan without builds = %v, %v, images %v", plan, err, images)
	}

	// With no running source there is no image to fall back to.
	var forkErr *Error
	if _, err := planBuilds(load(), "try", services, nil, map[string]string{}, nil, true); !errors.As(err, &forkErr) || forkErr.Code != "no_image" {
		t.Fatalf("no build and no running source = %v, want no_image", err)
	}
}

func TestBuildFileDollarInContext(t *testing.T) {
	dir, err := filepath.Abs(filepath.Join(t.TempDir(), "$task"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM shop/base:1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rendered := parseRendered(t, `{"services":{"base":{"image":"shop/base:1","build":{"dockerfile_inline":"FROM scratch"}},"web":{"build":{"context":"/app"}}}}`)
	escaped := strings.ReplaceAll(dir, "$", "$$")
	out, warnings, err := buildFile(rendered, "try", []string{"web"}, func(string) string { return escaped })
	if err != nil || len(warnings) != 0 || out["services"].(map[string]any)["base"] == nil {
		t.Fatalf("base image dependency: %v, %v, %v", out, warnings, err)
	}
	if got := buildDefinition(out, "web")["context"]; got != escaped {
		t.Fatalf("rendered context = %v, want %s", got, escaped)
	}
	if warnings := sharedContexts(out, filepath.Join(realPath(dir), "shop")); len(warnings) != 1 || !strings.Contains(warnings[0], dir) {
		t.Fatalf("shared context: %v", warnings)
	}
}

func TestBuildFile(t *testing.T) {
	rendered := parseRendered(t, `{"name": "shop", "services": {
		"base":  {"image": "shop/base:1", "build": {"context": "/w/base", "dockerfile_inline": "FROM shop/base:1"}},
		"libs":  {"build": {"context": "/state/forks/try/libs", "dockerfile_inline": "FROM scratch"}},
		"other": {"build": {"context": "/w/other"}},
		"stage": {"image": "stage", "build": {"context": "/w"}},
		"tool":  {"image": "tool", "build": {"context": "/w", "dockerfile_inline": "FROM scratch"}},
		"web":   {"platform": "linux/amd64", "build": {
			"context": "/repo/web", "tags": ["prod"], "cache_to": ["type=registry"], "platforms": ["linux/amd64", "linux/arm64"],
			"args": {"TAG": "1"},
			"additional_contexts": {"libs": "service:libs", "docs": "https://example.com/docs.git"},
			"dockerfile_inline": "ARG TAG\nARG BASE=shop/base:$${TAG}\nFROM --platform=linux/amd64 $$BASE AS stage\n# FROM shop-other\nFROM stage\nCOPY --from=tool /t /t\n",
			"secrets": [{"source": "token"}], "ssh": ["default", "deploy=/repo/key"]}}},
		"secrets": {"token": {"file": "/repo/token.txt"}, "unused": {"file": "/repo/unused"}}}`)
	out, warnings, err := buildFile(rendered, "try", []string{"web"}, forkPaths("/repo", "/state/forks/try/worktree", "/state"))
	if err != nil || len(warnings) > 0 {
		t.Fatal(warnings, err)
	}
	// base must not depend on itself, and stage and other are not used.
	want := `{"name":"bort-fork-try","secrets":{"token":{"file":"/state/forks/try/worktree/token.txt"}},"services":{` +
		`"base":{"build":{"context":"/w/base","dockerfile_inline":"FROM shop/base:1"},"image":"bort-fork-try:base"},` +
		`"libs":{"build":{"context":"/libs","dockerfile_inline":"FROM scratch"},"image":"bort-fork-try:libs"},` +
		`"tool":{"build":{"context":"/w","dockerfile_inline":"FROM scratch"},"image":"bort-fork-try:tool"},` +
		`"web":{"build":{"additional_contexts":{"docs":"https://example.com/docs.git","libs":"service:libs","shop/base:1":"service:base","tool":"service:tool"},` +
		`"args":{"TAG":"1"},"context":"/state/forks/try/worktree/web",` +
		`"dockerfile_inline":"ARG TAG\nARG BASE=shop/base:$${TAG}\nFROM --platform=linux/amd64 $$BASE AS stage\n# FROM shop-other\nFROM stage\nCOPY --from=tool /t /t\n",` +
		`"secrets":[{"source":"token"}],"ssh":["default","deploy=/state/forks/try/worktree/key"]},"image":"bort-fork-try:web","platform":"linux/amd64"}}}`
	if got, _ := json.Marshal(out); string(got) != want {
		t.Fatalf("build file\n got %s\nwant %s", got, want)
	}

	var forkErr *Error
	delete(rendered["services"].(map[string]any), "libs")
	if _, _, err := buildFile(rendered, "try", []string{"web"}, func(path string) string { return path }); !errors.As(err, &forkErr) || !strings.Contains(forkErr.Message, "web builds on service libs") {
		t.Fatalf("missing build context = %v", err)
	}
}

func TestBuildSecretsAreCopiedIntoTheWorktree(t *testing.T) {
	repo, ctx := newRepo(t), context.Background()
	for _, file := range []string{"token.txt", "key"} {
		if err := os.WriteFile(filepath.Join(repo, file), []byte("hush"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Git carries this link but not the key it leads to.
	os.Symlink("key", filepath.Join(repo, "link"))
	runGit(t, repo, "add", "link")
	runGit(t, repo, "commit", "-qm", "link")
	ws := &WorkspaceRecord{Repo: realPath(repo), Path: filepath.Join(realPath(t.TempDir()), "wt")}
	if _, err := addWorktree(ctx, ws.Repo, ws.Path, "try"); err != nil {
		t.Fatal(err)
	}
	build := map[string]any{
		"secrets":  map[string]any{"token": map[string]any{"file": filepath.Join(ws.Path, "token.txt")}},
		"services": map[string]any{"web": map[string]any{"build": map[string]any{"ssh": []any{"default", "deploy=" + filepath.Join(ws.Path, "link")}}}},
	}
	if err := copyBuildSecrets(ctx, ws, build); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"token.txt", "link"} {
		if data, err := os.ReadFile(filepath.Join(ws.Path, file)); err != nil || string(data) != "hush" {
			t.Fatalf("%s in the worktree = %q, %v", file, data, err)
		}
	}
	if fmt.Sprint(ws.CopiedPaths) != "[token.txt key]" {
		t.Fatalf("copied paths = %v; discard would keep the worktree for them", ws.CopiedPaths)
	}
}

// The images found decide which services a fork rebuilds: a missed one leaves
// old code in the fork, and an extra one can break its build.
func TestDockerfileImages(t *testing.T) {
	for name, test := range map[string]struct{ dockerfile, target, want string }{
		"only stages the last one needs": {"FROM a AS one\nFROM b AS two\nFROM c\nCOPY --from=ONE /x /x", "", "[c a]"},
		"target":                         {"FROM a AS one\nFROM b AS two\nFROM c", "Two", "[b]"},
		"stage by number":                {"FROM a\nFROM b\nCOPY --from=0 /x /x", "", "[b a]"},
		"redeclared global argument":     {"ARG V=1\nFROM a AS one\nARG V\nARG V=2\nFROM app:${V}", "", "[app:1]"},
		"argument default":               {"ARG V\nFROM app:${V:-3}", "", "[app:3]"},
		"mount":                          {"FROM a\nRUN --mount=type=bind,from=tools,target=/t --network=none true", "", "[a tools]"},
		"continued line and comment":     {"FROM \\\n# FROM x\n  a AS one", "", "[a]"},
		"heredoc":                        {"FROM a\nRUN <<-'EOF'\nFROM b\nEOF\nCOPY --from=c / /", "", "[a c]"},
		"heredoc with a dash":            {"FROM a\nRUN cat <<END-OF\nEND\nFROM b\nEND-OF\nCOPY --from=c / /", "", "[a c]"},
		"two heredocs":                   {"FROM a\nCOPY <<x <<\"y\" /\nx\nFROM b\ny\nCOPY --from=c / /", "", "[a c]"},
		"shift":                          {"FROM a AS one\nRUN head -c $((1<<20)) /dev/zero\nFROM b", "", "[b]"},
		"here-string":                    {"FROM a AS one\nRUN cat <<<word\nFROM b", "", "[b]"},
		"declared argument":              {"ARG BASE\nFROM ${BASE:-app}", "", "[arg]"},
		"argument declared too late":     {"FROM ${BASE:-app}\nARG BASE", "", "[app]"},
		"empty argument with a default":  {"ARG EMPTY\nFROM ${EMPTY:-app}", "", "[app]"},
		"quoted heredoc text":            {"FROM a AS one\nRUN sh -c \"cat <<EOF >/x\"\nFROM b", "", "[b]"},
		"copy from a later stage":        {"FROM a AS run\nCOPY --from=make /x /x\nFROM b AS make\nFROM run", "", "[a b]"},
		"registry named index":           {"FROM index.example.com/a", "", "[index.example.com/a]"},
		"byte order mark":                {"\ufeffFROM a", "", "[a]"},
		"escaped backslash":              {"FROM a AS one\nRUN echo x\\\\\nFROM b", "", "[b]"},
		"word across lines":              {"FROM a\nCOPY --from=b\\\nc / /", "", "[a bc]"},
		"implied registry and tag":       {"FROM docker.io/library/a:latest", "", "[a]"},
	} {
		images, _, _ := dockerfileImages(map[string]any{"target": test.target, "args": map[string]any{"EMPTY": "", "BASE": "arg"}}, test.dockerfile)
		if fmt.Sprint(images) != test.want {
			t.Errorf("%s: images = %v, want %s", name, images, test.want)
		}
	}
}

func TestBuildFileWarnsAboutOldBases(t *testing.T) {
	rendered := parseRendered(t, `{"name": "shop", "services": {
		"a":    {"image": "a", "build": {"dockerfile_inline": "FROM b"}},
		"b":    {"image": "b", "build": {"dockerfile_inline": "FROM a"}},
		"base": {"image": "base", "build": {"dockerfile_inline": "FROM scratch"}},
		"web":  {"build": {"dockerfile_inline": "FROM base AS base\nRUN setup\nFROM base"}}}}`)
	out, warnings, err := buildFile(rendered, "try", []string{"a", "web"}, func(path string) string { return path })
	if err != nil || len(warnings) != 2 || !strings.HasPrefix(warnings[0], "b is built on the source's a image") || !strings.HasPrefix(warnings[1], "web is built on the source's base image") {
		t.Fatalf("warnings = %q, %v", warnings, err)
	}
	if web := out["services"].(map[string]any)["web"].(map[string]any)["build"].(map[string]any); web["additional_contexts"] != nil {
		t.Fatalf("a context named like a stage replaces the stage: %v", web)
	}

	var forkErr *Error
	rendered = parseRendered(t, `{"name": "shop", "services": {
		"a": {"build": {"additional_contexts": {"x": "service:b"}}},
		"b": {"build": {"additional_contexts": {"x": "service:a"}}}}}`)
	if _, _, err := buildFile(rendered, "try", []string{"a"}, func(path string) string { return path }); !errors.As(err, &forkErr) || forkErr.Code != "build_context" {
		t.Fatalf("builds that need each other = %v", err)
	}
}

func TestBuildsBortCannotCheckWarn(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "dockerfile"), []byte("FROM base"), 0o600); err != nil {
		t.Fatal(err)
	}
	same := func(path string) string { return path }
	rendered := renderedCompose{"name": "shop", "services": map[string]any{
		"base":   map[string]any{"image": "base", "build": map[string]any{"dockerfile_inline": "FROM scratch"}},
		"lower":  map[string]any{"build": map[string]any{"context": dir}},
		"mono":   map[string]any{"build": map[string]any{"dockerfile_inline": "FROM scratch", "additional_contexts": map[string]any{"root": "/code"}}},
		"remote": map[string]any{"build": map[string]any{"context": "https://example.com/a.git"}},
	}}
	out, warnings, err := buildFile(rendered, "try", []string{"lower"}, same)
	if err != nil || len(warnings) > 0 || out["services"].(map[string]any)["base"] == nil {
		t.Errorf("a lowercase dockerfile was not read: %v, %q, %v", out, warnings, err)
	}
	// BuildKit looks a context up by its short name only.
	rendered["services"].(map[string]any)["long"] = map[string]any{"build": map[string]any{"dockerfile_inline": "FROM base:latest", "additional_contexts": map[string]any{"base:latest": "service:base"}}}
	out, _, _ = buildFile(rendered, "try", []string{"long"}, same)
	if long := out["services"].(map[string]any)["long"].(map[string]any)["build"].(map[string]any); long["additional_contexts"].(map[string]any)["base"] != "service:base" {
		t.Errorf("contexts = %v, want one BuildKit finds", long["additional_contexts"])
	}
	if _, warnings, _ = buildFile(rendered, "try", []string{"remote"}, same); len(warnings) != 1 || !strings.Contains(warnings[0], "remote") {
		t.Errorf("remote context: warnings = %q", warnings)
	}
	for name, dockerfile := range map[string]string{
		"platform argument":          "ARG TARGETARCH\nFROM base-${TARGETARCH}",
		"platform argument, default": "FROM base-${TARGETARCH:-amd64}",
		"nested default":             "ARG BASE=base\nFROM ${BASE:-${REG}/base}",
		"open line":                  "FROM scratch\nCOPY --from=base /x /x \\",
		"copy in a later build":      "FROM scratch\nONBUILD COPY --from=base \\\n/x /x",
		"open heredoc":               "FROM scratch\nRUN cat <<EOF",
	} {
		rendered["services"].(map[string]any)["odd"] = map[string]any{"build": map[string]any{"dockerfile_inline": dockerfile}}
		if _, warnings, _ = buildFile(rendered, "try", []string{"odd"}, same); len(warnings) != 1 || !strings.Contains(warnings[0], "odd") {
			t.Errorf("%s: warnings = %q", name, warnings)
		}
	}
	out, _, _ = buildFile(rendered, "try", []string{"mono"}, same)
	if warnings = sharedContexts(out, "/code/shop"); len(warnings) != 1 || !strings.HasPrefix(warnings[0], "mono is built from /code,") {
		t.Errorf("context holding the main checkout: warnings = %q", warnings)
	}
}

func TestForkPaths(t *testing.T) {
	toFork := forkPaths("/code/shop", "/state/forks/try/worktree", "/state")
	for path, want := range map[string]string{
		"web":                           "web",
		"/state/forks/try/worktree/web": "/state/forks/try/worktree/web",
		"/code/shop/web":                "/state/forks/try/worktree/web",
		"/state/forks/try/lib":          "/code/lib",
		"/state/forks/try/shop/web":     "/state/forks/try/worktree/web",
		"/state":                        "/",
		"/opt/lib":                      "/opt/lib",
		"/code/shopping":                "/code/shopping",
	} {
		if got := toFork(path); got != want {
			t.Errorf("%s maps to %s, want %s", path, got, want)
		}
	}
}

func TestCaptureCoversSource(t *testing.T) {
	src := &sourceProject{Services: map[string]*sourceService{
		"db":  {Kind: kindPostgres, ImageID: "pg17", DataTarget: "/data", Mounts: []manifest.Mount{{Type: "volume", Name: "pg", Target: "/data"}}},
		"web": {Kind: kindWriter, Mounts: []manifest.Mount{{Type: "volume", Name: "uploads", Target: "/up"}, {Type: "volume", Name: "anon", Target: "/tmp"}}},
	}, anonymous: map[string]bool{"anon": true}}
	stores, volumes := []CaptureStore{{Service: "db", ImageID: "pg17", Target: "/data", PGData: "/data"}}, []CaptureVolume{{Source: "uploads"}}
	if !(&CaptureRecord{Stores: stores, Volumes: volumes}).covers(src) {
		t.Error("a full capture must be reusable")
	}
	if (&CaptureRecord{Volumes: volumes}).covers(src) || (&CaptureRecord{Stores: stores}).covers(src) {
		t.Error("a capture taken while a service was stopped lacks its data")
	}
	if (&CaptureRecord{Stores: []CaptureStore{{Service: "db", ImageID: "pg16", Target: "/data", PGData: "/data"}}, Volumes: volumes}).covers(src) {
		t.Error("data prepared by another image must not be reused")
	}
	src.Services["db"].Env = map[string]string{"PGDATA": "/data/other"}
	if (&CaptureRecord{Stores: stores, Volumes: volumes}).covers(src) {
		t.Error("a different data directory on the same mount must not be reused")
	}
}

func TestChangedServices(t *testing.T) {
	project := func(ids map[string]string) *sourceProject {
		services := map[string]*sourceService{}
		for name, id := range ids {
			services[name] = &sourceService{ContainerID: id}
		}
		return &sourceProject{Services: services}
	}
	before := project(map[string]string{"db": "1", "web": "2"})
	after := project(map[string]string{"db": "3", "worker": "4"})
	if got := changedServices(before, after); fmt.Sprint(got) != "[db web worker]" {
		t.Errorf("changed = %v, want the replaced, stopped and started services", got)
	}
	if got := changedServices(before, before); len(got) > 0 {
		t.Errorf("unchanged containers count as changed: %v", got)
	}
}

// imageDocker builds by giving the named services' images new content and
// IDs. Those listed in cached keep both, and those in attested get only a new
// ID, as BuildKit's provenance record gives them.
type imageDocker struct {
	*fakeDocker
	ids              map[string]string
	cached, attested []string
	failUp           bool
	// reverted gives a build the image IDs it gives back, as when the code
	// is changed back.
	reverted map[string]string
	runs     [][]string
}

func (d *imageDocker) Output(ctx context.Context, args ...string) ([]byte, error) {
	switch {
	case args[0] == "image" && args[1] == "inspect" && slices.Contains(args, "{{len .RepoTags}}"):
		if strings.HasPrefix(args[len(args)-1], "sha256:public") {
			return []byte("1\n"), nil
		}
		return []byte("0\n"), nil
	case args[0] == "image" && args[1] == "inspect":
		ref := args[len(args)-1]
		if id, ok := d.ids[ref]; ok {
			ref = id
		}
		return []byte(ref + " " + strings.ReplaceAll(ref, "*", "") + "\n"), nil
	case args[0] == "image" && args[1] == "rm", slices.Contains(args, "version"):
		d.runs = append(d.runs, args)
		return []byte("2.40.0\n"), nil
	case args[0] == "ps":
		service := strings.TrimPrefix(args[len(args)-1], "label=com.docker.compose.service=")
		return []byte(service + "\n"), nil
	case args[0] == "inspect":
		// Each container runs the image its service started on.
		image := map[string]string{"web": "sha256:w", "worker": "sha256:w"}[args[len(args)-1]]
		return []byte(cmp.Or(image, "sha256:public-"+args[len(args)-1]) + "\n"), nil
	}
	return d.fakeDocker.Output(ctx, args...)
}

func (d *imageDocker) Run(_ context.Context, _ io.Reader, _ io.Writer, args ...string) error {
	d.runs = append(d.runs, args)
	if slices.Contains(args, "up") && d.failUp {
		return errors.New("required variable TOKEN is missing a value")
	}
	if i := slices.Index(args, "build"); i >= 0 {
		for _, service := range args[i+1:] {
			switch {
			case d.reverted[service] != "":
				d.ids[forkImage("try", service)] = d.reverted[service]
			case slices.Contains(d.attested, service):
				d.ids[forkImage("try", service)] += "*"
			case !slices.Contains(d.cached, service):
				d.ids[forkImage("try", service)] += "'"
			}
		}
	}
	return nil
}

// A rebuild must build what the service builds on and what builds on it,
// restart exactly the services whose images differ from the ones they started
// on, with the ones sharing their namespaces, and leave data stores alone.
func TestRebuildRestartsWhatUsesTheNewImages(t *testing.T) {
	d := &imageDocker{fakeDocker: &fakeDocker{t: t}, ids: map[string]string{"bort-fork-try:base": "sha256:b", "bort-fork-try:web": "sha256:w", "bort-fork-try:tool": "sha256:t"}}
	e := testEngine(t, d)
	dir := e.forkDir("try")
	write := func(file string, value any) {
		if err := writeJSONAtomic(filepath.Join(dir, file), value); err != nil {
			t.Fatal(err)
		}
	}
	write("build.json", map[string]any{"services": map[string]any{
		"base": map[string]any{"build": map[string]any{}},
		"web":  map[string]any{"build": map[string]any{"additional_contexts": map[string]any{"shop/base": "service:base"}}},
		"tool": map[string]any{"build": map[string]any{}},
	}})
	compose := map[string]any{"services": map[string]any{
		"web":    map[string]any{"image": "bort-fork-try:web"},
		"worker": map[string]any{"image": "bort-fork-try:web"},
		"proxy":  map[string]any{"image": "nginx", "network_mode": "service:web"},
		"job":    map[string]any{"image": "alpine", "volumes": []any{map[string]any{"type": "image", "source": "bort-fork-try:base"}}},
		"helper": map[string]any{"image": "bort-fork-try:tool"},
		"db":     map[string]any{"image": "sha256:pg"},
	}}
	write("compose.json", compose)
	var started forkCompose
	if err := readJSON(filepath.Join(dir, "compose.json"), &started); err != nil {
		t.Fatal(err)
	}
	fingerprints, err := e.startedImages(context.Background(), "try", started)
	if err != nil {
		t.Fatal(err)
	}
	record := ForkRecord{APIVersion: forkAPIVersion, Name: "try", Kind: KindWorkspace, Endpoint: e.endpoint, ComposeFile: filepath.Join(dir, "compose.json"),
		Workspace: &WorkspaceRecord{Path: filepath.Join(dir, "worktree")}, WorkingDir: "/w", EnvFiles: []string{"/w/.env"}, Started: fingerprints}
	write("fork.json", record)
	joined := func(args []string) string { return strings.Join(args, " ") }
	commands := func() (build, up string, removed []string) {
		for _, args := range d.runs {
			switch {
			case slices.Contains(args, "build"):
				build = joined(args)
			case slices.Contains(args, "up"):
				up = joined(args)
			case args[0] == "image":
				removed = append(removed, args[2])
			}
		}
		return build, up, removed
	}

	// web builds on base, so base is built too; the restart fails.
	d.failUp = true
	result, err := e.Rebuild(context.Background(), "try", "web")
	var forkErr *Error
	if !errors.As(err, &forkErr) || forkErr.Code != "restart_failed" || fmt.Sprint(result.Built) != "[base web]" {
		t.Fatalf("rebuild with a failing restart = %+v, %v", result, err)
	}
	build, up, removed := commands()
	if !strings.HasSuffix(build, "--env-file /w/.env --progress plain build base web") || !strings.Contains(build, "--project-directory /w") {
		t.Errorf("build = %q", build)
	}
	if !strings.HasSuffix(up, "--env-file /w/.env up -d --no-deps --force-recreate job proxy web worker") {
		t.Errorf("up = %q", up)
	}
	if len(removed) != 0 {
		t.Errorf("removed images %v before the restart succeeded", removed)
	}

	// The failed restart may have removed the old containers, so after the
	// change is reverted the retry restarts them, then removes the images
	// the failed rebuild built.
	d.runs, d.failUp, d.reverted = nil, false, map[string]string{"base": "sha256:b", "web": "sha256:w"}
	result, err = e.Rebuild(context.Background(), "try", "base")
	if err != nil || fmt.Sprint(result.Built, result.Restarted) != "[base web] [job proxy web worker]" {
		t.Fatalf("retry = %+v, %v; want base and web built, and job, proxy, web and worker restarted", result, err)
	}
	if _, _, removed := commands(); fmt.Sprint(removed) != "[sha256:b' sha256:w']" {
		t.Errorf("removed images %v, want the ones the failed rebuild built", removed)
	}

	// Nothing changed since, so nothing restarts, even when the build gave
	// the same image a new ID.
	d.runs, d.reverted, d.cached, d.attested = nil, nil, []string{"base"}, []string{"web"}
	if result, err := e.Rebuild(context.Background(), "try", "web"); err != nil || len(result.Restarted) != 0 || slices.ContainsFunc(d.runs, func(args []string) bool { return slices.Contains(args, "up") }) {
		t.Fatalf("rebuild without changes = %+v, %v, runs %v", result, err, d.runs)
	}

	if _, err := e.Rebuild(context.Background(), "try", "db"); !errors.As(err, &forkErr) || forkErr.Code != "not_built" || !strings.Contains(err.Error(), "base, tool, web") {
		t.Fatalf("rebuild of a data store = %v", err)
	}
	record.Workspace = nil
	write("fork.json", record)
	if _, err := e.Rebuild(context.Background(), "try", "web"); !errors.As(err, &forkErr) || forkErr.Code != "not_built" || !strings.Contains(err.Error(), "stack fork") {
		t.Fatalf("rebuild of a stack fork = %v", err)
	}
}
