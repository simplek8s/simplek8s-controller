package updatecore

// Staging orchestration (PLAN-M2 3.7). stagePartition runs on an
// already-mounted partition root (the physical mount/discovery lives in
// PhysicalStore), so the whole flow — idempotency, download + verify,
// zstd extract, capacity pre-check, copy, bootloader entry, purge — is
// pure filesystem work unit-testable in a temp dir.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// StageRequest carries everything needed to stage one release onto this
// node's boot partition.
type StageRequest struct {
	Version         string // release ts
	Arch            string // release arch (x86-64 / aarch64)
	Checksum        string // sha256 of the .zst artifact (verified index)
	ArtifactFile    string // artifact filename in the repo
	RepoBase        string // repo base URL
	Preserve        int    // updates.preserve
	MaxPercentUsage int    // updates.max-percent-usage
	Running         string // running ts (never deleted)
	Bootloader      BootloaderType
	// NoRepoint stages without re-pointing the bootloader default
	// (PLAN-M6 `update --next-kernel=false`). Default false keeps
	// the controller behavior (always re-point).
	NoRepoint bool
	// DryRun prints the plan (download to scratch for exact sizing)
	// and touches nothing on the partition.
	DryRun bool
	// Protect lists release ts that must survive every purge of this
	// session (capacity pre-check and retention), on top of the
	// running version, the staged version and the bootloader default.
	// The supersede path protects the goal it is replacing so a failed
	// goal RMW always has a re-point target (PLAN.md §3.4, decision 35).
	Protect []string
}

// storedKernelRe matches a decompressed kernel name on the partition:
// simplek8s.<ts>.<arch>.efi. The .efi file is the kernel+initrd image (it
// boots both BIOS and UEFI); .kernel was the pre-2024 legacy name and is no
// longer produced.
var storedKernelRe = regexp.MustCompile(`^simplek8s\.([0-9]+)\.([A-Za-z0-9_-]+)\.efi$`)

// versionFromStoredKernel parses a stored kernel basename into its ts.
func versionFromStoredKernel(filename string) (string, bool) {
	m := storedKernelRe.FindStringSubmatch(filename)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// kernelStoredName is the decompressed kernel filename on the partition
// (the .efi image: kernel + initrd).
func kernelStoredName(ts, arch string) string {
	return "simplek8s." + ts + "." + arch + ".efi"
}

// ownFlavorEntries drops kernels whose arch differs from the staging
// flavor (PLAN-M5 §3.4: purge never touches foreign-flavor files).
func ownFlavorEntries(entries []kernelEntry, flavor string) []kernelEntry {
	out := make([]kernelEntry, 0, len(entries))
	for _, e := range entries {
		if _, fa, ok := ParseStoredKernel(e.name); ok && fa == flavor {
			out = append(out, e)
		}
	}
	return out
}

// listPartitionVersions returns the release ts present under
// <partRoot>/<dir>, sorted ascending.
func listPartitionVersions(partRoot, dir string) ([]string, error) {
	entries, err := listKernels(partRoot, dir)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.ts)
	}
	sort.Slice(out, func(i, j int) bool { return NewerTS(out[j], out[i]) })
	return out, nil
}

// protectedSet is the set of ts that must never be purged: the running
// version, the version being staged (it becomes the new default), the
// current bootloader default, and every version the request explicitly
// protects (the goal a supersede is replacing, PLAN.md §3.4 decision 35).
func protectedSet(req StageRequest, partRoot string) map[string]bool {
	s := make(map[string]bool)
	if req.Running != "" {
		s[req.Running] = true
	}
	if req.Version != "" {
		s[req.Version] = true
	}
	for _, v := range req.Protect {
		if v != "" {
			s[v] = true
		}
	}
	if def := GetBootloaderDefault(req.Bootloader, partRoot); def != "" {
		if ts, ok := versionFromStoredKernel(filepath.Base(def)); ok {
			s[ts] = true
		}
	}
	return s
}

// stagePartition stages req onto the mounted partition at partRoot.
// workDir is a scratch dir (pod temp) for the download + extracted image.
// log reports the significant steps (download/verify, extract, write);
// pass discardLogger for pure unit tests.
func stagePartition(ctx context.Context, c *http.Client, log Logger, req StageRequest, partRoot, dir, workDir string) error {
	if c == nil {
		c = &http.Client{}
	}
	stored := kernelStoredName(req.Version, req.Arch)
	storedPath := filepath.Join(partRoot, dir, stored)
	if done, err := stageAlreadyDeployed(partRoot, storedPath, req); err != nil {
		return err
	} else if done {
		log.Debug("update: release already deployed, skipping payload sync", "version", req.Version, "stored", stored)
		if req.DryRun || req.NoRepoint {
			return nil
		}
		target := "/" + filepath.Join(dir, stored)
		if GetBootloaderDefault(req.Bootloader, partRoot) == target {
			return nil
		}
		return setStagedDefault(req, partRoot, dir, stored, log)
	}
	log.Debug("update: staging release", "version", req.Version, "stored", stored)

	img, cleanup, err := downloadAndExtractRelease(ctx, c, log, req, stored, workDir)
	if err != nil {
		return err
	}
	defer cleanup()

	// 3. dry run: exact plan, zero partition writes (the download +
	// extract above went to scratch, off-partition).
	if req.DryRun {
		return stageDryRun(log, req, partRoot, dir, stored, img.KernelSize, img.Files)
	}

	protected := protectedSet(req, partRoot)

	// 4. capacity pre-check BEFORE any partition write (PLAN.md §3.17):
	// make room for the kernel plus all managed payload files by purging
	// the oldest unprotected kernels.
	if err := ensureStagingCapacity(partRoot, dir, req.Arch, req.Version, protected, totalPayloadSize(img)); err != nil {
		return err
	}

	// 5. Invalidate the deployed marker before the first partition write:
	// a partial/failed stage must never look synced.
	if err := invalidateDeployedMarker(partRoot); err != nil {
		return err
	}

	// 5a/5b. write the kernel and the managed boot payload files (only
	// those present in the release image; fixed names, no
	// firmware/microcode versioning).
	if err := writeStagedPayload(partRoot, dir, stored, storedPath, img, log, req.Version); err != nil {
		return err
	}

	// 6. point the bootloader default at the new kernel.
	if err := setStagedDefault(req, partRoot, dir, stored, log); err != nil {
		return err
	}

	// 7. retention purge: keep the newest `preserve`, enforce the usage cap.
	// 8. bootloader stale-entry prune (PLAN.md §3.9): only when a purge
	// deleted at least one kernel, in this same mounted session, after
	// the staging work. Grub and syslinux-legacy partitions prune
	// their own config; rpi has nothing to prune. A prune failure
	// never fails staging (Warn + retry on the next purge-triggered
	// session).
	if _, err := purgeAndPrune(log, partRoot, dir, req.Arch, req.Preserve, req.MaxPercentUsage, protected); err != nil {
		return err
	}

	if err := writeDeployedMarker(partRoot, req); err != nil {
		return fmt.Errorf("write deployed marker: %w", err)
	}
	return nil
}

// stageAlreadyDeployed reports whether the deployed marker matches req and
// the stored kernel is present (skip without network).
func stageAlreadyDeployed(partRoot, storedPath string, req StageRequest) (bool, error) {
	sum, err := readDeployedChecksum(partRoot)
	if err != nil {
		return false, fmt.Errorf("read deployed marker: %w", err)
	}
	return sum != "" && strings.EqualFold(sum, req.Checksum) && fileExists(storedPath), nil
}

// downloadAndExtractRelease fetches the release image into workDir, verifies
// it and extracts the kernel + managed payload. The returned cleanup removes
// both the artifact and the extracted scratch files.
func downloadAndExtractRelease(ctx context.Context, c *http.Client, log Logger, req StageRequest, stored, workDir string) (*extractedImage, func(), error) {
	artifact := req.ArtifactFile
	if artifact == "" {
		artifact = ImageArtifactName(req.Version, req.Arch)
	}
	artPath := filepath.Join(workDir, artifact)
	url := strings.TrimSuffix(req.RepoBase, "/") + "/" + artifact
	if err := downloadAndVerify(ctx, c, url, req.Checksum, artPath); err != nil {
		os.Remove(artPath)
		log.Warn("update: image download/verify failed", "version", req.Version, "artifact", artifact, "err", err)
		return nil, nil, fmt.Errorf("download %s: %w", artifact, err)
	}
	var dlBytes int64
	if st, serr := os.Stat(artPath); serr == nil {
		dlBytes = st.Size()
	}
	log.Info("update: release image downloaded", "version", req.Version, "artifact", artifact, "bytes", dlBytes)

	img, err := extractImage(artPath, workDir, req.Version, req.Arch)
	if err != nil {
		os.RemoveAll(filepath.Join(workDir, "extracted"))
		os.Remove(artPath)
		log.Warn("update: image extract failed", "version", req.Version, "artifact", artifact, "err", err)
		return nil, nil, fmt.Errorf("extract %s: %w", artifact, err)
	}
	log.Debug("update: kernel extracted", "version", req.Version, "stored", stored, "bytes", img.KernelSize)
	if len(img.Files) > 0 {
		log.Debug("update: boot payload extracted", "version", req.Version, "files", len(img.Files))
	}
	cleanup := func() {
		os.RemoveAll(filepath.Join(workDir, "extracted"))
		os.Remove(artPath)
	}
	return img, cleanup, nil
}

// totalPayloadSize sums the kernel and managed payload file sizes.
func totalPayloadSize(img *extractedImage) int64 {
	total := img.KernelSize
	for _, f := range img.Files {
		total += f.Size
	}
	return total
}

// ensureStagingCapacity purges the oldest unprotected kernels until the
// partition can hold payloadSize more bytes.
func ensureStagingCapacity(partRoot, dir, arch, version string, protected map[string]bool, payloadSize int64) error {
	_, free, _, err := PathInfo(partRoot)
	if err != nil {
		return err
	}
	need := uint64(payloadSize)
	if free < need {
		entries, lerr := listKernels(partRoot, dir)
		if lerr != nil {
			return lerr
		}
		toDelete := planPurge(ownFlavorEntries(entries, arch), protected, 0, free, need)
		if err := applyPurge(partRoot, dir, toDelete); err != nil {
			return err
		}
		if _, free, _, err = PathInfo(partRoot); err != nil {
			return err
		}
		if free < need {
			return fmt.Errorf("not enough space on boot partition for release %s: free %d, need %d", version, free, need)
		}
	}
	return nil
}

// invalidateDeployedMarker removes the marker before the first partition
// write so a partial/failed stage never looks synced.
func invalidateDeployedMarker(partRoot string) error {
	if err := os.Remove(deployedMarkerPath(partRoot)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove deployed marker: %w", err)
	}
	return nil
}

// writeStagedPayload copies the kernel and managed payload files onto the
// partition.
func writeStagedPayload(partRoot, dir, stored, storedPath string, img *extractedImage, log Logger, version string) error {
	if err := os.MkdirAll(filepath.Join(partRoot, dir), 0755); err != nil {
		return err
	}
	if err := copyFile(img.KernelPath, storedPath); err != nil {
		return fmt.Errorf("write %s: %w", stored, err)
	}
	log.Debug("update: kernel written to boot partition", "version", version, "stored", stored)
	for _, f := range img.Files {
		dst := filepath.Join(partRoot, filepath.FromSlash(f.Rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
			return fmt.Errorf("mkdir %s: %w", f.Rel, err)
		}
		if err := copyFile(f.Src, dst); err != nil {
			return fmt.Errorf("write %s: %w", f.Rel, err)
		}
		log.Debug("update: boot payload file written", "version", version, "file", f.Rel, "bytes", f.Size)
	}
	return nil
}

// setStagedDefault points the bootloader default at the staged kernel
// unless NoRepoint was requested.
func setStagedDefault(req StageRequest, partRoot, dir, stored string, log Logger) error {
	target := "/" + filepath.Join(dir, stored)
	if req.NoRepoint {
		log.Debug("update: leaving bootloader default untouched", "version", req.Version, "stored", stored)
		return nil
	}
	if err := SetBootloaderDefault(req.Bootloader, partRoot, target, "/"); err != nil {
		return fmt.Errorf("bootloader: %w", err)
	}
	log.Debug("update: bootloader default updated", "version", req.Version, "target", target)
	return nil
}

// stageDryRun reports the exact staging plan without touching the
// partition (PLAN-M6 `--dry-run`): the artifact was already
// downloaded + extracted to scratch, so sizes and purge previews are
// exact. Read-only on the partition (statfs + listings).
func stageDryRun(log Logger, req StageRequest, partRoot, dir, stored string, kernelSize int64, payload []payloadFile) error {
	total, free, _, err := PathInfo(partRoot)
	if err != nil {
		return err
	}
	entries, lerr := listKernels(partRoot, dir)
	if lerr != nil {
		if errors.Is(lerr, os.ErrNotExist) {
			entries = nil // fresh partition: nothing staged yet
		} else {
			return lerr
		}
	}
	protected := protectedSet(req, partRoot)
	own := ownFlavorEntries(entries, req.Arch)
	totalSize := kernelSize
	for _, f := range payload {
		totalSize += f.Size
	}
	room := planPurge(own, protected, 0, free, uint64(totalSize))
	retention := planPurge(own, protected, req.Preserve, free, targetFreeFromPercent(total, req.MaxPercentUsage))
	if len(payload) > 0 {
		log.Info("update: dry-run: would sync boot payload files", "count", len(payload), "bytes", totalSize-kernelSize)
	}
	if req.NoRepoint {
		log.Info("update: dry-run: would stage without re-pointing default", "stored", stored, "bytes", kernelSize)
	} else {
		log.Info("update: dry-run: would stage and re-point default", "stored", stored, "bytes", kernelSize)
	}
	if len(room) > 0 {
		log.Info("update: dry-run: would purge for room", "delete", room)
	}
	if len(retention) > 0 {
		log.Info("update: dry-run: would purge for retention", "delete", retention)
	}
	if len(room) > 0 || len(retention) > 0 {
		log.Info("update: dry-run: would prune bootloader entries", "flavor", req.Arch)
	}
	return nil
}
