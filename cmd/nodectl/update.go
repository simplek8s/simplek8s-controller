package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"

	updatecore "github.com/simplek8s/simplek8s-controller/internal/updatecore"
)

// runUpdate implements `nodectl update [<ts>]`: check + download +
// verify + extract + stage + retention + bootloader re-point (iff
// --next-kernel). No arg stages newest. Exclusive lock.
func runUpdate(log *slog.Logger, args []string) int {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var url, keyring string
	var nextKernel bool
	var preserve, maxUsage int
	var dryRun bool
	fs.StringVar(&url, "url", defaultRepoURL, "release channel (dev|rolling|stable) or custom base URL")
	fs.StringVar(&keyring, "keyring", "", "custom keyring path (default: embedded; /dev/null skips GPG verification)")
	fs.BoolVar(&nextKernel, "next-kernel", true, "re-point the bootloader default at the staged version")
	fs.IntVar(&preserve, "preserve", 3, "staged versions to keep")
	fs.IntVar(&maxUsage, "max-percent-usage", 75, "boot partition usage cap percent")
	fs.BoolVar(&dryRun, "dry-run", false, "print the plan; touch nothing on the partition")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return exitOK
		}
		return exitMisuse
	}
	if fs.NArg() > 1 {
		subcommandUsage(fs, "Usage: nodectl update [flags] [<ts>] (flags before the ts)")
		return exitMisuse
	}
	var wantTS string
	if fs.NArg() == 1 {
		wantTS = fs.Arg(0)
	}
	if code := requireRoot(log); code != exitOK {
		return code
	}
	base := repoBase(url)
	ctx := context.Background()
	store := openStore(log)

	unlock, err := store.LockExcl()
	if err != nil {
		log.Error("boot partition session busy", "err", err)
		return exitOperational
	}
	defer unlock()
	mnt, cleanup, err := store.MountedBoot(ctx)
	if err != nil {
		log.Error("boot device discovery failed", "err", err)
		return exitOperational
	}
	defer cleanup()
	dir := store.KernelDir()

	kernels, err := updatecore.ListPartitionKernels(mnt, dir)
	if err != nil {
		log.Error("listing staged kernels failed", "err", err)
		return exitOperational
	}
	before, err := updatecore.ListPartitionVersions(mnt, dir)
	if err != nil {
		log.Error("listing staged versions failed", "err", err)
		return exitOperational
	}
	flavor, ok := detectFlavor(kernels)
	if !ok {
		log.Error("board flavor unresolvable (no staged flavor, no device-tree)")
		return exitMisuse
	}
	running := osRelease()

	sums, code := fetchIndex(ctx, log, base, keyring)
	if code != exitOK {
		return code
	}
	var rel updatecore.Release
	if wantTS != "" {
		var found bool
		rel, found = updatecore.LookupRelease(sums, wantTS, flavor)
		if !found {
			log.Error("ts not in verified index for flavor", "ts", wantTS, "flavor", flavor)
			return exitOperational
		}
	} else {
		var found bool
		rel, found = updatecore.FilterIndexByFlavor(sums, flavor)
		if !found {
			log.Error("no indexed release for flavor", "flavor", flavor)
			return exitOperational
		}
	}

	// Capacity pre-check before any download (D16): statfs must work
	// and the partition must not be completely full; exact fit is
	// enforced with purge-to-fit inside staging.
	if _, free, _, err := updatecore.PathInfo(mnt); err != nil {
		log.Error("boot partition stat failed", "err", err)
		return exitOperational
	} else if free == 0 {
		log.Error("boot partition full")
		return exitOperational
	}

	work, err := os.MkdirTemp("", "nodectl-stage-")
	if err != nil {
		log.Error("scratch dir failed", "err", err)
		return exitOperational
	}
	defer os.RemoveAll(work)

	req := updatecore.StageRequest{
		Version:         rel.TS,
		Arch:            flavor,
		Checksum:        rel.Checksum,
		ArtifactFile:    rel.Artifact,
		RepoBase:        base,
		Preserve:        preserve,
		MaxPercentUsage: maxUsage,
		Running:         running,
		Bootloader:      updatecore.BootloaderAuto,
		NoRepoint:       !nextKernel,
		DryRun:          dryRun,
	}
	if err := updatecore.StagePartition(ctx, httpClient(), log, req, mnt, dir, work); err != nil {
		log.Error("staging failed", "err", err)
		return exitOperational
	}
	if dryRun {
		fmt.Printf("dry-run %s (no writes)\n", rel.TS)
		return exitOK
	}
	after, err := updatecore.ListPartitionVersions(mnt, dir)
	if err != nil {
		log.Error("listing staged versions failed", "err", err)
		return exitOperational
	}
	deleted, _ := versionsBeforeAfter(before, after)
	def := updatecore.GetBootloaderDefault(updatecore.BootloaderAuto, mnt)
	fmt.Printf("staged %s\ndefault: %s\npurged: %v\n", rel.TS, defDisplay(def), deleted)
	return exitOK
}
