package parser

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupFakeXfsRootWithGroups(t *testing.T) string {
	t.Helper()
	root := setupFakeXfsRoot(t)

	// Add btrfs, ext2, and ext3 configs so per-FS group rules (including
	// ext2/ext3 -> ext4 mapping) can be exercised.
	for _, fs := range []string{"btrfs", "ext2", "ext3"} {
		cfgDir := filepath.Join(root, "fs", fs, "cfg")
		if err := os.MkdirAll(cfgDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cfgDir, "default"), []byte("# cfg\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cfgDir, "all.list"), []byte("default\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	groupLists := map[string]string{
		"generic": "# QA groups\n\n001 auto quick rw\n002 auto dangerous\n",
		"ext4":    "001 auto quick ext4only\n",
		"btrfs":   "001 auto quick balance raid-stripe-tree\n",
		"xfs":     "001 auto quick admin\n",
		"overlay": "001 auto quick copyup\n",
	}
	for dir, content := range groupLists {
		d := filepath.Join(root, "xfstests", "tests", dir)
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "group.list"), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	shippedDir := filepath.Join(root, "xfstests_bld", "run-fstests", "util")
	if err := os.MkdirAll(shippedDir, 0755); err != nil {
		t.Fatal(err)
	}
	shippedContent := strings.Join([]string{
		"# xfstests group index",
		"admin xfs",
		"all",
		"auto btrfs ext4 generic overlay xfs",
		"balance btrfs",
		"copyup overlay",
		"dangerous generic",
		"deprecated",
		"ext4only ext4",
		"quick btrfs ext4 generic overlay xfs",
		"raid-stripe-tree btrfs",
		"rw generic",
		"shippedonly xfs",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(shippedDir, "xfstests-groups"), []byte(shippedContent), 0644); err != nil {
		t.Fatal(err)
	}

	return root
}

func TestValidateCmdLineGroupSyntax(t *testing.T) {
	valid := []string{
		"ltm -c ext4/4k -g quick",
		"ltm -c ext4/4k -g quick,rw",
		"ltm -c ext4/4k -gquick",
		"ltm -c ext4/4k -gquick,rw",
		"ltm -c ext4/4k -g xfs/quick",
		"ltm -c btrfs/default -g raid-stripe-tree",
		"ltm -c ext4/4k -g auto -x dangerous,deprecated",
		"ltm -c ext4/4k -g auto -xdangerous",
		"ltm -c ext4/4k --no-group-check -g future_group+1.0",
		"ltm -c ext4/4k --note -g -g quick",
		"ltm -c ext4/4k -g quick -- -g -not-a-group",
	}
	for _, cmd := range valid {
		if err := ValidateCmdLine(cmd); err != nil {
			t.Errorf("ValidateCmdLine(%q) unexpected error: %v", cmd, err)
		}
	}

	invalid := []string{
		"ltm -c ext4/4k -g",
		"ltm -c ext4/4k -x",
		"ltm -c ext4/4k -g quick,",
		"ltm -c ext4/4k -g ,quick",
		"ltm -c ext4/4k -g quick,,rw",
		"ltm -c ext4/4k -g -quick",
		"ltm -c ext4/4k -g xfs/-quick",
		"ltm -c ext4/4k -x -dangerous",
		"ltm -c ext4/4k -g a=b",
		"ltm -c ext4/4k -g=quick",
		"ltm -c ext4/4k -g quick;id",
		"ltm -c ext4/4k -g xfs/quick/extra",
		"ltm -c ext4/4k -g /quick",
		"ltm -c ext4/4k -g xfs/",
		"ltm -c ext4/4k --no-group-check -g a=b",
	}
	for _, cmd := range invalid {
		if err := ValidateCmdLine(cmd); err == nil {
			t.Errorf("ValidateCmdLine(%q) succeeded, want R1 error", cmd)
		}
	}
}

func TestCmdGroupValidation(t *testing.T) {
	restore := SetXfsPath(setupFakeXfsRootWithGroups(t))
	defer restore()

	if !HasGroupIndex() {
		t.Fatal("HasGroupIndex() = false, want true")
	}

	cases := []struct {
		name        string
		cmd         string
		wantErr     string
		wantInArgs  string
	}{
		// Valid cases
		{
			name: "valid bare generic group",
			cmd:  "ltm -c ext4/4k -g quick",
		},
		{
			name: "valid comma-separated groups",
			cmd:  "ltm -c ext4/4k -g quick,rw",
		},
		{
			name: "valid joined -gquick",
			cmd:  "ltm -c ext4/4k -gquick",
		},
		{
			name: "valid all group",
			cmd:  "ltm -c ext4/4k -g all",
		},
		{
			name: "valid multi-fs generic group",
			cmd:  "ltm -c ext4/4k,xfs/4k,btrfs/default -g auto -x dangerous",
		},
		{
			name: "valid btrfs-only group on btrfs",
			cmd:  "ltm -c btrfs/default -g balance -g raid-stripe-tree",
		},
		{
			name: "valid ext4-only group on ext3 via ext4 mapping",
			cmd:  "ltm -c ext3/default -g ext4only",
		},
		{
			name: "valid ext4-only group on ext2 via ext4 mapping",
			cmd:  "ltm -c ext2/default -g ext4only",
		},
		{
			name: "valid overlay group with primary fs prefix",
			cmd:  "ltm -c ext4:overlay/small -g copyup",
		},
		{
			name: "valid subdir/group exempt from R3",
			cmd:  "ltm -c ext4/4k -g btrfs/balance",
		},
		{
			name: "valid xfs/quick subdir/group",
			cmd:  "ltm -c xfs/4k -g xfs/quick -x xfs/admin",
		},
		{
			name: "valid -x deprecated from shipped index",
			cmd:  "ltm -c ext4/4k -g auto -x deprecated",
		},
		{
			name: "valid -x shipped-only name not in group.list",
			cmd:  "ltm -c ext4/4k -g auto -x shippedonly",
		},
		{
			name: "valid -x btrfs-only group on ext4 (R3 does not apply to -x)",
			cmd:  "ltm -c ext4/4k -g auto -x balance",
		},
		{
			name:       "no-group-check skips R2 and R3 and is preserved in validArgs",
			cmd:        "ltm -c ext4/4k --no-group-check -g nonexistent -g balance",
			wantInArgs: "--no-group-check",
		},
		{
			name: "args after -- are not parsed as groups",
			cmd:  "ltm -c ext4/4k -g quick -- -g nonexistent",
		},

		// R2 rejections
		{
			name:    "typo in -g bare group suggests quick",
			cmd:     "ltm -c ext4/4k -g quik",
			wantErr: `unknown test group "quik" (did you mean "quick"?)`,
		},
		{
			name:    "typo in -x bare group suggests dangerous",
			cmd:     "ltm -c ext4/4k -g auto -x dangerus",
			wantErr: `unknown exclude group "dangerus" (did you mean "dangerous"?)`,
		},
		{
			name:    "typo in subdir/group suggests xfs/quick",
			cmd:     "ltm -c xfs/4k -g xfs/quik",
			wantErr: `unknown test group "xfs/quik": no test in tests/xfs is in group "quik" (did you mean "xfs/quick"?)`,
		},
		{
			name:    "unknown test directory in subdir/group",
			cmd:     "ltm -c ext4/4k -g zfs/quick",
			wantErr: `unknown test group "zfs/quick": unknown test directory "zfs"`,
		},
		{
			name:    "group absent from specified subdir",
			cmd:     "ltm -c xfs/4k -g xfs/balance",
			wantErr: `unknown test group "xfs/balance": no test in tests/xfs is in group "balance"`,
		},
		{
			name:    "xfs/all rejected because all has no dir entries",
			cmd:     "ltm -c xfs/4k -g xfs/all",
			wantErr: `unknown test group "xfs/all": no test in tests/xfs is in group "all"`,
		},

		// R3 rejections
		{
			name:    "btrfs-only group rejected on ext4",
			cmd:     "ltm -c ext4/4k -g balance",
			wantErr: `test group "balance" has no tests for ext4 (config ext4/4k); it is used only by: btrfs`,
		},
		{
			name:    "btrfs-only group rejected when both ext4 and btrfs selected",
			cmd:     "ltm -c ext4/4k,btrfs/default -g balance",
			wantErr: `test group "balance" has no tests for ext4 (config ext4/4k); it is used only by: btrfs`,
		},
		{
			name:    "btrfs-only group rejected on ext4:overlay/small",
			cmd:     "ltm -c ext4:overlay/small -g balance",
			wantErr: `test group "balance" has no tests for overlay (config ext4:overlay/small); it is used only by: btrfs`,
		},
		{
			name:    "defined-but-empty deprecated rejected for -g",
			cmd:     "ltm -c ext4/4k -g deprecated",
			wantErr: `test group "deprecated" has no tests for ext4 (config ext4/4k); no tests belong to this group`,
		},
		{
			name:    "shipped-only name rejected for -g (accepted for -x only)",
			cmd:     "ltm -c ext4/4k -g shippedonly",
			wantErr: `test group "shippedonly" has no tests for ext4 (config ext4/4k); no tests belong to this group`,
		},

		// R1 still enforced with --no-group-check
		{
			name:    "R1 enforced even with --no-group-check",
			cmd:     "ltm -c ext4/4k --no-group-check -g a=b",
			wantErr: `invalid -g group name "a=b"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			validArgs, _, err := Cmd(tc.cmd)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Cmd(%q) unexpected error: %v", tc.cmd, err)
				}
				if tc.wantInArgs != "" {
					found := false
					for _, a := range validArgs {
						if a == tc.wantInArgs {
							found = true
							break
						}
					}
					if !found {
						t.Fatalf("Cmd(%q) validArgs = %v, want %q preserved", tc.cmd, validArgs, tc.wantInArgs)
					}
				}
				return
			}
			if err == nil {
				t.Fatalf("Cmd(%q) succeeded, want error containing %q", tc.cmd, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Cmd(%q) error = %q, want substring %q", tc.cmd, err.Error(), tc.wantErr)
			}
		})
	}
}

func TestCmdGroupValidationSkipsR2R3WhenTreeMissing(t *testing.T) {
	restore := SetXfsPath(setupFakeXfsRoot(t))
	defer restore()

	if HasGroupIndex() {
		t.Fatal("HasGroupIndex() = true for root without xfstests/tests, want false")
	}

	// R2/R3 skipped when no group.list files exist.
	if _, _, err := Cmd("ltm -c ext4/4k -g brandnewunknown"); err != nil {
		t.Fatalf("Cmd with missing group tree unexpected error: %v", err)
	}

	// R1 syntax still enforced.
	if _, _, err := Cmd("ltm -c ext4/4k -g bad=name"); err == nil {
		t.Fatal("Cmd with R1 violation unexpectedly succeeded when group tree missing")
	}
}
