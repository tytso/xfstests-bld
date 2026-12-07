package parser

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type groupArg struct {
	flag string // "-g" or "-x"
	name string
}

type groupIndex struct {
	// groupDirs maps group name -> set of test directory names (e.g. "generic", "btrfs")
	// that contain at least one test in that group.
	groupDirs map[string]map[string]bool
	// knownDirs is the set of all test directory names that have a group.list file.
	knownDirs map[string]bool
	// definedEmpty holds group names defined in the shipped xfstests-groups index
	// (such as "all" or "deprecated") that may have no tests in group.list.
	definedEmpty map[string]bool
	// hasLists is true iff at least one group.list file was found under xfsPath/xfstests/tests.
	hasLists bool
}

// HasGroupIndex reports whether xfstests group.list files exist under xfsPath
// for server-side group name validation.
func HasGroupIndex() bool {
	matches, err := filepath.Glob(filepath.Join(xfsPath, "xfstests", "tests", "*", "group.list"))
	return err == nil && len(matches) > 0
}

func isGroupStartByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func isGroupBodyByte(b byte) bool {
	return isGroupStartByte(b) || b == '_' || b == '.' || b == '+' || b == '-'
}

func isValidGroupSegment(s string) bool {
	if len(s) == 0 || !isGroupStartByte(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isGroupBodyByte(s[i]) {
			return false
		}
	}
	return true
}

// validateGroupNameSyntax enforces R1 syntax: <group> or <dir>/<group>
// using [A-Za-z0-9][A-Za-z0-9_.+-]*.
func validateGroupNameSyntax(flag, name string) error {
	if name == "" {
		return fmt.Errorf("invalid %s group name: must not be empty", flag)
	}
	parts := strings.Split(name, "/")
	if len(parts) > 2 {
		return fmt.Errorf("invalid %s group name %q: expected <group> or <dir>/<group> using [A-Za-z0-9_.+-]", flag, name)
	}
	for _, p := range parts {
		if !isValidGroupSegment(p) {
			return fmt.Errorf("invalid %s group name %q: expected <group> or <dir>/<group> using [A-Za-z0-9_.+-]", flag, name)
		}
	}
	return nil
}

func splitGroupList(flag, raw string) ([]groupArg, error) {
	if raw == "" {
		return nil, fmt.Errorf("invalid %s argument %q: group name must not be empty", flag, raw)
	}
	parts := strings.Split(raw, ",")
	out := make([]groupArg, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			return nil, fmt.Errorf("invalid %s argument %q: empty group name in list", flag, raw)
		}
		out = append(out, groupArg{flag: flag, name: p})
	}
	return out, nil
}

// extractGroupArgs walks args the same way validateResourceArgs does,
// extracting -g and -x arguments (including joined forms like -gquick and
// comma-separated lists like -g quick,rw) and checking for --no-group-check.
func extractGroupArgs(args []string) ([]groupArg, bool, error) {
	var groups []groupArg
	noGroupCheck := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if arg == "--no-group-check" {
			noGroupCheck = true
			continue
		}
		if arg == "-g" || arg == "-x" {
			if i+1 >= len(args) {
				return nil, noGroupCheck, fmt.Errorf("missing value after %s", arg)
			}
			items, err := splitGroupList(arg, args[i+1])
			if err != nil {
				return nil, noGroupCheck, err
			}
			groups = append(groups, items...)
			i++
			continue
		}
		if len(arg) > 2 && arg[0] == '-' && (arg[1] == 'g' || arg[1] == 'x') {
			flag := arg[:2]
			items, err := splitGroupList(flag, arg[2:])
			if err != nil {
				return nil, noGroupCheck, err
			}
			groups = append(groups, items...)
			continue
		}
		if arg == "-n" || arg == "-r" || arg == "--machtype" || valueTakingOpts[arg] {
			i++
			continue
		}
	}

	return groups, noGroupCheck, nil
}

// validateGroupArgsSyntax checks R1 syntax on all -g and -x arguments without
// requiring any files on disk.
func validateGroupArgsSyntax(args []string) error {
	groups, _, err := extractGroupArgs(args)
	if err != nil {
		return err
	}
	for _, g := range groups {
		if err := validateGroupNameSyntax(g.flag, g.name); err != nil {
			return err
		}
	}
	return nil
}

func loadGroupIndex() *groupIndex {
	idx := &groupIndex{
		groupDirs:    make(map[string]map[string]bool),
		knownDirs:    make(map[string]bool),
		definedEmpty: map[string]bool{"all": true},
	}

	matches, err := filepath.Glob(filepath.Join(xfsPath, "xfstests", "tests", "*", "group.list"))
	if err != nil || len(matches) == 0 {
		return idx
	}
	sort.Strings(matches)

	for _, path := range matches {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		idx.hasLists = true
		dir := filepath.Base(filepath.Dir(path))
		idx.knownDirs[dir] = true

		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			line := scanner.Text()
			if hash := strings.IndexByte(line, '#'); hash >= 0 {
				line = line[:hash]
			}
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			for _, grp := range fields[1:] {
				if !isValidGroupSegment(grp) {
					continue
				}
				if idx.groupDirs[grp] == nil {
					idx.groupDirs[grp] = make(map[string]bool)
				}
				idx.groupDirs[grp][dir] = true
			}
		}
		_ = f.Close()
	}

	if !idx.hasLists {
		return idx
	}

	// Add names only (not directories) from the shipped group index so that
	// defined-but-empty groups such as "deprecated" remain valid for -x.
	shippedPath := filepath.Join(xfsPath, "xfstests_bld", "run-fstests", "util", "xfstests-groups")
	if f, err := os.Open(shippedPath); err == nil {
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			line := scanner.Text()
			if hash := strings.IndexByte(line, '#'); hash >= 0 {
				line = line[:hash]
			}
			fields := strings.Fields(line)
			if len(fields) >= 1 && isValidGroupSegment(fields[0]) {
				idx.definedEmpty[fields[0]] = true
			}
		}
		_ = f.Close()
	}

	return idx
}

func levenshtein(a, b string) int {
	la, lb := len(a), len(b)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	diff := la - lb
	if diff < 0 {
		diff = -diff
	}
	if diff > 2 {
		return diff
	}
	prev := make([]int, lb+1)
	cur := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		cur[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			d := prev[j] + 1
			if v := cur[j-1] + 1; v < d {
				d = v
			}
			if v := prev[j-1] + cost; v < d {
				d = v
			}
			cur[j] = d
		}
		prev, cur = cur, prev
	}
	return prev[lb]
}

func suggestGroups(target string, candidates []string, prefix string) string {
	maxDist := 2
	if len(target) < 5 {
		maxDist = 1
	}
	type match struct {
		name string
		dist int
	}
	var matches []match
	for _, cand := range candidates {
		d := levenshtein(target, cand)
		if d > 0 && d <= maxDist {
			matches = append(matches, match{name: prefix + cand, dist: d})
		}
	}
	if len(matches) == 0 {
		return ""
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].dist != matches[j].dist {
			return matches[i].dist < matches[j].dist
		}
		return matches[i].name < matches[j].name
	})
	if len(matches) > 3 {
		matches = matches[:3]
	}
	quoted := make([]string, len(matches))
	for i, m := range matches {
		quoted[i] = fmt.Sprintf("%q", m.name)
	}
	return fmt.Sprintf(" (did you mean %s?)", strings.Join(quoted, ", "))
}

func (idx *groupIndex) candidatesFor(includeEmpty bool) []string {
	seen := make(map[string]bool, len(idx.groupDirs)+len(idx.definedEmpty))
	for g := range idx.groupDirs {
		seen[g] = true
	}
	seen["all"] = true
	if includeEmpty {
		for g := range idx.definedEmpty {
			seen[g] = true
		}
	}
	out := make([]string, 0, len(seen))
	for g := range seen {
		out = append(out, g)
	}
	return out
}

func (idx *groupIndex) candidatesInDir(dir string) []string {
	var out []string
	for g, dirs := range idx.groupDirs {
		if dirs[dir] {
			out = append(out, g)
		}
	}
	return out
}

// validateGroupArgs checks R2 (name existence) and R3 (per-file-system
// non-emptiness for -g) against the installed xfstests tree on the LTM.
// condEmptyFS carries filesystems whose conditional .list files expanded to
// zero configs under AllowConditionalEmpty so R3 still validates them.
func validateGroupArgs(args []string, configs map[string][]string, condEmptyFS map[string]string) error {
	groups, noGroupCheck, err := extractGroupArgs(args)
	if err != nil {
		return err
	}
	if len(groups) == 0 || noGroupCheck {
		return nil
	}

	idx := loadGroupIndex()
	if !idx.hasLists {
		return nil
	}

	type fsEntry struct {
		fsKey      string
		fsName     string
		testDir    string
		exampleCfg string
	}
	fsKeySet := make(map[string]string, len(configs)+len(condEmptyFS))
	for k, cfgs := range configs {
		if len(cfgs) > 0 {
			fsKeySet[k] = cfgs[0]
		}
	}
	for k, cfg := range condEmptyFS {
		if _, exists := fsKeySet[k]; !exists {
			fsKeySet[k] = cfg
		}
	}
	fsKeys := make([]string, 0, len(fsKeySet))
	for k := range fsKeySet {
		fsKeys = append(fsKeys, k)
	}
	sort.Strings(fsKeys)

	fsEntries := make([]fsEntry, 0, len(fsKeys))
	for _, k := range fsKeys {
		fsName := k
		if colon := strings.IndexByte(k, ':'); colon >= 0 {
			fsName = k[colon+1:]
		}
		testDir := fsName
		if fsName == "ext2" || fsName == "ext3" {
			testDir = "ext4"
		}
		fsEntries = append(fsEntries, fsEntry{
			fsKey:      k,
			fsName:     fsName,
			testDir:    testDir,
			exampleCfg: fmt.Sprintf("%s/%s", k, fsKeySet[k]),
		})
	}

	for _, g := range groups {
		kind := "test"
		if g.flag == "-x" {
			kind = "exclude"
		}
		if slash := strings.IndexByte(g.name, '/'); slash >= 0 {
			dir := g.name[:slash]
			grp := g.name[slash+1:]
			if !idx.knownDirs[dir] {
				return fmt.Errorf("unknown %s group %q: unknown test directory %q", kind, g.name, dir)
			}
			if !idx.groupDirs[grp][dir] {
				sug := suggestGroups(grp, idx.candidatesInDir(dir), dir+"/")
				return fmt.Errorf("unknown %s group %q: no test in tests/%s is in group %q%s",
					kind, g.name, dir, grp, sug)
			}
			// dir/group is exempt from R3, matching ./check.
			continue
		}

		// Bare group name.
		dirs := idx.groupDirs[g.name]
		isKnown := len(dirs) > 0 || idx.definedEmpty[g.name]
		if !isKnown {
			sug := suggestGroups(g.name, idx.candidatesFor(g.flag == "-x"), "")
			return fmt.Errorf("unknown %s group %q%s", kind, g.name, sug)
		}

		// R3 applies to -g only, and "all" is exempt.
		if g.flag != "-g" || g.name == "all" {
			continue
		}
		for _, fe := range fsEntries {
			if dirs["generic"] || dirs["shared"] || dirs[fe.testDir] {
				continue
			}
			if len(dirs) == 0 {
				return fmt.Errorf("test group %q has no tests for %s (config %s); no tests belong to this group",
					g.name, fe.fsName, fe.exampleCfg)
			}
			usedDirs := make([]string, 0, len(dirs))
			for d := range dirs {
				usedDirs = append(usedDirs, d)
			}
			sort.Strings(usedDirs)
			return fmt.Errorf("test group %q has no tests for %s (config %s); it is used only by: %s",
				g.name, fe.fsName, fe.exampleCfg, strings.Join(usedDirs, ", "))
		}
	}

	return nil
}
