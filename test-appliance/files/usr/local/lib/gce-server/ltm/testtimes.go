package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"thunk.org/gce-server/util/gcp"

	"github.com/sirupsen/logrus"
)

const (
	testTimesPrefix          = "test-times/"
	legacyCheckTimeObject    = "check-time.tar.gz"
	maxTestTimeFileBytes     = 2 << 20  // 2 MiB per test-times/<fs>.<tc>[.<flavor>]
	maxLegacyArchiveBytes    = 16 << 20 // 16 MiB compressed check-time.tar.gz
	maxLegacyDecompressed    = 64 << 20 // 64 MiB total decompressed bytes
	defaultMinTestTimeout    = 5 * time.Minute
	defaultTestTimeoutMargin = 2 * time.Minute
	exactTimeoutMultiplier   = 4.0
	sameFSTimeoutMultiplier  = 6.0
	stressSlowdownMultiplier = 2.0
	defaultStallGate         = 3 * time.Minute
	defaultPanicRebootGrace  = 5 * time.Minute
)

// TestTimeLookupSource describes where an expected test duration came from.
type TestTimeLookupSource int

const (
	LookupNone TestTimeLookupSource = iota
	LookupExact
	LookupSameFS
	LookupLegacyExact
	LookupLegacySameFS
)

func (s TestTimeLookupSource) label(flavor string) string {
	var base string
	switch s {
	case LookupExact:
		base = "exact"
	case LookupSameFS:
		base = "same-fs"
	case LookupLegacyExact:
		base = "legacy"
	case LookupLegacySameFS:
		base = "legacy-same-fs"
	default:
		return "default"
	}
	if flavor != "" {
		return base + ":" + flavor
	}
	return base
}

type testTimeObjectReader interface {
	ReadObject(gsPath string, maxBytes int64) ([]byte, error)
	GetFileNames(prefix string) ([]string, error)
}

type legacyCheckTimeDB struct {
	byFSConfig     map[string]map[string]map[string]time.Duration
	byFSMax        map[string]map[string]time.Duration
	byLegacyConfig map[string]map[string]time.Duration
}

// TestTimeStore caches per-(fs, config, flavor) floating-point EWMA durations
// from gs://<bucket>/test-times/ for one ShardScheduler run, with a lazy
// read-only fallback to legacy check-time.tar.gz for standard kernels only.
type TestTimeStore struct {
	reader testTimeObjectReader
	log    *logrus.Entry

	mu           sync.Mutex
	objects      map[string]map[string]time.Duration // object key -> test -> dur (nil map = negative cache)
	fsListed     map[string][]string                 // fs -> object names under test-times/<fs>.
	legacyLoaded bool
	legacyDB     *legacyCheckTimeDB
}

// NewTestTimeStore creates a per-run timing store backed by reader (which may
// be nil in offline tests that populate entries directly or test fallbacks).
func NewTestTimeStore(reader testTimeObjectReader, log *logrus.Entry) *TestTimeStore {
	return &TestTimeStore{
		reader:   reader,
		log:      log,
		objects:  make(map[string]map[string]time.Duration),
		fsListed: make(map[string][]string),
	}
}

// NormalizeConfigForTestTimes extracts (fs, tc) from a shard config like
// "ext4/4k" or "ext4:overlay/small" (stripping any base-FS prefix before ':').
func NormalizeConfigForTestTimes(cfg string) (fs string, tc string, ok bool) {
	cfg = strings.TrimSpace(cfg)
	fs, tc, ok = strings.Cut(cfg, "/")
	if !ok {
		return "", "", false
	}
	if idx := strings.IndexByte(fs, ':'); idx >= 0 {
		fs = fs[idx+1:]
	}
	if fs == "" || tc == "" || strings.ContainsAny(fs, "./") || strings.Contains(tc, "/") {
		return "", "", false
	}
	return fs, tc, true
}

// TestTimeObjectKey returns the GCS object path under test-times/ for (fs, tc, flavor).
func TestTimeObjectKey(fs, tc, flavor string) string {
	flavor = normalizeKernelFlavor(flavor)
	if flavor == "" {
		return fmt.Sprintf("%s%s.%s", testTimesPrefix, fs, tc)
	}
	return fmt.Sprintf("%s%s.%s.%s", testTimesPrefix, fs, tc, flavor)
}

// parseTestTimeObjectName parses "test-times/<fs>.<tc>[.<flavor>]".
// Trailing '/' HNS folder entries and unrecognized extra dot-suffixes return ok=false.
func parseTestTimeObjectName(objName string) (fs, tc, flavor string, ok bool) {
	if !strings.HasPrefix(objName, testTimesPrefix) {
		return "", "", "", false
	}
	rem := strings.TrimPrefix(objName, testTimesPrefix)
	if rem == "" || strings.Contains(rem, "/") {
		return "", "", "", false
	}
	fs, rest, ok := strings.Cut(rem, ".")
	if !ok || fs == "" || rest == "" {
		return "", "", "", false
	}
	for _, suffix := range []string{"kasan+lockdep", "kasan", "lockdep"} {
		dotSuffix := "." + suffix
		if strings.HasSuffix(rest, dotSuffix) {
			tc = strings.TrimSuffix(rest, dotSuffix)
			if tc == "" || strings.Contains(tc, ".") {
				return "", "", "", false
			}
			return fs, tc, suffix, true
		}
	}
	// Reject unknown extra dot-suffixes (e.g. future ".kcsan") so they are
	// never conflated with standard (flavor == "") timings.
	if strings.Contains(rest, ".") {
		return "", "", "", false
	}
	return fs, rest, "", true
}

// InferKernelFlavor infers "", "kasan", "lockdep", or "kasan+lockdep" from
// pre-boot metadata (kernel version tags from install-kconfig and kconfig_opts).
func InferKernelFlavor(kernelVersion, kconfigOpts string) string {
	hasKasan := false
	hasLockdep := false

	for _, tok := range strings.FieldsFunc(strings.ToLower(kernelVersion), func(r rune) bool {
		return r == '-' || r == '+' || r == '_' || r == '.' || r == ' '
	}) {
		switch tok {
		case "kasan":
			hasKasan = true
		case "lockdep":
			hasLockdep = true
		}
	}

	for _, tok := range strings.FieldsFunc(strings.ToLower(kconfigOpts), func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t'
	}) {
		switch tok {
		case "--kasan", "kasan":
			hasKasan = true
		case "--lockdep", "lockdep":
			hasLockdep = true
		}
	}

	switch {
	case hasKasan && hasLockdep:
		return "kasan+lockdep"
	case hasKasan:
		return "kasan"
	case hasLockdep:
		return "lockdep"
	default:
		return ""
	}
}

// ParseTestTimes parses "<test_name> <seconds>" lines with floating-point or
// integer durations, silently skipping blank, comment, or malformed lines.
func ParseTestTimes(r io.Reader) map[string]time.Duration {
	res := make(map[string]time.Duration)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 4096), 64*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		secs, err := strconv.ParseFloat(fields[1], 64)
		if err != nil || math.IsNaN(secs) || math.IsInf(secs, 0) || secs < 0 {
			continue
		}
		res[fields[0]] = time.Duration(math.Round(secs * float64(time.Second)))
	}
	return res
}

// ParseCheckTimeTarGz parses a legacy check-time.tar.gz archive in memory with
// strict decompression bounds.
func ParseCheckTimeTarGz(data []byte) (*legacyCheckTimeDB, error) {
	gzr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer gzr.Close()

	limitedStream := io.LimitReader(gzr, maxLegacyDecompressed+1)
	tr := tar.NewReader(limitedStream)
	db := &legacyCheckTimeDB{
		byFSConfig:     make(map[string]map[string]map[string]time.Duration),
		byFSMax:        make(map[string]map[string]time.Duration),
		byLegacyConfig: make(map[string]map[string]time.Duration),
	}

	var totalRead int64
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		if !strings.HasPrefix(name, "check.time.") || strings.Contains(name, "/") || strings.Contains(name, "..") {
			continue
		}
		rest := strings.TrimPrefix(name, "check.time.")
		if rest == "" {
			continue
		}

		entryBuf, err := io.ReadAll(io.LimitReader(tr, maxTestTimeFileBytes+1))
		if err != nil {
			return nil, err
		}
		if int64(len(entryBuf)) > maxTestTimeFileBytes {
			return nil, fmt.Errorf("check-time entry %q exceeds %d bytes", name, maxTestTimeFileBytes)
		}
		totalRead += int64(len(entryBuf))
		if totalRead > maxLegacyDecompressed {
			return nil, fmt.Errorf("check-time archive exceeds %d decompressed bytes", maxLegacyDecompressed)
		}

		entries := ParseTestTimes(bytes.NewReader(entryBuf))
		if len(entries) == 0 {
			continue
		}
		if fs, tc, ok := strings.Cut(rest, "."); ok && fs != "" && tc != "" {
			if db.byFSConfig[fs] == nil {
				db.byFSConfig[fs] = make(map[string]map[string]time.Duration)
			}
			db.byFSConfig[fs][tc] = entries
			if db.byFSMax[fs] == nil {
				db.byFSMax[fs] = make(map[string]time.Duration)
			}
			for testName, dur := range entries {
				if prev, exists := db.byFSMax[fs][testName]; !exists || dur > prev {
					db.byFSMax[fs][testName] = dur
				}
			}
		} else {
			db.byLegacyConfig[rest] = entries
		}
	}
	return db, nil
}

// Prewarm loads test-times objects for the run's assigned configs and inferred
// kernel flavor once before shards start.
func (s *TestTimeStore) Prewarm(configs []string, flavor string) {
	if s == nil || s.reader == nil {
		return
	}
	flavor = normalizeKernelFlavor(flavor)
	for _, cfg := range configs {
		fs, tc, ok := NormalizeConfigForTestTimes(cfg)
		if !ok {
			continue
		}
		s.loadObject(TestTimeObjectKey(fs, tc, flavor))
	}
}

func (s *TestTimeStore) loadObject(key string) map[string]time.Duration {
	s.mu.Lock()
	if tbl, ok := s.objects[key]; ok {
		s.mu.Unlock()
		return tbl
	}
	s.mu.Unlock()

	if s.reader == nil {
		return nil
	}
	data, err := s.reader.ReadObject(key, maxTestTimeFileBytes)
	var tbl map[string]time.Duration
	if err != nil {
		if !gcp.IsObjectNotExist(err) && s.log != nil {
			s.log.WithField("object", key).WithError(err).Warn("Failed to read test-times object from GCS")
		}
		tbl = nil
	} else {
		tbl = ParseTestTimes(bytes.NewReader(data))
	}

	s.mu.Lock()
	if existing, ok := s.objects[key]; ok {
		s.mu.Unlock()
		return existing
	}
	s.objects[key] = tbl
	s.mu.Unlock()
	return tbl
}

func (s *TestTimeStore) listFSObjects(fs string) []string {
	s.mu.Lock()
	if names, ok := s.fsListed[fs]; ok {
		s.mu.Unlock()
		return names
	}
	s.mu.Unlock()

	if s.reader == nil {
		return nil
	}
	prefix := testTimesPrefix + fs + "."
	names, err := s.reader.GetFileNames(prefix)
	if err != nil {
		if s.log != nil {
			s.log.WithField("prefix", prefix).WithError(err).Warn("Failed to list test-times objects from GCS")
		}
		names = nil
	}

	s.mu.Lock()
	if existing, ok := s.fsListed[fs]; ok {
		s.mu.Unlock()
		return existing
	}
	s.fsListed[fs] = names
	s.mu.Unlock()
	return names
}

func (s *TestTimeStore) loadLegacyDB() *legacyCheckTimeDB {
	s.mu.Lock()
	if s.legacyLoaded {
		db := s.legacyDB
		s.mu.Unlock()
		return db
	}
	s.mu.Unlock()

	if s.reader == nil {
		s.mu.Lock()
		s.legacyLoaded = true
		s.mu.Unlock()
		return nil
	}

	var db *legacyCheckTimeDB
	data, err := s.reader.ReadObject(legacyCheckTimeObject, maxLegacyArchiveBytes)
	if err != nil {
		if gcp.IsObjectNotExist(err) {
			if s.log != nil {
				s.log.Info("Legacy check-time.tar.gz not found in bucket")
			}
		} else if s.log != nil {
			s.log.WithError(err).Warn("Failed to read legacy check-time.tar.gz from GCS")
		}
	} else {
		parsed, perr := ParseCheckTimeTarGz(data)
		if perr != nil {
			if s.log != nil {
				s.log.WithError(perr).Warn("Failed to parse legacy check-time.tar.gz; ignoring")
			}
		} else {
			db = parsed
		}
	}

	s.mu.Lock()
	if !s.legacyLoaded {
		s.legacyDB = db
		s.legacyLoaded = true
	}
	res := s.legacyDB
	s.mu.Unlock()
	return res
}

// Lookup returns the expected duration and lookup tier for (cfg, flavor, testName).
// It never extrapolates across different filesystems or mixes standard timings
// into KASAN/lockdep runs.
func (s *TestTimeStore) Lookup(cfg, flavor, testName string) (time.Duration, TestTimeLookupSource) {
	if s == nil || testName == "" {
		return 0, LookupNone
	}
	fs, tc, ok := NormalizeConfigForTestTimes(cfg)
	if !ok {
		return 0, LookupNone
	}
	flavor = normalizeKernelFlavor(flavor)

	// Tier 1: exact test-times/<fs>.<tc>[.<flavor>]
	exactKey := TestTimeObjectKey(fs, tc, flavor)
	if tbl := s.loadObject(exactKey); tbl != nil {
		if dur, exists := tbl[testName]; exists {
			return dur, LookupExact
		}
	}

	// Tier 2: max across other configs of the same filesystem and exact same flavor.
	var sameFSMax time.Duration
	foundSameFS := false
	for _, objName := range s.listFSObjects(fs) {
		objFS, objTC, objFlavor, valid := parseTestTimeObjectName(objName)
		if !valid || objFS != fs || objFlavor != flavor || objTC == tc {
			continue
		}
		if tbl := s.loadObject(objName); tbl != nil {
			if dur, exists := tbl[testName]; exists {
				if !foundSameFS || dur > sameFSMax {
					sameFSMax = dur
					foundSameFS = true
				}
			}
		}
	}
	if foundSameFS {
		return sameFSMax, LookupSameFS
	}

	// Tier 3: legacy check-time.tar.gz fallback ONLY for standard kernels.
	if flavor == "" {
		if db := s.loadLegacyDB(); db != nil {
			if byTC := db.byFSConfig[fs]; byTC != nil {
				if tbl := byTC[tc]; tbl != nil {
					if dur, exists := tbl[testName]; exists {
						return dur, LookupLegacyExact
					}
				}
			}
			if byMax := db.byFSMax[fs]; byMax != nil {
				if dur, exists := byMax[testName]; exists {
					return dur, LookupLegacySameFS
				}
			}
			if fs == "ext4" {
				if tbl := db.byLegacyConfig[tc]; tbl != nil {
					if dur, exists := tbl[testName]; exists {
						return dur, LookupLegacySameFS
					}
				}
			}
		}
	}

	return 0, LookupNone
}

// ShardTimeoutContext carries run- and shard-level parameters affecting test
// timeouts (extensible with CPU/disk hints from #11 in the future).
type ShardTimeoutContext struct {
	MonitorTimeout   time.Duration
	NoPerTestTimeout bool
	SoakDuration     time.Duration
	HasStress        bool
}

// parseSoakDuration parses xfstests SOAK_DURATION strings (Go durations like
// "3m"/"1h30m", bare integer seconds like "180", or day suffixes like "1d").
func parseSoakDuration(raw string) (time.Duration, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	if secs, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(secs) && !math.IsInf(secs, 0) && secs > 0 {
		return time.Duration(math.Round(secs * float64(time.Second))), true
	}
	if strings.HasSuffix(raw, "d") {
		numPart := strings.TrimSuffix(raw, "d")
		if days, err := strconv.ParseFloat(numPart, 64); err == nil && !math.IsNaN(days) && !math.IsInf(days, 0) && days > 0 {
			return time.Duration(math.Round(days * float64(24*time.Hour))), true
		}
		return 0, false
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d, true
	}
	return 0, false
}

// ParseRunModifiers extracts soak duration and stress flags from origCmd and
// validArgs so per-test timeouts never cut off soak or stress runs early.
func ParseRunModifiers(origCmd string, validArgs []string) (soakDuration time.Duration, hasStress bool) {
	allTokens := append(strings.Fields(origCmd), validArgs...)
	explicitSoak := false
	for i := 0; i < len(allTokens); i++ {
		tok := allTokens[i]
		switch {
		case tok == "smoke":
			if !explicitSoak && soakDuration == 0 {
				soakDuration = 3 * time.Minute
			}
		case tok == "--soak-duration" && i+1 < len(allTokens):
			if d, ok := parseSoakDuration(allTokens[i+1]); ok {
				soakDuration = d
				explicitSoak = true
			}
			i++
		case strings.HasPrefix(tok, "--soak-duration="):
			if d, ok := parseSoakDuration(strings.TrimPrefix(tok, "--soak-duration=")); ok {
				soakDuration = d
				explicitSoak = true
			}
		case tok == "--stress-cpu" || tok == "--stress-mem" || tok == "--stress-opts" ||
			strings.HasPrefix(tok, "--stress-cpu=") ||
			strings.HasPrefix(tok, "--stress-mem=") ||
			strings.HasPrefix(tok, "--stress-opts="):
			hasStress = true
		}
	}
	return soakDuration, hasStress
}

// ComputeTestTimeout computes the effective monitoring timeout and descriptive
// source tag for the given shard state.
func ComputeTestTimeout(store *TestTimeStore, ctx ShardTimeoutContext, cfg, flavor, testName string) (time.Duration, string) {
	ceiling := ctx.MonitorTimeout
	if ceiling <= 0 {
		ceiling = defaultMonitorTimeout
	}
	if ctx.NoPerTestTimeout {
		return ceiling, "fixed"
	}
	if testName == "" {
		return ceiling, "phase"
	}
	if store == nil {
		return ceiling, "default"
	}

	flavor = normalizeKernelFlavor(flavor)
	expected, src := store.Lookup(cfg, flavor, testName)
	if src == LookupNone {
		return ceiling, "default"
	}

	mult := exactTimeoutMultiplier
	if src == LookupSameFS || src == LookupLegacySameFS {
		mult = sameFSTimeoutMultiplier
	}
	floor := defaultMinTestTimeout
	margin := defaultTestTimeoutMargin

	// If the user explicitly raised --monitor-timeout above 1h (e.g. for a slow
	// debug kernel), scale the floor and multiplier proportionally.
	if ceiling > defaultMonitorTimeout {
		scale := float64(ceiling) / float64(defaultMonitorTimeout)
		mult *= scale
		floor = time.Duration(math.Round(float64(floor) * scale))
	}
	if ctx.HasStress {
		mult *= stressSlowdownMultiplier
	}
	if ctx.SoakDuration > 0 {
		soakFloor := ctx.SoakDuration*2 + 2*time.Minute
		if soakFloor > floor {
			floor = soakFloor
		}
	}

	eff := time.Duration(math.Round(float64(expected)*mult)) + margin
	if eff < floor {
		eff = floor
	}
	if eff > ceiling {
		eff = ceiling
	}
	return eff.Round(time.Second), src.label(flavor)
}
