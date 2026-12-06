// Package dokploy inventories the API-visible organization without changing it.
// Schema verified against Dokploy d18c1102a5f5a9d3b413a7836a6260a84184bbe3:
// packages/server/src/{services/project.ts,db/schema/compose.ts,db/schema/domain.ts}
// and utils/builders/compose.ts (compose -p appName).
package dokploy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aikins01/bort/internal/manifest"
	"github.com/aikins01/bort/internal/source"
	"github.com/aikins01/bort/internal/source/localdocker"
	"gopkg.in/yaml.v3"
)

const EnvBaseURL = "BORT_DOKPLOY_URL"
const EnvToken = "BORT_DOKPLOY_TOKEN"

type Scanner struct {
	BaseURL    string
	Token      string
	HTTPClient *http.Client
	Docker     source.Scanner
	Now        func() time.Time
}

func NewScanner(baseURL, token string) (*Scanner, error) {
	baseURL, err := normalizeURL(baseURL)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("%s is required", EnvToken)
	}
	docker := localdocker.NewScanner()
	docker.DokployInventory = true
	return &Scanner{BaseURL: baseURL, Token: token, HTTPClient: &http.Client{Timeout: 30 * time.Second}, Docker: docker, Now: time.Now}, nil
}

func normalizeURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", fmt.Errorf("%s must be an absolute HTTP(S) URL", EnvBaseURL)
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" {
		return "", fmt.Errorf("Dokploy URL must not contain credentials, query, fragment or escaped path")
	}
	if u.Port() != "" {
		n, err := strconv.ParseUint(u.Port(), 10, 16)
		if err != nil || n == 0 {
			return "", fmt.Errorf("invalid Dokploy URL port")
		}
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme == "http" && !strings.EqualFold(u.Hostname(), "localhost") && (ip == nil || !ip.IsLoopback()) {
		return "", fmt.Errorf("refusing Dokploy token over non-loopback HTTP")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// No redirects, including same-origin redirects: x-api-key must never escape.
// Response bodies and JSON parser diagnostics are deliberately not echoed.
func (s *Scanner) get(ctx context.Context, path string, q url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.BaseURL+"/api/"+path+"?"+q.Encode(), nil)
	if err != nil {
		return fmt.Errorf("construct Dokploy request")
	}
	req.Header.Set("x-api-key", s.Token)
	req.Header.Set("Accept", "application/json")
	c := http.Client{Timeout: 30 * time.Second}
	if s.HTTPClient != nil {
		c = *s.HTTPClient
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("Dokploy %s request failed", path)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Dokploy %s returned HTTP %d", path, resp.StatusCode)
	}
	const limit = 32 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit {
		return fmt.Errorf("Dokploy %s response incomplete or too large", path)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("Dokploy %s response has invalid schema", path)
	}
	return nil
}

type object = map[string]json.RawMessage

func str(o object, key string) string { var s string; _ = json.Unmarshal(o[key], &s); return s }
func list(o object, key string) ([]object, error) {
	var v []object
	if err := json.Unmarshal(o[key], &v); err != nil || v == nil {
		return nil, fmt.Errorf("Dokploy inventory missing %s array", key)
	}
	return v, nil
}
func warn(a *manifest.App, code, message string) {
	a.Warnings = append(a.Warnings, manifest.Warning{Code: "dokploy." + code, Message: message})
}

func (s *Scanner) Scan(ctx context.Context, opts source.ScanOptions) (manifest.Manifest, error) {
	// Copy configuration so concurrent scans do not mutate shared clients.
	c := *s
	if opts.Dokploy.BaseURL != "" {
		c.BaseURL = opts.Dokploy.BaseURL
	}
	if opts.Dokploy.Token != "" {
		c.Token = opts.Dokploy.Token
	}
	base, err := normalizeURL(c.BaseURL)
	if err != nil {
		return manifest.Manifest{}, err
	}
	c.BaseURL = base
	if strings.TrimSpace(c.Token) == "" {
		return manifest.Manifest{}, fmt.Errorf("%s is required", EnvToken)
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	u, _ := url.Parse(base)
	result := manifest.New(manifest.Source{Platform: "dokploy", Hostname: u.Hostname()}, c.Now())
	var projects []object
	if err := c.get(ctx, "project.all", nil, &projects); err != nil {
		return result, err
	}
	if projects == nil {
		return result, fmt.Errorf("Dokploy project inventory is null")
	}
	seen := map[string]bool{}
	for _, summary := range projects {
		id := str(summary, "projectId")
		if id == "" {
			return result, fmt.Errorf("Dokploy project lacks ID")
		}
		var project object
		if err := c.get(ctx, "project.one", url.Values{"projectId": {id}}, &project); err != nil {
			return result, err
		}
		if str(project, "projectId") != id {
			return result, fmt.Errorf("Dokploy project identity mismatch")
		}
		envs, err := list(project, "environments")
		if err != nil {
			return result, err
		}
		for _, env := range envs {
			if str(env, "environmentId") == "" {
				return result, fmt.Errorf("Dokploy environment lacks ID")
			}
			for _, kind := range []string{"compose", "applications", "postgres", "mysql", "mariadb", "mongo", "redis", "libsql"} {
				items, err := list(env, kind)
				if err != nil {
					return result, err
				}
				runtime := kind
				if kind == "applications" {
					runtime = "application"
				}
				for _, item := range items {
					rid := str(item, runtime+"Id")
					key := "dokploy:" + runtime + ":" + rid
					if rid == "" || seen[key] {
						return result, fmt.Errorf("Dokploy resource identity missing or duplicated")
					}
					seen[key] = true
					a := manifest.App{ID: key, Name: str(item, "name"), Platform: "dokploy", Runtime: runtime, Status: str(item, "applicationStatus"), Metadata: map[string]string{
						"dokploy.project": str(project, "name"), "dokploy.projectId": id,
						"dokploy.environment": str(env, "name"), "dokploy.environmentId": str(env, "environmentId"),
						"dokploy.serverId": str(item, "serverId"), "dokploy.appName": str(item, "appName"),
					}}
					if kind == "compose" {
						var detail object
						if err := c.get(ctx, "compose.one", url.Values{"composeId": {rid}}, &detail); err != nil {
							return result, err
						}
						if str(detail, "composeId") != rid || str(detail, "environmentId") != str(env, "environmentId") {
							return result, fmt.Errorf("Dokploy compose identity mismatch")
						}
						if err := composeApp(&a, detail, opts.IncludeEnvValues); err != nil {
							return result, err
						}
					} else {
						warn(&a, "unsupported_resource", "Native Dokploy applications and databases are inventory-only; reverse migration is unsupported")
					}
					if a.Metadata["dokploy.serverId"] != "" {
						warn(&a, "remote_server", "Resource is on a remote Dokploy server; local Docker evidence cannot establish its runtime")
					}
					result.Apps = append(result.Apps, a)
				}
			}
		}
	}
	if c.Docker == nil {
		d := localdocker.NewScanner()
		d.DokployInventory = true
		c.Docker = d
	}
	local, dockerErr := c.Docker.Scan(ctx, source.ScanOptions{IncludeEnvValues: opts.IncludeEnvValues})
	if dockerErr != nil {
		for i := range result.Apps {
			warn(&result.Apps[i], "runtime_unavailable", "Local Docker inventory failed; runtime and mount evidence are incomplete")
		}
	} else {
		// This identifies the inspected local engine, not the API server's engine.
		// Correlation below is label evidence only, not host attestation.
		result.Source.DockerEngineID = local.Source.DockerEngineID
		correlate(&result, local, opts.IncludeEnvValues)
	}
	sort.Slice(result.Apps, func(i, j int) bool { return result.Apps[i].ID < result.Apps[j].ID })
	return result, nil
}

func composeApp(a *manifest.App, d object, include bool) error {
	for _, k := range []string{"composeType", "sourceType", "serverId", "appName", "composeId"} {
		a.Metadata["dokploy."+k] = str(d, k)
	}
	if value, ok := d["serverId"]; !ok || (string(value) != "null" && str(d, "serverId") == "") {
		return fmt.Errorf("Dokploy compose server identity is missing or invalid")
	}
	if value, ok := d["createEnvFile"]; ok {
		a.Metadata["dokploy.createEnvFile"] = string(value)
	}
	for _, key := range []string{"randomize", "isolatedDeployment", "isolatedDeploymentsVolume"} {
		if string(d[key]) == "true" {
			warn(a, "unsupported_transform", "Dokploy compose naming or isolation transformations require manual recovery")
			break
		}
	}
	if v := string(d["serviceNetworks"]); v != "" && v != "[]" && v != "null" {
		warn(a, "unsupported_transform", "Dokploy service-network overrides require manual recovery")
	}
	a.Status = str(d, "composeStatus")
	if str(d, "composeType") != "docker-compose" {
		warn(a, "unsupported_compose_type", "Only proven docker-compose mode is supported; stack or unknown mode is inventory-only")
	}
	if str(d, "sourceType") != "raw" {
		warn(a, "unsupported_source_type", "Git/custom build sources require repository and build-context recovery; inventory-only")
	}
	if str(d, "command") != "" {
		warn(a, "custom_command", "Custom Dokploy compose commands are not supported")
	}
	raw := str(d, "composeFile")
	if include {
		a.Compose = &manifest.ComposeSource{Raw: raw}
		a.Metadata["dokploy.env"] = str(d, "env")
	} else {
		warn(a, "payload_redacted", "Compose and environment payloads withheld; rescan with include-env-values for migration preparation")
	}
	var parsed struct {
		Include  any                       `yaml:"include"`
		Configs  any                       `yaml:"configs"`
		Secrets  any                       `yaml:"secrets"`
		Volumes  map[string]map[string]any `yaml:"volumes"`
		Services map[string]struct {
			Build          any   `yaml:"build"`
			EnvFile        any   `yaml:"env_file"`
			LabelFile      any   `yaml:"label_file"`
			Extends        any   `yaml:"extends"`
			Configs        any   `yaml:"configs"`
			Secrets        any   `yaml:"secrets"`
			CredentialSpec any   `yaml:"credential_spec"`
			Volumes        []any `yaml:"volumes"`
		} `yaml:"services"`
	}
	if raw == "" || yaml.Unmarshal([]byte(raw), &parsed) != nil || len(parsed.Services) == 0 {
		warn(a, "compose_incomplete", "Compose payload is absent or invalid; runtime cannot reconstruct the source definition")
	} else {
		names := make([]string, 0, len(parsed.Services))
		build := false
		dependencies := parsed.Include != nil || parsed.Configs != nil || parsed.Secrets != nil
		for _, volume := range parsed.Volumes {
			external := volume["external"]
			dependencies = dependencies || volume["driver_opts"] != nil || (external != nil && external != false)
		}
		for name, service := range parsed.Services {
			names = append(names, name)
			build = build || service.Build != nil
			dependencies = dependencies || service.EnvFile != nil || service.LabelFile != nil || service.Extends != nil || service.Configs != nil || service.Secrets != nil || service.CredentialSpec != nil
			for _, volume := range service.Volumes {
				dependencies = dependencies || externalMount(volume)
			}
		}
		sort.Strings(names)
		encoded, _ := json.Marshal(names)
		a.Metadata["dokploy.serviceNames"] = string(encoded)
		if build {
			warn(a, "unsupported_build", "Compose build contexts are unsupported; use a prebuilt image")
		}
		if dependencies {
			warn(a, "external_dependencies", "Compose file, config, secret or external-storage dependencies need review; the bundle does not reconstruct them automatically")
		}
	}
	domains, err := list(d, "domains")
	if err != nil {
		return err
	}
	for _, domain := range domains {
		if string(domain["enabled"]) == "false" {
			continue
		}
		port := string(domain["port"])
		if port == "null" {
			port = ""
		}
		host := str(domain, "host")
		if string(domain["https"]) == "true" {
			host = "https://" + host
		}
		a.Routes = append(a.Routes, manifest.Route{Host: host, ServiceName: str(domain, "serviceName"), Port: port, Source: "dokploy.domain"})
		if p := str(domain, "path"); p != "" && p != "/" {
			warn(a, "unsupported_route", "Path-specific Dokploy routing needs manual translation")
		}
		if p := str(domain, "internalPath"); p != "" && p != "/" {
			warn(a, "unsupported_route", "Dokploy internal-path rewriting needs manual translation")
		}
		if string(domain["stripPath"]) == "true" || string(domain["forwardAuthEnabled"]) == "true" || str(domain, "customEntrypoint") != "" || (len(domain["middlewares"]) > 0 && string(domain["middlewares"]) != "[]" && string(domain["middlewares"]) != "null") {
			warn(a, "unsupported_route", "Custom Dokploy routing or authentication needs manual translation")
		}
	}
	mounts, err := list(d, "mounts")
	if err != nil {
		return err
	}
	for _, m := range mounts {
		storage := manifest.Storage{ID: str(m, "mountId"), Type: str(m, "type"), Name: str(m, "volumeName"), Source: str(m, "hostPath"), Target: str(m, "mountPath")}
		if storage.Type == "file" || storage.Type == "bind" {
			warn(a, "external_dependencies", "Dokploy file/bind mount evidence is inventory-only; the bundle does not reconstruct its files and mount configuration")
		}
		if storage.Type == "file" {
			storage.Source = str(m, "filePath")
			if include {
				storage.Content = str(m, "content")
			}
		}
		a.Storages = append(a.Storages, storage)
	}
	return nil
}

// Named volumes can use the normal data-migration path. File/bind sources,
// interpolated sources and unknown long-syntax mount kinds need manual recovery.
func externalMount(value any) bool {
	switch v := value.(type) {
	case string:
		source, _, hasSource := strings.Cut(v, ":")
		return hasSource && (strings.ContainsAny(source, "/\\$~") || strings.HasPrefix(source, ".") || strings.Contains(v, ":\\"))
	case map[string]any:
		source, ok := v["source"].(string)
		return v["type"] != "volume" || !ok || strings.Contains(source, "$")
	default:
		return true
	}
}

// O(resources + containers + mounts), plus final sorting. appName is the exact
// upstream compose project key, never a display name or container-name prefix.
// Matching these labels is not attestation that the API uses this Docker engine.
func correlate(result *manifest.Manifest, local manifest.Manifest, include bool) {
	owners := map[string]int{}
	for _, a := range result.Apps {
		if a.Runtime == "compose" && a.Metadata["dokploy.serverId"] == "" {
			owners[a.Metadata["dokploy.appName"]]++
		}
	}
	index := map[string][]manifest.Service{}
	for _, a := range local.Apps {
		for _, s := range a.Services {
			key := s.Labels["com.docker.compose.project"]
			if key != "" {
				index[key] = append(index[key], s)
			}
		}
	}
	volumes := map[string]bool{}
	networkIDs := map[string]bool{}
	networkNames := map[string]bool{}
	for i := range result.Apps {
		a := &result.Apps[i]
		if len(local.Warnings) > 0 {
			warn(a, "runtime_incomplete", "Local Docker inventory has incomplete image, volume or network evidence")
		}
		if a.Runtime != "compose" || a.Metadata["dokploy.serverId"] != "" {
			continue
		}
		key := a.Metadata["dokploy.appName"]
		if key == "" || owners[key] != 1 {
			warn(a, "ambiguous_runtime", "Compose appName is empty or not unique; no runtime evidence attached")
			continue
		}
		if a.Metadata["dokploy.composeType"] != "docker-compose" {
			continue
		}
		services := index[key]
		if len(services) == 0 {
			warn(a, "runtime_missing", "No local containers have the exact Dokploy compose project label")
			continue
		}
		var names []string
		_ = json.Unmarshal([]byte(a.Metadata["dokploy.serviceNames"]), &names)
		expected := map[string]bool{}
		for _, name := range names {
			expected[name] = false
		}
		for _, service := range services {
			name := service.Labels["com.docker.compose.service"]
			_, known := expected[name]
			workingDir := service.Labels["com.docker.compose.project.working_dir"]
			if !known || workingDir != "/etc/dokploy/compose/"+key+"/code" {
				warn(a, "ambiguous_runtime", "Container service or working-directory labels do not match the Dokploy resource")
				continue
			}
			expected[name] = true
			// Healthcheck commands and arbitrary labels can contain credentials.
			// Preserve the container name; analyzer reads the logical name from labels.
			service.Labels = map[string]string{"com.docker.compose.project": key, "com.docker.compose.service": name}
			service.Environment = append([]manifest.EnvVar(nil), service.Environment...)
			if !include {
				service.Healthcheck = nil
				for j := range service.Environment {
					service.Environment[j].Value = ""
					service.Environment[j].ValueKnown = false
				}
			}
			for _, m := range service.Mounts {
				if m.Type == "volume" {
					volumes[m.Name] = true
				} else if m.Type == "bind" {
					warn(a, "external_dependencies", "Runtime bind mount content is not preserved by the bundle")
				}
			}
			for _, network := range service.Networks {
				if network.NetworkID != "" {
					networkIDs[network.NetworkID] = true
				} else {
					networkNames[network.Name] = true
				}
			}
			a.Services = append(a.Services, service)
		}
		for _, found := range expected {
			if !found {
				warn(a, "runtime_incomplete", "One or more declared compose services have no matching local runtime label evidence")
				break
			}
		}
		sort.Slice(a.Services, func(i, j int) bool {
			if a.Services[i].Name == a.Services[j].Name {
				return a.Services[i].ID < a.Services[j].ID
			}
			return a.Services[i].Name < a.Services[j].Name
		})
	}
	for _, v := range local.Volumes {
		if volumes[v.Name] {
			v.Labels = nil
			v.Options = nil
			v.UsedBy = nil
			result.Volumes = append(result.Volumes, v)
		}
	}
	for _, network := range local.Networks {
		if networkIDs[network.ID] || networkNames[network.Name] {
			network.Labels = nil
			result.Networks = append(result.Networks, network)
		}
	}
	sort.Slice(result.Networks, func(i, j int) bool { return result.Networks[i].ID < result.Networks[j].ID })
}
