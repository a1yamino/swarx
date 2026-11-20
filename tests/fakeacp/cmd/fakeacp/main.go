// Command fakeacp runs a stdio-spawnable deterministic Fake ACP Server for
// end-to-end and cross-process session/load tests.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/a1yamino/open-swarm/tests/fakeacp"
)

func main() {
	var (
		configFile = flag.String("config", os.Getenv("FAKEACP_CONFIG_FILE"), "path to JSON fakeacp.Config")
		scenario   = flag.String("scenario", "", "override scenario")
		dialect    = flag.String("dialect", "", "override dialect (antigravity|codex|no_thinking)")
		stateFile  = flag.String("state-file", os.Getenv("FAKEACP_STATE_FILE"), "persistent JSON session state file")
		permCmd    = flag.String("permission-cmd", "", "override permission command")
		failRounds = flag.Int("fail-rounds", 0, "override fail rounds")
		quotaTurn  = flag.Int("quota-turn", 0, "override quota exhaustion turn")
	)
	flag.Parse()

	var cfg fakeacp.Config
	if rawJSON := os.Getenv("FAKEACP_CONFIG_JSON"); rawJSON != "" {
		if err := json.Unmarshal([]byte(rawJSON), &cfg); err != nil {
			fmt.Fprintf(os.Stderr, "fakeacp: invalid FAKEACP_CONFIG_JSON: %v\n", err)
			os.Exit(2)
		}
	}
	if *configFile != "" {
		data, err := os.ReadFile(*configFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "fakeacp: read config %s: %v\n", *configFile, err)
			os.Exit(2)
		}
		if err := json.Unmarshal(data, &cfg); err != nil {
			fmt.Fprintf(os.Stderr, "fakeacp: parse config %s: %v\n", *configFile, err)
			os.Exit(2)
		}
	}

	if *scenario != "" {
		cfg.Scenario = fakeacp.Scenario(*scenario)
	}
	if *dialect != "" {
		cfg.Dialect = fakeacp.Dialect(*dialect)
	}
	if *stateFile != "" {
		cfg.StateFile = *stateFile
	}
	if *permCmd != "" {
		cfg.PermissionCommand = *permCmd
	}
	if *failRounds > 0 {
		cfg.FailRounds = *failRounds
	}
	if *quotaTurn > 0 {
		cfg.QuotaTurn = *quotaTurn
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := fakeacp.ServeStdio(ctx, os.Stdin, os.Stdout, cfg); err != nil && ctx.Err() == nil {
		fmt.Fprintf(os.Stderr, "fakeacp: serve error: %v\n", err)
		os.Exit(1)
	}
}
