package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/bartlettc22/gopher-cni/internal/cni"
	"github.com/containernetworking/cni/pkg/skel"
)

// operation carries out a CNI command. It returns log attributes that describe what it did.
type operation func(conf *cni.PluginConfig, args *skel.CmdArgs, log *slog.Logger) ([]any, error)

// run parses the config, carries out a CNI command, and logs one line with its outcome:
// an error if it failed, or a line at successLevel otherwise.
func run(command string, args *skel.CmdArgs, successLevel slog.Level, op operation) error {
	start := time.Now()
	log, closeLog := newLogger(args, command)
	defer closeLog()

	attrs, err := func() ([]any, error) {
		conf, err := LoadNetConf(args.StdinData)
		if err != nil {
			return nil, fmt.Errorf("unable to parse CNI %s configuration %s: %w", command, string(args.StdinData), err)
		}
		log.Debug("processing CNI "+command+" request", "netConf", conf, "args", args.Args, "path", args.Path)
		return op(conf, args, log)
	}()

	log = log.With("duration", time.Since(start).Round(time.Millisecond).String())
	if err != nil {
		log.Error("CNI "+command+" failed", "error", err)
		return err
	}
	log.Log(context.Background(), successLevel, "CNI "+command+" succeeded", attrs...)
	return nil
}

// noop is the operation for commands that have nothing to do. The WireGuard interface is
// removed along with the pod's network namespace.
func noop(*cni.PluginConfig, *skel.CmdArgs, *slog.Logger) ([]any, error) {
	return nil, nil
}
