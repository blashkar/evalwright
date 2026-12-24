package main

import (
	"runtime/debug"

	"github.com/spf13/cobra"
)

// version is overridden at release time with -ldflags "-X main.version=...".
var version = "dev"

func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:     "evalwright",
		Short:   "Regression tests for LLM prompts and local models",
		Version: versionOf(version, debug.ReadBuildInfo),
		// We print errors ourselves in main, and a usage dump is noise when a test fails.
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(newRunCmd(), newInitCmd(), newModelsCmd())
	return root
}

// versionOf returns the version to show: the one set with -ldflags, or
// else the module version Go recorded in the binary, so that a binary
// built with `go install …@v0.1.0` says v0.1.0 instead of dev. A build
// from a local copy with nothing to go by records "(devel)", which isn't
// a version.
func versionOf(set string, buildInfo func() (*debug.BuildInfo, bool)) string {
	if set != "dev" {
		return set
	}
	if info, ok := buildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return set
}
