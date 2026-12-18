package updatecore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestNewPhysicalStoreDefaults(t *testing.T) {
	s := NewPhysicalStore(PhysicalStoreConfig{})
	if s.devRoot != "/dev" || s.mountRoot != "/run/simplek8s-controller" {
		t.Fatalf("roots = %q, %q", s.devRoot, s.mountRoot)
	}
	if s.kernelDir != "simplek8s" || s.workDir != os.TempDir() || s.fstype != "vfat" {
		t.Fatalf("dirs = %q, %q, %q", s.kernelDir, s.workDir, s.fstype)
	}
	if s.http == nil || s.log == nil || s.mountFn == nil || s.unmountFn == nil || s.blkid == nil {
		t.Fatal("default seams must all be populated")
	}
	if s.lockPath != DefaultLockPath {
		t.Fatalf("lockPath = %q", s.lockPath)
	}
	if s.KernelDir() != "simplek8s" {
		t.Fatalf("KernelDir = %q", s.KernelDir())
	}
}

func newFilesStore(t *testing.T, files map[string]string, failMount bool) (*PhysicalStore, *mountTracker) {
	t.Helper()
	tr := &mountTracker{}
	mountFn := func(device, target, fstype string) error {
		tr.mounts = append(tr.mounts, device)
		if failMount {
			return errFakeMount
		}
		for rel, content := range files {
			p := filepath.Join(target, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				return err
			}
		}
		return nil
	}
	s := NewPhysicalStore(PhysicalStoreConfig{
		DevRoot:   t.TempDir(),
		MountRoot: t.TempDir(),
		WorkDir:   t.TempDir(),
		LockPath:  filepath.Join(t.TempDir(), "lock"),
		Blkid: func(args ...string) (string, error) {
			return "DEVNAME=\"/dev/fake\"\nLABEL=\"boot\"", nil
		},
		Mount:   mountFn,
		Unmount: tr.unmount,
		Log:     discardLogger{},
	})
	return s, tr
}

func TestPhysicalStoreScanMethods(t *testing.T) {
	stored := kernelStoredName("202501010000", "x86-64")
	s, tr := newFilesStore(t, map[string]string{
		"simplek8s/" + stored: "kernel",
		"simplek8s/notes.txt": "ignored",
		grubConfigRel:         "set default=old\n",
		deployedMarkerName:    "202501010000 x86-64 abc\n",
	}, false)
	ctx := context.Background()

	mnt, cleanup, err := s.MountedBoot(ctx)
	if err != nil || mnt == "" {
		t.Fatalf("MountedBoot = %q, %v", mnt, err)
	}
	cleanup()
	vers, err := s.Versions(ctx)
	if err != nil || len(vers) != 1 || vers[0] != "202501010000" {
		t.Fatalf("Versions = %v, %v", vers, err)
	}
	ks, err := s.Kernels(ctx)
	if err != nil || len(ks) != 1 || ks[0] != stored {
		t.Fatalf("Kernels = %v, %v", ks, err)
	}
	if sum, err := s.Deployed(ctx); err != nil || sum != "abc" {
		t.Fatalf("Deployed = %q, %v", sum, err)
	}
	if !tr.balanced() {
		t.Fatalf("mounts unbalanced: %d/%d", len(tr.mounts), len(tr.unmounts))
	}

}

func TestPhysicalStoreScanMountErrors(t *testing.T) {
	ctx := context.Background()
	broken, _ := newFilesStore(t, nil, true)
	if _, err := broken.Versions(ctx); err == nil {
		t.Fatal("want Versions mount error")
	}
	if _, err := broken.Kernels(ctx); err == nil {
		t.Fatal("want Kernels mount error")
	}
	if _, err := broken.Deployed(ctx); err == nil {
		t.Fatal("want Deployed mount error")
	}
	if _, _, err := broken.MountedBoot(ctx); err == nil {
		t.Fatal("want MountedBoot mount error")
	}
}

func TestPhysicalStoreStageAndEnsure(t *testing.T) {
	ctx := context.Background()
	const ts, arch = "202601010000", "x86-64"
	stored := kernelStoredName(ts, arch)
	rsrv, artifact, checksum, _ := serveImage(t, ts, arch, nil)

	files := map[string]string{
		grubConfigRel:         "set default=old\n",
		"simplek8s/" + stored: "old-kernel",
	}
	s, _ := newFilesStore(t, files, false)
	s.blkid = func(args ...string) (string, error) {
		return "DEVNAME=\"/dev/fake\"\nLABEL=\"boot\"", nil
	}
	req := StageRequest{
		Version: ts, Arch: arch, Checksum: checksum, ArtifactFile: artifact,
		RepoBase: rsrv.URL, Bootloader: BootloaderGrub, Preserve: 2,
	}
	if err := s.Stage(ctx, req); err != nil {
		t.Fatalf("Stage: %v", err)
	}

	// Lock contention fails before any mount.
	un, err := s.LockExcl()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Stage(ctx, req); !errors.Is(err, ErrBootBusy) {
		t.Fatalf("Stage locked = %v", err)
	}
	if _, err := s.EnsureBootGoal(ctx, ts, arch); !errors.Is(err, ErrBootBusy) {
		t.Fatalf("EnsureBootGoal locked = %v", err)
	}
	un()

	// Work dir error after mount.
	badWork, _ := newFilesStore(t, files, false)
	badWork.workDir = filepath.Join(t.TempDir(), "missing", "dir")
	if err := badWork.Stage(ctx, req); err == nil {
		t.Fatal("want Stage workdir error")
	}

	// EnsureBootGoal: already at goal -> no re-point.
	atGoal, _ := newFilesStore(t, map[string]string{
		grubConfigRel:         "set default=" + kernelBasename(stored) + "\n\nmenuentry \"x\" --id " + kernelBasename(stored) + " {\n\tlinux /simplek8s/" + stored + "\n}\n",
		"simplek8s/" + stored: "k",
	}, false)
	repointed, err := atGoal.EnsureBootGoal(ctx, ts, arch)
	if err != nil || repointed {
		t.Fatalf("EnsureBootGoal at goal = %v, %v", repointed, err)
	}

	// EnsureBootGoal: re-points when default differs.
	repoint, _ := newFilesStore(t, map[string]string{
		grubConfigRel:         "set default=old\n\nmenuentry \"old\" --id old {\n\tlinux /old.efi\n}\n",
		"simplek8s/" + stored: "k",
	}, false)
	repointed, err = repoint.EnsureBootGoal(ctx, ts, arch)
	if err != nil || !repointed {
		t.Fatalf("EnsureBootGoal repoint = %v, %v", repointed, err)
	}

	// EnsureBootGoal: missing kernel file (boot partition still verifies
	// because it has a kernel dir and bootloader config).
	missing, _ := newFilesStore(t, map[string]string{
		grubConfigRel:         "set default=old\n",
		"simplek8s/other.efi": "x",
	}, false)
	if _, err := missing.EnsureBootGoal(ctx, ts, arch); !errors.Is(err, ErrGoalAbsent) {
		t.Fatalf("EnsureBootGoal missing = %v, want ErrGoalAbsent", err)
	}

	// EnsureBootGoal: config path exists but is a directory, so re-pointing
	// fails after verification.
	badCfg, _ := newFilesStore(t, map[string]string{
		grubConfigRel + "/child": "x",
		"simplek8s/" + stored:    "k",
	}, false)
	if _, err := badCfg.EnsureBootGoal(ctx, ts, arch); err == nil {
		t.Fatal("want EnsureBootGoal bootloader error")
	}

	// Mount failure for EnsureBootGoal.
	broken, _ := newFilesStore(t, nil, true)
	if _, err := broken.EnsureBootGoal(ctx, ts, arch); err == nil {
		t.Fatal("want EnsureBootGoal mount error")
	}
}

func TestPhysicalStoreCandidatesBranches(t *testing.T) {
	// Symlink present + blkid error returns the discovered symlink.
	s, _ := newTestStore(t, func(args ...string) (string, error) {
		return "", errors.New("blkid failed")
	})
	mkLink(t, s.devRoot, filepath.Join("disk", "by-label", "boot"), "/dev/vda1")
	if got, err := s.findBootDevice(context.Background()); err != nil {
		t.Fatalf("findBootDevice with symlink+blkid-error: %v", err)
	} else if filepath.Base(got) != "boot" {
		t.Fatalf("device = %q", got)
	}

	// Two verifying candidates: first wins with a warning.
	multi, tr := newTestStore(t, func(args ...string) (string, error) {
		return "DEVNAME=\"/dev/a\"\nLABEL=\"EFI\"\nDEVNAME=\"/dev/b\"\nLABEL=\"boot\"", nil
	})
	dev, err := multi.findBootDevice(context.Background())
	if err != nil {
		t.Fatalf("multi candidates: %v", err)
	}
	if dev != "/dev/a" {
		t.Fatalf("dev = %q, want /dev/a", dev)
	}
	if len(tr.mounts) != 2 || !tr.balanced() {
		t.Fatalf("expected both candidates verified: %v / %v", tr.mounts, tr.unmounts)
	}
}

func TestVerifyCandidateFailuresAndMountedRetryErrors(t *testing.T) {
	// Mount fails during verification.
	tr := &mountTracker{}
	s := NewPhysicalStore(PhysicalStoreConfig{
		DevRoot: t.TempDir(), MountRoot: t.TempDir(), WorkDir: t.TempDir(),
		Blkid:   func(args ...string) (string, error) { return "DEVNAME=\"/dev/a\"\nLABEL=\"boot\"", nil },
		Mount:   func(string, string, string) error { return errFakeMount },
		Unmount: tr.unmount, Log: discardLogger{},
	})
	if s.verifyCandidate("/dev/a") {
		t.Fatal("mount failure must not verify")
	}
	if _, _, err := s.mountedBoot(context.Background()); err == nil {
		t.Fatal("mountedBoot must fail when verification fails")
	}

	// Kernel dir exists but no bootloader config: candidate fails.
	noCfg, _ := newFilesStore(t, map[string]string{"simplek8s/keep": "x"}, false)
	if noCfg.verifyCandidate("/dev/fake") {
		t.Fatal("candidate without bootloader config must not verify")
	}

	// Mount succeeds, then verification fails, then retry find fails too.
	calls := 0
	s2 := NewPhysicalStore(PhysicalStoreConfig{
		DevRoot: t.TempDir(), MountRoot: t.TempDir(), WorkDir: t.TempDir(),
		Blkid: func(args ...string) (string, error) {
			calls++
			if calls == 1 {
				return "DEVNAME=\"/dev/a\"\nLABEL=\"boot\"", nil
			}
			return "", errors.New("device gone")
		},
		Mount: func(device, target, fstype string) error {
			if device == "/dev/a" {
				return nil // verify fails: empty target
			}
			return errFakeMount
		},
		Unmount: func(string) error { return nil },
		Log:     discardLogger{},
	})
	// First call verifies empty mount (fails) -> no verifying device; then
	// call directly with fail after valid verification is hard, so just
	// exercise the no-verifying path here.
	if _, _, err := s2.mountedBoot(context.Background()); err == nil {
		t.Fatal("want mountedBoot failure")
	}
}

func TestMountDeviceAndUnmountErrors(t *testing.T) {
	base := t.TempDir()
	blocker := filepath.Join(base, "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := NewPhysicalStore(PhysicalStoreConfig{
		DevRoot: base, MountRoot: filepath.Join(blocker, "mounts"), WorkDir: base,
		Mount:   func(string, string, string) error { return nil },
		Unmount: func(string) error { return nil }, Log: discardLogger{},
	})
	if _, _, err := s.mountDevice("/dev/a"); err == nil {
		t.Fatal("want mount root mkdir error")
	}

	// Unmount errors are logged and the mountpoint still removed.
	unmountErr := errors.New("busy")
	s2 := NewPhysicalStore(PhysicalStoreConfig{
		DevRoot: base, MountRoot: t.TempDir(), WorkDir: base,
		Mount:   func(string, string, string) error { return nil },
		Unmount: func(string) error { return unmountErr },
		Log:     discardLogger{},
	})
	target, cleanup, err := s2.mountDevice("/dev/a")
	if err != nil {
		t.Fatalf("mountDevice: %v", err)
	}
	cleanup()
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("mountpoint not removed after unmount error: %v", err)
	}

	// Mount failure cleans up the created mountpoint.
	_, _, err = NewPhysicalStore(PhysicalStoreConfig{
		DevRoot: base, MountRoot: t.TempDir(), WorkDir: base,
		Mount:   func(string, string, string) error { return errFakeMount },
		Unmount: func(string) error { return nil }, Log: discardLogger{},
	}).mountDevice("/dev/a")
	if err == nil {
		t.Fatal("want mount error")
	}
}

func TestBlkidParsingExtrasAndRealSeams(t *testing.T) {
	out := "\nNOEQUALS\nPARTLABEL=\"boot\"\nLABEL=\"boot\"\nDEVNAME=\"/dev/a\"\nLABEL=\"root\"\nDEVNAME=\"/dev/b\"\nPARTLABEL=\"boot\"\n"
	got := parseBlkidCandidates(out)
	if len(got) != 1 || got[0] != "/dev/b" {
		t.Fatalf("parseBlkidCandidates = %v, want [/dev/b]", got)
	}
	if dev, ok := parseBlkid("junk\nDEVNAME=\"/dev/x\"\nLABEL=\"other\"\nDEVNAME=\"/dev/y\"\nLABEL=\"boot\"\n"); !ok || dev != "/dev/y" {
		t.Fatalf("parseBlkid = %q, %v", dev, ok)
	}
	if dev, ok := parseBlkid("junk\nDEVNAME=\"/dev/x\"\nLABEL=\"\""); ok || dev != "" {
		t.Fatalf("parseBlkid empty label = %q, %v", dev, ok)
	}
	if isSymlink(filepath.Join(t.TempDir(), "missing")) {
		t.Fatal("missing path must not be a symlink")
	}
	if canon := canonicalKey("/dev/../dev/a"); canon != "/dev/a" {
		t.Fatalf("canonicalKey = %q", canon)
	}

	// default seams return errors deterministically on invalid targets.
	if err := defaultMount("/dev/does-not-exist-simplek8s", t.TempDir(), "vfat"); err == nil {
		t.Fatal("defaultMount should fail for missing device")
	}
	if err := defaultUnmount(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("defaultUnmount should fail for missing target")
	}
	if _, err := realBlkid("--definitely-not-a-valid-flag"); err == nil {
		t.Fatal("realBlkid should fail on invalid flag")
	}
	dl := discardLogger{}
	dl.Debug("d")
	dl.Info("i")
	dl.Warn("w")
}
