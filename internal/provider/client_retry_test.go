package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

const raceConflict = `{"statusCode":409,"message":"Failed to update pipeline acme: east: the object has been modified since it was read; nothing was written","code":"CONFLICT"}`

// conflictServer answers the first `conflicts` requests with status/body,
// then 200.
func conflictServer(t *testing.T, conflicts int32, status int, body string) (*httptest.Server, *int32) {
	t.Helper()
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&n, 1) <= conflicts {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
		_, _ = w.Write([]byte(`{"dryRun":false,"action":"updated"}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func fastBackoff(t *testing.T) {
	t.Helper()
	old := conflictBackoff
	conflictBackoff = 10 * time.Millisecond
	t.Cleanup(func() { conflictBackoff = old })
}

func TestRetriesTransientConflict(t *testing.T) {
	fastBackoff(t)
	for _, method := range []string{"POST", "PUT", "DELETE"} {
		srv, n := conflictServer(t, 2, http.StatusConflict, raceConflict)
		if err := NewClient(srv.URL, "sb_pat_x").do(method, "/api/pipelines/acme/apply?dryRun=false", map[string]any{}, nil); err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		if *n != 3 {
			t.Fatalf("%s: %d requests, want 3", method, *n)
		}
	}
}

func TestConflictRetryGivesUp(t *testing.T) {
	fastBackoff(t)
	srv, n := conflictServer(t, 100, http.StatusConflict, raceConflict)
	err := NewClient(srv.URL, "sb_pat_x").do("POST", "/api/pipelines/acme/apply", map[string]any{}, nil)
	if ae, ok := err.(*apiError); !ok || ae.Status != 409 {
		t.Fatalf("err = %v, want the 409", err)
	}
	if *n != int32(conflictAttempts) {
		t.Fatalf("%d requests, want %d", *n, conflictAttempts)
	}
}

// Conflicts that are answers, and reads, are not retried.
func TestNoRetryForOther409sAndGets(t *testing.T) {
	fastBackoff(t)
	for _, c := range []struct{ method, body string }{
		{"POST", deleteConflict},
		{"POST", `{"statusCode":409,"code":"ADDON_REMOVAL_REQUIRES_CONFIRM","message":"confirm"}`},
		{"DELETE", `{"statusCode":409,"message":"Add-on db is still used by app web"}`},
		{"GET", raceConflict},
	} {
		srv, n := conflictServer(t, 100, http.StatusConflict, c.body)
		if err := NewClient(srv.URL, "sb_pat_x").do(c.method, "/x", nil, nil); err == nil {
			t.Fatalf("%s %s: expected an error", c.method, c.body)
		}
		if *n != 1 {
			t.Fatalf("%s %s: %d requests, want 1", c.method, c.body, *n)
		}
	}
}

func TestConflictRetryStopsOnCancel(t *testing.T) {
	old := conflictBackoff
	conflictBackoff = time.Hour
	t.Cleanup(func() { conflictBackoff = old })
	srv, n := conflictServer(t, 100, http.StatusConflict, raceConflict)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := NewClient(srv.URL, "sb_pat_x").doCtx(ctx, "POST", "/x", map[string]any{}, nil)
	if err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("err = %v after %s, want the 409 promptly", err, time.Since(start))
	}
	if *n != 1 {
		t.Fatalf("%d requests, want 1", *n)
	}
}

// Through the resource: an apply that races another write succeeds.
func TestPipelineUpdateRetriesConflict(t *testing.T) {
	fastBackoff(t)
	srv, n := conflictServer(t, 1, http.StatusConflict, raceConflict)
	if diags := runUpdate(t, srv.URL, false); diags.HasError() {
		t.Fatalf("unexpected diagnostics: %v", diags)
	}
	if *n != 2 {
		t.Fatalf("%d requests, want 2", *n)
	}
}
