package tmdb

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func rateLimited(t *testing.T, refusals int32) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	old := retryBase
	retryBase = time.Millisecond
	t.Cleanup(func() { retryBase = old })
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= refusals {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Write([]byte(`{"name": "Brendan Fraser"}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestGetURL_RetriesWhenRateLimited(t *testing.T) {
	srv, calls := rateLimited(t, 2)
	body, status, err := GetURL(srv.Client(), srv.URL)
	if err != nil || status != http.StatusOK || Str(body, "name") != "Brendan Fraser" {
		t.Fatalf("GetURL() = %v, %d, %v, want the body after two 429s", body, status, err)
	}
	if got := calls.Load(); got != 3 {
		t.Errorf("calls = %d, want 3", got)
	}
}

func TestGetURL_GivesUpWhenStillRateLimited(t *testing.T) {
	srv, calls := rateLimited(t, 1000)
	body, status, err := GetURL(srv.Client(), srv.URL)
	if err != nil || body != nil || status != http.StatusTooManyRequests {
		t.Fatalf("GetURL() = %v, %d, %v, want nil, 429, nil", body, status, err)
	}
	if got := calls.Load(); got != maxRetries429+1 {
		t.Errorf("calls = %d, want %d", got, maxRetries429+1)
	}
}

func TestRetryWait(t *testing.T) {
	if got := retryWait("3", 0); got != 3*time.Second {
		t.Errorf("Retry-After 3 = %v", got)
	}
	if got := retryWait("600", 0); got != 10*time.Second {
		t.Errorf("Retry-After 600 = %v, want the 10s cap", got)
	}
	if got := retryWait("", 2); got != retryBase*4 {
		t.Errorf("no header, third try = %v, want %v", got, retryBase*4)
	}
}
