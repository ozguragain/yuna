package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ozguragain/yuna/orchestrator/internal/ai"
	"github.com/ozguragain/yuna/orchestrator/internal/config"
	"github.com/ozguragain/yuna/orchestrator/internal/resultcache"
	yunaslack "github.com/ozguragain/yuna/orchestrator/internal/slack"
	"github.com/ozguragain/yuna/orchestrator/internal/store"
)

const testAdminToken = "test-admin-token-0123456789abcdef"

type fakeAI struct {
	health        ai.HealthStatus
	healthErr     error
	feedback      ai.FeedbackListResponse
	feedbackErr   error
	deleteRes     ai.FeedbackDeleteResponse
	deleteErr     error
	deleteCalled  bool
	deletedIDs    []string
	schema        ai.SchemaResponse
	schemaErr     error
	lastOriginReq string
}

func (f *fakeAI) Health(context.Context) (ai.HealthStatus, error) {
	if f.healthErr != nil {
		return ai.HealthStatus{}, f.healthErr
	}
	return f.health, nil
}

func (f *fakeAI) ListFeedback(_ context.Context, origin string) (ai.FeedbackListResponse, error) {
	f.lastOriginReq = origin
	if f.feedbackErr != nil {
		return ai.FeedbackListResponse{}, f.feedbackErr
	}
	return f.feedback, nil
}

func (f *fakeAI) DeleteFeedback(_ context.Context, exampleID string) (ai.FeedbackDeleteResponse, error) {
	f.deleteCalled = true
	f.deletedIDs = append(f.deletedIDs, exampleID)
	if f.deleteErr != nil {
		return ai.FeedbackDeleteResponse{}, f.deleteErr
	}
	if f.deleteRes.ExampleID != "" {
		return f.deleteRes, nil
	}
	return ai.FeedbackDeleteResponse{Deleted: true, ExampleID: exampleID}, nil
}

func (f *fakeAI) Schema(context.Context) (ai.SchemaResponse, error) {
	if f.schemaErr != nil {
		return ai.SchemaResponse{}, f.schemaErr
	}
	return f.schema, nil
}

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func newTestServer(t *testing.T, st Store, aiClient AIClient, logBuf *bytes.Buffer) http.Handler {
	t.Helper()
	start := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	return NewHandler(Dependencies{
		Token: config.Secret(testAdminToken),
		Store: st,
		AI:    aiClient,
		Probe: func(context.Context) OrchestratorHealth {
			return OrchestratorHealth{
				SlackState:       "up",
				SlackConnections: 2,
				SlackSnapshots: []yunaslack.Snapshot{
					{Name: "conn-1", Online: true, Hello: 1},
					{Name: "conn-2", Online: true, Hello: 1},
				},
				PostgresState: "up",
			}
		},
		CacheStats: func(time.Time) resultcache.StatsSnapshot {
			return resultcache.StatsSnapshot{
				ActiveEntries: 3,
				ActiveThreads: 2,
				TTLSeconds:    1800,
				MaxRows:       50,
				MaxEntries:    256,
			}
		},
		Policy: PolicyInfo{
			PIIMaskMode:                 "redact",
			LLMMode:                     "external_api",
			AllowExternalResultAnalysis: false,
			LLMEgressAllowed:            false,
		},
		StartedAt: start,
		Now:       func() time.Time { return start.Add(42 * time.Second) },
		AuditLog:  logBuf,
	})
}

func doRec(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func assertSecurityHeaders(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
		t.Errorf("X-Frame-Options = %q, want DENY", got)
	}
	if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Errorf("Referrer-Policy = %q, want no-referrer", got)
	}
}

func TestAdminShellZeroSensitiveDataAndPerRequestCSPNonce(t *testing.T) {
	st := newTestStore(t)
	var logBuf bytes.Buffer
	h := newTestServer(t, st, &fakeAI{}, &logBuf)

	// Root redirects to /admin with security headers.
	redir := doRec(h, httptest.NewRequest(http.MethodGet, "/", nil))
	if redir.Code != http.StatusFound || redir.Header().Get("Location") != "/admin" {
		t.Fatalf("GET / = %d loc=%q, want 302 /admin", redir.Code, redir.Header().Get("Location"))
	}
	assertSecurityHeaders(t, redir)

	// Two requests to GET /admin must get distinct CSP nonces and zero sensitive data.
	r1 := doRec(h, httptest.NewRequest(http.MethodGet, "/admin", nil))
	r2 := doRec(h, httptest.NewRequest(http.MethodGet, "/admin", nil))

	if r1.Code != http.StatusOK || r2.Code != http.StatusOK {
		t.Fatalf("GET /admin statuses = %d, %d; want 200", r1.Code, r2.Code)
	}
	assertSecurityHeaders(t, r1)

	csp1 := r1.Header().Get("Content-Security-Policy")
	csp2 := r2.Header().Get("Content-Security-Policy")
	nonceRE := regexp.MustCompile(`script-src 'nonce-([^']+)'`)
	m1 := nonceRE.FindStringSubmatch(csp1)
	m2 := nonceRE.FindStringSubmatch(csp2)
	if len(m1) != 2 || len(m2) != 2 {
		t.Fatalf("missing CSP script nonce: csp1=%q csp2=%q", csp1, csp2)
	}
	if m1[1] == m2[1] {
		t.Fatalf("CSP nonce reused across requests: %q", m1[1])
	}
	body1 := r1.Body.String()
	if strings.Contains(body1, cspNoncePlaceholder) {
		t.Fatal("unreplaced CSP nonce placeholder in HTML")
	}
	if !strings.Contains(body1, `nonce="`+m1[1]+`"`) {
		t.Fatalf("HTML does not contain CSP nonce %q", m1[1])
	}
	if strings.Contains(body1, testAdminToken) {
		t.Fatal("admin token leaked into static HTML shell")
	}

	// Exact strict CSP contract (no unsafe-inline, no external origins).
	wantCSP := fmt.Sprintf(
		"default-src 'none'; script-src 'nonce-%s'; style-src 'nonce-%s'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'",
		m1[1], m1[1],
	)
	if csp1 != wantCSP {
		t.Fatalf("CSP = %q, want %q", csp1, wantCSP)
	}

	// Strict air-gapped, XSS-safe, CSP-compliant UI HTML contract.
	forbiddenPatterns := []struct {
		name string
		re   *regexp.Regexp
	}{
		{"innerHTML/outerHTML/insertAdjacentHTML", regexp.MustCompile(`(?i)\b(?:innerHTML|outerHTML|insertAdjacentHTML)\b`)},
		{"inline event handler attribute", regexp.MustCompile(`(?i)\bon(?:click|change|submit|input|load|error|keydown)\s*=`)},
		{"inline HTML style attribute", regexp.MustCompile(`(?i)\sstyle\s*=`)},
		{"DOM .style mutation", regexp.MustCompile(`\.style\.[a-zA-Z]`)},
		{"external stylesheet or script", regexp.MustCompile(`(?i)<(?:link\b|script[^>]+src=)`)},
		{"em dash in UI copy", regexp.MustCompile(`—`)},
	}
	for _, pat := range forbiddenPatterns {
		if pat.re.MatchString(body1) {
			t.Errorf("admin UI HTML violated %s", pat.name)
		}
	}
	for _, want := range []string{"Health", "Audit", "Published Reports", "Feedback &amp; Schema", "Token Temizle", "sessionStorage"} {
		if !strings.Contains(body1, want) {
			t.Errorf("admin UI HTML missing expected UI element %q", want)
		}
	}
}

func TestBearerAuthAndQueryTokenRejection(t *testing.T) {
	st := newTestStore(t)
	var logBuf bytes.Buffer
	h := newTestServer(t, st, &fakeAI{
		health: ai.HealthStatus{Status: "ok", DumpFingerprint: "sha256:fp1"},
	}, &logBuf)

	endpoints := []struct {
		method, path string
	}{
		{http.MethodGet, "/admin/v1/health"},
		{http.MethodGet, "/admin/v1/audit"},
		{http.MethodGet, "/admin/v1/published"},
		{http.MethodGet, "/admin/v1/feedback"},
		{http.MethodDelete, "/admin/v1/feedback/ex_fb01"},
		{http.MethodGet, "/admin/v1/schema"},
	}

	for _, ep := range endpoints {
		// Missing token.
		rec := doRec(h, httptest.NewRequest(ep.method, ep.path, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without auth = %d, want 401", ep.method, ep.path, rec.Code)
		}
		assertSecurityHeaders(t, rec)
		if !strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("%s %s missing WWW-Authenticate Bearer", ep.method, ep.path)
		}

		// Wrong bearer token.
		reqBad := httptest.NewRequest(ep.method, ep.path, nil)
		reqBad.Header.Set("Authorization", "Bearer wrong-token-0000000000000000")
		if rec := doRec(h, reqBad); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s wrong token = %d, want 401", ep.method, ep.path, rec.Code)
		}

		// Query token must be rejected even if Authorization header is also set.
		reqQuery := httptest.NewRequest(ep.method, ep.path+"?token="+testAdminToken, nil)
		reqQuery.Header.Set("Authorization", "Bearer "+testAdminToken)
		if rec := doRec(h, reqQuery); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s query token = %d, want 401", ep.method, ep.path, rec.Code)
		}
	}
}

func TestLoopbackOriginGuard(t *testing.T) {
	st := newTestStore(t)
	var logBuf bytes.Buffer
	h := newTestServer(t, st, &fakeAI{
		health: ai.HealthStatus{Status: "ok"},
	}, &logBuf)

	blocked := []string{
		"https://evil.example",
		"http://127.0.0.1.evil.com",
		"http://localhost.attacker.io:8082",
		"null",
		"file://",
		"http://user@127.0.0.1:8082",
	}
	for _, origin := range blocked {
		req := httptest.NewRequest(http.MethodGet, "/admin/v1/health", nil)
		req.Header.Set("Authorization", "Bearer "+testAdminToken)
		req.Header.Set("Origin", origin)
		rec := doRec(h, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("Origin %q status = %d, want 403", origin, rec.Code)
		}
		assertSecurityHeaders(t, rec)
	}

	allowed := []string{
		"http://127.0.0.1:8082",
		"http://localhost:8082",
		"http://[::1]:8082",
	}
	for _, origin := range allowed {
		req := httptest.NewRequest(http.MethodGet, "/admin/v1/health", nil)
		req.Header.Set("Authorization", "Bearer "+testAdminToken)
		req.Header.Set("Origin", origin)
		rec := doRec(h, req)
		if rec.Code != http.StatusOK {
			t.Errorf("Origin %q status = %d, want 200", origin, rec.Code)
		}
		if rec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("unexpected CORS wildcard/header for %q", origin)
		}
	}
}

func TestHealthEndpointUpAndDegradedWhenAIEngineDown(t *testing.T) {
	st := newTestStore(t)
	var logBuf bytes.Buffer

	// Case 1: ai-engine up.
	hUp := newTestServer(t, st, &fakeAI{
		health: ai.HealthStatus{
			Status:                "ok",
			Chroma:                "up",
			RetrievalMode:         "full",
			EmbedModel:            "intfloat/multilingual-e5-small",
			DumpFingerprint:       "sha256:abc",
			DumpTables:            14,
			LLM:                   "up",
			LLMMode:               "external_api",
			ResultAnalysisEnabled: false,
		},
	}, &logBuf)

	req := httptest.NewRequest(http.MethodGet, "/admin/v1/health", nil)
	req.Header.Set("Authorization", "Bearer "+testAdminToken)
	rec := doRec(hUp, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("health up status = %d, body=%s", rec.Code, rec.Body.String())
	}
	assertSecurityHeaders(t, rec)

	var body healthPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode health: %v", err)
	}
	if body.Status != "ok" || body.UptimeSec != 42 || body.Orchestrator.SlackConnections != 2 {
		t.Fatalf("unexpected health payload: %+v", body)
	}
	if body.Cache.ActiveEntries != 3 || body.Policy.LLMEgressAllowed || body.AIEngine.DumpTables != 14 {
		t.Fatalf("unexpected cache/policy/ai: %+v", body)
	}
	if body.Summary.SchemaVersion != 3 {
		t.Fatalf("Summary.SchemaVersion = %d, want 3", body.Summary.SchemaVersion)
	}

	// Case 2: ai-engine unreachable -> must stay 200 with degraded status.
	hDown := newTestServer(t, st, &fakeAI{healthErr: errors.New("connection refused")}, &logBuf)
	req2 := httptest.NewRequest(http.MethodGet, "/admin/v1/health", nil)
	req2.Header.Set("Authorization", "Bearer "+testAdminToken)
	rec2 := doRec(hDown, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("health down status = %d, want 200", rec2.Code)
	}
	var body2 healthPayload
	if err := json.Unmarshal(rec2.Body.Bytes(), &body2); err != nil {
		t.Fatalf("decode health down: %v", err)
	}
	if body2.Status != "degraded" || body2.AIEngine.Status != "down" || body2.AIEngine.Error == "" {
		t.Fatalf("unexpected degraded health payload: %+v", body2)
	}
}

func TestAuditAndPublishedHardPaginationAndFilters(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

	// Insert 105 items to verify hard limit clamping at 100 and default 50.
	for i := 0; i < 105; i++ {
		ts := now.Add(time.Duration(i) * time.Second)
		piiCount := 0
		if i == 104 {
			piiCount = 1
		}
		req, err := st.Create(ctx, store.NewRequest{
			SlackUser:      "U_OP",
			Question:       fmt.Sprintf("soru %d", i),
			ChannelID:      "C1",
			SourceSurface:  store.SourceSurfaceSlashQuery,
			PIIMaskedCount: piiCount,
		}, ts)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := st.SetPending(ctx, req.ID, store.Artifact{Kind: "query", Tool: "postgres.query", SQL: "SELECT 1"}, ts.Add(time.Hour), ts); err != nil {
			t.Fatalf("SetPending: %v", err)
		}
		if _, err := st.Claim(ctx, req.ID, ts); err != nil {
			t.Fatalf("Claim: %v", err)
		}
		if err := st.Complete(ctx, req.ID, store.Execution{Duration: 10 * time.Millisecond, RowCount: 2}, ts); err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if _, err := st.SavePublishedReport(ctx, store.NewPublishedReport{
			RequestID:    req.ID,
			ChannelID:    "C1",
			RootThreadTS: fmt.Sprintf("1700000%03d.0001", i),
			MessageTS:    fmt.Sprintf("1700000%03d.0001", i),
			SlackUser:    "U_OP",
			Question:     req.Question,
			SQL:          "SELECT 1",
			Columns:      []string{"c"},
			Tables:       []string{"orders"},
			RowCount:     2,
		}, ts); err != nil {
			t.Fatalf("SavePublishedReport: %v", err)
		}
	}

	var logBuf bytes.Buffer
	h := newTestServer(t, st, &fakeAI{}, &logBuf)

	// Audit default limit = 50.
	reqDef := httptest.NewRequest(http.MethodGet, "/admin/v1/audit", nil)
	reqDef.Header.Set("Authorization", "Bearer "+testAdminToken)
	recDef := doRec(h, reqDef)
	if recDef.Code != http.StatusOK {
		t.Fatalf("audit default = %d %s", recDef.Code, recDef.Body.String())
	}
	var auditResp struct {
		Items  []store.AuditView `json:"items"`
		Total  int               `json:"total"`
		Limit  int               `json:"limit"`
		Offset int               `json:"offset"`
	}
	if err := json.Unmarshal(recDef.Body.Bytes(), &auditResp); err != nil {
		t.Fatalf("decode audit: %v", err)
	}
	if auditResp.Total != 105 || auditResp.Limit != 50 || len(auditResp.Items) != 50 {
		t.Fatalf("audit default = total:%d limit:%d len:%d", auditResp.Total, auditResp.Limit, len(auditResp.Items))
	}

	// Audit hard max limit = 100 when requesting 500.
	reqMax := httptest.NewRequest(http.MethodGet, "/admin/v1/audit?limit=500", nil)
	reqMax.Header.Set("Authorization", "Bearer "+testAdminToken)
	recMax := doRec(h, reqMax)
	if err := json.Unmarshal(recMax.Body.Bytes(), &auditResp); err != nil {
		t.Fatalf("decode audit max: %v", err)
	}
	if auditResp.Limit != 100 || len(auditResp.Items) != 100 {
		t.Fatalf("audit max = limit:%d len:%d, want 100/100", auditResp.Limit, len(auditResp.Items))
	}

	// Audit filter only_pii=true.
	reqPII := httptest.NewRequest(http.MethodGet, "/admin/v1/audit?only_pii=true", nil)
	reqPII.Header.Set("Authorization", "Bearer "+testAdminToken)
	recPII := doRec(h, reqPII)
	if err := json.Unmarshal(recPII.Body.Bytes(), &auditResp); err != nil {
		t.Fatalf("decode audit pii: %v", err)
	}
	if auditResp.Total != 1 || len(auditResp.Items) != 1 || auditResp.Items[0].PIIMaskedCount != 1 {
		t.Fatalf("audit only_pii = %+v", auditResp)
	}

	// Published reports hard max limit = 100 when requesting 250.
	reqPub := httptest.NewRequest(http.MethodGet, "/admin/v1/published?limit=250", nil)
	reqPub.Header.Set("Authorization", "Bearer "+testAdminToken)
	recPub := doRec(h, reqPub)
	if recPub.Code != http.StatusOK {
		t.Fatalf("published = %d %s", recPub.Code, recPub.Body.String())
	}
	var pubResp struct {
		Items []publishedReportView `json:"items"`
		Total int                   `json:"total"`
		Limit int                   `json:"limit"`
	}
	if err := json.Unmarshal(recPub.Body.Bytes(), &pubResp); err != nil {
		t.Fatalf("decode published: %v", err)
	}
	if pubResp.Total != 105 || pubResp.Limit != 100 || len(pubResp.Items) != 100 {
		t.Fatalf("published max = total:%d limit:%d len:%d", pubResp.Total, pubResp.Limit, len(pubResp.Items))
	}

	// Invalid pagination / filter parameters return 400.
	for _, badPath := range []string{
		"/admin/v1/audit?limit=abc",
		"/admin/v1/audit?offset=-1",
		"/admin/v1/audit?only_pii=maybe",
		"/admin/v1/audit?verdict=unknown",
		"/admin/v1/published?limit=nope",
	} {
		r := httptest.NewRequest(http.MethodGet, badPath, nil)
		r.Header.Set("Authorization", "Bearer "+testAdminToken)
		if rec := doRec(h, r); rec.Code != http.StatusBadRequest {
			t.Errorf("GET %s = %d, want 400", badPath, rec.Code)
		}
	}
}

func TestFeedbackListStaleAndDeleteMutationAuditLog(t *testing.T) {
	st := newTestStore(t)
	var logBuf bytes.Buffer
	aiMock := &fakeAI{
		health: ai.HealthStatus{Status: "ok", DumpFingerprint: "sha256:current"},
		feedback: ai.FeedbackListResponse{
			Total: 2,
			Items: []ai.FeedbackItem{
				{ExampleID: "ex_0001", Origin: "seed", Lang: "tr", Question: "seed q", SQL: "SELECT 1", SchemaFingerprint: "sha256:current"},
				{ExampleID: "ex_fb99", Origin: "feedback", Lang: "tr", Question: "fb q", SQL: "SELECT 2", SchemaFingerprint: "sha256:stale"},
			},
		},
	}
	h := newTestServer(t, st, aiMock, &logBuf)

	// GET /admin/v1/feedback marks stale_fingerprint and computes counts.
	reqList := httptest.NewRequest(http.MethodGet, "/admin/v1/feedback?origin=all", nil)
	reqList.Header.Set("Authorization", "Bearer "+testAdminToken)
	recList := doRec(h, reqList)
	if recList.Code != http.StatusOK {
		t.Fatalf("feedback list = %d %s", recList.Code, recList.Body.String())
	}
	var listResp struct {
		CurrentDumpFingerprint string              `json:"current_dump_fingerprint"`
		Counts                 feedbackCounts      `json:"counts"`
		Items                  []adminFeedbackItem `json:"items"`
	}
	if err := json.Unmarshal(recList.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode feedback list: %v", err)
	}
	if listResp.Counts.Total != 2 || listResp.Counts.Seed != 1 || listResp.Counts.Feedback != 1 || listResp.Counts.Stale != 1 {
		t.Fatalf("counts = %+v", listResp.Counts)
	}
	if listResp.Items[0].StaleFingerprint || !listResp.Items[1].StaleFingerprint {
		t.Fatalf("stale flags = [%v, %v], want [false, true]", listResp.Items[0].StaleFingerprint, listResp.Items[1].StaleFingerprint)
	}

	// DELETE feedback succeeds (200) and writes structured stdout mutation log without token.
	reqDel := httptest.NewRequest(http.MethodDelete, "/admin/v1/feedback/ex_fb99", nil)
	reqDel.Header.Set("Authorization", "Bearer "+testAdminToken)
	recDel := doRec(h, reqDel)
	if recDel.Code != http.StatusOK {
		t.Fatalf("delete feedback = %d %s", recDel.Code, recDel.Body.String())
	}
	assertSecurityHeaders(t, recDel)

	// DELETE seed returns 422 INVALID_REQUEST and logs seed_protected.
	aiMock.deleteErr = &ai.APIError{Code: "INVALID_REQUEST", Status: http.StatusUnprocessableEntity, Message: "seed protected"}
	reqSeed := httptest.NewRequest(http.MethodDelete, "/admin/v1/feedback/ex_0001", nil)
	reqSeed.Header.Set("Authorization", "Bearer "+testAdminToken)
	recSeed := doRec(h, reqSeed)
	if recSeed.Code != http.StatusUnprocessableEntity {
		t.Fatalf("delete seed = %d, want 422", recSeed.Code)
	}

	// DELETE missing returns 404 NOT_FOUND.
	aiMock.deleteErr = &ai.APIError{Code: "NOT_FOUND", Status: http.StatusNotFound, Message: "missing"}
	reqMiss := httptest.NewRequest(http.MethodDelete, "/admin/v1/feedback/ex_missing", nil)
	reqMiss.Header.Set("Authorization", "Bearer "+testAdminToken)
	recMiss := doRec(h, reqMiss)
	if recMiss.Code != http.StatusNotFound {
		t.Fatalf("delete missing = %d, want 404", recMiss.Code)
	}

	// DELETE invalid ID fails with 400 before hitting ai-engine.
	aiMock.deleteCalled = false
	reqBadID := httptest.NewRequest(http.MethodDelete, "/admin/v1/feedback/bad..id", nil)
	reqBadID.Header.Set("Authorization", "Bearer "+testAdminToken)
	recBadID := doRec(h, reqBadID)
	if recBadID.Code != http.StatusBadRequest {
		t.Fatalf("delete bad id = %d, want 400", recBadID.Code)
	}
	if aiMock.deleteCalled {
		t.Fatal("upstream DeleteFeedback must not be called for invalid example_id")
	}

	// Verify structured stdout logs: 4 lines, valid JSON, status_code & example_id present, zero token.
	logText := logBuf.String()
	if strings.Contains(logText, testAdminToken) {
		t.Fatalf("admin token leaked into structured mutation log: %s", logText)
	}
	lines := strings.Split(strings.TrimSpace(logText), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 structured mutation logs, got %d:\n%s", len(lines), logText)
	}
	wantOutcomes := []struct {
		id      string
		status  float64
		outcome string
	}{
		{"ex_fb99", 200, "deleted"},
		{"ex_0001", 422, "seed_protected"},
		{"ex_missing", 404, "not_found"},
		{"bad..id", 400, "invalid_id"},
	}
	for i, w := range wantOutcomes {
		var entry map[string]any
		if err := json.Unmarshal([]byte(lines[i]), &entry); err != nil {
			t.Fatalf("log line %d invalid JSON: %v (%s)", i, err, lines[i])
		}
		if entry["event"] != "admin_feedback_delete" || entry["example_id"] != w.id || entry["status_code"] != w.status || entry["outcome"] != w.outcome {
			t.Errorf("log line %d = %+v, want %+v", i, entry, w)
		}
	}
}

func TestSchemaEndpointProxyAndUnavailable(t *testing.T) {
	st := newTestStore(t)
	var logBuf bytes.Buffer
	aiMock := &fakeAI{
		schema: ai.SchemaResponse{
			Version:            1,
			Fingerprint:        "sha256:abc",
			RetrievalMode:      "full",
			TableCount:         1,
			ColumnCount:        2,
			GlossaryTermsCount: 5,
			Tables:             []ai.SchemaTable{{Name: "orders"}},
		},
	}
	h := newTestServer(t, st, aiMock, &logBuf)

	req := httptest.NewRequest(http.MethodGet, "/admin/v1/schema", nil)
	req.Header.Set("Authorization", "Bearer "+testAdminToken)
	rec := doRec(h, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("schema = %d %s", rec.Code, rec.Body.String())
	}
	var got ai.SchemaResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode schema: %v", err)
	}
	if got.Fingerprint != "sha256:abc" || got.TableCount != 1 || len(got.Tables) != 1 {
		t.Fatalf("schema = %+v", got)
	}

	aiMock.schemaErr = errors.New("dial failed")
	recDown := doRec(h, req)
	if recDown.Code != http.StatusBadGateway {
		t.Fatalf("schema down = %d, want 502", recDown.Code)
	}
}
