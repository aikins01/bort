package preparer

import "github.com/aikins01/bort/internal/planutil"

type TargetResources struct {
	Platform string            `json:"platform"`
	DryRun   bool              `json:"dryRun"`
	Dokploy  *DokployResources `json:"dokploy,omitempty"`
	Coolify  *CoolifyResources `json:"coolify,omitempty"`
}

type DokployResources struct {
	Project              DokployProject               `json:"project"`
	ComposeApp           DokployComposeApp            `json:"composeApp"`
	SourceControl        *DokploySourceControl        `json:"sourceControl,omitempty"`
	Domains              []DokployDomain              `json:"domains,omitempty"`
	EnvFiles             []DokployEnvFile             `json:"envFiles,omitempty"`
	Volumes              []DokployVolume              `json:"volumes,omitempty"`
	DataStores           []DokployDataStore           `json:"dataStores,omitempty"`
	ExternalRequirements []DokployExternalRequirement `json:"externalRequirements,omitempty"`
	LinkedResources      []DokployLinkedResource      `json:"linkedResources,omitempty"`
}

type DokployProject struct {
	Name        string `json:"name"`
	Environment string `json:"environment,omitempty"`
	Source      string `json:"source,omitempty"`
}

type DokployComposeApp struct {
	Name            string    `json:"name"`
	DisplayName     string    `json:"displayName"`
	SourceDirectory string    `json:"sourceDirectory"`
	ComposePath     string    `json:"composePath"`
	Type            string    `json:"type"`
	Readiness       Readiness `json:"readiness"`
	ComposeMissing  bool      `json:"composeMissing,omitempty"`
	MissingInputs   []string  `json:"missingInputs,omitempty"`
}

type DokploySourceControl struct {
	Repository string    `json:"repository,omitempty"`
	Branch     string    `json:"branch,omitempty"`
	Provider   string    `json:"provider,omitempty"`
	Auth       string    `json:"auth,omitempty"`
	Action     string    `json:"action"`
	Readiness  Readiness `json:"readiness"`
}

type DokployDomain struct {
	Host        string    `json:"host"`
	ServiceName string    `json:"serviceName,omitempty"`
	Port        string    `json:"port,omitempty"`
	AttachTo    string    `json:"attachTo"`
	Readiness   Readiness `json:"readiness"`
}

type DokployEnvFile struct {
	Path          string   `json:"path"`
	Keys          []string `json:"keys,omitempty"`
	MissingValues []string `json:"missingValues,omitempty"`
	NeedsValues   bool     `json:"needsValues"`
}

type DokployVolume struct {
	Name                string    `json:"name,omitempty"`
	Service             string    `json:"service,omitempty"`
	Source              string    `json:"source,omitempty"`
	Target              string    `json:"target"`
	Type                string    `json:"type"`
	Action              string    `json:"action"`
	Portability         string    `json:"portability,omitempty"`
	Readiness           Readiness `json:"readiness"`
	SourceContainerID   string    `json:"sourceContainerId,omitempty"`
	SourceContainerName string    `json:"sourceContainerName,omitempty"`
}

type DokployDataStore struct {
	Kind                string    `json:"kind"`
	Engine              string    `json:"engine,omitempty"`
	Service             string    `json:"service"`
	Strategy            string    `json:"strategy"`
	Fallback            string    `json:"fallback,omitempty"`
	Criticality         string    `json:"criticality"`
	Action              string    `json:"action"`
	Readiness           Readiness `json:"readiness"`
	SourceContainerID   string    `json:"sourceContainerId,omitempty"`
	SourceContainerName string    `json:"sourceContainerName,omitempty"`
}

type DokployExternalRequirement struct {
	Kind      string    `json:"kind"`
	Evidence  []string  `json:"evidence,omitempty"`
	Linkable  bool      `json:"linkable"`
	Action    string    `json:"action"`
	Readiness Readiness `json:"readiness"`
}

type DokployLinkedResource struct {
	Kind                 string    `json:"kind"`
	CandidateApp         string    `json:"candidateApp"`
	CandidateAppID       string    `json:"candidateAppId,omitempty"`
	Confidence           string    `json:"confidence"`
	Source               string    `json:"source"`
	RequiresConfirmation bool      `json:"requiresConfirmation"`
	Action               string    `json:"action"`
	Readiness            Readiness `json:"readiness"`
}

func dokployResources(plan AppPlan) *DokployResources {
	name := targetSafeName(plan.Name, plan.Directory)
	resources := &DokployResources{
		Project: dokployProject(plan),
		ComposeApp: DokployComposeApp{
			Name:            name,
			DisplayName:     plan.Name,
			SourceDirectory: plan.Directory,
			ComposePath:     plan.Resources.App.ComposePath,
			Type:            plan.Resources.App.Type,
			Readiness:       plan.Resources.App.Readiness,
			ComposeMissing:  plan.Resources.App.ComposeMissing,
			MissingInputs:   plan.Resources.App.MissingInputs,
		},
	}
	if plan.Resources.SourceControl != nil {
		resources.SourceControl = &DokploySourceControl{
			Repository: plan.Resources.SourceControl.Repository,
			Branch:     plan.Resources.SourceControl.Branch,
			Provider:   plan.Resources.SourceControl.Provider,
			Auth:       plan.Resources.SourceControl.Auth,
			Action:     "connect_dokploy_source_after_cutover_if_needed",
			Readiness:  plan.Resources.SourceControl.Readiness,
		}
	}

	for _, domain := range plan.Resources.Domains {
		resources.Domains = append(resources.Domains, DokployDomain{
			Host:        domain.Host,
			ServiceName: domain.ServiceName,
			Port:        domain.Port,
			AttachTo:    name,
			Readiness:   domain.Readiness,
		})
	}
	for _, envFile := range plan.Resources.EnvFiles {
		resources.EnvFiles = append(resources.EnvFiles, DokployEnvFile{
			Path:          envFile.Path,
			Keys:          envFile.Keys,
			MissingValues: envFile.MissingValues,
			NeedsValues:   len(envFile.MissingValues) > 0,
		})
	}
	for _, volume := range plan.Resources.Volumes {
		resources.Volumes = append(resources.Volumes, DokployVolume{
			Name:                volume.Name,
			Service:             volume.Service,
			Source:              volume.Source,
			Target:              volume.Target,
			Type:                volume.Type,
			Action:              dokployVolumeAction(volume),
			Portability:         volume.Portability,
			Readiness:           volume.Readiness,
			SourceContainerID:   volume.SourceContainerID,
			SourceContainerName: volume.SourceContainerName,
		})
	}
	for _, store := range plan.Resources.DataStores {
		resources.DataStores = append(resources.DataStores, DokployDataStore{
			Kind:                store.Kind,
			Engine:              store.Engine,
			Service:             store.Service,
			Strategy:            store.Strategy,
			Fallback:            store.Fallback,
			Criticality:         store.Criticality,
			Action:              dokployDataStoreAction(store),
			Readiness:           store.Readiness,
			SourceContainerID:   store.SourceContainerID,
			SourceContainerName: store.SourceContainerName,
		})
	}
	for _, requirement := range plan.Resources.ExternalRequirements {
		resources.ExternalRequirements = append(resources.ExternalRequirements, DokployExternalRequirement{
			Kind:      requirement.Kind,
			Evidence:  requirement.Evidence,
			Linkable:  requirement.Linkable,
			Action:    dokployExternalRequirementAction(requirement),
			Readiness: requirement.Readiness,
		})
	}
	for _, link := range plan.Resources.LinkedResources {
		resources.LinkedResources = append(resources.LinkedResources, DokployLinkedResource{
			Kind:                 link.Kind,
			CandidateApp:         link.App,
			CandidateAppID:       link.AppID,
			Confidence:           link.Confidence,
			Source:               link.Source,
			RequiresConfirmation: link.RequiresConfirmation,
			Action:               "reuse_detected_support_resource",
			Readiness:            link.Readiness,
		})
	}

	return resources
}

func dokployProject(plan AppPlan) DokployProject {
	project := DokployProject{
		Name:        planutil.Fallback(plan.Name, plan.Directory),
		Environment: "production",
	}
	if plan.ProjectGroup != nil {
		project.Name = planutil.Fallback(plan.ProjectGroup.Name, project.Name)
		project.Environment = planutil.Fallback(plan.ProjectGroup.Environment, project.Environment)
		project.Source = plan.ProjectGroup.Source
	}
	project.Name = planutil.Fallback(project.Name, "app")
	return project
}

func targetSafeName(name, fallbackName string) string {
	if value := planutil.Slug(name); value != "" {
		return value
	}
	if value := planutil.Slug(fallbackName); value != "" {
		return value
	}
	return "app"
}

func dokployVolumeAction(volume VolumeResource) string {
	switch volume.Type {
	case "volume":
		return "create_volume_and_sync_state"
	case "bind":
		return "preserve_vps_file_mount"
	default:
		return "review_stateful_volume"
	}
}

func dokployDataStoreAction(store DataStoreResource) string {
	if store.Readiness == ReadinessBlocked {
		return "manual_data_store_review"
	}
	return "sync_data_store_with_planned_strategy"
}

func dokployExternalRequirementAction(requirement ExternalRequirementResource) string {
	if requirement.Linkable {
		return "keep_existing_dependency_settings"
	}
	return "keep_external_settings"
}
