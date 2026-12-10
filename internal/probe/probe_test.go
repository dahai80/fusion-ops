package probe_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/dahai80/fusion-ops/internal/probe"
)

func TestDebounceTransientFailureNoAlert(t *testing.T) {
	state := map[string]*probe.Verdict{}
	r1 := probe.Result{Name: "site:/", OK: false}
	r2 := probe.Result{Name: "site:/", OK: true}
	alerts, recoveries := probe.ApplyRound(state, []probe.Result{r1})
	if len(alerts) != 0 || len(recoveries) != 0 {
		t.Fatalf("single transient failure must not alert: %v %v", alerts, recoveries)
	}
	alerts, recoveries = probe.ApplyRound(state, []probe.Result{r2})
	if len(alerts) != 0 || len(recoveries) != 0 {
		t.Fatalf("recovery before alert must stay silent: %v %v", alerts, recoveries)
	}
}

func TestDebounceTwoConsecutiveFailsAlertOnce(t *testing.T) {
	state := map[string]*probe.Verdict{}
	r1 := probe.Result{Name: "site:/", OK: false}
	r2 := probe.Result{Name: "site:/", OK: false}
	r3 := probe.Result{Name: "site:/", OK: false}

	alerts, _ := probe.ApplyRound(state, []probe.Result{r1})
	if len(alerts) != 0 {
		t.Fatal("first failure must not alert")
	}
	alerts, _ = probe.ApplyRound(state, []probe.Result{r2})
	if len(alerts) != 1 {
		t.Fatal("second consecutive failure must alert")
	}
	alerts, _ = probe.ApplyRound(state, []probe.Result{r3})
	if len(alerts) != 0 {
		t.Fatal("already-alerted episode must not re-alert")
	}
}

func TestDebounceRecoveryAfterFailEpisode(t *testing.T) {
	state := map[string]*probe.Verdict{}
	_, _ = probe.ApplyRound(state, []probe.Result{{Name: "site:/", OK: false}})
	alerts, _ := probe.ApplyRound(state, []probe.Result{{Name: "site:/", OK: false}})
	if len(alerts) != 1 {
		t.Fatal("expected alert")
	}
	_, recoveries := probe.ApplyRound(state, []probe.Result{{Name: "site:/", OK: true}})
	if len(recoveries) != 1 {
		t.Fatal("first success after alerted FAIL must emit recovery notice")
	}
	_, recoveries = probe.ApplyRound(state, []probe.Result{{Name: "site:/", OK: true}})
	if len(recoveries) != 0 {
		t.Fatal("recovery must fire only once")
	}
}

func TestHTTPProbe(t *testing.T) {
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("healthy body"))
	}))
	defer okSrv.Close()
	r := probe.CheckHTTP(context.Background(), http.DefaultClient, okSrv.URL, "site:/")
	if !r.OK {
		t.Fatalf("200 non-empty must pass: %+v", r)
	}

	emptySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer emptySrv.Close()
	r = probe.CheckHTTP(context.Background(), http.DefaultClient, emptySrv.URL, "site:/")
	if r.OK {
		t.Fatal("empty body must fail")
	}

	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(500)
	}))
	defer failSrv.Close()
	r = probe.CheckHTTP(context.Background(), http.DefaultClient, failSrv.URL, "site:/")
	if r.OK {
		t.Fatal("500 must fail")
	}
}

func TestTLSDaysRemaining(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer srv.Close()
	days, err := probe.TLSDaysRemaining(context.Background(), hostPortOf(srv.URL), true)
	if err != nil {
		t.Fatalf("tls probe: %v", err)
	}
	if days <= 0 {
		t.Fatalf("test cert should have positive remaining days: %d", days)
	}
}

func TestDNSProbeMatchesExpected(t *testing.T) {
	cfg := probe.Config{
		ExpectedIP: "10.1.2.3",
		Resolver: func(ctx context.Context, host string) ([]string, error) {
			return []string{"10.1.2.3", "10.0.0.9"}, nil
		},
	}
	r := probe.CheckDNS(context.Background(), cfg, "fusion-mlx.cn")
	if !r.OK {
		t.Fatalf("expected IP in answer set must pass: %+v", r)
	}

	cfg.ExpectedIP = "99.9.9.9"
	r = probe.CheckDNS(context.Background(), cfg, "fusion-mlx.cn")
	if r.OK {
		t.Fatalf("wrong IP must fail: %+v", r)
	}

	cfg.ExpectedIP = ""
	r = probe.CheckDNS(context.Background(), cfg, "fusion-mlx.cn")
	if !r.OK {
		t.Fatal("unconfigured expectation must skip (pass)")
	}
}

func TestRoundProberDownNotCounted(t *testing.T) {
	// Control lookup fails -> verdicts skipped regardless of probe outcomes.
	cfg := probe.Config{
		SiteBase:    "https://example.invalid",
		Paths:       []string{"/"},
		ExpectedIP:  "10.0.0.1",
		ControlHost: "control.invalid",
		Resolver: func(ctx context.Context, host string) ([]string, error) {
			return nil, context.DeadlineExceeded
		},
	}
	state := map[string]*probe.Verdict{}
	client := &http.Client{Timeout: time.Second}
	results, counted := probe.RunRound(cfg, client)
	if len(results) == 0 {
		t.Fatal("results still recorded")
	}
	if counted {
		t.Fatal("prober-down round must not be counted")
	}
	if len(state) != 0 {
		t.Fatalf("verdicts must not advance on prober-down round: %v", state)
	}
}

func TestDeliverAlertIngestShape(t *testing.T) {
	type recv struct {
		Source   string         `json:"source"`
		Kind     string         `json:"kind"`
		Severity string         `json:"severity"`
		Detail   string         `json:"detail"`
		DedupKey string         `json:"dedup_key"`
		Probe    string         `json:"probe"`
		Results  []probe.Result `json:"results"`
	}
	var got recv
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &got)
		close(done)
	}))
	defer srv.Close()

	cfg := probe.Config{AlertWebhook: srv.URL}
	probe.DeliverAlert(cfg, "fail", "site:/", []probe.Result{{Name: "site:/", OK: false, Detail: "status 500"}})
	<-done
	if got.Source != "fusion-ops" || got.Kind != "fail" || got.Severity != "error" {
		t.Fatalf("ingest contract violated: %+v", got)
	}
	if got.DedupKey != "site:/" || got.Probe != "site:/" {
		t.Fatalf("dedup/probe mismatch: %+v", got)
	}
	if len(got.Results) != 1 || got.Results[0].Name != "site:/" {
		t.Fatalf("results not carried: %+v", got.Results)
	}

	probe.DeliverAlert(cfg, "recover", "site:/", []probe.Result{{Name: "site:/", OK: true}})
	<-done
	if got.Severity != "info" || got.Kind != "recover" {
		t.Fatalf("recovery severity/kind wrong: %+v", got)
	}
	if got.DedupKey != "site:/:recover" {
		t.Fatalf("recovery dedup_key must carry direction: %+v", got)
	}
}

func TestDeliverAlertPushTarget(t *testing.T) {
	var pushBody, pushTitle, pushPriority string
	done := make(chan struct{}, 4) // buffered + non-blocking: handler fires once per DeliverAlert call
	pushSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		pushBody = string(b)
		pushTitle = r.Header.Get("X-Title")
		pushPriority = r.Header.Get("X-Priority")
		select {
		case done <- struct{}{}:
		default:
		}
	}))
	defer pushSrv.Close()

	cfg := probe.Config{AlertPushURL: pushSrv.URL}
	probe.DeliverAlert(cfg, "fail", "site:/", []probe.Result{{Name: "site:/", OK: false, Detail: "status 500"}})
	<-done
	if pushTitle != "fusion-ops fail: site:/" {
		t.Fatalf("push title wrong: %q", pushTitle)
	}
	if pushPriority != "high" {
		t.Fatalf("fail push priority wrong: %q", pushPriority)
	}
	if !strings.Contains(pushBody, "failed 2 consecutive rounds") {
		t.Fatalf("push body must be the human detail: %q", pushBody)
	}

	probe.DeliverAlert(cfg, "recover", "site:/", []probe.Result{{Name: "site:/", OK: true}})
	<-done
	if pushPriority != "default" {
		t.Fatalf("recover push priority wrong: %q", pushPriority)
	}
	if !strings.Contains(pushBody, "recovered") {
		t.Fatalf("recovery push body wrong: %q", pushBody)
	}
}

func TestDeliverAlertPushAuthHeader(t *testing.T) {
	var gotAuth string
	done := make(chan struct{}, 4)
	pushSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		select {
		case done <- struct{}{}:
		default:
		}
	}))
	defer pushSrv.Close()

	// token set: Bearer header must ride the push
	cfg := probe.Config{AlertPushURL: pushSrv.URL, AlertPushToken: "tk_test123"}
	probe.DeliverAlert(cfg, "fail", "site:/", []probe.Result{{Name: "site:/", OK: false, Detail: "x"}})
	<-done
	if gotAuth != "Bearer tk_test123" {
		t.Fatalf("push auth header wrong: %q", gotAuth)
	}

	// token unset: no Authorization header (public ntfy.sh compatibility)
	probe.DeliverAlert(probe.Config{AlertPushURL: pushSrv.URL}, "fail", "site:/", []probe.Result{{Name: "site:/", OK: false, Detail: "x"}})
	<-done
	if gotAuth != "" {
		t.Fatalf("push must not send auth header without token: %q", gotAuth)
	}
}

func hostPortOf(raw string) string {
	return strings.TrimPrefix(strings.TrimPrefix(raw, "https://"), "http://")
}

// Issue #34: probe breadth — TCP connect, ICMP ping, HTTP keyword and
// accepted-status-code hardening.

func TestProbeCheckTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	r := probe.CheckTCP(context.Background(), ln.Addr().String(), "tcp:test")
	if !r.OK || r.Detail != "connected" || r.LatencyMS < 0 {
		t.Errorf("open port = %+v", r)
	}
	// Closed port: kernel-assigned ephemeral range, connection refused.
	r = probe.CheckTCP(context.Background(), "127.0.0.1:1", "tcp:dead")
	if r.OK || r.Detail == "" {
		t.Errorf("closed port = %+v", r)
	}
}

func TestCheckPingLocalhost(t *testing.T) {
	if _, err := exec.LookPath("ping"); err != nil {
		t.Skip("no ping binary")
	}
	r := probe.CheckPing(context.Background(), "127.0.0.1", "ping:test")
	if !r.OK {
		t.Errorf("localhost ping = %+v", r)
	}
	if r.LatencyMS < 0 {
		t.Errorf("latency unset: %+v", r)
	}
}

func TestCheckHTTPSpecKeywordAndCodes(t *testing.T) {
	var hit int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hit++
		switch hit {
		case 1:
			w.Write([]byte("welcome to fusion status page"))
		case 2:
			w.Write([]byte("maintenance in progress"))
		default:
			w.WriteHeader(http.StatusTeapot)
			w.Write([]byte("brewing"))
		}
	}))
	defer srv.Close()
	client := srv.Client()
	ctx := context.Background()

	// Keyword present: pass.
	r := probe.CheckHTTPSpec(ctx, client, probe.HTTPCheck{URL: srv.URL, Name: "kw1", Keyword: "fusion"})
	if !r.OK || r.LatencyMS < 0 {
		t.Errorf("keyword present = %+v", r)
	}
	// Keyword absent: FAIL with detail.
	r = probe.CheckHTTPSpec(ctx, client, probe.HTTPCheck{URL: srv.URL, Name: "kw2", Keyword: "fusion"})
	if r.OK || r.Detail != `keyword "fusion" missing from body` {
		t.Errorf("keyword absent = %+v", r)
	}
	// 418 outside default 2xx: FAIL on status.
	r = probe.CheckHTTPSpec(ctx, client, probe.HTTPCheck{URL: srv.URL, Name: "kw3"})
	if r.OK || r.Detail != "status 418" {
		t.Errorf("default codes = %+v", r)
	}
	// Accepted code list includes 418: body non-empty, no keyword rule -> pass.
	r = probe.CheckHTTPSpec(ctx, client, probe.HTTPCheck{URL: srv.URL, Name: "kw4", AcceptedCodes: []int{418}})
	if !r.OK {
		t.Errorf("accepted list = %+v", r)
	}
}

func TestCheckHTTPSpecInvertKeyword(t *testing.T) {
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		n++
		if n == 1 {
			w.Write([]byte("error: outage"))
		} else {
			w.Write([]byte("all systems normal"))
		}
	}))
	defer srv.Close()
	client := srv.Client()
	ctx := context.Background()
	hc := probe.HTTPCheck{URL: srv.URL, Name: "inv", Keyword: "error", InvertKeyword: true}
	r := probe.CheckHTTPSpec(ctx, client, hc)
	if r.OK || r.Detail != `keyword "error" found in body` {
		t.Errorf("invert hit = %+v", r)
	}
	r = probe.CheckHTTPSpec(ctx, client, hc)
	if !r.OK {
		t.Errorf("invert clean = %+v", r)
	}
}

// Issue #35: login-chain monitoring — site login POST gate plus portal
// identity JWKS fetch; 404/5xx on the login endpoint must FAIL.

func TestLoginChecksHealthyChain(t *testing.T) {
	var gotMethod, gotBody, gotCT string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/login":
			b, _ := io.ReadAll(r.Body)
			gotMethod, gotBody, gotCT = r.Method, string(b), r.Header.Get("Content-Type")
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"detail":"invalid or expired verification code"}`))
		case "/auth/api/identity/.well-known/jwks.json":
			w.Write([]byte(`{"keys":[{"kty":"RSA"}]}`))
		default:
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	defer srv.Close()

	results := probe.LoginChecks(context.Background(), srv.Client(), probe.Config{LoginBase: srv.URL})
	if len(results) != 2 {
		t.Fatalf("expected 2 login checks, got %d", len(results))
	}
	if gotMethod != http.MethodPost || gotCT != "application/json" {
		t.Errorf("login probe must POST JSON: method=%s ct=%s", gotMethod, gotCT)
	}
	if !strings.Contains(gotBody, "fusion-ops-probe") {
		t.Errorf("probe body missing: %q", gotBody)
	}
	for _, r := range results {
		if !r.OK || r.LatencyMS < 0 {
			t.Errorf("%s = %+v", r.Name, r)
		}
	}
}

func TestLoginChecksFailOnRouteMissingAnd5xx(t *testing.T) {
	// 404 on the login endpoint = the stale-build outage shape; must FAIL.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/auth/login" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write([]byte(`{"keys":[]}`))
	}))
	defer srv.Close()
	results := probe.LoginChecks(context.Background(), srv.Client(), probe.Config{LoginBase: srv.URL})
	if results[0].OK || results[0].Detail != "status 404" {
		t.Errorf("route-missing login must FAIL: %+v", results[0])
	}
	if !results[1].OK {
		t.Errorf("jwks still healthy: %+v", results[1])
	}

	srv5xx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/auth/login" {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"detail":"internal error; see server logs with request_id"}`))
			return
		}
		w.Write([]byte(`{"keys":[]}`))
	}))
	defer srv5xx.Close()
	results = probe.LoginChecks(context.Background(), srv5xx.Client(), probe.Config{LoginBase: srv5xx.URL})
	if results[0].OK || results[0].Detail != "status 500" {
		t.Errorf("internal-error login must FAIL: %+v", results[0])
	}
}

func TestLoginChecksDisabledWithoutBase(t *testing.T) {
	got := probe.LoginChecks(context.Background(), http.DefaultClient, probe.Config{})
	if got != nil {
		t.Errorf("empty LoginBase must disable login checks, got %+v", got)
	}
}

func TestCheckHTTPSpecPostMethod(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Write([]byte("created"))
	}))
	defer srv.Close()
	r := probe.CheckHTTPSpec(context.Background(), srv.Client(), probe.HTTPCheck{
		URL: srv.URL, Name: "post", Method: http.MethodPost, Body: `{"a":1}`,
	})
	if !r.OK {
		t.Errorf("POST spec = %+v", r)
	}
}

// Issue #35: push heartbeat watching — fresh/stale/missing/down/unparsable.

func fakePushStore(rows []probe.Result) probe.Store {
	return probe.Store{
		Query: func(_ context.Context, _ string, _ ...any) ([]probe.Result, error) {
			return rows, nil
		},
	}
}

func TestHeartbeatResultsFreshAndStale(t *testing.T) {
	fresh := time.Now().Add(-2 * time.Minute).UTC().Format(time.RFC3339)
	stale := time.Now().Add(-90 * time.Minute).UTC().Format(time.RFC3339)
	st := fakePushStore([]probe.Result{
		{Name: "push:nightly", OK: true, LatencyMS: 120, TS: fresh},
		{Name: "push:broker", OK: true, LatencyMS: 5, TS: stale},
	})
	targets := []probe.PushTarget{{Name: "nightly", Timeout: 30 * time.Minute}, {Name: "broker", Timeout: 30 * time.Minute}}
	results := probe.HeartbeatResults(context.Background(), st, targets)
	if len(results) != 2 {
		t.Fatalf("got %d results", len(results))
	}
	byName := map[string]probe.Result{}
	for _, r := range results {
		byName[r.Name] = r
	}
	if !byName["push:nightly"].OK {
		t.Errorf("fresh heartbeat = %+v", byName["push:nightly"])
	}
	if byName["push:broker"].OK || !strings.Contains(byName["push:broker"].Detail, "stale") {
		t.Errorf("stale heartbeat must FAIL: %+v", byName["push:broker"])
	}
}

func TestHeartbeatResultsMissingDownUnparsable(t *testing.T) {
	st := fakePushStore([]probe.Result{
		{Name: "push:down", OK: false, Detail: "heartbeat down: job crashed"},
		{Name: "push:badts", OK: true, TS: "not-a-time"},
	})
	targets := []probe.PushTarget{
		{Name: "missing", Timeout: time.Hour},
		{Name: "down", Timeout: time.Hour},
		{Name: "badts", Timeout: time.Hour},
	}
	results := probe.HeartbeatResults(context.Background(), st, targets)
	byName := map[string]probe.Result{}
	for _, r := range results {
		byName[r.Name] = r
	}
	if byName["push:missing"].OK || byName["push:missing"].Detail != "no heartbeat received yet" {
		t.Errorf("missing heartbeat = %+v", byName["push:missing"])
	}
	if byName["push:down"].OK || !strings.Contains(byName["push:down"].Detail, "reported down") {
		t.Errorf("down heartbeat = %+v", byName["push:down"])
	}
	if byName["push:badts"].OK || !strings.Contains(byName["push:badts"].Detail, "unparsable") {
		t.Errorf("unparsable heartbeat = %+v", byName["push:badts"])
	}
}

func TestParsePushWatch(t *testing.T) {
	// Malformed entries fail loudly — the caller logs and disables watching
	// (Rule: fail visibly, never silently drop a watched heartbeat).
	if _, err := probe.ParsePushWatch("nightly:30m, backup : 1h, broken"); err == nil {
		t.Fatal("malformed entry must error, not be skipped")
	}
	targets, err := probe.ParsePushWatch("nightly:30m, backup : 1h")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(targets) != 2 {
		t.Fatalf("got %+v", targets)
	}
	if targets[0].Name != "nightly" || targets[0].Timeout != 30*time.Minute {
		t.Errorf("first = %+v", targets[0])
	}
	if targets[1].Name != "backup" || targets[1].Timeout != time.Hour {
		t.Errorf("second = %+v", targets[1])
	}
	if _, err := probe.ParsePushWatch("nightly:notaduration"); err == nil {
		t.Error("bad duration must error")
	}
	if _, err := probe.ParsePushWatch(":30m"); err == nil {
		t.Error("empty name must error")
	}
}

// Issue #35: host resource watching — disk/memory/cpu thresholds against
// the ops_events host_metrics row; missing/stale/unparsable FAIL all three.

func hostStore(payload string) probe.Store {
	return probe.Store{
		QueryStrings: func(_ context.Context, _ string, _ ...any) ([]string, error) {
			if payload == "" {
				return nil, nil
			}
			return []string{payload}, nil
		},
	}
}

func freshHostPayload(cpu, mem, diskUsedPct, diskFreeGB float64) string {
	return fmt.Sprintf(`{"cpu_used_pct":%f,"mem_used_pct":%f,"mem_total_gb":16,"disk_min_free_pct":%f,"disk_min_free_gb":%f,"sampled_at":%q,"disks":[]}`,
		cpu, mem, diskUsedPct, diskFreeGB, time.Now().UTC().Format(time.RFC3339))
}

func TestHostChecksAllHealthy(t *testing.T) {
	st := hostStore(freshHostPayload(30, 60, 40, 50))
	w := probe.HostWatch{DiskMinFreeGB: 10, DiskMaxUsedPct: 85, MemMaxPct: 90, CPUMaxPct: 90, MaxAge: 15 * time.Minute}
	results := probe.HostChecks(context.Background(), st, w)
	if len(results) != 3 {
		t.Fatalf("got %d results", len(results))
	}
	for _, r := range results {
		if !r.OK {
			t.Errorf("%s must pass: %+v", r.Name, r)
		}
	}
}

func TestHostChecksThresholdBreaches(t *testing.T) {
	w := probe.HostWatch{DiskMinFreeGB: 10, DiskMaxUsedPct: 85, MemMaxPct: 90, CPUMaxPct: 90, MaxAge: 15 * time.Minute}
	// Disk free-GB breach wins over ok usage.
	st := hostStore(freshHostPayload(30, 60, 50, 5))
	results := probe.HostChecks(context.Background(), st, w)
	if results[0].OK || !strings.Contains(results[0].Detail, "disk low") {
		t.Errorf("disk free breach = %+v", results[0])
	}
	// Disk usage-pct breach.
	st = hostStore(freshHostPayload(30, 60, 90, 50))
	results = probe.HostChecks(context.Background(), st, w)
	if results[0].OK || !strings.Contains(results[0].Detail, "disk full") {
		t.Errorf("disk pct breach = %+v", results[0])
	}
	// Memory breach.
	st = hostStore(freshHostPayload(30, 95, 40, 50))
	results = probe.HostChecks(context.Background(), st, w)
	if results[1].OK || !strings.Contains(results[1].Detail, "memory high") {
		t.Errorf("mem breach = %+v", results[1])
	}
	// CPU breach.
	st = hostStore(freshHostPayload(95, 60, 40, 50))
	results = probe.HostChecks(context.Background(), st, w)
	if results[2].OK || !strings.Contains(results[2].Detail, "cpu high") {
		t.Errorf("cpu breach = %+v", results[2])
	}
}

func TestHostChecksMissingStaleUnparsable(t *testing.T) {
	w := probe.HostWatch{DiskMinFreeGB: 10, DiskMaxUsedPct: 85, MemMaxPct: 90, CPUMaxPct: 90, MaxAge: 15 * time.Minute}
	for _, c := range []struct {
		payload string
		want    string
	}{
		{"", "no host metrics reported yet"},
		{`{"cpu_used_pct":1,"mem_used_pct":1,"disk_min_free_pct":1,"disk_min_free_gb":1,"sampled_at":"not-a-time"}`, "timestamp unparsable"},
		{`{"cpu_used_pct":1,"mem_used_pct":1,"disk_min_free_pct":1,"disk_min_free_gb":1,"sampled_at":"2000-01-01T00:00:00Z"}`, "stale"},
	} {
		results := probe.HostChecks(context.Background(), hostStore(c.payload), w)
		if len(results) != 3 {
			t.Fatalf("%q: got %d results", c.want, len(results))
		}
		for _, r := range results {
			if r.OK || !strings.Contains(r.Detail, c.want) {
				t.Errorf("%q: %s = %+v", c.want, r.Name, r)
			}
		}
	}
}

// Issue #38: operator-configured HTTP checks (name=path@codes[~keyword]).

func TestParseHTTPChecks(t *testing.T) {
	base := "https://example.test"
	checks, err := probe.ParseHTTPChecks(
		`office-home=/office@307, office-models=/api/office/models@401, bench=/api/benchmarks?limit=1@200~"items", inv=/health@200~!maintenance`,
		base)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(checks) != 4 {
		t.Fatalf("got %d checks", len(checks))
	}
	if checks[0].URL != base+"/office" || checks[0].Name != "http:office-home" {
		t.Errorf("first = %+v", checks[0])
	}
	if len(checks[0].AcceptedCodes) != 1 || checks[0].AcceptedCodes[0] != 307 {
		t.Errorf("codes = %v", checks[0].AcceptedCodes)
	}
	if checks[1].AcceptedCodes[0] != 401 {
		t.Errorf("model codes = %v", checks[1].AcceptedCodes)
	}
	if checks[2].URL != base+"/api/benchmarks?limit=1" || checks[2].Keyword != `"items"` || checks[2].AcceptedCodes[0] != 200 {
		t.Errorf("bench = %+v", checks[2])
	}
	if !checks[3].InvertKeyword || checks[3].Keyword != "maintenance" {
		t.Errorf("invert = %+v", checks[3])
	}
	if _, err := probe.ParseHTTPChecks("bad", base); err == nil {
		t.Error("entry without = must error")
	}
	if _, err := probe.ParseHTTPChecks("x=/p@abc", base); err == nil {
		t.Error("bad code must error")
	}
}

func TestHTTPCheckRedirectExpectation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/office" {
			http.Redirect(w, r, "/login", http.StatusTemporaryRedirect)
			return
		}
		w.Write([]byte("login page"))
	}))
	defer srv.Close()
	r := probe.CheckHTTPSpec(context.Background(), srv.Client(), probe.HTTPCheck{
		URL: srv.URL + "/office", Name: "office", AcceptedCodes: []int{307},
	})
	if !r.OK || !strings.Contains(r.Detail, "status 307") {
		t.Errorf("3xx expectation must see the redirect itself: %+v", r)
	}
	// Without a 3xx in the accepted list the default policy chases the
	// redirect and judges the landing page (established site:/ semantics).
	r = probe.CheckHTTPSpec(context.Background(), srv.Client(), probe.HTTPCheck{
		URL: srv.URL + "/office", Name: "office2",
	})
	if !r.OK {
		t.Errorf("redirected landing page 200 must pass: %+v", r)
	}
}

func TestRunRoundIncludesHTTPChecks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"items":[]}`))
	}))
	defer srv.Close()
	checks, err := probe.ParseHTTPChecks("bench=/api/benchmarks?limit=1@200~items", srv.URL)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	cfg := probe.Config{
		SiteBase:   srv.URL,
		Paths:      []string{"/"},
		HTTPChecks: checks,
		Resolver: func(_ context.Context, _ string) ([]string, error) {
			return []string{"10.0.0.1"}, nil
		},
	}
	results, counted := probe.RunRound(cfg, srv.Client())
	if !counted {
		t.Fatal("round must be counted")
	}
	found := false
	for _, r := range results {
		if r.Name == "http:bench" {
			found = true
			if !r.OK {
				t.Errorf("http:bench = %+v", r)
			}
		}
	}
	if !found {
		t.Error("configured HTTP checks must run in the round")
	}
}

func TestDriftChecksWatchSemantics(t *testing.T) {
	st := probe.Store{} // no Query: all loads fail-visible paths return nil rows
	w := probe.DriftWatch{Hosts: []string{"cn"}, MaxAge: 30 * time.Minute}
	// With no store, LoadLastDrift returns nil,nil → missing-report FAIL.
	res := probe.DriftChecks(context.Background(), st, w)
	if len(res) != 1 || res[0].OK {
		t.Fatalf("missing report must FAIL: %+v", res)
	}
	if !strings.HasPrefix(res[0].Name, "drift:cn") {
		t.Fatalf("name wrong: %s", res[0].Name)
	}
}

func TestLoadConfigDriftWatch(t *testing.T) {
	t.Setenv("FUSION_OPS_DRIFT_WATCH", "cn,hk")
	cfg := probe.LoadConfig()
	if cfg.DriftWatch == nil || len(cfg.DriftWatch.Hosts) != 2 || cfg.DriftWatch.MaxAge != 30*time.Minute {
		t.Fatalf("drift watch config wrong: %+v", cfg.DriftWatch)
	}
	t.Setenv("FUSION_OPS_DRIFT_MAX_AGE", "10m")
	cfg = probe.LoadConfig()
	if cfg.DriftWatch.MaxAge != 10*time.Minute {
		t.Fatalf("max age override wrong: %s", cfg.DriftWatch.MaxAge)
	}
}
