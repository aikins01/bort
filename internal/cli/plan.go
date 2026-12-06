package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/aikins01/bort/internal/analyzer"
	"github.com/aikins01/bort/internal/manifest"
	"github.com/aikins01/bort/internal/planutil"
)

func runPlan(_ context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var manifestPath string
	var target string
	var appName string
	var role string

	fs.StringVar(&manifestPath, "manifest", "", "migration manifest path")
	fs.StringVar(&target, "target", "dokploy", "target platform")
	fs.StringVar(&appName, "app", "", "optional app name to plan")
	fs.StringVar(&role, "role", "", "optional migration role to plan: candidate, support, platform")

	if err := fs.Parse(args); err != nil {
		return err
	}

	if manifestPath == "" {
		return fmt.Errorf("--manifest is required")
	}

	file, err := os.Open(manifestPath)
	if err != nil {
		return err
	}
	defer file.Close()

	var m manifest.Manifest
	if err := json.NewDecoder(file).Decode(&m); err != nil {
		return err
	}

	return writePlanWithOptions(stdout, m, planOptions{Target: target, AppName: appName, Role: role})
}

func writePlan(w io.Writer, m manifest.Manifest, target string) error {
	return writePlanWithOptions(w, m, planOptions{Target: target})
}

type planOptions struct {
	Target  string
	AppName string
	Role    string
}

func writePlanWithOptions(w io.Writer, m manifest.Manifest, opts planOptions) error {
	if opts.Target == "" {
		opts.Target = "dokploy"
	}
	if opts.Target != "dokploy" && opts.Target != "coolify" {
		return fmt.Errorf("unsupported target %q; use dokploy or coolify", opts.Target)
	}
	if m.Source.Platform == "dokploy" && opts.Target != "coolify" {
		return fmt.Errorf("Dokploy source manifests require --target coolify")
	}
	apps := filteredPlanApps(m.Apps, opts)
	if len(apps) == 0 && (opts.AppName != "" || opts.Role != "") {
		return planFilterError(opts)
	}

	volumeCount := len(m.Volumes)
	networkCount := len(m.Networks)
	routeCount := 0
	for _, app := range apps {
		routeCount += len(app.Routes)
	}

	fmt.Fprintf(w, "Migration plan: %s -> %s\n", m.Source.Platform, opts.Target)
	if opts.Target == "coolify" {
		fmt.Fprintln(w, "Discovery preview: Coolify live imports require a reviewed stateless bundle and same-host maintenance. Export and prepare the bundle to inspect import blockers.")
	}
	fmt.Fprintf(w, "Host: %s\n", planutil.Fallback(m.Source.Hostname, "unknown"))
	fmt.Fprintf(w, "Apps: %d, routes: %d, volumes: %d, networks: %d\n", len(apps), routeCount, volumeCount, networkCount)
	if opts.AppName != "" || opts.Role != "" {
		fmt.Fprintf(w, "Filters: %s\n", describePlanFilters(opts))
	}
	fmt.Fprintln(w)

	for _, app := range apps {
		analysis := analyzer.AnalyzeAppInManifest(m, app)
		status := classifyApp(analysis)
		fmt.Fprintf(w, "[%s] %s\n", status, app.Name)
		fmt.Fprintf(w, "  platform: %s\n", planutil.Fallback(app.Platform, "docker"))
		if app.Runtime != "" {
			fmt.Fprintf(w, "  runtime: %s\n", app.Runtime)
		}
		if role := app.Metadata["migrationRole"]; role != "" {
			fmt.Fprintf(w, "  role: %s\n", role)
		}
		if project := app.Metadata["coolify.project"]; project != "" {
			fmt.Fprintf(w, "  project: %s\n", project)
		}
		if app.Platform == "dokploy" {
			fmt.Fprintf(w, "  source identity: %s\n", app.ID)
			fmt.Fprintf(w, "  deployment mode: %s\n", planutil.Fallback(app.Metadata["dokploy.composeType"], app.Runtime))
			if project := app.Metadata["dokploy.project"]; project != "" {
				fmt.Fprintf(w, "  project: %s\n", project)
			}
		}
		if app.BuildPack != "" {
			fmt.Fprintf(w, "  build pack: %s\n", app.BuildPack)
		}
		if app.Git != nil {
			fmt.Fprintf(w, "  source control: %s\n", describeSourceControl(app))
		}
		fmt.Fprintf(w, "  services: %d\n", len(app.Services))
		if len(app.Routes) > 0 {
			fmt.Fprintf(w, "  routes: %s\n", strings.Join(routeHosts(app.Routes), ", "))
		} else {
			fmt.Fprintln(w, "  routes: none detected")
		}
		fmt.Fprintf(w, "  deploy: %s\n", describeDeploy(app))
		if len(analysis.Networks) > 0 {
			fmt.Fprintf(w, "  networks: %s\n", summarizeList(analysis.Networks, 4))
		}
		if len(analysis.InternalDependencies) > 0 {
			fmt.Fprintf(w, "  %s: %s\n", dependencyLabel(app), describeDependencies(analysis.InternalDependencies))
		}
		if len(analysis.DataStores) > 0 {
			fmt.Fprintf(w, "  data stores: %s\n", describeDataStores(analysis.DataStores))
		}
		if len(analysis.ExternalRequirements) > 0 {
			fmt.Fprintf(w, "  external requirements: %s\n", describeRequirements(analysis.ExternalRequirements))
		}
		if len(analysis.LinkedResources) > 0 {
			fmt.Fprintf(w, "  possible database/storage apps: %s\n", describeLinkedResources(analysis.LinkedResources))
		}
		fmt.Fprintf(w, "  state: %s\n", describeState(app, analysis))
		if len(analysis.RiskReasons) > 0 {
			fmt.Fprintf(w, "  risk reasons: %s\n", describeRiskReasons(analysis.RiskReasons))
		}
		fmt.Fprintln(w)
	}

	if len(m.Warnings) > 0 {
		fmt.Fprintln(w, "Warnings:")
		for _, warning := range m.Warnings {
			fmt.Fprintf(w, "  - %s: %s\n", warning.Code, warning.Message)
		}
	}

	return nil
}

func classifyApp(analysis analyzer.AppAnalysis) string {
	status := "green"
	for _, reason := range analysis.RiskReasons {
		switch reason.Severity {
		case analyzer.RiskError:
			return "red"
		case analyzer.RiskWarn:
			status = "yellow"
		}
	}
	return status
}

func describeDependencies(dependencies []analyzer.Dependency) string {
	items := make([]string, 0, len(dependencies))
	for _, dependency := range dependencies {
		item := dependency.Kind + "=" + dependency.Service
		if len(dependency.Volumes) > 0 {
			item += " volumes[" + summarizeList(dependency.Volumes, 2) + "]"
		}
		items = append(items, item)
	}
	return strings.Join(items, "; ")
}

func describeDataStores(stores []analyzer.DataStore) string {
	items := make([]string, 0, len(stores))
	for _, store := range stores {
		item := store.Label() + "=" + store.Service
		if len(store.Volumes) > 0 {
			item += " volumes[" + summarizeList(store.Volumes, 2) + "]"
		}
		item += " strategy=" + store.Strategy
		if store.Fallback != "" {
			item += " fallback=" + store.Fallback
		}
		item += " criticality=" + store.Criticality
		items = append(items, item)
	}
	return strings.Join(items, "; ")
}

func dependencyLabel(app manifest.App) string {
	if app.Metadata["migrationRole"] == "support" || app.Runtime == "database" {
		return "detected services"
	}
	return "internal dependencies"
}

func describeRequirements(requirements []analyzer.Requirement) string {
	items := make([]string, 0, len(requirements))
	for _, requirement := range requirements {
		item := requirement.Kind
		if len(requirement.Evidence) > 0 {
			item += " via " + summarizeList(requirement.Evidence, 3)
		}
		items = append(items, item)
	}
	return strings.Join(items, "; ")
}

func describeLinkedResources(links []analyzer.ResourceLink) string {
	items := make([]string, 0, len(links))
	for _, link := range links {
		item := link.Kind + "=" + link.App
		confidence := strings.TrimSpace(link.Confidence)
		if confidence != "" && confidence != "likely" && confidence != "detected" {
			item += " (possible match)"
		}
		if len(link.DataStores) > 0 {
			item += " stores[" + summarizeList(dataStoreLabels(link.DataStores), 2) + "]"
		}
		if len(link.Reasons) > 0 {
			item += " reasons[" + summarizeList(link.Reasons, 2) + "]"
		}
		items = append(items, item)
	}
	return summarizeList(items, 4)
}

func dataStoreLabels(stores []analyzer.DataStore) []string {
	labels := make([]string, 0, len(stores))
	for _, store := range stores {
		labels = append(labels, store.Label())
	}
	return labels
}

func describeRiskReasons(reasons []analyzer.RiskReason) string {
	items := make([]string, 0, len(reasons))
	for _, reason := range reasons {
		items = append(items, string(reason.Severity)+" "+reason.Code+": "+reason.Message)
	}
	return strings.Join(items, "; ")
}

func summarizeList(values []string, limit int) string {
	if len(values) <= limit {
		return strings.Join(values, ", ")
	}
	visible := append([]string{}, values[:limit]...)
	visible = append(visible, fmt.Sprintf("+%d more", len(values)-limit))
	return strings.Join(visible, ", ")
}

func describeDeploy(app manifest.App) string {
	switch analyzer.DeployReadiness(app) {
	case analyzer.DeployReady:
		parts := []string{}
		if analyzer.HasRawCompose(app) {
			parts = append(parts, "raw compose captured")
		}
		if analyzer.HasServiceImage(app) {
			parts = append(parts, "image metadata captured")
		}
		return strings.Join(parts, "; ")
	case analyzer.DeploySourceOnly:
		return "source build metadata only; run server-local scan or repository export before migration"
	case analyzer.DeployResolvedOnly:
		return "resolved compose only; raw compose or server-local scan is required before migration"
	default:
		return "missing image or raw compose; server-local scan is required before migration"
	}
}

func describeSourceControl(app manifest.App) string {
	if app.Git == nil {
		return "none"
	}
	parts := []string{planutil.Fallback(planutil.RedactRepositoryCredentials(app.Git.Repository), "repository metadata detected")}
	if app.Git.Branch != "" {
		parts = append(parts, "branch="+app.Git.Branch)
	}
	if app.Git.Provider != "" {
		parts = append(parts, "provider="+app.Git.Provider)
	}
	switch {
	case app.Git.SourceID != "" && strings.Contains(strings.ToLower(app.Git.SourceType), "github"):
		parts = append(parts, "auth=Coolify GitHub App (connect in Dokploy if future Git deploys are needed)")
	case app.Git.SourceID != "":
		parts = append(parts, "auth=Coolify source connection (connect in Dokploy if future Git deploys are needed)")
	case app.Git.PrivateKeyID != "":
		parts = append(parts, "auth=Coolify deploy key (add a Dokploy key/source if future Git deploys are needed)")
	default:
		parts = append(parts, "auth=not copied")
	}
	return strings.Join(parts, "; ")
}

func describeState(app manifest.App, analysis analyzer.AppAnalysis) string {
	var volumeMounts int
	var bindMounts int
	parts := []string{}

	for _, volume := range analysis.StatefulVolumes {
		if volume.Origin == "storage" {
			continue
		}
		switch volume.Type {
		case "volume":
			volumeMounts++
		case "bind":
			bindMounts++
		}
	}
	if len(app.Storages) > 0 {
		parts = append(parts, fmt.Sprintf("%d Coolify storage record(s)", len(app.Storages)))
	}

	if volumeMounts > 0 {
		parts = append(parts, fmt.Sprintf("%d named volume mount(s)", volumeMounts))
	}
	if bindMounts > 0 {
		parts = append(parts, fmt.Sprintf("%d VPS file/folder mount(s)", bindMounts))
	}
	if analyzer.HasRedactedEnvironment(app) {
		parts = append(parts, "environment values redacted")
	}
	if len(parts) == 0 {
		return "stateless from discovered Docker metadata"
	}
	return strings.Join(parts, "; ")
}

func routeHosts(routes []manifest.Route) []string {
	seen := map[string]struct{}{}
	for _, route := range routes {
		if route.Host != "" {
			seen[route.Host] = struct{}{}
		}
	}

	hosts := make([]string, 0, len(seen))
	for host := range seen {
		hosts = append(hosts, host)
	}
	sort.Strings(hosts)
	return hosts
}

func filteredPlanApps(apps []manifest.App, opts planOptions) []manifest.App {
	filtered := []manifest.App{}
	for _, app := range apps {
		if opts.AppName != "" && !matchesPlanApp(app, opts.AppName) {
			continue
		}
		if opts.Role != "" && !strings.EqualFold(app.Metadata["migrationRole"], opts.Role) {
			continue
		}
		filtered = append(filtered, app)
	}
	return filtered
}

func matchesPlanApp(app manifest.App, name string) bool {
	return app.Name == name || app.ID == name || planutil.Slug(app.Name) == planutil.Slug(name) || app.Metadata["coolify.uuid"] == name
}

func planFilterError(opts planOptions) error {
	if opts.AppName != "" && opts.Role != "" {
		return fmt.Errorf("no apps matched --app %q and --role %q", opts.AppName, opts.Role)
	}
	if opts.AppName != "" {
		return fmt.Errorf("app %q not found in manifest", opts.AppName)
	}
	return fmt.Errorf("no apps with role %q found in manifest", opts.Role)
}

func describePlanFilters(opts planOptions) string {
	filters := []string{}
	if opts.AppName != "" {
		filters = append(filters, "app="+opts.AppName)
	}
	if opts.Role != "" {
		filters = append(filters, "role="+opts.Role)
	}
	return strings.Join(filters, ", ")
}
