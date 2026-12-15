package slack

import (
	"encoding/json"
	"fmt"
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
	// updates records every chat.update call that succeeded.
	updates chan updatedMessage
	// ephemerals records every chat.postEphemeral call that succeeded.
	ephemerals chan ephemeralMessage
	// responses records every response_url POST that succeeded.
	responses chan responseMessage
	// reactions records every reactions.add / reactions.remove attempt.
	reactions chan reactionEvent

	mu                  sync.Mutex
	writeMu             sync.Mutex
	conns               []*websocket.Conn
	openCalls           int
	authCount           int
	postCalls           int
	updateCalls         int
	ephemeralCalls      int
	responseCalls       int
	reactionAddCalls    int
	reactionRemoveCalls int
	failAuth            int32
	failOpen429         int32
	failPost429         int32
	failPostErr         string
	failPostErrOnCall   int
	failUpdate429       int32
	failUpdateErr       string
	failUpdateErrOnCall int
	failEphemeral429    int32
	failEphemeralErr    string
	failResp429         int32
	failRespErr         string
	failRespErrOnCall   int
	failReaction429     bool
	failReactionErr     string
	closed              bool

	closeOnce sync.Once
}

// postedMessage is one chat.postMessage payload received by the fake.
type postedMessage struct {
	Channel  string
	ThreadTS string
	Text     string
	Blocks   json.RawMessage
	TS       string
}

// updatedMessage is one chat.update payload received by the fake.
type updatedMessage struct {
	Channel string
	TS      string
	Text    string
	Blocks  json.RawMessage
}

// ephemeralMessage is one chat.postEphemeral payload received by the fake.
type ephemeralMessage struct {
	Channel  string
	User     string
	ThreadTS string
	Text     string
	Blocks   json.RawMessage
}

// reactionEvent records a reactions.add or reactions.remove call.
type reactionEvent struct {
	Op      string // "add" or "remove"
	Channel string
	TS      string
	Name    string
}

// responseMessage is one JSON POST received on the fake response_url endpoint.
type responseMessage struct {
	ResponseType    string          `json:"response_type"`
	ReplaceOriginal bool            `json:"replace_original"`
	DeleteOriginal  bool            `json:"delete_original"`
	Text            string          `json:"text"`
	Blocks          json.RawMessage `json:"blocks"`
	RawBody         string          `json:"-"`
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
		acks:       make(chan ack, 64),
		posts:      make(chan postedMessage, 64),
		updates:    make(chan updatedMessage, 64),
		ephemerals: make(chan ephemeralMessage, 64),
		responses:  make(chan responseMessage, 64),
		reactions:  make(chan reactionEvent, 64),
		up: websocket.Upgrader{
			CheckOrigin: func(*http.Request) bool { return true },
		},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/auth.test", f.handleAuthTest)
	mux.HandleFunc("/api/apps.connections.open", f.handleOpen)
	mux.HandleFunc("/api/chat.postMessage", f.handlePostMessage)
	mux.HandleFunc("/api/chat.update", f.handleUpdateMessage)
	mux.HandleFunc("/api/chat.postEphemeral", f.handlePostEphemeral)
	mux.HandleFunc("/api/reactions.add", f.handleReaction("add"))
	mux.HandleFunc("/api/reactions.remove", f.handleReaction("remove"))
	mux.HandleFunc("/response_url", f.handleResponseURL)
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
	callNum := f.postCalls
	fail429 := f.failPost429 > 0
	if fail429 {
		f.failPost429--
	}
	var failErr string
	if f.failPostErr != "" && (f.failPostErrOnCall == 0 || f.failPostErrOnCall == callNum) {
		failErr = f.failPostErr
	}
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

	ts := fmt.Sprintf("1700000000.%06d", callNum)
	var blocks json.RawMessage
	if raw := r.FormValue("blocks"); raw != "" {
		blocks = json.RawMessage(raw)
	}
	msg := postedMessage{
		Channel:  r.FormValue("channel"),
		ThreadTS: r.FormValue("thread_ts"),
		Text:     r.FormValue("text"),
		Blocks:   blocks,
		TS:       ts,
	}
	select {
	case f.posts <- msg:
	default:
	}
	writeJSON(w, map[string]any{"ok": true, "channel": msg.Channel, "ts": ts})
}

func (f *fakeSlack) handleUpdateMessage(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": "invalid_form"})
		return
	}

	f.mu.Lock()
	f.updateCalls++
	callNum := f.updateCalls
	fail429 := f.failUpdate429 > 0
	if fail429 {
		f.failUpdate429--
	}
	var failErr string
	if f.failUpdateErr != "" && (f.failUpdateErrOnCall == 0 || f.failUpdateErrOnCall == callNum) {
		failErr = f.failUpdateErr
	}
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

	var blocks json.RawMessage
	if raw := r.FormValue("blocks"); raw != "" {
		blocks = json.RawMessage(raw)
	}
	msg := updatedMessage{
		Channel: r.FormValue("channel"),
		TS:      r.FormValue("ts"),
		Text:    r.FormValue("text"),
		Blocks:  blocks,
	}
	select {
	case f.updates <- msg:
	default:
	}
	writeJSON(w, map[string]any{"ok": true, "channel": msg.Channel, "ts": msg.TS})
}

func (f *fakeSlack) handlePostEphemeral(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": "invalid_form"})
		return
	}

	f.mu.Lock()
	f.ephemeralCalls++
	fail429 := f.failEphemeral429 > 0
	if fail429 {
		f.failEphemeral429--
	}
	failErr := f.failEphemeralErr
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

	var blocks json.RawMessage
	if raw := r.FormValue("blocks"); raw != "" {
		blocks = json.RawMessage(raw)
	}
	msg := ephemeralMessage{
		Channel:  r.FormValue("channel"),
		User:     r.FormValue("user"),
		ThreadTS: r.FormValue("thread_ts"),
		Text:     r.FormValue("text"),
		Blocks:   blocks,
	}
	select {
	case f.ephemerals <- msg:
	default:
	}
	writeJSON(w, map[string]any{"ok": true, "message_ts": "1700000000.999999"})
}

func (f *fakeSlack) handleReaction(op string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "invalid_form"})
			return
		}
		f.mu.Lock()
		if op == "add" {
			f.reactionAddCalls++
		} else {
			f.reactionRemoveCalls++
		}
		fail429 := f.failReaction429
		failErr := f.failReactionErr
		f.mu.Unlock()

		ev := reactionEvent{
			Op:      op,
			Channel: r.FormValue("channel"),
			TS:      r.FormValue("timestamp"),
			Name:    r.FormValue("name"),
		}
		select {
		case f.reactions <- ev:
		default:
		}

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
		writeJSON(w, map[string]any{"ok": true})
	}
}

func (f *fakeSlack) handleResponseURL(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.responseCalls++
	callNum := f.responseCalls
	fail429 := f.failResp429 > 0
	if fail429 {
		f.failResp429--
	}
	var failErr string
	if f.failRespErr != "" && (f.failRespErrOnCall == 0 || f.failRespErrOnCall == callNum) {
		failErr = f.failRespErr
	}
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

	var rawBuf strings.Builder
	dec := json.NewDecoder(r.Body)
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	rawBuf.Write(raw)

	var msg responseMessage
	_ = json.Unmarshal(raw, &msg)
	msg.RawBody = rawBuf.String()
	select {
	case f.responses <- msg:
	default:
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (f *fakeSlack) responseURL() string {
	return f.srv.URL + "/response_url"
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

// sendSlashCommand pushes a slash_commands envelope for /query.
func (f *fakeSlack) sendSlashCommand(t *testing.T, id string, retry int, channel, user, text string) {
	t.Helper()

	f.send(t, map[string]any{
		"type":          "slash_commands",
		"envelope_id":   id,
		"retry_attempt": retry,
		"payload": map[string]any{
			"command":      "/query",
			"text":         text,
			"channel_id":   channel,
			"user_id":      user,
			"team_id":      "T1",
			"response_url": f.responseURL(),
		},
	})
}

// sendAppMention pushes a Socket Mode events_api envelope wrapping an app_mention event.
func (f *fakeSlack) sendAppMention(t *testing.T, envelopeID string, retry int, eventID, channel, user, botID, ts, threadTS, text string) {
	t.Helper()

	event := map[string]any{
		"type":     "app_mention",
		"user":     user,
		"text":     text,
		"ts":       ts,
		"channel":  channel,
		"event_ts": ts,
	}
	if threadTS != "" {
		event["thread_ts"] = threadTS
	}
	if botID != "" {
		event["bot_id"] = botID
	}

	f.send(t, map[string]any{
		"type":          "events_api",
		"envelope_id":   envelopeID,
		"retry_attempt": retry,
		"payload": map[string]any{
			"type":     "event_callback",
			"team_id":  "T1",
			"event_id": eventID,
			"event":    event,
		},
	})
}

func (f *fakeSlack) nextReaction(t *testing.T, within time.Duration) reactionEvent {
	t.Helper()

	select {
	case r := <-f.reactions:
		return r
	case <-time.After(within):
		t.Fatalf("no reaction call received within %s", within)
		return reactionEvent{}
	}
}

// sendBlockAction pushes a Socket Mode interactive block_actions envelope.
func (f *fakeSlack) sendBlockAction(t *testing.T, id string, retry int, channel, messageTS, user, actionID, value string) {
	t.Helper()

	f.send(t, map[string]any{
		"type":          "interactive",
		"envelope_id":   id,
		"retry_attempt": retry,
		"payload": map[string]any{
			"type":         "block_actions",
			"response_url": f.responseURL(),
			"user": map[string]any{
				"id": user,
			},
			"channel": map[string]any{
				"id": channel,
			},
			"message": map[string]any{
				"ts": messageTS,
			},
			"actions": []map[string]any{
				{
					"action_id": actionID,
					"block_id":  BlockApprovalActions,
					"type":      "button",
					"value":     value,
				},
			},
		},
	})
}

// nextResponse waits for the next response_url POST.
func (f *fakeSlack) nextResponse(t *testing.T, within time.Duration) responseMessage {
	t.Helper()

	select {
	case r := <-f.responses:
		return r
	case <-time.After(within):
		t.Fatalf("no response_url POST received within %s", within)
		return responseMessage{}
	}
}

func (f *fakeSlack) responseCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.responseCalls
}

func (f *fakeSlack) ephemeralCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ephemeralCalls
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

// nextUpdate waits for the next chat.update call.
func (f *fakeSlack) nextUpdate(t *testing.T, within time.Duration) updatedMessage {
	t.Helper()

	select {
	case u := <-f.updates:
		return u
	case <-time.After(within):
		t.Fatalf("no chat.update received within %s", within)
		return updatedMessage{}
	}
}

// nextEphemeral waits for the next chat.postEphemeral call.
func (f *fakeSlack) nextEphemeral(t *testing.T, within time.Duration) ephemeralMessage {
	t.Helper()

	select {
	case e := <-f.ephemerals:
		return e
	case <-time.After(within):
		t.Fatalf("no chat.postEphemeral received within %s", within)
		return ephemeralMessage{}
	}
}

func (f *fakeSlack) updateCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.updateCalls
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
