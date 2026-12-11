package uploader

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func recordRetryWaits(t *testing.T) *[]time.Duration {
	t.Helper()
	var waits []time.Duration
	original := waitForRetry
	waitForRetry = func(ctx context.Context, delay time.Duration) error {
		waits = append(waits, delay)
		return nil
	}
	t.Cleanup(func() { waitForRetry = original })
	return &waits
}

func runSingleRequest(t *testing.T, serverURL string) RequestResult {
	t.Helper()
	resultc := make(chan RequestResult, 1)
	reqSem := make(chan struct{}, 1)
	dir := &ProcessedDirectory{SourceDirPath: "json/2026/01-Test Grand Prix"}
	config := UploadConfig{BaseUrl: serverURL, DryRun: true, MaxConcurrentRequests: 1}
	makeDataLoadRequest(context.Background(), resultc, reqSem, http.DefaultClient, dir, config, "token")
	return <-resultc
}

func TestMakeDataLoadRequestRetriesRateLimitedRequests(t *testing.T) {
	waits := recordRetryWaits(t)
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
	if len(*waits) != len(expectedWaits) || (*waits)[0] != expectedWaits[0] || (*waits)[1] != expectedWaits[1] {
		t.Errorf("expected waits %v, got %v", expectedWaits, *waits)
	}
}

func TestMakeDataLoadRequestFailsAfterMaxRateLimitRetries(t *testing.T) {
	waits := recordRetryWaits(t)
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
	if len(*waits) != maxRateLimitRetries || (*waits)[0] != defaultRateLimitDelay {
		t.Errorf("expected %d waits of %v, got %v", maxRateLimitRetries, defaultRateLimitDelay, *waits)
	}
}

func TestMakeDataLoadRequestStopsWhenContextCancelledDuringWait(t *testing.T) {
	original := waitForRetry
	waitForRetry = func(ctx context.Context, delay time.Duration) error { return context.Canceled }
	t.Cleanup(func() { waitForRetry = original })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	result := runSingleRequest(t, server.URL)

	if result.Err == nil || !strings.Contains(result.Err.Error(), "stopped waiting to retry") {
		t.Fatalf("expected cancellation error, got %v", result.Err)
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
