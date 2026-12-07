package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: unity-ci-ctl <serve|lfs-pull|install-license|build-webgl|build-desktop|pr-comment|cleanup-pr>")
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var err error
	sub := os.Args[1]
	switch sub {
	case "serve":
		if len(os.Args) != 2 {
			err = fmt.Errorf("usage: unity-ci-ctl serve")
		} else {
			err = cmdServe(ctx)
		}
	case "lfs-pull":
		if len(os.Args) != 2 {
			err = fmt.Errorf("usage: unity-ci-ctl lfs-pull")
		} else {
			err = cmdLFSPull(ctx)
		}
	case "install-license":
		if len(os.Args) != 2 {
			err = fmt.Errorf("usage: unity-ci-ctl install-license")
		} else {
			err = cmdInstallLicense()
		}
	case "build-webgl":
		if len(os.Args) != 2 {
			err = fmt.Errorf("usage: unity-ci-ctl build-webgl")
		} else {
			err = cmdBuildWebGL(ctx)
		}
	case "build-desktop":
		if len(os.Args) != 6 {
			err = fmt.Errorf("usage: unity-ci-ctl build-desktop <platform> <target> <out_name> <label>")
		} else {
			err = cmdBuildDesktop(ctx, os.Args[2], os.Args[3], os.Args[4], os.Args[5])
		}
	case "pr-comment":
		if len(os.Args) != 2 {
			err = fmt.Errorf("usage: unity-ci-ctl pr-comment")
		} else {
			err = cmdPRComment()
		}
	case "cleanup-pr":
		if len(os.Args) != 2 {
			err = fmt.Errorf("usage: unity-ci-ctl cleanup-pr")
		} else {
			err = cmdCleanupPR()
		}
	default:
		err = fmt.Errorf("unknown subcommand: %s", sub)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
