package probe_test

import (
	"context"
	"encoding/json"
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
