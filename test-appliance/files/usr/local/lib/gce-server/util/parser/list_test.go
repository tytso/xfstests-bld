package parser

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseKernelVersion(t *testing.T) {
	valid := []struct {
		raw      string
		want     KernelVersion
		wantCode int
	}{
		{"6.19.0-rc1-00005-gabcdef", KernelVersion{6, 19, 0}, (6 << 16) + (19 << 8)},
		{"6.12.7-standalone", KernelVersion{6, 12, 7}, (6 << 16) + (12 << 8) + 7},
		{"6.6.102+", KernelVersion{6, 6, 102}, (6 << 16) + (6 << 8) + 102},
		{"6.1.300", KernelVersion{6, 1, 300}, (6 << 16) + (1 << 8) + 255},
		{"v6.19-rc2-5-gabcdef", KernelVersion{6, 19, 0}, (6 << 16) + (19 << 8)},
		{"v6.19", KernelVersion{6, 19, 0}, (6 << 16) + (19 << 8)},
		{"V7.0-rc1", KernelVersion{7, 0, 0}, 7 << 16},
		{"6.12", KernelVersion{6, 12, 0}, (6 << 16) + (12 << 8)},
		{"1:6.12.0-1", KernelVersion{6, 12, 0}, (6 << 16) + (12 << 8)},
		{"2:6.19~rc1", KernelVersion{6, 19, 0}, (6 << 16) + (19 << 8)},
		{"6.08.09", KernelVersion{6, 8, 9}, (6 << 16) + (8 << 8) + 9},
		{"  6.19.0  ", KernelVersion{6, 19, 0}, (6 << 16) + (19 << 8)},
	}
	for _, tc := range valid {
		got, ok := ParseKernelVersion(tc.raw)
		if !ok {
			t.Errorf("ParseKernelVersion(%q) returned ok=false, want %+v", tc.raw, tc.want)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseKernelVersion(%q) = %+v, want %+v", tc.raw, got, tc.want)
		}
		if got.Code() != tc.wantCode {
			t.Errorf("ParseKernelVersion(%q).Code() = %d, want %d", tc.raw, got.Code(), tc.wantCode)
		}
	}

	invalid := []string{
		"",
		"   ",
		"next-20261205",
		"ext4_for_linus-123-gabcdef",
		"unknown_kernel_version",
		"6",
		"v6",
		"abc:6.19.0",
		"1:next-20261205",
	}
	for _, raw := range invalid {
		if got, ok := ParseKernelVersion(raw); ok {
			t.Errorf("ParseKernelVersion(%q) = (%+v, true), want ok=false", raw, got)
		}
	}
}

func TestCanonicalArch(t *testing.T) {
	valid := []struct {
		raw      string
		wantArch string
		wantBits int
	}{
		{"amd64", "amd64", 64},
		{"x86_64", "amd64", 64},
		{"X86_64", "amd64", 64},
		{"x86-64", "amd64", 64},
		{"arm64", "arm64", 64},
		{"aarch64", "arm64", 64},
		{"i386", "i386", 32},
		{"i486", "i386", 32},
		{"i586", "i386", 32},
		{"i686", "i386", 32},
		{"riscv64", "riscv64", 64},
		{"ppc64le", "ppc64el", 64},
		{"ppc64el", "ppc64el", 64},
		{"ppc64", "ppc64", 64},
		{"s390x", "s390x", 64},
		{"armv7l", "arm", 32},
		{"armhf", "arm", 32},
		{"riscv32", "riscv32", 32},
	}
	for _, tc := range valid {
		arch, bits, ok := CanonicalArch(tc.raw)
		if !ok || arch != tc.wantArch || bits != tc.wantBits {
			t.Errorf("CanonicalArch(%q) = (%q, %d, %v), want (%q, %d, true)",
				tc.raw, arch, bits, ok, tc.wantArch, tc.wantBits)
		}
	}

	for _, raw := range []string{"", "x86", "mips", "sparc"} {
		if arch, bits, ok := CanonicalArch(raw); ok {
			t.Errorf("CanonicalArch(%q) = (%q, %d, true), want ok=false", raw, arch, bits)
		}
	}
}

func setupConditionalXfsRoot(t *testing.T) string {
	t.Helper()
	root := setupFakeXfsRootWithGroups(t)
	ext4Dir := filepath.Join(root, "fs", "ext4", "cfg")

	for _, name := range []string{"64k", "arm64_only", "i386_only", "legacy_only", "linux", "unix", "i386"} {
		if err := os.WriteFile(filepath.Join(ext4Dir, name), []byte("# cfg\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(ext4Dir, "base.inc"), []byte("4k\n1k\n"), 0644); err != nil {
		t.Fatal(err)
	}
	allList := strings.Join([]string{
		"// Base configs via include",
		`#include "base.inc"`,
		"/* block comment",
		"   spanning lines */",
		"#if LINUX_VERSION_CODE >= KERNEL_VERSION(6,19,0) && BITS_PER_LONG == 64",
		"  64k // inline comment",
		"#endif",
		"#ifdef ARCH_ARM64",
		"arm64_only",
		"#elif defined(ARCH_I386)",
		"i386_only",
		"#endif",
		"#if defined(LINUX_VERSION_CODE) && LINUX_VERSION_CODE < KERNEL_VERSION(6,10,0)",
		"legacy_only",
		"#endif",
	}, "\n") // intentionally omit trailing newline
	if err := os.WriteFile(filepath.Join(ext4Dir, "all.list"), []byte(allList), 0644); err != nil {
		t.Fatal(err)
	}

	// Conditional-only list: empty when kernel < 6.19 or unknown.
	onlyNew := "#if LINUX_VERSION_CODE >= KERNEL_VERSION(6,19,0) && BITS_PER_LONG == 64\n64k\n#endif\n"
	if err := os.WriteFile(filepath.Join(ext4Dir, "only_new.list"), []byte(onlyNew), 0644); err != nil {
		t.Fatal(err)
	}

	// Transitive conditional via #include.
	if err := os.WriteFile(filepath.Join(ext4Dir, "cond.inc"), []byte(onlyNew), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ext4Dir, "via_inc.list"), []byte("#include \"cond.inc\"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Unconditionally empty list containing commented-out #if.
	fakeCond := "// #if LINUX_VERSION_CODE >= KERNEL_VERSION(6,19,0)\n/* #ifdef ARCH_AMD64 */\n"
	if err := os.WriteFile(filepath.Join(ext4Dir, "fake_cond.list"), []byte(fakeCond), 0644); err != nil {
		t.Fatal(err)
	}

	// Names that would be expanded without -undef.
	if err := os.WriteFile(filepath.Join(ext4Dir, "builtins.list"), []byte("linux\nunix\ni386\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Malformed directive, unclosed #if, nonexistent config, invalid token.
	if err := os.WriteFile(filepath.Join(ext4Dir, "bad_hash.list"), []byte("# shell comment\n4k\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ext4Dir, "unclosed.list"), []byte("#if 1\n4k\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ext4Dir, "missing_entry.list"), []byte("4k\ndoes_not_exist\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ext4Dir, "bad_token.list"), []byte("4k\n../escape\n"), 0644); err != nil {
		t.Fatal(err)
	}

	return root
}

func TestCmdWithOptionsVersionAndArchConditionals(t *testing.T) {
	restore := SetXfsPath(setupConditionalXfsRoot(t))
	defer restore()

	cases := []struct {
		name     string
		cmd      string
		opts     Options
		wantCfgs []string
		wantWarn bool
	}{
		{
			name:     "6.18 amd64 default full",
			cmd:      "ltm full",
			opts:     Options{KernelVersion: "6.18.4", KernelArch: "amd64"},
			wantCfgs: []string{"4k", "1k"},
		},
		{
			name:     "6.19-rc1 amd64 default full",
			cmd:      "ltm full",
			opts:     Options{KernelVersion: "v6.19-rc1-5-gabcdef", KernelArch: "x86_64"},
			wantCfgs: []string{"4k", "1k", "64k"},
		},
		{
			name:     "6.19.0 arm64 explicit all",
			cmd:      "ltm -c ext4/all",
			opts:     Options{KernelVersion: "6.19.0", KernelArch: "aarch64"},
			wantCfgs: []string{"4k", "1k", "64k", "arm64_only"},
		},
		{
			name:     "6.19.0 i386 excludes 64k and includes i386_only",
			cmd:      "ltm -c all",
			opts:     Options{KernelVersion: "6.19.0", KernelArch: "i686"},
			wantCfgs: []string{"4k", "1k", "i386_only"},
		},
		{
			name:     "6.6.100 amd64 includes legacy_only",
			cmd:      "ltm -g auto",
			opts:     Options{KernelVersion: "1:6.6.100-1", KernelArch: "amd64"},
			wantCfgs: []string{"4k", "1k", "legacy_only"},
		},
		{
			name:     "unknown version and arch evaluates conditionals conservatively and warns",
			cmd:      "ltm -c all",
			opts:     Options{},
			wantCfgs: []string{"4k", "1k"},
			wantWarn: true,
		},
		{
			name:     "non-numeric version warns and leaves LINUX_VERSION_CODE undefined",
			cmd:      "ltm -c all",
			opts:     Options{KernelVersion: "next-20261205", KernelArch: "arm64"},
			wantCfgs: []string{"4k", "1k", "arm64_only"},
			wantWarn: true,
		},
		{
			name:     "ambiguous x86 arch warns and leaves BITS_PER_LONG undefined",
			cmd:      "ltm -c all",
			opts:     Options{KernelVersion: "6.19.0", KernelArch: "x86"},
			wantCfgs: []string{"4k", "1k"},
			wantWarn: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var warnings []string
			opts := tc.opts
			opts.Warnf = func(format string, args ...interface{}) {
				warnings = append(warnings, fmt.Sprintf(format, args...))
			}
			_, configs, err := CmdWithOptions(tc.cmd, opts)
			if err != nil {
				t.Fatalf("CmdWithOptions(%q) unexpected error: %v", tc.cmd, err)
			}
			if !reflect.DeepEqual(configs["ext4"], tc.wantCfgs) {
				t.Errorf("configs[ext4] = %v, want %v", configs["ext4"], tc.wantCfgs)
			}
			if tc.wantWarn && len(warnings) == 0 {
				t.Errorf("expected warning for unknown version/arch, got none")
			}
			if !tc.wantWarn && len(warnings) > 0 {
				t.Errorf("unexpected warnings: %v", warnings)
			}
		})
	}
}

func TestCmdWithOptionsAllowConditionalEmptyAndGroupValidation(t *testing.T) {
	restore := SetXfsPath(setupConditionalXfsRoot(t))
	defer restore()

	// Without AllowConditionalEmpty, conditional-only list fails when version unknown.
	if _, _, err := CmdWithOptions("ltm -c ext4/only_new -g quick", Options{KernelArch: "amd64"}); err == nil {
		t.Fatal("expected error for empty conditional list when AllowConditionalEmpty=false")
	}

	// With AllowConditionalEmpty, conditional-only list (direct and via #include) passes
	// when group is valid for ext4.
	for _, cfg := range []string{"ext4/only_new", "ext4/via_inc"} {
		_, _, err := CmdWithOptions("ltm -c "+cfg+" -g quick", Options{
			KernelArch:            "amd64",
			AllowConditionalEmpty: true,
		})
		if err != nil {
			t.Errorf("CmdWithOptions(%s, AllowConditionalEmpty=true) unexpected error: %v", cfg, err)
		}
	}

	// R3 per-FS group validation still catches btrfs-only group on ext4 even when
	// the conditional list expanded to zero configs during pre-validation.
	_, _, err := CmdWithOptions("ltm -c ext4/only_new -g balance", Options{
		KernelArch:            "amd64",
		AllowConditionalEmpty: true,
	})
	if err == nil || !strings.Contains(err.Error(), `test group "balance" has no tests for ext4`) {
		t.Fatalf("expected R3 error for ext4/only_new -g balance, got: %v", err)
	}

	// Truly empty list (with only commented-out #if) is still rejected even with
	// AllowConditionalEmpty=true.
	_, _, err = CmdWithOptions("ltm -c ext4/fake_cond -g quick", Options{
		KernelArch:            "amd64",
		AllowConditionalEmpty: true,
	})
	if err == nil || !strings.Contains(err.Error(), "fake_cond.list is empty") {
		t.Fatalf("expected empty list error for fake_cond.list, got: %v", err)
	}

	// Once the kernel version is known (>= 6.19, 64-bit), only_new expands to 64k.
	_, configs, err := CmdWithOptions("ltm -c ext4/only_new -g quick", Options{
		KernelVersion: "6.19.0",
		KernelArch:    "amd64",
	})
	if err != nil {
		t.Fatalf("unexpected error for ext4/only_new on 6.19 amd64: %v", err)
	}
	if !reflect.DeepEqual(configs["ext4"], []string{"64k"}) {
		t.Fatalf("configs[ext4] = %v, want [64k]", configs["ext4"])
	}
}

func TestCmdWithOptionsUndefAndErrors(t *testing.T) {
	restore := SetXfsPath(setupConditionalXfsRoot(t))
	defer restore()

	_, configs, err := CmdWithOptions("ltm -c ext4/builtins", Options{
		KernelVersion: "6.19.0",
		KernelArch:    "amd64",
	})
	if err != nil {
		t.Fatalf("unexpected error for ext4/builtins: %v", err)
	}
	if !reflect.DeepEqual(configs["ext4"], []string{"linux", "unix", "i386"}) {
		t.Fatalf("configs[ext4] = %v, want [linux unix i386]", configs["ext4"])
	}

	errCases := []struct {
		cmd     string
		wantSub string
	}{
		{"ltm -c ext4/bad_hash", "failed to preprocess ext4/bad_hash.list"},
		{"ltm -c ext4/unclosed", "failed to preprocess ext4/unclosed.list"},
		{"ltm -c ext4/missing_entry", "unknown configuration ext4/does_not_exist"},
		{"ltm -c ext4/bad_token", "invalid entry \"../escape\""},
	}
	for _, tc := range errCases {
		_, _, err := CmdWithOptions(tc.cmd, Options{KernelVersion: "6.19.0", KernelArch: "amd64"})
		if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
			t.Errorf("CmdWithOptions(%q) err = %v, want substring %q", tc.cmd, err, tc.wantSub)
		}
	}

	// Missing cpp binary produces a clear error.
	origCpp := cppPath
	cppPath = "/nonexistent/cpp-binary"
	defer func() { cppPath = origCpp }()
	_, _, err = CmdWithOptions("ltm -c ext4/all", Options{KernelVersion: "6.19.0", KernelArch: "amd64"})
	if err == nil || !strings.Contains(err.Error(), "failed to preprocess ext4/all.list") {
		t.Fatalf("expected missing cpp error, got: %v", err)
	}
}

func TestShippedConfigListsAndExt464k(t *testing.T) {
	shippedRoot, err := filepath.Abs(filepath.Join("..", "..", "..", "..", "..", "..", "root"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(shippedRoot, "fs", "ext4", "cfg", "all.list")); err != nil {
		t.Fatalf("could not locate shipped fs configs at %s: %v", shippedRoot, err)
	}
	restore := SetXfsPath(shippedRoot)
	defer restore()

	listFiles, err := filepath.Glob(filepath.Join(shippedRoot, "fs", "*", "cfg", "*.list"))
	if err != nil {
		t.Fatal(err)
	}
	if len(listFiles) < 20 {
		t.Fatalf("expected at least 20 shipped .list files, found %d", len(listFiles))
	}

	matrix := []Options{
		{KernelVersion: "6.12.0", KernelArch: "amd64"},
		{KernelVersion: "6.18.9", KernelArch: "amd64"},
		{KernelVersion: "6.19.0", KernelArch: "amd64"},
		{KernelVersion: "6.19.0-rc1", KernelArch: "arm64"},
		{KernelVersion: "6.19.0", KernelArch: "i386"},
		{KernelVersion: "7.0.0", KernelArch: "riscv64"},
		{},
	}
	for _, lf := range listFiles {
		fs := filepath.Base(filepath.Dir(filepath.Dir(lf)))
		listName := strings.TrimSuffix(filepath.Base(lf), ".list")
		for _, opts := range matrix {
			_, configs, err := CmdWithOptions(fmt.Sprintf("ltm -c %s/%s", fs, listName), opts)
			if err != nil {
				t.Errorf("shipped %s/%s with %+v failed: %v", fs, listName, opts, err)
				continue
			}
			if len(configs[fs]) == 0 {
				t.Errorf("shipped %s/%s with %+v expanded empty", fs, listName, opts)
			}
		}
	}

	ext4Cases := []struct {
		opts    Options
		want64k bool
	}{
		{Options{KernelVersion: "6.12.7", KernelArch: "amd64"}, false},
		{Options{KernelVersion: "6.18.99", KernelArch: "amd64"}, false},
		{Options{KernelVersion: "6.18.0", KernelArch: "arm64"}, false},
		{Options{KernelVersion: "6.19.0", KernelArch: "i386"}, false},
		{Options{KernelVersion: "6.19.0", KernelArch: "armv7l"}, false},
		{Options{KernelVersion: "", KernelArch: "amd64"}, false},
		{Options{KernelVersion: "6.19.0", KernelArch: ""}, false},
		{Options{KernelVersion: "6.19.0", KernelArch: "x86"}, false},
		{Options{KernelVersion: "6.19.0", KernelArch: "amd64"}, true},
		{Options{KernelVersion: "6.19.0-rc1", KernelArch: "x86_64"}, true},
		{Options{KernelVersion: "v6.19-rc1", KernelArch: "aarch64"}, true},
		{Options{KernelVersion: "7.0.0", KernelArch: "riscv64"}, true},
	}
	for _, tc := range ext4Cases {
		_, configs, err := CmdWithOptions("ltm full", tc.opts)
		if err != nil {
			t.Fatalf("ltm full with %+v failed: %v", tc.opts, err)
		}
		has64k := false
		for _, c := range configs["ext4"] {
			if c == "64k" {
				has64k = true
				break
			}
		}
		if has64k != tc.want64k {
			t.Errorf("ext4/all.list with %+v: has64k=%v, want %v (configs=%v)",
				tc.opts, has64k, tc.want64k, configs["ext4"])
		}
	}
}
