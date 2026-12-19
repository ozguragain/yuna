// Package config reads process configuration from the environment.
// It is the only package in the module that calls os.LookupEnv.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	appName                   = "yuna-orchestrator" // pg_stat_activity owner tag
	roleConnectionLimit       = 5
	defaultMaxConns           = 4
	roleStatementTimeout      = 15 * time.Second
	minQueryTimeout           = roleStatementTimeout + time.Second
	minTokenLength            = 16
	defaultSlackMaxTabRows    = 20
	maxSlackTableRows         = 99
	defaultResultCacheTTL     = 30 * time.Minute
	minResultCacheTTL         = 1 * time.Minute
	maxResultCacheTTL         = 4 * time.Hour
	defaultResultCacheRows    = 50
	maxResultCacheRows        = 100
	defaultResultCacheEntries = 256
	minResultCacheEntries     = 16
	maxResultCacheEntries     = 4096
	defaultInlineTimeout      = 8 * time.Second
	minInlineTimeout          = 1 * time.Second
	maxInlineTimeout          = 30 * time.Second
	defaultAdminAddr          = "127.0.0.1:8082"
)

var (
	sslModes = []string{"disable", "allow", "prefer", "require", "verify-ca", "verify-full"}
	piiModes = []string{"redact", "block", "off"}
	llmModes = []string{"self_hosted", "external_api", "fake"}
	localeRe = regexp.MustCompile(`^(?:auto|[a-z]{2}(?:-[A-Za-z0-9]{2,8})*)$`)
)

type Config struct {
	Health   Health
	Postgres Postgres
	Store    Store
	AI       AI
	Slack    Slack
	Query    Query
	Dump     Dump
	PII      PII
	Analysis Analysis
	Admin    Admin
}

// Admin configures the optional, fail-closed loopback Admin Control Plane.
// When Token is empty the admin HTTP listener does not start.
type Admin struct {
	Addr  string
	Token Secret
}

// Enabled reports whether the Admin Control Plane is configured to start.
func (a Admin) Enabled() bool { return a.Token != "" }

// Analysis configures in-memory result caching, thread_turns TTL, inline insight
// timeout, and the zero-egress external LLM result analysis gate.
type Analysis struct {
	LLMMode                     string
	AllowExternalResultAnalysis bool
	CacheTTL                    time.Duration
	CacheMaxRows                int
	CacheMaxEntries             int
	InlineTimeout               time.Duration
}

// LLMEgressAllowed reports whether Go may send PII-redacted result rows and
// statistics to ai-engine POST /v1/analyze.
func (a Analysis) LLMEgressAllowed() bool {
	return a.LLMMode != "external_api" || a.AllowExternalResultAnalysis
}

type PII struct {
	Mode string
}

type Health struct{ Addr string }

type Postgres struct {
	Host, User, Database, SSLMode, AppName string
	Port                                   int
	Password                               Secret
	ConnectTimeout                         time.Duration
	MaxConnections                         int
}

// DSN returns a libpq URL. The result contains the password: never log it.
func (p Postgres) DSN() string {
	query := url.Values{
		"sslmode":          {p.SSLMode},
		"application_name": {p.AppName},
		"connect_timeout":  {strconv.Itoa(int(p.ConnectTimeout / time.Second))},
	}
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(p.User, p.Password.Reveal()),
		Host:     net.JoinHostPort(p.Host, strconv.Itoa(p.Port)),
		Path:     "/" + p.Database,
		RawQuery: query.Encode(),
	}
	return u.String()
}

type Store struct{ Path string }

// Dump is the catalog mirror the engine reads; written by cmd/schemadump.
type Dump struct{ Path string }

type AI struct {
	BaseURL       *url.URL
	Token         Secret
	Timeout       time.Duration
	DefaultLocale string
}

type Slack struct {
	BotToken     Secret // xoxb-, bot token
	AppToken     Secret // xapp-, app-level token with connections:write
	MaxTableRows int    // 1..99; Slack TableBlock allows max 100 rows including header
}

// Enabled reports whether Slack is wired up. Tokens are optional in weeks 1-3,
// so an empty pair must not fail Load, but a half-filled pair must.
func (s Slack) Enabled() bool { return s.BotToken != "" && s.AppToken != "" }

type Query struct {
	Timeout      time.Duration
	MaxRows      int
	MaxCellBytes int
}

// Secret keeps credentials out of fmt output so an accidental %+v cannot leak them.
type Secret string

func (Secret) String() string   { return "[redacted]" }
func (Secret) GoString() string { return "[redacted]" }
func (s Secret) Reveal() string { return string(s) }

func Load() (Config, error) { return load(os.LookupEnv) }

func load(get func(string) (string, bool)) (Config, error) {
	e := &env{get: get}

	adminToken := Secret(strings.TrimSpace(e.str("ADMIN_TOKEN", "")))
	adminAddr := strings.TrimSpace(e.str("ADMIN_ADDR", ""))
	if adminToken != "" && adminAddr == "" {
		adminAddr = defaultAdminAddr
	}

	cfg := Config{
		Health: Health{
			// Loopback only: the compose healthcheck dials it from inside the container.
			Addr: e.str("HEALTH_ADDR", "127.0.0.1:8081"),
		},
		Postgres: Postgres{
			Host:           e.required("PGHOST"),
			Port:           e.int("PGPORT", 5432),
			User:           e.required("PGUSER"),
			Password:       e.secretRequired("PGPASSWORD"),
			Database:       e.required("PGDATABASE"),
			SSLMode:        e.str("PGSSLMODE", "disable"),
			AppName:        appName,
			ConnectTimeout: e.dur("PG_CONNECT_TIMEOUT", 5*time.Second),
			MaxConnections: e.int("PG_MAX_CONNS", defaultMaxConns),
		},
		Store: Store{Path: e.required("SQLITE_PATH")},
		Dump:  Dump{Path: e.str("SCHEMADUMP_PATH", "/data/schema_dump.json")},
		AI: AI{
			BaseURL:       e.url("AI_ENGINE_URL"),
			Token:         e.secretRequired("AI_INTERNAL_TOKEN"),
			Timeout:       e.dur("AI_TIMEOUT", 120*time.Second),
			DefaultLocale: strings.TrimSpace(e.str("DEFAULT_LOCALE", "auto")),
		},
		Slack: Slack{
			BotToken:     e.secret("SLACK_BOT_TOKEN"),
			AppToken:     e.secret("SLACK_APP_TOKEN"),
			MaxTableRows: e.int("SLACK_MAX_TABLE_ROWS", defaultSlackMaxTabRows),
		},
		Query: Query{
			Timeout:      e.dur("QUERY_TIMEOUT", 20*time.Second),
			MaxRows:      e.int("QUERY_MAX_ROWS", 100),
			MaxCellBytes: e.int("QUERY_MAX_CELL_BYTES", 32<<10),
		},
		PII: PII{
			Mode: strings.ToLower(strings.TrimSpace(e.str("PII_MASK_MODE", "redact"))),
		},
		Analysis: Analysis{
			LLMMode:                     strings.ToLower(strings.TrimSpace(e.str("LLM_MODE", "self_hosted"))),
			AllowExternalResultAnalysis: e.bool("ALLOW_EXTERNAL_RESULT_ANALYSIS", false),
			CacheTTL:                    e.dur("RESULT_CACHE_TTL", defaultResultCacheTTL),
			CacheMaxRows:                e.int("RESULT_CACHE_MAX_ROWS", defaultResultCacheRows),
			CacheMaxEntries:             e.int("RESULT_CACHE_MAX_ENTRIES", defaultResultCacheEntries),
			InlineTimeout:               e.dur("INLINE_ANALYZE_TIMEOUT", defaultInlineTimeout),
		},
		Admin: Admin{
			Addr:  adminAddr,
			Token: adminToken,
		},
	}

	if err := errors.Join(e.errs...); err != nil {
		return Config{}, err
	}
	return cfg, cfg.Validate()
}

func (c Config) Validate() error {
	var errs []error
	errs = append(errs, c.Health.validate()...)
	errs = append(errs, c.Postgres.validate()...)
	errs = append(errs, c.AI.validate()...)
	errs = append(errs, c.Slack.validate()...)
	errs = append(errs, c.Query.validate()...)
	errs = append(errs, c.Dump.validate()...)
	errs = append(errs, c.PII.validate()...)
	errs = append(errs, c.Analysis.validate()...)
	errs = append(errs, c.Admin.validate()...)
	return errors.Join(errs...)
}

func (a Admin) validate() []error {
	if a.Token == "" {
		if a.Addr != "" {
			return []error{fmt.Errorf("ADMIN_ADDR: %q requires ADMIN_TOKEN (minimum %d chars)", a.Addr, minTokenLength)}
		}
		return nil
	}
	var errs []error
	if l := len(a.Token); l < minTokenLength {
		errs = append(errs, fmt.Errorf("ADMIN_TOKEN: %d chars: minimum %d (e.g. openssl rand -hex 32)", l, minTokenLength))
	}
	if _, _, err := net.SplitHostPort(a.Addr); err != nil {
		errs = append(errs, fmt.Errorf("ADMIN_ADDR: %q: want host:port", a.Addr))
	}
	return errs
}

func (a Analysis) validate() []error {
	var errs []error
	if !slices.Contains(llmModes, a.LLMMode) {
		errs = append(errs, fmt.Errorf("LLM_MODE: %q: want one of %s", a.LLMMode, strings.Join(llmModes, "|")))
	}
	if a.CacheTTL < minResultCacheTTL || a.CacheTTL > maxResultCacheTTL {
		errs = append(errs, fmt.Errorf("RESULT_CACHE_TTL: %s: want %s..%s", a.CacheTTL, minResultCacheTTL, maxResultCacheTTL))
	}
	if a.CacheMaxRows < 1 || a.CacheMaxRows > maxResultCacheRows {
		errs = append(errs, fmt.Errorf("RESULT_CACHE_MAX_ROWS: %d: want 1..%d", a.CacheMaxRows, maxResultCacheRows))
	}
	if a.CacheMaxEntries < minResultCacheEntries || a.CacheMaxEntries > maxResultCacheEntries {
		errs = append(errs, fmt.Errorf("RESULT_CACHE_MAX_ENTRIES: %d: want %d..%d", a.CacheMaxEntries, minResultCacheEntries, maxResultCacheEntries))
	}
	if a.InlineTimeout < minInlineTimeout || a.InlineTimeout > maxInlineTimeout {
		errs = append(errs, fmt.Errorf("INLINE_ANALYZE_TIMEOUT: %s: want %s..%s", a.InlineTimeout, minInlineTimeout, maxInlineTimeout))
	}
	return errs
}

func (p PII) validate() []error {
	if !slices.Contains(piiModes, p.Mode) {
		return []error{fmt.Errorf("PII_MASK_MODE: %q: want one of %s", p.Mode, strings.Join(piiModes, "|"))}
	}
	return nil
}

func (h Health) validate() []error {
	if _, _, err := net.SplitHostPort(h.Addr); err != nil {
		return []error{fmt.Errorf("HEALTH_ADDR: %q: want host:port", h.Addr)}
	}
	return nil
}

func (p Postgres) validate() []error {
	var errs []error
	if p.User == "postgres" {
		errs = append(errs, errors.New(`PGUSER: "postgres" is the superuser; connect as ai_readonly`))
	}
	if p.Port < 1 || p.Port > 65535 {
		errs = append(errs, fmt.Errorf("PGPORT: %d: out of range", p.Port))
	}
	if !slices.Contains(sslModes, p.SSLMode) {
		errs = append(errs, fmt.Errorf("PGSSLMODE: %q: want one of %s", p.SSLMode, strings.Join(sslModes, "|")))
	}
	if p.ConnectTimeout <= 0 {
		errs = append(errs, fmt.Errorf("PG_CONNECT_TIMEOUT: %s: must be positive", p.ConnectTimeout))
	}
	if p.MaxConnections < 1 || p.MaxConnections > roleConnectionLimit {
		errs = append(errs, fmt.Errorf("PG_MAX_CONNS: %d: want 1..%d (role CONNECTION LIMIT, 04_ai_role.sql)", p.MaxConnections, roleConnectionLimit))
	}
	return errs
}

func (d Dump) validate() []error {
	if strings.TrimSpace(d.Path) == "" {
		return []error{errors.New("SCHEMADUMP_PATH: empty")}
	}
	return nil
}

func (a AI) validate() []error {
	var errs []error
	if a.BaseURL != nil {
		switch {
		case a.BaseURL.Scheme != "http" && a.BaseURL.Scheme != "https":
			errs = append(errs, fmt.Errorf("AI_ENGINE_URL: scheme %q: want http or https", a.BaseURL.Scheme))
		case a.BaseURL.Host == "":
			errs = append(errs, errors.New("AI_ENGINE_URL: missing host"))
		}
		if a.BaseURL.User != nil {
			errs = append(errs, errors.New("AI_ENGINE_URL: credentials in the URL are not allowed"))
		}
	}
	if l := len(a.Token); l < minTokenLength {
		errs = append(errs, fmt.Errorf("AI_INTERNAL_TOKEN: %d chars: minimum %d (e.g. openssl rand -hex 32)", l, minTokenLength))
	}
	if a.Timeout <= 0 {
		errs = append(errs, fmt.Errorf("AI_TIMEOUT: %s: must be positive", a.Timeout))
	}
	if a.DefaultLocale != "" && !localeRe.MatchString(a.DefaultLocale) {
		errs = append(errs, fmt.Errorf("DEFAULT_LOCALE: %q: want 'auto' or BCP-47 tag like 'tr' or 'en'", a.DefaultLocale))
	}
	return errs
}

func (s Slack) validate() []error {
	var errs []error
	bot, app := s.BotToken.Reveal(), s.AppToken.Reveal()
	if (bot == "") != (app == "") {
		errs = append(errs, errors.New("SLACK_BOT_TOKEN and SLACK_APP_TOKEN: set both or neither"))
	}
	if bot != "" && !strings.HasPrefix(bot, "xoxb-") {
		errs = append(errs, errors.New("SLACK_BOT_TOKEN: want xoxb- prefix (xoxp- is a user token and cannot post as the app)"))
	}
	if app != "" && !strings.HasPrefix(app, "xapp-") {
		errs = append(errs, errors.New("SLACK_APP_TOKEN: want xapp- prefix (app-level token with connections:write)"))
	}
	if s.MaxTableRows < 1 || s.MaxTableRows > maxSlackTableRows {
		errs = append(errs, fmt.Errorf("SLACK_MAX_TABLE_ROWS: %d: want 1..%d (Slack TableBlock max 100 rows including header)", s.MaxTableRows, maxSlackTableRows))
	}
	return errs
}

func (q Query) validate() []error {
	var errs []error
	if q.Timeout < minQueryTimeout {
		errs = append(errs, fmt.Errorf("QUERY_TIMEOUT: %s: must exceed the role statement_timeout %s so the SQL error reaches the user", q.Timeout, roleStatementTimeout))
	}
	if q.MaxRows < 1 {
		errs = append(errs, fmt.Errorf("QUERY_MAX_ROWS: %d: must be positive", q.MaxRows))
	}
	if q.MaxCellBytes < 1 {
		errs = append(errs, fmt.Errorf("QUERY_MAX_CELL_BYTES: %d: must be positive", q.MaxCellBytes))
	}
	return errs
}

type env struct {
	get  func(string) (string, bool)
	errs []error
}

// str treats an empty value as unset: compose renders absent vars as "".
func (e *env) str(key, def string) string {
	if v, ok := e.get(key); ok && v != "" {
		return v
	}
	return def
}

func (e *env) required(key string) string {
	v, ok := e.get(key)
	if !ok || strings.TrimSpace(v) == "" {
		e.errs = append(e.errs, fmt.Errorf("%s: required", key))
		return ""
	}
	return v
}

func (e *env) secret(key string) Secret { return Secret(e.str(key, "")) }

func (e *env) secretRequired(key string) Secret { return Secret(e.required(key)) }

func (e *env) int(key string, def int) int {
	raw := e.str(key, "")
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		e.errs = append(e.errs, fmt.Errorf("%s: %q: not an integer", key, raw))
		return def
	}
	return n
}

func (e *env) dur(key string, def time.Duration) time.Duration {
	raw := e.str(key, "")
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		e.errs = append(e.errs, fmt.Errorf("%s: %q: not a duration like 15s", key, raw))
		return def
	}
	return d
}

func (e *env) bool(key string, def bool) bool {
	raw := strings.ToLower(strings.TrimSpace(e.str(key, "")))
	if raw == "" {
		return def
	}
	switch raw {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		e.errs = append(e.errs, fmt.Errorf("%s: %q: expected boolean (true/false)", key, raw))
		return def
	}
}

func (e *env) url(key string) *url.URL {
	raw := e.required(key)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		e.errs = append(e.errs, fmt.Errorf("%s: %q: %v", key, raw, err))
		return nil
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u
}
