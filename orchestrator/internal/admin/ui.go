package admin

import (
	_ "embed"
	"net/http"
	"strings"
)

//go:embed ui/index.html
var adminUIHTML string

const cspNoncePlaceholder = "__CSP_NONCE__"

func (s *server) handleAdminUI(w http.ResponseWriter, r *http.Request) {
	nonce, err := newCSPNonce()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to generate CSP nonce")
		return
	}
	body := strings.ReplaceAll(adminUIHTML, cspNoncePlaceholder, nonce)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", buildCSP(nonce))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}
