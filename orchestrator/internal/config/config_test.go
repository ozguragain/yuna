package config

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
)

// validEnv mirrors what docker-compose passes to the orchestrator with Slack off.
func validEnv() map[string]string {
	return map[string]string{
		"PGHOST":            "postgres",
		"PGUSER":            "ai_readonly",
		"PGPASSWORD":        "pw-from-compose",
		"PGDATABASE":        "company",
		"SQLITE_PATH":       "/var/lib/orchestrator/state.db",
		"AI_ENGINE_URL":     "http://ai-engine:8000",
		"AI_INTERNAL_TOKEN": strings.Repeat("k", 32),
	}
}

func loadFrom(t *testing.T, values map[string]string) (Config, error) {
	t.Helper()
	return load(func(key string) (string, bool) {
		v, ok := values[key]
		return v, ok
	})
}

func mustLoad(t *testing.T, values map[string]string) Config {
	t.Helper()
	cfg, err := loadFrom(t, values)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	return cfg
}

func mustFail(t *testing.T, values map[string]string) string {
	t.Helper()
	_, err := loadFrom(t, values)
	if err == nil {
		t.Fatal("want error, got nil")
	}
	return err.Error()
}

func TestDefaults(t *testing.T) {
	cfg := mustLoad(t, validEnv())

	if got, want := cfg.Health.Addr, "127.0.0.1:8081"; got != want {
		t.Errorf("Health.Addr = %q, want %q", got, want)
	}
	if got, want := cfg.Postgres.Port, 5432; got != want {
		t.Errorf("Postgres.Port = %d, want %d", got, want)
	}
	if got, want := cfg.Postgres.SSLMode, "disable"; got != want {
		t.Errorf("Postgres.SSLMode = %q, want %q", got, want)
	}
	if got, want := cfg.Postgres.AppName, appName; got != want {
		t.Errorf("Postgres.AppName = %q, want %q", got, want)
	}
	if got, want := cfg.Postgres.ConnectTimeout, 5*time.Second; got != want {
		t.Errorf("Postgres.ConnectTimeout = %s, want %s", got, want)
	}
	if got, want := cfg.Postgres.MaxConnections, defaultMaxConns; got != want {
		t.Errorf("Postgres.MaxConnections = %d, want %d", got, want)
	}
	if cfg.Postgres.MaxConnections > roleConnectionLimit {
		t.Errorf("default MaxConnections %d exceeds role limit %d", cfg.Postgres.MaxConnections, roleConnectionLimit)
	}
	if got, want := cfg.AI.Timeout, 120*time.Second; got != want {
		t.Errorf("AI.Timeout = %s, want %s", got, want)
	}
	if got, want := cfg.Query.Timeout, 20*time.Second; got != want {
		t.Errorf("Query.Timeout = %s, want %s", got, want)
	}
	if got, want := cfg.Query.MaxRows, 100; got != want {
		t.Errorf("Query.MaxRows = %d, want %d", got, want)
	}
	if got, want := cfg.Query.MaxCellBytes, 32<<10; got != want {
		t.Errorf("Query.MaxCellBytes = %d, want %d", got, want)
	}
	if cfg.Slack.Enabled() {
		t.Error("Slack.Enabled() = true, want false without tokens")
	}
	if got, want := cfg.Slack.MaxTableRows, defaultSlackMaxTabRows; got != want {
		t.Errorf("Slack.MaxTableRows = %d, want %d", got, want)
	}
	if got, want := cfg.PII.Mode, "redact"; got != want {
		t.Errorf("PII.Mode = %q, want %q", got, want)
	}
}

func TestEmptyValueUsesDefault(t *testing.T) {
	values := validEnv()
	values["PGSSLMODE"] = ""
	if got, want := mustLoad(t, values).Postgres.SSLMode, "disable"; got != want {
		t.Errorf("Postgres.SSLMode = %q, want %q", got, want)
	}
}

func TestReportsEveryMissingVar(t *testing.T) {
	msg := mustFail(t, map[string]string{})
	for _, key := range []string{"PGHOST", "PGUSER", "PGPASSWORD", "PGDATABASE", "SQLITE_PATH", "AI_ENGINE_URL", "AI_INTERNAL_TOKEN"} {
		if !strings.Contains(msg, key+": required") {
			t.Errorf("error does not report %s:\n%s", key, msg)
		}
	}
}

func TestInvalidValue(t *testing.T) {
	tests := []struct {
		key, value, want string
	}{
		{"PGPORT", "abc", "not an integer"},
		{"PGPORT", "70000", "out of range"},
		{"PGSSLMODE", "disabled", "PGSSLMODE"},
		{"PG_MAX_CONNS", "6", "PG_MAX_CONNS"},
		{"PG_MAX_CONNS", "0", "PG_MAX_CONNS"},
		{"PG_CONNECT_TIMEOUT", "5", "not a duration"},
		{"HEALTH_ADDR", "127.0.0.1", "host:port"},
		{"AI_ENGINE_URL", "ftp://ai-engine", "http or https"},
		{"AI_ENGINE_URL", "http://user:pw@ai-engine:8000", "credentials"},
		{"AI_INTERNAL_TOKEN", "short", "minimum 16"},
		{"AI_TIMEOUT", "0s", "AI_TIMEOUT"},
		{"QUERY_TIMEOUT", "15s", "QUERY_TIMEOUT"},
		{"QUERY_MAX_ROWS", "0", "QUERY_MAX_ROWS"},
		{"QUERY_MAX_CELL_BYTES", "0", "QUERY_MAX_CELL_BYTES"},
		{"SLACK_MAX_TABLE_ROWS", "0", "SLACK_MAX_TABLE_ROWS"},
		{"SLACK_MAX_TABLE_ROWS", "100", "SLACK_MAX_TABLE_ROWS"},
		{"SLACK_MAX_TABLE_ROWS", "abc", "not an integer"},
		{"PII_MASK_MODE", "mask", "PII_MASK_MODE"},
	}
	for _, tc := range tests {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			values := validEnv()
			values[tc.key] = tc.value
			if msg := mustFail(t, values); !strings.Contains(msg, tc.want) {
				t.Errorf("error %q does not contain %q", msg, tc.want)
			}
		})
	}
}

func TestSuperuserRejected(t *testing.T) {
	values := validEnv()
	values["PGUSER"] = "postgres"
	if msg := mustFail(t, values); !strings.Contains(msg, "ai_readonly") {
		t.Errorf("error %q does not mention ai_readonly", msg)
	}
}

func TestSlackAllOrNothing(t *testing.T) {
	for _, only := range []string{"SLACK_BOT_TOKEN", "SLACK_APP_TOKEN"} {
		t.Run(only, func(t *testing.T) {
			values := validEnv()
			values[only] = "xoxb-or-xapp-placeholder"
			if msg := mustFail(t, values); !strings.Contains(msg, "set both or neither") {
				t.Errorf("error %q does not require both tokens", msg)
			}
		})
	}
}

func TestSlackTokenPrefix(t *testing.T) {
	values := validEnv()
	values["SLACK_BOT_TOKEN"] = "xapp-wrong-slot"
	values["SLACK_APP_TOKEN"] = "xapp-ok"
	if msg := mustFail(t, values); !strings.Contains(msg, "xoxb-") {
		t.Errorf("error %q does not hint xoxb-", msg)
	}

	values = validEnv()
	values["SLACK_BOT_TOKEN"] = "xoxb-ok"
	values["SLACK_APP_TOKEN"] = "xoxp-wrong-slot"
	if msg := mustFail(t, values); !strings.Contains(msg, "xapp-") {
		t.Errorf("error %q does not hint xapp-", msg)
	}

	values["SLACK_APP_TOKEN"] = "xapp-ok"
	if !mustLoad(t, values).Slack.Enabled() {
		t.Error("Slack.Enabled() = false with both tokens set")
	}
}

func TestSecretRedaction(t *testing.T) {
	cfg := mustLoad(t, validEnv())
	const password, token = "pw-from-compose", "kkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkk"

	printed := fmt.Sprintf("%+v %#v %s %q", cfg, cfg, cfg.Postgres.Password, cfg.AI.Token)
	if strings.Contains(printed, password) {
		t.Errorf("formatted config leaks the password: %s", printed)
	}
	if strings.Contains(printed, token) {
		t.Errorf("formatted config leaks the token: %s", printed)
	}
	if got := cfg.Postgres.Password.Reveal(); got != password {
		t.Errorf("Reveal() = %q, want %q", got, password)
	}
}

func TestDSN(t *testing.T) {
	cfg := mustLoad(t, validEnv())

	u, err := url.Parse(cfg.Postgres.DSN())
	if err != nil {
		t.Fatalf("DSN is not a URL: %v", err)
	}
	if got, want := u.Scheme, "postgres"; got != want {
		t.Errorf("scheme = %q, want %q", got, want)
	}
	if got, want := u.Host, "postgres:5432"; got != want {
		t.Errorf("host = %q, want %q", got, want)
	}
	if got, want := u.Path, "/company"; got != want {
		t.Errorf("path = %q, want %q", got, want)
	}
	if pw, ok := u.User.Password(); !ok || pw != "pw-from-compose" {
		t.Errorf("password = %q, %v; want it present so pgx can authenticate", pw, ok)
	}
	query := u.Query()
	if got, want := query.Get("sslmode"), "disable"; got != want {
		t.Errorf("sslmode = %q, want %q", got, want)
	}
	if got, want := query.Get("application_name"), appName; got != want {
		t.Errorf("application_name = %q, want %q", got, want)
	}
	if got, want := query.Get("connect_timeout"), "5"; got != want {
		t.Errorf("connect_timeout = %q, want %q", got, want)
	}
}

func TestLoadReadsOSEnv(t *testing.T) {
	for key, value := range validEnv() {
		t.Setenv(key, value)
	}
	t.Setenv("HEALTH_ADDR", "127.0.0.1:9999")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, want := cfg.Health.Addr, "127.0.0.1:9999"; got != want {
		t.Errorf("Health.Addr = %q, want %q", got, want)
	}
}

func TestAnalysisConfigAndEgressGate(t *testing.T) {
	cfg := mustLoad(t, validEnv())
	if got, want := cfg.Analysis.LLMMode, "self_hosted"; got != want {
		t.Errorf("LLMMode = %q, want %q", got, want)
	}
	if cfg.Analysis.AllowExternalResultAnalysis {
		t.Error("AllowExternalResultAnalysis default = true, want false")
	}
	if !cfg.Analysis.LLMEgressAllowed() {
		t.Error("self_hosted must allow local result analysis")
	}
	if got, want := cfg.Analysis.CacheTTL, defaultResultCacheTTL; got != want {
		t.Errorf("CacheTTL = %s, want %s", got, want)
	}
	if got, want := cfg.Analysis.CacheMaxRows, defaultResultCacheRows; got != want {
		t.Errorf("CacheMaxRows = %d, want %d", got, want)
	}
	if got, want := cfg.Analysis.CacheMaxEntries, defaultResultCacheEntries; got != want {
		t.Errorf("CacheMaxEntries = %d, want %d", got, want)
	}
	if got, want := cfg.Analysis.InlineTimeout, defaultInlineTimeout; got != want {
		t.Errorf("InlineTimeout = %s, want %s", got, want)
	}

	// external_api defaults to zero-egress (false).
	extOff := validEnv()
	extOff["LLM_MODE"] = "external_api"
	if mustLoad(t, extOff).Analysis.LLMEgressAllowed() {
		t.Error("external_api without opt-in must disallow LLM egress")
	}

	// external_api with explicit opt-in allows demo analysis.
	extOn := validEnv()
	extOn["LLM_MODE"] = "external_api"
	extOn["ALLOW_EXTERNAL_RESULT_ANALYSIS"] = "true"
	if !mustLoad(t, extOn).Analysis.LLMEgressAllowed() {
		t.Error("external_api with ALLOW_EXTERNAL_RESULT_ANALYSIS=true must allow egress")
	}

	badCases := []struct {
		key, val, want string
	}{
		{"LLM_MODE", "openai", "LLM_MODE"},
		{"ALLOW_EXTERNAL_RESULT_ANALYSIS", "maybe", "expected boolean"},
		{"RESULT_CACHE_TTL", "10s", "RESULT_CACHE_TTL"},
		{"RESULT_CACHE_MAX_ROWS", "500", "RESULT_CACHE_MAX_ROWS"},
		{"RESULT_CACHE_MAX_ENTRIES", "4", "RESULT_CACHE_MAX_ENTRIES"},
		{"INLINE_ANALYZE_TIMEOUT", "60s", "INLINE_ANALYZE_TIMEOUT"},
	}
	for _, tc := range badCases {
		vals := validEnv()
		vals[tc.key] = tc.val
		if msg := mustFail(t, vals); !strings.Contains(msg, tc.want) {
			t.Errorf("%s=%q: error %q does not contain %q", tc.key, tc.val, msg, tc.want)
		}
	}
}

func TestAdminConfigFailClosedAndValidation(t *testing.T) {
	// Default: fail-closed (disabled when ADMIN_TOKEN is unset).
	cfg := mustLoad(t, validEnv())
	if cfg.Admin.Enabled() {
		t.Error("Admin.Enabled() = true, want false without ADMIN_TOKEN")
	}
	if cfg.Admin.Addr != "" {
		t.Errorf("Admin.Addr = %q, want empty when disabled", cfg.Admin.Addr)
	}

	// ADMIN_ADDR without ADMIN_TOKEN must fail fast.
	addrOnly := validEnv()
	addrOnly["ADMIN_ADDR"] = "127.0.0.1:8082"
	if msg := mustFail(t, addrOnly); !strings.Contains(msg, "requires ADMIN_TOKEN") {
		t.Errorf("ADMIN_ADDR without token: error %q does not mention requires ADMIN_TOKEN", msg)
	}

	// Short ADMIN_TOKEN must fail fast.
	shortTok := validEnv()
	shortTok["ADMIN_TOKEN"] = "too-short"
	if msg := mustFail(t, shortTok); !strings.Contains(msg, "minimum 16") {
		t.Errorf("short ADMIN_TOKEN: error %q does not mention minimum 16", msg)
	}

	// Valid ADMIN_TOKEN defaults ADMIN_ADDR to loopback 127.0.0.1:8082.
	tokOnly := validEnv()
	tokOnly["ADMIN_TOKEN"] = strings.Repeat("a", 32)
	cfgTok := mustLoad(t, tokOnly)
	if !cfgTok.Admin.Enabled() {
		t.Error("Admin.Enabled() = false with valid ADMIN_TOKEN")
	}
	if got, want := cfgTok.Admin.Addr, defaultAdminAddr; got != want {
		t.Errorf("Admin.Addr = %q, want %q", got, want)
	}
	if printed := fmt.Sprintf("%+v %#v %s", cfgTok, cfgTok, cfgTok.Admin.Token); strings.Contains(printed, strings.Repeat("a", 32)) {
		t.Errorf("formatted config leaks ADMIN_TOKEN: %s", printed)
	}

	// Explicit valid ADMIN_ADDR + ADMIN_TOKEN.
	explicit := validEnv()
	explicit["ADMIN_TOKEN"] = strings.Repeat("b", 32)
	explicit["ADMIN_ADDR"] = "0.0.0.0:8082"
	if got, want := mustLoad(t, explicit).Admin.Addr, "0.0.0.0:8082"; got != want {
		t.Errorf("Admin.Addr = %q, want %q", got, want)
	}

	// Invalid ADMIN_ADDR with valid token must fail.
	badAddr := validEnv()
	badAddr["ADMIN_TOKEN"] = strings.Repeat("c", 32)
	badAddr["ADMIN_ADDR"] = "not-a-host-port"
	if msg := mustFail(t, badAddr); !strings.Contains(msg, "host:port") {
		t.Errorf("invalid ADMIN_ADDR: error %q does not mention host:port", msg)
	}
}

func TestDefaultLocaleValidation(t *testing.T) {
	if got := mustLoad(t, validEnv()).AI.DefaultLocale; got != "auto" {
		t.Fatalf("default DEFAULT_LOCALE = %q, want auto", got)
	}
	for _, valid := range []string{"auto", "tr", "en", "en-US", "de"} {
		e := validEnv()
		e["DEFAULT_LOCALE"] = valid
		if got := mustLoad(t, e).AI.DefaultLocale; got != valid {
			t.Errorf("DEFAULT_LOCALE=%q -> %q", valid, got)
		}
	}
	bad := validEnv()
	bad["DEFAULT_LOCALE"] = "Turkish"
	if msg := mustFail(t, bad); !strings.Contains(msg, "DEFAULT_LOCALE") {
		t.Errorf("invalid DEFAULT_LOCALE error = %q, want mention of DEFAULT_LOCALE", msg)
	}
}
