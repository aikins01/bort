package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/aikins01/bort/internal/preparer"
	"github.com/aikins01/bort/internal/target/coolify"
	"github.com/aikins01/bort/internal/target/dokploy"
)

func applyCoolifyMigrationLocked(ctx context.Context, run loadedMigrationRun, stderr io.Writer, onProgress func(dokploy.StepProgress)) error {
	if err := validateLiveApplyReady(run); err != nil {
		return err
	}
	if run.Applied.SucceededAt != nil {
		fmt.Fprintf(stderr, "Live apply already completed; accept with `%s` or restore the source with `%s`.\n", runScopedCommand(run, "commit --apply"), runScopedCommand(run, "rollback --live"))
		return markRunLiveAppliedLocked(run.Run)
	}
	var err error
	run, err = ensureSelfContainedLiveRunLocked(run)
	if err != nil {
		return err
	}
	lock, err := acquireApplyLock(filepath.Join(run.Run.RunDir, "apply.lock"))
	if err != nil {
		return err
	}
	defer lock.Release()
	hostLock, err := acquireDokployLiveOperationLock()
	if err != nil {
		return err
	}
	defer hostLock.Release()
	if err := verifyLocalSourceRun(ctx, run); err != nil {
		return err
	}
	fence, err := coolify.NewSourceFencer()
	if err != nil {
		return err
	}
	if err := fence.RequirePausedController(ctx); err != nil {
		return err
	}
	plan := livePlanForApplied(run, run.Applied)
	plan.RunName, plan.RunDir = run.Run.Name, run.Run.RunDir
	plan.ApprovedPrepareDecisions = approvedPrepareDecisions(run)
	plan.BundleFiles, err = captureReviewedMigrationBundle(run)
	if err != nil {
		return err
	}
	plan.RunID, err = dokployTrafficRunID(run.Run)
	if err != nil {
		return err
	}
	rendered := map[string][]byte{}
	apps := map[string]preparer.AppPlan{}
	for _, app := range run.Prepare.Apps {
		if strings.EqualFold(app.Role, "platform") {
			continue
		}
		data, err := coolify.RenderCompose(ctx, plan, app)
		if err != nil {
			return err
		}
		if _, err := fence.VerifyEnvironment(ctx, app, data, "", false); err != nil {
			return err
		}
		rendered[app.Name], apps[app.Name] = data, app
	}
	client, err := coolify.NewClientFromEnv()
	if err != nil {
		return err
	}
	destination, err := coolify.DestinationFromEnv()
	if err != nil {
		return err
	}
	if err := client.VerifyDestination(ctx, destination); err != nil {
		return err
	}
	path, err := safeRunArtifactPath(run.Run.RunDir, run.Run.Artifacts.Applied)
	if err != nil {
		return err
	}
	ledger, err := newAppliedLedger(path, run.Run)
	if err != nil {
		return err
	}
	if err := ledger.BindTargetOrigin(client.BaseURL); err != nil {
		return err
	}
	if err := ledger.BindCoolifyDestination(destination); err != nil {
		return err
	}
	applied := ledger.Snapshot()
	if err := validateApplyResumeAuthority(applied); err != nil {
		return err
	}
	prefix := completedApplyPrefix(plan.Steps, applied)
	if err := validateDokployTrafficResume(run.Run, plan, applied, client.BaseURL, dokployCredentialID(client.Token), prefix); err != nil {
		return err
	}
	if err := claimDokployHostOwnership(run.Run, client.BaseURL, dokployCredentialID(client.Token)); err != nil {
		return err
	}
	identities := appliedTargetIdentities(applied)
	deployed := map[string]bool{}
	for _, recorded := range applied.Steps {
		if recorded.Kind == string(dokploy.StepPushImage) && appliedStepCompleted(recorded) {
			deployed[recorded.App] = true
		}
	}
	for name, identity := range identities {
		if err := client.VerifyService(ctx, identity.ComposeID, coolify.ServiceName(plan.RunID, name), destination); err != nil {
			return err
		}
	}
	for index, step := range plan.Steps {
		// A recorded deployment request may still be queued. Verify its runtime
		// instead of dispatching another deployment during resume.
		if (step.Kind == dokploy.StepCreateService && identities[step.App].ComposeID != "") || (step.Kind == dokploy.StepPushImage && deployed[step.App]) {
			continue
		}
		if err := fence.RequirePausedController(ctx); err != nil {
			return err
		}
		identity := identities[step.App]
		if step.Kind == dokploy.StepPauseSource {
			if err := client.VerifyService(ctx, identity.ComposeID, coolify.ServiceName(plan.RunID, step.App), destination); err != nil {
				return err
			}
		}
		progress := dokploy.StepProgress{Index: index, Total: len(plan.Steps), Step: step, Status: dokploy.StepStatusStarted}
		if err := ledger.Record(progress); err != nil {
			return err
		}
		if onProgress != nil {
			onProgress(progress)
		}
		switch step.Kind {
		case dokploy.StepCreateService:
			identity, err = client.CreateService(ctx, destination, coolify.ServiceName(plan.RunID, step.App), rendered[step.App], apps[step.App].Resources.Domains)
			if err == nil {
				identities[step.App] = identity
				progress.Target = &identity
			}
		case dokploy.StepPushImage:
			err = client.StartService(ctx, identity.ComposeID)
		case coolify.StepVerifyTarget:
			err = client.WaitHealthy(ctx, identity.ComposeID)
			if err == nil {
				var excluded []string
				excluded, err = fence.VerifyEnvironment(ctx, apps[step.App], rendered[step.App], identity.ComposeID, false)
				if err == nil {
					fmt.Fprintf(stderr, "Environment exclusions for %s: %s\n", step.App, environmentExclusions(excluded))
				}
			}
		case dokploy.StepStartCoolifyProxy:
			err = (&dokploy.Client{}).ReconcileSourceTrafficAuthority(ctx)
		case coolify.StepVerifyRoutes:
			err = client.VerifyRoutes(ctx, run.Prepare)
		default:
			err = coolify.LocalStep(ctx, plan, step)
		}
		progress.Status, progress.Err = dokploy.StepStatusOK, err
		if err != nil {
			progress.Status = dokploy.StepStatusError
			progress.MutationAmbiguous = coolify.MutationAmbiguous(err)
		}
		if recordErr := ledger.Record(progress); recordErr != nil {
			return recordErr
		}
		if onProgress != nil {
			onProgress(progress)
		}
		if err != nil {
			if errors.Is(err, coolify.ErrEnvironmentMismatch) && step.Kind == coolify.StepVerifyTarget {
				current, loadErr := loadMigrationRun(run.Run.RunDir)
				if loadErr != nil {
					return fmt.Errorf("%w; automatic rollback could not load saved state: %v", err, loadErr)
				}
				if rollbackErr := finishCoolifyMigrationWithHostLock(ctx, current, true, "", stderr); rollbackErr != nil {
					return fmt.Errorf("%w; automatic rollback incomplete: %v; finish it with `%s`", err, rollbackErr, runScopedCommand(run, "rollback --live"))
				}
				return fmt.Errorf("%w; automatic rollback restored the source", err)
			}
			if progress.MutationAmbiguous {
				return fmt.Errorf("Coolify %s failed: %w; preserve both sides and inspect `%s`; automatic resume and rollback are blocked until the unknown outcome is resolved manually", step.Kind, err, runScopedCommand(run, "status"))
			}
			return fmt.Errorf("Coolify %s failed: %w; progress is retained; inspect `%s` or use `%s` for stateless rollback", step.Kind, err, runScopedCommand(run, "status"), runScopedCommand(run, "rollback --live"))
		}
	}
	if err := markDokployTrafficTarget(run.Run, client.BaseURL); err != nil {
		return err
	}
	if err := ledger.MarkSucceeded(); err != nil {
		return err
	}
	fmt.Fprintf(stderr, "Coolify target verified; source remains paused. Accept with `%s` or return to the source with `%s`.\n", runScopedCommand(run, "commit --apply"), runScopedCommand(run, "rollback --live"))
	return markRunLiveAppliedLocked(run.Run)
}

func finishCoolifyMigrationLocked(ctx context.Context, run loadedMigrationRun, rollback bool, confirm string, stderr io.Writer) error {
	lock, err := acquireDokployLiveOperationLock()
	if err != nil {
		return err
	}
	defer lock.Release()
	return finishCoolifyMigrationWithHostLock(ctx, run, rollback, confirm, stderr)
}

func finishCoolifyMigrationWithHostLock(ctx context.Context, run loadedMigrationRun, rollback bool, confirm string, stderr io.Writer) error {
	if err := coolify.ValidateStateless(run.Prepare); err != nil {
		return err
	}
	if run.Run.PurgedAt != nil || run.Run.ResolvedAuthority != "" {
		return fmt.Errorf("run %s requires manual recovery", run.Run.Name)
	}
	if rollback && (run.Run.CommittedAt != nil || run.Run.CommitStartedAt != nil) {
		return fmt.Errorf("rollback refused: source retirement has started")
	}
	if !rollback && (run.Run.RolledBackAt != nil || run.Run.RollbackStartedAt != nil) {
		return fmt.Errorf("acceptance refused: rollback has started")
	}
	if confirm != "" && confirm != "rollback "+run.Run.Name {
		return fmt.Errorf("rollback confirmation must be exactly %q", "rollback "+run.Run.Name)
	}
	if run.Run.CommittedAt != nil {
		return releaseDokployTargetOwner(run.Run)
	}
	if run.Run.RolledBackAt != nil {
		return releaseDokployTrafficOwner(run.Run)
	}
	if err := validateApplyResumeAuthority(run.Applied); err != nil {
		return err
	}
	if !rollback {
		if err := requireLiveApplySucceeded(run); err != nil {
			return err
		}
	} else if !appliedHasHistory(run.Applied) {
		return fmt.Errorf("rollback refused: this run has not started live apply")
	}
	if err := verifyLocalSourceRun(ctx, run); err != nil {
		return err
	}
	client, err := coolify.NewClientFromEnv()
	if err != nil {
		return err
	}
	if run.Applied.TargetOrigin != client.BaseURL {
		return fmt.Errorf("BORT_COOLIFY_URL is %q, but this run applied to %q; set it and BORT_COOLIFY_TOKEN back to that instance before continuing", client.BaseURL, run.Applied.TargetOrigin)
	}
	if run.Applied.CoolifyDestination == nil {
		return fmt.Errorf("run %s has no recorded Coolify destination; it cannot be finished automatically", run.Run.Name)
	}
	plan := livePlanForApplied(run, run.Applied)
	plan.RunDir, plan.RunName = run.Run.RunDir, run.Run.Name
	plan.ApprovedPrepareDecisions = approvedPrepareDecisions(run)
	plan.RunID, err = dokployTrafficRunID(run.Run)
	if err != nil {
		return err
	}
	if err := validateDokployTrafficResume(run.Run, plan, run.Applied, client.BaseURL, dokployCredentialID(client.Token), completedApplyPrefix(plan.Steps, run.Applied)); err != nil {
		return err
	}
	fence, err := coolify.NewSourceFencer()
	if err != nil {
		return err
	}
	if err := fence.RequirePausedController(ctx); err != nil {
		return err
	}
	for name, identity := range appliedTargetIdentities(run.Applied) {
		if err := client.VerifyService(ctx, identity.ComposeID, coolify.ServiceName(plan.RunID, name), *run.Applied.CoolifyDestination); err != nil {
			return err
		}
		if !rollback {
			if err := client.WaitHealthy(ctx, identity.ComposeID); err != nil {
				return err
			}
		}
	}
	if rollback {
		targets := appliedTargetIdentities(run.Applied)
		undo := coolifyRollbackUndo{migration: run.Run, plan: plan, client: client, targets: deployedCoolifyTargets(run.Applied, targets), retry: runScopedCommand(run, "rollback --live")}
		if planChangesDokployTraffic(plan) {
			// Until apply has attempted to stop dokploy-traefik, the routes never
			// moved, whatever else runs on the host.
			if coolifyHandoffAttempted(run.Applied) {
				if undo.coolifyServing, err = (&dokploy.Client{}).CoolifyProxyServing(ctx); err != nil {
					return fmt.Errorf("rollback refused before stopping anything: %w", err)
				}
			}
		} else {
			undo.coolifyServing = run.Applied.SucceededAt != nil
		}
		if err := markRunRollbackStartedLocked(run.Run); err != nil {
			return err
		}
		// The target stops first because source and target may publish the same
		// host ports.
		for name, identity := range targets {
			// A stop that timed out may still be queued in Coolify, so restarting
			// the target now could be undone by it later.
			if err := client.StopService(ctx, identity.ComposeID); err != nil {
				return fmt.Errorf("stop Coolify target %s: %w; its stop may still be queued in Coolify, so inspect both sides with `%s` before rerunning `%s`", name, err, runScopedCommand(run, "status"), undo.retry)
			}
		}
		for _, app := range run.Prepare.Apps {
			if strings.EqualFold(app.Role, "platform") {
				continue
			}
			undo.resumed = append(undo.resumed, app.Name)
			err := coolify.LocalStep(ctx, plan, dokploy.Step{Kind: dokploy.StepResumeSource, App: app.Name, Ref: app.Name})
			if err == nil {
				err = coolify.LocalStep(ctx, plan, dokploy.Step{Kind: dokploy.StepVerifySourceHealth, App: app.Name, Ref: app.Name})
			}
			if err != nil {
				return undo.run(ctx, fmt.Errorf("source %s did not resume: %w", app.Name, err))
			}
		}
		if planChangesDokployTraffic(plan) && coolifyHandoffAttempted(run.Applied) {
			if err := (&dokploy.Client{}).ReconcileTargetTrafficAuthority(ctx); err != nil {
				undo.proxySwapped = undo.coolifyServing
				return undo.run(ctx, fmt.Errorf("return routes to dokploy-traefik: %w", err))
			}
			// The sources are healthy behind dokploy-traefik at this point, so a
			// failed probe leaves them serving and a rerun repeats it.
			if err := client.VerifyRoutes(ctx, run.Prepare); err != nil {
				return err
			}
		}
		if err := markDokployTrafficSource(run.Run); err != nil {
			return err
		}
		if err := markRunRolledBackLocked(run.Run); err != nil {
			return err
		}
		if err := releaseDokployTrafficOwner(run.Run); err != nil {
			return err
		}
		fmt.Fprintln(stderr, "Stateless rollback complete: selected source containers and Dokploy traffic restored; Coolify target stopped.")
		return nil
	}
	if planChangesDokployTraffic(plan) {
		if err := (&dokploy.Client{}).VerifySourceTrafficAuthority(ctx); err != nil {
			return err
		}
	}
	if err := client.VerifyRoutes(ctx, run.Prepare); err != nil {
		return err
	}
	if err := markRunCommitStartedLocked(run.Run); err != nil {
		return err
	}
	for _, app := range run.Prepare.Apps {
		if strings.EqualFold(app.Role, "platform") {
			continue
		}
		if err := coolify.LocalStep(ctx, plan, dokploy.Step{Kind: dokploy.StepStopSourceApp, App: app.Name, Ref: app.Name}); err != nil {
			return err
		}
	}
	if err := markRunCommittedLocked(run.Run); err != nil {
		return err
	}
	if err := releaseDokployTargetOwner(run.Run); err != nil {
		return err
	}
	fmt.Fprintln(stderr, "Coolify target accepted; source containers remain stopped with restart=no. Keep Dokploy stopped until migrated definitions are removed before re-enabling its control plane.")
	return nil
}

// coolifyRollbackUndo handles a rollback that cannot finish. When Coolify
// served the app as rollback started, it returns to that state: it pauses the
// sources this attempt resumed, so they release host ports, gives the routes
// back to coolify-proxy if they moved, restarts the deployed targets and
// clears the rollback marker so the run can be accepted again. Otherwise the
// source side still holds the routes, so it leaves the resumed sources
// running and the targets stopped for a rerun of rollback to finish.
type coolifyRollbackUndo struct {
	migration      migrationRun
	plan           dokploy.Plan
	client         *coolify.Client
	targets        map[string]dokploy.TargetIdentity
	resumed        []string
	coolifyServing bool
	proxySwapped   bool
	retry          string
}

func (u coolifyRollbackUndo) run(ctx context.Context, cause error) error {
	if !u.coolifyServing {
		return fmt.Errorf("%w; Coolify was not serving this run's traffic when rollback started, so sources resumed before the failure keep running and the Coolify targets stay stopped; fix the cause, then rerun `%s`", cause, u.retry)
	}
	for _, app := range u.resumed {
		if err := coolify.LocalStep(ctx, u.plan, dokploy.Step{Kind: dokploy.StepPauseSource, App: app, Ref: app}); err != nil {
			return fmt.Errorf("%w; pausing source %s again also failed: %v; neither side may be serving, so restore traffic manually", cause, app, err)
		}
	}
	if u.proxySwapped {
		if err := (&dokploy.Client{}).ReconcileSourceTrafficAuthority(ctx); err != nil {
			return fmt.Errorf("%w; returning routes to coolify-proxy also failed: %v; neither side may be serving, so restore traffic manually", cause, err)
		}
	}
	for name, identity := range u.targets {
		if err := u.client.StartService(ctx, identity.ComposeID); err != nil {
			return fmt.Errorf("%w; restarting Coolify target %s also failed: %v; neither side may be serving, so restore traffic manually", cause, name, err)
		}
		if err := u.client.WaitHealthy(ctx, identity.ComposeID); err != nil {
			return fmt.Errorf("%w; Coolify target %s was restarted but is not healthy: %v; restore traffic manually", cause, name, err)
		}
	}
	if err := clearRunRollbackStartedLocked(u.migration); err != nil {
		return fmt.Errorf("%w; the app serves from Coolify again, but clearing the rollback marker failed: %v", cause, err)
	}
	return fmt.Errorf("%w; the source was paused again and the Coolify target restarted, so the app still serves from Coolify; fix the cause, then rerun `%s`", cause, u.retry)
}

func coolifyHandoffAttempted(applied runApplied) bool {
	for _, step := range applied.Steps {
		if step.Kind == string(dokploy.StepStopDokployProxy) {
			return true
		}
	}
	return false
}

// deployedCoolifyTargets keeps the targets whose deployment completed; a
// target that was created but never deployed must not start for the first
// time during a rollback.
func deployedCoolifyTargets(applied runApplied, targets map[string]dokploy.TargetIdentity) map[string]dokploy.TargetIdentity {
	deployed := map[string]dokploy.TargetIdentity{}
	for _, step := range applied.Steps {
		if step.Kind == string(dokploy.StepPushImage) && appliedStepCompleted(step) {
			if identity, found := targets[step.App]; found {
				deployed[step.App] = identity
			}
		}
	}
	return deployed
}

func nextCoolifyStep(run loadedMigrationRun) runNextStep {
	if run.Run.CommittedAt != nil {
		return runNextStep{Action: "remove the migrated definitions from Dokploy before scaling its controller back up", Reason: "Coolify is accepted and source containers are stopped with restart=no"}
	}
	if run.Run.RolledBackAt != nil {
		return runNextStep{Action: "scale the Dokploy controller back up, and start a fresh run to migrate again", Reason: "rollback restored the source; the stopped Coolify service remains"}
	}
	if run.Run.RollbackStartedAt != nil {
		return runNextStep{Action: "run `" + runScopedCommand(run, "rollback --live") + "` to finish rollback", Reason: "rollback is incomplete"}
	}
	if run.Run.CommitStartedAt != nil {
		return runNextStep{Action: "run `" + runScopedCommand(run, "commit --apply") + "` to finish acceptance", Reason: "source retirement has started; rollback is no longer available"}
	}
	if err := validateApplyResumeAuthority(run.Applied); err != nil {
		return runNextStep{Action: "preserve both sides and inspect the unknown target operation manually before further live work", Reason: err.Error()}
	}
	if run.Run.LiveAppliedAt != nil {
		return runNextStep{Action: "run `" + runScopedCommand(run, "commit --apply") + "` to accept or `" + runScopedCommand(run, "rollback --live") + "` to restore the source", Reason: "Coolify target has been live-applied"}
	}
	if err := validateLiveApplyReady(run); err != nil {
		return runNextStep{Action: "resolve the Coolify import blockers before further live work", Reason: err.Error()}
	}
	if next, blocked := sourceAttestationBlockerWithProbe(context.Background(), run, false); blocked {
		return next
	}
	return runNextStep{Action: "select the Coolify destination, stop Dokploy deployments and scale its controller to zero, then run `" + liveApplyCommand(run) + "`", Reason: "stateless import is ready for live preflight"}
}

func environmentExclusions(excluded []string) string {
	if len(excluded) == 0 {
		return "none"
	}
	return strings.Join(excluded, ", ")
}
