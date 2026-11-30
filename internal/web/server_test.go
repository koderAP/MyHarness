package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/myharness/harness/internal/events"
	"github.com/myharness/harness/internal/store"
)

func TestWebDashboardEndpoints(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "harness.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ev, _ := events.NewEvent("run-web-1", events.KindRunStarted, "", "", events.RunStartedPayload{
		TaskID: "t1", Backend: "native", Model: "local/myharness-sys1", Workdir: "/tmp", Prompt: "hello",
	})
	_, _ = st.AppendEvent(ctx, ev, nil)

	h := (&Server{Store: st}).Handler()

	// 1. HTML dashboard
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "MyHarness") {
		t.Fatalf("GET / = %d", rec.Code)
	}

	// 2. /api/runs
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/runs", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "run-web-1") {
		t.Fatalf("GET /api/runs = %d body=%s", rec.Code, rec.Body.String())
	}

	// 3. /api/runs/run-web-1/events
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/runs/run-web-1/events", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "run.started") {
		t.Fatalf("GET /api/runs/run-web-1/events = %d body=%s", rec.Code, rec.Body.String())
	}
}
