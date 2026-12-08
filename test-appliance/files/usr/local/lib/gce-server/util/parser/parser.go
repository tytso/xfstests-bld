/*
Package parser parses a gce-xfstests command line to distribute tests among
multiple shards.
*/
package parser

import (
	"encoding/base64"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"thunk.org/gce-server/util/check"
)

const primaryFS = "ext4"

var xfsPath = "/root"

// SetXfsPath overrides the root path used to locate fs configs and xfstests
// group.list files, returning a function that restores the previous value.
// Intended for tests.
func SetXfsPath(path string) func() {
	prev := xfsPath
	xfsPath = path
	return func() {
		xfsPath = prev
	}
}

var invalidBools = []string{
	"ltm",
	"--no-region-shard",
	"--no-per-test-timeout",
	"--no-email",
	"--no-junit-email",
	"--watch-skip-initial",
	"--install-kconfig",
	"--kbuild",
	"--no-action",
}
var invalidOpts = []string{
	"--instance-name",
	"--bucket-subdir",
	"--gs-bucket",
	"--email",
	"--fail-email",
	"--junit-email",
	"--gce-zone",
	"--testrunid",
	"--hooks",
	"--update-xfstests-tar",
	"--update-xfstests",
	"--update-files",
	"--kernel",
	"--modules",
	"--arch",
	"--commit",
	"--config",
	"--kconfig-opts",
	"--kbuild-opts",
	"--install-kconfig-opts",
	"--repo",
	"--watch",
	"--unwatch",
	"--bisect-good",
	"--bisect-bad",
	"--monitor-timeout",
	"--stall-gate",
	"--max-shards",
	"--test-list",
}

/*
Cmd parses a cmdline into validArgs and configs.

Returns:

	validArgs - a slice of cmd args not related to test configurations.
	Parser removes arguments from the original cmd that don't make sense
	for LTM (e.g. ltm, --instance-name).

	configs - a map from filesystem names to a slice of corresponding
	configurations.  Duplicates are removed from the original cmd configs.

An error is returned if a requested configuration cannot be resolved, so
that it is rejected instead of being silently left out of the test run.
*/
func Cmd(cmdLine string) ([]string, map[string][]string, error) {
	return CmdWithOptions(cmdLine, Options{})
}

// CmdWithOptions parses a cmdline into validArgs and configs, expanding
// configuration .list files using kernel version and architecture macros
// derived from opts.
func CmdWithOptions(cmdLine string, opts Options) ([]string, map[string][]string, error) {
	args := strings.Fields(cmdLine)
	validArgs, _ := sanitizeCmd(args)
	validArgs = expandAliases(validArgs)
	if err := validateResourceArgs(validArgs); err != nil {
		return []string{}, make(map[string][]string), err
	}
	if err := validateGroupArgsSyntax(validArgs); err != nil {
		return []string{}, make(map[string][]string), err
	}
	newArgs, configs, condEmptyFS, err := processConfigs(validArgs, opts)
	if err != nil {
		return newArgs, configs, err
	}
	if err := validateGroupArgs(newArgs, configs, condEmptyFS); err != nil {
		return []string{}, make(map[string][]string), err
	}
	return newArgs, configs, nil
}

// HasTestListOption reports whether cmdLine contains a --test-list option
// (either "--test-list <path>" or "--test-list=<path>").
func HasTestListOption(cmdLine string) bool {
	args := strings.Fields(cmdLine)
	optDict := NewSet(invalidOpts)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if arg == "--test-list" || strings.HasPrefix(arg, "--test-list=") {
			return true
		}
		if valueTakingOpts[arg] || optDict.Contain(arg) || arg == "-n" || arg == "-r" || arg == "--machtype" {
			i++
			continue
		}
	}
	return false
}

// ValidateCmdLine validates that a decoded command line contains well-formed
// "-c" configuration arguments, resource sizing flags ("-n", "-r",
// "--machtype"), and "-g"/"-x" group syntax without requiring /root/fs or
// /root/xfstests to exist on disk.
func ValidateCmdLine(cmdLine string) error {
	if strings.ContainsAny(cmdLine, "\x00\r\n") {
		return fmt.Errorf("cmdline must not contain NUL or newline characters")
	}
	args := strings.Fields(cmdLine)
	validArgs, _ := sanitizeCmd(args)
	validArgs = expandAliases(validArgs)
	if err := validateResourceArgs(validArgs); err != nil {
		return err
	}
	if err := validateGroupArgsSyntax(validArgs); err != nil {
		return err
	}
	_, configArgs, err := extractConfigArgs(validArgs)
	if err != nil {
		return err
	}
	for _, configArg := range configArgs {
		for _, c := range strings.Split(configArg, ",") {
			if _, _, _, _, err := parseConfigSpec(c); err != nil {
				return err
			}
		}
	}
	return nil
}

var valueTakingOpts = map[string]bool{
	"-c":                true,
	"-C":                true,
	"-g":                true,
	"-I":                true,
	"-m":                true,
	"-o":                true,
	"-O":                true,
	"-x":                true,
	"-X":                true,
	"--fail-loop-count": true,
	"--gce-disk-spec":   true,
	"--gce-network":     true,
	"--image-family":    true,
	"--image-project":   true,
	"--mkfs-config":     true,
	"--nfssrv":          true,
	"--note":            true,
	"--primary_fstype":  true,
	"--pts-size":        true,
	"--soak-duration":   true,
	"--stress-mem":      true,
	"--stress-opts":     true,
}

func validateCPUsArg(val string) error {
	if val == "" {
		return fmt.Errorf("invalid -n argument: must not be empty")
	}
	for i := 0; i < len(val); i++ {
		if val[i] < '0' || val[i] > '9' {
			return fmt.Errorf("invalid -n argument %q: expected positive integer", val)
		}
	}
	n, err := strconv.Atoi(val)
	if err != nil || n < 1 || n > 1024 {
		return fmt.Errorf("invalid -n argument %q: must be between 1 and 1024", val)
	}
	return nil
}

func validateRAMArg(val string) error {
	if val == "" {
		return fmt.Errorf("invalid -r argument: must not be empty")
	}
	numStr := val
	mult := 1
	switch val[len(val)-1] {
	case 'm', 'M':
		numStr = val[:len(val)-1]
	case 'g', 'G':
		numStr = val[:len(val)-1]
		mult = 1024
	}
	if numStr == "" {
		return fmt.Errorf("invalid -r argument %q: expected positive integer with optional m/g suffix", val)
	}
	for i := 0; i < len(numStr); i++ {
		if numStr[i] < '0' || numStr[i] > '9' {
			return fmt.Errorf("invalid -r argument %q: expected positive integer with optional m/g suffix", val)
		}
	}
	n, err := strconv.Atoi(numStr)
	if err != nil || n < 1 || n > (64*1024*1024)/mult {
		return fmt.Errorf("invalid -r argument %q: out of valid range", val)
	}
	return nil
}

// ValidateMachineType checks that name is a syntactically valid GCE machine
// type (predefined or custom, such as "e2-standard-2" or "n2-custom-4-8192").
func ValidateMachineType(name string) error {
	if len(name) < 2 || len(name) > 63 {
		return fmt.Errorf("invalid --machtype %q: length must be between 2 and 63", name)
	}
	if name[0] < 'a' || name[0] > 'z' {
		return fmt.Errorf("invalid --machtype %q: must start with a lowercase letter", name)
	}
	last := name[len(name)-1]
	if !((last >= 'a' && last <= 'z') || (last >= '0' && last <= '9')) {
		return fmt.Errorf("invalid --machtype %q: must end with a lowercase letter or digit", name)
	}
	prevDash := false
	for i := 0; i < len(name); i++ {
		b := name[i]
		if b == '-' {
			if prevDash {
				return fmt.Errorf("invalid --machtype %q: must not contain '--'", name)
			}
			prevDash = true
			continue
		}
		prevDash = false
		if !((b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')) {
			return fmt.Errorf("invalid --machtype %q: contains invalid character %q", name, b)
		}
	}
	return nil
}

func validateResourceArgs(args []string) error {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if valueTakingOpts[arg] {
			i++
			continue
		}
		switch {
		case arg == "-n":
			if i+1 >= len(args) {
				return fmt.Errorf("missing value after -n")
			}
			if err := validateCPUsArg(args[i+1]); err != nil {
				return err
			}
			i++
		case len(arg) > 2 && arg[0] == '-' && arg[1] == 'n':
			if err := validateCPUsArg(arg[2:]); err != nil {
				return err
			}
		case arg == "-r":
			if i+1 >= len(args) {
				return fmt.Errorf("missing value after -r")
			}
			if err := validateRAMArg(args[i+1]); err != nil {
				return err
			}
			i++
		case len(arg) > 2 && arg[0] == '-' && arg[1] == 'r':
			if err := validateRAMArg(arg[2:]); err != nil {
				return err
			}
		case arg == "--machtype":
			if i+1 >= len(args) {
				return fmt.Errorf("missing value after --machtype")
			}
			if err := ValidateMachineType(args[i+1]); err != nil {
				return err
			}
			i++
		case strings.HasPrefix(arg, "--machtype="):
			if err := ValidateMachineType(strings.TrimPrefix(arg, "--machtype=")); err != nil {
				return err
			}
		}
	}
	return nil
}

// sanitizeCmd removes invalid args from input cmdline.
func sanitizeCmd(args []string) ([]string, []string) {
	boolDict := NewSet(invalidBools)
	optDict := NewSet(invalidOpts)
	validArgs := []string{}
	invalidArgs := []string{}
	skipIndex := false

	for _, arg := range args {
		if skipIndex {
			invalidArgs = append(invalidArgs, arg)
			skipIndex = false
			continue
		}
		if boolDict.Contain(arg) {
			invalidArgs = append(invalidArgs, arg)
			continue
		}
		if optDict.Contain(arg) {
			invalidArgs = append(invalidArgs, arg)
			skipIndex = true
			continue
		}
		if eqIdx := strings.IndexByte(arg, '='); eqIdx > 0 {
			optName := arg[:eqIdx]
			if optDict.Contain(optName) || boolDict.Contain(optName) {
				invalidArgs = append(invalidArgs, arg)
				continue
			}
		}
		if len(arg) > 2 && arg[0] == '-' && arg[1] != '-' && optDict.Contain(arg[:2]) {
			invalidArgs = append(invalidArgs, arg)
			continue
		}
		validArgs = append(validArgs, arg)
	}
	return validArgs, invalidArgs
}

// expandAliases expands some explicit aliases of test options.
// It only converts "smoke" to "-c 4k -g quick", since other aliases
// ("full", "quick") have no effects on -c configs.
func expandAliases(args []string) []string {
	prefixArgs := []string{}
	expandedArgs := []string{}

	for _, arg := range args {
		if arg == "smoke" {
			if len(prefixArgs) == 0 {
				prefixArgs = append(prefixArgs, "-c", "4k", "-g", "quick")
			}
		} else {
			expandedArgs = append(expandedArgs, arg)
		}
	}

	expandedArgs = append(prefixArgs, expandedArgs...)
	return expandedArgs
}

func extractConfigArgs(args []string) ([]string, []string, error) {
	newArgs := make([]string, 0, len(args))
	configArgs := []string{}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-c" {
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("missing configuration argument after -c")
			}
			val := args[i+1]
			if val == "" {
				return nil, nil, fmt.Errorf("empty configuration argument after -c")
			}
			configArgs = append(configArgs, val)
			i++
			continue
		}
		if strings.HasPrefix(arg, "-c=") {
			val := strings.TrimPrefix(arg, "-c=")
			if val == "" {
				return nil, nil, fmt.Errorf("empty configuration argument in %q", arg)
			}
			configArgs = append(configArgs, val)
			continue
		}
		if len(arg) > 2 && strings.HasPrefix(arg, "-c") {
			configArgs = append(configArgs, arg[2:])
			continue
		}
		newArgs = append(newArgs, arg)
	}
	return newArgs, configArgs, nil
}

func parseConfigSpec(configArg string) (localPrimaryFS string, fs string, cfg string, hasSlash bool, err error) {
	if configArg == "" {
		return "", "", "", false, fmt.Errorf("config name must not be empty")
	}
	parts := strings.Split(configArg, "/")
	if len(parts) > 2 {
		return "", "", "", false, fmt.Errorf("invalid config %q: too many '/' segments", configArg)
	}
	if len(parts) == 1 {
		if strings.Contains(configArg, ":") {
			return "", "", "", false, fmt.Errorf("invalid config %q: unexpected ':' without '/<cfg>'", configArg)
		}
		if err := check.ValidateTestID(configArg); err != nil {
			return "", "", "", false, fmt.Errorf("invalid config %q: %w", configArg, err)
		}
		return "", "", configArg, false, nil
	}

	checkPrimary := strings.Split(parts[0], ":")
	if len(checkPrimary) > 2 {
		return "", "", "", false, fmt.Errorf("invalid config %q: too many ':' segments", configArg)
	}
	if len(checkPrimary) == 2 {
		localPrimaryFS = checkPrimary[0]
		fs = checkPrimary[1]
		if err := check.ValidateTestID(localPrimaryFS); err != nil {
			return "", "", "", false, fmt.Errorf("invalid primary fs %q: %w", localPrimaryFS, err)
		}
		if err := check.ValidateTestID(fs); err != nil {
			return "", "", "", false, fmt.Errorf("invalid fs %q: %w", fs, err)
		}
	} else {
		fs = parts[0]
		if err := check.ValidateTestID(fs); err != nil {
			return "", "", "", false, fmt.Errorf("invalid fs %q: %w", fs, err)
		}
	}
	cfg = parts[1]
	if strings.Contains(cfg, ":") {
		return "", "", "", false, fmt.Errorf("invalid cfg %q: must not contain ':'", cfg)
	}
	if err := check.ValidateTestID(cfg); err != nil {
		return "", "", "", false, fmt.Errorf("invalid cfg %q: %w", cfg, err)
	}
	return localPrimaryFS, fs, cfg, true, nil
}

// processConfigs finds the configuration args following "-c" and parses
// them. If no "-c" option is specified (or aliases like "smoke"), it uses
// primaryFS as the filesystem and "all" as the config.
func processConfigs(args []string, opts Options) ([]string, map[string][]string, map[string]string, error) {
	configs := make(map[string][]string)
	condEmptyFS := make(map[string]string)
	newArgs, configArgs, err := extractConfigArgs(args)
	if err != nil {
		return []string{}, configs, condEmptyFS, err
	}

	if len(configArgs) == 0 {
		err := singleConfig(configs, primaryFS+"/all", opts, condEmptyFS)
		if err != nil {
			return newArgs, configs, condEmptyFS, err
		}
	} else {
		for _, configArg := range configArgs {
			for _, c := range strings.Split(configArg, ",") {
				err := singleConfig(configs, c, opts, condEmptyFS)
				if err != nil {
					return newArgs, configs, condEmptyFS, err
				}
			}
		}
	}

	numConfigs := 0
	for _, cfgs := range configs {
		numConfigs += len(cfgs)
	}
	if numConfigs == 0 && !(opts.AllowConditionalEmpty && len(condEmptyFS) > 0) {
		return newArgs, configs, condEmptyFS, fmt.Errorf("no test configurations selected")
	}

	return newArgs, configs, condEmptyFS, nil
}

// aliasScript sources a file system's config file and prints the canonical
// name of a configuration, using the test_name_alias shell function if the
// file system defines one.
const aliasScript = `. "$1" >/dev/null 2>&1
if type test_name_alias >/dev/null 2>&1 ; then
	test_name_alias "$2"
else
	echo "$2"
fi`

/*
configAlias returns the canonical name of configuration cfg of file system
fs (for example "default" is "4k" for ext4 and "small" for overlay).

The test appliance applies the file system's test_name_alias shell function
to every configuration before running it, and records the results under the
canonical name.  The same function is used here, so that the names assigned
to shards match the names found in their results.
*/
func configAlias(fs string, cfg string) string {
	configFile := fmt.Sprintf("%s/fs/%s/config", xfsPath, fs)
	if !check.FileExists(configFile) {
		return cfg
	}
	out, err := exec.Command("bash", "-c", aliasScript, "bash", configFile, cfg).Output()
	if err != nil {
		return cfg
	}
	alias := strings.TrimSpace(string(out))
	if check.ValidateTestID(alias) != nil {
		return cfg
	}
	return alias
}

/*
singleConfig parses a single configuration and adds it to the map.
Possible pattern of configs:

	<fs>/<cfg> (e.g. ext4/4k) - checks /root/fs/<fs>/cfg/<cfg>.list
	for a list of configurations, and read config lines from each file.

	<fs> (e.g. ext4) - uses the default config for <fs>.

	<cfg> (e.g. quick) - uses primaryFS and <cfg> as the configuration.

	<primaryFS>:<fs>/<cfg> (e.g. ext4:overlay/small) - runs the <fs>/<cfg>
	config with <primaryFS> set as primary file system

Configuration names are canonicalized with configAlias.  A file system or
configuration which does not exist is an error.
*/
func singleConfig(configs map[string][]string, configArg string, opts Options, condEmptyFS map[string]string) error {
	localPrimaryFS, fs, cfg, hasSlash, err := parseConfigSpec(configArg)
	if err != nil {
		return err
	}

	if !hasSlash {
		if check.DirExists(fmt.Sprintf("%s/fs/%s", xfsPath, cfg)) {
			fs = cfg
			cfg = "default"
		} else {
			fs = primaryFS
		}
	}

	if !check.DirExists(fmt.Sprintf("%s/fs/%s", xfsPath, fs)) {
		return fmt.Errorf("invalid config %q: unknown file system type %q", configArg, fs)
	}
	if len(localPrimaryFS) > 0 &&
		!check.DirExists(fmt.Sprintf("%s/fs/%s", xfsPath, localPrimaryFS)) {
		return fmt.Errorf("invalid config %q: unknown primary file system type %q", configArg, localPrimaryFS)
	}

	cfg = configAlias(fs, cfg)
	configLines := []string{}
	configFile := fmt.Sprintf("%s/fs/%s/cfg/%s", xfsPath, fs, cfg)
	condEmpty := false

	if check.FileExists(configFile + ".list") {
		configLines, condEmpty, err = expandConfigList(configArg, fs, cfg, configFile+".list", opts)
		if err != nil {
			return err
		}
	} else if check.FileExists(configFile) {
		configLines = []string{cfg}
	} else {
		return fmt.Errorf("invalid config %q: unknown configuration %s/%s", configArg, fs, cfg)
	}

	if len(localPrimaryFS) > 0 {
		fs = fmt.Sprintf("%s:%s", localPrimaryFS, fs)
	}

	if condEmpty {
		if condEmptyFS != nil {
			if _, exists := condEmptyFS[fs]; !exists {
				condEmptyFS[fs] = cfg
			}
		}
		return nil
	}

	for _, line := range configLines {
		if !check.ContainsStr(configs[fs], line) {
			configs[fs] = append(configs[fs], line)
		}
	}
	return nil
}

// DecodeCmd decodes the base64 string in user requests.
func DecodeCmd(cmdLine string) (string, error) {
	data, err := base64.StdEncoding.DecodeString(cmdLine)
	if err != nil {
		return "", err
	}
	if strings.IndexByte(string(data), 0) >= 0 {
		return "", fmt.Errorf("decoded cmdline must not contain NUL bytes")
	}
	trimmed := strings.TrimSpace(string(data))
	if strings.ContainsAny(trimmed, "\r\n") {
		return "", fmt.Errorf("decoded cmdline must not contain embedded newlines")
	}
	return trimmed, nil
}
