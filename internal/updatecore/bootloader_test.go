package updatecore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeRel(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func readRel(t *testing.T, root, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestDetectBootloader(t *testing.T) {
	root := t.TempDir()
	writeRel(t, root, grubConfigRel, "set default=0\n")
	writeRel(t, root, syslinuxConfigRel, "DEFAULT old\n")
	writeRel(t, root, rpiConfigRel, "kernel=old\n")
	if got, err := DetectBootloader(root); err != nil || got != BootloaderGrub {
		t.Fatalf("DetectBootloader = %q, %v; want grub (wins when all three)", got, err)
	}

	rootSys := t.TempDir()
	writeRel(t, rootSys, syslinuxConfigRel, "DEFAULT old\n")
	writeRel(t, rootSys, rpiConfigRel, "kernel=old\n")
	if got, err := DetectBootloader(rootSys); err != nil || got != BootloaderSyslinux {
		t.Fatalf("DetectBootloader = %q, %v; want syslinux (legacy, wins over rpi)", got, err)
	}

	root2 := t.TempDir()
	writeRel(t, root2, rpiConfigRel, "kernel=old\n")
	if got, err := DetectBootloader(root2); err != nil || got != BootloaderRpi {
		t.Fatalf("DetectBootloader = %q, %v; want rpi", got, err)
	}

	root3 := t.TempDir()
	if _, err := DetectBootloader(root3); err == nil {
		t.Fatal("DetectBootloader = no error, want error (no config)")
	}
}

func TestSyslinuxSetAndGetDefaultReplacesExistingDefault(t *testing.T) {
	root := t.TempDir()
	orig := "TIMEOUT 20\nDEFAULT old\n\nLABEL old\n KERNEL old.kernel\n"
	writeRel(t, root, syslinuxConfigRel, orig)

	newKernel := "simplek8s/simplek8s.202601010000.x86-64.efi"
	if err := SetBootloaderDefault(BootloaderSyslinux, root, newKernel, "/"); err != nil {
		t.Fatal(err)
	}
	got := readRel(t, root, syslinuxConfigRel)

	base := kernelBasename(newKernel)
	if !strings.Contains(got, "DEFAULT "+base) {
		t.Fatalf("config missing DEFAULT %s:\n%s", base, got)
	}
	// The old DEFAULT value is gone; other lines preserved.
	if strings.Contains(got, "DEFAULT old\n") {
		t.Fatalf("old DEFAULT not replaced:\n%s", got)
	}
	if !strings.Contains(got, "TIMEOUT 20\n") || !strings.Contains(got, "LABEL old\n") {
		t.Fatalf("unrelated lines not preserved:\n%s", got)
	}

	if def := GetBootloaderDefault(BootloaderSyslinux, root); def != newKernel {
		t.Fatalf("GetBootloaderDefault = %q, want %q", def, newKernel)
	}
}

func TestSyslinuxSetDefaultAddsMissingLabel(t *testing.T) {
	root := t.TempDir()
	writeRel(t, root, syslinuxConfigRel, "TIMEOUT 20\nDEFAULT old\n")
	newKernel := "simplek8s/simplek8s.202601010000.x86-64.efi"
	if err := SetBootloaderDefault(BootloaderSyslinux, root, newKernel, "/"); err != nil {
		t.Fatal(err)
	}
	got := readRel(t, root, syslinuxConfigRel)
	base := kernelBasename(newKernel)
	if !strings.Contains(got, "LABEL "+base) || !strings.Contains(got, " KERNEL "+newKernel) {
		t.Fatalf("missing LABEL/KERNEL entry:\n%s", got)
	}
	if def := GetBootloaderDefault(BootloaderSyslinux, root); def != newKernel {
		t.Fatalf("GetBootloaderDefault = %q, want %q", def, newKernel)
	}
}

func TestSyslinuxNewLabelSingleInitrdLine(t *testing.T) {
	cases := []struct {
		name  string
		intel bool
		amd   bool
		want  string
	}{
		{"both", true, true, " INITRD /intel-ucode.img,/amd-ucode.img\n"},
		{"intel only", true, false, " INITRD /intel-ucode.img\n"},
		{"amd only", false, true, " INITRD /amd-ucode.img\n"},
		{"none", false, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeRel(t, root, syslinuxConfigRel, "TIMEOUT 20\nDEFAULT old\n")
			if tc.intel {
				writeRel(t, root, "intel-ucode.img", "intel")
			}
			if tc.amd {
				writeRel(t, root, "amd-ucode.img", "amd")
			}
			newKernel := "/simplek8s/simplek8s.202601010000.x86-64.efi"
			if err := SetBootloaderDefault(BootloaderSyslinux, root, newKernel, "/"); err != nil {
				t.Fatal(err)
			}
			got := readRel(t, root, syslinuxConfigRel)
			if tc.want == "" {
				if strings.Contains(got, "INITRD") {
					t.Fatalf("unexpected INITRD line:\n%s", got)
				}
				return
			}
			if n := strings.Count(got, "INITRD"); n != 1 {
				t.Fatalf("INITRD line count = %d, want 1:\n%s", n, got)
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("missing %q:\n%s", tc.want, got)
			}
		})
	}
}

func TestRpiSetAndGetDefault(t *testing.T) {
	root := t.TempDir()
	writeRel(t, root, rpiConfigRel, "boot_delay=1\nkernel=old.kernel\n")
	newKernel := "simplek8s/simplek8s.202601010000.aarch64.efi"
	if err := SetBootloaderDefault(BootloaderRpi, root, newKernel, "/"); err != nil {
		t.Fatal(err)
	}
	got := readRel(t, root, rpiConfigRel)
	if !strings.Contains(got, "kernel="+newKernel) || strings.Contains(got, "kernel=old.kernel") {
		t.Fatalf("rpi kernel line not updated:\n%s", got)
	}
	if !strings.Contains(got, "boot_delay=1") {
		t.Fatalf("rpi unrelated line not preserved:\n%s", got)
	}
	if def := GetBootloaderDefault(BootloaderRpi, root); def != newKernel {
		t.Fatalf("GetBootloaderDefault = %q, want %q", def, newKernel)
	}
}

func TestAutoBootloaderResolvesByDetection(t *testing.T) {
	root := t.TempDir()
	writeRel(t, root, rpiConfigRel, "kernel=old.kernel\n")
	newKernel := "simplek8s/simplek8s.202601010000.aarch64.efi"
	if err := SetBootloaderDefault(BootloaderAuto, root, newKernel, "/"); err != nil {
		t.Fatal(err)
	}
	if def := GetBootloaderDefault(BootloaderAuto, root); def != newKernel {
		t.Fatalf("GetBootloaderDefault(auto) = %q, want %q", def, newKernel)
	}
}

func TestKernelBasename(t *testing.T) {
	if got := kernelBasename("simplek8s/simplek8s.202601010000.x86-64.efi"); got != "simplek8s.202601010000.x86-64" {
		t.Fatalf("kernelBasename = %q", got)
	}
}

// PLAN.md §3.9 reference fixture: the distro's initial entry plus one
// staged by the controller.
const pruneSample = `DEFAULT simplek8s.202609061935.x86-64

LABEL simplek8s.202608291203.x86-64
 KERNEL /simplek8s/simplek8s.202608291203.x86-64.efi
 #APPEND log_buf_len=5M printk.devkmsg=on systemd.debug-shell=1 debug

LABEL simplek8s.202609061935.x86-64
 KERNEL /simplek8s/simplek8s.202609061935.x86-64.efi

`

func TestPruneSyslinuxEntries(t *testing.T) {
	gone := func(base string) bool {
		return base == "simplek8s.202608291203.x86-64.efi"
	}
	got, n := pruneSyslinuxEntries(pruneSample, "simplek8s.202609061935.x86-64", "x86-64", gone)
	if n != 1 {
		t.Fatalf("pruned = %d, want 1", n)
	}
	want := `DEFAULT simplek8s.202609061935.x86-64

LABEL simplek8s.202609061935.x86-64
 KERNEL /simplek8s/simplek8s.202609061935.x86-64.efi

`
	if got != want {
		t.Fatalf("rewritten config:\n%q\nwant:\n%q", got, want)
	}
}

func TestPruneSyslinuxEntriesGuards(t *testing.T) {
	never := func(string) bool { return false }
	// Nothing gone: byte-identical, including the DOC header.
	doc := "# distro documentation header\n# kept verbatim\n" + pruneSample
	if got, n := pruneSyslinuxEntries(doc, "simplek8s.202609061935.x86-64", "x86-64", never); n != 0 || got != doc {
		t.Fatalf("no-op rewrite: n=%d identical=%v", n, got == doc)
	}
	// DEFAULT block is never pruned even when its file is gone.
	always := func(string) bool { return true }
	got, n := pruneSyslinuxEntries(pruneSample, "simplek8s.202609061935.x86-64", "x86-64", always)
	if n != 1 {
		t.Fatalf("pruned = %d, want 1 (DEFAULT spared)", n)
	}
	if !strings.Contains(got, "LABEL simplek8s.202609061935.x86-64") {
		t.Fatal("DEFAULT block must survive")
	}
	// Foreign entries are never touched, file present or not.
	foreign := "DEFAULT recovery\n\nLABEL recovery\n KERNEL /recovery/vmlinuz\n\nLABEL ours\n KERNEL /simplek8s/simplek8s.1.x86-64.efi\n"
	got, n = pruneSyslinuxEntries(foreign, "recovery", "x86-64", always)
	if n != 1 {
		t.Fatalf("pruned = %d, want 1 (foreign spared)", n)
	}
	if !strings.Contains(got, "LABEL recovery") {
		t.Fatal("foreign block must survive")
	}
	// Foreign-FLAVOR entries are never touched either (PLAN.md §3.12).
	otherarch := "DEFAULT ours\n\nLABEL rpi\n KERNEL /simplek8s/simplek8s.1.rpi4.efi\n\nLABEL ours\n KERNEL /simplek8s/simplek8s.1.x86-64.efi\n"
	if _, n := pruneSyslinuxEntries(otherarch, "other", "x86-64", always); n != 1 {
		t.Fatalf("pruned = %d, want 1 (foreign flavor spared, ours pruned)", n)
	}
	// Blocks without a KERNEL line are never touched.
	nokern := "DEFAULT ours\n\nLABEL odd\n APPEND console=ttyS0\n\nLABEL ours\n KERNEL /simplek8s/simplek8s.1.x86-64.efi\n"
	if _, n := pruneSyslinuxEntries(nokern, "other", "x86-64", always); n != 1 {
		t.Fatalf("pruned = %d, want 1 (KERNEL-less spared, ours pruned)", n)
	}
}

func TestPruneSyslinuxFileEndToEnd(t *testing.T) {
	root := t.TempDir()
	dir := "simplek8s"
	writeRel(t, root, "syslinux/syslinux.cfg", pruneSample)
	// Only the old kernel file is gone; the default's file exists.
	writeRel(t, root, "simplek8s/simplek8s.202609061935.x86-64.efi", "kernel")
	pruneSyslinuxFile(root, dir, "x86-64", discardLogger{})
	cfg := readRel(t, root, "syslinux/syslinux.cfg")
	if strings.Contains(cfg, "LABEL simplek8s.202608291203.x86-64") {
		t.Fatal("stale entry must be pruned")
	}
	if !strings.Contains(cfg, "LABEL simplek8s.202609061935.x86-64") {
		t.Fatal("DEFAULT entry must survive")
	}
	// Non-syslinux partition (no config): silent no-op.
	pruneSyslinuxFile(t.TempDir(), dir, "x86-64", discardLogger{})
}

// GRUB fixtures mirror the distro's grub/grub.cfg: a named default, one
// entry per staged kernel, and the Secure Boot MOK enroll entry last.
const grubSample = `set default=simplek8s.202609061935.x86-64
set timeout=5

menuentry "SimpleK8s 202608291203 x86-64" --id simplek8s.202608291203.x86-64 {
	linux /simplek8s/simplek8s.202608291203.x86-64.efi
	initrd /intel-ucode.img /amd-ucode.img
}

menuentry "SimpleK8s 202609061935 x86-64" --id simplek8s.202609061935.x86-64 {
	linux /simplek8s/simplek8s.202609061935.x86-64.efi
	initrd /intel-ucode.img /amd-ucode.img
}

if [ "$grub_platform" = "efi" ]; then
menuentry "Enroll MOK key (first boot with Secure Boot)" {
	chainloader /EFI/BOOT/mmx64.efi
}
fi
`

func TestGrubSetAndGetDefaultReplacesExistingDefault(t *testing.T) {
	root := t.TempDir()
	writeRel(t, root, grubConfigRel, grubSample)

	newKernel := "simplek8s/simplek8s.202601010000.x86-64.efi"
	if err := SetBootloaderDefault(BootloaderGrub, root, "/"+newKernel, "/"); err != nil {
		t.Fatal(err)
	}
	got := readRel(t, root, grubConfigRel)

	base := kernelBasename("/" + newKernel)
	if !strings.Contains(got, "set default="+base) {
		t.Fatalf("config missing set default=%s:\n%s", base, got)
	}
	if strings.Contains(got, "set default=simplek8s.202609061935.x86-64\n") {
		t.Fatalf("old default not replaced:\n%s", got)
	}
	// Unrelated content preserved: timeout, old entries, MOK entry.
	for _, want := range []string{
		"set timeout=5",
		`--id simplek8s.202608291203.x86-64`,
		"chainloader /EFI/BOOT/mmx64.efi",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("unrelated line %q not preserved:\n%s", want, got)
		}
	}
	// New entry goes FIRST (newest first); the MOK entry stays last.
	if iNew, iOld := strings.Index(got, "--id "+base), strings.Index(got, "--id simplek8s.202608291203.x86-64"); iNew > iOld {
		t.Fatalf("new entry must precede older entries:\n%s", got)
	}
	if strings.Index(got, "--id "+base) > strings.Index(got, "grub_platform") {
		t.Fatalf("new entry must precede the MOK guard:\n%s", got)
	}

	if def := GetBootloaderDefault(BootloaderGrub, root); def != "/"+newKernel {
		t.Fatalf("GetBootloaderDefault = %q, want %q", def, "/"+newKernel)
	}
}

func TestGrubSetDefaultKeepsExistingEntry(t *testing.T) {
	root := t.TempDir()
	writeRel(t, root, grubConfigRel, grubSample)

	// Re-point at an already-listed kernel: no new block, just default.
	want := "/simplek8s/simplek8s.202608291203.x86-64.efi"
	if err := SetBootloaderDefault(BootloaderGrub, root, want, "/"); err != nil {
		t.Fatal(err)
	}
	got := readRel(t, root, grubConfigRel)
	if n := strings.Count(got, "menuentry"); n != 3 {
		t.Fatalf("menuentry count = %d, want 3 (no duplicate added):\n%s", n, got)
	}
	if def := GetBootloaderDefault(BootloaderGrub, root); def != want {
		t.Fatalf("GetBootloaderDefault = %q, want %q", def, want)
	}
}

func TestGrubNewEntryIncludesMicrocode(t *testing.T) {
	cases := []struct {
		name  string
		intel bool
		amd   bool
		rel   string
		want  string
	}{
		{"both", true, true, "/", "\tinitrd /intel-ucode.img /amd-ucode.img\n"},
		{"intel only", true, false, "/", "\tinitrd /intel-ucode.img\n"},
		{"amd only", false, true, "/", "\tinitrd /amd-ucode.img\n"},
		{"none", false, false, "/", ""},
		{"empty relUcode defaults to root", true, true, "", "\tinitrd /intel-ucode.img /amd-ucode.img\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeRel(t, root, grubConfigRel, grubSample)
			if tc.intel {
				writeRel(t, root, "intel-ucode.img", "intel")
			}
			if tc.amd {
				writeRel(t, root, "amd-ucode.img", "amd")
			}
			newKernel := "/simplek8s/simplek8s.202601010000.x86-64.efi"
			if err := SetBootloaderDefault(BootloaderGrub, root, newKernel, tc.rel); err != nil {
				t.Fatal(err)
			}
			got := readRel(t, root, grubConfigRel)
			base := kernelBasename(newKernel)
			marker := "--id " + base
			idx := strings.Index(got, marker)
			if idx < 0 {
				t.Fatalf("new entry missing:\n%s", got)
			}
			start := strings.LastIndex(got[:idx], "menuentry")
			end := strings.Index(got[idx:], "\n}")
			if start < 0 || end < 0 {
				t.Fatalf("malformed new entry:\n%s", got)
			}
			block := got[start : idx+end+2]
			if tc.want == "" {
				if strings.Contains(block, "initrd") {
					t.Fatalf("unexpected initrd in new entry:\n%s", block)
				}
				return
			}
			if !strings.Contains(block, tc.want) {
				t.Fatalf("missing %q in new entry:\n%s", tc.want, block)
			}
		})
	}
}

func TestGrubNumericDefaultCompat(t *testing.T) {
	root := t.TempDir()
	// Legacy template form: numeric default, entries without --id.
	writeRel(t, root, grubConfigRel, `set default=0
set timeout=5

menuentry "SimpleK8s 202608291203 x86-64" {
	linux /simplek8s/simplek8s.202608291203.x86-64.efi
}

menuentry "SimpleK8s 202609061935 x86-64" {
	linux /simplek8s/simplek8s.202609061935.x86-64.efi
}
`)
	if def := GetBootloaderDefault(BootloaderGrub, root); def != "/simplek8s/simplek8s.202608291203.x86-64.efi" {
		t.Fatalf("numeric GetBootloaderDefault = %q, want first entry", def)
	}
	// Writing normalizes to the named form.
	if err := SetBootloaderDefault(BootloaderGrub, root, "/simplek8s/simplek8s.202609061935.x86-64.efi", "/"); err != nil {
		t.Fatal(err)
	}
	got := readRel(t, root, grubConfigRel)
	if !strings.Contains(got, "set default=simplek8s.202609061935.x86-64") {
		t.Fatalf("default not normalized to --id form:\n%s", got)
	}
}

func TestGrubNewEntryReferencesKernelOpts(t *testing.T) {
	root := t.TempDir()
	writeRel(t, root, grubConfigRel, grubSample)

	newKernel := "/simplek8s/simplek8s.202601010000.x86-64.efi"
	if err := SetBootloaderDefault(BootloaderGrub, root, newKernel, "/"); err != nil {
		t.Fatal(err)
	}
	got := readRel(t, root, grubConfigRel)
	if !strings.Contains(got, "\tlinux "+newKernel+" ${kernel_opts}") {
		t.Fatalf("new entry must reference ${kernel_opts}:\n%s", got)
	}
	// Declared once, empty (behavior-neutral), before the default.
	if n := strings.Count(got, "set kernel_opts="); n != 1 {
		t.Fatalf("set kernel_opts count = %d, want 1:\n%s", n, got)
	}
	if !strings.Contains(got, "set kernel_opts=\"\"") {
		t.Fatalf("missing declaration must default to empty:\n%s", got)
	}
	if strings.Index(got, "set kernel_opts=") > strings.Index(got, "set default=") {
		t.Fatalf("declaration must precede the default:\n%s", got)
	}
	// The default still resolves to the bare kernel path.
	if def := GetBootloaderDefault(BootloaderGrub, root); def != newKernel {
		t.Fatalf("GetBootloaderDefault = %q, want %q", def, newKernel)
	}
}

func TestGrubKernelOptsPreservedVerbatim(t *testing.T) {
	root := t.TempDir()
	withOpts := strings.Replace(grubSample,
		"set timeout=5",
		"set timeout=5\nset kernel_opts=\"console=tty1 console=ttyS0\"",
		1)
	writeRel(t, root, grubConfigRel, withOpts)

	// Re-point twice: the operator line must survive untouched, and
	// no second declaration may appear.
	for _, want := range []string{
		"/simplek8s/simplek8s.202608291203.x86-64.efi",
		"/simplek8s/simplek8s.202601010000.x86-64.efi",
	} {
		if err := SetBootloaderDefault(BootloaderGrub, root, want, "/"); err != nil {
			t.Fatal(err)
		}
	}
	got := readRel(t, root, grubConfigRel)
	if n := strings.Count(got, "set kernel_opts="); n != 1 {
		t.Fatalf("set kernel_opts count = %d, want 1:\n%s", n, got)
	}
	if !strings.Contains(got, `set kernel_opts="console=tty1 console=ttyS0"`) {
		t.Fatalf("operator value rewritten:\n%s", got)
	}
}

func TestPruneGrubEntries(t *testing.T) {
	gone := func(base string) bool {
		return base == "simplek8s.202608291203.x86-64.efi"
	}
	got, n := pruneGrubEntries(grubSample, "simplek8s.202609061935.x86-64", "x86-64", gone)
	if n != 1 {
		t.Fatalf("pruned = %d, want 1", n)
	}
	if strings.Contains(got, "--id simplek8s.202608291203.x86-64") {
		t.Fatalf("stale entry must be pruned:\n%s", got)
	}
	for _, want := range []string{
		"set default=simplek8s.202609061935.x86-64",
		"--id simplek8s.202609061935.x86-64",
		"chainloader /EFI/BOOT/mmx64.efi",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("line %q must survive:\n%s", want, got)
		}
	}
}

func TestPruneGrubEntriesGuards(t *testing.T) {
	never := func(string) bool { return false }
	// Nothing gone: byte-identical, including the DOC header.
	doc := "# distro documentation header\n# kept verbatim\n" + grubSample
	if got, n := pruneGrubEntries(doc, "simplek8s.202609061935.x86-64", "x86-64", never); n != 0 || got != doc {
		t.Fatalf("no-op rewrite: n=%d identical=%v", n, got == doc)
	}
	// DEFAULT block is never pruned even when its file is gone.
	always := func(string) bool { return true }
	got, n := pruneGrubEntries(grubSample, "simplek8s.202609061935.x86-64", "x86-64", always)
	if n != 1 {
		t.Fatalf("pruned = %d, want 1 (DEFAULT spared)", n)
	}
	if !strings.Contains(got, "--id simplek8s.202609061935.x86-64") {
		t.Fatal("DEFAULT block must survive")
	}
	// MOK/foreign entries are never touched, file present or not.
	if !strings.Contains(got, "Enroll MOK") {
		t.Fatal("MOK entry must survive")
	}
	// Foreign-FLAVOR entries are never touched either (PLAN.md §3.12).
	otherarch := "set default=other\n\nmenuentry \"rpi\" --id rpi {\n\tlinux /simplek8s/simplek8s.1.rpi4.efi\n}\n\nmenuentry \"ours\" --id ours {\n\tlinux /simplek8s/simplek8s.1.x86-64.efi\n}\n"
	if _, n := pruneGrubEntries(otherarch, "other", "x86-64", always); n != 1 {
		t.Fatalf("pruned = %d, want 1 (foreign flavor spared, ours pruned)", n)
	}
	// Entries without a linux line are never touched.
	nokern := "set default=other\n\nmenuentry \"odd\" --id odd {\n\tchainloader /EFI/BOOT/mmx64.efi\n}\n\nmenuentry \"ours\" --id ours {\n\tlinux /simplek8s/simplek8s.1.x86-64.efi\n}\n"
	if _, n := pruneGrubEntries(nokern, "other", "x86-64", always); n != 1 {
		t.Fatalf("pruned = %d, want 1 (linux-less spared, ours pruned)", n)
	}
}

func TestPruneGrubFileEndToEnd(t *testing.T) {
	root := t.TempDir()
	dir := "simplek8s"
	writeRel(t, root, "grub/grub.cfg", grubSample)
	// Only the old kernel file is gone; the default's file exists.
	writeRel(t, root, "simplek8s/simplek8s.202609061935.x86-64.efi", "kernel")
	pruneGrubFile(root, dir, "x86-64", discardLogger{})
	cfg := readRel(t, root, "grub/grub.cfg")
	if strings.Contains(cfg, "--id simplek8s.202608291203.x86-64") {
		t.Fatal("stale entry must be pruned")
	}
	if !strings.Contains(cfg, "--id simplek8s.202609061935.x86-64") {
		t.Fatal("DEFAULT entry must survive")
	}
	// Non-grub partition (no config): silent no-op.
	pruneGrubFile(t.TempDir(), dir, "x86-64", discardLogger{})
}

func TestAutoGrubResolvesByDetection(t *testing.T) {
	root := t.TempDir()
	writeRel(t, root, grubConfigRel, grubSample)
	newKernel := "/simplek8s/simplek8s.202601010000.x86-64.efi"
	if err := SetBootloaderDefault(BootloaderAuto, root, newKernel, "/"); err != nil {
		t.Fatal(err)
	}
	if def := GetBootloaderDefault(BootloaderAuto, root); def != newKernel {
		t.Fatalf("GetBootloaderDefault(auto) = %q, want %q", def, newKernel)
	}
}
