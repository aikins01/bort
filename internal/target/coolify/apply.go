package coolify

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/aikins01/bort/internal/dockercli"
	"github.com/aikins01/bort/internal/gateway"
	"github.com/aikins01/bort/internal/preparer"
	"github.com/aikins01/bort/internal/target/dokploy"
)

const (
	StepVerifyTarget dokploy.StepKind = "verify_coolify_target"
	// StepVerifyRoutes only probes the local proxy, so an interrupted probe
	// leaves no unknown target change behind and can simply run again.
	StepVerifyRoutes dokploy.StepKind = "verify_coolify_routes"
)

func PlanFromArtifacts(prepare preparer.Result, cutover gateway.Result) dokploy.Plan {
	plan := dokploy.Plan{Prepare: prepare, Cutover: cutover}
	for _, app := range prepare.Apps {
		if strings.EqualFold(app.Role, "platform") {
			continue
		}
		for _, kind := range []dokploy.StepKind{dokploy.StepCreateService, dokploy.StepPauseSource, dokploy.StepPushImage, StepVerifyTarget} {
			plan.Steps = append(plan.Steps, dokploy.Step{Kind: kind, App: app.Name, Ref: app.Name})
		}
	}
	if hasRoutes(prepare) {
		plan.Steps = append(plan.Steps,
			dokploy.Step{Kind: dokploy.StepStopDokployProxy, Ref: "dokploy-traefik"},
			dokploy.Step{Kind: dokploy.StepStartCoolifyProxy, Ref: "coolify-proxy"},
			dokploy.Step{Kind: StepVerifyRoutes, Ref: "coolify-proxy"})
	}
	return plan
}

func hasRoutes(prepare preparer.Result) bool {
	for _, app := range prepare.Apps {
		if !strings.EqualFold(app.Role, "platform") && len(app.Resources.Domains) > 0 {
			return true
		}
	}
	return false
}

func ValidateStateless(prepare preparer.Result) error {
	if prepare.Target != "coolify" || prepare.Source != "dokploy" {
		return fmt.Errorf("Coolify live apply requires a reviewed local Dokploy source")
	}
	for _, app := range prepare.Apps {
		if strings.EqualFold(app.Role, "platform") {
			continue
		}
		if len(app.Resources.Volumes) > 0 || len(app.Resources.DataStores) > 0 {
			return fmt.Errorf("Coolify live apply is stateless only: %s requires state or volume transfer", app.Name)
		}
		if app.Platform != "dokploy" || app.Resources.App.ComposeSource != preparer.ComposeSourceRaw || len(app.Resources.SourceServices) == 0 {
			return fmt.Errorf("app %s requires original Compose and locally attested Dokploy source containers", app.Name)
		}
		for _, service := range app.Resources.SourceServices {
			if service.ContainerID == "" {
				return fmt.Errorf("app %s has no reviewed source identity for %s", app.Name, service.ServiceName)
			}
		}
	}
	return nil
}

// RenderCompose resolves only the reviewed bundle's environment, never the
// invoking shell's application variables. Its private copy is removed on exit.
func RenderCompose(ctx context.Context, plan dokploy.Plan, app preparer.AppPlan) ([]byte, error) {
	dir, err := os.MkdirTemp("", "bort-coolify-compose-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	appDir := filepath.Join(plan.Prepare.BundleDir, app.Directory)
	for _, relative := range append([]string{"compose.yaml", ".env"}, envPaths(app)...) {
		if !filepath.IsLocal(relative) {
			return nil, fmt.Errorf("app %s has an environment file outside its bundle", app.Name)
		}
		data, found := plan.BundleFiles[filepath.Clean(filepath.Join(appDir, relative))]
		if !found {
			if relative == ".env" {
				data = nil
			} else {
				return nil, fmt.Errorf("reviewed bundle is missing %s for %s", relative, app.Name)
			}
		}
		path := filepath.Join(dir, relative)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return nil, err
		}
	}
	cmd := exec.CommandContext(ctx, "docker", "--host", dockercli.LocalHost(), "compose", "--project-name", "bort-import", "--env-file", ".env", "-f", "compose.yaml", "config", "--format", "json")
	cmd.Dir = dir
	cmd.Env = []string{}
	rendered, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("resolve reviewed Compose for %s: %w (output withheld because it may contain secrets)", app.Name, err)
	}
	return statelessCompose(rendered)
}

func envPaths(app preparer.AppPlan) []string {
	paths := make([]string, 0, len(app.Resources.EnvFiles))
	for _, file := range app.Resources.EnvFiles {
		paths = append(paths, file.Path)
	}
	return paths
}

func statelessCompose(rendered []byte) ([]byte, error) {
	var compose map[string]any
	if err := json.Unmarshal(rendered, &compose); err != nil {
		return nil, fmt.Errorf("decode resolved Compose: %w", err)
	}
	for _, key := range []string{"volumes", "configs", "secrets"} {
		if items, ok := compose[key].(map[string]any); ok && len(items) > 0 {
			return nil, fmt.Errorf("stateless Coolify import does not support Compose %s", key)
		}
	}
	services, ok := compose["services"].(map[string]any)
	if !ok || len(services) == 0 {
		return nil, fmt.Errorf("stateless Coolify import requires Compose services")
	}
	for name, value := range services {
		service, ok := value.(map[string]any)
		if !ok || service["image"] == nil {
			return nil, fmt.Errorf("service %s requires a prebuilt image", name)
		}
		for _, key := range []string{"build", "volumes", "volumes_from", "configs", "secrets", "devices", "privileged", "network_mode", "pid", "cap_add", "profiles"} {
			if value, found := service[key]; found && value != nil && value != false {
				return nil, fmt.Errorf("stateless Coolify import does not support %s on service %s", key, name)
			}
		}
		// Resolved Compose writes a literal $ as $$. Coolify's service parser
		// reads any value starting with $ as a variable reference, generates
		// values for $SERVICE_ and ${SERVICE_ references, and replaces
		// SERVICE_URL_ and SERVICE_FQDN_ keys with its own. Refuse all of these
		// here, before the source is paused.
		if environment, ok := service["environment"].(map[string]any); ok {
			for key, value := range environment {
				text, _ := value.(string)
				if strings.HasPrefix(key, "SERVICE_URL_") || strings.HasPrefix(key, "SERVICE_FQDN_") ||
					strings.HasPrefix(text, "$") || strings.Contains(text, "$SERVICE_") || strings.Contains(text, "${SERVICE_") {
					return nil, fmt.Errorf("stateless Coolify import cannot carry variable %s on service %s: Coolify rewrites values that start with $ or reference SERVICE_ variables, and SERVICE_URL_ and SERVICE_FQDN_ keys", key, name)
				}
			}
		}
		delete(service, "container_name")
		if labels, ok := service["labels"].(map[string]any); ok {
			for key, value := range labels {
				if strings.HasPrefix(key, "traefik.") || strings.HasPrefix(key, "coolify.") || strings.HasPrefix(key, "dokploy.") {
					delete(labels, key)
					continue
				}
				// Coolify escapes $ in container labels again, so the target
				// label would differ from the source.
				if text, _ := value.(string); strings.Contains(text, "$") {
					return nil, fmt.Errorf("stateless Coolify import cannot carry label %s on service %s: Coolify escapes $ in labels", key, name)
				}
			}
		}
	}
	delete(compose, "name")
	if networks, ok := compose["networks"].(map[string]any); ok {
		for name, value := range networks {
			network, ok := value.(map[string]any)
			if !ok || network["external"] == true {
				return nil, fmt.Errorf("stateless Coolify import does not support external network %s", name)
			}
			delete(network, "name")
		}
	}
	return json.Marshal(compose)
}

// LocalStep uses the forward applier's source-pause.json ownership, resume,
// retirement and proxy operations without creating a second pause protocol.
func LocalStep(ctx context.Context, plan dokploy.Plan, step dokploy.Step) error {
	plan.Steps = []dokploy.Step{step}
	plan.ResumeFrom, plan.TargetIdentities, plan.BeforeStep, plan.OnProgress = 0, nil, nil, nil
	return (&dokploy.Client{}).Apply(ctx, plan)
}
