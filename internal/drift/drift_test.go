package drift

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSplitCSV(t *testing.T) {
	if got := splitCSV(" a , b,,"); strings.Join(got, "|") != "a|b" {
		t.Fatalf("splitCSV wrong: %q", got)
	}
	if splitCSV("") != nil {
		t.Fatal("empty must be nil")
	}
}

func TestPortCheckMissingListener(t *testing.T) {
	c := portCheck(context.Background(), "1")
	if c.OK {
		t.Fatal("port 1 must not be listening")
	}
	if !strings.HasPrefix(c.Name, "port:") {
		t.Fatalf("name wrong: %s", c.Name)
	}
}

func TestEnvironCheckMissingVar(t *testing.T) {
	if _, err := findMainPID("fusion-ops-drift-test-nonexistent-unit"); err == nil {
		t.Fatal("unknown unit must error")
	}
}

func TestKeyHashCheck(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a")
	b := filepath.Join(dir, "b")
	if err := os.WriteFile(a, []byte("secret-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte("secret-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := keyHashCheck(a, b)
	if !c.OK {
		t.Fatalf("same values must match: %s", c.Detail)
	}
	if strings.Contains(c.Detail, "secret") {
		t.Fatal("key values must never appear in detail")
	}
	if err := os.WriteFile(b, []byte("other-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c = keyHashCheck(a, b)
	if c.OK {
		t.Fatal("different values must mismatch")
	}
	c = keyHashCheck(a, filepath.Join(dir, "missing"))
	if c.OK {
		t.Fatal("missing file must fail")
	}
}

func TestParseAllowedModels(t *testing.T) {
	conf := `
site_bff:
  allowed_models:
    - glm-5
  other: x
site_bff2:
  allowed_models: ["glm-5"]
`
	got := parseAllowedModels(conf)
	if len(got) != 2 || got[0] != "glm-5" || got[1] != "glm-5" {
		t.Fatalf("parse wrong: %q", got)
	}
}

func TestAllowedModelsCheckDrift(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "gw.yaml")
	if err := os.WriteFile(cfgPath, []byte("site_bff:\n  allowed_models:\n    - glm-5\n    - glm-4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := allowedModelsCheck(cfgPath, "", []string{"glm-5"})
	if c.OK {
		t.Fatal("wildcard drift must fail")
	}
	if !strings.Contains(c.Detail, "glm-4") {
		t.Fatalf("detail must name the drift: %s", c.Detail)
	}
	if err := os.WriteFile(cfgPath, []byte("site_bff:\n  allowed_models:\n    - glm-5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c := allowedModelsCheck(cfgPath, "", []string{"glm-5"}); !c.OK {
		t.Fatalf("match must pass: %s", c.Detail)
	}
}

func TestSQLiteCheckMissingTable(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 binary not available")
	}
	dir := t.TempDir()
	db := filepath.Join(dir, "t.db")
	if out, err := exec.Command("sqlite3", db, "create table office_docs (id integer)").CombinedOutput(); err != nil {
		t.Fatalf("create table: %v %s", err, out)
	}
	c := sqliteCheck(db, []string{"office_docs"})
	if !c.OK {
		t.Fatalf("existing table must pass: %s", c.Detail)
	}
	c = sqliteCheck(db, []string{"office_docs", "office_chats"})
	if c.OK || !strings.Contains(c.Detail, "office_chats") {
		t.Fatalf("missing table must fail: %+v", c)
	}
}

func TestJournalCheckWindowParsing(t *testing.T) {
	c := journalCheck(context.Background(), "no-such-unit-xyz", "5m", []string{"SqliteError"})
	if c.OK {
		t.Fatal("unknown unit must fail")
	}
}

func TestServiceInactiveCheck(t *testing.T) {
	c := serviceInactiveCheck("fusion-ops-drift-nonexistent-unit")
	if !c.OK {
		t.Fatalf("nonexistent unit reports inactive: %+v", c)
	}
}

func TestResultFormatLine(t *testing.T) {
	r := Run(context.Background(), Config{Host: "cn", Ports: []string{"1"}})
	if r.OK {
		t.Fatal("failed port must set ok=false")
	}
	if !strings.Contains(r.FormatLine(), "host=cn") || !strings.Contains(r.FormatLine(), "failed=port:1") {
		t.Fatalf("line wrong: %s", r.FormatLine())
	}
	if r.TS.After(time.Now()) {
		t.Fatal("ts must be now")
	}
}

func TestParseServiceAllowedModelsScoped(t *testing.T) {
	conf := `services:
  - name: office-bff
    allowed_models:
      - glm-4
  - name: site-bff
    allowed_models:
      - glm-5
`
	if got := parseServiceAllowedModels(conf, "site-bff"); len(got) != 1 || got[0] != "glm-5" {
		t.Fatalf("scoped parse wrong: %q", got)
	}
	if got := parseServiceAllowedModels(conf, "office-bff"); len(got) != 1 || got[0] != "glm-4" {
		t.Fatalf("scoped parse wrong: %q", got)
	}
	if got := parseServiceAllowedModels(conf, "missing"); got != nil {
		t.Fatalf("missing service must be nil: %q", got)
	}
}

func TestAllowedModelsCheckServiceScoped(t *testing.T) {
	conf := "services:\n  - name: office-bff\n    allowed_models:\n      - glm-4\n  - name: site-bff\n    allowed_models:\n      - glm-5\n"
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "gw.yaml")
	if err := os.WriteFile(cfgPath, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	// site-bff is correct; office-bff drifted. Scoped check must pass.
	if c := allowedModelsCheck(cfgPath, "site-bff", []string{"glm-5"}); !c.OK {
		t.Fatalf("scoped match must pass: %s", c.Detail)
	}
	if c := allowedModelsCheck(cfgPath, "office-bff", []string{"glm-5"}); c.OK {
		t.Fatal("office-bff drift must fail")
	}
}
