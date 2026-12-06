package main

import (
	"context"
	"fmt"
	"os"

	"github.com/aikins01/bort/internal/cli"
)

func main() {
	if err := cli.Run(context.Background(), os.Args[1:], os.Stdout, os.Stderr); err != nil {
		code, report := cli.ExitCode(err)
		if report {
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(code)
	}
}
