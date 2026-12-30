package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/bartlettc22/gopher-cni/internal/cni"
	"github.com/bartlettc22/gopher-cni/internal/udslog"
	"github.com/containernetworking/cni/pkg/skel"
)

// operation carries out a CNI command. It returns the outcome, one of the udslog
// constants, and log attributes that describe what it did.
type operation func(conf *cni.PluginConfig, args *skel.CmdArgs, log *slog.Logger) (string, []any, error)

// run parses the config, carries out a CNI command, and reports its outcome. It logs one
// line: an error if the command failed, or a line at successLevel otherwise.
func run(command string, args *skel.CmdArgs, successLevel slog.Level, op operation) error {
	start := time.Now()
	report := udslog.Operation{Command: command, Outcome: udslog.OutcomeFailed}
	log, finish := newLogger(args, command)
	defer func() { finish(report) }()

	outcome, attrs, err := func() (string, []any, error) {
		conf, err := LoadNetConf(args.StdinData)
		if err != nil {
			return "", nil, fmt.Errorf("unable to parse CNI %s configuration %s: %w", command, string(args.StdinData), err)
		}
		log.Debug("processing CNI "+command+" request", "netConf", conf, "args", args.Args, "path", args.Path)
		return op(conf, args, log)
	}()

	duration := time.Since(start)
	report.DurationSeconds = duration.Seconds()
	log = log.With("duration", duration.Round(time.Millisecond).String())
	if err != nil {
		log.Error("CNI "+command+" failed", "error", err)
		return err
	}
	report.Outcome = outcome
	if outcome != udslog.OutcomeSucceeded {
		log = log.With("outcome", outcome)
	}
	log.Log(context.Background(), successLevel, "CNI "+command+" succeeded", attrs...)
	return nil
}

// noop is the operation for commands that have nothing to do. The WireGuard interface is
// removed along with the pod's network namespace.
func noop(*cni.PluginConfig, *skel.CmdArgs, *slog.Logger) (string, []any, error) {
	return udslog.OutcomeSucceeded, nil, nil
}
