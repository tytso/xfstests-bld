package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	defaultReplayTTL        = 2 * time.Hour
	defaultReplayMaxEntries = 4096
)

// ErrRequestIDConflict is returned when a request_id is reused for a
// request with a different canonical payload.
var ErrRequestIDConflict = errors.New("request_id already used for a different request")

// ReplayRecord stores the HTTP status and response body for a completed request.
type ReplayRecord struct {
	StatusCode int
	Response   SimpleResponse
}

type replayEntry struct {
	requestID string
	digest    [32]byte
	done      chan struct{}
	completed bool
	record    ReplayRecord
	createdAt time.Time
	updatedAt time.Time
}

// ReplayCache deduplicates retried requests by request_id with singleflight
// coalescing for concurrent in-flight duplicates.
type ReplayCache struct {
	mu         sync.Mutex
	entries    map[string]*replayEntry
	ttl        time.Duration
	maxEntries int
	now        func() time.Time
}

// ReplayHandle represents ownership of an in-flight request in a ReplayCache.
type ReplayHandle struct {
	cache *ReplayCache
	entry *replayEntry
	once  sync.Once
}

// GenerateRequestID returns a random 32-character lowercase hex request ID.
func GenerateRequestID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("failed to generate request_id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// TaskRequestDigest returns the SHA-256 digest of a canonical TaskRequest
// with RequestID and ExtraOptions.Password cleared so retries and in-flight
// build deduplication compare only the semantic payload.
func TaskRequestDigest(c TaskRequest) ([32]byte, error) {
	canonical := c
	canonical.RequestID = ""
	if canonical.Options == nil {
		canonical.Options = &UserOptions{}
	}
	if canonical.ExtraOptions != nil {
		extraCopy := *canonical.ExtraOptions
		extraCopy.Password = ""
		canonical.ExtraOptions = &extraCopy
	}
	b, err := json.Marshal(canonical)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(b), nil
}

// NewReplayCache creates a bounded ReplayCache whose completed entries expire
// after ttl.
func NewReplayCache(ttl time.Duration, maxEntries int) *ReplayCache {
	if ttl <= 0 {
		ttl = defaultReplayTTL
	}
	if maxEntries <= 0 {
		maxEntries = defaultReplayMaxEntries
	}
	return &ReplayCache{
		entries:    make(map[string]*replayEntry),
		ttl:        ttl,
		maxEntries: maxEntries,
		now:        time.Now,
	}
}

func (c *ReplayCache) evictExpiredLocked(now time.Time) {
	for id, entry := range c.entries {
		if entry.completed && now.Sub(entry.updatedAt) > c.ttl {
			delete(c.entries, id)
		}
	}
}

func (c *ReplayCache) evictOldestCompletedLocked() bool {
	var oldestID string
	var oldestTime time.Time
	found := false
	for id, entry := range c.entries {
		if !entry.completed {
			continue
		}
		if !found || entry.updatedAt.Before(oldestTime) {
			oldestID = id
			oldestTime = entry.updatedAt
			found = true
		}
	}
	if !found {
		return false
	}
	delete(c.entries, oldestID)
	return true
}

// Begin registers or awaits a request_id in the replay cache.
//
// When the cache is nil, requestID is empty, or the cache is full of in-flight
// entries, Begin returns (nil, nil, nil) so the request runs untracked.
// If the request_id already exists with a different digest, ErrRequestIDConflict
// is returned.  If it already completed, the recorded response is returned with
// Replayed set to true.  If another goroutine is currently executing the same
// request, Begin waits until that execution finishes or ctx is canceled.
func (c *ReplayCache) Begin(ctx context.Context, requestID string, digest [32]byte) (*ReplayHandle, *ReplayRecord, error) {
	if c == nil || requestID == "" {
		return nil, nil, nil
	}

	for {
		c.mu.Lock()
		now := c.now()
		c.evictExpiredLocked(now)

		if entry, ok := c.entries[requestID]; ok {
			if entry.digest != digest {
				c.mu.Unlock()
				return nil, nil, ErrRequestIDConflict
			}
			if entry.completed {
				rec := entry.record
				rec.Response.Replayed = true
				c.mu.Unlock()
				return nil, &rec, nil
			}
			done := entry.done
			c.mu.Unlock()

			select {
			case <-done:
				c.mu.Lock()
				if entry.completed {
					rec := entry.record
					rec.Response.Replayed = true
					c.mu.Unlock()
					return nil, &rec, nil
				}
				c.mu.Unlock()
				continue
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}

		if len(c.entries) >= c.maxEntries && !c.evictOldestCompletedLocked() {
			c.mu.Unlock()
			return nil, nil, nil
		}

		entry := &replayEntry{
			requestID: requestID,
			digest:    digest,
			done:      make(chan struct{}),
			createdAt: now,
			updatedAt: now,
		}
		c.entries[requestID] = entry
		c.mu.Unlock()
		return &ReplayHandle{cache: c, entry: entry}, nil, nil
	}
}

// Complete records the final HTTP status and response for this request and
// wakes any waiting duplicate requests.  It is safe to call on a nil handle.
func (h *ReplayHandle) Complete(statusCode int, resp SimpleResponse) {
	if h == nil || h.cache == nil || h.entry == nil {
		return
	}
	h.once.Do(func() {
		h.cache.mu.Lock()
		h.entry.record = ReplayRecord{
			StatusCode: statusCode,
			Response:   resp,
		}
		h.entry.completed = true
		h.entry.updatedAt = h.cache.now()
		close(h.entry.done)
		h.cache.mu.Unlock()
	})
}

// Abort removes an incomplete in-flight entry and wakes waiting duplicates so
// a retry can take ownership.  It is a no-op after Complete or on a nil handle.
func (h *ReplayHandle) Abort() {
	if h == nil || h.cache == nil || h.entry == nil {
		return
	}
	h.once.Do(func() {
		h.cache.mu.Lock()
		if cur, ok := h.cache.entries[h.entry.requestID]; ok && cur == h.entry {
			delete(h.cache.entries, h.entry.requestID)
		}
		close(h.entry.done)
		h.cache.mu.Unlock()
	})
}
