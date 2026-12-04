package sentrylib

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/getsentry/sentry-go"
	sentrygin "github.com/getsentry/sentry-go/gin"
	"github.com/gin-gonic/gin"
)

func TestTracesSampler(t *testing.T) {
	sample := tracesSampler(0.25)
	for _, tc := range []struct {
		name   string
		parent sentry.Sampled
		want   float64
	}{
		{"POST /standby", sentry.SampledUndefined, 0},
		{"POST /resume", sentry.SampledTrue, 0}, // even when the caller's trace is sampled
		{"POST /archive/resume", sentry.SampledUndefined, 0.25},
		{"GET /process/:identifier", sentry.SampledUndefined, 0.25},
		{"GET /process/:identifier", sentry.SampledTrue, 1},
		{"GET /process/:identifier", sentry.SampledFalse, 0},
	} {
		span := sentry.StartTransaction(context.Background(), tc.name)
		got := sample(sentry.SamplingContext{Span: span, ParentSampled: tc.parent})
		if got != tc.want {
			t.Errorf("%s (parent %v): rate %v, want %v", tc.name, tc.parent, got, tc.want)
		}
	}
}

// recorder is a Sentry transport that keeps the events it is given.
type recorder struct{ events []*sentry.Event }

func (r *recorder) Configure(sentry.ClientOptions)        {}
func (r *recorder) SendEvent(e *sentry.Event)             { r.events = append(r.events, e) }
func (r *recorder) Flush(time.Duration) bool              { return true }
func (r *recorder) FlushWithContext(context.Context) bool { return true }
func (r *recorder) Close()                                {}

// Through the real gin middleware: the transaction names it builds are the
// ones untracedRoutes matches.
func TestTracesSampler_GinRoutes(t *testing.T) {
	rec := &recorder{}
	if err := sentry.Init(sentry.ClientOptions{
		Dsn: "https://public@example.invalid/1", EnableTracing: true,
		TracesSampler: tracesSampler(1), Transport: rec,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sentry.Init(sentry.ClientOptions{}) })
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(sentrygin.New(sentrygin.Options{}))
	ok := func(c *gin.Context) { c.Status(http.StatusAccepted) }
	r.POST("/standby", ok)
	r.POST("/resume", ok)
	r.GET("/health", ok)
	for _, req := range []string{"POST /standby", "POST /resume", "GET /health"} {
		m, p, _ := strings.Cut(req, " ")
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(m, p, nil))
	}
	var sent []string
	for _, e := range rec.events {
		sent = append(sent, e.Transaction)
	}
	if len(sent) != 1 || sent[0] != "GET /health" {
		t.Fatalf("transactions sent = %v, want only GET /health", sent)
	}
}
