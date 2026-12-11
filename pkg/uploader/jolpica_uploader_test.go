package uploader

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock replaces now and waitUntil, so waiting moves the clock forward instead of sleeping.
type fakeClock struct {
	mu      sync.Mutex
	current time.Time
	waits   []time.Duration
}

func installFakeClock(t *testing.T) *fakeClock {
	t.Helper()
	clock := &fakeClock{current: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	originalNow, originalWaitUntil := now, waitUntil
	now = clock.Now
	waitUntil = func(ctx context.Context, deadline time.Time) error {
		clock.mu.Lock()
		defer clock.mu.Unlock()
		clock.waits = append(clock.waits, deadline.Sub(clock.current))
		if deadline.After(clock.current) {
			clock.current = deadline
		}
		return nil
	}
	t.Cleanup(func() { now, waitUntil = originalNow, originalWaitUntil })
	return clock
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current
}

func (c *fakeClock) Waits() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.waits)
}

func runSingleRequest(t *testing.T, serverURL string) RequestResult {
	t.Helper()
	resultc := make(chan RequestResult, 1)
	reqSem := make(chan struct{}, 1)
	dir := &ProcessedDirectory{SourceDirPath: "json/2026/01-Test Grand Prix"}
	config := UploadConfig{BaseUrl: serverURL, DryRun: true, MaxConcurrentRequests: 1}
	makeDataLoadRequest(context.Background(), resultc, reqSem, &rateLimitGate{}, http.DefaultClient, dir, config, "token")
	return <-resultc
}

func TestMakeDataLoadRequestRetriesRateLimitedRequests(t *testing.T) {
	clock := installFakeClock(t)
	var requestCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload JolpicaUploadRequestPayload
		if err := json.Unmarshal(body, &payload); err != nil || !payload.DryRun {
			t.Errorf("attempt %d sent an invalid body: %q", requestCount.Load()+1, body)
		}
		if requestCount.Add(1) <= 2 {
			w.Header().Set("Retry-After", "51")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Write([]byte(`{"updated_count": 1, "created_count": 0, "total_count": 1}`))
	}))
	defer server.Close()

	result := runSingleRequest(t, server.URL)

	if result.Err != nil {
		t.Fatalf("expected success, got error: %v", result.Err)
	}
	if result.StatusCode != http.StatusOK || result.ResponseData.TotalCount != 1 {
		t.Errorf("expected 200 with total_count 1, got %d with %+v", result.StatusCode, result.ResponseData)
	}
	if requestCount.Load() != 3 {
		t.Errorf("expected 3 requests, got %d", requestCount.Load())
	}
	expectedWaits := []time.Duration{51 * time.Second, 51 * time.Second}
	if waits := clock.Waits(); !slices.Equal(waits, expectedWaits) {
		t.Errorf("expected waits %v, got %v", expectedWaits, waits)
	}
}

func TestMakeDataLoadRequestFailsAfterMaxRateLimitRetries(t *testing.T) {
	clock := installFakeClock(t)
	var requestCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	result := runSingleRequest(t, server.URL)

	if result.Err == nil || !strings.Contains(result.Err.Error(), "rate limited (429) after 10 retries") {
		t.Fatalf("expected rate limit error, got %v", result.Err)
	}
	if requestCount.Load() != maxRateLimitRetries+1 {
		t.Errorf("expected %d requests, got %d", maxRateLimitRetries+1, requestCount.Load())
	}
	if waits := clock.Waits(); len(waits) != maxRateLimitRetries || waits[0] != defaultRateLimitDelay {
		t.Errorf("expected %d waits of %v, got %v", maxRateLimitRetries, defaultRateLimitDelay, waits)
	}
}

func TestMakeDataLoadRequestStopsWhenContextCancelledDuringWait(t *testing.T) {
	original := waitUntil
	waitUntil = func(ctx context.Context, deadline time.Time) error { return context.Canceled }
	t.Cleanup(func() { waitUntil = original })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	result := runSingleRequest(t, server.URL)

	if result.Err == nil || !strings.Contains(result.Err.Error(), "stopped waiting for rate limit to clear") {
		t.Fatalf("expected cancellation error, got %v", result.Err)
	}
}

// fastClock replaces now and waitUntil with a clock that runs 600 times faster than real time,
// so a 60 second rate limit window passes in 100ms. Unlike fakeClock, waiting really blocks,
// so concurrent requests interleave with waits as they would against the API.
type fastClock struct {
	start     time.Time
	realStart time.Time
}

const fastClockSpeed = 600

func installFastClock(t *testing.T) *fastClock {
	t.Helper()
	clock := &fastClock{start: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), realStart: time.Now()}
	originalNow, originalWaitUntil := now, waitUntil
	now = clock.Now
	waitUntil = func(ctx context.Context, deadline time.Time) error {
		timer := time.NewTimer(deadline.Sub(clock.Now()) / fastClockSpeed)
		defer timer.Stop()
		select {
		case <-timer.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	t.Cleanup(func() { now, waitUntil = originalNow, originalWaitUntil })
	return clock
}

func (c *fastClock) Now() time.Time {
	return c.start.Add(time.Since(c.realStart) * fastClockSpeed)
}

// newWindowedRateLimitServer allows limit requests in each fixed 60 second window of the
// clock, and refuses the rest with a 429 and the seconds left in the window.
func newWindowedRateLimitServer(t *testing.T, clock *fastClock, limit int) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	const window = time.Minute
	var mu sync.Mutex
	var windowStart time.Time
	var windowCount int
	var successCount, rateLimitedCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		mu.Lock()
		current := clock.Now()
		if start := current.Truncate(window); start != windowStart {
			windowStart, windowCount = start, 0
		}
		windowCount++
		allowed := windowCount <= limit
		retryAfter := int(math.Ceil(windowStart.Add(window).Sub(current).Seconds()))
		mu.Unlock()

		if !allowed {
			rateLimitedCount.Add(1)
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		successCount.Add(1)
		w.Write([]byte(`{"updated_count": 1, "created_count": 0, "total_count": 1}`))
	}))
	t.Cleanup(server.Close)
	return server, &successCount, &rateLimitedCount
}

func uploadDirectories(t *testing.T, serverURL string, dirCount int, maxConcurrentRequests int) []RequestResult {
	t.Helper()
	dirLoadResultc := make(chan DirectoryLoadResult, dirCount)
	for i := range dirCount {
		dirPath := fmt.Sprintf("json/2026/%02d-Test Grand Prix", i+1)
		dirLoadResultc <- DirectoryLoadResult{Path: dirPath, Result: &ProcessedDirectory{SourceDirPath: dirPath}}
	}
	close(dirLoadResultc)
	config := UploadConfig{BaseUrl: serverURL, DryRun: true, MaxConcurrentRequests: maxConcurrentRequests}

	var results []RequestResult
	for result := range sendDataLoadRequests(context.Background(), dirLoadResultc, config, "token") {
		if result.Err != nil || result.StatusCode != http.StatusOK {
			t.Errorf("expected success for %s, got status %d with error %v", result.ProcessedDir.SourceDirPath, result.StatusCode, result.Err)
		}
		results = append(results, result)
	}
	return results
}

func TestSendDataLoadRequestsSharesRateLimitPauseWithOneConcurrentRequest(t *testing.T) {
	clock := installFastClock(t)
	server, successCount, rateLimitedCount := newWindowedRateLimitServer(t, clock, 8)

	results := uploadDirectories(t, server.URL, 20, 1)

	// 20 requests need 3 windows of 8, and only the first request over each limit is refused.
	if len(results) != 20 || successCount.Load() != 20 {
		t.Errorf("expected 20 successful uploads, got %d results and %d successes", len(results), successCount.Load())
	}
	if rateLimitedCount.Load() != 2 {
		t.Errorf("expected 2 rate limited responses, got %d", rateLimitedCount.Load())
	}
	if elapsed := clock.Now().Sub(clock.start); elapsed < 2*time.Minute {
		t.Errorf("expected the upload to wait for 2 rate limit windows, took %v", elapsed)
	}
}

func TestSendDataLoadRequestsSharesRateLimitPauseWithManyConcurrentRequests(t *testing.T) {
	const maxConcurrentRequests = 4
	clock := installFastClock(t)
	server, successCount, rateLimitedCount := newWindowedRateLimitServer(t, clock, 8)

	results := uploadDirectories(t, server.URL, 40, maxConcurrentRequests)

	// Only requests already in flight when the limit is reached can be refused, so each of the
	// 4 limited windows allows at most maxConcurrentRequests 429s. Without the shared pause
	// every waiting directory would be refused in each window.
	if len(results) != 40 || successCount.Load() != 40 {
		t.Errorf("expected 40 successful uploads, got %d results and %d successes", len(results), successCount.Load())
	}
	if got := rateLimitedCount.Load(); got < 4 || got > 4*maxConcurrentRequests {
		t.Errorf("expected between 4 and %d rate limited responses, got %d", 4*maxConcurrentRequests, got)
	}
}

func TestRateLimitDelay(t *testing.T) {
	cases := []struct {
		name       string
		retryAfter string
		expected   time.Duration
	}{
		{"seconds", "51", 51 * time.Second},
		{"missing", "", defaultRateLimitDelay},
		{"invalid", "soon", defaultRateLimitDelay},
		{"zero is raised to one second", "0", time.Second},
		{"large is capped", "3600", maxRateLimitDelay},
		{"past http date", "Wed, 21 Oct 2015 07:28:00 GMT", time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := rateLimitDelay(tc.retryAfter); got != tc.expected {
				t.Errorf("rateLimitDelay(%q) = %v, expected %v", tc.retryAfter, got, tc.expected)
			}
		})
	}

	future := time.Now().Add(30 * time.Second).UTC().Format(http.TimeFormat)
	if got := rateLimitDelay(future); got < 28*time.Second || got > 30*time.Second {
		t.Errorf("rateLimitDelay(future http date) = %v, expected about 30s", got)
	}
}
