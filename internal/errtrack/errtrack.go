// Package errtrack reports this service's failures to Sentry: panics and 5xx
// responses become Sentry issues (with the request, the route and the log
// lines leading up to them), every log line goes to Sentry Logs, and a slice
// of requests is traced (performance). Without SENTRY_DSN it does nothing —
// local runs and tests stay offline.
//
// The same file lives in every Go service (internal/errtrack); keep the
// copies in sync.
package errtrack

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/getsentry/sentry-go"
	sentryhttpclient "github.com/getsentry/sentry-go/httpclient"
)

// defaultDSN is the auroraflix-backend project's (not a secret: it can only send events).
const defaultDSN = "https://2c5912a2c86d06b09d9fd937c79d1634@o4512533280129024.ingest.de.sentry.io/4512533289238608"

var (
	enabled bool
	service string
)

// Init starts the Sentry client for this service and tees the standard
// logger into Sentry Logs. Call it first thing in main and defer the
// returned flush, so events queued right before a shutdown still go out.
//
//	SENTRY_DSN                — the project's DSN; "off" = disabled. Unset: the
//	                            auroraflix-backend DSN on Render (RENDER is set
//	                            there), nothing locally or in tests
//	SENTRY_ENVIRONMENT        — default "production"
//	SENTRY_TRACES_SAMPLE_RATE — share of requests traced, default 0.1
//	RENDER_GIT_COMMIT         — Render sets it; becomes the release
func Init(name string) (flush func()) {
	service = name
	dsn := strings.TrimSpace(os.Getenv("SENTRY_DSN"))
	if dsn == "" && os.Getenv("RENDER") != "" {
		dsn = defaultDSN
	}
	if dsn == "" || dsn == "off" {
		return func() {}
	}
	environment := os.Getenv("SENTRY_ENVIRONMENT")
	if environment == "" {
		environment = "production"
	}
	release := os.Getenv("SENTRY_RELEASE")
	if release == "" {
		if commit := os.Getenv("RENDER_GIT_COMMIT"); commit != "" {
			release = name + "@" + commit
		}
	}
	rate := 0.1
	if v, err := strconv.ParseFloat(os.Getenv("SENTRY_TRACES_SAMPLE_RATE"), 64); err == nil && v >= 0 && v <= 1 {
		rate = v
	}

	err := sentry.Init(sentry.ClientOptions{
		Dsn:              dsn,
		Environment:      environment,
		Release:          release,
		ServerName:       name,
		AttachStacktrace: true,
		EnableTracing:    true,
		TracesSampler: func(ctx sentry.SamplingContext) float64 {
			// Health pings (the gateway's 2-minute fleet ping, Render's own
			// check) would drown the real traffic.
			if ctx.Span != nil && isHealthPath(ctx.Span.Name) {
				return 0
			}
			return rate
		},
		Tags: map[string]string{"service": name},
		// The Clerk session cookie and the gateway's shared secret never
		// leave the box.
		BeforeSend: func(event *sentry.Event, _ *sentry.EventHint) *sentry.Event {
			scrubRequest(event.Request)
			return event
		},
		BeforeSendTransaction: func(event *sentry.Event, _ *sentry.EventHint) *sentry.Event {
			scrubRequest(event.Request)
			return event
		},
	})
	if err != nil {
		log.Printf("errtrack: sentry did not start: %v", err)
		return func() {}
	}
	enabled = true

	// Every log line still goes to stderr (Render's log tab) and also to
	// Sentry Logs + the breadcrumb ring that 5xx/panic events carry.
	log.SetOutput(io.MultiWriter(os.Stderr, &logSink{logger: sentry.NewLogger(context.Background())}))
	log.Printf("errtrack: reporting to Sentry (env=%s, release=%s, traces=%.2f)", environment, release, rate)

	return func() { sentry.Flush(3 * time.Second) }
}

// Enabled reports whether events are actually sent.
func Enabled() bool { return enabled }

// CaptureError reports a failure that didn't surface as a 5xx — a background
// job, a sync, a scheduled refresh. what names the job ("trending refresh").
// Each what+error kind is sent at most once every 10 minutes.
func CaptureError(ctx context.Context, what string, err error) {
	if !enabled || err == nil {
		return
	}
	key := "job|" + what + "|" + normalizeMessage(err.Error())
	if !allow(key, 10*time.Minute) {
		return
	}
	hub := sentry.GetHubFromContext(ctx)
	if hub == nil {
		hub = sentry.CurrentHub()
	}
	hub.WithScope(func(scope *sentry.Scope) {
		scope.SetTag("job", what)
		scope.SetFingerprint([]string{service, "job", what, normalizeMessage(err.Error())})
		addRecentLogs(scope)
		hub.CaptureException(fmt.Errorf("%s: %w", what, err))
	})
}

// Go runs fn in a goroutine that reports (instead of crashing the whole
// service on) a panic. what names the work.
func Go(what string, fn func()) {
	go func() {
		defer Recover(what)
		fn()
	}()
}

// Recover is the deferred half of Go for goroutines started elsewhere:
// `defer errtrack.Recover("enrich")`. It swallows the panic after reporting it.
func Recover(what string) {
	rec := recover()
	if rec == nil {
		return
	}
	log.Printf("panic in %s: %v", what, rec)
	ReportPanic(what, rec)
}

// ReportPanic sends a value already recover()ed by the caller — call it
// inside an existing deferred recover block, where the stack still shows
// where it blew up.
func ReportPanic(what string, rec any) {
	if !enabled || rec == nil {
		return
	}
	hub := sentry.CurrentHub().Clone()
	hub.WithScope(func(scope *sentry.Scope) {
		scope.SetTag("job", what)
		scope.SetLevel(sentry.LevelFatal)
		addRecentLogs(scope)
		hub.CaptureException(panicError(rec))
	})
}

// Transport wraps an outgoing http.RoundTripper so calls to the other
// services become child spans and carry the trace on (sentry-trace/baggage),
// linking the site → gateway → service hops into one trace. nil = default.
func Transport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	if !enabled {
		return base
	}
	return sentryhttpclient.NewSentryRoundTripper(base, sentryhttpclient.WithTracePropagationTargets([]string{
		".onrender.com", "localhost", "127.0.0.1", ".auroraflix.cloud",
	}))
}

// Middleware goes outermost on the server's handler. Per request it:
//   - continues the caller's trace (or starts one) as a transaction named
//     after the route;
//   - turns a panic into a 500 + a fatal Sentry issue instead of a dropped
//     connection;
//   - reports any 5xx as an issue grouped by method + route + status, with
//     the log lines that preceded it — at most once a minute per group.
func Middleware(next http.Handler) http.Handler {
	if !enabled {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hub := sentry.CurrentHub().Clone()
		hub.Scope().SetRequest(r)
		ctx := sentry.SetHubOnContext(r.Context(), hub)

		route := r.Method + " " + normalizePath(r.URL.Path)
		tx := sentry.StartTransaction(ctx, route,
			sentry.WithOpName("http.server"),
			sentry.ContinueFromRequest(r),
			sentry.WithTransactionSource(sentry.SourceRoute),
		)
		defer tx.Finish()
		r = r.WithContext(tx.Context())

		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			if p := recover(); p != nil {
				if p == http.ErrAbortHandler {
					panic(p)
				}
				log.Printf("panic while handling %s %s: %v", r.Method, r.URL.Path, p)
				tx.Status = sentry.SpanStatusInternalError
				hub.WithScope(func(scope *sentry.Scope) {
					scope.SetLevel(sentry.LevelFatal)
					scope.SetTag("route", route)
					addRecentLogs(scope)
					hub.CaptureException(panicError(p))
				})
				if !rec.wrote {
					rec.Header().Set("Content-Type", "application/json")
					rec.WriteHeader(http.StatusInternalServerError)
					_, _ = rec.Write([]byte(`{"error":"internal server error"}`))
				}
			}
		}()

		next.ServeHTTP(rec, r)

		tx.Status = sentry.HTTPtoSpanStatus(rec.status)
		tx.SetData("http.response.status_code", rec.status)
		if r.Pattern != "" {
			route = r.Pattern
			tx.Name = route
		}
		// A 5xx written after the caller hung up (tab closed, SSR aborted,
		// upstream gave up) is "context canceled" noise, not a server fault:
		// the upstream service reports its own failure if it had one.
		if rec.status >= 500 && r.Context().Err() != context.Canceled {
			report5xx(hub, r, route, rec)
		}
	})
}

func report5xx(hub *sentry.Hub, r *http.Request, route string, rec *statusRecorder) {
	if isHealthPath(r.URL.Path) && !allow("health|"+route, 30*time.Minute) {
		return
	}
	key := fmt.Sprintf("%s|%d", route, rec.status)
	if !allow(key, time.Minute) {
		return
	}
	hub.WithScope(func(scope *sentry.Scope) {
		scope.SetTag("route", route)
		scope.SetTag("http.status_code", strconv.Itoa(rec.status))
		scope.SetFingerprint([]string{service, route, strconv.Itoa(rec.status)})
		scope.SetLevel(sentry.LevelError)
		if body := strings.TrimSpace(rec.body.String()); body != "" {
			scope.SetContext("response", sentry.Context{"body": body})
		}
		addRecentLogs(scope)
		hub.CaptureMessage(fmt.Sprintf("HTTP %d %s", rec.status, route))
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
	body   bytes.Buffer // the first 2 KB of a 5xx body — usually the error text
}

func (r *statusRecorder) WriteHeader(status int) {
	if r.wrote {
		return
	}
	r.status = status
	r.wrote = true
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if !r.wrote {
		r.WriteHeader(http.StatusOK)
	}
	if r.status >= 500 && r.body.Len() < 2048 {
		r.body.Write(b[:min(len(b), 2048-r.body.Len())])
	}
	return r.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach Flush/Hijack on the real writer.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// --- log lines → Sentry Logs + a breadcrumb ring ---

type logSink struct {
	logger sentry.Logger
}

type logLine struct {
	at   time.Time
	text string
}

var (
	ringMu sync.Mutex
	ring   [40]logLine
	ringAt int
)

func (s *logSink) Write(p []byte) (int, error) {
	text := strings.TrimSpace(stripLogPrefix(string(p)))
	if text == "" {
		return len(p), nil
	}
	ringMu.Lock()
	ring[ringAt%len(ring)] = logLine{at: time.Now(), text: text}
	ringAt++
	ringMu.Unlock()

	switch levelOf(text) {
	case sentry.LevelError:
		s.logger.Error().Emit(text)
	case sentry.LevelWarning:
		s.logger.Warn().Emit(text)
	default:
		s.logger.Info().Emit(text)
	}
	return len(p), nil
}

// addRecentLogs attaches the last two minutes of log lines as breadcrumbs.
func addRecentLogs(scope *sentry.Scope) {
	cutoff := time.Now().Add(-2 * time.Minute)
	ringMu.Lock()
	lines := make([]logLine, 0, len(ring))
	for i := 0; i < len(ring); i++ {
		l := ring[(ringAt+i)%len(ring)]
		if l.text != "" && l.at.After(cutoff) {
			lines = append(lines, l)
		}
	}
	ringMu.Unlock()
	for _, l := range lines {
		scope.AddBreadcrumb(&sentry.Breadcrumb{
			Category:  "log",
			Message:   l.text,
			Level:     levelOf(l.text),
			Timestamp: l.at,
		}, len(ring))
	}
}

var logPrefix = regexp.MustCompile(`^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}(\.\d+)? `)

func stripLogPrefix(s string) string { return logPrefix.ReplaceAllString(s, "") }

var (
	errorWords = regexp.MustCompile(`(?i)\b(error|failed|failure|panic|fatal|could not|cannot|unable)\b`)
	warnWords  = regexp.MustCompile(`(?i)\b(warn|warning|retry|retrying|timeout|timed out|skipp?ed)\b`)
	status5xx  = regexp.MustCompile(`^<-- .* 5\d\d \(`)
)

func levelOf(text string) sentry.Level {
	switch {
	case status5xx.MatchString(text), errorWords.MatchString(text):
		return sentry.LevelError
	case warnWords.MatchString(text):
		return sentry.LevelWarning
	default:
		return sentry.LevelInfo
	}
}

// --- helpers ---

// panicError makes a recovered value an error, so Sentry titles the issue
// "panic: <value>" and keeps the stack of the panicking goroutine.
func panicError(p any) error {
	if err, ok := p.(error); ok {
		return fmt.Errorf("panic: %w", err)
	}
	return fmt.Errorf("panic: %v", p)
}

var (
	limitMu sync.Mutex
	lastAt  = map[string]time.Time{}
)

// allow is a per-key rate limit so one hot failure doesn't eat the month's
// Sentry quota.
func allow(key string, every time.Duration) bool {
	limitMu.Lock()
	defer limitMu.Unlock()
	now := time.Now()
	if t, ok := lastAt[key]; ok && now.Sub(t) < every {
		return false
	}
	if len(lastAt) > 5000 {
		lastAt = map[string]time.Time{}
	}
	lastAt[key] = now
	return true
}

func isHealthPath(p string) bool {
	return strings.HasSuffix(p, "/health") || strings.HasSuffix(p, "/actuator/health") ||
		strings.HasSuffix(p, "/health/db") || strings.HasSuffix(p, "/ready")
}

// normalizePath turns /get-movie/1368166 or /movies/The%20Housemaid-1368166
// into /get-movie/{id}, so one failing endpoint is one Sentry issue.
func normalizePath(p string) string {
	parts := strings.Split(p, "/")
	for i, part := range parts {
		if part == "" {
			continue
		}
		if len(part) > 32 || strings.ContainsAny(part, "0123456789%") {
			parts[i] = "{id}"
		}
	}
	return strings.Join(parts, "/")
}

var volatile = regexp.MustCompile(`\d+|"[^"]*"|'[^']*'|0x[0-9a-f]+`)

func normalizeMessage(s string) string {
	s = volatile.ReplaceAllString(s, "#")
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

var secretHeader = regexp.MustCompile(`(?i)secret|token|key|signature|authorization|cookie|svix`)

func scrubRequest(req *sentry.Request) {
	if req == nil {
		return
	}
	for k := range req.Headers {
		if secretHeader.MatchString(k) {
			req.Headers[k] = "[Filtered]"
		}
	}
	req.Cookies = ""
	req.Data = ""
}
