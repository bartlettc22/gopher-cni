package cmd

import (
	"log/slog"

	"github.com/containernetworking/cni/pkg/skel"
)

func Check(args *skel.CmdArgs) error {
	return run("CHECK", args, slog.LevelInfo, noop)
}
