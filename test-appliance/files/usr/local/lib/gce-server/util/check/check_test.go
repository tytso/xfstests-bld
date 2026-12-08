package check

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

func TestValidateTestID(t *testing.T) {
	validIDs := []string{
		"20261122025400",
		"20261122025400-0001",
		"20261122025400-c870e04e",
		"test",
		"test-20261122-amd64",
		"testkcs-20261122-arm64",
		"test.20261122",
		"my_test_run_01",
		"v6.18.22-rc1",
		"github.com-XiaoyangShen-spinner_test.git-381e3d6d",
		"git.kernel.org-elder-linux.git-7353b8c3",
	}

	for _, id := range validIDs {
		if err := ValidateTestID(id); err != nil {
			t.Errorf("expected ValidateTestID(%q) to succeed, got error: %v", id, err)
		}
	}

	invalidIDs := []string{
		"",
		"-",
		"-test",
		"--foo",
		"/",
		"\\",
		".",
		"..",
		"../etc",
		"foo/..",
		"foo/bar",
		"/etc/passwd",
		"foo\\bar",
		"foo..bar",
		".../foo",
		"foo\x00bar",
		"foo bar",
		"foo\tbar",
		"foo\nbar",
		"foo\rbar",
		" test",
		"test ",
		"\x1b[31mtest",
		"test\x7f",
	}

	for _, id := range invalidIDs {
		if err := ValidateTestID(id); err == nil {
			t.Errorf("expected ValidateTestID(%q) to fail, but got nil error", id)
		}
	}
}

func TestValidPassword(t *testing.T) {
	if !ValidPassword("s3cr3tP4ssw0rd!", "s3cr3tP4ssw0rd!") {
		t.Error("expected matching non-empty password to succeed")
	}
	if ValidPassword("wrong", "s3cr3tP4ssw0rd!") {
		t.Error("expected mismatched password to fail")
	}
	if ValidPassword("", "s3cr3tP4ssw0rd!") {
		t.Error("expected empty provided password to fail")
	}
	if ValidPassword("", "") {
		t.Error("expected empty expected password to fail")
	}
	if ValidPassword("s3cr3t", "") {
		t.Error("expected non-empty provided with empty expected password to fail")
	}
}

func TestLimitedRunAndOutputReleaseCapperOnLimiterError(t *testing.T) {
	origLimiter := limiter
	t.Cleanup(func() {
		limiter = origLimiter
	})

	// A burst of 0 causes limiter.Wait() to return an error immediately.
	limiter = rate.NewLimiter(rate.Every(time.Second), 0)

	for i := 0; i < cmdCap*2; i++ {
		if err := LimitedRun(exec.Command("true"), "", EmptyEnv, io.Discard, io.Discard); err == nil {
			t.Fatal("expected LimitedRun to fail when limiter burst is 0")
		}
		if _, err := LimitedOutput(exec.Command("true"), "", EmptyEnv, io.Discard); err == nil {
			t.Fatal("expected LimitedOutput to fail when limiter burst is 0")
		}
	}

	if got := len(capper); got != 0 {
		t.Fatalf("expected 0 leaked capper slots, got %d", got)
	}
}

func TestLimitedRunConcurrentDoesNotLeakSlots(t *testing.T) {
	origLimiter := limiter
	t.Cleanup(func() {
		limiter = origLimiter
	})
	limiter = rate.NewLimiter(rate.Inf, cmdCap)

	var wg sync.WaitGroup
	for i := 0; i < cmdCap*2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := LimitedRun(exec.Command("true"), "", EmptyEnv, io.Discard, io.Discard); err != nil {
				t.Errorf("LimitedRun failed: %v", err)
			}
		}()
	}
	wg.Wait()

	if got := len(capper); got != 0 {
		t.Fatalf("expected 0 leaked capper slots after concurrent runs, got %d", got)
	}
}

func TestValidateGitRepoURL(t *testing.T) {
	validURLs := []string{
		"https://github.com/tytso/ext4.git",
		"https://github.com/XiaoyangShen/spinner_test.git",
		"git://git.kernel.org/pub/scm/linux/kernel/git/elder/linux.git",
		"https://kernel.googlesource.com/pub/scm/linux/kernel/git/stable/linux.git",
		"https://kernel.googlesource.com/linux.git",
		"http://git.example.com:8080/linux.git/",
	}
	for _, u := range validURLs {
		if err := ValidateGitRepoURL(u); err != nil {
			t.Errorf("expected ValidateGitRepoURL(%q) to succeed, got: %v", u, err)
		}
	}

	invalidURLs := []string{
		"",
		"-u",
		"--upload-pack=/bin/sh",
		"file:///etc/passwd",
		"file://localhost/tmp/repo.git",
		"ssh://git@github.com/tytso/ext4.git",
		"git@github.com:tytso/ext4.git",
		"ext::sh -c %G/evil",
		"https://github.com",
		"https://github.com/",
		"https:///tytso/ext4.git",
		"https://-evil.example.com/linux.git",
		"https://evil..example.com/linux.git",
		"https://user:pass@github.com/tytso/ext4.git",
		"https://github.com/tytso/ext4.git?foo=bar",
		"https://github.com/tytso/ext4.git#main",
		"https://github.com/tytso/../ext4.git",
		"https://github.com/tytso/./ext4.git",
		"https://github.com/tytso//ext4.git",
		"https://github.com/tytso/ext4..bad.git",
		"https://github.com/tytso/ext4\\bad.git",
		"https://github.com/tytso/ext4.git\x00",
		"https://github.com/tytso/ext4.git --upload-pack=evil",
		"https://github.com/tytso/ext4.git\n--upload-pack=evil",
	}
	for _, u := range invalidURLs {
		if err := ValidateGitRepoURL(u); err == nil {
			t.Errorf("expected ValidateGitRepoURL(%q) to fail, got nil", u)
		}
	}
}

func TestValidateGitRefAndBranch(t *testing.T) {
	validRefs := []string{
		"HEAD",
		"HEAD~2",
		"v5.6",
		"v6.12-rc1^1",
		"7111951b8d4973bda27ff663f2cf18b663d15b48",
		"origin/master",
		"ext4/for-next",
		"refs/tags/v6.12.1",
		"bisect-test-ext4-035",
	}
	for _, r := range validRefs {
		if err := ValidateGitRef(r); err != nil {
			t.Errorf("expected ValidateGitRef(%q) to succeed, got: %v", r, err)
		}
	}

	invalidRefs := []string{
		"",
		"-b",
		"--upload-pack=/bin/sh",
		"--format=%H",
		"--detach",
		"HEAD..origin/main",
		"HEAD...origin/main",
		"HEAD@{1}",
		"HEAD:Makefile",
		"/main",
		"origin/",
		"ext4//dev",
		"ext4/.hidden",
		"ext4/dev.lock",
		"v5.6.",
		"main*",
		"main?1",
		"main[0]",
		"foo\\bar",
		"foo bar",
		"foo\nbar",
		"foo\x00bar",
	}
	for _, r := range invalidRefs {
		if err := ValidateGitRef(r); err == nil {
			t.Errorf("expected ValidateGitRef(%q) to fail, got nil", r)
		}
	}

	validBranches := []string{
		"main",
		"master",
		"dev",
		"ext4/for-next",
		"refs/heads/main",
		"bisect-test-generic-307",
	}
	for _, b := range validBranches {
		if err := ValidateGitBranch(b); err != nil {
			t.Errorf("expected ValidateGitBranch(%q) to succeed, got: %v", b, err)
		}
	}

	invalidBranches := []string{
		"",
		"@",
		"HEAD~1",
		"main^",
		"--upload-pack=evil",
		"ext4/*",
		"origin..main",
	}
	for _, b := range invalidBranches {
		if err := ValidateGitBranch(b); err == nil {
			t.Errorf("expected ValidateGitBranch(%q) to fail, got nil", b)
		}
	}
}

func TestValidateBucketSubdirAndGSURI(t *testing.T) {
	validSubdirs := []string{
		"results",
		"results/ext4",
		"ltm-results/2026_11/arm64",
	}
	for _, s := range validSubdirs {
		if err := ValidateBucketSubdir(s); err != nil {
			t.Errorf("expected ValidateBucketSubdir(%q) to succeed, got: %v", s, err)
		}
	}

	invalidSubdirs := []string{
		"",
		"/",
		"/results",
		"results/",
		"results//ext4",
		"-results",
		"results/-ext4",
		".",
		"..",
		"results/../etc",
		"results/./ext4",
		"results/foo..bar",
		"results/*",
		"results/?",
		"results/[a]",
		"results\\ext4",
		"results ext4",
		"results\next4",
		"results\x00ext4",
	}
	for _, s := range invalidSubdirs {
		if err := ValidateBucketSubdir(s); err == nil {
			t.Errorf("expected ValidateBucketSubdir(%q) to fail, got nil", s)
		}
	}

	validURIs := []string{
		"gs://my-bucket/bzImage",
		"gs://my-bucket/kernel.deb",
		"gs://gce_xfstests.bucket-1/kernels/bzImage-test-20261122-onerun.deb",
		"gs://my-bucket/build_config",
	}
	for _, u := range validURIs {
		if err := ValidateGSURI(u); err != nil {
			t.Errorf("expected ValidateGSURI(%q) to succeed, got: %v", u, err)
		}
	}

	invalidURIs := []string{
		"",
		"/etc/passwd",
		"file:///etc/passwd",
		"https://storage.googleapis.com/my-bucket/bzImage",
		"-f",
		"gs://",
		"gs://my-bucket",
		"gs://my-bucket/",
		"gs://ab/bzImage",
		"gs://-bad/bzImage",
		"gs://BadUpper/bzImage",
		"gs://my..bucket/bzImage",
		"gs://my-bucket//bzImage",
		"gs://my-bucket/kernels/",
		"gs://my-bucket/../etc/passwd",
		"gs://my-bucket/kernels/./bzImage",
		"gs://my-bucket/kernels/foo..bar",
		"gs://my-bucket/kernels/*",
		"gs://my-bucket/kernels/bzImage\\bad",
		"gs://my-bucket/kernels/bzImage with space",
		"gs://my-bucket/kernels/bzImage\n",
		"gs://my-bucket/kernels/bzImage\x00",
	}
	for _, u := range invalidURIs {
		if err := ValidateGSURI(u); err == nil {
			t.Errorf("expected ValidateGSURI(%q) to fail, got nil", u)
		}
	}
}

func TestValidateEmailArchTimeoutAndBuildOpts(t *testing.T) {
	for _, validEmail := range []string{
		"tytso@mit.edu",
		"tytso@mit.edu, user+xfstests@google.com",
	} {
		if err := ValidateEmailList(validEmail); err != nil {
			t.Errorf("expected ValidateEmailList(%q) to succeed, got: %v", validEmail, err)
		}
	}
	for _, badEmail := range []string{
		"",
		",",
		"tytso@mit.edu,",
		"-f /etc/shadow",
		"-f/etc/shadow@example.com",
		"--config=/etc/passwd",
		"Name <tytso@mit.edu>",
		"tytso@mit.edu\r\nBcc: evil@example.com",
		"not-an-email",
		"user @example.com",
	} {
		if err := ValidateEmailList(badEmail); err == nil {
			t.Errorf("expected ValidateEmailList(%q) to fail, got nil", badEmail)
		}
	}

	for _, validArch := range []string{"amd64", "x86_64", "x86-64", "X86_64", "arm64", "aarch64", "i386", "riscv64"} {
		if err := ValidateArch(validArch); err != nil {
			t.Errorf("expected ValidateArch(%q) to succeed, got: %v", validArch, err)
		}
	}
	for _, badArch := range []string{"", "-x", "arm64;id", "mips", "../x86"} {
		if err := ValidateArch(badArch); err == nil {
			t.Errorf("expected ValidateArch(%q) to fail, got nil", badArch)
		}
	}

	if d, err := ValidateMonitorTimeout("45m"); err != nil || d != 45*time.Minute {
		t.Errorf("expected ValidateMonitorTimeout(45m) = 45m, got d=%v err=%v", d, err)
	}
	for _, badDur := range []string{"", "0s", "-5m", "not-a-duration"} {
		if _, err := ValidateMonitorTimeout(badDur); err == nil {
			t.Errorf("expected ValidateMonitorTimeout(%q) to fail, got nil", badDur)
		}
	}

	for raw, want := range map[string]time.Duration{
		"0":       0,
		"0s":      0,
		"0m":      0,
		"0h":      0,
		"180":     180 * time.Second,
		"1.5":     1500 * time.Millisecond,
		"45s":     45 * time.Second,
		"3m":      3 * time.Minute,
		"1h":      time.Hour,
		"1m30s":   90 * time.Second,
		"1h30m5s": time.Hour + 30*time.Minute + 5*time.Second,
	} {
		got, err := ValidateStallGate(raw)
		if err != nil || got != want {
			t.Errorf("ValidateStallGate(%q) = (%v, %v), want (%v, nil)", raw, got, err, want)
		}
	}
	for _, badGate := range []string{"", "-1", "-3m", "+3m", "5ms", "10us", "100ns", "1d", "3m 5s", ".", "s", "bogus"} {
		if _, err := ValidateStallGate(badGate); err == nil {
			t.Errorf("expected ValidateStallGate(%q) to fail, got nil", badGate)
		}
	}

	for _, validOpt := range []string{"", "--kasan,--lockdep", "--oldconfig --no-dpkg -j 8", "LLVM=1"} {
		if err := ValidateBuildOpts(validOpt); err != nil {
			t.Errorf("expected ValidateBuildOpts(%q) to succeed, got: %v", validOpt, err)
		}
	}
	for _, badOpt := range []string{
		"--kasan;id",
		"--kasan|cat",
		"$(id)",
		"`id`",
		"*glob*",
		"?glob",
		"[a]",
		"../secret",
		"--flag\n--evil",
		"--flag\t--evil",
		"--flag\x00",
	} {
		if err := ValidateBuildOpts(badOpt); err == nil {
			t.Errorf("expected ValidateBuildOpts(%q) to fail, got nil", badOpt)
		}
	}
}

func TestSelectResultTarball(t *testing.T) {
	got := SelectResultTarball("my-bucket", []string{
		"results/results.ltm-test-123.6.12.0.log",
		"results/results.ltm-test-123.6.12.0.xml",
		"results/../evil.tar.xz",
		"results/bad name.tar.xz",
		"results/results.ltm-test-123.6.12.0.tar.xz",
	})
	want := "gs://my-bucket/results/results.ltm-test-123.6.12.0.tar.xz"
	if got != want {
		t.Fatalf("SelectResultTarball = %q, want %q", got, want)
	}

	if got := SelectResultTarball("my-bucket", []string{"results/results.ltm-test-123.6.12.0.xml"}); got != "" {
		t.Fatalf("expected empty string when only .xml exists, got %q", got)
	}
	if got := SelectResultTarball("", []string{"results/results.tar.xz"}); got != "" {
		t.Fatalf("expected empty string when bucket is empty, got %q", got)
	}
}

func TestValidateMaxShards(t *testing.T) {
	for _, valid := range []int{1, 2, 4, 64, MaxShardsLimit} {
		if err := ValidateMaxShards(valid); err != nil {
			t.Errorf("expected ValidateMaxShards(%d) to succeed, got: %v", valid, err)
		}
	}
	for _, invalid := range []int{0, -1, -100, MaxShardsLimit + 1, math.MaxInt} {
		if err := ValidateMaxShards(invalid); err == nil {
			t.Errorf("expected ValidateMaxShards(%d) to fail, got nil", invalid)
		}
	}
}

func TestValidateRequestID(t *testing.T) {
	for _, valid := range []string{
		"a",
		"0123456789abcdef0123456789abcdef",
		"Req_ID-1.2.3",
		strings.Repeat("x", 128),
	} {
		if err := ValidateRequestID(valid); err != nil {
			t.Errorf("expected ValidateRequestID(%q) to succeed, got: %v", valid, err)
		}
	}
	for _, invalid := range []string{
		"",
		strings.Repeat("x", 129),
		"bad space",
		"bad/slash",
		"bad:colon",
		"bad\nnewline",
		"bad\x00nul",
		"bad!bang",
	} {
		if err := ValidateRequestID(invalid); err == nil {
			t.Errorf("expected ValidateRequestID(%q) to fail, got nil", invalid)
		}
	}
}

func TestValidateTestNameAndList(t *testing.T) {
	for _, valid := range []string{
		"generic/001",
		"ext4/042",
		"xfs/500",
		"btrfs/123",
		"selftest/005",
		"overlay/001",
		"shared/002",
	} {
		if err := ValidateTestName(valid); err != nil {
			t.Errorf("ValidateTestName(%q) unexpected error: %v", valid, err)
		}
	}

	for _, invalid := range []string{
		"",
		"quick",
		"-g",
		"generic/*",
		"xfs/???",
		"generic/..",
		"generic/../001",
		"generic/001/extra",
		"bogus/001",
		"ext4foo/001",
		"block/001",
		"generic/001;rm",
		"generic/001\n",
		"/001",
		"generic/",
	} {
		if err := ValidateTestName(invalid); err == nil {
			t.Errorf("expected ValidateTestName(%q) to fail, got nil", invalid)
		}
	}

	if err := ValidateTestList(nil); err != nil {
		t.Errorf("ValidateTestList(nil) unexpected error: %v", err)
	}
	if err := ValidateTestList([]string{"generic/001", "ext4/002"}); err != nil {
		t.Errorf("ValidateTestList valid list unexpected error: %v", err)
	}
	if err := ValidateTestList([]string{"generic/001", "bogus/002"}); err == nil {
		t.Errorf("ValidateTestList expected error for bad entry, got nil")
	}

	// Exact 65536-byte boundary vs 65537 bytes.
	// 5041 * 13 - 1 = 65532 bytes; adding ",a" is invalid, so pad with a
	// final entry whose length lands on 65536 vs 65537.
	base := make([]string, 0, 5042)
	for i := 0; i < 5040; i++ {
		base = append(base, fmt.Sprintf("generic/%04d", i))
	}
	// 5040 entries of len 12 + 5039 commas = 65519 bytes.
	// Remaining for "," + last entry = 65536 - 65519 = 17 => len 16 ("ext4/" + 11 chars).
	exact := append(append([]string(nil), base...), "ext4/12345678901")
	if err := ValidateTestList(exact); err != nil {
		t.Errorf("ValidateTestList exact 65536 bytes failed: %v", err)
	}
	over := append(append([]string(nil), base...), "ext4/123456789012")
	if err := ValidateTestList(over); err == nil {
		t.Errorf("ValidateTestList 65537 bytes expected error, got nil")
	}
}

func waitForPIDFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		if err == nil {
			s := strings.TrimSpace(string(b))
			if s != "" {
				pid, err := strconv.Atoi(s)
				if err == nil && pid > 0 {
					return pid
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for PID file %s", path)
	return 0
}

func TestTerminateAllKillsProcessGroupAndRefusesNewCommands(t *testing.T) {
	t.Cleanup(ResetAborted)
	ResetAborted()

	tmp := t.TempDir()
	childPIDFile := filepath.Join(tmp, "grandchild.pid")
	termFile := filepath.Join(tmp, "got_term")

	// Command 1: spawns a grandchild sleep and exits cleanly on SIGTERM.
	script1 := `sleep 60 & echo $! > "$1"; trap 'touch "$2"; exit 0' TERM; wait`
	errCh1 := make(chan error, 1)
	go func() {
		cmd := exec.Command("bash", "-c", script1, "bash", childPIDFile, termFile)
		errCh1 <- Run(cmd, tmp, EmptyEnv, io.Discard, io.Discard)
	}()

	// Command 2: ignores SIGTERM so TerminateAll must escalate to SIGKILL.
	stubbornReady := filepath.Join(tmp, "stubborn.pid")
	script2 := `trap '' TERM; echo $$ > "$1"; exec sleep 60`
	errCh2 := make(chan error, 1)
	go func() {
		cmd := exec.Command("bash", "-c", script2, "bash", stubbornReady)
		errCh2 <- Run(cmd, tmp, EmptyEnv, io.Discard, io.Discard)
	}()

	grandchildPID := waitForPIDFile(t, childPIDFile)
	_ = waitForPIDFile(t, stubbornReady)

	TerminateAll(150 * time.Millisecond)

	if !IsAborted() {
		t.Fatal("expected IsAborted() to be true after TerminateAll")
	}

	// Command 1 received SIGTERM and exited cleanly (or aborted).
	select {
	case <-errCh1:
	case <-time.After(2 * time.Second):
		t.Fatal("command 1 did not exit after TerminateAll")
	}
	if _, err := os.Stat(termFile); err != nil {
		t.Fatalf("expected command 1 to receive SIGTERM before SIGKILL: %v", err)
	}

	// Command 2 ignored SIGTERM and was killed by SIGKILL -> ErrAborted.
	select {
	case err := <-errCh2:
		if !errors.Is(err, ErrAborted) {
			t.Fatalf("command 2 error = %v, want ErrAborted", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("command 2 did not exit after TerminateAll SIGKILL")
	}

	// Grandchild process in the same process group must be gone.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(grandchildPID, 0); errors.Is(err, syscall.ESRCH) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := syscall.Kill(grandchildPID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("grandchild pid %d still alive after TerminateAll: err=%v", grandchildPID, err)
	}

	// Further commands are refused immediately.
	if err := Run(exec.Command("true"), "", EmptyEnv, io.Discard, io.Discard); !errors.Is(err, ErrAborted) {
		t.Fatalf("Run after TerminateAll = %v, want ErrAborted", err)
	}
	if _, err := Output(exec.Command("true"), "", EmptyEnv, io.Discard); !errors.Is(err, ErrAborted) {
		t.Fatalf("Output after TerminateAll = %v, want ErrAborted", err)
	}
	if _, err := CombinedOutput(exec.Command("true"), "", EmptyEnv); !errors.Is(err, ErrAborted) {
		t.Fatalf("CombinedOutput after TerminateAll = %v, want ErrAborted", err)
	}
}

func TestLimitedRunContextCancelsWhileQueued(t *testing.T) {
	origLimiter := limiter
	t.Cleanup(func() {
		limiter = origLimiter
	})
	limiter = rate.NewLimiter(rate.Inf, cmdCap)

	// Fill all capper slots so LimitedRunContext blocks waiting for a slot.
	for i := 0; i < cmdCap; i++ {
		capper <- struct{}{}
	}
	t.Cleanup(func() {
		for len(capper) > 0 {
			<-capper
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- LimitedRunContext(ctx, exec.Command("true"), "", EmptyEnv, io.Discard, io.Discard)
	}()

	time.Sleep(25 * time.Millisecond)
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("LimitedRunContext while full = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("LimitedRunContext did not unblock when context was canceled")
	}

	// Drain capper and test cancellation during limiter.Wait.
	for i := 0; i < cmdCap; i++ {
		<-capper
	}
	limiter = rate.NewLimiter(rate.Every(10*time.Second), 1)
	_ = limiter.Wait(context.Background()) // consume initial burst token

	ctx2, cancel2 := context.WithCancel(context.Background())
	errCh2 := make(chan error, 1)
	go func() {
		errCh2 <- LimitedRunContext(ctx2, exec.Command("true"), "", EmptyEnv, io.Discard, io.Discard)
	}()
	time.Sleep(25 * time.Millisecond)
	cancel2()
	select {
	case err := <-errCh2:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("LimitedRunContext while rate-limited = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("LimitedRunContext did not unblock when rate-limited context was canceled")
	}
	if got := len(capper); got != 0 {
		t.Fatalf("leaked capper slots = %d, want 0", got)
	}
}

