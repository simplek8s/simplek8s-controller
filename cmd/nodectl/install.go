package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"
	updatecore "github.com/simplek8s/simplek8s-controller/internal/updatecore"
)

// Distro install onto a whole disk (PLAN.md §3.15, M8): download the
// verified `.img.zst`, stream it onto the target, append + format
// the `/var` partition, and write `simplek8s.yaml` (prompted root
// password or `--config`). Same human-output + exits 0/1/2
// discipline as §3.13. No update lock: the target is always a
// *different* disk (the running boot disk is refused via the mount
// check), so there is no shared resource with controller/CLI
// sessions (M8 D7).

const (
	// installSizeFloor is the minimum target size: 512M IMG plus
	// room for /var (PLAN.md §4.7 D10, §7.8 I9).
	installSizeFloor = 1 << 30

	// installCountdown is the cancellable pre-write delay (M8 D6).
	installCountdown = 10 * time.Second

	// installCryptSaltLen is the SHA-512-crypt salt length (spec
	// charset ./0-9A-Za-z, max 16).
	installCryptSaltLen = 16
)

// envRootPassword carries the root password for non-interactive
// installs (same role as the wizard password fields, without the
// confirmation round-trip).
const envRootPassword = "NODECTL_ROOT_PASSWORD"

// installOptions holds parsed install CLI flags and positionals.
type installOptions struct {
	url, keyring, config, passwordFile, keysFile string
	assumeYes, dryRun                            bool
	keysFlags                                    stringList
	wantTS, device                               string
}

// installPlan is the resolved install target and verified release.
type installPlan struct {
	opts            installOptions
	target, baseURL string
	ts, file, sum   string
	passwordHash    string
	keys            []string
}

// runInstall implements `nodectl install [--url] [--keyring PATH]
// [--yes] [--config FILE] [--password-file FILE] [--ssh-key KEY]...
// [--ssh-keys-file FILE] [--dry-run] [<ts>] <device>`.
func runInstall(log *slog.Logger, args []string) int {
	opts, code, ok := parseInstallArgs(log, args)
	if !ok {
		return code
	}
	plan, code := prepareInstall(log, opts)
	if code != exitOK {
		return code
	}
	if plan.opts.dryRun {
		printInstallDryRun(plan)
		return exitOK
	}
	if code := confirmInstallDestroy(plan.target, plan.opts.assumeYes); code != exitOK {
		return code
	}
	if err := streamImageToDisk(context.Background(), httpClient(), plan.baseURL, plan.file, plan.sum, plan.target); err != nil {
		log.Error("install failed", "err", err)
		return exitOperational
	}
	p1 := partDevName(plan.target, 1)
	if code := appendVarPartition(log, plan.target); code != exitOK {
		return code
	}
	if code := writeInstallYAML(log, p1, plan.opts.config, plan.ts, plan.passwordHash, plan.keys); code != exitOK {
		return code
	}
	printInstallSummary(plan.target, plan.ts)
	return exitOK
}

func parseInstallArgs(log *slog.Logger, args []string) (installOptions, int, bool) {
	var opts installOptions
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&opts.url, "url", defaultRepoURL, "release channel (dev|rolling|stable) or custom base URL")
	fs.StringVar(&opts.keyring, "keyring", "", "custom keyring path (default: embedded; /dev/null skips GPG verification)")
	fs.BoolVar(&opts.assumeYes, "yes", false, "skip the confirmation countdown (required without a terminal)")
	fs.StringVar(&opts.config, "config", "", "install FILE as simplek8s.yaml (default: prompt root password, mounts-only yaml)")
	fs.StringVar(&opts.passwordFile, "password-file", "", "read the root password from FILE (trailing newline ignored; or set $NODECTL_ROOT_PASSWORD)")
	fs.Var(&opts.keysFlags, "ssh-key", "root SSH public key (repeatable, one key per flag)")
	fs.StringVar(&opts.keysFile, "ssh-keys-file", "", "file with root SSH public keys, one per line (blank lines ignored)")
	fs.BoolVar(&opts.dryRun, "dry-run", false, "print the plan; download and touch nothing")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return opts, exitOK, false
		}
		return opts, exitMisuse, false
	}
	switch fs.NArg() {
	case 1:
		opts.device = fs.Arg(0)
	case 2:
		opts.wantTS, opts.device = fs.Arg(0), fs.Arg(1)
	default:
		subcommandUsage(fs, "Usage: nodectl install [flags] [<ts>] <device> (flags before the ts)")
		return opts, exitMisuse, false
	}
	if code := validateInstallOptions(log, opts); code != exitOK {
		return opts, code, false
	}
	return opts, exitOK, true
}

func validateInstallOptions(log *slog.Logger, opts installOptions) int {
	if opts.config != "" {
		if st, err := os.Stat(opts.config); err != nil || st.IsDir() {
			log.Error("--config file not found", "file", opts.config)
			return exitMisuse
		}
		if len(opts.keysFlags) > 0 || opts.keysFile != "" {
			log.Error("--ssh-key/--ssh-keys-file cannot be combined with --config (the file is installed verbatim)")
			return exitMisuse
		}
		if opts.passwordFile != "" || os.Getenv(envRootPassword) != "" {
			log.Error("--password-file/$NODECTL_ROOT_PASSWORD cannot be combined with --config (put password_hash in the file instead)")
			return exitMisuse
		}
	}
	if opts.passwordFile != "" {
		if st, err := os.Stat(opts.passwordFile); err != nil || st.IsDir() {
			log.Error("--password-file not found", "file", opts.passwordFile)
			return exitMisuse
		}
	}
	return exitOK
}

func prepareInstall(log *slog.Logger, opts installOptions) (installPlan, int) {
	plan := installPlan{opts: opts}
	keys, err := collectInstallSSHKeys([]string(opts.keysFlags), opts.keysFile)
	if err != nil {
		log.Error("invalid SSH keys", "err", err)
		return plan, exitMisuse
	}
	plan.keys = keys
	if code := requireRoot(log); code != exitOK {
		return plan, code
	}
	target, base, code := validateInstallTarget(log, opts.device)
	if code != exitOK {
		return plan, code
	}
	plan.target = target
	if sz, err := installTargetSize(base); err != nil {
		log.Error("reading target size failed", "err", err)
		return plan, exitOperational
	} else if sz < installSizeFloor {
		log.Error("target too small (need at least 1GiB)", "device", target)
		return plan, exitMisuse
	}

	plan.baseURL = repoBase(opts.url)
	ctx := context.Background()
	sums, code := fetchIndex(ctx, log, plan.baseURL, opts.keyring)
	if code != exitOK {
		return plan, code
	}
	model, compatible := deviceTree()
	flavor, ok := updatecore.InstallFlavor(model, compatible, runtime.GOARCH)
	if !ok {
		log.Error("install flavor unresolvable for arch", "goarch", runtime.GOARCH)
		return plan, exitMisuse
	}
	ts, file, sum, selErr := selectInstallRelease(sums, flavor, opts.wantTS)
	if selErr != nil {
		log.Error("install image select failed", "err", selErr)
		return plan, exitOperational
	}
	plan.ts, plan.file, plan.sum = ts, file, sum

	// Root password (M8 D5): --config is authoritative and never
	// prompts; otherwise --password-file, $NODECTL_ROOT_PASSWORD,
	// or the tty prompt, in that order, before anything
	// destructive. --dry-run never prompts nor reads.
	if opts.config == "" && !opts.dryRun {
		hash, code := resolveInstallPassword(log, opts.passwordFile)
		if code != exitOK {
			return plan, code
		}
		plan.passwordHash = hash
	}
	return plan, exitOK
}

func printInstallDryRun(plan installPlan) {
	fmt.Printf("device: %s\nimg: %s (%s)\nlayout: p1 ESP (from IMG), p2 var ext4 (rest of disk)\n", plan.target, plan.ts, plan.file)
	if plan.opts.config != "" {
		fmt.Printf("config: %s\n", plan.opts.config)
		return
	}
	pwSrc := "would prompt root password"
	switch installPasswordSource(plan.opts.passwordFile) {
	case "file":
		pwSrc = "root password from --password-file"
	case "env":
		pwSrc = "root password from $" + envRootPassword
	}
	if len(plan.keys) > 0 {
		fmt.Printf("config: minimal (mounts /var, %s, %d ssh key(s))\n", pwSrc, len(plan.keys))
	} else {
		fmt.Printf("config: minimal (mounts /var, %s)\n", pwSrc)
	}
}

// stringList is a repeatable string flag (one value per
// occurrence, e.g. --ssh-key KEY --ssh-key KEY).
type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// collectInstallSSHKeys merges --ssh-key flags with the
// --ssh-keys-file content (file first, then flags) and validates
// every key with the same authorized_keys rule as the web wizard
// (sshKeyLine). Blank file lines are ignored; an empty result is
// valid (keys are optional, like in the wizard password mode).
func collectInstallSSHKeys(flagKeys []string, file string) ([]string, error) {
	var keys []string
	if file != "" {
		raw, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("reading --ssh-keys-file failed: %w", err)
		}
		for i, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if !sshKeyLine.MatchString(line) {
				return nil, fmt.Errorf("ssh key line %d in %s is not a valid public key", i+1, file)
			}
			keys = append(keys, line)
		}
	}
	for _, k := range flagKeys {
		k = strings.TrimSpace(k)
		if k == "" {
			return nil, fmt.Errorf("empty --ssh-key value")
		}
		if !sshKeyLine.MatchString(k) {
			return nil, fmt.Errorf("invalid --ssh-key value (not a valid public key)")
		}
		keys = append(keys, k)
	}
	return keys, nil
}

// selectInstallRelease picks the IMG (ts/file/sha) from a
// verified index: the pinned ts when given, else the newest
// for the flavor (shared by the CLI and the wizard API).
func selectInstallRelease(sums map[string]string, flavor, wantTS string) (ts, file, sum string, err error) {
	if wantTS != "" {
		file = fmt.Sprintf("simplek8s.%s.%s.img.zst", wantTS, flavor)
		var found bool
		sum, found = sums[file]
		if !found || sum == "" {
			return "", "", "", fmt.Errorf("ts %s not in verified index for flavor %s", wantTS, flavor)
		}
		return wantTS, file, sum, nil
	}
	var found bool
	ts, file, sum, found = updatecore.FilterImgIndex(sums, flavor)
	if !found {
		return "", "", "", fmt.Errorf("no indexed install image for flavor %s", flavor)
	}
	return ts, file, sum, nil
}

// readMountTable returns the mount table: mountinfo ground
// truth (major:minor per mount) with the plain mounts fallback
// (shared by install validation and the wizard disk list).
func readMountTable() (string, error) {
	raw, err := os.ReadFile(wizardMountinfo)
	if err != nil {
		raw, err = os.ReadFile("/proc/mounts")
		if err != nil {
			return "", err
		}
	}
	return string(raw), nil
}

// hashRootPassword salts + SHA-512-crypt hashes a root password
// (shared by the CLI prompt and the wizard password mode).
func hashRootPassword(password string) (string, error) {
	salt, err := cryptSalt()
	if err != nil {
		return "", err
	}
	return updatecore.CryptSHA512(password, salt)
}

// validateInstallTarget normalizes the device path (resolving
// /dev/disk/by-* symlinks) and enforces whole-disk,
// not-a-partition, nothing-mounted. Returns the canonical target +
// its sysfs base name.
func validateInstallTarget(log *slog.Logger, device string) (target, base string, code int) {
	target = device
	if !strings.Contains(target, "/") {
		target = "/dev/" + target
	}
	if resolved, err := filepath.EvalSymlinks(target); err == nil {
		target = resolved
	}
	if st, err := os.Stat(target); err != nil || !isBlockDevice(st) {
		log.Error("not a block device", "device", target)
		return "", "", exitMisuse
	}
	base = filepath.Base(target)
	if st, err := os.Stat("/sys/block/" + base); err != nil || !st.IsDir() {
		matches, _ := filepath.Glob("/sys/block/*/" + base)
		if len(matches) > 0 {
			holder := filepath.Base(filepath.Dir(matches[0]))
			log.Error("is a partition; use the whole disk", "device", target, "disk", "/dev/"+holder)
		} else {
			log.Error("not a known disk device", "device", target)
		}
		return "", "", exitMisuse
	}
	raw, err := readMountTable()
	if err != nil {
		log.Error("reading mounts failed", "err", err)
		return "", "", exitOperational
	}
	if installTargetMounted(raw, target, base) {
		log.Error("target has mounted filesystems, unmount first", "device", target)
		return "", "", exitOperational
	}
	return target, base, exitOK
}

// isBlockDevice reports whether fi is a block device node
// (Linux-only; nodectl builds GOOS=linux only).
func isBlockDevice(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return st.Mode&syscall.S_IFMT == syscall.S_IFBLK
}

// installTargetMounted reports whether the target or any of its
// partitions backs an active mount. Ground truth is device
// numbers, not mount source strings: live systems mount via
// aliases (/dev/disk/by-*, /dev/root), and label symlinks keep
// pointing at unmounted claimants after an install — both lie,
// major:minor never does. /proc/self/mountinfo field 3 carries it;
// plain /proc/mounts (degraded fallback) only matches literal
// sources.
func installTargetMounted(mounts, target, base string) bool {
	for _, line := range strings.Split(mounts, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) > 2 && strings.Contains(fields[2], ":") {
			if maj, min, ok := splitDevNo(fields[2]); ok && targetRdevSet(target, base)[[2]int{maj, min}] {
				return true
			}
			continue
		}
		if mountSourceMatchesTarget(fields[0], target) {
			return true
		}
	}
	return false
}

// targetRdevSet returns the (major, minor) set of the target disk
// and every partition node under /sys/block/<base>.
func targetRdevSet(target, base string) map[[2]int]bool {
	want := map[[2]int]bool{}
	if d := devNoOf(target); d != [2]int{-1, -1} {
		want[d] = true
	}
	if parts, _ := filepath.Glob("/sys/block/" + base + "/" + base + "*"); parts != nil {
		for _, p := range parts {
			if d := devNoOf("/dev/" + filepath.Base(p)); d != [2]int{-1, -1} {
				want[d] = true
			}
		}
	}
	return want
}

// mountinfoHitsTarget matches mountinfo major:minor devices against
// a precomputed set (pure: the live SimpleK8s regression test
// lives here — by-label source strings with foreign numbers stay
// silent, matching numbers fire whatever the source string says).
func mountinfoHitsTarget(mountinfo string, want map[[2]int]bool) bool {
	for _, line := range strings.Split(mountinfo, "\n") {
		fields := strings.Fields(line)
		if len(fields) <= 2 || !strings.Contains(fields[2], ":") {
			continue
		}
		if maj, min, ok := splitDevNo(fields[2]); ok && want[[2]int{maj, min}] {
			return true
		}
	}
	return false
}

// splitDevNo parses "major:minor".
func splitDevNo(dev string) (maj, min int, ok bool) {
	parts := strings.SplitN(dev, ":", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	maj, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return maj, min, true
}

// devNoOf returns the (major, minor) of a device node ([-1,-1] when
// unstatted). Linux dev_t layout (both build arches LE): major =
// bits 8-19 + 32+, minor = bits 0-7 + 12+.
func devNoOf(path string) [2]int {
	st, err := os.Stat(path)
	if err != nil {
		return [2]int{-1, -1}
	}
	s, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return [2]int{-1, -1}
	}
	dev := uint64(s.Rdev)
	maj := int((dev>>8)&0xfff | (dev>>32)&0xfffff000)
	min := int((dev & 0xff) | (dev>>12)&0xffffff00)
	return [2]int{maj, min}
}

// mountSourceMatchesTarget reports whether one mount source is the
// target or one of its partitions. Only meaningful for literal
// /dev/<disk>[p]<n> sources (the /proc/mounts degraded fallback);
// the mountinfo path never consults strings.
func mountSourceMatchesTarget(src, target string) bool {
	if src == target {
		return true
	}
	rest, ok := strings.CutPrefix(src, target)
	if !ok || rest == "" {
		return false
	}
	rest = strings.TrimPrefix(rest, "p")
	return rest != "" && isDigits(rest)
}

func isDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// installTargetSize reads the whole-disk size in bytes via sysfs
// (sectors × 512). The sysfs root is a seam for tests.
func installTargetSize(base string) (int64, error) {
	raw, err := os.ReadFile(wizardSysBlock + "/" + base + "/size")
	if err != nil {
		return 0, err
	}
	sectors, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0, err
	}
	return sectors * 512, nil
}

// installPasswordSource reports where the root password would
// come from: "file" (--password-file), "env"
// ($NODECTL_ROOT_PASSWORD), or "prompt" (tty). An empty env value
// counts as unset.
func installPasswordSource(passwordFile string) string {
	if passwordFile != "" {
		return "file"
	}
	if os.Getenv(envRootPassword) != "" {
		return "env"
	}
	return "prompt"
}

// resolveInstallPassword returns the SHA-512-crypt hash from
// --password-file, $NODECTL_ROOT_PASSWORD, or the interactive
// prompt, in that order. Non-interactive sources skip the
// confirmation round-trip; empty passwords are refused everywhere
// (key-only setups belong in an explicit --config file).
func resolveInstallPassword(log *slog.Logger, passwordFile string) (string, int) {
	if passwordFile != "" {
		raw, err := os.ReadFile(passwordFile)
		if err != nil {
			log.Error("reading --password-file failed", "err", err)
			return "", exitOperational
		}
		return hashInstallPassword(log, strings.TrimRight(string(raw), "\r\n"), "--password-file")
	}
	if pw := os.Getenv(envRootPassword); pw != "" {
		return hashInstallPassword(log, pw, "$"+envRootPassword)
	}
	if !isTerminalStdin() {
		log.Error("cannot prompt for the root password without a terminal (use --config, --password-file or $NODECTL_ROOT_PASSWORD)")
		return "", exitMisuse
	}
	return promptRootPassword(log)
}

// hashInstallPassword refuses an empty password and hashes the
// rest (shared by the --password-file and env paths).
func hashInstallPassword(log *slog.Logger, password, source string) (string, int) {
	if password == "" {
		log.Error("empty root password refused (use --config for key-only setups)", "source", source)
		return "", exitMisuse
	}
	hash, err := hashRootPassword(password)
	if err != nil {
		log.Error("hashing password failed", "err", err)
		return "", exitOperational
	}
	return hash, exitOK
}

// promptRootPassword reads + confirms the root password (hidden)
// and returns its SHA-512-crypt hash. Empty is refused (exit 2):
// key-only setups belong in an explicit --config file.
func promptRootPassword(log *slog.Logger) (string, int) {
	first, err := readPasswordLine("root password (typing hidden): ")
	if err != nil {
		log.Error("reading password failed", "err", err)
		return "", exitOperational
	}
	second, err := readPasswordLine("confirm root password (typing hidden): ")
	if err != nil {
		log.Error("reading password failed", "err", err)
		return "", exitOperational
	}
	if first == "" {
		log.Error("empty root password refused (use --config for key-only setups)")
		return "", exitMisuse
	}
	if first != second {
		log.Error("passwords do not match")
		return "", exitMisuse
	}
	hash, err := hashRootPassword(first)
	if err != nil {
		log.Error("hashing password failed", "err", err)
		return "", exitOperational
	}
	return hash, exitOK
}

// cryptSalt returns 16 random chars from the crypt alphabet.
func cryptSalt() (string, error) {
	const alphabet = "./0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	var raw [installCryptSaltLen]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	out := make([]byte, installCryptSaltLen)
	for i, b := range raw {
		out[i] = alphabet[int(b)%len(alphabet)]
	}
	return string(out), nil
}

// confirmInstallDestroy runs the cancellable pre-write countdown:
// any Enter aborts untouched (exit 1); non-tty requires --yes.
func confirmInstallDestroy(target string, assumeYes bool) int {
	if assumeYes {
		return exitOK
	}
	if !isTerminalStdin() {
		fmt.Fprintf(os.Stderr, "stdin is not a terminal; re-run with --yes to install non-interactively\n")
		return exitMisuse
	}
	fmt.Printf("\nALL DATA ON %s WILL BE DESTROYED.\nPress Ctrl+C or Enter to cancel, or wait %ds to continue.\n", target, int(installCountdown/time.Second))
	done := make(chan struct{})
	go func() {
		defer close(done)
		r := bufio.NewReader(os.Stdin)
		_, _ = r.ReadString('\n')
	}()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	remaining := int(installCountdown / time.Second)
	for remaining > 0 {
		fmt.Printf("\rContinuing in %ds... ", remaining)
		select {
		case <-done:
			fmt.Printf("\ncancelled by user, no changes made\n")
			return exitOperational
		case <-tick.C:
			remaining--
		}
	}
	fmt.Printf("\n")
	return exitOK
}

// countingReader counts streamed (compressed) bytes.
type countingReader struct {
	r io.Reader
	n *atomic.Int64
}

func (c countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// countingWriter counts written (decompressed) bytes.
type countingWriter struct {
	w io.Writer
	n *atomic.Int64
}

func (c countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n.Add(int64(n))
	return n, err
}

// streamImageToDisk downloads base/file, verifies the compressed
// sha256 inline, zstd-decodes in-process, and writes straight onto
// the whole-disk device — one pipeline, both counters on stderr
// (M8 D11). A hash mismatch fails with the target left dirty
// (documented re-run from scratch, M8 D8).
func streamImageToDisk(ctx context.Context, client *http.Client, base, file, wantSHA, target string) error {
	return streamImageToDiskReport(ctx, client, base, file, wantSHA, target, nil)
}

// streamImageToDiskReport is streamImageToDisk with a byte
// progress hook: report(down, written) fires ~1/s while the
// pipeline runs plus once at completion. A nil report keeps
// the CLI stderr printer (M8 D11); the wizard passes a job
// counter instead.
func streamImageToDiskReport(ctx context.Context, client *http.Client, base, file, wantSHA, target string, report func(down, written int64)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/"+file, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d for %s", resp.StatusCode, file)
	}
	dev, err := os.OpenFile(target, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer dev.Close()
	var down, written atomic.Int64
	hash := sha256.New()
	dec, err := zstd.NewReader(io.TeeReader(countingReader{resp.Body, &down}, hash))
	if err != nil {
		return err
	}
	defer dec.Close()
	done := make(chan struct{})
	defer close(done)
	progress := report
	if progress == nil {
		progress = func(down, written int64) {
			fmt.Fprintf(os.Stderr, "\rdownloaded %d MiB / wrote %d MiB... ", down>>20, written>>20)
		}
	}
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				progress(down.Load(), written.Load())
			}
		}
	}()
	if _, err := io.Copy(countingWriter{dev, &written}, dec); err != nil {
		fmt.Fprintf(os.Stderr, "\n")
		return err
	}
	if report == nil {
		fmt.Fprintf(os.Stderr, "\rdownloaded %d MiB / wrote %d MiB.\n", down.Load()>>20, written.Load()>>20)
	} else {
		report(down.Load(), written.Load())
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != wantSHA {
		return fmt.Errorf("checksum mismatch for %s (target left dirty — re-run install)", file)
	}
	return dev.Sync()
}

// parseDiskLabel extracts the disklabel type ("dos", "gpt", …)
// from an `sfdisk --dump` output ("label: <type>" line).
func parseDiskLabel(dump string) string {
	for _, line := range strings.Split(dump, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "label:"); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// varPartType maps the disklabel to the data-partition type for
// the appended /var partition.
func varPartType(label string) (string, bool) {
	switch label {
	case "dos":
		return "83", true
	case "gpt":
		// Linux filesystem data GUID (0x83 is MBR-only).
		return "0FC63DAF-8483-4772-8E79-3D69D8477DE4", true
	default:
		return "", false
	}
}

// partDevName appends the partition number (sdX->sdX1,
// nvme0n1/mmcblk0->Xp1).
func partDevName(disk string, num int) string {
	if last := disk[len(disk)-1]; last >= '0' && last <= '9' {
		return fmt.Sprintf("%sp%d", disk, num)
	}
	return fmt.Sprintf("%s%d", disk, num)
}

// appendVarPartition adds p2 (Linux data, rest of disk) via sfdisk,
// re-reads the table, waits for the node, and formats it ext4
// (label var). The partition type follows the dumped disklabel:
// DOS takes the 0x83 code, GPT the Linux-filesystem GUID — a bare
// `83` is rejected as Invalid argument on GPT (live find on a
// hybrid-layout IMG).
func appendVarPartition(log *slog.Logger, target string) int {
	dump, err := exec.Command("sfdisk", "--dump", target).Output()
	if err != nil {
		log.Error("reading partition table failed", "err", err)
		return exitOperational
	}
	partType, ok := varPartType(parseDiskLabel(string(dump)))
	if !ok {
		log.Error("unsupported partition table (want dos or gpt)", "device", target)
		return exitOperational
	}
	cmd := exec.Command("sfdisk", "--force", "--append", target)
	cmd.Stdin = strings.NewReader(", ," + partType + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		log.Error("sfdisk append failed", "err", err, "out", strings.TrimSpace(string(out)))
		return exitOperational
	}
	// The re-read can transiently lose to udev probes or the
	// kernel's own async scan right after sfdisk (seen live as
	// BLKRRPART busy): retry briefly before failing. (err is
	// the function-scope one from the sfdisk dump above.)
	var out []byte
	for i := 0; i < 6; i++ {
		if out, err = exec.Command("blockdev", "--rereadpt", target).CombinedOutput(); err == nil {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if err != nil {
		log.Error("partition re-read failed", "err", err, "out", strings.TrimSpace(string(out)))
		return exitOperational
	}
	if _, err := exec.LookPath("udevadm"); err == nil {
		_ = exec.Command("udevadm", "settle", "--timeout=10").Run()
	}
	p2 := partDevName(target, 2)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if st, serr := os.Stat(p2); serr == nil && isBlockDevice(st) {
			break
		}
		if time.Now().After(deadline) {
			log.Error("partition node did not appear", "node", p2)
			return exitOperational
		}
		time.Sleep(time.Second)
	}
	if out, err := exec.Command("mkfs.ext4", "-L", "var", "-F", "-q", p2).CombinedOutput(); err != nil {
		log.Error("mkfs.ext4 failed", "err", err, "out", strings.TrimSpace(string(out)))
		return exitOperational
	}
	return exitOK
}

// writeInstallYAML mounts the ESP and writes
// simplek8s/simplek8s.yaml (minimal or --config verbatim).
func writeInstallYAML(log *slog.Logger, esp, config, ts, passwordHash string, keys []string) int {
	mnt, err := os.MkdirTemp("", "nodectl-install-")
	if err != nil {
		log.Error("scratch dir failed", "err", err)
		return exitOperational
	}
	defer os.RemoveAll(mnt)
	if out, err := exec.Command("mount", esp, mnt).CombinedOutput(); err != nil {
		log.Error("mounting ESP failed", "err", err, "out", strings.TrimSpace(string(out)))
		return exitOperational
	}
	defer func() {
		if out, err := exec.Command("umount", mnt).CombinedOutput(); err != nil {
			log.Warn("unmounting ESP failed", "err", err, "out", strings.TrimSpace(string(out)))
		}
	}()
	var content []byte
	if config != "" {
		content, err = os.ReadFile(config)
		if err != nil {
			log.Error("reading --config failed", "err", err)
			return exitOperational
		}
	} else {
		content = []byte(minimalInstallYAML(ts, passwordHash, keys))
	}
	dir := filepath.Join(mnt, "simplek8s")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Error("creating simplek8s dir failed", "err", err)
		return exitOperational
	}
	if err := os.WriteFile(filepath.Join(dir, "simplek8s.yaml"), content, 0o644); err != nil {
		log.Error("writing simplek8s.yaml failed", "err", err)
		return exitOperational
	}
	syscall.Sync()
	return exitOK
}

// minimalInstallYAML renders the default node config: root login
// plus the /var mount (init defaults Version to "1"). Optional
// SSH keys land in ssh_authorized_keys (one per line in the UI).
func minimalInstallYAML(ts, passwordHash string, keys []string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# Written by nodectl install (%s).\n# See simplek8s.yaml.example for all options.\nusers:\n  - name: root\n", ts)
	fmt.Fprintf(&sb, "    password_hash: %s\n", passwordHash)
	if len(keys) > 0 {
		sb.WriteString("    ssh_authorized_keys:\n")
		for _, k := range keys {
			fmt.Fprintf(&sb, "      - %q\n", k)
		}
	}
	sb.WriteString("storage:\n  mounts:\n    - what: /dev/disk/by-label/var\n      where: /var\n")
	return sb.String()
}

// printInstallSummary reports the result (bootloader chain comes
// with the IMG; nothing to re-point on day one). Deliberately
// terse: one line plus warnings — no lsblk dump, no config
// recap (the operator just chose both).
// installSummaryLine renders the one-line install result
// (shared by the CLI summary and the wizard job message).
func installSummaryLine(target, ts string) string {
	return fmt.Sprintf("Installed SimpleK8s %s on %s", ts, target)
}

func printInstallSummary(target, ts string) {
	fmt.Printf("\n%s\n", installSummaryLine(target, ts))
	warnForeignLabels(target)
}

// warnForeignLabels shouts when another visible disk carries the
// LABEL=var this install just wrote (M8 D12): init mounts /var by
// label at boot, so with two claimants the next reboot may adopt
// the wrong disk. The fix is operational, not coded: detach the
// target before rebooting this host. Best-effort (a missing blkid
// never fails the install). NOTE: LABEL=EFI collisions are
// intentionally not warned: ESP discovery is grub.cfg-based, not
// label-scanned.
func warnForeignLabels(target string) {
	out, err := exec.Command("blkid", "-o", "device", "-t", "LABEL=var").Output()
	if err != nil && len(bytes.TrimSpace(out)) == 0 {
		return
	}
	for _, line := range strings.Split(string(out), "\n") {
		dev := strings.TrimSpace(line)
		if dev == "" || dev == target || mountSourceMatchesTarget(dev, target) {
			continue
		}
		fmt.Fprintf(os.Stderr, "WARNING: LABEL=var also present on %s: detach %s before rebooting this host\n", dev, target)
	}
}
