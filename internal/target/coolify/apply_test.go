package coolify

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aikins01/bort/internal/preparer"
	"github.com/aikins01/bort/internal/target/dokploy"
)

func TestRenderComposePreservesReviewedValuesAndRefusesStorage(t *testing.T) {
	if err := exec.Command("docker", "compose", "version").Run(); err != nil {
		t.Skip("Docker Compose is not installed")
	}
	t.Setenv("TOKEN", "ambient-value-must-not-be-used")
	for _, storage := range []bool{false, true} {
		compose := "services:\n  web:\n    image: traefik/whoami\n    container_name: source-web\n    environment:\n      TOKEN: ${TOKEN}\n      HOME: ${HOME}\n      LITERAL: 'cost$$value'\n    labels:\n      traefik.enable: 'true'\n      app.owner: 'team'\n"
		if storage {
			compose += "    volumes: [data:/data]\nvolumes:\n  data: {}\n"
		}
		dir := t.TempDir()
		plan := dokploy.Plan{Prepare: preparer.Result{BundleDir: dir}, BundleFiles: map[string][]byte{
			filepath.Join(dir, "web", "compose.yaml"): []byte(compose),
			filepath.Join(dir, "web", ".env"):         []byte("TOKEN=reviewed-value\nHOME=/reviewed-home\n"),
		}}
		out, err := RenderCompose(context.Background(), plan, preparer.AppPlan{Name: "web", Directory: "web"})
		if storage {
			if err == nil || !strings.Contains(err.Error(), "volumes") {
				t.Fatalf("storage accepted: %s, %v", out, err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		var actual struct {
			Services map[string]struct {
				Environment   map[string]string
				ContainerName string `json:"container_name"`
				Labels        map[string]string
			}
		}
		if err := json.Unmarshal(out, &actual); err != nil {
			t.Fatal(err)
		}
		web := actual.Services["web"]
		if web.Environment["TOKEN"] != "reviewed-value" || web.Environment["HOME"] != "/reviewed-home" || web.Environment["LITERAL"] != "cost$$value" || web.ContainerName != "" || web.Labels["traefik.enable"] != "" || web.Labels["app.owner"] != "team" {
			t.Fatalf("reviewed values or routing ownership changed: %s", out)
		}
	}
}

func TestRenderComposeRefusesValuesCoolifyRewrites(t *testing.T) {
	if err := exec.Command("docker", "compose", "version").Run(); err != nil {
		t.Skip("Docker Compose is not installed")
	}
	for _, variable := range []string{
		"ADMIN_TOKEN: '$$argon2id$$v=19$$m=65536'",
		"ADMIN_TOKEN: 'prefix$$SERVICE_PASSWORD_WEB'",
		"ADMIN_TOKEN: 'prefix$${SERVICE_PASSWORD_WEB}'",
		"SERVICE_FQDN_WEB: web.example.com",
		"SERVICE_URL_WEB: https://web.example.com",
	} {
		dir := t.TempDir()
		plan := dokploy.Plan{Prepare: preparer.Result{BundleDir: dir}, BundleFiles: map[string][]byte{
			filepath.Join(dir, "web", "compose.yaml"): []byte("services:\n  web:\n    image: traefik/whoami\n    environment:\n      " + variable + "\n"),
		}}
		key, _, _ := strings.Cut(variable, ":")
		if out, err := RenderCompose(context.Background(), plan, preparer.AppPlan{Name: "web", Directory: "web"}); err == nil || !strings.Contains(err.Error(), key) {
			t.Fatalf("%s accepted: %s, %v", variable, out, err)
		}
	}
	dir := t.TempDir()
	plan := dokploy.Plan{Prepare: preparer.Result{BundleDir: dir}, BundleFiles: map[string][]byte{
		filepath.Join(dir, "web", "compose.yaml"): []byte("services:\n  web:\n    image: traefik/whoami\n    labels:\n      app.price: 'cost$$5'\n"),
	}}
	if out, err := RenderCompose(context.Background(), plan, preparer.AppPlan{Name: "web", Directory: "web"}); err == nil || !strings.Contains(err.Error(), "app.price") {
		t.Fatalf("label with $ accepted: %s, %v", out, err)
	}
}
