package updatecore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGrubParsingHelpers(t *testing.T) {
	if got := stripGrubQuotes(`'single'`); got != "single" {
		t.Fatalf("stripGrubQuotes single = %q", got)
	}
	if got := grubEntryTitle(`menuentry 'Title Single' --id x {`); got != "Title Single" {
		t.Fatalf("grubEntryTitle single = %q", got)
	}
	if got := grubEntryTitle(`menuentry "Title Double" --id x {`); got != "Title Double" {
		t.Fatalf("grubEntryTitle double = %q", got)
	}
	if got := grubEntryTitle("not a menuentry"); got != "" {
		t.Fatalf("grubEntryTitle nonmatch = %q", got)
	}
	if got := grubMenuTitle("/simplek8s/weirdname"); got != "weirdname" {
		t.Fatalf("grubMenuTitle fallback = %q", got)
	}
}

func TestGrubDefaultBranches(t *testing.T) {
	missing := t.TempDir()
	if _, err := grubDefault(missing); err == nil {
		t.Fatal("want grubDefault read error")
	}
	noDefault := t.TempDir()
	writeRel(t, noDefault, grubConfigRel, "set timeout=5\n")
	if got, err := grubDefault(noDefault); err != nil || got != "" {
		t.Fatalf("no default = %q, %v", got, err)
	}
	outOfRange := t.TempDir()
	writeRel(t, outOfRange, grubConfigRel, "set default=9\n\nmenuentry \"a\" --id a {\n\tlinux /a.efi\n}\n")
	if got, err := grubDefault(outOfRange); err != nil || got != "" {
		t.Fatalf("out of range = %q, %v", got, err)
	}
	titleFallback := t.TempDir()
	writeRel(t, titleFallback, grubConfigRel, "set default=\"My Title\"\n\nmenuentry \"My Title\" {\n\tlinux /fallback.efi\n}\n")
	if got, err := grubDefault(titleFallback); err != nil || got != "/fallback.efi" {
		t.Fatalf("title fallback = %q, %v", got, err)
	}
}

func TestGrubConfigWithoutDefaultAndNoBlankHeader(t *testing.T) {
	root := t.TempDir()
	writeRel(t, root, grubConfigRel, "set timeout=5\nmenuentry \"old\" --id old {\n\tlinux /old.efi\n}\n")
	if err := SetBootloaderDefault(BootloaderGrub, root, "/simplek8s/simplek8s.202601010000.x86-64.efi", "/"); err != nil {
		t.Fatal(err)
	}
	got := readRel(t, root, grubConfigRel)
	if !strings.Contains(got, "set default=simplek8s.202601010000.x86-64") {
		t.Fatalf("default not inserted:\n%s", got)
	}
	if !strings.Contains(got, "set kernel_opts=\"\"") {
		t.Fatalf("kernel_opts not declared:\n%s", got)
	}
	if !strings.Contains(got, "\nset default=") || !strings.Contains(got, "{\n\n") {
		// insertGrubEntry inserts a blank line before the new block when the
		// previous line is non-blank.
		if !strings.Contains(got, "{\n\n") && !strings.Contains(got, "\n\nmenuentry") {
			t.Fatalf("expected blank separator before new block:\n%s", got)
		}
	}
	if _, opts := applyGrubDefault([]string{"set kernel_opts=x", "set default=a"}, "b"); !opts {
		t.Fatal("applyGrubDefault must report existing kernel_opts")
	}
	if got := ensureGrubKernelOpts([]string{"menuentry"}); len(got) != 1 {
		t.Fatalf("ensureGrubKernelOpts no default = %v", got)
	}
}

func TestSetGrubDefaultMissingConfigError(t *testing.T) {
	if err := SetBootloaderDefault(BootloaderGrub, t.TempDir(), "/k.efi", "/"); err == nil {
		t.Fatal("want missing grub.cfg error")
	}
}

func TestSyslinuxBranchesAndErrors(t *testing.T) {
	if err := SetBootloaderDefault(BootloaderSyslinux, t.TempDir(), "/k.efi", "/"); err == nil {
		t.Fatal("want missing syslinux.cfg error")
	}

	// No DEFAULT line + matching label already present: foundLabel true.
	root := t.TempDir()
	kernel := "/simplek8s/simplek8s.202601010000.x86-64.efi"
	writeRel(t, root, syslinuxConfigRel, "TIMEOUT 20\nLABEL simplek8s.202601010000.x86-64\n KERNEL "+kernel+"\n")
	if err := SetBootloaderDefault(BootloaderSyslinux, root, kernel, ""); err != nil {
		t.Fatal(err)
	}
	got := readRel(t, root, syslinuxConfigRel)
	if !strings.Contains(got, "DEFAULT simplek8s.202601010000.x86-64") {
		t.Fatalf("DEFAULT not added:\n%s", got)
	}
	if n := strings.Count(got, "LABEL simplek8s.202601010000.x86-64"); n != 1 {
		t.Fatalf("label duplicated (%d):\n%s", n, got)
	}

	// No config: error.
	if err := setSyslinuxDefault(t.TempDir(), kernel, ""); err == nil {
		t.Fatal("want setSyslinuxDefault error")
	}

	// Missing DEFAULT and no matching label: label block is appended.
	fresh := t.TempDir()
	writeRel(t, fresh, syslinuxConfigRel, "TIMEOUT 20\n")
	if err := SetBootloaderDefault(BootloaderSyslinux, fresh, kernel, "/"); err != nil {
		t.Fatal(err)
	}
	if got := readRel(t, fresh, syslinuxConfigRel); !strings.Contains(got, "LABEL simplek8s.202601010000.x86-64") {
		t.Fatalf("missing appended label:\n%s", got)
	}

	// Scanner error on an oversized config line.
	huge := t.TempDir()
	writeRel(t, huge, syslinuxConfigRel, strings.Repeat("x", 2<<20)+"\n")
	if err := SetBootloaderDefault(BootloaderSyslinux, huge, kernel, "/"); err == nil {
		t.Fatal("want scanner error on huge config line")
	}
}

func TestSyslinuxDefaultAndLabelBranches(t *testing.T) {
	if _, err := syslinuxDefault(t.TempDir()); err == nil {
		t.Fatal("want syslinuxDefault missing config error")
	}
	empty := t.TempDir()
	writeRel(t, empty, syslinuxConfigRel, "TIMEOUT 20\n")
	if got, err := syslinuxDefault(empty); err != nil || got != "" {
		t.Fatalf("no DEFAULT = %q, %v", got, err)
	}
	noLabel := t.TempDir()
	writeRel(t, noLabel, syslinuxConfigRel, "DEFAULT missing\n")
	if got, err := syslinuxDefault(noLabel); err != nil || got != "" {
		t.Fatalf("missing label = %q, %v", got, err)
	}

	f, err := os.CreateTemp(t.TempDir(), "closed-*")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := syslinuxLabel(f); err == nil {
		t.Fatal("want syslinuxLabel seek error on closed file")
	}
	if _, err := syslinuxKernelForLabel(f, "x"); err == nil {
		t.Fatal("want syslinuxKernelForLabel seek error on closed file")
	}
	if got := sysLabelName("not a label"); got != "" {
		t.Fatalf("sysLabelName nonmatch = %q", got)
	}
	if got := ucodeInitrdPaths(t.TempDir(), ""); len(got) != 0 {
		t.Fatalf("ucodeInitrdPaths empty = %v", got)
	}
}

func TestRpiBranchesAndErrors(t *testing.T) {
	if err := SetBootloaderDefault(BootloaderRpi, t.TempDir(), "/k.efi", "/"); err == nil {
		t.Fatal("want missing config.txt error")
	}
	if _, err := rpiDefault(t.TempDir()); err == nil {
		t.Fatal("want rpiDefault missing config error")
	}
	noKernel := t.TempDir()
	writeRel(t, noKernel, rpiConfigRel, "boot_delay=1\n")
	if got, err := rpiDefault(noKernel); err != nil || got != "" {
		t.Fatalf("rpiDefault no kernel = %q, %v", got, err)
	}
}

func TestCopyOverErrors(t *testing.T) {
	dir := t.TempDir()
	closed, err := os.OpenFile(filepath.Join(dir, "closed"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	if err := copyOver(closed, filepath.Join(dir, "target")); err == nil {
		t.Fatal("want copyOver seek error")
	}

	// MkdirAll failure: target parent is a regular file.
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	src, err := os.CreateTemp(dir, "src-*")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if _, err := src.WriteString("data"); err != nil {
		t.Fatal(err)
	}
	if err := copyOver(src, filepath.Join(blocker, "target")); err == nil {
		t.Fatal("want copyOver mkdir error")
	}

	// OpenFile failure: target is a directory.
	targetDir := filepath.Join(dir, "target-dir")
	if err := os.Mkdir(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := copyOver(src, targetDir); err == nil {
		t.Fatal("want copyOver open target error")
	}

	// io.Copy failure: source is a directory handle.
	srcDir, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer srcDir.Close()
	if err := copyOver(srcDir, filepath.Join(dir, "out")); err == nil {
		t.Fatal("want copyOver io.Copy error")
	}
}

func TestBootloaderUnknownType(t *testing.T) {
	empty := t.TempDir()
	if err := SetBootloaderDefault(BootloaderType("bogus"), empty, "/k.efi", "/"); err == nil {
		t.Fatal("want unknown type error on empty partition")
	}
	if got := GetBootloaderDefault(BootloaderType("bogus"), empty); got != "" {
		t.Fatalf("unknown type default = %q, want empty", got)
	}
	root := t.TempDir()
	writeRel(t, root, grubConfigRel, "set default=old\n\nmenuentry \"old\" --id old {\n\tlinux /old.efi\n}\n")
	if err := SetBootloaderDefault(BootloaderType("bogus"), root, "/simplek8s/simplek8s.202601010000.x86-64.efi", "/"); err != nil {
		t.Fatal(err)
	}
	if got := GetBootloaderDefault(BootloaderType("bogus"), root); got != "/simplek8s/simplek8s.202601010000.x86-64.efi" {
		t.Fatalf("unknown type default = %q", got)
	}
}

func TestPruneFileErrorBranches(t *testing.T) {
	// Syslinux config path is a directory: DetectBootloader sees it, read fails.
	dirCfg := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dirCfg, syslinuxConfigRel, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	pruneSyslinuxFile(dirCfg, "simplek8s", "x86-64", discardLogger{})

	// No stale entries: n==0 early return.
	clean := t.TempDir()
	writeRel(t, clean, syslinuxConfigRel, "DEFAULT ours\n\nLABEL ours\n KERNEL /simplek8s/simplek8s.1.x86-64.efi\n")
	writeRel(t, clean, "simplek8s/simplek8s.1.x86-64.efi", "k")
	pruneSyslinuxFile(clean, "simplek8s", "x86-64", discardLogger{})

	// Grub config path is a directory: DetectBootloader sees it, read fails.
	grubDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(grubDir, grubConfigRel, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	pruneGrubFile(grubDir, "simplek8s", "x86-64", discardLogger{})

	// Grub no stale entries.
	grubClean := t.TempDir()
	writeRel(t, grubClean, grubConfigRel, "set default=ours\n\nmenuentry \"ours\" --id ours {\n\tlinux /simplek8s/simplek8s.1.x86-64.efi\n}\n")
	writeRel(t, grubClean, "simplek8s/simplek8s.1.x86-64.efi", "k")
	pruneGrubFile(grubClean, "simplek8s", "x86-64", discardLogger{})

	// Syslinux prune write failure: make the config unwritable.
	roSys := t.TempDir()
	writeRel(t, roSys, syslinuxConfigRel, pruneSample)
	writeRel(t, roSys, "simplek8s/simplek8s.202609061935.x86-64.efi", "k")
	roCfg := filepath.Join(roSys, syslinuxConfigRel)
	if err := os.Chmod(roCfg, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(roCfg, 0o644) })
	pruneSyslinuxFile(roSys, "simplek8s", "x86-64", discardLogger{})

	// Grub prune write failure: config file read-only.
	roGrub := t.TempDir()
	writeRel(t, roGrub, grubConfigRel, grubSample)
	writeRel(t, roGrub, "simplek8s/simplek8s.202609061935.x86-64.efi", "k")
	roGrubCfg := filepath.Join(roGrub, grubConfigRel)
	if err := os.Chmod(roGrubCfg, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(roGrubCfg, 0o644) })
	pruneGrubFile(roGrub, "simplek8s", "x86-64", discardLogger{})
}
