package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: unity-ci-ctl <serve|lfs-pull|install-license|build-webgl|build-desktop|pr-comment|cleanup-pr>")
		os.Exit(1)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = cmdServe()
	case "lfs-pull":
		err = cmdLFSPull()
	case "install-license":
		err = cmdInstallLicense()
	case "build-webgl":
		err = cmdBuildWebGL()
	case "build-desktop":
		if len(os.Args) < 6 {
			err = fmt.Errorf("usage: unity-ci-ctl build-desktop <platform> <target> <out_name> <label>")
		} else {
			err = cmdBuildDesktop(os.Args[2], os.Args[3], os.Args[4], os.Args[5])
		}
	case "pr-comment":
		err = cmdPRComment()
	case "cleanup-pr":
		err = cmdCleanupPR()
	default:
		err = fmt.Errorf("unknown subcommand: %s", os.Args[1])
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
