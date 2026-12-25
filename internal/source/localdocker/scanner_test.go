package localdocker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aikins01/bort/internal/manifest"
	"github.com/aikins01/bort/internal/source"
)

func TestScannerDockerCommandRequiresSystemSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is Unix-only")
	}
	bin := filepath.Join(t.TempDir(), "docker")
	marker := filepath.Join(t.TempDir(), "executed")
	script := "#!/bin/sh\ntouch " + marker + "\nprintf '%s' \"$DOCKER_HOST\"\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	for _, setting := range []struct {
		key   string
		value string
	}{
		{key: "DOCKER_HOST", value: "ssh://remote.example"},
		{key: "DOCKER_CONTEXT", value: "production"},
		{key: "DOCKER_TLS_VERIFY", value: "1"},
		{key: "DOCKER_CERT_PATH", value: "/tmp/remote-certs"},
	} {
		t.Run(setting.key, func(t *testing.T) {
			for _, key := range []string{"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH"} {
				t.Setenv(key, "")
			}
			t.Setenv(setting.key, setting.value)
			_, err := (&Scanner{DockerPath: bin}).run(context.Background(), "ps", "-aq")
			if err == nil || !strings.Contains(err.Error(), setting.key) {
				t.Fatalf("expected %s refusal, got %v", setting.key, err)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("Docker command ran despite %s refusal: %v", setting.key, err)
			}
		})
	}

	for _, key := range []string{"DOCKER_CONTEXT", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH"} {
		t.Setenv(key, "")
	}
	t.Setenv("DOCKER_HOST", "")
	out, err := (&Scanner{DockerPath: bin}).run(context.Background(), "ps", "-aq")
	if err != nil {
		t.Fatalf("system socket command failed: %v", err)
	}
	if string(out) != "unix:///var/run/docker.sock" {
		t.Fatalf("Docker command saw DOCKER_HOST=%q", out)
	}
}

func TestRoutesFromLabelsExtractsHostsAndServicePort(t *testing.T) {
	labels := map[string]string{
		"traefik.http.routers.web.rule":                          "Host(`app.example.com`, `www.example.com`) || PathPrefix(`/`)",
		"traefik.http.routers.web.service":                       "app-svc",
		"traefik.http.services.app-svc.loadbalancer.server.port": "3000",
	}

	routes := routesFromLabels("web-1", labels)
	if len(routes) != 2 {
		t.Fatalf("expected 2 routes, got %d", len(routes))
	}

	seen := map[string]bool{}
	for _, route := range routes {
		seen[route.Host] = true
		if route.ServiceName != "web-1" {
			t.Fatalf("expected service name web-1, got %q", route.ServiceName)
		}
		if route.Port != "3000" {
			t.Fatalf("expected port 3000, got %q", route.Port)
		}
	}

	if !seen["app.example.com"] || !seen["www.example.com"] {
		t.Fatalf("expected app.example.com and www.example.com, got %#v", seen)
	}
}

func TestCaddyRoutesFromLabelsExtractsHostsAndPort(t *testing.T) {
	labels := map[string]string{
		"caddy_ingress_network":                                  "coolify",
		"caddy_0":                                                "https://app.example.com",
		"caddy_0.handle_path.0_reverse_proxy":                    "{{upstreams 3000}}",
		"caddy_1":                                                "https://api.example.com/v1",
		"caddy_1.handle_path.1_reverse_proxy":                    "{{upstreams}}",
		"traefik.http.routers.web.rule":                          "Host(`legacy.example.com`)",
		"traefik.http.routers.web.service":                       "app-svc",
		"traefik.http.services.app-svc.loadbalancer.server.port": "8080",
	}

	caddyRoutes := caddyRoutesFromLabels("web-1", labels)
	if len(caddyRoutes) != 2 {
		t.Fatalf("expected 2 caddy routes, got %#v", caddyRoutes)
	}
	byHost := map[string]manifest.Route{}
	for _, route := range caddyRoutes {
		byHost[route.Host] = route
	}
	if got, ok := byHost["app.example.com"]; !ok || got.Port != "3000" || got.Source != "caddy_0" {
		t.Fatalf("expected app.example.com on port 3000 from caddy_0, got %#v", got)
	}
	if got, ok := byHost["api.example.com"]; !ok || got.Port != "" || got.Source != "caddy_1" {
		t.Fatalf("expected api.example.com with empty port from caddy_1, got %#v", got)
	}
}

func TestCaddyRoutesFromLabelsIgnoresInvalidValues(t *testing.T) {
	labels := map[string]string{
		"caddy_0":               "https://192.168.1.1",
		"caddy_1":               "",
		"caddy_ingress_network": "coolify",
	}
	if got := caddyRoutesFromLabels("svc", labels); len(got) != 0 {
		t.Fatalf("expected no routes, got %#v", got)
	}
}

func TestEnvVarsRedactValuesByDefault(t *testing.T) {
	vars := envVars([]string{"PASSWORD=s3cr3t", "PORT=3000"}, false)
	if len(vars) != 2 {
		t.Fatalf("expected 2 env vars, got %d", len(vars))
	}

	for _, env := range vars {
		if env.ValueKnown {
			t.Fatalf("expected %s to be redacted", env.Name)
		}
		if env.Name == "PASSWORD" && !env.Sensitive {
			t.Fatal("expected PASSWORD to be marked sensitive")
		}
	}
}

func TestEnvVarsCanIncludeValues(t *testing.T) {
	vars := envVars([]string{"PORT=3000"}, true)
	if len(vars) != 1 {
		t.Fatalf("expected 1 env var, got %d", len(vars))
	}
	if !vars[0].ValueKnown || vars[0].Value != "3000" {
		t.Fatalf("expected PORT value to be included, got %#v", vars[0])
	}
}

func TestInspectContainersChunksIDs(t *testing.T) {
	ids := make([]string, 205)
	for i := range ids {
		ids[i] = fmt.Sprintf("container-%03d", i)
	}

	inspectCalls := []int{}
	scanner := &Scanner{
		runCommand: func(_ context.Context, args ...string) ([]byte, error) {
			switch {
			case len(args) == 2 && args[0] == "ps" && args[1] == "-aq":
				return []byte(strings.Join(ids, "\n")), nil
			case len(args) > 0 && args[0] == "inspect":
				inspectCalls = append(inspectCalls, len(args)-1)
				return inspectContainersJSON(t, args[1:]), nil
			default:
				return nil, fmt.Errorf("unexpected docker args: %v", args)
			}
		},
	}

	containers, err := scanner.inspectContainers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(containers) != len(ids) {
		t.Fatalf("expected %d containers, got %d", len(ids), len(containers))
	}
	wantCalls := []int{100, 100, 5}
	if fmt.Sprint(inspectCalls) != fmt.Sprint(wantCalls) {
		t.Fatalf("expected inspect chunks %v, got %v", wantCalls, inspectCalls)
	}
}

func TestHealthcheckFromConfig(t *testing.T) {
	hc := healthcheckFromConfig(&healthcheckConfig{
		Test:        []string{"CMD", "curl", "http://localhost"},
		Interval:    int64(30 * time.Second),
		Timeout:     int64(5 * time.Second),
		Retries:     3,
		StartPeriod: int64(10 * time.Second),
	})
	if hc == nil {
		t.Fatal("expected healthcheck, got nil")
	}
	if hc.Interval != "30s" || hc.Timeout != "5s" || hc.StartPeriod != "10s" {
		t.Fatalf("unexpected durations: %+v", hc)
	}
	if hc.Retries != 3 || len(hc.Test) != 3 {
		t.Fatalf("unexpected test/retries: %+v", hc)
	}

	if got := healthcheckFromConfig(nil); got != nil {
		t.Fatalf("expected nil for missing healthcheck, got %+v", got)
	}
	if got := healthcheckFromConfig(&healthcheckConfig{Test: []string{}}); got != nil {
		t.Fatalf("expected nil for empty test, got %+v", got)
	}
}

func TestInspectImageDigestsAggregatesUnique(t *testing.T) {
	containers := []containerInspect{
		{Image: "sha256:aaa"},
		{Image: "sha256:aaa"},
		{Image: "sha256:bbb"},
		{Image: ""},
	}

	calls := 0
	scanner := &Scanner{
		runCommand: func(_ context.Context, args ...string) ([]byte, error) {
			if len(args) < 2 || args[0] != "image" || args[1] != "inspect" {
				return nil, fmt.Errorf("unexpected docker args: %v", args)
			}
			calls++
			ids := args[2:]
			items := make([]map[string]any, 0, len(ids))
			for _, id := range ids {
				items = append(items, map[string]any{
					"Id":          id,
					"RepoDigests": []string{"registry.example.com/app@" + id},
				})
			}
			encoded, err := json.Marshal(items)
			if err != nil {
				t.Fatal(err)
			}
			return encoded, nil
		},
	}

	digests, err := scanner.inspectImageDigests(context.Background(), containers)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 docker call, got %d", calls)
	}
	if digests["sha256:aaa"] != "registry.example.com/app@sha256:aaa" {
		t.Fatalf("missing digest for aaa: %#v", digests)
	}
	if digests["sha256:bbb"] != "registry.example.com/app@sha256:bbb" {
		t.Fatalf("missing digest for bbb: %#v", digests)
	}
	if _, ok := digests[""]; ok {
		t.Fatal("expected empty image id to be skipped")
	}
}

func TestParseDuBytesAndInt64(t *testing.T) {
	got, err := parseDuBytes([]byte("12345\t/var/lib/docker/volumes/foo/_data\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got != 12345 {
		t.Fatalf("expected 12345, got %d", got)
	}
	if _, err := parseInt64("not-a-number"); err == nil {
		t.Fatal("expected error for non-numeric")
	}
	if _, err := parseDuBytes([]byte("")); err == nil {
		t.Fatal("expected error for empty du output")
	}
}

func TestScanPopulatesNewServiceFields(t *testing.T) {
	networkID := strings.Repeat("a", 64)
	scanner := &Scanner{
		Now: func() time.Time { return time.Unix(0, 0).UTC() },
		runCommand: func(_ context.Context, args ...string) ([]byte, error) {
			switch {
			case len(args) == 3 && args[0] == "info" && args[1] == "--format" && args[2] == "{{.ID}}":
				return []byte("engine-test\n"), nil
			case len(args) == 2 && args[0] == "ps" && args[1] == "-aq":
				return []byte("c1\n"), nil
			case len(args) > 0 && args[0] == "inspect":
				return []byte(`[{
					"Id":"c1","Name":"/api","Image":"sha256:abc",
					"Config":{"Image":"app:1","Env":["PORT=80"],"Labels":{},"Healthcheck":{"Test":["CMD","ok"],"Interval":1000000000,"Retries":2}},
					"State":{"Status":"running"},
					"Mounts":[{"Type":"volume","Name":"data","Source":"/var/lib/docker/volumes/data/_data","Destination":"/data","RW":true}],
					"NetworkSettings":{"Ports":{},"Networks":{"net":{"NetworkID":"` + networkID + `","IPAddress":"172.18.0.2"}}}
				}]`), nil
			case len(args) >= 2 && args[0] == "image" && args[1] == "inspect":
				return []byte(`[{"Id":"sha256:abc","RepoDigests":["registry/app@sha256:dead"]}]`), nil
			case len(args) == 3 && args[0] == "volume" && args[1] == "ls" && args[2] == "-q":
				return []byte("data\n"), nil
			case len(args) >= 2 && args[0] == "volume" && args[1] == "inspect":
				return []byte(`[{"Name":"data","Driver":"local","Mountpoint":"/var/lib/docker/volumes/data/_data","Scope":"local"}]`), nil
			case len(args) == 3 && args[0] == "network" && args[1] == "ls" && args[2] == "-q":
				return []byte("n1\n"), nil
			case len(args) >= 2 && args[0] == "network" && args[1] == "inspect":
				return []byte(`[{"Id":"` + networkID + `","Name":"net","Driver":"bridge","Scope":"local"}]`), nil
			}
			return nil, fmt.Errorf("unexpected docker args: %v", args)
		},
		measureCommand: func(_ context.Context, mountpoint string) (int64, int64, error) {
			if mountpoint != "/var/lib/docker/volumes/data/_data" {
				t.Fatalf("unexpected mountpoint %q", mountpoint)
			}
			return 4096, 12, nil
		},
	}

	m, err := scanner.Scan(context.Background(), source.ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if m.Source.DockerEngineID != "engine-test" {
		t.Fatalf("expected Docker engine identity, got %q", m.Source.DockerEngineID)
	}
	if len(m.Apps) != 1 || len(m.Apps[0].Services) != 1 {
		t.Fatalf("unexpected apps: %+v", m.Apps)
	}
	svc := m.Apps[0].Services[0]
	if svc.ImageID != "sha256:abc" {
		t.Fatalf("expected image id sha256:abc, got %q", svc.ImageID)
	}
	if svc.ImageDigest != "registry/app@sha256:dead" {
		t.Fatalf("expected digest, got %q", svc.ImageDigest)
	}
	if svc.Healthcheck == nil || svc.Healthcheck.Interval != "1s" || svc.Healthcheck.Retries != 2 {
		t.Fatalf("unexpected healthcheck: %+v", svc.Healthcheck)
	}
	if len(svc.Networks) != 1 || svc.Networks[0].NetworkID != networkID {
		t.Fatalf("expected full service network id %q, got %+v", networkID, svc.Networks)
	}
	if len(m.Networks) != 1 || m.Networks[0].ID != networkID {
		t.Fatalf("expected full top-level network id %q, got %+v", networkID, m.Networks)
	}
	if len(m.Volumes) != 1 {
		t.Fatalf("expected 1 volume, got %d", len(m.Volumes))
	}
	v := m.Volumes[0]
	if v.SizeBytes != 4096 || v.FileCount != 12 {
		t.Fatalf("unexpected volume metrics: %+v", v)
	}
}

func TestScanIgnoresDokployTargetComposeStacks(t *testing.T) {
	scanner := &Scanner{
		Now: func() time.Time { return time.Unix(0, 0).UTC() },
		runCommand: func(_ context.Context, args ...string) ([]byte, error) {
			switch {
			case len(args) == 3 && args[0] == "info" && args[1] == "--format" && args[2] == "{{.ID}}":
				return []byte("engine-test\n"), nil
			case len(args) == 2 && args[0] == "ps" && args[1] == "-aq":
				return []byte("source\ntarget\ndokploy\ndokploy-db\ndokploy-traefik\ndokploy-traefik-swarm\ndokploy-monitoring\ndokploy-fwd\ndokploy-backup\n"), nil
			case len(args) > 0 && args[0] == "inspect":
				return []byte(`[
					{"Id":"source","Name":"/source-api","Image":"sha256:source","Config":{"Image":"app:1","Labels":{"com.docker.compose.project":"source-api","com.docker.compose.project.working_dir":"/data/coolify/app/source-api"}},"State":{"Status":"running"},"Mounts":[],"NetworkSettings":{"Ports":{},"Networks":{}}},
					{"Id":"target","Name":"/compose-noisy-source-api-1","Image":"sha256:target","Config":{"Image":"app:1","Labels":{"com.docker.compose.project":"compose-noisy","com.docker.compose.project.working_dir":"/etc/dokploy/compose/compose-noisy/code"}},"State":{"Status":"running"},"Mounts":[],"NetworkSettings":{"Ports":{},"Networks":{}}},
					{"Id":"dokploy","Name":"/dokploy.1.task","Image":"sha256:dokploy","Config":{"Image":"dokploy/dokploy:latest","Labels":{"com.docker.swarm.service.name":"dokploy"}},"State":{"Status":"running"},"Mounts":[],"NetworkSettings":{"Ports":{},"Networks":{}}},
					{"Id":"dokploy-db","Name":"/dokploy-postgres.1.task","Image":"sha256:db","Config":{"Image":"postgres:16","Labels":{"com.docker.swarm.service.name":"dokploy-postgres"}},"State":{"Status":"running"},"Mounts":[],"NetworkSettings":{"Ports":{},"Networks":{}}},
					{"Id":"dokploy-traefik","Name":"/dokploy-traefik","Image":"sha256:traefik","Config":{"Image":"traefik:v3.6.7","Labels":{}},"State":{"Status":"created"},"Mounts":[],"NetworkSettings":{"Ports":{},"Networks":{}}},
					{"Id":"dokploy-traefik-swarm","Name":"/dokploy-traefik.1.task","Image":"sha256:traefik","Config":{"Image":"traefik:v3.6.7","Labels":{"com.docker.swarm.service.name":"dokploy-traefik"}},"State":{"Status":"running"},"Mounts":[],"NetworkSettings":{"Ports":{},"Networks":{}}},
					{"Id":"dokploy-monitoring","Name":"/dokploy-monitoring","Image":"sha256:monitoring","Config":{"Image":"dokploy/monitoring:latest","Labels":{}},"State":{"Status":"running"},"Mounts":[],"NetworkSettings":{"Ports":{},"Networks":{}}},
					{"Id":"dokploy-fwd","Name":"/dokploy-forward-auth.1.task","Image":"sha256:oauth2","Config":{"Image":"quay.io/oauth2-proxy/oauth2-proxy:v7.6.0","Labels":{"com.docker.swarm.service.name":"dokploy-forward-auth"}},"State":{"Status":"running"},"Mounts":[],"NetworkSettings":{"Ports":{},"Networks":{}}},
					{"Id":"dokploy-backup","Name":"/dokploy-backup","Image":"sha256:backup","Config":{"Image":"example/backup:1","Labels":{}},"State":{"Status":"running"},"Mounts":[],"NetworkSettings":{"Ports":{},"Networks":{}}}
				]`), nil
			case len(args) >= 2 && args[0] == "image" && args[1] == "inspect":
				return []byte(`[]`), nil
			case len(args) == 3 && args[0] == "volume" && args[1] == "ls" && args[2] == "-q":
				return []byte(""), nil
			case len(args) == 3 && args[0] == "network" && args[1] == "ls" && args[2] == "-q":
				return []byte(""), nil
			}
			return nil, fmt.Errorf("unexpected docker args: %v", args)
		},
	}

	m, err := scanner.Scan(context.Background(), source.ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	appNames := map[string]bool{}
	for _, app := range m.Apps {
		appNames[app.Name] = true
	}
	if len(m.Apps) != 2 || !appNames["source-api"] || !appNames["dokploy-backup"] {
		t.Fatalf("expected source app and unrelated dokploy-prefix backup, got %+v", m.Apps)
	}
	scanner.DokployInventory = true
	inventory, err := scanner.Scan(context.Background(), source.ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	serviceCount := 0
	for _, app := range inventory.Apps {
		serviceCount += len(app.Services)
		if app.Name == "compose-noisy" {
			found = true
		}
	}
	if !found || serviceCount != 9 {
		t.Fatalf("explicit Dokploy inventory must retain Docker evidence: %+v", inventory.Apps)
	}
}

func inspectContainersJSON(t *testing.T, ids []string) []byte {
	t.Helper()
	items := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		items = append(items, map[string]any{
			"Id": id,
			"Config": map[string]any{
				"Labels": map[string]string{},
			},
			"State": map[string]any{
				"Status": "running",
			},
			"NetworkSettings": map[string]any{
				"Ports":    map[string]any{},
				"Networks": map[string]any{},
			},
		})
	}
	encoded, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestDetectPlatformPrefersCoolifyRegardlessOfLabelOrder(t *testing.T) {
	labels := map[string]string{
		"com.docker.compose.project":             "abc",
		"traefik.http.routers.r.rule":            "Host(`dokploy.example.com`)",
		"com.docker.compose.service":             "dokploy-exporter",
		"coolify.managed":                        "true",
		"com.docker.compose.project.working_dir": "/data/coolify/applications/abc",
	}
	for i := 0; i < 100; i++ {
		if got := detectPlatform(labels); got != "coolify" {
			t.Fatalf("iteration %d: detectPlatform=%q, want coolify", i, got)
		}
	}
}

func TestScanSkipsForkContainers(t *testing.T) {
	scanner := &Scanner{
		Now: func() time.Time { return time.Unix(0, 0).UTC() },
		runCommand: func(_ context.Context, args ...string) ([]byte, error) {
			switch {
			case args[0] == "info":
				return []byte("engine-test\n"), nil
			case args[0] == "ps":
				return []byte("app\nfork\nhelper\n"), nil
			case args[0] == "inspect":
				return []byte(`[
					{"Id":"app","Name":"/shop-web-1","Image":"sha256:web","Config":{"Image":"web:1","Labels":{"com.docker.compose.project":"shop","com.docker.compose.service":"web"}},"State":{"Status":"running"},"Mounts":[{"Type":"volume","Name":"shop_uploads","Destination":"/uploads","RW":true}],"NetworkSettings":{"Ports":{},"Networks":{}}},
					{"Id":"fork","Name":"/bort-fork-try-web-1","Image":"sha256:web","Config":{"Image":"sha256:web","Labels":{"com.docker.compose.project":"bort-fork-try","com.docker.compose.service":"web","bort.fork":"try"}},"State":{"Status":"running"},"Mounts":[{"Type":"volume","Name":"shop_uploads","Destination":"/uploads","RW":true}],"NetworkSettings":{"Ports":{},"Networks":{}}},
					{"Id":"helper","Name":"/loving_jemison","Image":"sha256:rsync","Config":{"Image":"rsync","Labels":{"bort.capture":"c-1"}},"State":{"Status":"running"},"Mounts":[{"Type":"volume","Name":"shop_uploads","Destination":"/src/0","RW":false}],"NetworkSettings":{"Ports":{},"Networks":{}}}
				]`), nil
			case args[0] == "image":
				return []byte(`[]`), nil
			case args[0] == "volume" && args[1] == "ls":
				return []byte("shop_uploads\n"), nil
			case args[0] == "volume" && args[1] == "inspect":
				return []byte(`[{"Name":"shop_uploads","Driver":"local"}]`), nil
			case args[0] == "network":
				return []byte(""), nil
			}
			return nil, fmt.Errorf("unexpected docker args: %v", args)
		},
		measureCommand: func(context.Context, string) (int64, int64, error) { return 0, 0, nil },
	}
	m, err := scanner.Scan(context.Background(), source.ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Apps) != 1 || m.Apps[0].Name != "shop" {
		t.Fatalf("a fork must not appear as an app: %+v", m.Apps)
	}
	if len(m.Volumes) != 1 || strings.Join(m.Volumes[0].UsedBy, ",") != "shop" {
		t.Fatalf("a fork must not count as another user of a source volume: %+v", m.Volumes)
	}
}
