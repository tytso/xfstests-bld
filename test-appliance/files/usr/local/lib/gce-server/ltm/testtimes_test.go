package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"thunk.org/gce-server/util/gcp"
)

type fakeObjectReader struct {
	mu      sync.Mutex
	objects map[string][]byte
	reads   map[string]int
	lists   map[string]int
}

func newFakeObjectReader(objs map[string][]byte) *fakeObjectReader {
	cp := make(map[string][]byte, len(objs))
	for k, v := range objs {
		cp[k] = v
	}
	return &fakeObjectReader{
		objects: cp,
		reads:   make(map[string]int),
		lists:   make(map[string]int),
	}
}

func (f *fakeObjectReader) ReadObject(gsPath string, maxBytes int64) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads[gsPath]++
	data, ok := f.objects[gsPath]
	if !ok {
		return nil, gcp.ErrObjectNotExist
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("object %s exceeds maxBytes %d", gsPath, maxBytes)
	}
	return data, nil
}

func (f *fakeObjectReader) GetFileNames(prefix string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists[prefix]++
	var out []string
	for k := range f.objects {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out, nil
}

func buildTestTarGz(t *testing.T, members map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	for name, body := range members {
		b := []byte(body)
		if err := tw.WriteHeader(&tar.Header{
			Name:     name,
			Mode:     0644,
			Size:     int64(len(b)),
			Typeflag: tar.TypeReg,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(b); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestNormalizeConfigAndObjectNamingAndFlavorInference(t *testing.T) {
	if fs, tc, ok := NormalizeConfigForTestTimes("ext4/4k"); !ok || fs != "ext4" || tc != "4k" {
		t.Fatalf("NormalizeConfigForTestTimes(ext4/4k) = (%q, %q, %v)", fs, tc, ok)
	}
	if fs, tc, ok := NormalizeConfigForTestTimes("ext4:overlay/small"); !ok || fs != "overlay" || tc != "small" {
		t.Fatalf("NormalizeConfigForTestTimes(ext4:overlay/small) = (%q, %q, %v)", fs, tc, ok)
	}
	if _, _, ok := NormalizeConfigForTestTimes("badcfg"); ok {
		t.Fatal("expected invalid config without '/' to fail")
	}

	if got := TestTimeObjectKey("ext4", "4k", ""); got != "test-times/ext4.4k" {
		t.Errorf("got %q, want test-times/ext4.4k", got)
	}
	if got := TestTimeObjectKey("ext4", "1k", "kasan"); got != "test-times/ext4.1k.kasan" {
		t.Errorf("got %q, want test-times/ext4.1k.kasan", got)
	}
	if got := TestTimeObjectKey("xfs", "64k", "lockdep+kasan"); got != "test-times/xfs.64k.kasan+lockdep" {
		t.Errorf("got %q, want test-times/xfs.64k.kasan+lockdep", got)
	}

	// parseTestTimeObjectName must reject HNS trailing '/' and unknown flavor suffixes.
	for _, bad := range []string{"test-times/", "test-times/ext4.4k/", "test-times/ext4.4k.kcsan", "other/ext4.4k"} {
		if _, _, _, ok := parseTestTimeObjectName(bad); ok {
			t.Errorf("expected parseTestTimeObjectName(%q) to return ok=false", bad)
		}
	}
	if fs, tc, fl, ok := parseTestTimeObjectName("test-times/xfs.64k.kasan+lockdep"); !ok || fs != "xfs" || tc != "64k" || fl != "kasan+lockdep" {
		t.Errorf("unexpected parse result: (%q, %q, %q, %v)", fs, tc, fl, ok)
	}

	for _, tc := range []struct {
		kver, kopts, want string
	}{
		{"6.18.0-xfstests", "", ""},
		{"6.18.0-xfstests-kasan", "", "kasan"},
		{"6.18.0-xfstests-lockdep", "", "lockdep"},
		{"6.18.0-xfstests-kasan-lockdep", "", "kasan+lockdep"},
		{"6.18.0", "--kasan,--lockdep", "kasan+lockdep"},
		{"6.18.0-kasan", "--lockdep", "kasan+lockdep"},
	} {
		if got := InferKernelFlavor(tc.kver, tc.kopts); got != tc.want {
			t.Errorf("InferKernelFlavor(%q, %q) = %q, want %q", tc.kver, tc.kopts, got, tc.want)
		}
	}
}

func TestTestTimeStoreLookupPrecedenceAndFlavorIsolation(t *testing.T) {
	legacyTar := buildTestTarGz(t, map[string]string{
		"check.time.ext4.4k":     "generic/001 4\ngeneric/050 90\n",
		"check.time.ext4.big":    "generic/051 150\n",
		"check.time.legacyonly":  "generic/052 75\n",
		"./check.time.btrfs.4k":  "generic/001 300\n",
	})
	reader := newFakeObjectReader(map[string][]byte{
		"test-times/ext4.4k":                []byte("generic/001 3.25\ngeneric/224 120.50\n"),
		"test-times/ext4.1k":                []byte("generic/224 180.00\ngeneric/300 45.00\n"),
		"test-times/ext4.4k.kasan":          []byte("generic/001 18.50\n"),
		"test-times/ext4.1k.kasan":          []byte("generic/300 95.00\n"),
		"test-times/ext4.4k.kcsan":          []byte("generic/999 1.00\n"), // unknown flavor, must be ignored
		"test-times/ext4.4k/":               []byte(""),                   // HNS folder marker
		"test-times/overlay.small":          []byte("overlay/001 12.00\n"),
		"check-time.tar.gz":                 legacyTar,
	})

	store := NewTestTimeStore(reader, nil)
	store.Prewarm([]string{"ext4/4k", "ext4:overlay/small"}, "")

	// Tier 1: exact match from test-times/
	if d, src := store.Lookup("ext4/4k", "", "generic/224"); src != LookupExact || d != 120500*time.Millisecond {
		t.Fatalf("exact lookup = (%v, %v), want (120.5s, exact)", d, src)
	}
	// Overlay FS_PREFIX stripping
	if d, src := store.Lookup("ext4:overlay/small", "", "overlay/001"); src != LookupExact || d != 12*time.Second {
		t.Fatalf("overlay lookup = (%v, %v), want (12s, exact)", d, src)
	}
	// Tier 2: same-FS max (ext4/encrypt misses exact, hits ext4/1k max=180s for generic/224)
	if d, src := store.Lookup("ext4/encrypt", "", "generic/224"); src != LookupSameFS || d != 180*time.Second {
		t.Fatalf("same-fs lookup = (%v, %v), want (180s, same-fs)", d, src)
	}
	// Tier 3: legacy check-time.tar.gz fallback for standard kernel (flavor == "")
	if d, src := store.Lookup("ext4/4k", "", "generic/050"); src != LookupLegacyExact || d != 90*time.Second {
		t.Fatalf("legacy exact lookup = (%v, %v), want (90s, legacy-exact)", d, src)
	}
	if d, src := store.Lookup("ext4/legacyonly", "", "generic/052"); src != LookupLegacySameFS || d != 75*time.Second {
		t.Fatalf("legacy config lookup = (%v, %v), want (75s, legacy-same-fs)", d, src)
	}
	// Flavor isolation: kasan gets exact kasan time, same-fs kasan time,
	// and NEVER falls back to standard test-times or legacy check-time.tar.gz.
	if d, src := store.Lookup("ext4/4k", "kasan", "generic/001"); src != LookupExact || d != 18500*time.Millisecond {
		t.Fatalf("kasan exact = (%v, %v), want (18.5s, exact)", d, src)
	}
	if d, src := store.Lookup("ext4/4k", "kasan", "generic/300"); src != LookupSameFS || d != 95*time.Second {
		t.Fatalf("kasan same-fs = (%v, %v), want (95s, same-fs)", d, src)
	}
	if d, src := store.Lookup("ext4/4k", "kasan", "generic/224"); src != LookupNone || d != 0 {
		t.Fatalf("kasan must NOT inherit standard ext4/4k time, got (%v, %v)", d, src)
	}
	if d, src := store.Lookup("ext4/4k", "kasan+lockdep", "generic/001"); src != LookupNone || d != 0 {
		t.Fatalf("kasan+lockdep must NOT inherit kasan or standard time, got (%v, %v)", d, src)
	}
	// No cross-FS extrapolation: xfs misses even though ext4 has generic/001.
	if d, src := store.Lookup("xfs/4k", "", "generic/001"); src != LookupNone || d != 0 {
		t.Fatalf("xfs must NOT inherit ext4/btrfs time, got (%v, %v)", d, src)
	}
	// Unknown third-segment flavor (kcsan) must not pollute standard lookup.
	if d, src := store.Lookup("ext4/encrypt", "", "generic/999"); src != LookupNone || d != 0 {
		t.Fatalf("unknown flavor kcsan polluted standard lookup: (%v, %v)", d, src)
	}
	// Negative cache: repeated lookups of missing xfs/4k only read GCS once.
	store.Lookup("xfs/4k", "", "generic/002")
	if got := reader.reads["test-times/xfs.4k"]; got != 1 {
		t.Errorf("expected negative cache on missing object (1 read), got %d reads", got)
	}
}

func TestComputeTestTimeoutAndModifiers(t *testing.T) {
	reader := newFakeObjectReader(map[string][]byte{
		"test-times/ext4.4k":              []byte("generic/001 3.25\ngeneric/224 120.50\ngeneric/475 300.00\ngeneric/027 1800.00\n"),
		"test-times/xfs.64k.kasan+lockdep": []byte("generic/224 420.00\n"),
	})
	store := NewTestTimeStore(reader, nil)

	base := ShardTimeoutContext{MonitorTimeout: time.Hour}

	cases := []struct {
		name    string
		ctx     ShardTimeoutContext
		cfg     string
		flavor  string
		test    string
		wantDur time.Duration
		wantSrc string
	}{
		{"fast clamped to 5m floor", base, "ext4/4k", "", "generic/001", 5 * time.Minute, "exact"},
		{"medium 4x+2m", base, "ext4/4k", "", "generic/224", 10*time.Minute + 2*time.Second, "exact"},
		{"5m test -> 22m", base, "ext4/4k", "", "generic/475", 22 * time.Minute, "exact"},
		{"long capped at 1h", base, "ext4/4k", "", "generic/027", time.Hour, "exact"},
		{"same-fs 6x+2m", base, "ext4/1k", "", "generic/224", 14*time.Minute + 3*time.Second, "same-fs"},
		{"kasan+lockdep exact", base, "xfs/64k", "kasan+lockdep", "generic/224", 30 * time.Minute, "exact:kasan+lockdep"},
		{"unknown test -> ceiling", ShardTimeoutContext{MonitorTimeout: 10 * time.Minute}, "ext4/4k", "", "selftest/006", 10 * time.Minute, "default"},
		{"non-test phase -> ceiling", base, "ext4/4k", "", "", time.Hour, "phase"},
		{"no-per-test-timeout", ShardTimeoutContext{MonitorTimeout: time.Hour, NoPerTestTimeout: true}, "ext4/4k", "", "generic/001", time.Hour, "fixed"},
		{"short monitor-timeout clamps floor", ShardTimeoutContext{MonitorTimeout: 3 * time.Minute}, "ext4/4k", "", "generic/001", 3 * time.Minute, "exact"},
		{"soak 3m raises floor to 8m", ShardTimeoutContext{MonitorTimeout: time.Hour, SoakDuration: 3 * time.Minute}, "ext4/4k", "", "generic/001", 8 * time.Minute, "exact"},
		{"stress doubles multiplier", ShardTimeoutContext{MonitorTimeout: time.Hour, HasStress: true}, "ext4/4k", "", "generic/224", 18*time.Minute + 4*time.Second, "exact"},
		{"monitor-timeout 2h scales floor & mult", ShardTimeoutContext{MonitorTimeout: 2 * time.Hour}, "ext4/4k", "", "generic/001", 10 * time.Minute, "exact"},
		{"monitor-timeout 2h scales 5m test", ShardTimeoutContext{MonitorTimeout: 2 * time.Hour}, "ext4/4k", "", "generic/475", 42 * time.Minute, "exact"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotDur, gotSrc := ComputeTestTimeout(store, tc.ctx, tc.cfg, tc.flavor, tc.test)
			if gotDur != tc.wantDur || gotSrc != tc.wantSrc {
				t.Errorf("got (%v, %q), want (%v, %q)", gotDur, gotSrc, tc.wantDur, tc.wantSrc)
			}
		})
	}
}

func TestParseRunModifiers(t *testing.T) {
	soak, stress := ParseRunModifiers("ltm smoke", []string{"-g", "quick"})
	if soak != 3*time.Minute || stress {
		t.Errorf("smoke: got soak=%v stress=%v, want 3m false", soak, stress)
	}
	soak, stress = ParseRunModifiers("ltm smoke --soak-duration 20m --stress-cpu 2", nil)
	if soak != 20*time.Minute || !stress {
		t.Errorf("explicit soak+stress: got soak=%v stress=%v, want 20m true", soak, stress)
	}
	soak, stress = ParseRunModifiers("ltm --soak-duration=1d", nil)
	if soak != 24*time.Hour || stress {
		t.Errorf("1d soak: got soak=%v stress=%v, want 24h false", soak, stress)
	}
	soak, stress = ParseRunModifiers("ltm --soak-duration 300 --stress-mem=512M", nil)
	if soak != 300*time.Second || !stress {
		t.Errorf("bare seconds+stress-mem: got soak=%v stress=%v, want 300s true", soak, stress)
	}
}

func TestParseCheckTimeTarGzHandlesCorruptAndOversized(t *testing.T) {
	if _, err := ParseCheckTimeTarGz([]byte("not-a-gzip")); err == nil {
		t.Fatal("expected error for corrupt gzip")
	}
	// Missing legacy tarball does not crash store.
	emptyStore := NewTestTimeStore(newFakeObjectReader(nil), nil)
	if d, src := emptyStore.Lookup("ext4/4k", "", "generic/001"); src != LookupNone || d != 0 {
		t.Fatalf("empty store lookup = (%v, %v), want (0, none)", d, src)
	}
}
