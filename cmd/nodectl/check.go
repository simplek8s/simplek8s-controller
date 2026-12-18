package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"

	updatecore "github.com/simplek8s/simplek8s-controller/internal/updatecore"
)

// checkOptions holds parsed check CLI flags.
type checkOptions struct {
	url, keyring string
	verbose      bool
}

// runCheck implements `nodectl check`: fetch + verify the index,
// report newest indexed ts for the node's flavor vs running vs staged.
// Read-only (no mount writes); shared lock only.
func runCheck(log *slog.Logger, args []string) int {
	opts, code, ok := parseCheckArgs(log, args)
	if !ok {
		return code
	}
	if code := requireRoot(log); code != exitOK {
		return code
	}
	base := repoBase(opts.url)
	ctx := context.Background()
	store := openStore(log)

	unlock, err := store.LockShared()
	if err != nil {
		log.Error("boot partition session busy", "err", err)
		return exitOperational
	}
	mnt, cleanup, err := store.MountedBoot(ctx)
	if err != nil {
		unlock()
		log.Error("boot device discovery failed", "err", err)
		return exitOperational
	}
	kernels, err := updatecore.ListPartitionKernels(mnt, store.KernelDir())
	cleanup()
	unlock()
	if err != nil {
		log.Error("listing staged kernels failed", "err", err)
		return exitOperational
	}
	flavor, ok := detectFlavor(kernels)
	if !ok {
		log.Error("board flavor unresolvable (no staged flavor, no device-tree)")
		return exitMisuse
	}
	stagedNewest := newestStagedKernel(kernels)
	sums, code := fetchIndex(ctx, log, base, opts.keyring)
	if code != exitOK {
		return code
	}
	rel, ok := updatecore.FilterIndexByFlavor(sums, flavor)
	if !ok {
		log.Error("no indexed release for flavor", "flavor", flavor)
		return exitOperational
	}
	running := osRelease()
	fmt.Printf("flavor: %s\nrunning: %s\nstaged-newest: %s\nremote-newest: %s\nverdict: %s\n",
		flavor, running, stagedNewest, rel.TS, updatecore.CheckVerdict(rel.TS, running, stagedNewest))
	if opts.verbose {
		printCheckVerbose(flavor, base, rel.Artifact, sums, kernels)
	}
	return exitOK
}

func parseCheckArgs(log *slog.Logger, args []string) (checkOptions, int, bool) {
	var opts checkOptions
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&opts.url, "url", defaultRepoURL, "release channel (dev|rolling|stable) or custom base URL")
	fs.StringVar(&opts.keyring, "keyring", "", "custom keyring path (default: embedded; /dev/null skips GPG verification)")
	fs.BoolVar(&opts.verbose, "verbose", false, "list all remote ts of the flavor + all staged + keyring/URL")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return opts, exitOK, false
		}
		return opts, exitMisuse, false
	}
	if fs.NArg() != 0 {
		subcommandUsage(fs, "Usage: nodectl check [--url URL] [--keyring PATH] [--verbose]")
		return opts, exitMisuse, false
	}
	return opts, exitOK, true
}

func newestStagedKernel(kernels []string) string {
	stagedNewest := ""
	for _, k := range kernels {
		if ts, _, ok := updatecore.ParseStoredKernel(k); ok {
			if stagedNewest == "" || updatecore.NewerTS(ts, stagedNewest) {
				stagedNewest = ts
			}
		}
	}
	return stagedNewest
}

func printCheckVerbose(flavor, base, artifact string, sums map[string]string, kernels []string) {
	fmt.Printf("url: %s\nartifact: %s\n", base, artifact)
	fmt.Printf("remote-ts:\n")
	seen := map[string]bool{}
	for file := range sums {
		if ts, fa, ok := updatecore.ParseImgRelease(file); ok && fa == flavor && !seen[ts] {
			seen[ts] = true
			fmt.Printf("  %s\n", ts)
		}
	}
	fmt.Printf("staged:\n")
	for _, k := range kernels {
		fmt.Printf("  %s\n", k)
	}
}
