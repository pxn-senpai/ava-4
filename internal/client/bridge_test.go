package client

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestGuardRequiresTokenAndMethod(t *testing.T) {
	b := NewWebBridge(nil, nil)
	h := b.guard(http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	cases := []struct {
		name, method, token string
		want                int
	}{
		{"no token", http.MethodPost, "", http.StatusUnauthorized},
		{"wrong token", http.MethodPost, "nope", http.StatusUnauthorized},
		{"wrong method", http.MethodGet, b.token, http.StatusMethodNotAllowed},
		{"ok", http.MethodPost, b.token, http.StatusNoContent},
	}
	for _, c := range cases {
		req := httptest.NewRequest(c.method, "/api/test", nil)
		if c.token != "" {
			req.Header.Set("X-TSOPEN-Token", c.token)
		}
		rec := httptest.NewRecorder()
		h(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s: got %d, want %d", c.name, rec.Code, c.want)
		}
	}
}

func TestGuardAcceptsQueryToken(t *testing.T) {
	b := NewWebBridge(nil, nil)
	h := b.guard(http.MethodGet, func(w http.ResponseWriter, r *http.Request) {})
	req := httptest.NewRequest(http.MethodGet, "/api/test?token="+b.token, nil)
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("query token rejected: %d", rec.Code)
	}
}

func TestReadJSONRequiresJSONContentType(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1}`))
	if _, ok := readJSON[map[string]int](httptest.NewRecorder(), req); ok {
		t.Fatal("accepted a body without application/json")
	}
	req.Header.Set("Content-Type", "application/json")
	if _, ok := readJSON[map[string]int](httptest.NewRecorder(), req); !ok {
		t.Fatal("rejected a JSON body")
	}
}

func TestUIHandlerInjectsToken(t *testing.T) {
	rec := httptest.NewRecorder()
	uiHandler("sekret").ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	body := rec.Body.String()
	if !strings.Contains(body, "sekret") {
		t.Fatal("token missing from served page")
	}
	if strings.Contains(body, "__TSOPEN_TOKEN__") {
		t.Fatal("placeholder left in served page")
	}
}

func TestPCMFromBase64RoundTrip(t *testing.T) {
	raw := []byte{0x01, 0x00, 0xff, 0xff} // 1, -1 little-endian
	got, err := pcmFromBase64(base64.StdEncoding.EncodeToString(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != 1 || got[1] != -1 {
		t.Fatalf("got %v", got)
	}
	if _, err := pcmFromBase64("abc"); err == nil {
		t.Fatal("accepted an odd byte count")
	}
	if _, err := pcmFromBase64(""); err == nil {
		t.Fatal("accepted empty pcm")
	}
}

func TestMicSourceDropsWhenFull(t *testing.T) {
	m := newMicSource()
	for i := 0; i < cap(m.ch)+5; i++ {
		m.Push([]int16{1})
	}
	if len(m.ch) != cap(m.ch) {
		t.Fatalf("queue not capped: %d", len(m.ch))
	}
}

func TestWebSinkPublishesAudio(t *testing.T) {
	b := NewWebBridge(nil, nil)
	ch := make(chan []byte, 4)
	b.subs[ch] = struct{}{}
	webSink{b: b, url: "wss://x"}.Play([]int16{1, -1})
	var msg struct{ Type, URL, PCM string }
	if err := json.Unmarshal(<-ch, &msg); err != nil {
		t.Fatal(err)
	}
	if msg.Type != "audio" || msg.URL != "wss://x" {
		t.Fatalf("unexpected message %+v", msg)
	}
	pcm, err := pcmFromBase64(msg.PCM)
	if err != nil || len(pcm) != 2 || pcm[0] != 1 || pcm[1] != -1 {
		t.Fatalf("pcm round trip failed: %v %v", pcm, err)
	}
}

// TestEventsWebSocketDeliversAudio is the end-to-end check for the browser
// audio path: a real WebSocket client subscribes to /api/events and must
// receive a playback message published through webSink.
func TestEventsWebSocketDeliversAudio(t *testing.T) {
	b := NewWebBridge(nil, nil)
	srv := httptest.NewServer(b.Handler())
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/events?token=" + b.token
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.CloseNow()

	// The handler subscribes only after the upgrade completes, so publish as
	// soon as the subscriber shows up.
	go func() {
		for {
			b.mu.Lock()
			n := len(b.subs)
			b.mu.Unlock()
			if n > 0 {
				webSink{b: b, url: "wss://demo"}.Play([]int16{7, -7})
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()

	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		var msg struct{ Type, URL, PCM string }
		if err := json.Unmarshal(data, &msg); err != nil {
			t.Fatalf("unmarshal %q: %v", data, err)
		}
		if msg.Type != "audio" {
			continue // state ticks
		}
		if msg.URL != "wss://demo" {
			t.Fatalf("audio for %q, want wss://demo", msg.URL)
		}
		pcm, err := pcmFromBase64(msg.PCM)
		if err != nil || len(pcm) != 2 || pcm[0] != 7 || pcm[1] != -7 {
			t.Fatalf("pcm round trip failed: %v %v", pcm, err)
		}
		return
	}
}
