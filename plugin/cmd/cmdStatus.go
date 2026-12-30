package cmd

import (
	"log/slog"

	"github.com/containernetworking/cni/pkg/skel"
)

// Status logs successes at debug, because the container runtime calls it every few seconds.
func Status(args *skel.CmdArgs) error {
	return run("STATUS", args, slog.LevelDebug, noop)
}
