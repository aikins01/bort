//go:build !windows

package fork

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// rewritePlan says how to turn a source's rendered compose into a fork's.
type rewritePlan struct {
	Fork          string
	SourceProject string
	// Services are the source services the fork runs.
	Services []string
	// Images pins a service to a local image, by ID or by the fork's own
	// tag; services not listed keep their own definition.
	Images map[string]string
	// Volumes maps each compose volume key to the fork volume replacing it.
	Volumes map[string]string
	// StoreMounts replace the data mount of a captured store with its
	// prepared fork volume, keyed by service.
	StoreMounts map[string]storeMount
	// Writable binds inside an existing worktree edit the user's files directly.
	WorkspaceRoot    string
	ExistingWorktree bool
	Routes           []ServiceRecord
	// DockerSockets are the host paths of the Docker sockets; no bind may
	// expose them, even through a parent directory.
	DockerSockets []string
	// Platform is the engine's own, for the ingress.
	Platform string
}

type storeMount struct {
	Target string
	Volume string
	PGData string
	// Only logical restores need to match the new cluster after Compose starts.
	SystemID string
	// Creation identifies the fresh Docker volume before initdb runs.
	Creation string
}

func (s storeMount) hidesPostgres(target string) bool {
	if s.PGData == "" {
		return false
	}
	target = filepath.Clean(unescapeCompose(target))
	return target == filepath.Clean(s.Target) || isWithin(target, s.Target) &&
		(target == filepath.Clean(s.PGData) || isWithin(s.PGData, target) || isWithin(target, s.PGData))
}

const (
	forkNetwork    = "fork"
	ingressNetwork = "ingress"
	ingressService = "bort-ingress"
	httpEntrypoint = "web"
	httpPort       = 80
	firstTCPPort   = 15432
)

func forkProject(name string) string { return "bort-fork-" + name }

// routingLabelPrefixes are labels a production proxy watches. A fork that
// kept them could be routed production traffic.
var routingLabelPrefixes = []string{"traefik.", "caddy", "coolify."}

// rewriteCompose turns the source's rendered compose into the fork's: only
// the fork's services, pinned images, cloned volumes as external, no
// published ports or routing labels, one internal network, restart "no",
// and a per-fork ingress.
func rewriteCompose(rendered renderedCompose, plan rewritePlan) (map[string]any, error) {
	sourceServices, _ := rendered["services"].(map[string]any)
	include := map[string]bool{}
	for _, name := range plan.Services {
		if _, ok := sourceServices[name]; !ok {
			return nil, refuse("service_not_defined", "service %s runs in %s but is not in its compose files", name, plan.SourceProject)
		}
		include[name] = true
	}
	services := map[string]any{}
	for _, name := range plan.Services {
		service, err := rewriteService(name, deepCopy(sourceServices[name]).(map[string]any), include, plan)
		if err != nil {
			return nil, err
		}
		services[name] = service
	}
	services[ingressService] = ingressDefinition(plan)

	volumes := map[string]any{}
	for key, name := range plan.Volumes {
		volumes[key] = map[string]any{"name": name, "external": true}
	}
	out := map[string]any{
		"name":     forkProject(plan.Fork),
		"services": services,
		"networks": map[string]any{
			forkNetwork: map[string]any{
				"internal": true,
				// Isolated gateway mode (Docker 28+) gives the bridge no
				// gateway address, so a fork cannot reach the host or ports
				// published on it.
				"driver_opts": map[string]any{"com.docker.network.bridge.gateway_mode_ipv4": "isolated"},
				"labels":      forkLabels(plan),
			},
			ingressNetwork: map[string]any{"labels": forkLabels(plan)},
		},
		"configs": map[string]any{
			"bort-ingress": map[string]any{"content": ingressDynamicConfig(plan)},
		},
	}
	if len(volumes) > 0 {
		out["volumes"] = volumes
	}
	for _, key := range []string{"secrets", "configs"} {
		if section, ok := rendered[key].(map[string]any); ok {
			merged, _ := out[key].(map[string]any)
			if merged == nil {
				merged = map[string]any{}
			}
			for name, value := range section {
				if _, taken := merged[name]; !taken {
					merged[name] = deepCopy(value)
				}
			}
			out[key] = merged
		}
	}
	return out, nil
}

func rewriteService(name string, service map[string]any, include map[string]bool, plan rewritePlan) (map[string]any, error) {
	for _, field := range []string{"container_name", "ports", "profiles", "external_links", "links", "dns"} {
		delete(service, field)
	}
	if mode, _ := service["network_mode"].(string); mode != "" {
		target, isService := strings.CutPrefix(mode, "service:")
		switch {
		case mode == "none":
		case isService && include[target]:
		default:
			return nil, refuse("network_mode", "service %s uses network_mode %q, which would bypass the fork's isolated network", name, mode)
		}
	} else {
		service["networks"] = map[string]any{forkNetwork: forkAliases(service["networks"])}
	}
	if hosts, ok := service["extra_hosts"]; ok {
		if kept := dropHostGateway(hosts); len(kept) > 0 {
			service["extra_hosts"] = kept
		} else {
			delete(service, "extra_hosts")
		}
	}
	if image := plan.Images[name]; image != "" {
		service["image"] = image
		service["pull_policy"] = "never"
		delete(service, "build")
	}
	// Postgres 18 changed its default directory. Use the same path in
	// the named volume for both the restore and the running fork.
	if pgdata := plan.StoreMounts[name].PGData; pgdata != "" {
		env, _ := service["environment"].(map[string]any)
		if env == nil {
			env = map[string]any{}
			service["environment"] = env
		}
		env["PGDATA"] = strings.ReplaceAll(pgdata, "$", "$$")
	}
	service["restart"] = "no"
	if deploy, ok := service["deploy"].(map[string]any); ok {
		delete(deploy, "restart_policy")
	}
	if deps, ok := service["depends_on"].(map[string]any); ok {
		for dep := range deps {
			if !include[dep] {
				delete(deps, dep)
			}
		}
		if len(deps) == 0 {
			delete(service, "depends_on")
		}
	}
	if from, ok := service["volumes_from"].([]any); ok {
		for _, entry := range from {
			if ref, _ := entry.(string); !include[strings.SplitN(ref, ":", 2)[0]] {
				return nil, refuse("volumes_from", "service %s mounts volumes from %q, which the fork does not run", name, ref)
			}
		}
	}
	labels := map[string]any{}
	if existing, ok := service["labels"].(map[string]any); ok {
		for key, value := range existing {
			if !hasRoutingPrefix(key) {
				labels[key] = value
			}
		}
	}
	for key, value := range forkLabels(plan) {
		labels[key] = value
	}
	labels[labelService] = name
	labels["traefik.enable"] = "false"
	service["labels"] = labels

	if store := plan.StoreMounts[name]; store.PGData != "" {
		tmpfs, _ := service["tmpfs"].([]any)
		for _, entry := range tmpfs {
			target, _, _ := strings.Cut(fmt.Sprint(entry), ":")
			if store.hidesPostgres(target) {
				return nil, refuse("store_mismatch", "tmpfs %s in %s overlaps captured Postgres data at %s", target, name, store.PGData)
			}
		}
	}
	volumes, err := rewriteMounts(name, service["volumes"], plan)
	if err != nil {
		return nil, err
	}
	if len(volumes) > 0 {
		service["volumes"] = volumes
	} else {
		delete(service, "volumes")
	}
	return service, nil
}

func rewriteMounts(service string, raw any, plan rewritePlan) ([]any, error) {
	entries, _ := raw.([]any)
	store, hasStore := plan.StoreMounts[service]
	var out []any
	for _, entry := range entries {
		mount, ok := entry.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("service %s has a volume entry compose did not normalize: %v", service, entry)
		}
		target, _ := mount["target"].(string)
		if hasStore && target == store.Target {
			continue
		}
		if store.hidesPostgres(target) {
			return nil, refuse("store_mismatch", "mount %s in %s would hide captured Postgres data at %s", target, service, store.PGData)
		}
		source, _ := mount["source"].(string)
		readOnly, _ := mount["read_only"].(bool)
		switch mount["type"] {
		case "volume":
			if source == "" {
				out = append(out, mount)
				continue
			}
			if _, ok := plan.Volumes[source]; !ok {
				return nil, fmt.Errorf("service %s mounts volume %s, which has no fork copy", service, source)
			}
			out = append(out, mount)
		case "bind":
			if plan.ExistingWorktree {
				source = unescapeCompose(source)
			}
			if isDockerSocket(source) || exposesSocket(source, plan.DockerSockets) {
				return nil, refuse("docker_socket", "service %s mounts the Docker socket (%s); a fork with it could control the host's containers", service, source)
			}
			inWorkspace := plan.WorkspaceRoot != "" && (source == plan.WorkspaceRoot || isWithin(source, plan.WorkspaceRoot))
			if inWorkspace && plan.ExistingWorktree && !readOnly {
				resolved, root := realPath(source), realPath(plan.WorkspaceRoot)
				inWorkspace = resolved == root || isWithin(resolved, root)
				mount["source"] = strings.ReplaceAll(resolved, "$", "$$")
			}
			if !readOnly && !inWorkspace {
				return nil, refuse("writable_bind", "service %s mounts %s writable; forks cannot copy host directories outside the workspace, mount it read-only or use a named volume", service, source)
			}
			// Short bind syntax would create a directory even for a missing file.
			if plan.ExistingWorktree && inWorkspace {
				if _, err := os.Stat(source); err != nil {
					return nil, refuse("missing_bind", "service %s needs %s in the worktree; provide it before forking: %v", service, source, err)
				}
				bind, _ := mount["bind"].(map[string]any)
				if bind == nil {
					bind = map[string]any{}
					mount["bind"] = bind
				}
				bind["create_host_path"] = false
			}
			out = append(out, mount)
		default:
			out = append(out, mount)
		}
	}
	if hasStore {
		out = append(out, map[string]any{"type": "volume", "source": store.Volume, "target": store.Target})
	}
	return out, nil
}

// isDockerSocket reports binds that expose the Docker socket. Read-only does
// not help: connecting to a socket needs no write access to it.
func isDockerSocket(path string) bool {
	switch path {
	case "/", "/var", "/var/run", "/run":
		return true
	}
	return strings.HasSuffix(path, "/docker.sock") || strings.HasSuffix(path, "/docker.sock.raw")
}

func exposesSocket(source string, sockets []string) bool {
	for _, candidate := range []string{source, realPath(source)} {
		for _, socket := range sockets {
			if socket == candidate || isWithin(socket, candidate) {
				return true
			}
		}
	}
	return false
}

func hasRoutingPrefix(key string) bool {
	for _, prefix := range routingLabelPrefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

func forkLabels(plan rewritePlan) map[string]any {
	labels := map[string]any{labelFork: plan.Fork}
	if plan.SourceProject != "" {
		labels[labelSourceProject] = plan.SourceProject
	}
	return labels
}

// forkAliases keeps every alias the service had on any source network, so
// hostnames the app uses still resolve on the fork network.
func forkAliases(networks any) any {
	attached, _ := networks.(map[string]any)
	seen := map[string]bool{}
	var aliases []any
	for _, name := range sortedKeys(attached) {
		config, _ := attached[name].(map[string]any)
		list, _ := config["aliases"].([]any)
		for _, alias := range list {
			if text, ok := alias.(string); ok && !seen[text] {
				seen[text] = true
				aliases = append(aliases, text)
			}
		}
	}
	if len(aliases) == 0 {
		return nil
	}
	return map[string]any{"aliases": aliases}
}

func dropHostGateway(raw any) []any {
	var kept []any
	switch hosts := raw.(type) {
	case []any:
		for _, host := range hosts {
			if text, _ := host.(string); !strings.Contains(text, "host-gateway") {
				kept = append(kept, host)
			}
		}
	case map[string]any:
		for _, name := range sortedKeys(hosts) {
			value := fmt.Sprint(hosts[name])
			if value != "host-gateway" {
				kept = append(kept, name+"="+value)
			}
		}
	}
	return kept
}

// planRoutes gives each service that published a port an ingress route:
// Postgres stores get their own TCP entrypoint, other services an HTTP route
// by Host header on one shared entrypoint.
func planRoutes(rendered renderedCompose, services []string, kinds map[string]string) []ServiceRecord {
	sourceServices, _ := rendered["services"].(map[string]any)
	var routes []ServiceRecord
	tcpPort := firstTCPPort
	for _, name := range services {
		service, _ := sourceServices[name].(map[string]any)
		ports, _ := service["ports"].([]any)
		switch kinds[name] {
		case kindPostgres:
			routes = append(routes, ServiceRecord{Name: name, Kind: kindPostgres, Port: 5432, Entrypoint: "pg-" + name, IngressPort: tcpPort})
			tcpPort++
		case kindRedis:
		default:
			if len(ports) == 0 {
				continue
			}
			first, _ := ports[0].(map[string]any)
			target := toInt(first["target"])
			if target == 0 {
				continue
			}
			routes = append(routes, ServiceRecord{Name: name, Port: target, Entrypoint: httpEntrypoint, IngressPort: httpPort})
		}
	}
	return routes
}

func toInt(value any) int {
	switch v := value.(type) {
	case float64:
		return int(v)
	case string:
		n, _ := strconv.Atoi(v)
		return n
	}
	return 0
}

func hostname(service, fork string) string { return service + "." + fork + ".localhost" }

// ingressDefinition is a Traefik with the file provider only. It never gets
// the Docker socket, and it publishes only on loopback, on ports Docker
// picks.
func ingressDefinition(plan rewritePlan) map[string]any {
	command := []any{
		"--providers.file.filename=/etc/bort/ingress.yml",
		"--entrypoints." + httpEntrypoint + ".address=:" + strconv.Itoa(httpPort),
		"--global.checknewversion=false",
		"--global.sendanonymoususage=false",
		"--log.level=ERROR",
	}
	ports := []any{map[string]any{"target": httpPort, "host_ip": "127.0.0.1", "protocol": "tcp"}}
	for _, route := range plan.Routes {
		if route.Entrypoint == httpEntrypoint {
			continue
		}
		command = append(command, "--entrypoints."+route.Entrypoint+".address=:"+strconv.Itoa(route.IngressPort))
		ports = append(ports, map[string]any{"target": route.IngressPort, "host_ip": "127.0.0.1", "protocol": "tcp"})
	}
	labels := forkLabels(plan)
	labels[labelService] = ingressService
	labels["traefik.enable"] = "false"
	return map[string]any{
		"image": traefikImage,
		// The project's env file may set DOCKER_DEFAULT_PLATFORM.
		"platform": plan.Platform,
		"command":  command,
		"ports":    ports,
		"networks": map[string]any{forkNetwork: nil, ingressNetwork: nil},
		"configs":  []any{map[string]any{"source": "bort-ingress", "target": "/etc/bort/ingress.yml"}},
		"labels":   labels,
		"restart":  "no",
	}
}

// ingressDynamicConfig is Traefik's file-provider config, written as JSON,
// which Traefik reads as YAML.
func ingressDynamicConfig(plan rewritePlan) string {
	routers := map[string]any{}
	services := map[string]any{}
	tcpRouters := map[string]any{}
	tcpServices := map[string]any{}
	for _, route := range plan.Routes {
		if route.Entrypoint == httpEntrypoint {
			routers[route.Name] = map[string]any{
				"rule":        "Host(`" + hostname(route.Name, plan.Fork) + "`)",
				"entryPoints": []string{httpEntrypoint},
				"service":     route.Name,
			}
			services[route.Name] = map[string]any{"loadBalancer": map[string]any{"servers": []any{map[string]any{"url": fmt.Sprintf("http://%s:%d", route.Name, route.Port)}}}}
			continue
		}
		tcpRouters[route.Name] = map[string]any{"rule": "HostSNI(`*`)", "entryPoints": []string{route.Entrypoint}, "service": route.Name}
		tcpServices[route.Name] = map[string]any{"loadBalancer": map[string]any{"servers": []any{map[string]any{"address": fmt.Sprintf("%s:%d", route.Name, route.Port)}}}}
	}
	config := map[string]any{}
	if len(routers) > 0 {
		config["http"] = map[string]any{"routers": routers, "services": services}
	}
	if len(tcpRouters) > 0 {
		config["tcp"] = map[string]any{"routers": tcpRouters, "services": tcpServices}
	}
	data, _ := json.MarshalIndent(config, "", "  ")
	return string(data) + "\n"
}

// composeVolumeName returns the Docker volume a compose volume key renders
// to in the source project.
func composeVolumeName(rendered renderedCompose, key string) string {
	volumes, _ := rendered["volumes"].(map[string]any)
	volume, _ := volumes[key].(map[string]any)
	if name, _ := volume["name"].(string); name != "" {
		return name
	}
	return ""
}

// serviceVolumeKeys lists the named compose volumes a service mounts, with
// their targets.
func serviceVolumeKeys(rendered renderedCompose, service string) map[string]string {
	services, _ := rendered["services"].(map[string]any)
	definition, _ := services[service].(map[string]any)
	entries, _ := definition["volumes"].([]any)
	keys := map[string]string{}
	for _, entry := range entries {
		mount, _ := entry.(map[string]any)
		if mount["type"] == "volume" {
			if source, _ := mount["source"].(string); source != "" {
				target, _ := mount["target"].(string)
				keys[source] = target
			}
		}
	}
	return keys
}

// defaultServices lists services a plain `docker compose up` would start,
// for forks with no running source.
func defaultServices(rendered renderedCompose) []string {
	services, _ := rendered["services"].(map[string]any)
	var names []string
	for name, raw := range services {
		definition, _ := raw.(map[string]any)
		if profiles, _ := definition["profiles"].([]any); len(profiles) > 0 {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func deepCopy(value any) any {
	data, _ := json.Marshal(value)
	var out any
	_ = json.Unmarshal(data, &out)
	return out
}
