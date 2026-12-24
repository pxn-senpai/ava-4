package client

// End-to-end tests for the UI backend: a real voice server (TCP control and
// UDP media) behind the bridge's HTTP handlers.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"tsopen/internal/server"
)

// startVoiceServer runs a real server on loopback and returns its WebSocket URL.
func startVoiceServer(t *testing.T) string {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := server.DefaultConfig()
	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.MediaListen = udp.LocalAddr().String()
	srv := server.New(cfg, log)
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(hs.Close)
	t.Cleanup(func() { udp.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	srv.ServeMedia(ctx, udp)
	return "ws" + strings.TrimPrefix(hs.URL, "http") + "/ws"
}

func newTestBridge(t *testing.T) *WebBridge {
	t.Helper()
	t.Setenv("TSOPEN_IDENTITY", t.TempDir()+"/identity.key")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := NewManager(ctx, log)
	t.Cleanup(mgr.Close)
	return NewWebBridge(mgr, log)
}

// do sends one request to the bridge and returns the recorded response.
func do(t *testing.T, b *WebBridge, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("X-TSOPEN-Token", b.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	b.Handler().ServeHTTP(rec, req)
	return rec
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// subscribe registers a UI event channel directly, as the /api/events handler
// would, and returns it.
func subscribe(b *WebBridge) chan []byte {
	ch := make(chan []byte, 64)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	return ch
}

// waitEvent blocks until an event of the wanted type arrives.
func waitEvent(t *testing.T, ch chan []byte, want string) map[string]any {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case data := <-ch:
			var msg map[string]any
			if err := json.Unmarshal(data, &msg); err != nil {
				t.Fatal(err)
			}
			if msg["type"] == want {
				return msg
			}
		case <-timeout:
			t.Fatalf("no %q event", want)
		}
	}
}

func connect(t *testing.T, b *WebBridge, ws, name string) {
	t.Helper()
	rec := do(t, b, http.MethodPost, "/api/session", map[string]any{"url": ws, "name": name})
	if rec.Code != http.StatusOK {
		t.Fatalf("create session: %d %s", rec.Code, rec.Body)
	}
	waitFor(t, name+" to connect", func() bool {
		s := b.mgr.Get(ws)
		return s != nil && s.SessionID() != ""
	})
}

func TestBridgeSessionControls(t *testing.T) {
	ws := startVoiceServer(t)
	b := newTestBridge(t)
	ch := subscribe(b)
	connect(t, b, ws, "alice")

	// Chat is echoed back by the server and forwarded to UI subscribers.
	if rec := do(t, b, http.MethodPost, "/api/chat", map[string]any{"url": ws, "text": "hello"}); rec.Code != http.StatusNoContent {
		t.Fatalf("chat: %d %s", rec.Code, rec.Body)
	}
	msg := waitEvent(t, ch, "chat")
	if msg["text"] != "hello" || msg["from"] != "alice" {
		t.Fatalf("unexpected chat event %+v", msg)
	}

	// Mute, push-to-talk, channel join and screen share all reach the server.
	for _, c := range []struct {
		path string
		body map[string]any
	}{
		{"/api/mute", map[string]any{"url": ws}},
		{"/api/speak", map[string]any{"url": ws, "on": true}},
		{"/api/join", map[string]any{"url": ws, "channel": 2}},
		{"/api/share", map[string]any{"url": ws, "on": true}},
		{"/api/share", map[string]any{"url": ws, "on": false}},
	} {
		if rec := do(t, b, http.MethodPost, c.path, c.body); rec.Code != http.StatusNoContent {
			t.Fatalf("%s: %d %s", c.path, rec.Code, rec.Body)
		}
	}
	waitFor(t, "channel 2", func() bool {
		s := b.mgr.Get(ws)
		return s != nil && s.View().Channel == 2
	})

	// Browser microphone audio is handed to the session's capture source.
	src := b.mics[ws]
	if src == nil {
		t.Fatal("no mic source for the session")
	}
	pcm := make([]byte, 4)
	binary.LittleEndian.PutUint16(pcm[0:], 11)
	binary.LittleEndian.PutUint16(pcm[2:], 22)
	rec := do(t, b, http.MethodPost, "/api/mic", map[string]any{"url": ws, "pcm": base64.StdEncoding.EncodeToString(pcm)})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("mic: %d %s", rec.Code, rec.Body)
	}
	select {
	case got := <-src.ch:
		if len(got) != 2 || got[0] != 11 || got[1] != 22 {
			t.Fatalf("mic pcm = %v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("mic audio was not queued")
	}
	if rec := do(t, b, http.MethodPost, "/api/mic", map[string]any{"url": ws, "pcm": "!!"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad mic pcm: %d", rec.Code)
	}

	// Video frames: empty frames are rejected, unknown sessions are 404.
	if rec := do(t, b, http.MethodPost, "/api/video", map[string]any{"url": ws, "jpeg": []byte{}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty video frame: %d", rec.Code)
	}
	if rec := do(t, b, http.MethodPost, "/api/video", map[string]any{"url": "ws://nope", "jpeg": []byte{1, 2}}); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown video session: %d", rec.Code)
	}

	// GET /api/video serves the newest inbound frame.
	b.fm.Lock()
	b.last[ws] = frameImage{from: 7, data: []byte{0xff, 0xd8, 0xff}}
	b.fm.Unlock()
	rec = do(t, b, http.MethodGet, "/api/video?url="+ws, nil)
	if rec.Code != http.StatusOK || rec.Body.Len() != 3 {
		t.Fatalf("video get: %d %q", rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("video content type = %q", ct)
	}
	if from := rec.Header().Get("X-Frame-From"); from != "7" {
		t.Fatalf("X-Frame-From = %q", from)
	}

	// Closing the session removes it from the state view.
	if rec := do(t, b, http.MethodDelete, "/api/session?url="+ws, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete session: %d %s", rec.Code, rec.Body)
	}
	waitFor(t, "session removal", func() bool { return b.mgr.Get(ws) == nil })
}

func TestBridgeStateEmpty(t *testing.T) {
	b := newTestBridge(t)
	rec := do(t, b, http.MethodGet, "/api/state", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("state: %d", rec.Code)
	}
	var st struct{ Sessions []RosterView }
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Sessions) != 0 {
		t.Fatalf("sessions = %+v, want none", st.Sessions)
	}
}

func TestBridgeChatCarriesText(t *testing.T) {
	ws := startVoiceServer(t)
	b := newTestBridge(t)
	ch := subscribe(b)
	connect(t, b, ws, "alice")
	if rec := do(t, b, http.MethodPost, "/api/chat", map[string]any{"url": ws, "text": "سلام دنیا"}); rec.Code != http.StatusNoContent {
		t.Fatalf("chat: %d %s", rec.Code, rec.Body)
	}
	if msg := waitEvent(t, ch, "chat"); msg["text"] != "سلام دنیا" {
		t.Fatalf("text = %v", msg["text"])
	}
}

// TestScreenShareBetweenBridges drives the whole screen-share path: one client
// turns sharing on and pushes a JPEG frame through the bridge, and a second
// client on the same server receives it and can fetch it back.
func TestScreenShareBetweenBridges(t *testing.T) {
	ws := startVoiceServer(t)
	alice := newTestBridge(t)
	connect(t, alice, ws, "alice")
	bob := newTestBridge(t)
	ch := subscribe(bob)
	connect(t, bob, ws, "bob")

	if rec := do(t, alice, http.MethodPost, "/api/share", map[string]any{"url": ws, "on": true}); rec.Code != http.StatusNoContent {
		t.Fatalf("share on: %d %s", rec.Code, rec.Body)
	}
	frame := []byte{0xff, 0xd8, 0xff, 0xe0, 'J', 'F', 'I', 'F', 0xff, 0xd9}
	if rec := do(t, alice, http.MethodPost, "/api/video", map[string]any{"url": ws, "jpeg": frame}); rec.Code != http.StatusNoContent {
		t.Fatalf("send frame: %d %s", rec.Code, rec.Body)
	}

	msg := waitEvent(t, ch, "video")
	if msg["url"] != ws {
		t.Fatalf("video event url = %v, want %s", msg["url"], ws)
	}
	rec := do(t, bob, http.MethodGet, "/api/video?url="+ws, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get frame: %d %s", rec.Code, rec.Body)
	}
	if !bytes.Equal(rec.Body.Bytes(), frame) {
		t.Fatalf("frame = %x, want %x", rec.Body.Bytes(), frame)
	}

	if rec := do(t, alice, http.MethodPost, "/api/share", map[string]any{"url": ws, "on": false}); rec.Code != http.StatusNoContent {
		t.Fatalf("share off: %d %s", rec.Code, rec.Body)
	}
}
