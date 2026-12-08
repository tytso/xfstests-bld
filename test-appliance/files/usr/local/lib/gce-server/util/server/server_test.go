package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
)

func TestNewInitializesHTTPServerAndConcurrentShutdown(t *testing.T) {
	// Zero-value Instance guard must not panic when httpServer is nil.
	var zero Instance
	zero.Shutdown()
	zero.Close()

	inst, err := New("127.0.0.1:0", "test")
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer inst.Close()

	if inst.httpServer == nil {
		t.Fatal("expected New() to initialize httpServer")
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			inst.Shutdown()
		}()
	}
	wg.Wait()
}

func TestIsAlreadyExistsOutput(t *testing.T) {
	kcsOut := "Removing old cookies...\nStarting KCS instance...\nThe KCS instance already exists!\n"
	if !isAlreadyExistsOutput(kcsOut, "The KCS instance already exists!") {
		t.Fatal("expected multi-line launch-kcs output to match already-exists check")
	}

	ltmOut := "Checking config...\nThe LTM instance already exists!\nDone.\n"
	if !isAlreadyExistsOutput(ltmOut, "The LTM instance already exists!") {
		t.Fatal("expected multi-line launch-ltm output to match already-exists check")
	}

	if isAlreadyExistsOutput("ERROR: gcloud compute instances create failed\n", "The KCS instance already exists!") {
		t.Fatal("expected unrelated failure output not to match already-exists check")
	}
}

func postTaskRequestForTest(t *testing.T, reqBody TaskRequest, internal bool) (*httptest.ResponseRecorder, TaskRequest, error) {
	t.Helper()
	b, err := json.Marshal(reqBody)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/gce-xfstests", bytes.NewReader(b))
	rec := httptest.NewRecorder()
	parsed, err := ParseTaskRequest(rec, req, internal)
	return rec, parsed, err
}

func TestParseTaskRequestGitRepoValidation(t *testing.T) {
	rec, _, err := postTaskRequestForTest(t, TaskRequest{
		Options: &UserOptions{
			GitRepo: "https://github.com/tytso/ext4.git",
		},
	}, false)
	if err != nil {
		t.Fatalf("expected valid git_repo to succeed, got err=%v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}

	for _, bad := range []string{
		"file:///etc/passwd",
		"file://localhost/tmp/repo.git",
		"--upload-pack=/bin/sh",
		"ext::sh -c evil",
		"https://github.com",
		"https://github.com/tytso/../ext4.git",
	} {
		rec, _, err := postTaskRequestForTest(t, TaskRequest{
			Options: &UserOptions{
				GitRepo: bad,
			},
		}, false)
		if err == nil {
			t.Fatalf("expected ParseTaskRequest to reject git_repo=%q", bad)
		}
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 Bad Request for git_repo=%q, got %d", bad, rec.Code)
		}
	}
}

func TestParseTaskRequestGitRefAndBranchValidation(t *testing.T) {
	rec, _, err := postTaskRequestForTest(t, TaskRequest{
		Options: &UserOptions{
			CommitID:   "HEAD~1",
			BranchName: "ext4/for-next",
			BadCommit:  "v6.12-rc1",
			GoodCommit: "v6.10|v6.11",
		},
	}, false)
	if err != nil || rec.Code != http.StatusOK {
		t.Fatalf("expected valid git refs to succeed, got code=%d err=%v", rec.Code, err)
	}

	badCases := []UserOptions{
		{CommitID: "--detach"},
		{CommitID: "HEAD..origin/main"},
		{BranchName: "--upload-pack=/bin/sh"},
		{BranchName: "HEAD~1"},
		{BranchName: "ext4/*"},
		{BadCommit: "--bad"},
		{GoodCommit: "v5.6||v5.7"},
		{GoodCommit: "v5.6|--good"},
		{GoodCommit: "|v5.6"},
	}
	for _, opts := range badCases {
		optsCopy := opts
		rec, _, err := postTaskRequestForTest(t, TaskRequest{Options: &optsCopy}, false)
		if err == nil || rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 Bad Request for %+v, got code=%d err=%v", opts, rec.Code, err)
		}
	}
}

func TestParseTaskRequestGCSFieldsValidation(t *testing.T) {
	rec, _, err := postTaskRequestForTest(t, TaskRequest{
		Options: &UserOptions{
			BucketSubdir: "results/ext4",
			GsKernel:     "gs://my-bucket/kernels/bzImage-test-onerun.deb",
			KConfig:      "gs://my-bucket/build_config",
		},
	}, false)
	if err != nil || rec.Code != http.StatusOK {
		t.Fatalf("expected valid GCS fields to succeed, got code=%d err=%v", rec.Code, err)
	}

	badCases := []UserOptions{
		{BucketSubdir: "../etc"},
		{BucketSubdir: "/results"},
		{BucketSubdir: "-results"},
		{BucketSubdir: "results/*"},
		{GsKernel: "/etc/passwd"},
		{GsKernel: "gs://my-bucket/../secret"},
		{KConfig: "/etc/shadow"},
		{KConfig: "gs://my-bucket/"},
	}
	for _, opts := range badCases {
		optsCopy := opts
		rec, _, err := postTaskRequestForTest(t, TaskRequest{Options: &optsCopy}, false)
		if err == nil || rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 Bad Request for %+v, got code=%d err=%v", opts, rec.Code, err)
		}
	}
}

func TestParseTaskRequestCmdLineValidation(t *testing.T) {
	validB64 := base64.StdEncoding.EncodeToString([]byte("gce-xfstests ltm -c ext4/4k -n 4 -r 16g --machtype n2-standard-4 smoke\n"))
	rec, _, err := postTaskRequestForTest(t, TaskRequest{CmdLine: validB64}, false)
	if err != nil || rec.Code != http.StatusOK {
		t.Fatalf("expected valid orig_cmdline to succeed, got code=%d err=%v", rec.Code, err)
	}

	badCmdLines := []string{
		"%%%not-base64%%%",
		base64.StdEncoding.EncodeToString([]byte("ltm -c ../../etc/passwd")),
		base64.StdEncoding.EncodeToString([]byte("ltm -c")),
		base64.StdEncoding.EncodeToString([]byte("ltm -c ext4/4k -n 0 smoke")),
		base64.StdEncoding.EncodeToString([]byte("ltm -c ext4/4k -r -8g smoke")),
		base64.StdEncoding.EncodeToString([]byte("ltm -c ext4/4k --machtype ../evil smoke")),
		base64.StdEncoding.EncodeToString([]byte("ltm -c ext4/4k -g")),
		base64.StdEncoding.EncodeToString([]byte("ltm -c ext4/4k -g -bad")),
		base64.StdEncoding.EncodeToString([]byte("ltm -c ext4/4k -g a=b")),
		base64.StdEncoding.EncodeToString([]byte("ltm -c ext4/4k -g quick -x bad;group")),
		base64.StdEncoding.EncodeToString([]byte("ltm\x00smoke")),
		base64.StdEncoding.EncodeToString([]byte("ltm smoke\n--evil")),
	}
	for _, b64 := range badCmdLines {
		rec, _, err := postTaskRequestForTest(t, TaskRequest{CmdLine: b64}, false)
		if err == nil || rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 Bad Request for cmdline %q, got code=%d err=%v", b64, rec.Code, err)
		}
	}
}

func TestParseTaskRequestEmailArchTimeoutAndBuildOptsValidation(t *testing.T) {
	rec, _, err := postTaskRequestForTest(t, TaskRequest{
		Options: &UserOptions{
			ReportEmail:     "tytso@mit.edu",
			ReportFailEmail: "tytso@mit.edu, alerts@google.com",
			JunitEmail:      "junit@google.com",
			Arch:             "arm64",
			MonitorTimeout:   "30m",
			StallGate:        "0",
			NoPerTestTimeout: true,
			KConfigOpts:      "--kasan,--lockdep",
			KbuildOpts:       "--oldconfig -j 8",
		},
	}, false)
	if err != nil || rec.Code != http.StatusOK {
		t.Fatalf("expected valid options to succeed, got code=%d err=%v", rec.Code, err)
	}
	for _, goodGate := range []string{"0", "180", "3m", "1h30m"} {
		rec, _, err := postTaskRequestForTest(t, TaskRequest{Options: &UserOptions{StallGate: goodGate}}, false)
		if err != nil || rec.Code != http.StatusOK {
			t.Fatalf("expected StallGate %q to succeed, got code=%d err=%v", goodGate, rec.Code, err)
		}
	}

	badCases := []UserOptions{
		{ReportEmail: "-f /etc/shadow"},
		{ReportFailEmail: "--config=/etc/passwd"},
		{JunitEmail: "not-an-email"},
		{Arch: "mips64"},
		{MonitorTimeout: "0s"},
		{MonitorTimeout: "-10m"},
		{MonitorTimeout: "bogus"},
		{StallGate: "-1"},
		{StallGate: "-3m"},
		{StallGate: "5ms"},
		{StallGate: "1d"},
		{StallGate: "bogus"},
		{KConfigOpts: "--kasan;id"},
		{KbuildOpts: "-j8 *"},
	}
	for _, opts := range badCases {
		optsCopy := opts
		rec, _, err := postTaskRequestForTest(t, TaskRequest{Options: &optsCopy}, false)
		if err == nil || rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 Bad Request for %+v, got code=%d err=%v", opts, rec.Code, err)
		}
	}
}

func TestParseTaskRequestMaxShardsValidationAndRoundTrip(t *testing.T) {
	// Omitted max_shards succeeds with nil pointer and omits field on marshal.
	rec, parsed, err := postTaskRequestForTest(t, TaskRequest{Options: &UserOptions{}}, false)
	if err != nil || rec.Code != http.StatusOK {
		t.Fatalf("expected omitted max_shards to succeed, got code=%d err=%v", rec.Code, err)
	}
	if parsed.Options.MaxShards != nil {
		t.Fatalf("expected nil MaxShards when omitted, got %d", *parsed.Options.MaxShards)
	}
	rawOmitted, err := json.Marshal(parsed)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	if strings.Contains(string(rawOmitted), "max_shards") {
		t.Fatalf("expected omitted max_shards not to serialize, got %s", string(rawOmitted))
	}

	// Valid positive integers succeed and round-trip cleanly across LTM <-> KCS JSON.
	for _, valid := range []int{1, 4, 1024} {
		v := valid
		rec, parsed, err := postTaskRequestForTest(t, TaskRequest{Options: &UserOptions{MaxShards: &v}}, false)
		if err != nil || rec.Code != http.StatusOK {
			t.Fatalf("expected max_shards=%d to succeed, got code=%d err=%v", valid, rec.Code, err)
		}
		if parsed.Options.MaxShards == nil || *parsed.Options.MaxShards != valid {
			t.Fatalf("expected MaxShards=%d, got %v", valid, parsed.Options.MaxShards)
		}
		encoded, err := json.Marshal(parsed)
		if err != nil {
			t.Fatalf("json.Marshal failed: %v", err)
		}
		var roundTripped TaskRequest
		if err := json.Unmarshal(encoded, &roundTripped); err != nil {
			t.Fatalf("json.Unmarshal failed: %v", err)
		}
		if roundTripped.Options == nil || roundTripped.Options.MaxShards == nil || *roundTripped.Options.MaxShards != valid {
			t.Fatalf("round-trip lost MaxShards=%d: %+v", valid, roundTripped.Options)
		}
	}

	// Raw JSON invalid values (0, negative, >1024, string, float, bool) return HTTP 400.
	badJSONs := []string{
		`{"options":{"max_shards":0}}`,
		`{"options":{"max_shards":-1}}`,
		`{"options":{"max_shards":1025}}`,
		`{"options":{"max_shards":"4"}}`,
		`{"options":{"max_shards":1.5}}`,
		`{"options":{"max_shards":true}}`,
	}
	for _, raw := range badJSONs {
		req := httptest.NewRequest(http.MethodPost, "/gce-xfstests", strings.NewReader(raw))
		rec := httptest.NewRecorder()
		if _, err := ParseTaskRequest(rec, req, false); err == nil || rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 Bad Request for %s, got code=%d err=%v", raw, rec.Code, err)
		}
	}
}

func TestParseTaskRequestTestListValidationAndRoundTrip(t *testing.T) {
	// Valid test_list with --test-list in orig_cmdline succeeds and round-trips.
	cmd := base64.StdEncoding.EncodeToString([]byte("ltm -c ext4/4k --test-list failed.txt"))
	wantList := []string{"generic/001", "ext4/002"}
	rec, parsed, err := postTaskRequestForTest(t, TaskRequest{
		CmdLine: cmd,
		Options: &UserOptions{TestList: wantList},
	}, false)
	if err != nil || rec.Code != http.StatusOK {
		t.Fatalf("expected valid test_list to succeed, got code=%d err=%v", rec.Code, err)
	}
	if len(parsed.Options.TestList) != 2 || parsed.Options.TestList[0] != "generic/001" || parsed.Options.TestList[1] != "ext4/002" {
		t.Fatalf("parsed TestList = %v, want %v", parsed.Options.TestList, wantList)
	}
	encoded, err := json.Marshal(parsed)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	var roundTripped TaskRequest
	if err := json.Unmarshal(encoded, &roundTripped); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}
	if len(roundTripped.Options.TestList) != 2 || roundTripped.Options.TestList[1] != "ext4/002" {
		t.Fatalf("round-trip lost TestList: %+v", roundTripped.Options)
	}

	// Omitted test_list does not serialize.
	rec0, parsed0, err := postTaskRequestForTest(t, TaskRequest{Options: &UserOptions{}}, false)
	if err != nil || rec0.Code != http.StatusOK {
		t.Fatalf("expected empty request to succeed, got code=%d err=%v", rec0.Code, err)
	}
	raw0, _ := json.Marshal(parsed0)
	if strings.Contains(string(raw0), "test_list") {
		t.Fatalf("expected empty test_list to be omitted, got %s", string(raw0))
	}

	// --test-list in orig_cmdline with missing or empty test_list returns 400.
	recMissing, _, err := postTaskRequestForTest(t, TaskRequest{
		CmdLine: cmd,
		Options: &UserOptions{},
	}, false)
	if err == nil || recMissing.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for --test-list without options.test_list, got code=%d err=%v", recMissing.Code, err)
	}

	// Invalid entry in test_list returns 400.
	recBad, _, err := postTaskRequestForTest(t, TaskRequest{
		CmdLine: cmd,
		Options: &UserOptions{TestList: []string{"generic/001", "generic/*"}},
	}, false)
	if err == nil || recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for wildcard in test_list, got code=%d err=%v", recBad.Code, err)
	}

	// Oversize test_list (> 64 KiB) returns 400.
	huge := make([]string, 5100)
	for i := range huge {
		huge[i] = fmt.Sprintf("generic/%04d", i+1)
	}
	recHuge, _, err := postTaskRequestForTest(t, TaskRequest{
		CmdLine: cmd,
		Options: &UserOptions{TestList: huge},
	}, false)
	if err == nil || recHuge.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversize test_list, got code=%d err=%v", recHuge.Code, err)
	}

	// TaskRequestDigest distinguishes different test_list values.
	d1, err := TaskRequestDigest(TaskRequest{CmdLine: cmd, Options: &UserOptions{TestList: []string{"generic/001"}}})
	if err != nil {
		t.Fatal(err)
	}
	d2, err := TaskRequestDigest(TaskRequest{CmdLine: cmd, Options: &UserOptions{TestList: []string{"generic/002"}}})
	if err != nil {
		t.Fatal(err)
	}
	if d1 == d2 {
		t.Fatal("TaskRequestDigest did not distinguish different test_list values")
	}
}

func generateTestCertFiles(t *testing.T, notBefore, notAfter time.Time, dnsSANs []string) (string, tls.Certificate) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "*.test-project.gce-xfstests"},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsSANs,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(priv)})

	certFile := filepath.Join(t.TempDir(), "cert.pem")
	if err := os.WriteFile(certFile, certPEM, 0644); err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return certFile, pair
}

func runTLSHandshakeOverPipe(clientCfg *tls.Config, serverPair tls.Certificate) error {
	cConn, sConn := net.Pipe()
	defer cConn.Close()
	defer sConn.Close()

	srvTLS := tls.Server(sConn, &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{serverPair},
	})
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		_ = srvTLS.Handshake()
		_ = srvTLS.Close()
	}()

	cliTLS := tls.Client(cConn, clientCfg)
	err := cliTLS.Handshake()
	_ = cliTLS.Close()
	<-srvDone
	return err
}

func TestStrictInternalTLSVerificationAndPinning(t *testing.T) {
	now := time.Now()
	validCertFile, validPair := generateTestCertFiles(t,
		now.Add(-time.Hour), now.Add(24*time.Hour),
		[]string{"*.test-project.gce-xfstests"},
	)
	_, roguePair := generateTestCertFiles(t,
		now.Add(-time.Hour), now.Add(24*time.Hour),
		[]string{"*.test-project.gce-xfstests"},
	)
	expiredCertFile, _ := generateTestCertFiles(t,
		now.Add(-48*time.Hour), now.Add(-time.Hour),
		[]string{"*.test-project.gce-xfstests"},
	)
	notYetValidCertFile, _ := generateTestCertFiles(t,
		now.Add(time.Hour), now.Add(24*time.Hour),
		[]string{"*.test-project.gce-xfstests"},
	)
	cnOnlyCertFile, cnOnlyPair := generateTestCertFiles(t,
		now.Add(-time.Hour), now.Add(24*time.Hour),
		nil,
	)

	// 1. Valid SAN cert matching pinned certFile succeeds.
	tlsCfg, err := buildInternalTLSConfig(validCertFile, "a.test-project.gce-xfstests")
	if err != nil {
		t.Fatalf("buildInternalTLSConfig(valid) failed: %v", err)
	}
	if err := runTLSHandshakeOverPipe(tlsCfg, validPair); err != nil {
		t.Fatalf("expected valid pinned TLS handshake to succeed, got: %v", err)
	}

	// 2. Rogue cert with identical SAN is rejected by exact DER pinning.
	if err := runTLSHandshakeOverPipe(tlsCfg, roguePair); err == nil {
		t.Fatal("expected rogue certificate to be rejected")
	}

	// 3. Expired and not-yet-valid certs are rejected strictly.
	if _, err := buildInternalTLSConfig(expiredCertFile, "a.test-project.gce-xfstests"); err == nil {
		t.Fatal("expected expired certificate to be rejected")
	}
	if _, err := buildInternalTLSConfig(notYetValidCertFile, "a.test-project.gce-xfstests"); err == nil {
		t.Fatal("expected not-yet-valid certificate to be rejected")
	}

	// 4. CN-only cert (missing SAN) is rejected by standard Go X.509 verification.
	cnCfg, err := buildInternalTLSConfig(cnOnlyCertFile, "a.test-project.gce-xfstests")
	if err != nil {
		t.Fatalf("buildInternalTLSConfig(cnOnly) failed: %v", err)
	}
	if err := runTLSHandshakeOverPipe(cnCfg, cnOnlyPair); err == nil {
		t.Fatal("expected CN-only certificate without SAN to be rejected")
	}
}

func TestSessionKeyPermissionsCookieFlagsBodyLimitAndStatusCodes(t *testing.T) {
	tmpDir := t.TempDir()
	keyPath := filepath.Join(tmpDir, ".sessions_secret_key")

	// Creating a new session key writes mode 0600.
	k1, err := loadOrCreateSessionKey(keyPath)
	if err != nil || len(k1) != 32 {
		t.Fatalf("loadOrCreateSessionKey create failed: len=%d err=%v", len(k1), err)
	}
	st, err := os.Stat(keyPath)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("expected 0600 permissions on created session key, got %v (err=%v)", st.Mode().Perm(), err)
	}

	// Pre-existing 0644 key is tightened to 0600 on load.
	if err := os.Chmod(keyPath, 0644); err != nil {
		t.Fatal(err)
	}
	k2, err := loadOrCreateSessionKey(keyPath)
	if err != nil || !bytes.Equal(k1, k2) {
		t.Fatalf("loadOrCreateSessionKey reload mismatch: err=%v", err)
	}
	st, err = os.Stat(keyPath)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("expected 0600 permissions after reload, got %v", st.Mode().Perm())
	}

	inst, err := New("127.0.0.1:0", "test-http")
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()

	inst.Handler().Handle("/panic", inst.FailureHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("simulated boom")
	}))).Methods("POST")
	inst.Handler().Handle("/protected", inst.LoginHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = SendResponse(w, r, SimpleResponse{Status: true, Msg: "authed"})
	}))).Methods("POST")

	// Wrong login password -> 403 JSON
	badLoginReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(`{"password":"wrong"}`))
	badLoginRec := httptest.NewRecorder()
	inst.Handler().ServeHTTP(badLoginRec, badLoginReq)
	if badLoginRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on wrong login password, got %d", badLoginRec.Code)
	}

	// Valid login -> Set-Cookie has Secure, HttpOnly, SameSite=Strict and authenticates LoginHandler
	okLoginReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(`{"password":"`+password+`"}`))
	okLoginRec := httptest.NewRecorder()
	inst.Handler().ServeHTTP(okLoginRec, okLoginReq)
	if okLoginRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on valid login, got %d", okLoginRec.Code)
	}
	cookies := okLoginRec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected Set-Cookie header on login")
	}
	sessionCookie := cookies[0]
	if !sessionCookie.HttpOnly || !sessionCookie.Secure || sessionCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("expected HttpOnly+Secure+SameSiteStrict cookie, got HttpOnly=%v Secure=%v SameSite=%v",
			sessionCookie.HttpOnly, sessionCookie.Secure, sessionCookie.SameSite)
	}

	authedReq := httptest.NewRequest(http.MethodPost, "/protected", strings.NewReader(`{}`))
	authedReq.AddCookie(sessionCookie)
	authedRec := httptest.NewRecorder()
	inst.Handler().ServeHTTP(authedRec, authedReq)
	if authedRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on authenticated request, got %d", authedRec.Code)
	}

	// Malformed JSON -> 400 Bad Request JSON
	malformedReq := httptest.NewRequest(http.MethodPost, "/gce-xfstests", strings.NewReader(`{not-json`))
	malformedRec := httptest.NewRecorder()
	if _, err := ParseTaskRequest(malformedRec, malformedReq, false); err == nil || malformedRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on malformed JSON, got code=%d err=%v", malformedRec.Code, err)
	}

	// Oversized (>4 MiB) body -> 413 Request Entity Too Large
	hugeJSON := `{"orig_cmdline":"` + strings.Repeat("A", maxRequestBodyBytes+1024) + `"}`
	hugeReq := httptest.NewRequest(http.MethodPost, "/gce-xfstests", strings.NewReader(hugeJSON))
	hugeRec := httptest.NewRecorder()
	if _, err := ParseTaskRequest(hugeRec, hugeReq, false); err == nil || hugeRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 on oversized request body, got code=%d err=%v", hugeRec.Code, err)
	}

	// FailureHandler panic -> 500 Internal Server Error JSON
	panicReq := httptest.NewRequest(http.MethodPost, "/panic", strings.NewReader(`{}`))
	panicRec := httptest.NewRecorder()
	inst.Handler().ServeHTTP(panicRec, panicReq)
	if panicRec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 from FailureHandler, got %d", panicRec.Code)
	}
	var panicResp SimpleResponse
	if err := json.Unmarshal(panicRec.Body.Bytes(), &panicResp); err != nil || panicResp.Status || panicResp.Msg != "simulated boom" {
		t.Fatalf("unexpected FailureHandler JSON body: %q (err=%v)", panicRec.Body.String(), err)
	}
}

func saveSendRequestGlobals(t *testing.T) {
	t.Helper()
	origCert := certPath
	origName := tlsServerName
	origKCSTimeout := internalKCSTimeout
	origLTMTimeout := internalLTMTimeout
	origInterval := internalRetryInterval
	origDial := internalDialTimeout
	origHandshake := internalTLSHandshakeTimeout
	origMax := internalMaxAttempts
	origResolveKCS := resolveKCSAddr
	origResolveLTM := resolveLTMAddr
	t.Cleanup(func() {
		certPath = origCert
		tlsServerName = origName
		internalKCSTimeout = origKCSTimeout
		internalLTMTimeout = origLTMTimeout
		internalRetryInterval = origInterval
		internalDialTimeout = origDial
		internalTLSHandshakeTimeout = origHandshake
		internalMaxAttempts = origMax
		resolveKCSAddr = origResolveKCS
		resolveLTMAddr = origResolveLTM
	})
}

func generatePinnedCAAndLeafPair(t *testing.T, dnsSANs []string) (string, tls.Certificate) {
	t.Helper()
	now := time.Now()
	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(100),
		Subject:               pkix.Name{CommonName: "*.test-project.gce-xfstests"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              dnsSANs,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	certFile := filepath.Join(t.TempDir(), "ca-pinned.pem")
	if err := os.WriteFile(certFile, caPEM, 0644); err != nil {
		t.Fatal(err)
	}

	leafKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(101),
		Subject:               pkix.Name{CommonName: "*.test-project.gce-xfstests"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsSANs,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	leafKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(leafKey)})
	pair, err := tls.X509KeyPair(leafPEM, leafKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return certFile, pair
}

type scriptedTLSListener struct {
	net.Listener
	tlsCfg  *tls.Config
	onConn  func(attempt int, raw net.Conn) (net.Conn, bool)
	attempt atomic.Int32
}

func (l *scriptedTLSListener) Accept() (net.Conn, error) {
	for {
		raw, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		n := int(l.attempt.Add(1))
		conn, pass := l.onConn(n, raw)
		if !pass {
			continue
		}
		return tls.Server(conn, l.tlsCfg), nil
	}
}

func startScriptedHTTPSServer(t *testing.T, pair tls.Certificate, onConn func(attempt int, raw net.Conn) (net.Conn, bool), handler http.Handler) (string, *atomic.Int32) {
	t.Helper()
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := &scriptedTLSListener{
		Listener: rawLn,
		tlsCfg: &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{pair},
		},
		onConn: onConn,
	}
	srv := &http.Server{Handler: handler}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})
	return "https://" + rawLn.Addr().String(), &ln.attempt
}

func TestSendRequestTransportHardeningAndRetries(t *testing.T) {
	now := time.Now()
	validCertFile, validPair := generateTestCertFiles(t,
		now.Add(-time.Hour), now.Add(24*time.Hour),
		[]string{"*.test-project.gce-xfstests"},
	)
	_, roguePair := generateTestCertFiles(t,
		now.Add(-time.Hour), now.Add(24*time.Hour),
		[]string{"*.test-project.gce-xfstests"},
	)
	expiredCertFile, _ := generateTestCertFiles(t,
		now.Add(-48*time.Hour), now.Add(-time.Hour),
		[]string{"*.test-project.gce-xfstests"},
	)
	pinnedCAFile, caSignedLeafPair := generatePinnedCAAndLeafPair(t, []string{"*.test-project.gce-xfstests"})

	t.Run("retries connection refused until server starts and sends full body", func(t *testing.T) {
		saveSendRequestGlobals(t)
		certPath = validCertFile
		tlsServerName = "a.test-project.gce-xfstests"
		internalRetryInterval = 40 * time.Millisecond
		internalDialTimeout = 500 * time.Millisecond
		internalTLSHandshakeTimeout = 500 * time.Millisecond
		internalMaxAttempts = 10

		probeLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := probeLn.Addr().String()
		_ = probeLn.Close()

		var gotBody string
		var gotCT string
		var srvMu sync.Mutex
		var srv *http.Server
		srvReady := make(chan error, 1)
		go func() {
			time.Sleep(60 * time.Millisecond)
			ln, err := net.Listen("tcp", addr)
			if err != nil {
				srvReady <- err
				return
			}
			tlsLn := tls.NewListener(ln, &tls.Config{
				MinVersion:   tls.VersionTLS12,
				Certificates: []tls.Certificate{validPair},
			})
			s := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				srvMu.Lock()
				gotBody = string(b)
				gotCT = r.Header.Get("Content-Type")
				srvMu.Unlock()
				_ = SendResponse(w, r, SimpleResponse{Status: true, Msg: "ok"})
			})}
			srvMu.Lock()
			srv = s
			srvMu.Unlock()
			srvReady <- nil
			_ = s.Serve(tlsLn)
		}()
		t.Cleanup(func() {
			<-srvReady
			srvMu.Lock()
			s := srv
			srvMu.Unlock()
			if s != nil {
				_ = s.Close()
			}
		})

		wantBody := `{"orig_cmdline":"c21va2U=","options":{"commit_id":"HEAD"}}`
		req, err := http.NewRequest(http.MethodPost, "https://"+addr+"/internal", bytes.NewBufferString(wantBody))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := sendStaticRequest(req, 2*time.Second, nil)
		if err != nil {
			t.Fatalf("sendRequest failed: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		srvMu.Lock()
		defer srvMu.Unlock()
		if gotBody != wantBody {
			t.Fatalf("server received body %q, want %q", gotBody, wantBody)
		}
		if gotCT != "application/json" {
			t.Fatalf("Content-Type = %q, want application/json", gotCT)
		}
	})

	t.Run("retries TLS handshake EOF and preserves POST body", func(t *testing.T) {
		saveSendRequestGlobals(t)
		certPath = validCertFile
		tlsServerName = "a.test-project.gce-xfstests"
		internalRetryInterval = 20 * time.Millisecond
		internalDialTimeout = time.Second
		internalTLSHandshakeTimeout = time.Second
		internalMaxAttempts = 5

		var gotBody string
		url, attempts := startScriptedHTTPSServer(t, validPair, func(attempt int, raw net.Conn) (net.Conn, bool) {
			if attempt == 1 {
				_ = raw.Close()
				return nil, false
			}
			return raw, true
		}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			gotBody = string(b)
			_ = SendResponse(w, r, SimpleResponse{Status: true, Msg: "ok"})
		}))

		wantBody := `{"orig_cmdline":"dGVzdA=="}`
		req, err := http.NewRequest(http.MethodPost, url+"/internal", bytes.NewBufferString(wantBody))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := sendStaticRequest(req, 2*time.Second, nil)
		if err != nil {
			t.Fatalf("sendRequest failed: %v", err)
		}
		defer resp.Body.Close()
		if attempts.Load() != 2 {
			t.Fatalf("attempts = %d, want 2", attempts.Load())
		}
		if gotBody != wantBody {
			t.Fatalf("body = %q, want %q", gotBody, wantBody)
		}
	})

	t.Run("retries TLS handshake timeout", func(t *testing.T) {
		saveSendRequestGlobals(t)
		certPath = validCertFile
		tlsServerName = "a.test-project.gce-xfstests"
		internalRetryInterval = 20 * time.Millisecond
		internalDialTimeout = time.Second
		internalTLSHandshakeTimeout = 80 * time.Millisecond
		internalMaxAttempts = 5

		stalledDone := make(chan struct{})
		url, attempts := startScriptedHTTPSServer(t, validPair, func(attempt int, raw net.Conn) (net.Conn, bool) {
			if attempt == 1 {
				go func() {
					defer close(stalledDone)
					defer raw.Close()
					time.Sleep(300 * time.Millisecond)
				}()
				return nil, false
			}
			return raw, true
		}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = SendResponse(w, r, SimpleResponse{Status: true, Msg: "ok"})
		}))
		t.Cleanup(func() { <-stalledDone })

		req, err := http.NewRequest(http.MethodPost, url+"/internal", bytes.NewBufferString(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := sendStaticRequest(req, 2*time.Second, nil)
		if err != nil {
			t.Fatalf("sendRequest failed: %v", err)
		}
		defer resp.Body.Close()
		if attempts.Load() != 2 {
			t.Fatalf("attempts = %d, want 2", attempts.Load())
		}
	})

	t.Run("fails immediately on rogue certificate without retry", func(t *testing.T) {
		saveSendRequestGlobals(t)
		certPath = validCertFile
		tlsServerName = "a.test-project.gce-xfstests"
		internalRetryInterval = 5 * time.Second
		internalMaxAttempts = 5

		url, attempts := startScriptedHTTPSServer(t, roguePair, func(_ int, raw net.Conn) (net.Conn, bool) {
			return raw, true
		}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = SendResponse(w, r, SimpleResponse{Status: true})
		}))

		req, err := http.NewRequest(http.MethodPost, url+"/internal", bytes.NewBufferString(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = sendStaticRequest(req, 2*time.Second, nil)
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected rogue certificate error")
		}
		if !isNonRetryableError(err) {
			t.Fatalf("expected non-retryable error, got %v", err)
		}
		if attempts.Load() != 1 {
			t.Fatalf("attempts = %d, want 1 (no retry)", attempts.Load())
		}
		if elapsed > 2*time.Second {
			t.Fatalf("unexpected retry delay: %v", elapsed)
		}
	})

	t.Run("fails immediately on pinned cert mismatch without retry", func(t *testing.T) {
		saveSendRequestGlobals(t)
		certPath = pinnedCAFile
		tlsServerName = "a.test-project.gce-xfstests"
		internalRetryInterval = 5 * time.Second
		internalMaxAttempts = 5

		url, attempts := startScriptedHTTPSServer(t, caSignedLeafPair, func(_ int, raw net.Conn) (net.Conn, bool) {
			return raw, true
		}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = SendResponse(w, r, SimpleResponse{Status: true})
		}))

		req, err := http.NewRequest(http.MethodPost, url+"/internal", bytes.NewBufferString(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = sendStaticRequest(req, 2*time.Second, nil)
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected pinned cert mismatch error")
		}
		if !errors.Is(err, errPeerCertVerification) {
			t.Fatalf("expected errPeerCertVerification, got %v", err)
		}
		if attempts.Load() != 1 {
			t.Fatalf("attempts = %d, want 1 (no retry)", attempts.Load())
		}
		if elapsed > 2*time.Second {
			t.Fatalf("unexpected retry delay: %v", elapsed)
		}
	})

	t.Run("fails immediately on expired pinned cert file", func(t *testing.T) {
		saveSendRequestGlobals(t)
		certPath = expiredCertFile
		tlsServerName = "a.test-project.gce-xfstests"
		internalRetryInterval = 5 * time.Second
		internalMaxAttempts = 5

		req, err := http.NewRequest(http.MethodPost, "https://127.0.0.1:1/internal", bytes.NewBufferString(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = sendStaticRequest(req, time.Second, nil)
		if err == nil || !strings.Contains(err.Error(), "expired") {
			t.Fatalf("expected expired cert error, got %v", err)
		}
		if time.Since(start) > time.Second {
			t.Fatal("expired cert check slept unexpectedly")
		}
	})

	t.Run("exhausted retries wrap underlying error with no trailing sleep", func(t *testing.T) {
		saveSendRequestGlobals(t)
		certPath = validCertFile
		tlsServerName = "a.test-project.gce-xfstests"
		internalRetryInterval = 120 * time.Millisecond
		internalMaxAttempts = 3

		url, attempts := startScriptedHTTPSServer(t, validPair, func(_ int, raw net.Conn) (net.Conn, bool) {
			_ = raw.Close()
			return nil, false
		}, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

		req, err := http.NewRequest(http.MethodPost, url+"/internal", bytes.NewBufferString(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = sendStaticRequest(req, time.Second, nil)
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected error after exhausting retries")
		}
		if attempts.Load() != 3 {
			t.Fatalf("attempts = %d, want 3", attempts.Load())
		}
		if !strings.Contains(err.Error(), "failed after 3 attempt(s):") || errors.Unwrap(err) == nil {
			t.Fatalf("expected wrapped underlying error, got %v", err)
		}
		// 2 sleeps between 3 attempts (~240ms), strictly less than 3 sleeps (360ms).
		if elapsed < 200*time.Millisecond || elapsed >= 340*time.Millisecond {
			t.Fatalf("elapsed = %v, expected ~240ms with no trailing sleep", elapsed)
		}
	})

	t.Run("does not follow redirects and rejects non-replayable body", func(t *testing.T) {
		saveSendRequestGlobals(t)
		certPath = validCertFile
		tlsServerName = "a.test-project.gce-xfstests"
		internalRetryInterval = 10 * time.Millisecond
		internalMaxAttempts = 2

		var targetHits atomic.Int32
		url, _ := startScriptedHTTPSServer(t, validPair, func(_ int, raw net.Conn) (net.Conn, bool) {
			return raw, true
		}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/redirected" {
				targetHits.Add(1)
				_ = SendResponse(w, r, SimpleResponse{Status: true})
				return
			}
			http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
		}))

		req, err := http.NewRequest(http.MethodPost, url+"/internal", bytes.NewBufferString(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := sendStaticRequest(req, 2*time.Second, nil)
		if err != nil {
			t.Fatalf("sendRequest failed: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusTemporaryRedirect {
			t.Fatalf("status = %d, want 307", resp.StatusCode)
		}
		if targetHits.Load() != 0 {
			t.Fatalf("redirect target was hit %d times, want 0", targetHits.Load())
		}

		// Non-replayable body fails up front without dialing.
		nonReplayReq, err := http.NewRequest(http.MethodPost, url+"/internal", io.NopCloser(strings.NewReader(`{}`)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sendStaticRequest(nonReplayReq, time.Second, nil); err == nil || !strings.Contains(err.Error(), "not replayable") {
			t.Fatalf("expected non-replayable error, got %v", err)
		}
	})

	t.Run("context cancellation aborts retry sleep promptly", func(t *testing.T) {
		saveSendRequestGlobals(t)
		certPath = validCertFile
		tlsServerName = "a.test-project.gce-xfstests"
		internalRetryInterval = 10 * time.Second
		internalMaxAttempts = 5

		url, _ := startScriptedHTTPSServer(t, validPair, func(_ int, raw net.Conn) (net.Conn, bool) {
			_ = raw.Close()
			return nil, false
		}, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(80 * time.Millisecond)
			cancel()
		}()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/internal", bytes.NewBufferString(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = sendStaticRequest(req, time.Second, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("cancellation waited too long: %v", time.Since(start))
		}
	})
}

func TestSendInternalRequestReplayAndFreshIDs(t *testing.T) {
	now := time.Now()
	validCertFile, validPair := generateTestCertFiles(t,
		now.Add(-time.Hour), now.Add(24*time.Hour),
		[]string{"*.test-project.gce-xfstests"},
	)

	discardLogger := func() *logrus.Entry {
		l := logrus.New()
		l.SetOutput(io.Discard)
		return logrus.NewEntry(l)
	}

	t.Run("slow handler timeout retries with same request_id and runs side effect once", func(t *testing.T) {
		saveSendRequestGlobals(t)
		certPath = validCertFile
		tlsServerName = "a.test-project.gce-xfstests"
		internalLTMTimeout = 120 * time.Millisecond
		internalRetryInterval = 20 * time.Millisecond
		internalMaxAttempts = 5

		cache := NewReplayCache(time.Hour, 64)
		var sideEffects atomic.Int32
		var seenMu sync.Mutex
		var seenIDs []string
		var gotReplayed atomic.Bool

		url, _ := startScriptedHTTPSServer(t, validPair, func(_ int, raw net.Conn) (net.Conn, bool) {
			return raw, true
		}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := ParseTaskRequest(w, r, true)
			if err != nil {
				return
			}
			seenMu.Lock()
			seenIDs = append(seenIDs, c.RequestID)
			seenMu.Unlock()

			digest, err := TaskRequestDigest(c)
			if err != nil {
				t.Errorf("TaskRequestDigest: %v", err)
				return
			}
			handle, rec, err := cache.Begin(r.Context(), c.RequestID, digest)
			if err != nil {
				return
			}
			if rec != nil {
				gotReplayed.Store(rec.Response.Replayed)
				_ = WriteJSON(w, rec.StatusCode, rec.Response)
				return
			}
			defer handle.Abort()

			// Exceed the first client attempt's timeout before completing.
			time.Sleep(180 * time.Millisecond)
			sideEffects.Add(1)
			resp := SimpleResponse{Status: true, TestID: c.ExtraOptions.TestID, Msg: "Launching tests"}
			handle.Complete(http.StatusOK, resp)
			_ = WriteJSON(w, http.StatusOK, resp)
		}))

		addr := strings.TrimPrefix(url, "https://")
		resolveLTMAddr = func(*logrus.Entry) string { return addr }

		req := TaskRequest{
			CmdLine: "c21va2U=",
			Options: &UserOptions{GsKernel: "gs://bkt/bzImage"},
			ExtraOptions: &InternalOptions{
				TestID:    "20261206190000",
				Requester: KCSTest,
			},
		}
		SendInternalRequest(req, discardLogger(), false)

		if sideEffects.Load() != 1 {
			t.Fatalf("sideEffects = %d, want 1", sideEffects.Load())
		}
		if !gotReplayed.Load() {
			t.Fatal("expected retry to hit replay cache with Replayed=true")
		}
		seenMu.Lock()
		defer seenMu.Unlock()
		if len(seenIDs) < 2 {
			t.Fatalf("expected at least 2 HTTP attempts, got %v", seenIDs)
		}
		for i := 1; i < len(seenIDs); i++ {
			if seenIDs[i] != seenIDs[0] {
				t.Fatalf("retry changed request_id: %v", seenIDs)
			}
		}
	})

	t.Run("distinct sends overwrite inherited request_id and bisect loop avoids 409", func(t *testing.T) {
		saveSendRequestGlobals(t)
		certPath = validCertFile
		tlsServerName = "a.test-project.gce-xfstests"
		internalKCSTimeout = 2 * time.Second
		internalLTMTimeout = 2 * time.Second
		internalRetryInterval = 20 * time.Millisecond
		internalMaxAttempts = 3

		kcsCache := NewReplayCache(time.Hour, 64)
		ltmCache := NewReplayCache(time.Hour, 64)

		var kcsIDs, ltmIDs []string
		var mu sync.Mutex
		var storedOnKCS, storedOnLTM TaskRequest

		makePeerHandler := func(cache *ReplayCache, recordIDs *[]string, store *TaskRequest) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				c, err := ParseTaskRequest(w, r, true)
				if err != nil {
					return
				}
				digest, err := TaskRequestDigest(c)
				if err != nil {
					_ = SendErrorResponse(w, http.StatusInternalServerError, err.Error())
					return
				}
				handle, rec, err := cache.Begin(r.Context(), c.RequestID, digest)
				if errors.Is(err, ErrRequestIDConflict) {
					_ = SendErrorResponse(w, http.StatusConflict, err.Error())
					return
				}
				if err != nil {
					return
				}
				if rec != nil {
					_ = WriteJSON(w, rec.StatusCode, rec.Response)
					return
				}
				defer handle.Abort()

				mu.Lock()
				*recordIDs = append(*recordIDs, c.RequestID)
				// Deliberately keep c.RequestID on the stored copy to verify
				// SendInternalRequest overwrites it even without handler clearing.
				*store = c
				mu.Unlock()

				resp := SimpleResponse{Status: true, TestID: c.ExtraOptions.TestID, Msg: "ok"}
				handle.Complete(http.StatusOK, resp)
				_ = WriteJSON(w, http.StatusOK, resp)
			}
		}

		kcsURL, _ := startScriptedHTTPSServer(t, validPair, func(_ int, raw net.Conn) (net.Conn, bool) {
			return raw, true
		}, makePeerHandler(kcsCache, &kcsIDs, &storedOnKCS))
		ltmURL, _ := startScriptedHTTPSServer(t, validPair, func(_ int, raw net.Conn) (net.Conn, bool) {
			return raw, true
		}, makePeerHandler(ltmCache, &ltmIDs, &storedOnLTM))

		kcsAddr := strings.TrimPrefix(kcsURL, "https://")
		ltmAddr := strings.TrimPrefix(ltmURL, "https://")
		resolveKCSAddr = func(*logrus.Entry) string { return kcsAddr }
		resolveLTMAddr = func(*logrus.Entry) string { return ltmAddr }

		log := discardLogger()

		// 1. LTM -> KCS: LTMBisectStart (even with pre-populated RequestID).
		startReq := TaskRequest{
			RequestID: "pre-populated-id",
			CmdLine:   "c21va2U=",
			Options:   &UserOptions{GoodCommit: "v6.11", BadCommit: "v6.12"},
			ExtraOptions: &InternalOptions{
				TestID:    "20261206190000",
				Requester: LTMBisectStart,
			},
		}
		SendInternalRequest(startReq, log, true)
		if startReq.RequestID != "pre-populated-id" {
			t.Fatalf("SendInternalRequest mutated caller RequestID to %q", startReq.RequestID)
		}

		// 2. KCS -> LTM: KCSBisectStep built from storedOnKCS.
		step1Req := storedOnKCS
		step1Opts := *step1Req.Options
		step1Opts.CommitID = "11111111"
		step1Req.Options = &step1Opts
		step1Extra := *step1Req.ExtraOptions
		step1Extra.TestID = "20261206190000-11111111"
		step1Extra.Requester = KCSBisectStep
		step1Req.ExtraOptions = &step1Extra
		SendInternalRequest(step1Req, log, false)

		// 3. LTM -> KCS: LTMBisectStep report built from storedOnLTM.
		reportReq := storedOnLTM
		reportExtra := *reportReq.ExtraOptions
		reportExtra.TestID = "20261206190000"
		reportExtra.Requester = LTMBisectStep
		reportExtra.TestResult = Pass
		reportReq.ExtraOptions = &reportExtra
		SendInternalRequest(reportReq, log, true)

		// 4. KCS -> LTM: second KCSBisectStep built from storedOnKCS.
		step2Req := storedOnKCS
		step2Opts := *step2Req.Options
		step2Opts.CommitID = "22222222"
		step2Req.Options = &step2Opts
		step2Extra := *step2Req.ExtraOptions
		step2Extra.TestID = "20261206190000-22222222"
		step2Extra.Requester = KCSBisectStep
		step2Req.ExtraOptions = &step2Extra
		SendInternalRequest(step2Req, log, false)

		mu.Lock()
		defer mu.Unlock()
		if len(kcsIDs) != 2 || len(ltmIDs) != 2 {
			t.Fatalf("expected 2 KCS and 2 LTM calls, got kcs=%v ltm=%v", kcsIDs, ltmIDs)
		}
		all := map[string]bool{}
		for _, id := range append(append([]string{}, kcsIDs...), ltmIDs...) {
			if id == "" || id == "pre-populated-id" {
				t.Fatalf("unexpected request_id %q", id)
			}
			if all[id] {
				t.Fatalf("reused request_id %q across distinct sends (kcs=%v ltm=%v)", id, kcsIDs, ltmIDs)
			}
			all[id] = true
		}
	})
}

func TestSendInternalRequestKCSShutdownRaceRecovery(t *testing.T) {
	now := time.Now()
	validCertFile, validPair := generateTestCertFiles(t,
		now.Add(-time.Hour), now.Add(24*time.Hour),
		[]string{"*.test-project.gce-xfstests"},
	)

	discardLogger := func() *logrus.Entry {
		l := logrus.New()
		l.SetOutput(io.Discard)
		return logrus.NewEntry(l)
	}

	t.Run("503 from shutting-down KCS re-resolves and succeeds on relaunched KCS with same request_id", func(t *testing.T) {
		saveSendRequestGlobals(t)
		certPath = validCertFile
		tlsServerName = "a.test-project.gce-xfstests"
		internalKCSTimeout = 2 * time.Second
		internalRetryInterval = 20 * time.Millisecond
		internalMaxAttempts = 5

		var mu sync.Mutex
		var oldID, newID string
		var oldHits, newHits atomic.Int32

		oldURL, _ := startScriptedHTTPSServer(t, validPair, func(_ int, raw net.Conn) (net.Conn, bool) {
			return raw, true
		}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := ParseTaskRequest(w, r, true)
			if err != nil {
				return
			}
			oldHits.Add(1)
			mu.Lock()
			oldID = c.RequestID
			mu.Unlock()
			_ = SendErrorResponse(w, http.StatusServiceUnavailable, "KCS server is shutting down")
		}))

		newURL, _ := startScriptedHTTPSServer(t, validPair, func(_ int, raw net.Conn) (net.Conn, bool) {
			return raw, true
		}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := ParseTaskRequest(w, r, true)
			if err != nil {
				return
			}
			newHits.Add(1)
			mu.Lock()
			newID = c.RequestID
			mu.Unlock()
			_ = WriteJSON(w, http.StatusOK, SimpleResponse{
				Status: true,
				TestID: c.ExtraOptions.TestID,
				Msg:    "Building kernel for LTM",
			})
		}))

		oldAddr := strings.TrimPrefix(oldURL, "https://")
		newAddr := strings.TrimPrefix(newURL, "https://")
		var resolveCalls atomic.Int32
		resolveKCSAddr = func(*logrus.Entry) string {
			if resolveCalls.Add(1) == 1 {
				return oldAddr
			}
			return newAddr
		}

		req := TaskRequest{
			CmdLine: "c21va2U=",
			Options: &UserOptions{CommitID: "HEAD", GitRepo: "https://github.com/tytso/ext4.git"},
			ExtraOptions: &InternalOptions{
				TestID:    "20261206195000",
				Requester: LTMBuild,
			},
		}
		SendInternalRequest(req, discardLogger(), true)

		if resolveCalls.Load() != 2 {
			t.Fatalf("resolveKCSAddr calls = %d, want 2", resolveCalls.Load())
		}
		if oldHits.Load() != 1 || newHits.Load() != 1 {
			t.Fatalf("hits old=%d new=%d, want 1 and 1", oldHits.Load(), newHits.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if oldID == "" || oldID != newID {
			t.Fatalf("request_id mismatch across 503 relaunch: old=%q new=%q", oldID, newID)
		}
	})

	t.Run("closed KCS listener re-resolves and succeeds on relaunched KCS", func(t *testing.T) {
		saveSendRequestGlobals(t)
		certPath = validCertFile
		tlsServerName = "a.test-project.gce-xfstests"
		internalKCSTimeout = 2 * time.Second
		internalRetryInterval = 20 * time.Millisecond
		internalMaxAttempts = 5

		deadLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		deadAddr := deadLn.Addr().String()
		_ = deadLn.Close()

		var newHits atomic.Int32
		var gotID string
		var mu sync.Mutex
		newURL, _ := startScriptedHTTPSServer(t, validPair, func(_ int, raw net.Conn) (net.Conn, bool) {
			return raw, true
		}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := ParseTaskRequest(w, r, true)
			if err != nil {
				return
			}
			newHits.Add(1)
			mu.Lock()
			gotID = c.RequestID
			mu.Unlock()
			_ = WriteJSON(w, http.StatusOK, SimpleResponse{
				Status: true,
				TestID: c.ExtraOptions.TestID,
				Msg:    "Building kernel for LTM",
			})
		}))
		newAddr := strings.TrimPrefix(newURL, "https://")

		var resolveCalls atomic.Int32
		resolveKCSAddr = func(*logrus.Entry) string {
			if resolveCalls.Add(1) == 1 {
				return deadAddr
			}
			return newAddr
		}

		req := TaskRequest{
			CmdLine: "c21va2U=",
			Options: &UserOptions{CommitID: "HEAD", GitRepo: "https://github.com/tytso/ext4.git"},
			ExtraOptions: &InternalOptions{
				TestID:    "20261206195001",
				Requester: LTMBuild,
			},
		}
		SendInternalRequest(req, discardLogger(), true)

		if resolveCalls.Load() != 2 || newHits.Load() != 1 {
			t.Fatalf("resolveCalls=%d newHits=%d, want 2 and 1", resolveCalls.Load(), newHits.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if gotID == "" {
			t.Fatal("expected non-empty request_id on relaunched KCS")
		}
	})

	t.Run("persistent 503 returns 503 after max attempts without trailing sleep", func(t *testing.T) {
		saveSendRequestGlobals(t)
		certPath = validCertFile
		tlsServerName = "a.test-project.gce-xfstests"
		internalRetryInterval = 120 * time.Millisecond
		internalMaxAttempts = 3

		var hits atomic.Int32
		url, _ := startScriptedHTTPSServer(t, validPair, func(_ int, raw net.Conn) (net.Conn, bool) {
			return raw, true
		}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			_ = SendErrorResponse(w, http.StatusServiceUnavailable, "KCS server is shutting down")
		}))

		start := time.Now()
		resp, err := sendRequest(func() (*http.Request, error) {
			return http.NewRequest(http.MethodPost, url+"/internal", bytes.NewBufferString(`{}`))
		}, 2*time.Second, nil)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("expected 503 response without transport error, got err=%v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", resp.StatusCode)
		}
		if hits.Load() != 3 {
			t.Fatalf("hits = %d, want 3", hits.Load())
		}
		// 2 sleeps between 3 attempts (~240ms), strictly less than 3 sleeps (360ms).
		if elapsed < 200*time.Millisecond || elapsed >= 340*time.Millisecond {
			t.Fatalf("elapsed = %v, expected ~240ms with no trailing sleep", elapsed)
		}
	})

	t.Run("LTM-bound retries keep fixed resolved address", func(t *testing.T) {
		saveSendRequestGlobals(t)
		certPath = validCertFile
		tlsServerName = "a.test-project.gce-xfstests"
		internalLTMTimeout = 2 * time.Second
		internalRetryInterval = 20 * time.Millisecond
		internalMaxAttempts = 4

		url, attempts := startScriptedHTTPSServer(t, validPair, func(attempt int, raw net.Conn) (net.Conn, bool) {
			if attempt == 1 {
				_ = raw.Close()
				return nil, false
			}
			return raw, true
		}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := ParseTaskRequest(w, r, true)
			if err != nil {
				return
			}
			_ = WriteJSON(w, http.StatusOK, SimpleResponse{Status: true, TestID: c.ExtraOptions.TestID, Msg: "ok"})
		}))
		addr := strings.TrimPrefix(url, "https://")
		var ltmResolves atomic.Int32
		resolveLTMAddr = func(*logrus.Entry) string {
			ltmResolves.Add(1)
			return addr
		}

		SendInternalRequest(TaskRequest{
			CmdLine: "c21va2U=",
			Options: &UserOptions{},
			ExtraOptions: &InternalOptions{
				TestID:    "20261206195002",
				Requester: KCSTest,
			},
		}, discardLogger(), false)

		if ltmResolves.Load() != 1 {
			t.Fatalf("resolveLTMAddr calls = %d, want 1", ltmResolves.Load())
		}
		if attempts.Load() != 2 {
			t.Fatalf("attempts = %d, want 2", attempts.Load())
		}
	})
}
