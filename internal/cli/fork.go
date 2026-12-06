//go:build !windows

package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/aikins01/bort/internal/fork"
)

// forkFlags are shared by every fork command: --json is an alias for
// --format json.
type forkFlags struct {
	format             string
	json               bool
	allowHostReachable bool
}

func (f *forkFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.format, "format", "text", "output format: text or json")
	fs.BoolVar(&f.json, "json", false, "alias for --format json")
	fs.BoolVar(&f.allowHostReachable, "allow-host-reachable", false, "allow Docker older than 28, which cannot keep a fork off host-published ports")
}

func (f *forkFlags) jsonOutput() bool { return f.json || f.format == "json" }

// parseInterleaved lets positional arguments come before or after flags, as
// in `bort fork . --name try`.
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return positional, nil
		}
		positional = append(positional, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func openForkEngine(ctx context.Context, flags forkFlags, stderr io.Writer) (*fork.Engine, error) {
	progress := fork.TextProgress(stderr)
	if flags.jsonOutput() {
		progress = fork.JSONProgress(stderr)
	}
	return fork.Open(ctx, fork.Options{
		LiveLockPath:       defaultForkLiveLockPath(),
		AllowHostReachable: flags.allowHostReachable,
		Progress:           progress,
		WatchdogCommand:    forkWatchdogCommand,
	})
}

func defaultForkLiveLockPath() string {
	path, err := dokployLiveOperationLockPath()
	if err != nil {
		return ""
	}
	return path
}

// finishFork writes the final document. With --json, a failure is also a
// JSON document on stdout, and the error returned carries only the exit
// code.
func finishFork(stdout io.Writer, flags forkFlags, result any, err error, text func(io.Writer)) error {
	if err != nil {
		if !flags.jsonOutput() {
			return withForkExitCode(err, err)
		}
		var forkErr *fork.Error
		if !errors.As(err, &forkErr) {
			forkErr = &fork.Error{Code: "error", Message: err.Error()}
		}
		data, _ := fork.Marshal(map[string]any{"error": forkErr})
		fmt.Fprintln(stdout, string(data))
		return withForkExitCode(silentError{err}, err)
	}
	if flags.jsonOutput() {
		data, marshalErr := fork.Marshal(result)
		if marshalErr != nil {
			return marshalErr
		}
		fmt.Fprintln(stdout, string(data))
		return nil
	}
	text(stdout)
	return nil
}

func withForkExitCode(err, cause error) error {
	var forkErr *fork.Error
	if errors.As(cause, &forkErr) && forkErr.ExitCode != 0 {
		return exitCodeError{err: err, code: forkErr.ExitCode}
	}
	return err
}

func runFork(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("fork", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: bort fork [path] --name <name> [--state auto|live|empty|capture:<id>] [--json]")
		fmt.Fprintln(stderr, "Fork the compose project for path (default .) into an isolated copy. In a git repository the fork gets its own worktree.")
		fs.PrintDefaults()
	}
	var flags forkFlags
	flags.register(fs)
	var opts fork.ForkOptions
	fs.StringVar(&opts.Name, "name", "", "fork name: lowercase letters, digits and dashes (required)")
	fs.StringVar(&opts.State, "state", fork.StateAuto, "where state comes from: auto, live, empty or capture:<id>")
	fs.StringVar(&opts.Project, "project", "", "compose project to fork when several run from path")
	fs.DurationVar(&opts.MaxCaptureAge, "max-capture-age", -1, "reuse a ready capture this young (default 10m for workspaces, 0 for stacks)")
	fs.DurationVar(&opts.MaxFreeze, "max-freeze", 10*time.Second, "longest time writers may stay paused")
	fs.DurationVar(&opts.WaitTimeout, "wait-timeout", 15*time.Minute, "how long to wait for another capture of the same project")
	fs.BoolVar(&opts.AcceptExternalWriters, "accept-external-writers", false, "copy volumes that containers outside the project also mount")
	positional, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if err := checkOutputFormat("fork", flags.format); err != nil {
		return err
	}
	if len(positional) > 1 {
		return fmt.Errorf("bort fork takes one path, got %d", len(positional))
	}
	opts.Path = "."
	if len(positional) == 1 {
		opts.Path = positional[0]
	}
	if opts.Name == "" {
		fs.Usage()
		return errors.New("bort fork needs --name")
	}
	engine, err := openForkEngine(ctx, flags, stderr)
	if err != nil {
		return finishFork(stdout, flags, nil, err, nil)
	}
	view, err := engine.Fork(ctx, opts)
	return finishFork(stdout, flags, view, err, func(w io.Writer) { writeForkView(w, view) })
}

func writeForkView(w io.Writer, view fork.View) {
	st := newStyler(w)
	fmt.Fprintf(w, "%s %s %s (%s)\n", st.glyph("✓", sevGood), st.emph(view.Name), view.Status, view.Kind)
	switch view.State.Source {
	case "capture":
		fmt.Fprintf(w, "  state: capture %s, aligned, %ds old\n", view.State.CaptureID, view.State.AgeSeconds)
	default:
		fmt.Fprintf(w, "  state: %s (%s)\n", view.State.Source, view.State.Reason)
	}
	if ws := view.Workspace; ws != nil {
		fmt.Fprintf(w, "  worktree: %s on %s\n", ws.Path, ws.Branch)
	}
	for _, service := range view.Services {
		switch {
		case service.URL != "":
			fmt.Fprintf(w, "  %s: %s\n", service.Name, service.URL)
		case service.Connect.Port > 0:
			fmt.Fprintf(w, "  %s: %s:%d user=%s database=%s\n", service.Name, service.Connect.Host, service.Connect.Port, service.Connect.User, service.Connect.Database)
		}
	}
	for _, warning := range view.Warnings {
		fmt.Fprintf(w, "  %s %s\n", st.glyph("!", sevWarn), warning)
	}
}

func runForks(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("forks", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var flags forkFlags
	flags.register(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := checkOutputFormat("forks", flags.format); err != nil {
		return err
	}
	engine, err := openForkEngine(ctx, flags, stderr)
	if err != nil {
		return finishFork(stdout, flags, nil, err, nil)
	}
	views, err := engine.List(ctx)
	return finishFork(stdout, flags, views, err, func(w io.Writer) {
		if len(views) == 0 {
			fmt.Fprintln(w, "no forks")
			return
		}
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tKIND\tSTATUS\tSTATE\tSERVICES")
		for _, view := range views {
			state := view.State.Source
			if view.State.CaptureID != "" {
				state += " " + view.State.CaptureID
			}
			var services []string
			for _, service := range view.Services {
				if service.URL != "" {
					services = append(services, service.URL)
				} else if service.Connect.Port > 0 {
					services = append(services, fmt.Sprintf("%s=127.0.0.1:%d", service.Name, service.Connect.Port))
				}
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", view.Name, view.Kind, view.Status, state, strings.Join(services, " "))
		}
		tw.Flush()
	})
}

func runDiscard(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("discard", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var flags forkFlags
	flags.register(fs)
	force := fs.Bool("force-worktree", false, "delete the worktree and branch even if they hold uncommitted or unpushed work")
	positional, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if err := checkOutputFormat("discard", flags.format); err != nil {
		return err
	}
	if len(positional) != 1 {
		return errors.New("usage: bort discard <name> [--force-worktree] [--json]")
	}
	engine, err := openForkEngine(ctx, flags, stderr)
	if err != nil {
		return finishFork(stdout, flags, nil, err, nil)
	}
	result, err := engine.Discard(ctx, positional[0], *force)
	return finishFork(stdout, flags, result, err, func(w io.Writer) {
		st := newStyler(w)
		fmt.Fprintf(w, "%s removed the stack of %s\n", st.glyph("✓", sevGood), st.emph(result.Name))
		if result.WorktreeKept {
			fmt.Fprintf(w, "  %s kept worktree %s and branch %s: %s (pass --force-worktree to delete them)\n", st.glyph("!", sevWarn), result.Worktree, result.Branch, result.Reason)
		}
		if result.CaptureRemoved != "" {
			fmt.Fprintf(w, "  removed capture %s, which no fork uses any more\n", result.CaptureRemoved)
		}
	})
}

func runCaptures(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("captures", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var flags forkFlags
	flags.register(fs)
	positional, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if err := checkOutputFormat("captures", flags.format); err != nil {
		return err
	}
	prune := len(positional) == 1 && positional[0] == "prune"
	if len(positional) > 1 || len(positional) == 1 && !prune {
		return errors.New("usage: bort captures [prune] [--json]")
	}
	engine, err := openForkEngine(ctx, flags, stderr)
	if err != nil {
		return finishFork(stdout, flags, nil, err, nil)
	}
	if prune {
		removed, err := engine.Prune(ctx)
		if removed == nil {
			removed = []string{}
		}
		return finishFork(stdout, flags, map[string]any{"removed": removed}, err, func(w io.Writer) {
			fmt.Fprintf(w, "removed %d capture(s) no fork uses\n", len(removed))
		})
	}
	views, err := engine.Captures(ctx)
	return finishFork(stdout, flags, views, err, func(w io.Writer) {
		if len(views) == 0 {
			fmt.Fprintln(w, "no captures")
			return
		}
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tPROJECT\tSTATUS\tAGE\tFREEZE\tFORKS")
		for _, view := range views {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%dms\t%d\n", view.ID, view.SourceProject, view.Status, time.Duration(view.AgeSeconds)*time.Second, view.FreezeMs, view.Forks)
		}
		tw.Flush()
	})
}

func runForkWatchdog(args []string, stderr io.Writer) error {
	if len(args) != 1 {
		return errors.New("usage: bort " + forkWatchdogCommand + " <freeze-record>")
	}
	return fork.RunWatchdog(args[0], os.Stdin, stderr)
}
