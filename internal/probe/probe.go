package probe

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Blackbox site-health probe (issue #4). Deterministic verdicts, no LLM:
// FAIL only after 2 consecutive failed rounds (debounce); recovery notice on
// first success after an alerted FAIL episode; prober-side network outages
// are logged, not alerted (prober-down != site-down).

const (
	interval       = 5 * time.Minute
	tlsWarnDays    = 14
	controlDomain  = "cloudflare.com"
	requestTimeout = 15 * time.Second
)

// Config carries the probe targets. Zero-value fields fall back to defaults.
type Config struct {
	SiteBase       string       // e.g. https://fusion-mlx.cn
	Paths          []string     // HTTP paths to probe (default "/", "/auth/")
	ExpectedIP     string       // DNS must resolve to this VPS IP; empty = DNS probe skips
	ControlHost    string       // prober connectivity sentinel (default cloudflare.com)
	AlertWebhook   string       // optional POST target for alert payloads (ingest contract)
	AlertPushURL   string       // optional direct push target (e.g. dedicated ntfy topic); plain-text body + X-Title
	AlertPushToken string       // optional bearer token for the push target (self-hosted ntfy deny-all auth)
	TCPTargets     []string     // extra host:port connect checks (issue #34)
	PingHost       string       // ICMP echo target via the ping binary (issue #34)
	Keyword        string       // site HTTP checks must find this substring in the body (issue #34)
	KeywordInvert  bool         // invert: FAIL when the body contains the keyword
	LoginBase      string       // login-chain base URL; empty = login probes disabled (issue #35)
	PushTargets    []PushTarget // watched push heartbeats (issue #35)
	Host           *HostWatch   // host resource thresholds; nil = host checks disabled (issue #35)
	HTTPChecks     []HTTPCheck  // operator-configured HTTP checks (issue #38)
	DriftWatch     *DriftWatch  // drift_report watching; nil = disabled (issue #38 items 3-7)
	// Prefix is prepended to every result name so a second probe instance
	// on the same host (e.g. bench.dpdns.org) writes non-colliding rows.
	Prefix   string
	Resolver func(ctx context.Context, host string) ([]string, error)
}

// PushTarget is one watched push heartbeat: the API-side name
// ("push:<name>" in ops_events payloads) and the staleness timeout
// (issue #35).
type PushTarget struct {
	Name    string
	Timeout time.Duration
}

type Result struct {
	Name      string `json:"probe"`
	OK        bool   `json:"ok"`
	LatencyMS int64  `json:"latency_ms"`
	Detail    string `json:"detail"`
	TS        string `json:"ts"`
}

func (c Config) resolver() func(ctx context.Context, host string) ([]string, error) {
	if c.Resolver != nil {
		return c.Resolver
	}
	return func(ctx context.Context, host string) ([]string, error) {
		return net.LookupHost(host)
	}
}

func (c Config) control() string {
	if c.ControlHost != "" {
		return c.ControlHost
	}
	return controlDomain
}

func (c Config) paths() []string {
	if len(c.Paths) > 0 {
		return c.Paths
	}
	return []string{"/", "/auth/"}
}

// RequestTimeout exposes the per-request timeout for caller HTTP clients.
func RequestTimeout() time.Duration { return requestTimeout }

// hostPort extracts host:port scheme-less from a base URL.
func hostPort(base string) string {
	h := strings.TrimPrefix(strings.TrimPrefix(base, "https://"), "http://")
	if i := strings.IndexByte(h, '/'); i >= 0 {
		h = h[:i]
	}
	if !strings.Contains(h, ":") {
		h += ":443"
	}
	return h
}

func hostOf(base string) string {
	h := hostPort(base)
	if i := strings.IndexByte(h, ':'); i >= 0 {
		h = h[:i]
	}
	return h
}

func hostOnly(hp string) string {
	if i := strings.LastIndexByte(hp, ':'); i >= 0 {
		return hp[:i]
	}
	return hp
}

// RunRound executes one probe round: all checks, results returned. Verdicts
// are NOT advanced here — the caller applies ApplyRound exactly once per
// round, and only when counted=true. counted=false means the prober's own
// connectivity sentinel failed (results logged, never alerted). Events are
// appended by the caller regardless.
func RunRound(cfg Config, client *http.Client) (results []Result, counted bool) {
	ctx := context.Background()
	host := hostOf(cfg.SiteBase)
	results = []Result{}
	defer func() {
		if cfg.Prefix == "" {
			return
		}
		for i := range results {
			results[i].Name = cfg.Prefix + ":" + results[i].Name
		}
	}()
	for _, p := range cfg.paths() {
		results = append(results, CheckHTTPSpec(ctx, client, HTTPCheck{
			URL:           cfg.SiteBase + p,
			Name:          "site:" + p,
			Keyword:       cfg.Keyword,
			InvertKeyword: cfg.KeywordInvert,
		}))
	}
	results = append(results, tlsResult(ctx, host))
	results = append(results, CheckDNS(ctx, cfg, host))
	for _, t := range cfg.TCPTargets {
		results = append(results, CheckTCP(ctx, t, "tcp:"+t))
	}
	if cfg.PingHost != "" {
		results = append(results, CheckPing(ctx, cfg.PingHost, "ping:"+cfg.PingHost))
	}
	results = append(results, LoginChecks(ctx, client, cfg)...)
	for _, hc := range cfg.HTTPChecks {
		results = append(results, CheckHTTPSpec(ctx, client, hc))
	}

	if !proberAlive(ctx, cfg) {
		for i := range results {
			if !results[i].OK {
				results[i].Detail = "prober network suspect (control lookup failed); not counted: " + results[i].Detail
			}
		}
		slog.Warn("probe round inconclusive: control lookup failed, verdicts skipped")
		return results, false
	}
	return results, true
}

func proberAlive(ctx context.Context, cfg Config) bool {
	cctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	_, err := cfg.resolver()(cctx, cfg.control())
	return err == nil
}

// HTTPCheck is one HTTP probe spec (issue #34): pass requires an accepted
// status code (default 2xx), a non-empty body, and the keyword rule —
// body must contain Keyword, or must NOT contain it when InvertKeyword.
type HTTPCheck struct {
	URL           string
	Name          string
	Method        string // default GET
	Body          string // when set, sent with Content-Type application/json
	Keyword       string
	InvertKeyword bool
	AcceptedCodes []int // nil = default 2xx range
}

// CheckHTTP keeps the original signature: pass requires 2xx and non-empty body.
func CheckHTTP(ctx context.Context, client *http.Client, url, name string) Result {
	return CheckHTTPSpec(ctx, client, HTTPCheck{URL: url, Name: name})
}

// CheckHTTPSpec runs one HTTP probe with keyword/status-code hardening.
func CheckHTTPSpec(ctx context.Context, client *http.Client, hc HTTPCheck) Result {
	r := Result{Name: hc.Name, TS: now()}
	start := time.Now()
	method := hc.Method
	if method == "" {
		method = http.MethodGet
	}
	var bodyReader io.Reader
	if hc.Body != "" {
		bodyReader = strings.NewReader(hc.Body)
	}
	req, err := http.NewRequestWithContext(ctx, method, hc.URL, bodyReader)
	if err != nil {
		r.Detail = err.Error()
		return r
	}
	if hc.Body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	effective := client
	for _, c := range hc.AcceptedCodes {
		if c >= 300 && c <= 399 {
			// A 3xx expectation must see the redirect response itself,
			// not the redirected-to response the default policy chases.
			clone := *client
			clone.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			}
			effective = &clone
			break
		}
	}
	resp, err := effective.Do(req)
	r.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		r.Detail = err.Error()
		return r
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	statusOK := len(hc.AcceptedCodes) == 0 && resp.StatusCode >= 200 && resp.StatusCode <= 299
	for _, c := range hc.AcceptedCodes {
		if resp.StatusCode == c {
			statusOK = true
		}
	}
	if !statusOK {
		r.Detail = fmt.Sprintf("status %d", resp.StatusCode)
		return r
	}
	if len(body) == 0 {
		r.Detail = "empty body"
		return r
	}
	if hc.Keyword != "" {
		has := strings.Contains(string(body), hc.Keyword)
		if has == hc.InvertKeyword {
			if hc.InvertKeyword {
				r.Detail = fmt.Sprintf("keyword %q found in body", hc.Keyword)
			} else {
				r.Detail = fmt.Sprintf("keyword %q missing from body", hc.Keyword)
			}
			return r
		}
	}
	r.OK = true
	r.Detail = fmt.Sprintf("status %d, %d bytes", resp.StatusCode, len(body))
	return r
}

// loginAcceptedCodes are the statuses that prove the site login endpoint is
// alive and gating correctly: captcha rejection (400), bad credentials
// (401), forbidden/locked (403), malformed body (422), rate limited (429).
// A 404 (route missing, e.g. stale deployed build) or 5xx (upstream internal
// error) fails — that is exactly the December 2025 fusion-mlx.cn login
// outage shape (issue #35).
var loginAcceptedCodes = []int{400, 401, 403, 422, 429}

// loginProbeBody is a deliberately invalid credential pair: the probe must
// never carry real credentials, and every accepted status above fires before
// or without touching the credential store.
const loginProbeBody = `{"username":"fusion-ops-probe","password":"probe"}`

// LoginChecks monitors the public login chain (issue #35): the site login
// endpoint (nginx -> site backend -> captcha gate) and the identity JWKS
// fetch through the auth portal (gateway -> identity). Empty LoginBase
// disables both.
func LoginChecks(ctx context.Context, client *http.Client, cfg Config) []Result {
	if cfg.LoginBase == "" {
		return nil
	}
	return []Result{
		CheckHTTPSpec(ctx, client, HTTPCheck{
			URL:           cfg.LoginBase + "/api/auth/login",
			Name:          "login:site",
			Method:        http.MethodPost,
			Body:          loginProbeBody,
			AcceptedCodes: loginAcceptedCodes,
		}),
		CheckHTTPSpec(ctx, client, HTTPCheck{
			URL:     cfg.LoginBase + "/auth/api/identity/.well-known/jwks.json",
			Name:    "login:identity",
			Keyword: "keys",
		}),
	}
}

// CheckTCP opens one TCP connection; pass = dial succeeded within the
// request timeout. Latency is the connect time (issue #34).
func CheckTCP(ctx context.Context, addr, name string) Result {
	r := Result{Name: name, TS: now()}
	start := time.Now()
	d := net.Dialer{Timeout: requestTimeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	r.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		r.Detail = err.Error()
		return r
	}
	conn.Close()
	r.OK = true
	r.Detail = "connected"
	return r
}

// pingRTTRe extracts the RTT from ping output; iputils and the macOS
// binary both print `time=NN.N ms` on a successful reply.
var pingRTTRe = regexp.MustCompile(`time[=<]([\d.]+)\s*ms`)

// CheckPing runs one ICMP echo via the platform ping binary (unprivileged,
// no raw sockets; issue #34). Pass = binary exited 0 (a reply arrived).
// Missing binary = skipped result recorded OK, mirroring the DNS skip.
func CheckPing(ctx context.Context, host, name string) Result {
	r := Result{Name: name, TS: now()}
	bin, err := exec.LookPath("ping")
	if err != nil {
		r.OK = true
		r.Detail = "ping binary not found, skipped"
		return r
	}
	cctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	start := time.Now()
	out, err := exec.CommandContext(cctx, bin, "-c", "1", host).CombinedOutput()
	r.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		r.Detail = fmt.Sprintf("ping failed: %v", err)
		return r
	}
	if m := pingRTTRe.FindSubmatch(out); m != nil {
		r.OK = true
		r.Detail = "rtt " + string(m[1]) + " ms"
		return r
	}
	r.OK = true
	r.Detail = "reply received, rtt not parsed"
	return r
}

// TLSDaysRemaining dials the live cert chain and returns whole days until
// the leaf expires. skipVerify bypasses chain verification (test helper
// against self-signed certs); production passes false so bad chains fail.
func TLSDaysRemaining(ctx context.Context, hp string, skipVerify bool) (int, error) {
	dialer := &net.Dialer{Timeout: requestTimeout}
	conn, err := tls.DialWithDialer(dialer, "tcp", hp, &tls.Config{ServerName: hostOnly(hp), InsecureSkipVerify: skipVerify})
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	certs := conn.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return 0, fmt.Errorf("no peer certificate")
	}
	return int(time.Until(certs[0].NotAfter).Hours() / 24), nil
}

// tlsResult checks remaining validity; FAIL when fewer than tlsWarnDays
// remain (debounce applies like any other probe).
func tlsResult(ctx context.Context, host string) Result {
	r := Result{Name: "tls", TS: now()}
	start := time.Now()
	days, err := TLSDaysRemaining(ctx, host+":443", false)
	r.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		r.Detail = err.Error()
		return r
	}
	r.Detail = fmt.Sprintf("%d days remaining", days)
	if days < tlsWarnDays {
		return r
	}
	r.OK = true
	return r
}

// CheckDNS verifies the site host resolves to the expected VPS IP. Unset
// expectation = skip (recorded OK with detail, never false-alarms).
func CheckDNS(ctx context.Context, cfg Config, host string) Result {
	r := Result{Name: "dns", TS: now()}
	if cfg.ExpectedIP == "" {
		r.OK = true
		r.Detail = "expected IP not configured, skipped"
		return r
	}
	start := time.Now()
	addrs, err := cfg.resolver()(ctx, host)
	r.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		r.Detail = err.Error()
		return r
	}
	for _, a := range addrs {
		if a == cfg.ExpectedIP {
			r.OK = true
			r.Detail = "resolves to " + a
			return r
		}
	}
	r.Detail = fmt.Sprintf("resolved %v, expected %s", addrs, cfg.ExpectedIP)
	return r
}

// Verdict is the debounce state machine for one probe name.
type Verdict struct {
	Name    string `json:"-"`
	Fails   int    `json:"fails"`
	Alerted bool   `json:"alerted"`
}

// Apply feeds one round result. Returns (alert, recovery).
func (v *Verdict) Apply(ok bool) (bool, bool) {
	if !ok {
		v.Fails++
		if v.Fails == 2 && !v.Alerted {
			v.Alerted = true
			return true, false
		}
		return false, false
	}
	wasAlerted := v.Alerted
	v.Fails = 0
	v.Alerted = false
	return false, wasAlerted
}

// ApplyRound feeds all results through the debouncer and returns alert and
// recovery results (alert carries the failing result; the caller pairs it
// with the previous round for the 2-consecutive payload, issue #4 req 4).
func ApplyRound(state map[string]*Verdict, results []Result) (alerts, recoveries []Result) {
	for _, r := range results {
		v := state[r.Name]
		if v == nil {
			v = &Verdict{Name: r.Name}
			state[r.Name] = v
		}
		alert, recovery := v.Apply(r.OK)
		if alert {
			alerts = append(alerts, r)
		}
		if recovery {
			recoveries = append(recoveries, r)
		}
	}
	return alerts, recoveries
}

// AlertPayload is the supervisor-channel body: probe name, 2 consecutive
// results, timestamp (issue #4 req 4).
type AlertPayload struct {
	Kind      string   `json:"kind"` // "fail" or "recover"
	Probe     string   `json:"probe"`
	Results   []Result `json:"results"`
	Timestamp string   `json:"timestamp"`
}

// DeliverAlert posts to the configured webhook (existing supervisor channel
// fronting) when set; always logs the alert locally. The webhook body follows
// the fusion-sv ingest contract (POST /api/v1/alerts/ingest, issue #139:
// source/kind/severity/detail required, extra keys ignored); structured
// probe fields ride along for other consumers.
func DeliverAlert(cfg Config, kind, probeName string, results []Result) {
	payload := AlertPayload{Kind: kind, Probe: probeName, Results: results, Timestamp: now()}
	line, _ := json.Marshal(payload)
	if kind == "fail" {
		slog.Error("health probe alert", "payload", string(line))
	} else {
		slog.Info("health probe recovery", "payload", string(line))
	}
	severity := "info"
	if kind == "fail" {
		severity = "error"
	}
	detail := alertDetail(kind, probeName, results)
	// dedup_key carries direction: a recovery arriving within the ingest
	// dedup window after its failure must be recorded, not deduped away
	// (issue #7). Failures keep the bare probe key so repeated fail alerts
	// stay suppressed inside the window.
	dedupKey := probeName
	if kind != "fail" {
		dedupKey = probeName + ":recover"
	}
	body, _ := json.Marshal(map[string]any{
		"source":    "fusion-ops",
		"kind":      kind,
		"severity":  severity,
		"detail":    detail,
		"dedup_key": dedupKey,
		"probe":     probeName,
		"results":   results,
		"timestamp": payload.Timestamp,
	})
	client := &http.Client{Timeout: requestTimeout}
	if cfg.AlertWebhook != "" {
		resp, err := client.Post(cfg.AlertWebhook, "application/json", strings.NewReader(string(body)))
		if err != nil {
			slog.Warn("alert webhook delivery failed", "error", err)
		} else {
			resp.Body.Close()
			slog.Info("alert webhook delivered", "status", resp.StatusCode)
		}
	}

	// Direct push to a dedicated topic (one producer class per topic, issue
	// #8): keeps health alerts readable and isolated from unrelated
	// supervisor traffic that shares the daemon-wide alert_url topic.
	if cfg.AlertPushURL == "" {
		return
	}
	priority := "default"
	if kind == "fail" {
		priority = "high"
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, cfg.AlertPushURL, strings.NewReader(detail))
	if err != nil {
		slog.Warn("alert push request build failed", "error", err)
		return
	}
	req.Header.Set("X-Title", fmt.Sprintf("fusion-ops %s: %s", kind, probeName))
	req.Header.Set("X-Priority", priority)
	if cfg.AlertPushToken != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.AlertPushToken)
	}
	respP, err := client.Do(req)
	if err != nil {
		slog.Warn("alert push delivery failed", "error", err)
		return
	}
	respP.Body.Close()
	slog.Info("alert push delivered", "status", respP.StatusCode)
}

func alertDetail(kind, probeName string, results []Result) string {
	last := Result{}
	if len(results) > 0 {
		last = results[len(results)-1]
	}
	if kind == "fail" {
		return fmt.Sprintf("health probe %s failed 2 consecutive rounds; last detail: %s", probeName, last.Detail)
	}
	return fmt.Sprintf("health probe %s recovered; detail: %s", probeName, last.Detail)
}

func now() string { return time.Now().Format(time.RFC3339) }

// Store persists round results and alerts into fusion_ops.ops_events and
// reads back the last round for verdict seeding (stateless one-shot runs).
type Store struct {
	Exec         func(ctx context.Context, sql string, args ...any) error
	Query        func(ctx context.Context, sql string, args ...any) ([]Result, error)
	QueryStrings func(ctx context.Context, sql string, args ...any) ([]string, error)
}

func (s Store) queryStrings(ctx context.Context, sql string, args ...any) ([]string, error) {
	if s.QueryStrings != nil {
		return s.QueryStrings(ctx, sql, args...)
	}
	return nil, fmt.Errorf("query strings not configured")
}

// LoadLastResults returns each probe's most recent health_probe result.
// Used to seed the debounce state so one-shot invocations (supervisor T2
// runs the binary per round) continue an episode instead of resetting it.
func (s Store) LoadLastResults(ctx context.Context) ([]Result, error) {
	if s.Query == nil {
		return nil, nil
	}
	return s.Query(ctx, `
		SELECT DISTINCT ON (payload->>'probe')
		       payload->>'probe' AS name,
		       (payload->>'ok')::boolean AS ok,
		       COALESCE((payload->>'latency_ms')::bigint, 0) AS latency_ms,
		       COALESCE(payload->>'detail', '') AS detail,
		       COALESCE(payload->>'ts', '') AS ts
		FROM ops_events
		WHERE event_type = 'health_probe'
		ORDER BY payload->>'probe', id DESC`)
}

// LoadActiveAlerts returns probes whose latest health_alert is newer than
// their latest successful health_probe — i.e. an alerted FAIL episode still
// in progress (no recovery yet). Seeded as Alerted so the episode does not
// re-alert on every round.
func (s Store) LoadActiveAlerts(ctx context.Context) ([]string, error) {
	if s.Query == nil {
		return nil, nil
	}
	rows, err := s.queryStrings(ctx, `
		SELECT DISTINCT payload->>'probe'
		FROM ops_events a
		WHERE event_type = 'health_alert'
		  AND id > COALESCE((
		        SELECT MAX(id) FROM ops_events b
		        WHERE b.event_type = 'health_probe'
		          AND (b.payload->>'ok')::boolean
		          AND b.payload->>'probe' = a.payload->>'probe'), 0)`)
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// SeedState builds a verdict map from last-round results: a failed last
// round counts as one already-accumulated failure; activeAlerts marks
// episodes that already fired their alert.
func SeedState(last []Result, activeAlerts []string) map[string]*Verdict {
	state := map[string]*Verdict{}
	for _, r := range last {
		v := &Verdict{Name: r.Name}
		if !r.OK {
			v.Fails = 1
		}
		state[r.Name] = v
	}
	for _, name := range activeAlerts {
		v := state[name]
		if v == nil {
			v = &Verdict{Name: name}
			state[name] = v
		}
		v.Alerted = true
	}
	return state
}

// AppendEvents writes health_probe / health_alert events. No-op without an
// Exec (in-memory runs).
func (s Store) AppendEvents(ctx context.Context, eventType string, results []Result) {
	if s.Exec == nil {
		return
	}
	for _, r := range results {
		payload, _ := json.Marshal(r)
		sql := `INSERT INTO ops_events (source, event_type, latency_ms, payload)
		        VALUES ('ops', $1, $2, $3::jsonb)`
		if err := s.Exec(ctx, sql, eventType, r.LatencyMS, string(payload)); err != nil {
			slog.Error("probe event append failed", "event_type", eventType, "error", err)
		}
	}
}

// LoadConfig from environment; defaults match the verified live probe set.
func LoadConfig() Config {
	cfg := Config{
		SiteBase:       os.Getenv("FUSION_OPS_PROBE_SITE"),
		ExpectedIP:     os.Getenv("FUSION_OPS_EXPECTED_SITE_IP"),
		ControlHost:    os.Getenv("FUSION_OPS_PROBE_CONTROL"),
		AlertWebhook:   os.Getenv("FUSION_OPS_ALERT_WEBHOOK"),
		AlertPushURL:   os.Getenv("FUSION_OPS_ALERT_PUSH_URL"),
		AlertPushToken: os.Getenv("FUSION_OPS_ALERT_PUSH_TOKEN"),
		Prefix:         os.Getenv("FUSION_OPS_PROBE_PREFIX"),
	}
	if cfg.SiteBase == "" {
		cfg.SiteBase = "https://fusion-mlx.cn"
	}
	if p := os.Getenv("FUSION_OPS_PROBE_PATHS"); p != "" {
		cfg.Paths = strings.Split(p, ",")
	}
	if t := os.Getenv("FUSION_OPS_PROBE_TCP"); t != "" {
		cfg.TCPTargets = strings.Split(t, ",")
	}
	cfg.PingHost = os.Getenv("FUSION_OPS_PROBE_PING")
	cfg.Keyword = os.Getenv("FUSION_OPS_PROBE_KEYWORD")
	cfg.KeywordInvert = os.Getenv("FUSION_OPS_PROBE_KEYWORD_INVERT") == "1"
	cfg.LoginBase = os.Getenv("FUSION_OPS_PROBE_LOGIN_BASE")
	if h := os.Getenv("FUSION_OPS_PROBE_HTTP"); h != "" {
		checks, err := ParseHTTPChecks(h, cfg.SiteBase)
		if err != nil {
			slog.Warn("invalid FUSION_OPS_PROBE_HTTP, extra HTTP checks disabled", "error", err)
		} else {
			cfg.HTTPChecks = checks
		}
	}
	if w := os.Getenv("FUSION_OPS_PUSH_WATCH"); w != "" {
		targets, err := ParsePushWatch(w)
		if err != nil {
			slog.Warn("invalid FUSION_OPS_PUSH_WATCH, push watching disabled", "error", err)
		} else {
			cfg.PushTargets = targets
		}
	}
	if w := os.Getenv("FUSION_OPS_DRIFT_WATCH"); w != "" {
		hosts := splitCSVEnv(w)
		if len(hosts) > 0 {
			maxAge := 30 * time.Minute
			if v := os.Getenv("FUSION_OPS_DRIFT_MAX_AGE"); v != "" {
				if d, err := time.ParseDuration(v); err == nil && d > 0 {
					maxAge = d
				}
			}
			cfg.DriftWatch = &DriftWatch{Hosts: hosts, MaxAge: maxAge}
		}
	}
	if os.Getenv("FUSION_OPS_HOST_WATCH") == "1" {
		hw := HostWatch{
			DiskMinFreeGB:  10,
			DiskMaxUsedPct: 85,
			MemMaxPct:      90,
			CPUMaxPct:      90,
			MaxAge:         15 * time.Minute,
		}
		if v := os.Getenv("FUSION_OPS_HOST_DISK_MIN_GB"); v != "" {
			if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
				hw.DiskMinFreeGB = f
			}
		}
		if v := os.Getenv("FUSION_OPS_HOST_DISK_MAX_PCT"); v != "" {
			if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 && f < 100 {
				hw.DiskMaxUsedPct = f
			}
		}
		if v := os.Getenv("FUSION_OPS_HOST_MEM_MAX_PCT"); v != "" {
			if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 && f < 100 {
				hw.MemMaxPct = f
			}
		}
		if v := os.Getenv("FUSION_OPS_HOST_CPU_MAX_PCT"); v != "" {
			if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 && f < 100 {
				hw.CPUMaxPct = f
			}
		}
		if v := os.Getenv("FUSION_OPS_HOST_MAX_AGE"); v != "" {
			if d, err := time.ParseDuration(v); err == nil && d > 0 {
				hw.MaxAge = d
			}
		}
		cfg.Host = &hw
	}
	return cfg
}

// LoadLastPush returns each watched push name's most recent push
// heartbeat (source='push', issue #35). Names are operator-configured.
func (s Store) LoadLastPush(ctx context.Context, names []string) ([]Result, error) {
	if s.Query == nil || len(names) == 0 {
		return nil, nil
	}
	return s.Query(ctx, `
		SELECT DISTINCT ON (payload->>'probe')
		       payload->>'probe' AS name,
		       (payload->>'ok')::boolean AS ok,
		       COALESCE((payload->>'latency_ms')::bigint, 0) AS latency_ms,
		       COALESCE(payload->>'detail', '') AS detail,
		       COALESCE(payload->>'ts', '') AS ts
		FROM ops_events
		WHERE event_type = 'health_probe'
		  AND source = 'push'
		  AND payload->>'probe' = ANY($1)
		ORDER BY payload->>'probe', id DESC`, names)
}

// HeartbeatResults turns watched push heartbeats into probe results
// (issue #35): fresh up heartbeat → OK; stale (no event, too old, or
// unparsable timestamp) or last-reported-down → FAIL. These ride the
// same debounce/alert pipeline as network checks — 2 consecutive stale
// rounds fire the alert.
func HeartbeatResults(ctx context.Context, st Store, targets []PushTarget) []Result {
	names := make([]string, 0, len(targets))
	for _, t := range targets {
		names = append(names, "push:"+t.Name)
	}
	last, err := st.LoadLastPush(ctx, names)
	if err != nil {
		slog.Error("heartbeat check query failed", "error", err)
		return nil
	}
	byName := map[string]Result{}
	for _, r := range last {
		byName[r.Name] = r
	}
	results := make([]Result, 0, len(targets))
	for _, t := range targets {
		name := "push:" + t.Name
		r := Result{Name: name, TS: now()}
		lr, seen := byName[name]
		if !seen {
			r.Detail = "no heartbeat received yet"
			results = append(results, r)
			continue
		}
		r.LatencyMS = lr.LatencyMS
		if !lr.OK {
			r.Detail = "last heartbeat reported down: " + lr.Detail
			results = append(results, r)
			continue
		}
		ts, perr := time.Parse(time.RFC3339, lr.TS)
		if perr != nil {
			r.Detail = "heartbeat timestamp unparsable: " + lr.TS
			results = append(results, r)
			continue
		}
		age := time.Since(ts)
		if age > t.Timeout {
			r.Detail = fmt.Sprintf("stale: last heartbeat %s ago (timeout %s)", age.Truncate(time.Second), t.Timeout)
			results = append(results, r)
			continue
		}
		r.OK = true
		r.Detail = fmt.Sprintf("heartbeat fresh, %s old", age.Truncate(time.Second))
		results = append(results, r)
	}
	return results
}

// ParsePushWatch parses the FUSION_OPS_PUSH_WATCH value: name:timeout
// pairs, e.g. "nightly-job:2h,device-1:30m" (issue #35).
func ParsePushWatch(s string) ([]PushTarget, error) {
	targets := []PushTarget{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		i := strings.LastIndexByte(part, ':')
		if i <= 0 {
			return nil, fmt.Errorf("push watch %q: expected name:timeout", part)
		}
		d, err := time.ParseDuration(strings.TrimSpace(part[i+1:]))
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("push watch %q: invalid timeout", part)
		}
		targets = append(targets, PushTarget{Name: strings.TrimSpace(part[:i]), Timeout: d})
	}
	return targets, nil
}

// HostWatch carries the alert thresholds for the host-metrics checks
// (issue #35). Zero values fall back to the defaults in hostWatchDefaults.
type HostWatch struct {
	DiskMinFreeGB  float64       // alert when the busiest disk has less free space
	DiskMaxUsedPct float64       // alert when the busiest disk is fuller than this
	MemMaxPct      float64       // alert when memory usage exceeds this
	CPUMaxPct      float64       // alert when CPU usage exceeds this
	MaxAge         time.Duration // rows older than this mean the reporter is down
}

// hostMetrics is the ops_events payload written by the API server's
// hostmetrics loop (internal/hostmetrics).
type hostMetrics struct {
	CPUUsedPct   float64          `json:"cpu_used_pct"`
	MemUsedPct   float64          `json:"mem_used_pct"`
	MemTotalGB   float64          `json:"mem_total_gb"`
	DiskMinFreeP float64          `json:"disk_min_free_pct"`
	DiskMinFreeG float64          `json:"disk_min_free_gb"`
	SampledAt    string           `json:"sampled_at"`
	Disks        []map[string]any `json:"disks"`
}

// LoadLastHost returns the newest host_metrics payload (source='ops',
// event_type='host_metrics') or nil when none exists yet.
func (s Store) LoadLastHost(ctx context.Context) (*hostMetrics, error) {
	rows, err := s.queryStrings(ctx, `
		SELECT payload FROM ops_events
		WHERE event_type = 'host_metrics' AND source = 'ops'
		ORDER BY id DESC LIMIT 1`)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	var m hostMetrics
	if err := json.Unmarshal([]byte(rows[0]), &m); err != nil {
		return nil, fmt.Errorf("host metrics payload unparsable: %w", err)
	}
	return &m, nil
}

// HostChecks turns the latest host-metrics row into probe results
// (issue #35): one row feeds host:disk / host:memory / host:cpu. Missing,
// stale, or unparsable rows FAIL all three — a silent reporter is an
// incident, not a pass.
func HostChecks(ctx context.Context, st Store, w HostWatch) []Result {
	m, err := st.LoadLastHost(ctx)
	if err != nil {
		slog.Error("host metrics load failed", "error", err)
		return nil
	}
	names := []string{"host:disk", "host:memory", "host:cpu"}
	results := make([]Result, 0, len(names))
	failAll := func(detail string) []Result {
		for _, n := range names {
			results = append(results, Result{Name: n, TS: now(), Detail: detail})
		}
		return results
	}
	if m == nil {
		return failAll("no host metrics reported yet")
	}
	ts, perr := time.Parse(time.RFC3339, m.SampledAt)
	if perr != nil {
		return failAll("host metrics timestamp unparsable: " + m.SampledAt)
	}
	age := time.Since(ts)
	if age > w.MaxAge {
		return failAll(fmt.Sprintf("host metrics stale: last sample %s ago (max %s)", age.Truncate(time.Second), w.MaxAge))
	}
	ageStr := fmt.Sprintf("sample %s old", age.Truncate(time.Second))

	r := Result{Name: "host:disk", TS: now()}
	switch {
	case m.DiskMinFreeG < w.DiskMinFreeGB:
		r.Detail = fmt.Sprintf("disk low: %.1f GB free (< %.0f GB), %s", m.DiskMinFreeG, w.DiskMinFreeGB, ageStr)
	case m.DiskMinFreeP > w.DiskMaxUsedPct:
		r.Detail = fmt.Sprintf("disk full: %.1f%% used (> %.0f%%), %s", m.DiskMinFreeP, w.DiskMaxUsedPct, ageStr)
	default:
		r.OK = true
		r.Detail = fmt.Sprintf("disk ok: %.1f GB free, %.1f%% busiest, %s", m.DiskMinFreeG, m.DiskMinFreeP, ageStr)
	}
	results = append(results, r)

	r = Result{Name: "host:memory", TS: now()}
	if m.MemUsedPct > w.MemMaxPct {
		r.Detail = fmt.Sprintf("memory high: %.1f%% used (> %.0f%% of %.1f GB), %s", m.MemUsedPct, w.MemMaxPct, m.MemTotalGB, ageStr)
	} else {
		r.OK = true
		r.Detail = fmt.Sprintf("memory ok: %.1f%% used of %.1f GB, %s", m.MemUsedPct, m.MemTotalGB, ageStr)
	}
	results = append(results, r)

	r = Result{Name: "host:cpu", TS: now()}
	if m.CPUUsedPct > w.CPUMaxPct {
		r.Detail = fmt.Sprintf("cpu high: %.1f%% used (> %.0f%%), %s", m.CPUUsedPct, w.CPUMaxPct, ageStr)
	} else {
		r.OK = true
		r.Detail = fmt.Sprintf("cpu ok: %.1f%% used, %s", m.CPUUsedPct, ageStr)
	}
	results = append(results, r)
	return results
}

// ParseHTTPChecks parses the FUSION_OPS_PROBE_HTTP env value (issue #38):
// comma-separated specs `name=path@codes[~keyword]`. codes is a csv of
// accepted status codes (empty = default 2xx); prefix the keyword with `!`
// to invert (body must NOT contain it). Example:
//
//	office-home=/office@307,office-models=/api/office/models@401,
//	benchmarks=/api/benchmarks?limit=1@200~"items"
func ParseHTTPChecks(s, base string) ([]HTTPCheck, error) {
	checks := []HTTPCheck{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		eq := strings.IndexByte(part, '=')
		if eq <= 0 {
			return nil, fmt.Errorf("http check %q: expected name=path", part)
		}
		name, rest := part[:eq], part[eq+1:]
		hc := HTTPCheck{Name: "http:" + name}
		// Trailing ~keyword (optional, `!` prefix inverts), then @codes.
		if tilde := strings.LastIndexByte(rest, '~'); tilde >= 0 {
			kw := rest[tilde+1:]
			rest = rest[:tilde]
			if strings.HasPrefix(kw, "!") {
				hc.Keyword = strings.TrimPrefix(kw, "!")
				hc.InvertKeyword = true
			} else {
				hc.Keyword = kw
			}
		}
		if at := strings.LastIndexByte(rest, '@'); at >= 0 {
			for _, c := range strings.Split(rest[at+1:], ",") {
				c = strings.TrimSpace(c)
				if c == "" {
					continue
				}
				n, err := strconv.Atoi(c)
				if err != nil || n < 100 || n > 599 {
					return nil, fmt.Errorf("http check %q: bad status code %q", part, c)
				}
				hc.AcceptedCodes = append(hc.AcceptedCodes, n)
			}
			rest = rest[:at]
		}
		if rest == "" {
			return nil, fmt.Errorf("http check %q: empty path", part)
		}
		hc.URL = base + rest
		checks = append(checks, hc)
	}
	return checks, nil
}

// DriftWatch configures the drift_report watching (issue #38 items 3-7):
// the Mac probe checks that each listed host keeps reporting fresh
// drift_report rows (source='ops') and that every reported check passed.
type DriftWatch struct {
	Hosts  []string
	MaxAge time.Duration
}

// driftReport mirrors the ops_events payload written by
// cmd/fusion-ops-drift on each monitored host.
type driftReport struct {
	Host   string `json:"host"`
	TS     string `json:"ts"`
	OK     bool   `json:"ok"`
	Checks []struct {
		Name   string `json:"name"`
		OK     bool   `json:"ok"`
		Detail string `json:"detail"`
	} `json:"checks"`
	EnvNames []string `json:"env_names"`
}

// LoadLastDrift returns the newest drift_report payload for one host.
func (s Store) LoadLastDrift(ctx context.Context, host string) (*driftReport, error) {
	rows, err := s.queryStrings(ctx, `
		SELECT payload FROM ops_events
		WHERE event_type = 'drift_report' AND source = 'ops'
		  AND payload->>'host' = $1
		ORDER BY id DESC LIMIT 1`, host)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	var r driftReport
	if err := json.Unmarshal([]byte(rows[0]), &r); err != nil {
		return nil, fmt.Errorf("drift payload unparsable: %w", err)
	}
	return &r, nil
}

// DriftChecks turns each watched host's latest drift_report into a probe
// result (name "drift:<host>"): missing/stale/unparsable/failed reports
// FAIL. Cross-host env parity is enforced by giving every host the same
// FUSION_OPS_DRIFT_ENV_REQUIRED list in its checker config — full env name
// sets differ between hosts by design (different deploy surfaces).
func DriftChecks(ctx context.Context, st Store, w DriftWatch) []Result {
	results := make([]Result, 0, len(w.Hosts)+1)
	for _, host := range w.Hosts {
		r := Result{Name: "drift:" + host, TS: now()}
		rep, err := st.LoadLastDrift(ctx, host)
		if err != nil {
			r.Detail = "drift report unparsable for " + host + ": " + err.Error()
			results = append(results, r)
			continue
		}
		if rep == nil {
			r.Detail = "no drift_report row from " + host + " yet (checker down?)"
			results = append(results, r)
			continue
		}
		ts, perr := time.Parse(time.RFC3339, rep.TS)
		if perr != nil {
			r.Detail = "drift report timestamp unparsable for " + host + ": " + rep.TS
			results = append(results, r)
			continue
		}
		if age := time.Since(ts); age > w.MaxAge {
			r.Detail = fmt.Sprintf("drift report stale from %s: last %s ago (max %s)", host, age.Truncate(time.Second), w.MaxAge)
			results = append(results, r)
			continue
		}
		if !rep.OK {
			var failed []string
			for _, c := range rep.Checks {
				if !c.OK {
					failed = append(failed, c.Name+" ("+c.Detail+")")
				}
			}
			r.Detail = "drift checks failed on " + host + ": " + strings.Join(failed, "; ")
			results = append(results, r)
			continue
		}
		r.OK = true
		r.Detail = fmt.Sprintf("drift ok on %s: %d checks passed", host, len(rep.Checks))
		results = append(results, r)
	}
	return results
}

// splitCSVEnv splits a comma-separated env value into trimmed non-empty
// parts.
func splitCSVEnv(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}
