// Command stormo runs build and test jobs on the user's own machines: it is the
// client, the coordinator and the node agent.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lorexoff/stormo/internal/cli"
	"github.com/lorexoff/stormo/internal/model"
)

// version can be set when linking: -X main.version=...
var version string

func main() { os.Exit(run()) }

func run() int {
	home := os.Getenv("STORMO_HOME")
	if home == "" {
		user, err := os.UserHomeDir()
		if err != nil {
			fmt.Fprintln(os.Stderr, "stormo: set STORMO_HOME:", err)
			return model.ExitConfig
		}
		home = filepath.Join(user, ".stormo")
	}
	home, err := filepath.Abs(home)
	if err != nil {
		fmt.Fprintln(os.Stderr, "stormo:", err)
		return model.ExitConfig
	}
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, "stormo:", err)
		return model.ExitConfig
	}
	ctx, stop := cli.Signals(context.Background())
	defer stop()
	app := &cli.App{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr, Home: home, Cwd: cwd, Version: version,
		WaitLimit: os.Getenv("STORMO_WAIT_LIMIT")}
	return app.Run(ctx, os.Args[1:])
}
