package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	updatecore "github.com/simplek8s/simplek8s-controller/internal/updatecore"
)

// Default release channel (same default as the controller).
const defaultRepoURL = "https://dl.simplek8s.org/simplek8s/stable"

// expandRepoURL keeps the legacy short-channel expansion (dev |
// rolling | stable) and passes custom URLs through.
func expandRepoURL(u string) string {
	switch u {
	case "dev":
		return "https://dl.simplek8s.org/simplek8s/dev"
	case "rolling":
		return "https://dl.simplek8s.org/simplek8s/rolling"
	case "stable":
		return defaultRepoURL
	default:
		return u
	}
}

// repoBase trims one trailing slash for artifact URL joining.
func repoBase(u string) string {
	return strings.TrimSuffix(expandRepoURL(u), "/")
}

// requireRoot fails closed: every command mounts the boot partition.
func requireRoot(log *slog.Logger) int {
	if os.Geteuid() != 0 {
		log.Error("must run as root on the node itself")
		return exitMisuse
	}
	return exitOK
}

// openStore builds the physical store with CLI defaults (own
// mountpoint dir under the shared /run/simplek8s).
func openStore(log *slog.Logger) *updatecore.PhysicalStore {
	return updatecore.NewPhysicalStore(updatecore.PhysicalStoreConfig{
		MountRoot: "/run/simplek8s/mnt",
		Log:       log,
	})
}

// osRelease returns the running kernel release for uname -r.
func osRelease() string {
	b, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return ""
	}
	return updatecore.RunningVersion(strings.TrimSpace(string(b)))
}

// deviceTree reads the board model + compatible (either of the two
// conventional paths; absent on x86-64).
func deviceTree() (model, compatible string) {
	model, _ = readFirst("/sys/firmware/devicetree/base/model", "/proc/device-tree/model")
	compatible, _ = readFirst("/sys/firmware/devicetree/base/compatible", "/proc/device-tree/compatible")
	return model, compatible
}

func readFirst(paths ...string) (string, error) {
	for _, p := range paths {
		if b, err := os.ReadFile(p); err == nil {
			return string(b), nil
		}
	}
	return "", fmt.Errorf("none of %v readable", paths)
}

// detectFlavor resolves the board flavor from staged basenames,
// device-tree and build arch (PLAN.md §4.5 D8/D11). ok=false is fail-closed
// (exit 2), never a guess.
func detectFlavor(kernels []string) (string, bool) {
	model, compatible := deviceTree()
	return updatecore.DetectArchAuto(kernels, model, compatible, runtime.GOARCH)
}

// httpClient is the artifact/index client (redirects + timeout).
func httpClient() *http.Client {
	return httpClientWithTimeout(5 * time.Minute)
}

// httpClientWithTimeout is the artifact/index client with a custom
// timeout: the auto selfupdate path uses a short one so a stalled
// network never holds the real subcommand hostage (M7 D10).
func httpClientWithTimeout(d time.Duration) *http.Client {
	return &http.Client{Timeout: d}
}

// fetchIndexChecked fetches + GPG-verifies the release index (or skips
// verification for --keyring /dev/null with a loud warning), returning
// the verified filename -> sha256 map and the underlying error for
// callers that need to classify it.
func fetchIndexChecked(ctx context.Context, log *slog.Logger, base, keyringPath string) (map[string]string, error) {
	sums, err := updatecore.FetchVerifiedIndex(ctx, httpClient(), log, base, keyringPath, embeddedPubring)
	if keyringPath == "/dev/null" {
		log.Warn("GPG verification skipped (--keyring /dev/null): transport integrity only")
	}
	return sums, err
}

// fetchIndex is the CLI shape: it logs the failure and maps it to the
// operational exit code.
func fetchIndex(ctx context.Context, log *slog.Logger, base, keyringPath string) (map[string]string, int) {
	sums, err := fetchIndexChecked(ctx, log, base, keyringPath)
	if err != nil {
		log.Error("release index check failed", "err", err)
		return nil, exitOperational
	}
	return sums, exitOK
}

// tsDisplay renders a staged kernel name for operators: the release
// ts when recognized, else the raw name.
func tsDisplay(name string) string {
	if ts, _, ok := updatecore.ParseStoredKernel(filepath.Base(name)); ok {
		return ts
	}
	return name
}

// defDisplay renders a bootloader default for operators: the release
// ts when it parses as a staged kernel name, else the raw value — a
// foreign or undetectable default is worth seeing verbatim.
func defDisplay(def string) string {
	if def == "" {
		return "(unknown)"
	}
	return tsDisplay(def)
}

// versionsBeforeAfter diffs staged ts lists (for purge/update reporting).
func versionsBeforeAfter(before, after []string) (deleted, kept []string) {
	afterSet := make(map[string]bool, len(after))
	for _, v := range after {
		afterSet[v] = true
	}
	for _, v := range before {
		if !afterSet[v] {
			deleted = append(deleted, v)
		}
	}
	return deleted, after
}
