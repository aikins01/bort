package preparer

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aikins01/bort/internal/analyzer"
	"github.com/aikins01/bort/internal/exporter"
	"github.com/aikins01/bort/internal/planutil"
	"gopkg.in/yaml.v3"
)

type Status string

const (
	APIVersion             = "bort.prepare/v1alpha1"
	ComposeSourceRaw       = exporter.ComposeSourceRaw
	ComposeSourceGenerated = exporter.ComposeSourceGenerated

	StatusGreen  Status = "green"
	StatusYellow Status = "yellow"
	StatusRed    Status = "red"
)

type Readiness string

const (
	ReadinessReadyToCreate Readiness = "ready_to_create"
	ReadinessNeedsInput    Readiness = "needs_input"
	ReadinessNeedsDecision Readiness = "needs_decision"
	ReadinessBlocked       Readiness = "blocked"
)

type Severity string

const (
	SeverityInfo  Severity = "info"
	SeverityWarn  Severity = "warn"
	SeverityError Severity = "error"
)

// Gate code identifiers emitted by the planner. Consumers (CLI views,
// state merging) should reference these constants instead of literal
// strings so renames stay compile-checked.
const (
	GateAppComposeMissing              = "app.compose_missing"
	GateAppComposeIncomplete           = "app.compose_incomplete"
	GateDeployMissingArtifact          = "deploy.missing_artifact"
	GateEnvValuesRequired              = "env.values_required"
	GateEnvValuesRedacted              = "env.values_redacted"
	GateDomainHostMissing              = "domain.host_missing"
	GateDomainServiceMissing           = "domain.service_missing"
	GateDomainServiceNotInCompose      = "domain.service_not_in_compose"
	GateRoutesNone                     = "routes.none"
	GateDataStoreManualReview          = "data_store.manual_review"
	GateDataStorePrepareRequired       = "data_store.prepare_required"
	GateVolumeBindMountReview          = "volume.bind_mount_review"
	GateExternalRequirementResolve     = "external_requirement.resolve"
	GateLinkedResourceMissingCandidate = "linked_resource.missing_candidate"
	GateLinkedResourceConfirmCandidate = "linked_resource.confirm_candidate"
	GateLinkedResourceSelectCandidate  = "linked_resource.select_candidate"
)

// Code prefixes used by consumers to bucket gates by category.
const (
	GateCodePrefixEnv                 = "env."
	GateCodePrefixDataStore           = "data_store."
	GateCodePrefixDomain              = "domain."
	GateCodePrefixLinkedResource      = "linked_resource."
	GateCodePrefixExternalRequirement = "external_requirement."
)

type Options struct {
	BundleDir string
	AppName   string
	Target    string
}

type Result struct {
	APIVersion           string    `json:"apiVersion"`
	BundleDir            string    `json:"bundleDir"`
	Target               string    `json:"target"`
	Source               string    `json:"source,omitempty"`
	SourceDockerEngineID string    `json:"sourceDockerEngineId,omitempty"`
	Status               Status    `json:"status"`
	Apps                 []AppPlan `json:"apps"`
}

type AppPlan struct {
	Name            string           `json:"name"`
	Directory       string           `json:"directory"`
	SourceID        string           `json:"sourceId,omitempty"`
	Platform        string           `json:"platform,omitempty"`
	Role            string           `json:"role,omitempty"`
	ProjectGroup    *ProjectGroup    `json:"projectGroup,omitempty"`
	Status          Status           `json:"status"`
	Readiness       Readiness        `json:"readiness"`
	Resources       ResourceSpecs    `json:"resources"`
	TargetResources *TargetResources `json:"targetResources,omitempty"`
	Gates           []Gate           `json:"gates,omitempty"`
	Actions         []Action         `json:"actions"`
}

type ProjectGroup struct {
	Name        string `json:"name"`
	Environment string `json:"environment,omitempty"`
	Source      string `json:"source,omitempty"`
}

type Action struct {
	Severity Severity `json:"severity"`
	Kind     string   `json:"kind"`
	Message  string   `json:"message"`
}

type Gate struct {
	Readiness   Readiness `json:"readiness"`
	Severity    Severity  `json:"severity"`
	Code        string    `json:"code"`
	Message     string    `json:"message"`
	ResourceRef string    `json:"resourceRef,omitempty"`
	Evidence    []string  `json:"evidence,omitempty"`
}

type ResourceSpecs struct {
	App                  AppResource                   `json:"app"`
	SourceControl        *SourceControlResource        `json:"sourceControl,omitempty"`
	Domains              []DomainResource              `json:"domains,omitempty"`
	EnvFiles             []EnvFileResource             `json:"envFiles,omitempty"`
	Volumes              []VolumeResource              `json:"volumes,omitempty"`
	DataStores           []DataStoreResource           `json:"dataStores,omitempty"`
	ExternalRequirements []ExternalRequirementResource `json:"externalRequirements,omitempty"`
	LinkedResources      []LinkedResourceCandidate     `json:"linkedResources,omitempty"`
	SourceServices       []SourceServiceRef            `json:"sourceServices,omitempty"`
}

// SourceServiceRef carries the source-side container coordinates that
// apply needs to quiesce app workers/web services around a data move.
type SourceServiceRef struct {
	ServiceName   string `json:"serviceName"`
	ContainerID   string `json:"containerId,omitempty"`
	ContainerName string `json:"containerName,omitempty"`
}

type AppResource struct {
	Type           string    `json:"type"`
	Name           string    `json:"name"`
	ComposePath    string    `json:"composePath"`
	ComposeSource  string    `json:"composeSource,omitempty"`
	ComposeMissing bool      `json:"composeMissing,omitempty"`
	MissingInputs  []string  `json:"missingInputs,omitempty"`
	Readiness      Readiness `json:"readiness"`
}

type SourceControlResource struct {
	Repository string    `json:"repository,omitempty"`
	Branch     string    `json:"branch,omitempty"`
	CommitSHA  string    `json:"commitSha,omitempty"`
	Provider   string    `json:"provider,omitempty"`
	Auth       string    `json:"auth,omitempty"`
	Evidence   []string  `json:"evidence,omitempty"`
	Readiness  Readiness `json:"readiness"`
}

type DomainResource struct {
	Host        string    `json:"host"`
	ServiceName string    `json:"serviceName,omitempty"`
	Port        string    `json:"port,omitempty"`
	Source      string    `json:"source,omitempty"`
	Readiness   Readiness `json:"readiness"`
}

type EnvFileResource struct {
	Path          string   `json:"path"`
	Keys          []string `json:"keys,omitempty"`
	MissingValues []string `json:"missingValues,omitempty"`
}

type VolumeResource struct {
	Service             string    `json:"service,omitempty"`
	Type                string    `json:"type"`
	Name                string    `json:"name,omitempty"`
	Source              string    `json:"source,omitempty"`
	Target              string    `json:"target"`
	ReadWrite           bool      `json:"readWrite"`
	Portability         string    `json:"portability,omitempty"`
	Readiness           Readiness `json:"readiness"`
	SizeBytes           int64     `json:"sizeBytes,omitempty"`
	FileCount           int64     `json:"fileCount,omitempty"`
	SourceContainerID   string    `json:"sourceContainerId,omitempty"`
	SourceContainerName string    `json:"sourceContainerName,omitempty"`
}

type DataStoreResource struct {
	Kind                string    `json:"kind"`
	Engine              string    `json:"engine,omitempty"`
	Service             string    `json:"service"`
	Image               string    `json:"image,omitempty"`
	Volumes             []string  `json:"volumes,omitempty"`
	Strategy            string    `json:"strategy"`
	Fallback            string    `json:"fallback,omitempty"`
	Criticality         string    `json:"criticality"`
	Readiness           Readiness `json:"readiness"`
	SourceContainerID   string    `json:"sourceContainerId,omitempty"`
	SourceContainerName string    `json:"sourceContainerName,omitempty"`
}

type ExternalRequirementResource struct {
	Kind      string    `json:"kind"`
	Evidence  []string  `json:"evidence,omitempty"`
	Linkable  bool      `json:"linkable"`
	Readiness Readiness `json:"readiness"`
}

type LinkedResourceCandidate struct {
	Kind                 string              `json:"kind"`
	App                  string              `json:"app"`
	AppID                string              `json:"appId,omitempty"`
	Role                 string              `json:"role,omitempty"`
	Runtime              string              `json:"runtime,omitempty"`
	Confidence           string              `json:"confidence"`
	Reasons              []string            `json:"reasons,omitempty"`
	Networks             []string            `json:"networks,omitempty"`
	DataStores           []DataStoreResource `json:"dataStores,omitempty"`
	Source               string              `json:"source"`
	RequiresConfirmation bool                `json:"requiresConfirmation"`
	Readiness            Readiness           `json:"readiness"`
}

func Plan(opts Options) (Result, error) {
	if opts.BundleDir == "" {
		opts.BundleDir = "bort-bundle"
	}
	if opts.Target == "" {
		opts.Target = "dokploy"
	}
	if opts.Target != "dokploy" && opts.Target != "coolify" {
		return Result{}, fmt.Errorf("unsupported target %q; use dokploy or coolify", opts.Target)
	}

	index, err := readIndex(opts.BundleDir)
	if err != nil {
		return Result{}, err
	}
	if index.Source == "dokploy" && opts.Target != "coolify" {
		return Result{}, fmt.Errorf("Dokploy source bundles require --target coolify")
	}

	result := Result{
		APIVersion:           APIVersion,
		BundleDir:            opts.BundleDir,
		Target:               opts.Target,
		Source:               index.Source,
		SourceDockerEngineID: index.SourceDockerEngineID,
		Status:               StatusGreen,
	}
	appNames := make(map[string]bool, len(index.Apps))
	for _, app := range index.Apps {
		if opts.AppName != "" && app.SourceID != opts.AppName && app.Name != opts.AppName && app.Directory != opts.AppName && planutil.Slug(app.Name) != planutil.Slug(opts.AppName) {
			continue
		}
		if opts.Target == "coolify" && appNames[app.Name] {
			return Result{}, fmt.Errorf("duplicate Dokploy app name %q cannot identify separate run steps; rerun with --app and one source ID: %s", app.Name, strings.Join(sourceIDsNamed(index.Apps, app.Name), ", "))
		}
		appNames[app.Name] = true

		appPlan, err := planApp(opts.BundleDir, opts.Target, app)
		if err != nil {
			return Result{}, err
		}
		result.Apps = append(result.Apps, appPlan)
		result.Status = WorseStatus(result.Status, appPlan.Status)
	}

	if opts.Target == "coolify" && opts.AppName != "" {
		if len(result.Apps) > 1 {
			names := make([]string, 0, len(result.Apps))
			for _, app := range result.Apps {
				names = append(names, fmt.Sprintf("%s (%s)", app.Name, app.SourceID))
			}
			return Result{}, fmt.Errorf("--app %q matches %s; select one resource by its exact source ID", opts.AppName, strings.Join(names, ", "))
		}
		addPartialRouteHandoffGates(&result, index.Apps)
	}
	if len(result.Apps) == 0 {
		if opts.AppName != "" {
			return Result{}, fmt.Errorf("app %q not found in bundle", opts.AppName)
		}
		return Result{}, fmt.Errorf("bundle has no apps")
	}

	return result, nil
}

func planApp(bundleDir, target string, app exporter.AppSummary) (AppPlan, error) {
	appDir := filepath.Join(bundleDir, filepath.FromSlash(app.Directory))
	topology, err := readTopology(filepath.Join(appDir, "topology.json"))
	if err != nil {
		return AppPlan{}, fmt.Errorf("read topology for %s: %w", app.Name, err)
	}
	composeSource, err := app.EffectiveComposeSource()
	if err != nil {
		return AppPlan{}, fmt.Errorf("read compose source for %s: %w", app.Name, err)
	}

	plan := AppPlan{Name: app.Name, Directory: app.Directory, SourceID: app.SourceID, Platform: app.Platform, Role: app.Role, ProjectGroup: projectGroup(app.ProjectGroup), Status: StatusGreen, Readiness: ReadinessReadyToCreate}
	plan.Resources, err = resourceSpecs(app, appDir, topology, composeSource)
	if err != nil {
		return AppPlan{}, fmt.Errorf("read compose services for %s: %w", app.Name, err)
	}
	addReadinessGates(&plan, topology)
	plan.add(SeverityInfo, "compose", fmt.Sprintf("would create %s compose app from compose.yaml", target))
	addSourceControlActions(&plan, target)
	addEnvironmentActions(&plan, topology, target)
	addRouteActions(&plan, target)
	if target != "coolify" {
		addDataStoreActions(&plan)
	}
	addLinkedResourceActions(&plan, target)
	if target == "coolify" {
		addCoolifyGates(&plan, app, topology)
	} else {
		addVolumeActions(&plan)
	}
	plan.Readiness = ReadinessFromGates(plan.Gates)
	plan.Status = StatusFromReadiness(plan.Readiness)
	plan.TargetResources = targetResources(target, plan)
	return plan, nil
}

func targetResources(target string, plan AppPlan) *TargetResources {
	switch strings.ToLower(strings.TrimSpace(target)) {
	case "dokploy":
		return &TargetResources{Platform: "dokploy", DryRun: true, Dokploy: dokployResources(plan)}
	case "coolify":
		return &TargetResources{Platform: "coolify", DryRun: true, Coolify: &CoolifyResources{
			ServiceName: plan.Name, ComposePath: plan.Resources.App.ComposePath, Project: plan.ProjectGroup,
		}}
	default:
		return nil
	}
}

func projectGroup(group *exporter.ProjectGroup) *ProjectGroup {
	if group == nil {
		return nil
	}
	return &ProjectGroup{Name: group.Name, Environment: group.Environment, Source: group.Source}
}

func resourceSpecs(app exporter.AppSummary, appDir string, topology analyzer.Topology, composeSource string) (ResourceSpecs, error) {
	composePath := filepath.Join(appDir, "compose.yaml")
	composeContents, composeErr := os.ReadFile(composePath)
	resources := ResourceSpecs{
		App:      appResource(app.Name, composeSource, composeContents, composeErr),
		EnvFiles: envFileResources(appDir, app),
	}
	resources.SourceControl = sourceControlResource(topology.SourceControl)
	for _, service := range topology.SourceServices {
		if service.ContainerID == "" && service.ContainerName == "" {
			continue
		}
		resources.SourceServices = append(resources.SourceServices, SourceServiceRef{
			ServiceName:   service.ServiceName,
			ContainerID:   service.ContainerID,
			ContainerName: service.ContainerName,
		})
	}
	composeServices := map[string]struct{}{}
	if !resources.App.ComposeMissing {
		var err error
		composeServices, err = composeServiceNames(composeContents)
		if err != nil {
			return ResourceSpecs{}, err
		}
	}
	rawServiceNamesByContainer := make(map[string]string, len(resources.SourceServices))
	routesNameContainers := strings.TrimSpace(app.ComposeSource) == ""
	for _, sourceService := range resources.SourceServices {
		containerName := strings.TrimSpace(sourceService.ContainerName)
		serviceName := strings.TrimSpace(sourceService.ServiceName)
		if !routesNameContainers || containerName == "" {
			continue
		}
		if _, exists := rawServiceNamesByContainer[containerName]; exists {
			continue
		}
		if _, exists := composeServices[serviceName]; exists {
			rawServiceNamesByContainer[containerName] = serviceName
		}
	}

	for _, route := range topology.Routes {
		serviceName := strings.TrimSpace(route.ServiceName)
		serviceExists := true
		if !resources.App.ComposeMissing {
			serviceName, serviceExists = preparedServiceName(serviceName, route.Source, rawServiceNamesByContainer, composeSource, composeServices)
		}
		readiness := ReadinessReadyToCreate
		if strings.TrimSpace(route.Host) == "" {
			readiness = ReadinessNeedsInput
		} else if strings.TrimSpace(serviceName) == "" {
			readiness = ReadinessBlocked
		} else if !serviceExists {
			readiness = ReadinessBlocked
		}
		resources.Domains = append(resources.Domains, DomainResource{
			Host:        route.Host,
			ServiceName: serviceName,
			Port:        route.Port,
			Source:      route.Source,
			Readiness:   readiness,
		})
	}

	for _, volume := range topology.StatefulVolumes {
		resources.Volumes = append(resources.Volumes, volumeResource(volume))
	}
	for _, store := range topology.DataStores {
		resources.DataStores = append(resources.DataStores, dataStoreResource(store))
	}
	for _, requirement := range topology.ExternalRequirements {
		linkable := analyzer.IsLinkableRequirement(requirement.Kind)
		resources.ExternalRequirements = append(resources.ExternalRequirements, ExternalRequirementResource{
			Kind:      requirement.Kind,
			Evidence:  planutil.UniqueStrings(requirement.Evidence),
			Linkable:  linkable,
			Readiness: ReadinessReadyToCreate,
		})
	}
	for _, link := range topology.LinkedResources {
		resources.LinkedResources = append(resources.LinkedResources, linkedResourceCandidate(link))
	}

	return resources, nil
}

func composeServiceNames(contents []byte) (map[string]struct{}, error) {
	var document struct {
		Services map[string]yaml.Node `yaml:"services"`
	}
	if err := yaml.Unmarshal(contents, &document); err != nil {
		return nil, err
	}
	names := make(map[string]struct{}, len(document.Services))
	for name := range document.Services {
		names[name] = struct{}{}
	}
	return names, nil
}

func preparedServiceName(serviceName, routeSource string, rawServiceNamesByContainer map[string]string, composeSource string, composeServices map[string]struct{}) (string, bool) {
	if len(composeServices) == 1 && (serviceName == "" || (composeSource == ComposeSourceRaw && routeSource == "fqdn")) {
		for name := range composeServices {
			return name, true
		}
	}
	switch composeSource {
	case ComposeSourceGenerated:
		if _, ok := composeServices[serviceName]; ok {
			return serviceName, true
		}
		generatedName := planutil.Slug(serviceName)
		if generatedName == "" && serviceName != "" {
			generatedName = "app"
		}
		if _, ok := composeServices[generatedName]; ok {
			return generatedName, true
		}
		return serviceName, false
	case ComposeSourceRaw:
		if mappedService, ok := rawServiceNamesByContainer[serviceName]; ok {
			return mappedService, true
		}
		_, ok := composeServices[serviceName]
		return serviceName, ok
	default:
		return serviceName, false
	}
}

func appResource(name, composeSource string, contents []byte, composeErr error) AppResource {
	resource := AppResource{
		Type:          "compose",
		Name:          name,
		ComposePath:   "compose.yaml",
		ComposeSource: composeSource,
		Readiness:     ReadinessReadyToCreate,
	}

	if composeErr != nil {
		resource.Readiness = ReadinessBlocked
		resource.ComposeMissing = true
		return resource
	}
	for _, placeholder := range []string{"TODO_REPLACE_IMAGE", "TODO_REPLACE_SOURCE"} {
		if strings.Contains(string(contents), placeholder) {
			resource.MissingInputs = append(resource.MissingInputs, placeholder)
		}
	}
	resource.MissingInputs = planutil.UniqueStrings(resource.MissingInputs)
	if len(resource.MissingInputs) > 0 {
		resource.Readiness = ReadinessBlocked
	}
	return resource
}

func sourceControlResource(source *analyzer.SourceControl) *SourceControlResource {
	if source == nil {
		return nil
	}
	return &SourceControlResource{
		Repository: source.Repository,
		Branch:     source.Branch,
		CommitSHA:  source.CommitSHA,
		Provider:   source.Provider,
		Auth:       source.Auth,
		Evidence:   planutil.UniqueStrings(source.Evidence),
		Readiness:  ReadinessReadyToCreate,
	}
}

func envFileResources(appDir string, app exporter.AppSummary) []EnvFileResource {
	paths := envFiles(appDir, app.PrivateEnvValues)
	resources := make([]EnvFileResource, 0, len(paths))
	for _, path := range paths {
		if app.Platform == "dokploy" && filepath.Base(path) == ".env" {
			// Raw Dokploy dotenv can contain multiline values; line splitting
			// would expose value fragments as variable names in the preview.
			resources = append(resources, EnvFileResource{Path: ".env"})
			continue
		}
		resource := envFileResource(path)
		if len(resource.Keys) > 0 {
			resources = append(resources, resource)
		}
	}
	return resources
}

func envFileResource(path string) EnvFileResource {
	resource := EnvFileResource{Path: filepath.Base(path)}

	file, err := os.Open(path)
	if err != nil {
		return resource
	}
	defer file.Close()

	keys := []string{}
	missing := []string{}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		keys = append(keys, key)
		if !ok || strings.TrimSpace(value) == "" {
			missing = append(missing, key)
		}
	}

	resource.Keys = planutil.UniqueStrings(keys)
	resource.MissingValues = planutil.UniqueStrings(missing)
	return resource
}

func volumeResource(volume analyzer.StatefulVolume) VolumeResource {
	readiness := ReadinessReadyToCreate
	portability := "portable"
	if volume.Type == "bind" {
		portability = "host_path_preserved"
	}
	return VolumeResource{
		Service:             volume.Service,
		Type:                volume.Type,
		Name:                volume.Name,
		Source:              volume.Source,
		Target:              volume.Target,
		ReadWrite:           volume.RW,
		Portability:         portability,
		Readiness:           readiness,
		SizeBytes:           volume.SizeBytes,
		FileCount:           volume.FileCount,
		SourceContainerID:   volume.SourceContainerID,
		SourceContainerName: volume.SourceContainerName,
	}
}

func dataStoreResource(store analyzer.DataStore) DataStoreResource {
	readiness := ReadinessReadyToCreate
	if store.Kind == "unknown" || store.Strategy == "manual_review" {
		readiness = ReadinessBlocked
	} else if strings.TrimSpace(store.Strategy) == "" {
		readiness = ReadinessNeedsDecision
	}
	return DataStoreResource{
		Kind:                store.Kind,
		Engine:              store.Engine,
		Service:             store.Service,
		Image:               store.Image,
		Volumes:             planutil.UniqueStrings(store.Volumes),
		Strategy:            store.Strategy,
		Fallback:            store.Fallback,
		Criticality:         store.Criticality,
		Readiness:           readiness,
		SourceContainerID:   store.SourceContainerID,
		SourceContainerName: store.SourceContainerName,
	}
}

func linkedResourceCandidate(link analyzer.ResourceLink) LinkedResourceCandidate {
	stores := make([]DataStoreResource, 0, len(link.DataStores))
	for _, store := range link.DataStores {
		stores = append(stores, dataStoreResource(store))
	}
	confidence := planutil.Fallback(link.Confidence, "unknown")
	return LinkedResourceCandidate{
		Kind:                 link.Kind,
		App:                  link.App,
		AppID:                link.AppID,
		Role:                 link.Role,
		Runtime:              link.Runtime,
		Confidence:           confidence,
		Reasons:              planutil.UniqueStrings(link.Reasons),
		Networks:             planutil.UniqueStrings(link.Networks),
		DataStores:           stores,
		Source:               "heuristic",
		RequiresConfirmation: false,
		Readiness:            ReadinessReadyToCreate,
	}
}

func addReadinessGates(plan *AppPlan, topology analyzer.Topology) {
	if plan.Resources.App.ComposeMissing {
		plan.addGate(ReadinessBlocked, SeverityError, GateAppComposeMissing, "compose.yaml is missing; target app shell cannot be prepared", "app", nil)
	}
	if len(plan.Resources.App.MissingInputs) > 0 {
		missing := plan.Resources.App.MissingInputs
		message := fmt.Sprintf("compose.yaml contains placeholders that must be replaced before target preparation: %s", strings.Join(missing, ", "))
		plan.addGate(ReadinessBlocked, SeverityError, GateAppComposeIncomplete, message, "app", missing)
	}
	if risk, ok := topologyRisk(topology, GateDeployMissingArtifact); ok {
		plan.Resources.App.Readiness = ReadinessBlocked
		plan.addGate(ReadinessBlocked, SeverityError, GateDeployMissingArtifact, risk.Message, "app", nil)
	}
	for _, code := range []string{"deploy.source_only", "deploy.resolved_only"} {
		if risk, ok := topologyRisk(topology, code); ok {
			plan.Resources.App.Readiness = WorseReadiness(plan.Resources.App.Readiness, ReadinessNeedsDecision)
			plan.addGate(ReadinessNeedsDecision, SeverityWarn, code, risk.Message, "app", nil)
		}
	}

	for _, envFile := range plan.Resources.EnvFiles {
		if len(envFile.MissingValues) > 0 {
			message := fmt.Sprintf("fill %d value(s) in %s before deploy", len(envFile.MissingValues), envFile.Path)
			plan.addGate(ReadinessNeedsInput, SeverityWarn, GateEnvValuesRequired, message, "env:"+envFile.Path, envFile.MissingValues)
		}
	}
	if risk, ok := topologyRisk(topology, GateEnvValuesRedacted); ok {
		plan.addGate(ReadinessNeedsInput, SeverityWarn, GateEnvValuesRedacted, risk.Message, "env", nil)
	}

	for _, domain := range plan.Resources.Domains {
		resourceRef := "domain:" + planutil.Fallback(domain.Host, "missing-host")
		if strings.TrimSpace(domain.Host) == "" {
			plan.addGate(ReadinessNeedsInput, SeverityWarn, GateDomainHostMissing, "domain route has no host and must be filled before deploy", resourceRef, nil)
		} else if strings.TrimSpace(domain.ServiceName) == "" {
			plan.addGate(ReadinessBlocked, SeverityError, GateDomainServiceMissing, fmt.Sprintf("domain %s has no service mapping and compose.yaml does not identify a unique service; rescan or correct the route before deploy", domain.Host), resourceRef, nil)
		} else if domain.Readiness == ReadinessBlocked {
			plan.addGate(ReadinessBlocked, SeverityError, GateDomainServiceNotInCompose, fmt.Sprintf("domain %s points at service %q, which is not present in compose.yaml; rescan or correct the route before deploy", domain.Host, domain.ServiceName), resourceRef, []string{domain.ServiceName})
		}
	}
	if len(plan.Resources.Domains) == 0 {
		if risk, ok := topologyRisk(topology, GateRoutesNone); ok {
			plan.addGate(ReadinessNeedsDecision, SeverityWarn, GateRoutesNone, risk.Message, "domains", nil)
		}
	}

	for _, store := range plan.Resources.DataStores {
		resourceRef := "data-store:" + planutil.Fallback(store.Service, store.Kind)
		if store.Readiness == ReadinessBlocked {
			message := fmt.Sprintf("manual data-store review required for service %s before target preparation can be trusted", planutil.Fallback(store.Service, "unknown"))
			plan.addGate(ReadinessBlocked, SeverityError, GateDataStoreManualReview, message, resourceRef, store.Volumes)
			continue
		}
		if store.Readiness == ReadinessNeedsDecision {
			message := fmt.Sprintf("confirm %s data-store preparation strategy %s for service %s", dataStoreLabel(store), planutil.Fallback(store.Strategy, "manual_review"), planutil.Fallback(store.Service, "unknown"))
			plan.addGate(ReadinessNeedsDecision, SeverityWarn, GateDataStorePrepareRequired, message, resourceRef, store.Volumes)
		}
	}
}

func addEnvironmentActions(plan *AppPlan, topology analyzer.Topology, target string) {
	_, hasMagicEnv := topologyRisk(topology, "env.coolify_service_magic")
	magicEnvAction := "review preserved Coolify SERVICE_URL/SERVICE_FQDN/SERVICE_NAME values after Dokploy routes are in place"
	if target == "coolify" {
		magicEnvAction = "Coolify generates SERVICE_URL/SERVICE_FQDN values itself; a stateless import refuses Compose that sets or references them"
	}
	if len(plan.Resources.EnvFiles) == 0 {
		if hasMagicEnv {
			plan.add(SeverityInfo, "environment", magicEnvAction)
		}
		return
	}

	items := []string{}
	for _, envFile := range plan.Resources.EnvFiles {
		if count := len(envFile.Keys); count > 0 {
			items = append(items, fmt.Sprintf("%s (%d vars)", envFile.Path, count))
		}
	}
	if len(items) == 0 {
		if hasMagicEnv {
			plan.add(SeverityInfo, "environment", magicEnvAction)
		}
		return
	}

	severity := SeverityInfo
	if plan.hasGate(GateEnvValuesRedacted) {
		severity = SeverityWarn
	}
	plan.add(severity, "environment", fmt.Sprintf("review and fill exported env examples before deploy: %s", strings.Join(items, ", ")))
	if hasMagicEnv {
		plan.add(SeverityInfo, "environment", magicEnvAction)
	}
}

func addSourceControlActions(plan *AppPlan, target string) {
	if plan.Resources.SourceControl == nil {
		return
	}
	control := plan.Resources.SourceControl
	repo := planutil.Fallback(control.Repository, "the source repository")
	if target == "coolify" {
		plan.add(SeverityInfo, "source-control", fmt.Sprintf("would import %s as a Compose snapshot; connect Git credentials in Coolify separately", repo))
		return
	}
	message := fmt.Sprintf("will not copy Coolify source credentials for %s; connect a Dokploy source after cutover for future Git deploys", repo)
	if control.Auth == "https" || control.Auth == "git" {
		message = fmt.Sprintf("will deploy %s from raw compose/image snapshot; connect it in Dokploy later only if future Git deploys are needed", repo)
	}
	plan.add(SeverityInfo, "source-control", message)
}

func addRouteActions(plan *AppPlan, target string) {
	if len(plan.Resources.Domains) == 0 {
		if plan.hasGate(GateRoutesNone) {
			plan.add(SeverityWarn, "route", fmt.Sprintf("confirm this app is internal-only or add %s domains manually", target))
		}
		return
	}

	for _, domain := range plan.Resources.Domains {
		message := fmt.Sprintf("would create %s domain %s", target, planutil.Fallback(domain.Host, "<missing host>"))
		if domain.ServiceName != "" {
			message += " for service " + domain.ServiceName
		}
		if domain.Port != "" {
			message += " on port " + domain.Port
		}
		plan.add(SeverityInfo, "route", message)
	}
}

func addDataStoreActions(plan *AppPlan) {
	for _, store := range plan.Resources.DataStores {
		severity := SeverityInfo
		message := fmt.Sprintf("will prepare %s data store for service %s with %s", dataStoreLabel(store), planutil.Fallback(store.Service, "unknown"), planutil.Fallback(store.Strategy, "manual_review"))
		if store.Readiness != ReadinessReadyToCreate {
			severity = SeverityWarn
			message = fmt.Sprintf("needs %s data store preparation for service %s with %s", dataStoreLabel(store), planutil.Fallback(store.Service, "unknown"), planutil.Fallback(store.Strategy, "manual_review"))
		}
		if store.Fallback != "" {
			message += "; fallback " + store.Fallback
		}
		if store.Criticality != "" {
			message += "; criticality " + store.Criticality
		}
		plan.add(severity, "data-store", message)
	}
}

func addLinkedResourceActions(plan *AppPlan, target string) {
	linksByKind := map[string][]LinkedResourceCandidate{}
	for _, link := range plan.Resources.LinkedResources {
		linksByKind[link.Kind] = append(linksByKind[link.Kind], link)
	}

	for _, requirement := range plan.Resources.ExternalRequirements {
		evidence := describeRequirementEvidence(requirement)
		if !requirement.Linkable {
			plan.add(SeverityInfo, "external-requirement", fmt.Sprintf("uses external %s settings from source%s", requirement.Kind, evidence))
			continue
		}

		links := linksByKind[requirement.Kind]
		if target == "coolify" && len(links) > 0 {
			plan.add(SeverityWarn, "linked-resource", fmt.Sprintf("review source %s dependencies before importing to Coolify: %s", supportResourceKindLabel(requirement.Kind), summarizeSupportResourceLabels(linkedResourceCandidateLabels(links), 4)))
			continue
		}
		switch {
		case len(links) == 0:
			plan.add(SeverityInfo, "linked-resource", fmt.Sprintf("will keep existing %s settings%s", supportResourceKindLabel(requirement.Kind), evidence))
		case len(links) == 1:
			plan.add(SeverityInfo, "linked-resource", fmt.Sprintf("detected %s uses %s in Dokploy", supportResourceKindLabel(requirement.Kind), supportResourceCandidateLabel(links[0])))
		default:
			plan.add(SeverityInfo, "linked-resource", fmt.Sprintf("detected %s can use these Dokploy apps: %s", supportResourceKindLabel(requirement.Kind), summarizeSupportResourceLabels(linkedResourceCandidateLabels(links), 4)))
		}
	}
}

func describeRequirementEvidence(requirement ExternalRequirementResource) string {
	if len(requirement.Evidence) == 0 {
		return ""
	}
	return " from env names: " + strings.Join(requirement.Evidence, ", ")
}

func addVolumeActions(plan *AppPlan) {
	for _, volume := range plan.Resources.Volumes {
		switch volume.Type {
		case "bind":
			plan.add(SeverityInfo, "volume", hostFileMountAction(volume))
		case "volume":
			plan.add(SeverityInfo, "volume", fmt.Sprintf("would create target volume and sync state for %s", volumeResourceLabel(volume)))
		}
	}
}

func readIndex(bundleDir string) (exporter.Summary, error) {
	var summary exporter.Summary
	if err := readJSON(filepath.Join(bundleDir, "index.json"), &summary); err != nil {
		return exporter.Summary{}, err
	}
	return summary, nil
}

func readTopology(path string) (analyzer.Topology, error) {
	var topology analyzer.Topology
	if err := readJSON(path, &topology); err != nil {
		return analyzer.Topology{}, err
	}
	return topology, nil
}

func readJSON(path string, out any) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	return json.NewDecoder(file).Decode(out)
}

func envExampleFiles(appDir string) []string {
	return envFiles(appDir, false)
}

func envFiles(appDir string, privateEnvValues bool) []string {
	entries, err := os.ReadDir(appDir)
	if err != nil {
		return nil
	}
	paths := []string{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, ".env") || (privateEnvValues && strings.HasSuffix(name, ".example")) || (!privateEnvValues && !strings.HasSuffix(name, ".example")) {
			continue
		}
		paths = append(paths, filepath.Join(appDir, name))
	}
	sort.Strings(paths)
	return paths
}

func topologyRisk(topology analyzer.Topology, code string) (analyzer.RiskReason, bool) {
	for _, risk := range topology.RiskReasons {
		if risk.Code == code {
			return risk, true
		}
	}
	return analyzer.RiskReason{}, false
}

func linkedResourceCandidateLabels(links []LinkedResourceCandidate) []string {
	labels := make([]string, 0, len(links))
	for _, link := range links {
		labels = append(labels, supportResourceCandidateLabel(link))
	}
	return planutil.UniqueStrings(labels)
}

func supportResourceCandidateLabel(link LinkedResourceCandidate) string {
	label := planutil.Fallback(link.App, "unknown")
	confidence := strings.TrimSpace(link.Confidence)
	if confidence != "" && confidence != "likely" && confidence != "detected" {
		label += " (possible match)"
	}
	return label
}

func supportResourceKindLabel(kind string) string {
	switch kind {
	case "database":
		return "database"
	case "redis":
		return "redis/cache"
	case "object-storage":
		return "object storage"
	case "email":
		return "email"
	default:
		return strings.ReplaceAll(kind, "-", " ")
	}
}

func summarizeSupportResourceLabels(labels []string, limit int) string {
	if limit <= 0 || len(labels) <= limit {
		return strings.Join(labels, ", ")
	}
	shown := append([]string{}, labels[:limit]...)
	shown = append(shown, fmt.Sprintf("+%d more", len(labels)-limit))
	return strings.Join(shown, ", ")
}

func volumeResourceLabel(volume VolumeResource) string {
	return volumeTargetLabel(volume.Service, volume.Target)
}

func hostFileMountAction(volume VolumeResource) string {
	return "will preserve VPS file/folder " + hostFileMountLabel(volume)
}

func hostFileMountLabel(volume VolumeResource) string {
	source := strings.TrimSpace(volume.Source)
	target := strings.TrimSpace(volume.Target)
	switch {
	case source != "" && target != "":
		return source + " -> " + target
	case source != "":
		return source
	case target != "":
		return "mounted at " + target
	default:
		return "mounted into the container"
	}
}

func volumeTargetLabel(service, target string) string {
	label := planutil.Fallback(service, "app")
	if target != "" {
		label += " -> " + target
	}
	return label
}

func dataStoreLabel(store DataStoreResource) string {
	label := store.Kind
	if store.Engine != "" && store.Engine != store.Kind {
		label += "/" + store.Engine
	}
	return label
}

func (p *AppPlan) add(severity Severity, kind, message string) {
	p.Actions = append(p.Actions, Action{Severity: severity, Kind: kind, Message: message})
}

func (p AppPlan) hasGate(code string) bool {
	for _, gate := range p.Gates {
		if gate.Code == code {
			return true
		}
	}
	return false
}

func (p *AppPlan) addGate(readiness Readiness, severity Severity, code, message, resourceRef string, evidence []string) {
	p.Gates = append(p.Gates, Gate{
		Readiness:   readiness,
		Severity:    severity,
		Code:        code,
		Message:     message,
		ResourceRef: resourceRef,
		Evidence:    planutil.UniqueStrings(evidence),
	})
}

func ReadinessFromGates(gates []Gate) Readiness {
	readiness := ReadinessReadyToCreate
	for _, gate := range gates {
		readiness = WorseReadiness(readiness, gate.Readiness)
	}
	return readiness
}

func WorseReadiness(a, b Readiness) Readiness {
	if ReadinessRank(b) > ReadinessRank(a) {
		return b
	}
	return a
}

func ReadinessRank(readiness Readiness) int {
	switch readiness {
	case ReadinessBlocked:
		return 3
	case ReadinessNeedsInput:
		return 2
	case ReadinessNeedsDecision:
		return 1
	default:
		return 0
	}
}

func StatusFromReadiness(readiness Readiness) Status {
	switch readiness {
	case ReadinessBlocked:
		return StatusRed
	case ReadinessNeedsInput, ReadinessNeedsDecision:
		return StatusYellow
	default:
		return StatusGreen
	}
}

func SeverityFromReadiness(readiness Readiness) Severity {
	switch readiness {
	case ReadinessBlocked:
		return SeverityError
	case ReadinessNeedsInput, ReadinessNeedsDecision:
		return SeverityWarn
	default:
		return SeverityInfo
	}
}

func ClampReadinessToDecision(readiness Readiness) Readiness {
	switch readiness {
	case ReadinessBlocked, ReadinessNeedsInput:
		return readiness
	default:
		return ReadinessNeedsDecision
	}
}

func WorseStatus(a, b Status) Status {
	if a == StatusRed || b == StatusRed {
		return StatusRed
	}
	if a == StatusYellow || b == StatusYellow {
		return StatusYellow
	}
	return StatusGreen
}

func sourceIDsNamed(apps []exporter.AppSummary, name string) []string {
	var ids []string
	for _, app := range apps {
		if app.Name == name {
			ids = append(ids, app.SourceID)
		}
	}
	return ids
}
