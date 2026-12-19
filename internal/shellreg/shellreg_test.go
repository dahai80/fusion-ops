package shellreg

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeGateway: /heartbeat returns the configured status (200 once the
// rotated key is presented, mimicking the gateway grace-window behavior);
// /manifests issues a key on registration; /key/rotate issues a fresh key.
func fakeGateway(t *testing.T, hbStatus int, issuedKey *string, lastAuth *string, registered *int) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/shell/manifests/"+moduleID+"/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		*lastAuth = r.Header.Get("Authorization")
		if *lastAuth == "Bearer "+*issuedKey {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(hbStatus)
	})
	mux.HandleFunc("POST /api/v1/shell/manifests", func(w http.ResponseWriter, r *http.Request) {
		*registered++
		*lastAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"code":"ok","raw_key":"` + *issuedKey + `","key_id":"fm-1"}`))
	})
	return httptest.NewServer(mux)
}

func withRotateRoute(t *testing.T, srv *httptest.Server, issuedKey *string, rotated *int, lastAuth *string) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/shell/manifests/"+moduleID+"/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		*lastAuth = r.Header.Get("Authorization")
		if *lastAuth == "Bearer "+*issuedKey {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusForbidden)
	})
	mux.HandleFunc("POST /api/v1/shell/manifests/"+moduleID+"/key/rotate", func(w http.ResponseWriter, r *http.Request) {
		*rotated++
		*lastAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"code":"ok","raw_key":"` + *issuedKey + `","key_id":"fm-2"}`))
	})
	srv.Config.Handler = mux
}

func tmpKeyFile(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "web_module_key")
}

func TestTickRegistersAndPersistsIssuedKey(t *testing.T) {
	keyFile := tmpKeyFile(t)
	issued := "fm-issued-abc123"
	var lastAuth string
	registered := 0
	srv := fakeGateway(t, http.StatusNotFound, &issued, &lastAuth, &registered)
	defer srv.Close()

	cfg := Config{GatewayURL: srv.URL, AdminKey: "admin-key", Upstream: "http://127.0.0.1:11400", KeyFile: keyFile}
	tick(context.Background(), cfg, srv.Client())

	if registered != 1 {
		t.Fatalf("registered = %d, want 1", registered)
	}
	if !strings.HasPrefix(lastAuth, "Bearer admin-key") {
		t.Errorf("register auth = %q", lastAuth)
	}
	got, err := os.ReadFile(keyFile)
	if err != nil || strings.TrimSpace(string(got)) != issued {
		t.Errorf("key file = %q err=%v, want %q", got, err, issued)
	}
	// Second tick: key now persisted, heartbeat must use it and succeed.
	hbStatus := http.StatusOK
	srv2 := fakeGateway(t, hbStatus, &issued, &lastAuth, &registered)
	defer srv2.Close()
	cfg.GatewayURL = srv2.URL
	tick(context.Background(), cfg, srv2.Client())
	if lastAuth != "Bearer "+issued {
		t.Errorf("heartbeat auth = %q, want issued key", lastAuth)
	}
}

func TestTickReregistersOnForbiddenHeartbeat(t *testing.T) {
	keyFile := tmpKeyFile(t)
	if err := writeKeyFile(keyFile, "fm-stale"); err != nil {
		t.Fatalf("seed key: %v", err)
	}
	issued := "fm-rotated"
	var lastAuth string
	registered := 0
	srv := fakeGateway(t, http.StatusForbidden, &issued, &lastAuth, &registered)
	defer srv.Close()

	cfg := Config{GatewayURL: srv.URL, AdminKey: "admin-key", Upstream: "http://127.0.0.1:11400", KeyFile: keyFile}
	tick(context.Background(), cfg, srv.Client())

	if registered != 1 {
		t.Fatalf("registered = %d, want 1 (fallback when rotate route missing)", registered)
	}
	got, _ := os.ReadFile(keyFile)
	if strings.TrimSpace(string(got)) != issued {
		t.Errorf("key not rotated: %q", got)
	}
}

// Issue #39: a stale fm- key previously looped 403 -> admin re-register ->
// rotation suppressed (gateway #468) forever. With the rotate endpoint the
// tick must rotate the key and confirm with a fresh heartbeat, without
// touching the registration route at all.
func TestTickRotatesStaleKeyViaAdminEndpoint(t *testing.T) {
	keyFile := tmpKeyFile(t)
	if err := writeKeyFile(keyFile, "fm-stale"); err != nil {
		t.Fatalf("seed key: %v", err)
	}
	issued := "fm-fresh"
	var lastAuth string
	registered := 0
	srv := fakeGateway(t, http.StatusForbidden, &issued, &lastAuth, &registered)
	defer srv.Close()
	rotated := 0
	withRotateRoute(t, srv, &issued, &rotated, &lastAuth)

	cfg := Config{GatewayURL: srv.URL, AdminKey: "admin-key", Upstream: "http://127.0.0.1:11400", KeyFile: keyFile}
	tick(context.Background(), cfg, srv.Client())

	if rotated != 1 {
		t.Fatalf("rotated = %d, want 1", rotated)
	}
	if registered != 0 {
		t.Errorf("registered = %d, want 0 (rotate handles healing)", registered)
	}
	got, _ := os.ReadFile(keyFile)
	if strings.TrimSpace(string(got)) != issued {
		t.Errorf("key file = %q, want rotated key", got)
	}
	if lastAuth != "Bearer "+issued {
		t.Errorf("confirmation heartbeat auth = %q, want rotated key", lastAuth)
	}
}

func TestExtractKeyNestedData(t *testing.T) {
	if got := extractKey([]byte(`{"code":"ok","data":{"raw_key":"fm-nested"}}`)); got != "fm-nested" {
		t.Errorf("extractKey = %q", got)
	}
	if got := extractKey([]byte(`{"code":"ok"}`)); got != "" {
		t.Errorf("extractKey no-key = %q", got)
	}
}

func TestEnabledRequiresAdminKeyAndKeyFile(t *testing.T) {
	if (Config{GatewayURL: "http://x", KeyFile: "/tmp/k"}).Enabled() {
		t.Error("enabled without admin key")
	}
	if (Config{GatewayURL: "http://x", AdminKey: "a"}).Enabled() {
		t.Error("enabled without key file")
	}
	if !(Config{GatewayURL: "http://x", AdminKey: "a", KeyFile: "/tmp/k"}).Enabled() {
		t.Error("not enabled with both set")
	}
}

func TestLoopStopsOnContextCancel(t *testing.T) {
	keyFile := tmpKeyFile(t)
	issued := "fm-x"
	var lastAuth string
	registered := 0
	srv := fakeGateway(t, http.StatusOK, &issued, &lastAuth, &registered)
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		Loop(ctx, Config{GatewayURL: srv.URL, AdminKey: "admin-key", KeyFile: keyFile})
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("loop did not stop on cancel")
	}
}
