// Package drift implements the host-local drift checks from issue #38
// (items 3-7): tunnel listeners, nginx route coverage, process-environment
// inventory, gateway model allowlist, SQLite schema drift, journal error
// watchers and must-stay-inactive services. Each check is optional and
// enabled via the Config; the binary runs them locally on each host and
// reports one JSON result that lands in ops_events as event_type
// drift_report (source=ops) for the Mac probe to watch.
package drift

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"
)

type Check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

type Result struct {
	Host     string    `json:"host"`
	TS       time.Time `json:"ts"`
	OK       bool      `json:"ok"`
	Checks   []Check   `json:"checks"`
	EnvNames []string  `json:"env_names"`
}

type Config struct {
	Host                   string
	Ports                  []string
	NginxManifest          []string
	EnvService             string
	EnvRequired            []string
	SiteBFFKeyFile         string
	FeedbackKeyFile        string
	GatewayConfig          string
	AllowedService         string
	AllowedModels          []string
	SQLiteDB               string
	SQLiteTables           []string
	JournalUnit            string
	JournalWindow          string
	JournalPatterns        []string
	ServicesMustBeInactive []string
}

func LoadConfig(get func(string) string) Config {
	return Config{
		Host:                   get("FUSION_OPS_DRIFT_HOST"),
		Ports:                  splitCSV(get("FUSION_OPS_DRIFT_PORTS")),
		NginxManifest:          splitCSV(get("FUSION_OPS_DRIFT_NGINX_LOCATIONS")),
		EnvService:             get("FUSION_OPS_DRIFT_ENV_SERVICE"),
		EnvRequired:            splitCSV(get("FUSION_OPS_DRIFT_ENV_REQUIRED")),
		SiteBFFKeyFile:         get("FUSION_OPS_DRIFT_SITEBFF_KEY_FILE"),
		FeedbackKeyFile:        get("FUSION_OPS_DRIFT_FEEDBACK_KEY_FILE"),
		GatewayConfig:          get("FUSION_OPS_DRIFT_GATEWAY_CONFIG"),
		AllowedService:         get("FUSION_OPS_DRIFT_ALLOWED_SERVICE"),
		AllowedModels:          splitCSV(get("FUSION_OPS_DRIFT_ALLOWED_MODELS")),
		SQLiteDB:               get("FUSION_OPS_DRIFT_SQLITE_DB"),
		SQLiteTables:           splitCSV(get("FUSION_OPS_DRIFT_SQLITE_TABLES")),
		JournalUnit:            get("FUSION_OPS_DRIFT_JOURNAL_UNIT"),
		JournalWindow:          get("FUSION_OPS_DRIFT_JOURNAL_WINDOW"),
		JournalPatterns:        splitCSV(get("FUSION_OPS_DRIFT_JOURNAL_PATTERNS")),
		ServicesMustBeInactive: splitCSV(get("FUSION_OPS_DRIFT_SERVICES_INACTIVE")),
	}
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func Run(ctx context.Context, cfg Config) Result {
	res := Result{Host: cfg.Host, TS: time.Now().UTC()}
	if cfg.Host == "" {
		hostname, err := os.Hostname()
		if err != nil {
			hostname = "unknown"
		}
		res.Host = hostname
	}
	for _, port := range cfg.Ports {
		res.check(portCheck(ctx, port))
	}
	if len(cfg.NginxManifest) > 0 {
		res.check(nginxCheck(cfg.NginxManifest))
	}
	if cfg.EnvService != "" {
		env, c := environCheck(cfg.EnvService, cfg.EnvRequired)
		res.check(c)
		res.EnvNames = env
	}
	if cfg.SiteBFFKeyFile != "" && cfg.FeedbackKeyFile != "" {
		res.check(keyHashCheck(cfg.SiteBFFKeyFile, cfg.FeedbackKeyFile))
	}
	if cfg.GatewayConfig != "" && len(cfg.AllowedModels) > 0 {
		res.check(allowedModelsCheck(cfg.GatewayConfig, cfg.AllowedService, cfg.AllowedModels))
	}
	if cfg.SQLiteDB != "" && len(cfg.SQLiteTables) > 0 {
		res.check(sqliteCheck(cfg.SQLiteDB, cfg.SQLiteTables))
	}
	if cfg.JournalUnit != "" && len(cfg.JournalPatterns) > 0 {
		res.check(journalCheck(ctx, cfg.JournalUnit, cfg.JournalWindow, cfg.JournalPatterns))
	}
	for _, svc := range cfg.ServicesMustBeInactive {
		res.check(serviceInactiveCheck(svc))
	}
	res.OK = true
	for _, c := range res.Checks {
		if !c.OK {
			res.OK = false
		}
	}
	return res
}

func (r *Result) check(c Check) {
	r.Checks = append(r.Checks, c)
}

func portCheck(ctx context.Context, port string) Check {
	name := "port:" + port
	var d net.Dialer
	d.Timeout = 3 * time.Second
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		return Check{Name: name, OK: false, Detail: "listener missing: " + err.Error()}
	}
	_ = conn.Close()
	return Check{Name: name, OK: true, Detail: "listening"}
}

func nginxCheck(manifest []string) Check {
	out, err := exec.Command("nginx", "-T").CombinedOutput()
	if err != nil {
		return Check{Name: "nginx-locations", OK: false, Detail: "nginx -T failed: " + err.Error()}
	}
	conf := string(out)
	var missing []string
	for _, loc := range manifest {
		if !strings.Contains(conf, "location "+loc) && !strings.Contains(conf, "location "+strings.TrimSuffix(loc, "/")+" ") {
			missing = append(missing, loc)
		}
	}
	if len(missing) > 0 {
		return Check{Name: "nginx-locations", OK: false, Detail: "missing locations: " + strings.Join(missing, ",")}
	}
	return Check{Name: "nginx-locations", OK: true, Detail: fmt.Sprintf("%d locations covered", len(manifest))}
}

func findMainPID(unit string) (string, error) {
	out, err := exec.Command("systemctl", "show", unit, "-p", "MainPID", "--value").Output()
	if err != nil {
		return "", err
	}
	pid := strings.TrimSpace(string(out))
	if pid == "" || pid == "0" {
		return "", fmt.Errorf("service %s has no main pid (not running?)", unit)
	}
	return pid, nil
}

func environCheck(unit string, required []string) ([]string, Check) {
	name := "env:" + unit
	pid, err := findMainPID(unit)
	if err != nil {
		return nil, Check{Name: name, OK: false, Detail: err.Error()}
	}
	raw, err := os.ReadFile("/proc/" + pid + "/environ")
	if err != nil {
		return nil, Check{Name: name, OK: false, Detail: "environ read failed: " + err.Error()}
	}
	names := make([]string, 0, 64)
	present := map[string]bool{}
	for _, kv := range strings.Split(string(raw), "\x00") {
		if kv == "" {
			continue
		}
		n := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			n = kv[:i]
		}
		names = append(names, n)
		present[n] = true
	}
	sort.Strings(names)
	var missing []string
	for _, k := range required {
		if !present[k] {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return names, Check{Name: name, OK: false, Detail: "missing in process env: " + strings.Join(missing, ",")}
	}
	return names, Check{Name: name, OK: true, Detail: fmt.Sprintf("%d vars, %d required present", len(names), len(required))}
}

func keyHashCheck(aPath, bPath string) Check {
	const name = "sitebff-key-hash"
	sumA, err := fileSHA(aPath)
	if err != nil {
		return Check{Name: name, OK: false, Detail: aPath + ": " + err.Error()}
	}
	sumB, err := fileSHA(bPath)
	if err != nil {
		return Check{Name: name, OK: false, Detail: bPath + ": " + err.Error()}
	}
	if sumA != sumB {
		return Check{Name: name, OK: false, Detail: "key files hash-mismatch (values never logged)"}
	}
	return Check{Name: name, OK: true, Detail: "keys hash-match"}
}

func fileSHA(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	val := strings.TrimSpace(string(raw))
	sum := sha256.Sum256([]byte(val))
	return hex.EncodeToString(sum[:]), nil
}

func allowedModelsCheck(configPath, service string, expected []string) Check {
	const name = "allowed-models"
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return Check{Name: name, OK: false, Detail: "config read failed: " + err.Error()}
	}
	models := parseAllowedModels(string(raw))
	if service != "" {
		models = parseServiceAllowedModels(string(raw), service)
	}
	sort.Strings(models)
	want := append([]string(nil), expected...)
	sort.Strings(want)
	if strings.Join(models, ",") != strings.Join(want, ",") {
		return Check{Name: name, OK: false, Detail: fmt.Sprintf("got [%s], want [%s]", strings.Join(models, ","), strings.Join(want, ","))}
	}
	return Check{Name: name, OK: true, Detail: "allowlist matches policy"}
}

// parseAllowedModels reads the site-bff allowed_models list from the
// gateway yaml: the block header plus indented "- model" entries.
func parseAllowedModels(conf string) []string {
	var models []string
	inBlock := false
	for _, line := range strings.Split(conf, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "allowed_models:") {
			inBlock = true
			inline := strings.TrimSpace(strings.TrimPrefix(trimmed, "allowed_models:"))
			if inline != "" {
				models = append(models, strings.Trim(inline, "[]\" "))
			}
			continue
		}
		if inBlock {
			if strings.HasPrefix(trimmed, "- ") {
				models = append(models, strings.TrimPrefix(trimmed, "- "))
				continue
			}
			if trimmed != "" {
				inBlock = false
			}
		}
	}
	return models
}

func sqliteCheck(dbPath string, expected []string) Check {
	const name = "sqlite-schema"
	out, err := exec.Command("sqlite3", dbPath, "select name from sqlite_master where type='table' order by name").Output()
	if err != nil {
		return Check{Name: name, OK: false, Detail: "sqlite3 query failed: " + err.Error()}
	}
	var got []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			got = append(got, line)
		}
	}
	present := map[string]bool{}
	for _, t := range got {
		present[t] = true
	}
	var missing []string
	for _, t := range expected {
		if !present[t] {
			missing = append(missing, t)
		}
	}
	if len(missing) > 0 {
		return Check{Name: name, OK: false, Detail: "missing tables: " + strings.Join(missing, ",")}
	}
	return Check{Name: name, OK: true, Detail: fmt.Sprintf("%d tables, %d expected present", len(got), len(expected))}
}

func journalCheck(ctx context.Context, unit, window string, patterns []string) Check {
	name := "journal:" + unit
	if window == "" {
		window = "1h"
	}
	cmdArgs := []string{"--quiet", "-u", unit, "--since", "-" + window, "--no-pager"}
	out, err := exec.CommandContext(ctx, "journalctl", cmdArgs...).Output()
	if err != nil {
		return Check{Name: name, OK: false, Detail: "journalctl failed: " + err.Error()}
	}
	logText := string(out)
	var hits []string
	for _, pat := range patterns {
		if strings.Contains(logText, pat) {
			hits = append(hits, pat)
		}
	}
	if len(hits) > 0 {
		return Check{Name: name, OK: false, Detail: "error patterns hit in last " + window + ": " + strings.Join(hits, ",")}
	}
	return Check{Name: name, OK: true, Detail: fmt.Sprintf("no %d patterns in last %s", len(patterns), window)}
}

func serviceInactiveCheck(svc string) Check {
	name := "service-inactive:" + svc
	out, err := exec.Command("systemctl", "is-active", svc).Output()
	state := strings.TrimSpace(string(out))
	// is-active exits nonzero for inactive states; an unknown/missing unit
	// (empty state or systemctl error) can never be running, which is the
	// property we guard (pgpool2 must never come back).
	if err != nil && state == "" {
		return Check{Name: name, OK: true, Detail: "unit not runnable (systemctl: " + err.Error() + ")"}
	}
	if state == "inactive" || state == "failed" {
		return Check{Name: name, OK: true, Detail: state}
	}
	return Check{Name: name, OK: false, Detail: "service state is " + state + ", must be inactive"}
}

// FormatLine renders the one-line ops summary for journald.
func (r Result) FormatLine() string {
	var failed []string
	for _, c := range r.Checks {
		if !c.OK {
			failed = append(failed, c.Name)
		}
	}
	line := fmt.Sprintf("host=%s checks=%d ok=%v", r.Host, len(r.Checks), r.OK)
	if len(failed) > 0 {
		line += " failed=" + strings.Join(failed, ",")
	}
	return line
}

// parseServiceAllowedModels reads the allowed_models entries belonging to
// the key entry named <service> in the gateway yaml: api_keys is a list of
// items where `name` may sit on the "- name:" line itself or as a nested
// key, and allowed_models may appear before or after it — so the whole
// item block is scanned either way.
func parseServiceAllowedModels(conf, service string) []string {
	lines := strings.Split(conf, "\n")
	// An item starts at a "- " line; the block ends at the next "- " line
	// at the same or lower indent, or any line dedented below the item.
	type item struct {
		indent int
		lines  []string
	}
	var items []item
	cur := -1
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		trimmed := strings.TrimSpace(line)
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if strings.HasPrefix(trimmed, "- ") && (cur < 0 || indent <= items[cur].indent) {
			items = append(items, item{indent: indent, lines: []string{trimmed}})
			cur = len(items) - 1
			continue
		}
		if cur >= 0 && indent > items[cur].indent {
			items[cur].lines = append(items[cur].lines, trimmed)
		} else {
			cur = -1 // top-level key: outside any list item
		}
	}
	for _, it := range items {
		hasName := false
		for _, l := range it.lines {
			l = strings.TrimPrefix(l, "- ")
			if strings.HasPrefix(l, "name:") && strings.TrimSpace(strings.TrimPrefix(l, "name:")) == service {
				hasName = true
				break
			}
		}
		if !hasName {
			continue
		}
		var models []string
		inModels := false
		for _, l := range it.lines {
			// "- allowed_models:" (dash attached to the key) and nested
			// "allowed_models:" are the same yaml construct.
			bare := strings.TrimPrefix(l, "- ")
			if strings.HasPrefix(bare, "allowed_models:") {
				inModels = true
				continue
			}
			if inModels {
				if strings.HasPrefix(l, "- ") {
					models = append(models, bare)
					continue
				}
				if bare != "" {
					inModels = false
				}
			}
		}
		return models
	}
	return nil
}
