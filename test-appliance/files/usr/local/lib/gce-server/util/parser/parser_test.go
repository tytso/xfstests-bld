package parser

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var ext4cfg = []string{
	"4k",
	"1k",
	"ext3",
	"encrypt",
	"nojournal",
	"ext3conv",
	"adv",
	"dioread_nolock",
	"data_journal",
	"bigalloc",
	"bigalloc_1k",
}

var tests = []struct {
	cmdline   string
	validArgs []string
	configs   map[string][]string
}{
	{
		"ltm smoke",
		[]string{"-g", "quick"},
		map[string][]string{"ext4": {"4k"}},
	},
	{
		"ltm -c ext4/4k -g quick",
		[]string{"-g", "quick"},
		map[string][]string{"ext4": {"4k"}},
	},
	{
		"ltm quick",
		[]string{"quick"},
		map[string][]string{"ext4": ext4cfg},
	},
	{
		"ltm full",
		[]string{"full"},
		map[string][]string{"ext4": ext4cfg},
	},
	{
		"ltm -g auto",
		[]string{"-g", "auto"},
		map[string][]string{"ext4": ext4cfg},
	},
	{
		"ltm -c all",
		[]string{},
		map[string][]string{"ext4": ext4cfg},
	},
	{ // a bare file system name selects its default config
		"ltm -c ext4",
		[]string{},
		map[string][]string{"ext4": {"4k"}},
	},
	{
		"ltm -c ext4/default",
		[]string{},
		map[string][]string{"ext4": {"4k"}},
	},
	{
		"ltm -c xfs/all",
		[]string{},
		map[string][]string{"xfs": {"4k", "1k"}},
	},
	{
		"ltm -c 4k",
		[]string{},
		map[string][]string{"ext4": {"4k"}},
	},
	{
		"ltm -c ext4/4k",
		[]string{},
		map[string][]string{"ext4": {"4k"}},
	},
	{ // "default" is an alias for "4k" on xfs
		"ltm -c ext4/4k,xfs",
		[]string{},
		map[string][]string{"ext4": {"4k"}, "xfs": {"4k"}},
	},
	{
		"ltm -c ext4/4k,xfs/all",
		[]string{},
		map[string][]string{"ext4": {"4k"}, "xfs": {"4k", "1k"}},
	},
	{
		"ltm -c 4k generic/001",
		[]string{"generic/001"},
		map[string][]string{"ext4": {"4k"}},
	},
	{
		"ltm --repo test.git --commit test smoke",
		[]string{"-g", "quick"},
		map[string][]string{"ext4": {"4k"}},
	},
}

func TestParse(t *testing.T) {
	hostname, err := os.Hostname()
	if err != nil {
		t.Error(err)
	}
	if hostname != "xfstests-ltm" && hostname != "xfstests-kcs" {
		t.Skip("test only runs on LTM or KCS server")
	}

	for _, e := range tests {
		validArgs, configs, err := Cmd(e.cmdline)
		if err != nil {
			t.Errorf("Cmd(%q) returned unexpected error: %v", e.cmdline, err)
		}
		if !reflect.DeepEqual(e.validArgs, validArgs) {
			t.Errorf("Unmatched validArgs for cmdline %s. Should get %s but get %s instead.",
				e.cmdline, e.validArgs, validArgs,
			)
		}

		if !reflect.DeepEqual(e.configs, configs) {
			t.Errorf("Unmatched configs for cmdline %s. Should get %s but get %s instead.",
				e.cmdline, e.configs, configs,
			)
		}
	}
}

func setupFakeXfsRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	ext4Dir := filepath.Join(root, "fs", "ext4", "cfg")
	xfsDir := filepath.Join(root, "fs", "xfs", "cfg")
	ovlDir := filepath.Join(root, "fs", "overlay", "cfg")
	for _, d := range []string{ext4Dir, xfsDir, ovlDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ext4Dir, "all.list"), []byte(strings.Join(ext4cfg, "\n")+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, c := range ext4cfg {
		if err := os.WriteFile(filepath.Join(ext4Dir, c), []byte("# cfg\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(xfsDir, "all.list"), []byte("4k\n1k\n"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"4k", "1k"} {
		if err := os.WriteFile(filepath.Join(xfsDir, c), []byte("# cfg\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ovlDir, "small"), []byte("# cfg\n"), 0644); err != nil {
		t.Fatal(err)
	}
	// Like the real config files, map "default" to the file system's
	// default configuration with a test_name_alias shell function.
	for fs, def := range map[string]string{"ext4": "4k", "xfs": "4k", "overlay": "small"} {
		script := "echo \"sourcing " + fs + " config\"\n" +
			"function test_name_alias()\n{\n" +
			"    case \"$1\" in\n" +
			"\tdefault)\techo \"" + def + "\" ;;\n" +
			"\t*)\t\techo \"$1\" ;;\n" +
			"    esac\n}\n"
		if err := os.WriteFile(filepath.Join(root, "fs", fs, "config"), []byte(script), 0644); err != nil {
			t.Fatal(err)
		}
	}
	// A file system without a config file or an alias function.
	plainDir := filepath.Join(root, "fs", "plainfs", "cfg")
	if err := os.MkdirAll(plainDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plainDir, "default"), []byte("# cfg\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plainDir, "all.list"), []byte("// comment\n\ndefault\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plainDir, "empty.list"), []byte("// nothing\n"), 0644); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestCmdOfflineValidationAndSanitization(t *testing.T) {
	origXfsPath := xfsPath
	xfsPath = setupFakeXfsRoot(t)
	t.Cleanup(func() {
		xfsPath = origXfsPath
	})

	for _, e := range tests {
		validArgs, configs, err := Cmd(e.cmdline)
		if err != nil {
			t.Fatalf("Cmd(%q) returned unexpected error: %v", e.cmdline, err)
		}
		if !reflect.DeepEqual(e.validArgs, validArgs) {
			t.Errorf("Unmatched validArgs for %q: want %v, got %v", e.cmdline, e.validArgs, validArgs)
		}
		if !reflect.DeepEqual(e.configs, configs) {
			t.Errorf("Unmatched configs for %q: want %v, got %v", e.cmdline, e.configs, configs)
		}
	}

	validArgs, configs, err := Cmd("ltm --hooks=/evil --kernel=/etc/passwd --modules=/etc/shadow --kbuild-opts=-j8 --watch-skip-initial -n4 -r8g --machtype=n2-standard-4 -c ext4:overlay/small generic/001")
	if err != nil {
		t.Fatalf("expected primaryFS:fs/cfg, resource sizing flags, and --opt=val sanitization to succeed, got: %v", err)
	}
	if !reflect.DeepEqual(validArgs, []string{"-n4", "-r8g", "--machtype=n2-standard-4", "generic/001"}) {
		t.Fatalf("unexpected validArgs after stripping invalid flags and preserving sizing flags: %v", validArgs)
	}
	if !reflect.DeepEqual(configs, map[string][]string{"ext4:overlay": {"small"}}) {
		t.Fatalf("unexpected overlay configs: %v", configs)
	}

	// Verify separate-argument sizing flags (-n, -r, --machtype) are preserved.
	for cmdline, wantArgs := range map[string][]string{
		"ltm -n 4 -r 16G -c ext4/4k generic/001":                          {"-n", "4", "-r", "16G", "generic/001"},
		"ltm --machtype e2-highmem-4 -c ext4/4k generic/001":              {"--machtype", "e2-highmem-4", "generic/001"},
		"ltm --machtype custom-4-8192 -r 8192m -n 4 -c ext4/4k smoke":     {"-g", "quick", "--machtype", "custom-4-8192", "-r", "8192m", "-n", "4"},
		"ltm --note -n --no-vm-timeout --nfssrv filestore -c ext4/4k -g quick": {"--note", "-n", "--no-vm-timeout", "--nfssrv", "filestore", "-g", "quick"},
	} {
		gotArgs, _, err := Cmd(cmdline)
		if err != nil {
			t.Errorf("Cmd(%q) returned unexpected error: %v", cmdline, err)
		}
		if !reflect.DeepEqual(gotArgs, wantArgs) {
			t.Errorf("Cmd(%q) validArgs = %v, want %v", cmdline, gotArgs, wantArgs)
		}
		if err := ValidateCmdLine(cmdline); err != nil {
			t.Errorf("ValidateCmdLine(%q) returned unexpected error: %v", cmdline, err)
		}
	}

	// Aliases and file systems without an alias function.
	for cmdline, want := range map[string]map[string][]string{
		"ltm -c overlay":                                        {"overlay": {"small"}},
		"ltm -c ext4:overlay/default":                           {"ext4:overlay": {"small"}},
		"ltm -c xfs/default,xfs/4k":                             {"xfs": {"4k"}},
		"ltm -c plainfs":                                        {"plainfs": {"default"}},
		"ltm -c plainfs/all":                                    {"plainfs": {"default"}},
		"ltm -c xfs/4k --stall-gate 0 --no-per-test-timeout":                  {"xfs": {"4k"}},
		"ltm -c xfs/4k --stall-gate=180 --monitor-timeout 30m":                {"xfs": {"4k"}},
		"ltm -c xfs/4k --max-shards 4 --no-region-shard":                      {"xfs": {"4k"}},
		"ltm -c xfs/4k --max-shards=2 --monitor-timeout 30m --stall-gate 3m":  {"xfs": {"4k"}},
	} {
		validArgs, configs, err := Cmd(cmdline)
		if err != nil {
			t.Errorf("Cmd(%q) returned unexpected error: %v", cmdline, err)
		}
		if !reflect.DeepEqual(configs, want) {
			t.Errorf("Unmatched configs for %q: want %v, got %v", cmdline, want, configs)
		}
		if err := ValidateCmdLine(cmdline); err != nil {
			t.Errorf("ValidateCmdLine(%q) returned unexpected error: %v", cmdline, err)
		}
		for _, arg := range validArgs {
			if strings.HasPrefix(arg, "--stall-gate") || arg == "--no-per-test-timeout" ||
				strings.HasPrefix(arg, "--monitor-timeout") || strings.HasPrefix(arg, "--max-shards") ||
				arg == "4" || arg == "2" {
				t.Errorf("Cmd(%q) leaked LTM-only flag %q into validArgs %v", cmdline, arg, validArgs)
			}
		}
	}

	// Well-formed configs which do not exist must be rejected instead of
	// being silently dropped from the test run.
	for cmdline, want := range map[string]string{
		"ltm -c ext4/typo":                   "ext4/typo",
		"ltm -c ext4/4k,ext4/typo":           "ext4/typo",
		"ltm -c ext4/invalid_cfg,invalid_fs": "ext4/invalid_cfg",
		"ltm -c invalid_fs":                  "ext4/invalid_fs",
		"ltm -c nosuchfs/4k":                 "nosuchfs",
		"ltm -c nosuchfs:overlay/small":      "nosuchfs",
		"ltm -c plainfs/empty":               "empty.list",
	} {
		_, _, err := Cmd(cmdline)
		if err == nil {
			t.Errorf("expected Cmd(%q) to fail, got nil", cmdline)
		} else if !strings.Contains(err.Error(), want) {
			t.Errorf("Cmd(%q) error %q does not mention %q", cmdline, err, want)
		}
		if err := ValidateCmdLine(cmdline); err != nil {
			t.Errorf("ValidateCmdLine(%q) is syntactic and should pass, got: %v", cmdline, err)
		}
	}

	badCmds := []string{
		"ltm -c",
		"ltm -c=",
		"ltm -c ../../etc/passwd",
		"ltm -c=../../etc/passwd",
		"ltm -c../../etc/passwd",
		"ltm -c ext4/../../etc/passwd",
		"ltm -c ext4/cfg/extra",
		"ltm -c a:b:c/4k",
		"ltm -c ext4:4k",
		"ltm -c -bad",
		"ltm -c ext4/-bad",
		"ltm -c ext4/4k,,xfs/4k",
		"ltm -c ext4/4k -n",
		"ltm -c ext4/4k -n 0",
		"ltm -c ext4/4k -n -2",
		"ltm -c ext4/4k -n=4",
		"ltm -c ext4/4k -nabc",
		"ltm -c ext4/4k -r",
		"ltm -c ext4/4k -r 0g",
		"ltm -c ext4/4k -r -8g",
		"ltm -c ext4/4k -r=8g",
		"ltm -c ext4/4k -r 8tb",
		"ltm -c ext4/4k --machtype",
		"ltm -c ext4/4k --machtype=",
		"ltm -c ext4/4k --machtype -evil",
		"ltm -c ext4/4k --machtype E2-STANDARD-2",
		"ltm -c ext4/4k --machtype e2--standard-2",
		"ltm -c ext4/4k --machtype ../etc/passwd",
	}
	for _, bad := range badCmds {
		if _, _, err := Cmd(bad); err == nil {
			t.Errorf("expected Cmd(%q) to fail, got nil", bad)
		}
		if err := ValidateCmdLine(bad); err == nil {
			t.Errorf("expected ValidateCmdLine(%q) to fail, got nil", bad)
		}
	}

	// DecodeCmd checks
	encoded := base64.StdEncoding.EncodeToString([]byte("ltm smoke\n"))
	decoded, err := DecodeCmd(encoded)
	if err != nil || decoded != "ltm smoke" {
		t.Fatalf("DecodeCmd valid trailing newline failed: decoded=%q err=%v", decoded, err)
	}
	for _, raw := range []string{"ltm\x00smoke", "ltm smoke\n--evil"} {
		b64 := base64.StdEncoding.EncodeToString([]byte(raw))
		if _, err := DecodeCmd(b64); err == nil {
			t.Errorf("expected DecodeCmd(%q) to reject NUL/newline", raw)
		}
	}
}

func TestTestListOptionStrippingAndDetection(t *testing.T) {
	restore := SetXfsPath(setupFakeXfsRoot(t))
	defer restore()

	args1, cfgs1, err := Cmd("ltm -c ext4/4k --test-list failed.txt -g quick")
	if err != nil {
		t.Fatalf("Cmd with --test-list failed: %v", err)
	}
	if !reflect.DeepEqual(args1, []string{"-g", "quick"}) {
		t.Errorf("args1 = %v, want [-g quick]", args1)
	}
	if !reflect.DeepEqual(cfgs1, map[string][]string{"ext4": {"4k"}}) {
		t.Errorf("cfgs1 = %v, want ext4:[4k]", cfgs1)
	}

	args2, _, err := Cmd("ltm -c ext4/4k --test-list=failed.txt --test-list more.txt generic/001")
	if err != nil {
		t.Fatalf("Cmd with --test-list= failed: %v", err)
	}
	if !reflect.DeepEqual(args2, []string{"generic/001"}) {
		t.Errorf("args2 = %v, want [generic/001]", args2)
	}

	for _, yes := range []string{
		"ltm -c ext4/4k --test-list failed.txt",
		"ltm -c ext4/4k --test-list=failed.txt",
		"ltm --test-list a.txt -c ext4/4k",
	} {
		if !HasTestListOption(yes) {
			t.Errorf("HasTestListOption(%q) = false, want true", yes)
		}
	}
	for _, no := range []string{
		"ltm -c ext4/4k -g quick",
		"ltm -c ext4/4k --note --test-list generic/001",
		"ltm -c ext4/4k -- --test-list",
	} {
		if HasTestListOption(no) {
			t.Errorf("HasTestListOption(%q) = true, want false", no)
		}
	}
}
