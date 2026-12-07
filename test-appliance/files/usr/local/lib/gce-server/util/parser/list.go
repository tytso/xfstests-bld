package parser

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"thunk.org/gce-server/util/check"
)

// cppPath is the C preprocessor binary used to expand configuration .list
// files. Overridden in unit tests.
var cppPath = "cpp"

// KernelVersion represents a parsed Linux kernel major.patchlevel.sublevel
// version matching <linux/version.h>.
type KernelVersion struct {
	Major      int
	Patchlevel int
	Sublevel   int
}

// Code returns LINUX_VERSION_CODE matching KERNEL_VERSION(a,b,c) in
// <linux/version.h> (with sublevel clamped to 255).
func (kv KernelVersion) Code() int {
	sub := kv.Sublevel
	if sub > 255 {
		sub = 255
	}
	return (kv.Major << 16) + (kv.Patchlevel << 8) + sub
}

var kernelVersionRe = regexp.MustCompile(`^([0-9]+)\.([0-9]+)(?:\.([0-9]+))?(?:$|[^0-9])`)

// ParseKernelVersion parses a Linux kernel version string from kernel.release,
// bzImage headers, Debian package versions (including optional epoch), or
// git describe tags (with optional leading 'v'/'V'). Missing sublevels default
// to 0. Returns ok=false for empty or non-numeric strings (such as
// "next-20261205" or "unknown_kernel_version").
func ParseKernelVersion(raw string) (KernelVersion, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return KernelVersion{}, false
	}
	// Strip optional Debian package epoch prefix (e.g. "1:6.12.0-1").
	if colon := strings.IndexByte(s, ':'); colon > 0 {
		allDigits := true
		for i := 0; i < colon; i++ {
			if s[i] < '0' || s[i] > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			s = s[colon+1:]
		}
	}
	if len(s) > 0 && (s[0] == 'v' || s[0] == 'V') {
		s = s[1:]
	}
	m := kernelVersionRe.FindStringSubmatch(s)
	if m == nil {
		return KernelVersion{}, false
	}
	major, err := strconv.Atoi(m[1])
	if err != nil {
		return KernelVersion{}, false
	}
	patchlevel, err := strconv.Atoi(m[2])
	if err != nil {
		return KernelVersion{}, false
	}
	sublevel := 0
	if m[3] != "" {
		sublevel, err = strconv.Atoi(m[3])
		if err != nil {
			return KernelVersion{}, false
		}
	}
	return KernelVersion{
		Major:      major,
		Patchlevel: patchlevel,
		Sublevel:   sublevel,
	}, true
}

// CanonicalArch maps raw architecture names (from uname -m, --arch, or GCS
// arch= metadata) to Debian-style canonical names and BITS_PER_LONG values,
// matching canonicalize_kernel_arch in test-appliance/files/root/runtests_utils.
// Empty, unknown, or ambiguous ("x86") values return ok=false.
func CanonicalArch(raw string) (canon string, bitsPerLong int, ok bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case s == "amd64" || s == "x86_64" || s == "x86-64":
		return "amd64", 64, true
	case s == "arm64" || s == "aarch64":
		return "arm64", 64, true
	case s == "i386" || s == "i486" || s == "i586" || s == "i686":
		return "i386", 32, true
	case s == "riscv64":
		return "riscv64", 64, true
	case s == "ppc64le" || s == "ppc64el":
		return "ppc64el", 64, true
	case s == "ppc64":
		return "ppc64", 64, true
	case s == "s390x":
		return "s390x", 64, true
	case strings.HasPrefix(s, "arm"):
		return "arm", 32, true
	case s == "riscv32":
		return "riscv32", 32, true
	default:
		return "", 0, false
	}
}

// Options controls kernel- and architecture-aware preprocessing of
// configuration .list files.
type Options struct {
	// KernelVersion is the target kernel version string. If empty or
	// unparseable, LINUX_VERSION_* macros are left undefined.
	KernelVersion string
	// KernelArch is the target kernel architecture. If empty, unknown, or
	// ambiguous ("x86"), ARCH_* and BITS_PER_LONG macros are left undefined.
	KernelArch string
	// AllowConditionalEmpty permits a .list file that contains preprocessor
	// conditionals (#if/#ifdef/#ifndef) to expand to zero configurations
	// without error (for pre-validating requests before KCS builds a kernel).
	// Unconditional empty .list files are still rejected.
	AllowConditionalEmpty bool
	// Warnf, if non-nil, receives warning messages when a .list file uses
	// conditionals while target kernel version or architecture is unknown.
	Warnf func(format string, args ...interface{})
}

func buildKernelCppDefs(kernelVersion, kernelArch string) (preamble string, hasVer bool, hasArch bool) {
	var b strings.Builder
	b.WriteString("#define KERNEL_VERSION(a,b,c) (((a) << 16) + ((b) << 8) + ((c) > 255 ? 255 : (c)))\n")
	if kv, ok := ParseKernelVersion(kernelVersion); ok {
		hasVer = true
		fmt.Fprintf(&b, "#define LINUX_VERSION_MAJOR %d\n", kv.Major)
		fmt.Fprintf(&b, "#define LINUX_VERSION_PATCHLEVEL %d\n", kv.Patchlevel)
		fmt.Fprintf(&b, "#define LINUX_VERSION_SUBLEVEL %d\n", kv.Sublevel)
		fmt.Fprintf(&b, "#define LINUX_VERSION_CODE %d\n", kv.Code())
	}
	if canon, bits, ok := CanonicalArch(kernelArch); ok {
		hasArch = true
		fmt.Fprintf(&b, "#define ARCH_%s 1\n", strings.ToUpper(canon))
		fmt.Fprintf(&b, "#define BITS_PER_LONG %d\n", bits)
	}
	return b.String(), hasVer, hasArch
}

var (
	condDirectiveRe    = regexp.MustCompile(`^[ \t]*#[ \t]*(if|ifdef|ifndef)\b`)
	includeDirectiveRe = regexp.MustCompile(`^[ \t]*#[ \t]*include[ \t]+"([^"]+)"`)
)

// stripCComments replaces C/C++ comments with spaces while preserving newlines
// so line-anchored directive detection ignores commented-out directives.
func stripCComments(src []byte) string {
	var out strings.Builder
	out.Grow(len(src))
	inBlock := false
	for i := 0; i < len(src); i++ {
		if inBlock {
			if src[i] == '\n' {
				out.WriteByte('\n')
			} else if src[i] == '*' && i+1 < len(src) && src[i+1] == '/' {
				inBlock = false
				i++
			}
			continue
		}
		if src[i] == '/' && i+1 < len(src) {
			if src[i+1] == '/' {
				for i < len(src) && src[i] != '\n' {
					i++
				}
				if i < len(src) {
					out.WriteByte('\n')
				}
				continue
			}
			if src[i+1] == '*' {
				inBlock = true
				out.WriteByte(' ')
				i++
				continue
			}
		}
		out.WriteByte(src[i])
	}
	return out.String()
}

func hasConditionalDirectives(content []byte, includeDir string, depth int) bool {
	if depth > 8 {
		return false
	}
	cleaned := stripCComments(content)
	for _, line := range strings.Split(cleaned, "\n") {
		if condDirectiveRe.MatchString(line) {
			return true
		}
		if m := includeDirectiveRe.FindStringSubmatch(line); m != nil {
			incPath := filepath.Join(includeDir, filepath.Clean(m[1]))
			if incData, err := os.ReadFile(incPath); err == nil {
				if hasConditionalDirectives(incData, includeDir, depth+1) {
					return true
				}
			}
		}
	}
	return false
}

func firstNonEmptyLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// expandConfigList preprocesses <xfsPath>/fs/<fs>/cfg/<cfg>.list using cpp
// with kernel version and architecture macros, validates each resulting config
// entry, and returns the canonicalized config names.
func expandConfigList(configArg, fs, cfg, listFile string, opts Options) ([]string, bool, error) {
	content, err := os.ReadFile(listFile)
	if err != nil {
		return nil, false, err
	}

	includeDir := filepath.Dir(listFile)
	hasCond := hasConditionalDirectives(content, includeDir, 0)
	preamble, hasVer, hasArch := buildKernelCppDefs(opts.KernelVersion, opts.KernelArch)

	if hasCond && opts.Warnf != nil {
		switch {
		case !hasVer && !hasArch:
			opts.Warnf("expanding conditional %s/%s.list with unknown kernel version (%q) and architecture (%q)",
				fs, cfg, opts.KernelVersion, opts.KernelArch)
		case !hasVer:
			opts.Warnf("expanding conditional %s/%s.list with unknown kernel version (%q)",
				fs, cfg, opts.KernelVersion)
		case !hasArch:
			opts.Warnf("expanding conditional %s/%s.list with unknown kernel architecture (%q)",
				fs, cfg, opts.KernelArch)
		}
	}

	var stdinBuf bytes.Buffer
	stdinBuf.WriteString(preamble)
	stdinBuf.Write(content)
	if len(content) == 0 || content[len(content)-1] != '\n' {
		stdinBuf.WriteByte('\n')
	}

	cmd := exec.Command(cppPath, "-undef", "-P", "-I", includeDir)
	cmd.Stdin = &stdinBuf
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if msg := firstNonEmptyLine(stderr.String()); msg != "" {
			return nil, false, fmt.Errorf("invalid config %q: failed to preprocess %s/%s.list: %s",
				configArg, fs, cfg, msg)
		}
		return nil, false, fmt.Errorf("invalid config %q: failed to preprocess %s/%s.list: %w",
			configArg, fs, cfg, err)
	}

	configLines := []string{}
	for _, line := range strings.Split(stdout.String(), "\n") {
		entry := strings.TrimSpace(line)
		if entry == "" {
			continue
		}
		if err := check.ValidateTestID(entry); err != nil {
			return nil, false, fmt.Errorf("invalid config %q: invalid entry %q in %s/%s.list: %w",
				configArg, entry, fs, cfg, err)
		}
		resolved := configAlias(fs, entry)
		targetFile := fmt.Sprintf("%s/fs/%s/cfg/%s", xfsPath, fs, resolved)
		if !check.FileExists(targetFile) {
			return nil, false, fmt.Errorf("invalid config %q: unknown configuration %s/%s (from %s/%s.list)",
				configArg, fs, resolved, fs, cfg)
		}
		configLines = append(configLines, resolved)
	}

	if len(configLines) == 0 {
		if hasCond && opts.AllowConditionalEmpty {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("invalid config %q: %s/%s.list is empty", configArg, fs, cfg)
	}
	return configLines, false, nil
}
