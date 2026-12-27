//go:build !windows

package fork

import (
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite golden files")

func TestLinkedWorkspaceMounts(t *testing.T) {
	root := t.TempDir()
	plan := rewritePlan{WorkspaceRoot: root, ExistingWorktree: true}
	for _, target := range []string{root, t.TempDir()} {
		path := filepath.Join(root, "link")
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		mount := map[string]any{"type": "bind", "source": path, "target": "/app", "bind": map[string]any{"create_host_path": true}}
		out, err := rewriteMounts("web", []any{mount}, plan)
		if target == root {
			if err != nil || len(out) != 1 || out[0].(map[string]any)["bind"].(map[string]any)["create_host_path"] != false {
				t.Fatalf("local bind: %v %v", mount, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), "writable") {
			t.Fatalf("outside bind: %v", err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReplacementStoreRoutes(t *testing.T) {
	config := parseRendered(t, `{"services":{"app":{"image":"alpine:3"},"metrics":{"image":"alpine:3"}}}`)
	images := map[string]string{"app": "postgres:17-alpine", "metrics": "prometheuscommunity/postgres-exporter:latest"}
	services := sortedKeys(images)
	routes := planRoutes(config, services, renderedKinds(config, services, images))
	if len(routes) != 1 || routes[0].Name != "app" || routes[0].Port != 5432 {
		t.Fatalf("replacement routes: %+v", routes)
	}
	config = parseRendered(t, `{"services":{"metrics":{"image":"prometheuscommunity/postgres-exporter:latest"},"cache":{"image":"oliver006/redis_exporter:v1","ports":[{"target":9121}]}}}`)
	services = []string{"cache", "metrics"}
	routes = planRoutes(config, services, renderedKinds(config, services, nil))
	if len(routes) != 1 || routes[0].Name != "cache" || routes[0].Port != 9121 {
		t.Fatalf("exporter routes: %+v", routes)
	}
}

func loadRendered(t *testing.T, name string) renderedCompose {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "rewrite", name))
	if err != nil {
		t.Fatal(err)
	}
	var rendered renderedCompose
	if err := json.Unmarshal(data, &rendered); err != nil {
		t.Fatal(err)
	}
	return rendered
}

func TestPostgresMountCannotHideCapturedData(t *testing.T) {
	plan := rewritePlan{StoreMounts: map[string]storeMount{"db": {Target: "/data", PGData: "/data/pg/cluster", Volume: "bort-store-db"}}}
	for _, target := range []string{"/data/pg", "/data/pg/cluster", "/data/pg/cluster/", "/data/pg/cluster/base", "/data/log"} {
		_, err := rewriteMounts("db", []any{map[string]any{"type": "volume", "target": target}}, plan)
		if (err == nil) != (target == "/data/log") {
			t.Errorf("mount %s: %v", target, err)
		}
	}
}

func workspacePlan(rendered renderedCompose) rewritePlan {
	services := []string{"cache", "db", "web", "writer"}
	kinds := map[string]string{"db": kindPostgres, "cache": kindRedis}
	routes := planRoutes(rendered, services, kinds)
	for i := range routes {
		if routes[i].Kind == kindPostgres {
			routes[i].User, routes[i].Database = "app", "shop"
		}
	}
	return rewritePlan{
		Fork:          "try-checkout",
		SourceProject: "bortshop",
		Services:      services,
		Images:        map[string]string{"db": "sha256:pg", "cache": "sha256:redis", "web": "sha256:web", "writer": "bort-fork-try-checkout:writer"},
		Volumes: map[string]string{
			"uploads":          "bort-fork-try-checkout-uploads",
			"bort-store-db":    "bort-fork-try-checkout-store-db",
			"bort-store-cache": "bort-fork-try-checkout-store-cache",
		},
		StoreMounts: map[string]storeMount{
			"db":    {Target: "/var/lib/postgresql/data", Volume: "bort-store-db"},
			"cache": {Target: "/data", Volume: "bort-store-cache"},
		},
		WorkspaceRoot: "/work/tree",
		Routes:        routes,
		Platform:      "linux/amd64",
	}
}

func TestRewriteComposeGolden(t *testing.T) {
	rendered := loadRendered(t, "workspace.input.json")
	out, err := rewriteCompose(rendered, workspacePlan(rendered))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.MarshalIndent(out, "", "  ")
	golden := filepath.Join("testdata", "rewrite", "workspace.golden.json")
	if *update {
		if err := os.WriteFile(golden, append(got, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != strings.TrimSpace(string(want)) {
		t.Fatalf("rewritten compose differs from %s; rerun with -update and review the diff\n%s", golden, got)
	}
}

// The golden file pins the whole output; these checks name the properties
// that keep a fork off production, so a golden update cannot quietly drop
// them.
func TestRewriteComposeIsolationProperties(t *testing.T) {
	rendered := loadRendered(t, "workspace.input.json")
	out, err := rewriteCompose(rendered, workspacePlan(rendered))
	if err != nil {
		t.Fatal(err)
	}
	if out["name"] != "bort-fork-try-checkout" {
		t.Fatalf("project = %v", out["name"])
	}
	networks := out["networks"].(map[string]any)
	if len(networks) != 2 || networks["fork"].(map[string]any)["internal"] != true {
		t.Fatalf("networks = %v", networks)
	}
	services := out["services"].(map[string]any)
	if _, ok := services["mailer"]; ok {
		t.Fatal("a service the source does not run was included")
	}
	for name, raw := range services {
		service := raw.(map[string]any)
		labels := service["labels"].(map[string]any)
		for key := range labels {
			if strings.HasPrefix(key, "caddy") || strings.HasPrefix(key, "coolify.") || strings.HasPrefix(key, "traefik.") && key != "traefik.enable" {
				t.Errorf("%s kept routing label %s", name, key)
			}
		}
		if labels["traefik.enable"] != "false" || labels["bort.fork"] != "try-checkout" {
			t.Errorf("%s labels = %v", name, labels)
		}
		if service["restart"] != "no" {
			t.Errorf("%s restart = %v", name, service["restart"])
		}
		if name == ingressService {
			for _, port := range service["ports"].([]any) {
				if port.(map[string]any)["host_ip"] != "127.0.0.1" || port.(map[string]any)["published"] != nil {
					t.Errorf("ingress publishes %v", port)
				}
			}
			continue
		}
		if _, ok := service["ports"]; ok {
			t.Errorf("%s still publishes ports", name)
		}
		if attached, ok := service["networks"].(map[string]any); !ok || len(attached) != 1 || attached["fork"] == nil && name == "web" {
			t.Errorf("%s networks = %v", name, service["networks"])
		}
	}
	web := services["web"].(map[string]any)
	if web["image"] != "sha256:web" || web["pull_policy"] != "never" || web["container_name"] != nil {
		t.Fatalf("web = %v", web)
	}
	if hosts := web["extra_hosts"].([]any); len(hosts) != 1 || hosts[0] != "api.internal=10.0.0.5" {
		t.Fatalf("extra_hosts = %v", hosts)
	}
	if aliases := web["networks"].(map[string]any)["fork"].(map[string]any)["aliases"].([]any); len(aliases) != 2 {
		t.Fatalf("aliases = %v", aliases)
	}
	if deps := web["depends_on"].(map[string]any); len(deps) != 1 || deps["db"] == nil {
		t.Fatalf("depends_on = %v", deps)
	}
	writer := services["writer"].(map[string]any)
	if writer["image"] != "bort-fork-try-checkout:writer" || writer["pull_policy"] != "never" || writer["build"] != nil {
		t.Fatalf("a built service must run the fork's image and never build or pull: %v", writer)
	}
	db := services["db"].(map[string]any)
	mounts := db["volumes"].([]any)
	if len(mounts) != 1 || mounts[0].(map[string]any)["source"] != "bort-store-db" {
		t.Fatalf("db mounts = %v", mounts)
	}
	volumes := out["volumes"].(map[string]any)
	if _, ok := volumes["pgdata"]; ok || volumes["uploads"].(map[string]any)["external"] != true {
		t.Fatalf("volumes = %v", volumes)
	}
}

func TestRewriteComposeRefusals(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(services map[string]any, plan *rewritePlan)
		code   string
	}{
		{"host network", func(s map[string]any, _ *rewritePlan) { s["web"].(map[string]any)["network_mode"] = "host" }, "network_mode"},
		{"bridge network", func(s map[string]any, _ *rewritePlan) { s["web"].(map[string]any)["network_mode"] = "bridge" }, "network_mode"},
		{"container network", func(s map[string]any, _ *rewritePlan) {
			s["web"].(map[string]any)["network_mode"] = "container:abc"
		}, "network_mode"},
		{"docker socket", func(s map[string]any, _ *rewritePlan) {
			s["web"].(map[string]any)["volumes"] = []any{map[string]any{"type": "bind", "source": "/var/run/docker.sock", "target": "/var/run/docker.sock", "read_only": true}}
		}, "docker_socket"},
		{"writable bind outside workspace", func(s map[string]any, _ *rewritePlan) {
			s["web"].(map[string]any)["volumes"] = []any{map[string]any{"type": "bind", "source": "/srv/uploads", "target": "/uploads"}}
		}, "writable_bind"},
		{"writable bind in a stack fork", func(s map[string]any, p *rewritePlan) { p.WorkspaceRoot = "" }, "writable_bind"},
		{"directory holding the Docker socket", func(s map[string]any, p *rewritePlan) {
			p.DockerSockets = []string{"/home/alice/.docker/run/docker.sock"}
			s["web"].(map[string]any)["volumes"] = []any{map[string]any{"type": "bind", "source": "/home/alice/.docker", "target": "/cfg", "read_only": true}}
		}, "docker_socket"},
		{"running service missing from compose", func(_ map[string]any, p *rewritePlan) { p.Services = append(p.Services, "ghost") }, "service_not_defined"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rendered := loadRendered(t, "workspace.input.json")
			plan := workspacePlan(rendered)
			tc.mutate(rendered["services"].(map[string]any), &plan)
			_, err := rewriteCompose(rendered, plan)
			var forkErr *Error
			if !errors.As(err, &forkErr) || forkErr.Code != tc.code {
				t.Fatalf("error = %v, want code %s", err, tc.code)
			}
		})
	}
	rendered := loadRendered(t, "workspace.input.json")
	plan := workspacePlan(rendered)
	rendered["services"].(map[string]any)["web"].(map[string]any)["network_mode"] = "service:db"
	if _, err := rewriteCompose(rendered, plan); err != nil {
		t.Fatalf("sharing a forked service's network must be allowed: %v", err)
	}
}

func TestStateDir(t *testing.T) {
	env := func(values map[string]string) func(string) string {
		return func(key string) string { return values[key] }
	}
	cases := []struct {
		env  map[string]string
		goos string
		want string
	}{
		{map[string]string{"BORT_STATE_DIR": "/custom", "HOME": "/home/a"}, "linux", "/custom"},
		{map[string]string{"HOME": "/home/a", "XDG_STATE_HOME": "/xdg"}, "linux", "/xdg/bort"},
		{map[string]string{"HOME": "/home/a", "XDG_STATE_HOME": "relative"}, "linux", "/home/a/.local/state/bort"},
		{map[string]string{"HOME": "/home/a"}, "linux", "/home/a/.local/state/bort"},
		{map[string]string{"HOME": "/Users/a", "XDG_STATE_HOME": "/xdg"}, "darwin", "/Users/a/Library/Application Support/bort"},
	}
	for _, tc := range cases {
		got, err := StateDir(env(tc.env), tc.goos)
		if err != nil || got != tc.want {
			t.Errorf("StateDir(%v, %s) = %q, %v; want %q", tc.env, tc.goos, got, err, tc.want)
		}
	}
	if _, err := StateDir(env(map[string]string{}), "linux"); err == nil {
		t.Error("StateDir without HOME or BORT_STATE_DIR must fail")
	}
}
