package coolify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/aikins01/bort/internal/preparer"
)

var ErrEnvironmentMismatch = errors.New("source and target environments differ")

type environmentContainer struct {
	Image  string
	Config struct {
		Env    []string
		Labels map[string]string
	}
	State struct{ Running bool }
}

// VerifyEnvironment compares container configuration, never logging its values.
// An empty target checks resolved Compose before pause; a target UUID checks all
// deployed replicas. Source Config.Env remains inspectable while Bort pauses it.
func (f *SourceFencer) VerifyEnvironment(ctx context.Context, app preparer.AppPlan, rendered []byte, target string, requireRunning bool) ([]string, error) {
	var compose struct {
		Services map[string]struct{ Environment map[string]*string }
	}
	if err := json.Unmarshal(rendered, &compose); err != nil {
		return nil, fmt.Errorf("decode environment for app %s", app.Name)
	}
	injected := map[string]bool{}
	for _, key := range []string{"COOLIFY_RESOURCE_UUID", "COOLIFY_CONTAINER_NAME", "COOLIFY_FQDN", "COOLIFY_URL", "COOLIFY_APP_NAME", "COOLIFY_PROJECT_NAME", "COOLIFY_ENVIRONMENT_NAME", "COOLIFY_SERVER_IP"} {
		injected[key] = true
	}
	for name := range compose.Services {
		injected["SERVICE_NAME_"+strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(name))] = true
	}
	targets := map[string][]environmentContainer{}
	if target != "" {
		filters, _ := json.Marshal(map[string][]string{"label": {"com.docker.compose.project=" + target}})
		var listed []struct {
			ID string `json:"Id"`
		}
		if err := f.request(ctx, http.MethodGet, "/containers/json?all=1&filters="+url.QueryEscape(string(filters)), nil, &listed); err != nil {
			return nil, err
		}
		for _, item := range listed {
			var c environmentContainer
			if err := f.request(ctx, http.MethodGet, "/containers/"+url.PathEscape(item.ID)+"/json", nil, &c); err != nil {
				return nil, err
			}
			name := c.Config.Labels["com.docker.compose.service"]
			if c.Config.Labels["com.docker.compose.project"] != target {
				return nil, fmt.Errorf("target environment inventory changed")
			}
			targets[name] = append(targets[name], c)
		}
	}
	exclusions := map[string]bool{}
	seen := map[string]bool{}
	for _, ref := range app.Resources.SourceServices {
		service, ok := compose.Services[ref.ServiceName]
		if !ok {
			return nil, fmt.Errorf("service %s has no resolved target environment", ref.ServiceName)
		}
		seen[ref.ServiceName] = true
		var source environmentContainer
		if err := f.request(ctx, http.MethodGet, "/containers/"+url.PathEscape(ref.ContainerID)+"/json", nil, &source); err != nil {
			return nil, err
		}
		if source.Config.Labels["com.docker.compose.service"] != ref.ServiceName || (requireRunning && !source.State.Running) {
			return nil, fmt.Errorf("service %s requires its running source container for environment review", ref.ServiceName)
		}
		defaults, err := f.imageEnvironment(ctx, source.Image)
		if err != nil {
			return nil, err
		}
		resolved := map[string]string{}
		for key, value := range service.Environment {
			if value != nil {
				// Compose config escapes dollars for another Compose evaluation.
				resolved[key] = strings.ReplaceAll(*value, "$$", "$")
			}
		}
		sourceEnv := environmentMap(source.Config.Env)
		for key := range injected {
			_, authored := service.Environment[key]
			if _, present := sourceEnv[key]; !present && !authored {
				exclusions[ref.ServiceName+":"+key+" (Coolify injection)"] = true
			}
		}
		compare := func(actual, imageDefaults map[string]string) error {
			keys := map[string]bool{}
			for key := range sourceEnv {
				keys[key] = true
			}
			for key := range actual {
				keys[key] = true
			}
			ordered := make([]string, 0, len(keys))
			for key := range keys {
				ordered = append(ordered, key)
			}
			sort.Strings(ordered)
			for _, key := range ordered {
				before, hasBefore := sourceEnv[key]
				after, hasAfter := actual[key]
				_, explicit := service.Environment[key]
				if !explicit && !hasBefore && injected[key] {
					exclusions[ref.ServiceName+":"+key+" (Coolify injection)"] = true
					continue
				}
				beforeDefault, sourceDefault := defaults[key]
				afterDefault, targetDefault := imageDefaults[key]
				if !explicit && (!hasBefore || (sourceDefault && before == beforeDefault)) && (!hasAfter || (targetDefault && after == afterDefault)) {
					exclusions[ref.ServiceName+":"+key+" (image default)"] = true
					continue
				}
				if hasBefore != hasAfter || before != after {
					return fmt.Errorf("%w: service %s variable %s", ErrEnvironmentMismatch, ref.ServiceName, key)
				}
			}
			return nil
		}
		if err := compare(resolved, nil); err != nil {
			return nil, err
		}
		if target != "" {
			if len(targets[ref.ServiceName]) == 0 {
				return nil, fmt.Errorf("service %s has no target environment to verify", ref.ServiceName)
			}
			for _, c := range targets[ref.ServiceName] {
				imageDefaults, err := f.imageEnvironment(ctx, c.Image)
				if err != nil {
					return nil, err
				}
				if err := compare(environmentMap(c.Config.Env), imageDefaults); err != nil {
					return nil, err
				}
			}
		}
	}
	for name := range compose.Services {
		if !seen[name] {
			return nil, fmt.Errorf("service %s has no source environment to compare", name)
		}
	}
	for name := range targets {
		if !seen[name] {
			return nil, fmt.Errorf("service %s has no reviewed source environment", name)
		}
	}
	result := make([]string, 0, len(exclusions))
	for key := range exclusions {
		result = append(result, key)
	}
	sort.Strings(result)
	return result, nil
}

func environmentMap(entries []string) map[string]string {
	result := map[string]string{}
	for _, entry := range entries {
		if key, value, found := strings.Cut(entry, "="); found {
			result[key] = value
		}
	}
	return result
}

func (f *SourceFencer) imageEnvironment(ctx context.Context, image string) (map[string]string, error) {
	if image == "" {
		return nil, fmt.Errorf("container image identity missing for environment comparison")
	}
	var result struct{ Config struct{ Env []string } }
	if err := f.request(ctx, http.MethodGet, "/images/"+url.PathEscape(image)+"/json", nil, &result); err != nil {
		return nil, err
	}
	return environmentMap(result.Config.Env), nil
}
