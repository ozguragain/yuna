package dbexec

import (
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const maxPreviewWarnings = 10

// NoticeHub routes PostgreSQL server notices received on pooled connections to
// the specific Preview call currently holding that connection. pgx/v5 only
// exposes OnNotice at connection-creation time (pgconn.Config.OnNotice), so
// callers install the hub once via AttachNotices before opening the pool.
type NoticeHub struct {
	mu    sync.Mutex
	sinks map[*pgconn.PgConn]*[]string
}

// NewNoticeHub constructs a NoticeHub ready to receive pgconn notices.
func NewNoticeHub() *NoticeHub {
	return &NoticeHub{
		sinks: make(map[*pgconn.PgConn]*[]string),
	}
}

// AttachNotices wires a new NoticeHub into poolCfg.ConnConfig.OnNotice,
// preserving any previously registered OnNotice handler.
func AttachNotices(poolCfg *pgxpool.Config) *NoticeHub {
	hub := NewNoticeHub()
	if poolCfg == nil || poolCfg.ConnConfig == nil {
		return hub
	}
	prev := poolCfg.ConnConfig.OnNotice
	poolCfg.ConnConfig.OnNotice = func(conn *pgconn.PgConn, n *pgconn.Notice) {
		hub.handleNotice(conn, n)
		if prev != nil {
			prev(conn, n)
		}
	}
	return hub
}

func (h *NoticeHub) handleNotice(conn *pgconn.PgConn, n *pgconn.Notice) {
	if h == nil || conn == nil || n == nil {
		return
	}
	msg := formatNotice(n)
	if msg == "" {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	sink, ok := h.sinks[conn]
	if !ok || len(*sink) >= maxPreviewWarnings {
		return
	}
	*sink = append(*sink, msg)
}

// attach starts capturing notices for conn and returns an idempotent detach
// function that stops capture and yields any collected warnings.
func (h *NoticeHub) attach(conn *pgconn.PgConn) func() []string {
	if h == nil || conn == nil {
		return func() []string { return nil }
	}

	buf := new([]string)
	h.mu.Lock()
	h.sinks[conn] = buf
	h.mu.Unlock()

	var (
		once     sync.Once
		captured []string
	)
	return func() []string {
		once.Do(func() {
			h.mu.Lock()
			if cur, ok := h.sinks[conn]; ok && cur == buf {
				delete(h.sinks, conn)
			}
			if len(*buf) > 0 {
				captured = append([]string(nil), (*buf)...)
			}
			h.mu.Unlock()
		})
		return captured
	}
}

func formatNotice(n *pgconn.Notice) string {
	sev := strings.TrimSpace(n.Severity)
	msg := strings.TrimSpace(n.Message)
	switch {
	case sev != "" && msg != "":
		return sev + ": " + msg
	case msg != "":
		return msg
	default:
		return sev
	}
}
