package dokploy_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aikins01/bort/internal/analyzer"
	"github.com/aikins01/bort/internal/manifest"
	"github.com/aikins01/bort/internal/source"
	"github.com/aikins01/bort/internal/source/dokploy"
)

type dockerFixture struct {
	manifest manifest.Manifest
	err      error
}

func (f dockerFixture) Scan(context.Context, source.ScanOptions) (manifest.Manifest, error) {
	return f.manifest, f.err
}

func compose(id, appName string) map[string]any {
	return map[string]any{"composeId": id, "environmentId": "e", "name": "same display name", "appName": appName, "serverId": nil, "composeType": "docker-compose", "sourceType": "raw", "composeFile": "services:\n  web:\n    image: nginx\n    environment:\n      PASSWORD: secret-marker\n", "env": "TOKEN=secret-marker\n", "domains": []any{map[string]any{"host": "app.example", "port": 8080, "serviceName": "web"}}, "mounts": []any{map[string]any{"mountId": "m", "type": "file", "filePath": "config", "mountPath": "/config", "content": "secret-marker"}}}
}

func scanner(t *testing.T, items []map[string]any, native bool) *dokploy.Scanner {
	t.Helper()
	env := map[string]any{"environmentId": "e", "name": "production", "compose": items}
	for _, kind := range []string{"applications", "postgres", "mysql", "mariadb", "mongo", "redis", "libsql"} {
		env[kind] = []any{}
	}
	if native {
		env["applications"] = []any{map[string]any{"applicationId": "native", "name": "native"}}
		env["postgres"] = []any{map[string]any{"postgresId": "db", "name": "db"}}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("x-api-key") != "token" {
			t.Error("unexpected method or authentication")
		}
		var out any
		switch r.URL.Path {
		case "/api/project.all":
			out = []any{map[string]any{"projectId": "p"}}
		case "/api/project.one":
			out = map[string]any{"projectId": "p", "name": "project", "environments": []any{env}}
		case "/api/compose.one":
			for _, item := range items {
				if item["composeId"] == r.URL.Query().Get("composeId") {
					out = item
				}
			}
		default:
			t.Errorf("unexpected API %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	s, err := dokploy.NewScanner(srv.URL, "token")
	if err != nil {
		t.Fatal(err)
	}
	services := []manifest.Service{}
	for _, item := range items {
		key := item["appName"].(string)
		services = append(services, manifest.Service{ID: item["composeId"].(string), Name: "ignored", Image: "nginx", Labels: map[string]string{"com.docker.compose.project": key, "com.docker.compose.service": "web", "com.docker.compose.project.working_dir": "/etc/dokploy/compose/" + key + "/code", "password": "secret-marker"}, Environment: []manifest.EnvVar{{Name: "PASSWORD", Value: "secret-marker", ValueKnown: true}}, Healthcheck: &manifest.Healthcheck{Test: []string{"secret-marker"}}, Mounts: []manifest.Mount{{Type: "volume", Name: "data", Target: "/data"}}})
		services[len(services)-1].Name = key + "-web-1"
		services[len(services)-1].Networks = []manifest.ServiceNetwork{{Name: "shared", NetworkID: "network-id"}}
	}
	s.Docker = dockerFixture{manifest: manifest.Manifest{Source: manifest.Source{DockerEngineID: "engine"}, Apps: []manifest.App{{Services: services}}, Volumes: []manifest.Volume{{Name: "data", Mountpoint: "/vol/data", Options: map[string]string{"password": "secret-marker"}}}, Networks: []manifest.Network{{ID: "network-id", Name: "shared", Labels: map[string]string{"password": "secret-marker"}}, {ID: "unrelated", Name: "unrelated"}}}}
	return s
}

func hasWarning(a manifest.App, code string) bool {
	for _, w := range a.Warnings {
		if w.Code == "dokploy."+code {
			return true
		}
	}
	return false
}

func TestCompleteInventoryAndUnsupportedCoexist(t *testing.T) {
	items := []map[string]any{compose("a", "unique-a"), compose("b", "unique-b")}
	items[0]["domains"].([]any)[0].(map[string]any)["https"] = true
	for _, item := range items {
		item["mounts"] = []any{}
	}
	s := scanner(t, items, true)
	m, err := s.Scan(context.Background(), source.ScanOptions{IncludeEnvValues: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Apps) != 4 || m.Source.Platform != "dokploy" || m.Source.DockerEngineID != "engine" || len(m.Volumes) != 1 || len(m.Networks) != 1 || m.Networks[0].ID != "network-id" || len(m.Networks[0].Labels) != 0 {
		t.Fatalf("incomplete inventory: %#v", m)
	}
	for _, a := range m.Apps {
		if a.Runtime != "compose" {
			if !hasWarning(a, "unsupported_resource") {
				t.Fatal("native resource not blocked")
			}
			continue
		}
		topology := analyzer.TopologyForAppInManifest(m, a)
		if len(topology.SourceServices) != 1 || topology.SourceServices[0].ServiceName != "web" || topology.SourceServices[0].ContainerName != a.Metadata["dokploy.appName"]+"-web-1" {
			t.Fatalf("container identity lost at analyzer boundary: %+v", topology.SourceServices)
		}
		if len(a.Warnings) != 0 || len(a.Services) != 1 || a.Services[0].Name != a.Metadata["dokploy.appName"]+"-web-1" || a.Services[0].Labels["com.docker.compose.service"] != "web" || len(a.Services[0].Mounts) != 1 || len(a.Routes) != 1 || a.Routes[0].Port != "8080" || a.Compose == nil || !strings.Contains(a.Compose.Raw, "secret-marker") || a.Metadata["dokploy.env"] != "TOKEN=secret-marker\n" || a.Metadata["dokploy.projectId"] != "p" || a.Metadata["dokploy.composeType"] != "docker-compose" {
			t.Fatalf("bad compose: %#v", a)
		}
		wantHost := "app.example"
		if a.Metadata["dokploy.appName"] == "unique-a" {
			wantHost = "https://app.example"
		}
		if a.Routes[0].Host != wantHost {
			t.Fatalf("route protocol lost: got %s, want %s", a.Routes[0].Host, wantHost)
		}
	}
}

func TestDefaultPayloadNeverLeaksSecrets(t *testing.T) {
	s := scanner(t, []map[string]any{compose("a", "unique-a")}, false)
	m, err := s.Scan(context.Background(), source.ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(m)
	if strings.Contains(string(encoded), "secret-marker") || m.Apps[0].Compose != nil || !hasWarning(m.Apps[0], "payload_redacted") {
		t.Fatalf("secret leak or missing redaction warning: %s", encoded)
	}
}

func TestDuplicateRuntimeNamesAreNotGuessed(t *testing.T) {
	s := scanner(t, []map[string]any{compose("a", "collision"), compose("b", "collision")}, false)
	m, err := s.Scan(context.Background(), source.ScanOptions{IncludeEnvValues: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range m.Apps {
		if len(a.Services) != 0 || !hasWarning(a, "ambiguous_runtime") {
			t.Fatalf("ambiguous attachment: %#v", a)
		}
	}
}

func TestMissingAndUnavailableRuntime(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{{nil, "runtime_missing"}, {errors.New("secret-marker"), "runtime_unavailable"}} {
		s := scanner(t, []map[string]any{compose("a", "unique")}, false)
		s.Docker = dockerFixture{err: tc.err}
		m, err := s.Scan(context.Background(), source.ScanOptions{IncludeEnvValues: true})
		if err != nil {
			t.Fatal(err)
		}
		if !hasWarning(m.Apps[0], tc.code) {
			t.Fatalf("missing %s", tc.code)
		}
	}
}

func TestUnsupportedModes(t *testing.T) {
	for _, tc := range []struct {
		field string
		value any
		code  string
	}{{"composeType", "stack", "unsupported_compose_type"}, {"composeType", "", "unsupported_compose_type"}, {"serverId", "remote", "remote_server"}, {"sourceType", "github", "unsupported_source_type"}, {"command", "up --custom", "custom_command"}, {"composeFile", "services:\n  web:\n    build: .\n", "unsupported_build"}} {
		t.Run(tc.code+tc.field, func(t *testing.T) {
			item := compose("a", "unique")
			item[tc.field] = tc.value
			s := scanner(t, []map[string]any{item}, false)
			m, err := s.Scan(context.Background(), source.ScanOptions{IncludeEnvValues: true})
			if err != nil {
				t.Fatal(err)
			}
			if !hasWarning(m.Apps[0], tc.code) {
				t.Fatalf("missing %s", tc.code)
			}
			if tc.field == "serverId" && len(m.Apps[0].Services) != 0 {
				t.Fatal("remote attached locally")
			}
		})
	}
}

func TestReadFailuresAreClosedAndSanitized(t *testing.T) {
	for _, body := range []string{`null`, `{}`, `[{"projectId":"p"}]`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/project.one" {
				w.WriteHeader(403)
				_, _ = w.Write([]byte("secret-marker"))
				return
			}
			_, _ = w.Write([]byte(body))
		}))
		s, err := dokploy.NewScanner(srv.URL, "token")
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.Scan(context.Background(), source.ScanOptions{})
		srv.Close()
		if err == nil || strings.Contains(err.Error(), "secret-marker") {
			t.Fatalf("unexpected error: %v", err)
		}
	}
}

func TestIncompleteDetailFailsClosed(t *testing.T) {
	for _, field := range []string{"serverId", "domains", "mounts", "environmentId"} {
		item := compose("a", "unique")
		delete(item, field)
		s := scanner(t, []map[string]any{item}, false)
		if _, err := s.Scan(context.Background(), source.ScanOptions{}); err == nil {
			t.Fatalf("accepted missing %s", field)
		}
	}
}

func TestUnprovenRuntimeAndPartialServicesBlocked(t *testing.T) {
	for _, field := range []string{"com.docker.compose.project.working_dir", "com.docker.compose.service"} {
		s := scanner(t, []map[string]any{compose("a", "unique")}, false)
		fixture := s.Docker.(dockerFixture)
		fixture.manifest.Apps[0].Services[0].Labels[field] = "unrelated"
		s.Docker = fixture
		m, err := s.Scan(context.Background(), source.ScanOptions{IncludeEnvValues: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(m.Apps[0].Services) != 0 || !hasWarning(m.Apps[0], "ambiguous_runtime") || !hasWarning(m.Apps[0], "runtime_incomplete") {
			t.Fatal("unproven evidence accepted")
		}
	}
	item := compose("a", "unique")
	item["composeFile"] = "services:\n  web:\n    image: nginx\n  worker:\n    image: nginx\n"
	s := scanner(t, []map[string]any{item}, false)
	m, err := s.Scan(context.Background(), source.ScanOptions{IncludeEnvValues: true})
	if err != nil {
		t.Fatal(err)
	}
	if !hasWarning(m.Apps[0], "runtime_incomplete") {
		t.Fatal("missing declared service not blocked")
	}
}

func TestTokenRedirectAndURLGuards(t *testing.T) {
	hits := 0
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++; t.Error("redirect followed") }))
	defer destination.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, destination.URL, http.StatusFound) }))
	defer origin.Close()
	s, err := dokploy.NewScanner(origin.URL, "token")
	if err != nil {
		t.Fatal(err)
	}
	s.HTTPClient = origin.Client() // Injected clients cannot bypass redirect policy.
	_, err = s.Scan(context.Background(), source.ScanOptions{})
	if err == nil || hits != 0 {
		t.Fatalf("redirect not blocked: %v", err)
	}
	for _, u := range []string{"http://example.com", "https://user:pass@example.com", "https://example.com?secret=x", "https://example.com/#x", "ftp://localhost", "https://example.com:0"} {
		if _, err := dokploy.NewScanner(u, "token"); err == nil {
			t.Fatalf("accepted %s", u)
		}
	}
}

func TestExternalComposeDependenciesAreBlocked(t *testing.T) {
	for _, tc := range []struct {
		name, service, top string
		blocked            bool
	}{
		{"env-file", "    env_file: .env.production\n", "", true},
		{"label-file", "    label_file: ./labels\n", "", true},
		{"extends", "    extends: {file: other.yml, service: base}\n", "", true},
		{"include", "", "include: [other.yml]\n", true},
		{"config", "    configs: [config]\n", "configs: {config: {file: ./config}}\n", true},
		{"secret", "    secrets: [password]\n", "secrets: {password: {file: ./password}}\n", true},
		{"bind-short", "    volumes: ['./config:/config']\n", "", true},
		{"bind-long", "    volumes: [{type: bind, source: /etc/config, target: /config}]\n", "", true},
		{"interpolated", "    volumes: ['${DATA}:/data']\n", "", true},
		{"external-volume", "    volumes: [data:/data]\n", "volumes: {data: {external: true}}\n", true},
		{"volume-driver-files", "    volumes: [data:/data]\n", "volumes: {data: {driver_opts: {device: /srv/data}}}\n", true},
		{"named-volume", "    volumes: [data:/data]\n", "volumes: {data: {}}\n", false},
		{"nonexternal-volume", "    volumes: [data:/data]\n", "volumes: {data: {external: false}}\n", false},
		{"named-volume-long", "    volumes: [{type: volume, source: data, target: /data}]\n", "volumes: {data: {}}\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := compose("a", "unique")
			item["mounts"] = []any{}
			item["composeFile"] = "services:\n  web:\n    image: nginx\n" + tc.service + tc.top
			s := scanner(t, []map[string]any{item}, false)
			m, err := s.Scan(context.Background(), source.ScanOptions{IncludeEnvValues: true})
			if err != nil {
				t.Fatal(err)
			}
			if hasWarning(m.Apps[0], "external_dependencies") != tc.blocked {
				t.Fatalf("dependency classification: %+v", m.Apps[0].Warnings)
			}
		})
	}
	// API file payloads remain evidence, not an assertion that the bundle restores them.
	s := scanner(t, []map[string]any{compose("a", "unique")}, false)
	m, err := s.Scan(context.Background(), source.ScanOptions{IncludeEnvValues: true})
	if err != nil {
		t.Fatal(err)
	}
	if !hasWarning(m.Apps[0], "external_dependencies") || m.Apps[0].Storages[0].Content != "secret-marker" {
		t.Fatal("API file dependency not retained and gated")
	}
}
