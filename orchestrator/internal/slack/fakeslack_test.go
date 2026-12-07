package slack

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/slack-go/slack"
)

// fakeSlack is a Socket Mode endpoint small enough to drive from a test:
// auth.test, apps.connections.open and a WebSocket that speaks hello,
// envelopes and disconnect.
type fakeSlack struct {
	srv *httptest.Server
	up  websocket.Upgrader

	// acks records every ack frame the client wrote, with its arrival time.
	acks chan ack
	// posts records every chat.postMessage call that succeeded.
	posts chan postedMessage

	mu          sync.Mutex
	writeMu     sync.Mutex
	conns       []*websocket.Conn
	openCalls   int
	authCount   int
	postCalls   int
	failAuth    int32
	failOpen429 int32
	failPost429 int32
	failPostErr string
	closed      bool

	closeOnce sync.Once
}

// postedMessage is one chat.postMessage payload received by the fake.
type postedMessage struct {
	Channel string
	Text    string
}

// ack is one ack frame plus when the fake received it.
type ack struct {
	ID      string
	Payload json.RawMessage
	At      time.Time
}

func newFakeSlack(t *testing.T) *fakeSlack {
	t.Helper()

	f := &fakeSlack{
		acks:  make(chan ack, 64),
		posts: make(chan postedMessage, 64),
		up: websocket.Upgrader{
			CheckOrigin: func(*http.Request) bool { return true },
		},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/auth.test", f.handleAuthTest)
	mux.HandleFunc("/api/apps.connections.open", f.handleOpen)
	mux.HandleFunc("/api/chat.postMessage", f.handlePostMessage)
	mux.HandleFunc("/socket", f.handleSocket)

	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.close)
	return f
}

// client points the real client at the fake. OptionAPIURL replaces the whole
// endpoint, so it must end with /api/.
func (f *fakeSlack) client() *slack.Client {
	return slack.New(
		"xoxb-test",
		slack.OptionAPIURL(f.srv.URL+"/api/"),
		slack.OptionAppLevelToken("xapp-test"),
		// The transport is irrelevant to the socket, and disabling keep-alives
		// keeps the goroutine count in TestConnStopsOnCancel honest.
		slack.OptionHTTPClient(&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}),
	)
}

func (f *fakeSlack) handleAuthTest(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	f.authCount++
	fail := f.failAuth > 0
	if fail {
		f.failAuth--
	}
	f.mu.Unlock()

	if fail {
		writeJSON(w, map[string]any{"ok": false, "error": "invalid_auth"})
		return
	}

	writeJSON(w, map[string]any{
		"ok":      true,
		"team":    "test",
		"user":    "yuna",
		"bot_id":  "B1",
		"user_id": "U1",
	})
}

func (f *fakeSlack) handleOpen(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	f.openCalls++
	fail := f.failOpen429 > 0
	if fail {
		f.failOpen429--
	}
	f.mu.Unlock()

	if fail {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"ok":false,"error":"ratelimited"}`))
		return
	}

	ws := "ws" + strings.TrimPrefix(f.srv.URL, "http")
	writeJSON(w, map[string]any{"ok": true, "url": ws + "/socket"})
}

func (f *fakeSlack) handlePostMessage(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": "invalid_form"})
		return
	}

	f.mu.Lock()
	f.postCalls++
	fail429 := f.failPost429 > 0
	if fail429 {
		f.failPost429--
	}
	failErr := f.failPostErr
	f.mu.Unlock()

	if fail429 {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"ok":false,"error":"ratelimited"}`))
		return
	}
	if failErr != "" {
		writeJSON(w, map[string]any{"ok": false, "error": failErr})
		return
	}

	msg := postedMessage{
		Channel: r.FormValue("channel"),
		Text:    r.FormValue("text"),
	}
	select {
	case f.posts <- msg:
	default:
	}
	writeJSON(w, map[string]any{"ok": true, "channel": msg.Channel, "ts": "1700000000.000100"})
}

func (f *fakeSlack) handleSocket(w http.ResponseWriter, r *http.Request) {
	conn, err := f.up.Upgrade(w, r, nil)
	if err != nil {
		return
	}

	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		_ = conn.Close()
		return
	}
	f.conns = append(f.conns, conn)
	n := len(f.conns)
	f.mu.Unlock()

	f.write(map[string]any{"type": "hello", "num_connections": n})
	go f.readAcks(conn)
}

// readAcks drains client frames into f.acks. It never touches the testing.T:
// it can run after the test body has finished.
func (f *fakeSlack) readAcks(conn *websocket.Conn) {
	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			f.drop(conn)
			return
		}

		var frame struct {
			EnvelopeID string          `json:"envelope_id"`
			Payload    json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(msg, &frame) != nil {
			continue
		}

		select {
		case f.acks <- ack{ID: frame.EnvelopeID, Payload: frame.Payload, At: time.Now()}:
		default:
		}
	}
}

func (f *fakeSlack) drop(conn *websocket.Conn) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, c := range f.conns {
		if c == conn {
			f.conns = append(f.conns[:i], f.conns[i+1:]...)
			return
		}
	}
}

// send writes v to every live socket. Call it from the test goroutine only.
func (f *fakeSlack) send(t *testing.T, v any) {
	t.Helper()

	if f.write(v) == 0 {
		t.Fatalf("fake slack has no open socket to send %v", v)
	}
}

// write fans v out to every live socket and reports how many took it.
func (f *fakeSlack) write(v any) int {
	f.writeMu.Lock()
	defer f.writeMu.Unlock()

	f.mu.Lock()
	conns := append([]*websocket.Conn(nil), f.conns...)
	f.mu.Unlock()

	written := 0
	for _, c := range conns {
		if err := c.WriteJSON(v); err == nil {
			written++
		}
	}
	return written
}

// sendEnvelope pushes an events_api envelope, which is what a slash command
// reaches the transport as. retry is the envelope's retry_attempt.
func (f *fakeSlack) sendEnvelope(t *testing.T, id string, retry int) {
	t.Helper()

	f.send(t, map[string]any{
		"type":          "events_api",
		"envelope_id":   id,
		"retry_attempt": retry,
		"payload": map[string]any{
			"type": "event_callback",
			"event": map[string]any{
				"type": "app_mention",
				"text": "<@U1> ask nazik mimari nedir",
			},
		},
	})
}

// nextAck waits for the next ack frame.
func (f *fakeSlack) nextAck(t *testing.T, within time.Duration) ack {
	t.Helper()

	select {
	case a := <-f.acks:
		return a
	case <-time.After(within):
		t.Fatalf("no ack on the wire within %s", within)
		return ack{}
	}
}

// sendSlashCommand pushes a slash_commands envelope for /ask.
func (f *fakeSlack) sendSlashCommand(t *testing.T, id string, retry int, channel, user, text string) {
	t.Helper()

	f.send(t, map[string]any{
		"type":          "slash_commands",
		"envelope_id":   id,
		"retry_attempt": retry,
		"payload": map[string]any{
			"command":    "/ask",
			"text":       text,
			"channel_id": channel,
			"user_id":    user,
			"team_id":    "T1",
		},
	})
}

// nextPost waits for the next chat.postMessage call.
func (f *fakeSlack) nextPost(t *testing.T, within time.Duration) postedMessage {
	t.Helper()

	select {
	case p := <-f.posts:
		return p
	case <-time.After(within):
		t.Fatalf("no chat.postMessage received within %s", within)
		return postedMessage{}
	}
}

func (f *fakeSlack) postCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.postCalls
}

func (f *fakeSlack) opens() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.openCalls
}

func (f *fakeSlack) authCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.authCount
}

func (f *fakeSlack) close() {
	f.closeOnce.Do(func() {
		f.mu.Lock()
		f.closed = true
		conns := f.conns
		f.conns = nil
		f.mu.Unlock()

		for _, c := range conns {
			_ = c.Close()
		}
		f.srv.Close()
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
