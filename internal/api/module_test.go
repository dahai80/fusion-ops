package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dahai80/fusion-ops/internal/testutil"
)

// Issue #39: the gateway shell proxy rewrites /shell/fusion-ops/ to the
// upstream root — "/" must serve the module document, not 404.
func TestModuleDocumentServedAtRoot(t *testing.T) {
	pool := testutil.Fresh(t)
	srv := NewServer(pool)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q, want text/html", ct)
	}
	if !strings.Contains(rec.Body.String(), "<title>Fusion Ops") {
		t.Error("module document missing title")
	}
}

func TestModuleDocumentUnknownPathStill404(t *testing.T) {
	pool := testutil.Fresh(t)
	srv := NewServer(pool)
	req := httptest.NewRequest(http.MethodGet, "/no-such-page", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /no-such-page status = %d, want 404", rec.Code)
	}
}
