package preparer

import (
	"fmt"
	"strings"

	"github.com/aikins01/bort/internal/analyzer"
	"github.com/aikins01/bort/internal/exporter"
)

const GateCoolifyLiveUnsupported = "target.coolify_live_unsupported"

// CoolifyResources describes an import preview, not an executable API request.
// Project names come from discovery; destination UUIDs must be selected separately.
type CoolifyResources struct {
	ServiceName   string        `json:"serviceName"`
	ComposePath   string        `json:"composePath"`
	Project       *ProjectGroup `json:"project,omitempty"`
	InstantDeploy bool          `json:"instantDeploy"`
}

func addCoolifyGates(plan *AppPlan, source exporter.AppSummary, topology analyzer.Topology) {
	plan.add(SeverityInfo, "target", "live stateless imports require an explicit Coolify project, environment, server, and destination; source names do not identify target resources")
	plan.add(SeverityInfo, "source", "before live apply, finish queued deployments and scheduled commands and scale the Dokploy controller to zero; Bort verifies the operator-established fence and records selected source pauses")
	if source.Platform != "dokploy" || source.SourceID == "" {
		plan.addGate(ReadinessBlocked, SeverityError, "source.dokploy_identity_required",
			"Coolify import planning requires a Dokploy source identity; rescan with --source dokploy and export a new bundle", "source", nil)
	}
	if source.SourceDeploymentMode != "docker-compose" {
		plan.addGate(ReadinessBlocked, SeverityError, "source.dokploy_mode_unsupported",
			fmt.Sprintf("only ordinary Dokploy Docker Compose imports are planned; source deployment mode is %q (Swarm and native resources are not supported)", source.SourceDeploymentMode), "source", nil)
	}
	if source.SourceServerID != "" {
		plan.addGate(ReadinessBlocked, SeverityError, "source.dokploy_remote_server",
			"this resource uses a Dokploy deployment server; same-host placement has not been verified", "source", nil)
	}
	if plan.Resources.App.ComposeSource != ComposeSourceRaw {
		plan.addGate(ReadinessBlocked, SeverityError, "source.dokploy_raw_compose_required",
			"the original Compose definition is required; container-generated Compose is not a complete import specification", "app", nil)
	}
	for _, risk := range topology.RiskReasons {
		if strings.HasPrefix(risk.Code, "dokploy.") {
			plan.addGate(ReadinessBlocked, SeverityError, risk.Code, risk.Message, "source", nil)
		}
	}
	if source.LabelRouted {
		plan.addGate(ReadinessBlocked, SeverityError, "route.coolify_label_routes_unsupported",
			"the original Compose routes this app with traefik labels, or Bort could not read it; a stateless Coolify import removes those labels, so move the routes to Dokploy domains and rescan", "route", nil)
	}
	for _, env := range plan.Resources.EnvFiles {
		if env.Path == ".env" {
			plan.addGate(ReadinessNeedsDecision, SeverityWarn, "env.dokploy_dotenv_review",
				"the original Dokploy dotenv is preserved privately; literal values, interpolation, and multiline semantics must be verified before a Coolify import", "env:.env", nil)
		}
	}
	for _, volume := range plan.Resources.Volumes {
		if volume.Type == "bind" && volume.ReadWrite {
			plan.addGate(ReadinessBlocked, SeverityError, "volume.coolify_writable_bind_unsupported",
				"writable bind mounts share source data and are not supported for reverse migration", "volume:"+volumeResourceLabel(volume), nil)
		}
	}
	if len(plan.Resources.Volumes) > 0 || len(plan.Resources.DataStores) > 0 {
		plan.addGate(ReadinessBlocked, SeverityError, GateCoolifyLiveUnsupported,
			"Coolify live imports support stateless applications only; stateful migration remains blocked", "target", nil)
		plan.addGate(ReadinessBlocked, SeverityError, "state.coolify_transfer_unimplemented",
			"state requirements are inventoried only; Coolify volume staging and database restore are not implemented", "state", nil)
	}
	plan.add(SeverityInfo, "deployment", "would create a Coolify custom Compose service with instant_deploy=false, pause the source, deploy and verify the target; planning makes no target API calls")
}

// addPartialRouteHandoffGates blocks route handoff in a run that leaves other
// routed Dokploy resources behind: the handoff stops this host's
// dokploy-traefik, so their domains would stop serving. Resources with Dokploy
// domains count, and so do Compose resources whose labels may route them. Native applications carry
// no domain inventory, so they always count; databases, apps without routes,
// and resources on remote Dokploy servers do not.
func addPartialRouteHandoffGates(result *Result, inventory []exporter.AppSummary) {
	selected := map[string]bool{}
	for _, app := range result.Apps {
		selected[app.Directory] = true
	}
	var left []string
	for _, app := range inventory {
		routed := len(app.Routes) > 0 || app.LabelRouted || app.SourceRuntime == "application"
		if !selected[app.Directory] && !strings.EqualFold(app.Role, "platform") && app.SourceServerID == "" && routed {
			left = append(left, app.Name)
		}
	}
	if len(left) == 0 {
		return
	}
	for i := range result.Apps {
		app := &result.Apps[i]
		if strings.EqualFold(app.Role, "platform") || len(app.Resources.Domains) == 0 {
			continue
		}
		app.addGate(ReadinessBlocked, SeverityError, "route.coolify_partial_handoff",
			fmt.Sprintf("moving routes to coolify-proxy stops dokploy-traefik for the whole host, which would cut off %s; migrate them in the same run, or remove or relocate the ones a stateless import cannot carry", strings.Join(left, ", ")), "route", nil)
		app.Readiness = ReadinessFromGates(app.Gates)
		app.Status = StatusFromReadiness(app.Readiness)
		result.Status = WorseStatus(result.Status, app.Status)
	}
}
