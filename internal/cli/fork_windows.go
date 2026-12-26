//go:build windows

package cli

import (
	"context"
	"errors"
	"io"
)

// Fork commands need docker pause, which Windows containers do not support.
var errForkUnix = errors.New("fork commands are Unix-only: Windows containers do not support docker pause")

func runFork(context.Context, []string, io.Writer, io.Writer) error     { return errForkUnix }
func runForks(context.Context, []string, io.Writer, io.Writer) error    { return errForkUnix }
func runDiscard(context.Context, []string, io.Writer, io.Writer) error  { return errForkUnix }
func runRebuild(context.Context, []string, io.Writer, io.Writer) error  { return errForkUnix }
func runCaptures(context.Context, []string, io.Writer, io.Writer) error { return errForkUnix }
func runForkWatchdog([]string, io.Writer) error                         { return errForkUnix }
