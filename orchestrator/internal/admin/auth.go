package admin

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

func applySecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
}

// isAllowedOrigin enforces loopback-only Origin checks whenever an Origin
// header is sent by a browser, blocking cross-site / DNS-rebinding requests.
func isAllowedOrigin(origin string) bool {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func hasForbiddenQueryToken(r *http.Request) bool {
	for key := range r.URL.Query() {
		switch strings.ToLower(key) {
		case "token", "admin_token", "access_token":
			return true
		}
	}
	return false
}

func validBearerToken(r *http.Request, expected string) bool {
	if expected == "" {
		return false
	}
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || raw == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(raw), []byte(expected)) == 1
}

func newCSPNonce() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("admin: csp nonce: %w", err)
	}
	return base64.StdEncoding.EncodeToString(raw[:]), nil
}

func buildCSP(nonce string) string {
	return fmt.Sprintf(
		"default-src 'none'; script-src 'nonce-%s'; style-src 'nonce-%s'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'",
		nonce, nonce,
	)
}
