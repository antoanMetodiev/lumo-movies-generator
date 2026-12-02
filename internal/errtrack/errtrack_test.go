package errtrack

import (
	"log"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/getsentry/sentry-go"
)

func TestMiddleware(t *testing.T) {
	tr := &sentry.MockTransport{}
	if err := sentry.Init(sentry.ClientOptions{Dsn: "https://k@o1.ingest.sentry.io/1", Transport: tr, BeforeSend: func(e *sentry.Event, _ *sentry.EventHint) *sentry.Event { scrubRequest(e.Request); return e }}); err != nil {
		t.Fatal(err)
	}
	enabled, service = true, "test"
	log.SetOutput(&logSink{logger: sentry.NewLogger(t.Context())})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /get-movie/{id}", func(w http.ResponseWriter, r *http.Request) {
		log.Printf("db query failed: boom")
		http.Error(w, "db down", 500)
	})
	mux.HandleFunc("GET /panic", func(w http.ResponseWriter, r *http.Request) { panic("kaboom") })
	h := Middleware(mux)
	req := httptest.NewRequest("GET", "/get-movie/123", nil)
	req.Header.Set("X-Internal-Api-Key", "s3cret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/get-movie/124", nil)) // rate-limited
	prec := httptest.NewRecorder()
	h.ServeHTTP(prec, httptest.NewRequest("GET", "/panic", nil))
	sentry.Flush(time.Second)
	if prec.Code != 500 {
		t.Fatalf("panic code %d", prec.Code)
	}
	var evs []*sentry.Event
	for _, e := range tr.Events() {
		if e.Type == "" {
			evs = append(evs, e)
		}
	}
	for _, e := range evs {
		t.Logf("type=%q msg=%q", e.Type, e.Message)
	}
	if len(evs) != 2 {
		t.Fatalf("events %d", len(evs))
	}
	e := evs[0]
	t.Logf("msg=%q fp=%v crumbs=%d hdr=%v ctx=%v", e.Message, e.Fingerprint, len(e.Breadcrumbs), e.Request.Headers["X-Internal-Api-Key"], e.Contexts["response"])
	if e.Message != "HTTP 500 GET /get-movie/{id}" || e.Request.Headers["X-Internal-Api-Key"] != "[Filtered]" || len(e.Breadcrumbs) == 0 {
		t.Fatal("bad event")
	}
	t.Logf("panic: level=%s exc=%v", evs[1].Level, evs[1].Exception[len(evs[1].Exception)-1].Value)
}
