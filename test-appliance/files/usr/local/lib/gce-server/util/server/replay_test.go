package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"thunk.org/gce-server/util/check"
)

func digestForTest(s string) [32]byte {
	return sha256.Sum256([]byte(s))
}

func TestGenerateRequestIDAndTaskRequestDigest(t *testing.T) {
	id1, err := GenerateRequestID()
	if err != nil {
		t.Fatalf("GenerateRequestID() failed: %v", err)
	}
	id2, err := GenerateRequestID()
	if err != nil {
		t.Fatalf("GenerateRequestID() second call failed: %v", err)
	}
	if len(id1) != 32 || len(id2) != 32 {
		t.Fatalf("unexpected request ID lengths: %d, %d", len(id1), len(id2))
	}
	if id1 == id2 {
		t.Fatalf("expected distinct request IDs, both were %q", id1)
	}
	if err := check.ValidateRequestID(id1); err != nil {
		t.Fatalf("generated ID %q failed validation: %v", id1, err)
	}

	extra := &InternalOptions{
		TestID:    "20261206190000",
		Requester: LTMBuild,
		Password:  "secret-1",
	}
	req1 := TaskRequest{
		RequestID:    "req-aaa",
		CmdLine:      "c21va2U=",
		Options:      &UserOptions{CommitID: "HEAD"},
		ExtraOptions: extra,
	}
	req2 := TaskRequest{
		RequestID: "req-bbb",
		CmdLine:   "c21va2U=",
		Options:   &UserOptions{CommitID: "HEAD"},
		ExtraOptions: &InternalOptions{
			TestID:    "20261206190000",
			Requester: LTMBuild,
			Password:  "secret-2",
		},
	}
	d1, err := TaskRequestDigest(req1)
	if err != nil {
		t.Fatalf("TaskRequestDigest(req1) failed: %v", err)
	}
	d2, err := TaskRequestDigest(req2)
	if err != nil {
		t.Fatalf("TaskRequestDigest(req2) failed: %v", err)
	}
	if d1 != d2 {
		t.Fatal("expected identical digests when only RequestID and Password differ")
	}
	// Caller's struct and ExtraOptions pointer must not be mutated.
	if req1.RequestID != "req-aaa" {
		t.Fatalf("TaskRequestDigest mutated RequestID to %q", req1.RequestID)
	}
	if extra.Password != "secret-1" {
		t.Fatalf("TaskRequestDigest mutated ExtraOptions.Password to %q", extra.Password)
	}

	reqDiff := req2
	reqDiff.Options = &UserOptions{CommitID: "v6.12"}
	d3, err := TaskRequestDigest(reqDiff)
	if err != nil {
		t.Fatalf("TaskRequestDigest(reqDiff) failed: %v", err)
	}
	if d1 == d3 {
		t.Fatal("expected distinct digests for differing payloads")
	}

	// Nil Options and empty UserOptions canonicalize identically.
	dNil, err := TaskRequestDigest(TaskRequest{CmdLine: "c21va2U="})
	if err != nil {
		t.Fatal(err)
	}
	dEmpty, err := TaskRequestDigest(TaskRequest{CmdLine: "c21va2U=", Options: &UserOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	if dNil != dEmpty {
		t.Fatal("expected nil Options and empty UserOptions to share digest")
	}
}

func TestReplayCacheCompletedSingleflightAbortCancelAndConflict(t *testing.T) {
	ctx := context.Background()

	t.Run("nil cache and empty requestID bypass tracking", func(t *testing.T) {
		var nilCache *ReplayCache
		h, rec, err := nilCache.Begin(ctx, "req-1", digestForTest("a"))
		if h != nil || rec != nil || err != nil {
			t.Fatalf("nil cache Begin = (%v, %v, %v), want (nil, nil, nil)", h, rec, err)
		}
		h.Complete(http.StatusOK, SimpleResponse{Status: true})
		h.Abort()

		cache := NewReplayCache(time.Hour, 16)
		h, rec, err = cache.Begin(ctx, "", digestForTest("a"))
		if h != nil || rec != nil || err != nil {
			t.Fatalf("empty ID Begin = (%v, %v, %v), want (nil, nil, nil)", h, rec, err)
		}
	})

	t.Run("completed replay returns exact status and Replayed=true", func(t *testing.T) {
		cache := NewReplayCache(time.Hour, 16)
		d := digestForTest("payload-1")

		h, rec, err := cache.Begin(ctx, "req-1", d)
		if err != nil || rec != nil || h == nil {
			t.Fatalf("first Begin = (%v, %v, %v)", h, rec, err)
		}
		want := SimpleResponse{Status: true, TestID: "20261206190000", Msg: "Launching tests"}
		h.Complete(http.StatusOK, want)
		h.Abort() // no-op after Complete

		h2, rec2, err := cache.Begin(ctx, "req-1", d)
		if err != nil || h2 != nil || rec2 == nil {
			t.Fatalf("replay Begin = (%v, %v, %v)", h2, rec2, err)
		}
		if rec2.StatusCode != http.StatusOK {
			t.Fatalf("StatusCode = %d, want 200", rec2.StatusCode)
		}
		if !rec2.Response.Replayed {
			t.Fatal("expected Replayed=true on cached reply")
		}
		if rec2.Response.TestID != want.TestID || rec2.Response.Msg != want.Msg || !rec2.Response.Status {
			t.Fatalf("unexpected replayed response: %+v", rec2.Response)
		}

		// Deterministic 400 error is also replayed faithfully.
		dErr := digestForTest("bad-payload")
		he, _, err := cache.Begin(ctx, "req-err", dErr)
		if err != nil || he == nil {
			t.Fatalf("error Begin failed: %v", err)
		}
		he.Complete(http.StatusBadRequest, SimpleResponse{Status: false, Msg: "invalid config"})
		_, recErr, err := cache.Begin(ctx, "req-err", dErr)
		if err != nil || recErr == nil {
			t.Fatalf("replayed 400 failed: rec=%v err=%v", recErr, err)
		}
		if recErr.StatusCode != http.StatusBadRequest || recErr.Response.Status || !recErr.Response.Replayed || recErr.Response.Msg != "invalid config" {
			t.Fatalf("unexpected replayed 400 record: %+v", recErr)
		}
	})

	t.Run("same request_id with different digest returns ErrRequestIDConflict", func(t *testing.T) {
		cache := NewReplayCache(time.Hour, 16)
		h, _, err := cache.Begin(ctx, "req-conflict", digestForTest("payload-A"))
		if err != nil || h == nil {
			t.Fatalf("first Begin failed: %v", err)
		}
		// Conflict while still in flight.
		if _, _, err := cache.Begin(ctx, "req-conflict", digestForTest("payload-B")); !errors.Is(err, ErrRequestIDConflict) {
			t.Fatalf("in-flight conflict err = %v, want ErrRequestIDConflict", err)
		}
		h.Complete(http.StatusOK, SimpleResponse{Status: true, Msg: "ok"})
		// Conflict after completion.
		if _, _, err := cache.Begin(ctx, "req-conflict", digestForTest("payload-B")); !errors.Is(err, ErrRequestIDConflict) {
			t.Fatalf("completed conflict err = %v, want ErrRequestIDConflict", err)
		}
	})

	t.Run("concurrent in-flight duplicates wait for owner and run handler once", func(t *testing.T) {
		cache := NewReplayCache(time.Hour, 16)
		d := digestForTest("slow-sharder")
		var execCount atomic.Int32
		ownerEntered := make(chan struct{})
		releaseOwner := make(chan struct{})

		const callers = 6
		results := make([]*ReplayRecord, callers)
		errs := make([]error, callers)
		var wg sync.WaitGroup

		// Start owner first so it deterministically wins ownership.
		wg.Add(1)
		go func() {
			defer wg.Done()
			h, rec, err := cache.Begin(ctx, "req-slow", d)
			errs[0] = err
			if err != nil || rec != nil {
				results[0] = rec
				return
			}
			defer h.Abort()
			execCount.Add(1)
			close(ownerEntered)
			<-releaseOwner
			h.Complete(http.StatusOK, SimpleResponse{Status: true, TestID: "t-1", Msg: "done"})
		}()

		<-ownerEntered
		for i := 1; i < callers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				h, rec, err := cache.Begin(ctx, "req-slow", d)
				errs[idx] = err
				results[idx] = rec
				if h != nil {
					execCount.Add(1)
					h.Abort()
				}
			}(i)
		}

		// Give waiters a moment to enter select on done.
		time.Sleep(30 * time.Millisecond)
		close(releaseOwner)
		wg.Wait()

		if execCount.Load() != 1 {
			t.Fatalf("handler executed %d times, want 1", execCount.Load())
		}
		for i := 0; i < callers; i++ {
			if errs[i] != nil {
				t.Fatalf("caller %d err = %v", i, errs[i])
			}
			if i > 0 {
				if results[i] == nil || !results[i].Response.Replayed || results[i].Response.TestID != "t-1" {
					t.Fatalf("waiter %d got %+v, want replayed t-1", i, results[i])
				}
			}
		}
	})

	t.Run("waiter context cancellation unblocks without corrupting owner", func(t *testing.T) {
		cache := NewReplayCache(time.Hour, 16)
		d := digestForTest("cancel-waiter")

		owner, _, err := cache.Begin(ctx, "req-cancel", d)
		if err != nil || owner == nil {
			t.Fatalf("owner Begin failed: %v", err)
		}

		waitCtx, cancel := context.WithCancel(ctx)
		waitErrCh := make(chan error, 1)
		go func() {
			_, _, err := cache.Begin(waitCtx, "req-cancel", d)
			waitErrCh <- err
		}()

		time.Sleep(20 * time.Millisecond)
		cancel()

		select {
		case err := <-waitErrCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("waiter err = %v, want context.Canceled", err)
			}
		case <-time.After(time.Second):
			t.Fatal("waiter did not unblock on context cancel")
		}

		owner.Complete(http.StatusOK, SimpleResponse{Status: true, TestID: "t-ok", Msg: "ok"})
		_, rec, err := cache.Begin(ctx, "req-cancel", d)
		if err != nil || rec == nil || !rec.Response.Replayed || rec.Response.TestID != "t-ok" {
			t.Fatalf("subsequent retry got (%+v, %v), want replayed t-ok", rec, err)
		}
	})

	t.Run("owner abort or pre-commit panic wakes waiter to take ownership", func(t *testing.T) {
		cache := NewReplayCache(time.Hour, 16)
		d := digestForTest("abort-retry")

		owner, _, err := cache.Begin(ctx, "req-abort", d)
		if err != nil || owner == nil {
			t.Fatalf("owner Begin failed: %v", err)
		}

		waiterGotHandle := make(chan *ReplayHandle, 1)
		go func() {
			h, rec, err := cache.Begin(ctx, "req-abort", d)
			if err != nil || rec != nil {
				waiterGotHandle <- nil
				return
			}
			waiterGotHandle <- h
		}()

		time.Sleep(20 * time.Millisecond)
		// Simulate panic before Complete -> deferred Abort runs.
		func() {
			defer func() { _ = recover() }()
			defer owner.Abort()
			panic("boom before commit")
		}()

		select {
		case h := <-waiterGotHandle:
			if h == nil {
				t.Fatal("waiter failed to acquire ownership after owner Abort")
			}
			h.Complete(http.StatusOK, SimpleResponse{Status: true, TestID: "recovered", Msg: "ok"})
		case <-time.After(time.Second):
			t.Fatal("waiter deadlocked after owner Abort")
		}

		_, rec, err := cache.Begin(ctx, "req-abort", d)
		if err != nil || rec == nil || rec.Response.TestID != "recovered" || !rec.Response.Replayed {
			t.Fatalf("post-recovery replay got (%+v, %v)", rec, err)
		}
	})
}

func TestReplayCacheTTLEvictionAndFullInFlightFallback(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 19, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	cache := NewReplayCache(10*time.Minute, 2)
	cache.now = clock

	// Fill cache with two completed entries.
	h1, _, _ := cache.Begin(ctx, "id-1", digestForTest("1"))
	h1.Complete(http.StatusOK, SimpleResponse{Status: true, TestID: "t1"})
	advance(time.Minute)

	h2, _, _ := cache.Begin(ctx, "id-2", digestForTest("2"))
	h2.Complete(http.StatusOK, SimpleResponse{Status: true, TestID: "t2"})
	advance(time.Minute)

	// Inserting a third evicts the oldest completed entry (id-1), keeping id-2.
	h3, _, err := cache.Begin(ctx, "id-3", digestForTest("3"))
	if err != nil || h3 == nil {
		t.Fatalf("Begin(id-3) failed: %v", err)
	}
	h3.Complete(http.StatusOK, SimpleResponse{Status: true, TestID: "t3"})

	if _, rec, _ := cache.Begin(ctx, "id-2", digestForTest("2")); rec == nil || rec.Response.TestID != "t2" {
		t.Fatalf("expected id-2 to survive eviction, got %+v", rec)
	}
	// id-1 was evicted, so reusing it with a new digest starts fresh (not conflict).
	h1New, rec1New, err := cache.Begin(ctx, "id-1", digestForTest("1-new"))
	if err != nil || rec1New != nil || h1New == nil {
		t.Fatalf("expected evicted id-1 to start fresh, got (%v, %v, %v)", h1New, rec1New, err)
	}
	h1New.Abort()

	// Advance past TTL: completed entries expire and are evicted.
	advance(11 * time.Minute)
	h2Fresh, rec2Fresh, err := cache.Begin(ctx, "id-2", digestForTest("2-after-ttl"))
	if err != nil || rec2Fresh != nil || h2Fresh == nil {
		t.Fatalf("expected expired id-2 to be evicted, got (%v, %v, %v)", h2Fresh, rec2Fresh, err)
	}
	// Keep h2Fresh in flight, fill slot 2 with another in-flight entry.
	hInFlight, _, err := cache.Begin(ctx, "id-inflight", digestForTest("inf"))
	if err != nil || hInFlight == nil {
		t.Fatalf("Begin(id-inflight) failed: %v", err)
	}

	// Cache is now full of in-flight entries: a third request proceeds untracked.
	hUntracked, recUntracked, err := cache.Begin(ctx, "id-overflow", digestForTest("ovf"))
	if err != nil || hUntracked != nil || recUntracked != nil {
		t.Fatalf("expected untracked fallback when full of in-flight entries, got (%v, %v, %v)", hUntracked, recUntracked, err)
	}

	h2Fresh.Abort()
	hInFlight.Abort()
}

func TestParseTaskRequestRequestIDValidationAndAuthOrdering(t *testing.T) {
	// Valid request_id passes on both external and internal endpoints.
	rec, parsed, err := postTaskRequestForTest(t, TaskRequest{
		RequestID: "0123456789abcdef0123456789abcdef",
		Options:   &UserOptions{},
	}, false)
	if err != nil || rec.Code != http.StatusOK || parsed.RequestID != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("valid request_id failed: code=%d parsed=%+v err=%v", rec.Code, parsed, err)
	}

	// Invalid request_id returns 400 on authenticated request.
	for _, bad := range []string{"bad id", "a/b", strings.Repeat("a", 129)} {
		rec, _, err := postTaskRequestForTest(t, TaskRequest{
			RequestID: bad,
			Options:   &UserOptions{},
		}, false)
		if err == nil || rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for request_id=%q, got code=%d err=%v", bad, rec.Code, err)
		}
	}

	// On /internal, authentication runs before request_id validation (403, not 400).
	rec, _, err = postTaskRequestForTest(t, TaskRequest{
		RequestID: "invalid/id",
		ExtraOptions: &InternalOptions{
			TestID:    "t1",
			Requester: LTMBuild,
			Password:  "wrong-password",
		},
	}, true)
	if err == nil || rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unauthenticated internal request, got code=%d err=%v", rec.Code, err)
	}

	// WriteJSON writes status code, JSON content type, and omitempty Replayed flag.
	w := httptest.NewRecorder()
	if err := WriteJSON(w, http.StatusConflict, SimpleResponse{Status: false, Msg: "conflict"}); err != nil {
		t.Fatalf("WriteJSON failed: %v", err)
	}
	if w.Code != http.StatusConflict || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("unexpected WriteJSON headers/code: %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	if strings.Contains(w.Body.String(), "replayed") {
		t.Fatalf("expected replayed=false to be omitted, got %q", w.Body.String())
	}
	var decoded SimpleResponse
	if err := json.Unmarshal(w.Body.Bytes(), &decoded); err != nil || decoded.Msg != "conflict" {
		t.Fatalf("unexpected WriteJSON body: %q (err=%v)", w.Body.String(), err)
	}

	// Server Instance initializes a non-nil ReplayCache.
	inst, err := New("127.0.0.1:0", "replay-test")
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	if inst.ReplayCache() == nil {
		t.Fatal("expected New() to initialize ReplayCache")
	}
}
