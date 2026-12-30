package cmd

import (
	"log/slog"

	"github.com/containernetworking/cni/pkg/skel"
)

func Del(args *skel.CmdArgs) error {
	return run("DEL", args, slog.LevelInfo, noop)
}
