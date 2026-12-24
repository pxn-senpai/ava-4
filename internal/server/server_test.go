package server_test

// Critical path: two clients connect, join a channel, send audio, and
// the other receives it. Runs over real WebSocket + real UDP sockets.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"tsopen/internal/audio"
	"tsopen/internal/client"
	"tsopen/internal/proto"
	"tsopen/internal/server"
)

// captureSink records every frame it plays.
type captureSink struct {
	mu     sync.Mutex
	frames [][]int16
	ch     chan struct{}
}

func newCaptureSink() *captureSink { return &captureSink{ch: make(chan struct{}, 64)} }

func (c *captureSink) Play(pcm []int16) {
	c.mu.Lock()
	c.frames = append(c.frames, append([]int16(nil), pcm...))
	c.mu.Unlock()
	select {
	case c.ch <- struct{}{}:
	default:
	}
}

func (c *captureSink) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.frames)
}

// waitFor blocks until at least n frames arrived or the deadline passes.
func (c *captureSink) waitFor(n int, d time.Duration) int {
	deadline := time.After(d)
	for {
		if got := c.count(); got >= n {
			return got
		}
		select {
		case <-c.ch:
		case <-deadline:
			return c.count()
		}
	}
}

func testServer(t *testing.T) (*server.Server, *httptest.Server, *net.UDPConn) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := server.DefaultConfig()
	cfg.Codec = "adpcm"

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
	return srv, hs, udp.(*net.UDPConn)
}

func wsURL(hs *httptest.Server) string { return "ws" + strings.TrimPrefix(hs.URL, "http") + "/ws" }

// waitEvent returns a channel that fires once a status line containing
// substr arrives, or never if the timeout wins.
func waitEvent(s *client.Session, substr string, d time.Duration) <-chan struct{} {
	out := make(chan struct{})
	go func() {
		defer close(out)
		deadline := time.After(d)
		for {
			select {
			case ev := <-s.Events:
				if strings.Contains(ev, substr) {
					return
				}
			case <-deadline:
				return
			}
		}
	}()
	return out
}

func newClient(t *testing.T, url, name string, channel int, sink client.Sink) *client.Session {
	t.Helper()
	id, err := client.LoadOrCreateIdentity(t.TempDir() + "/id.key")
	if err != nil {
		t.Fatal(err)
	}
	s := client.New(client.Options{
		URL: url, Name: name, Channel: channel, Codec: "adpcm",
		Identity: id, Sink: sink, MediaAddr: "127.0.0.1:0",
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	t.Cleanup(func() { s.Close() })
	return s
}

func TestTwoClientsExchangeAudio(t *testing.T) {
	_, hs, _ := testServer(t)
	url := wsURL(hs)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sinkA, sinkB := newCaptureSink(), newCaptureSink()
	a := newClient(t, url, "alice", 2, sinkA)
	b := newClient(t, url, "bob", 2, sinkB)
	go a.Connect(ctx)
	go b.Connect(ctx)

	for name, s := range map[string]*client.Session{"alice": a, "bob": b} {
		select {
		case <-s.Ready():
		case <-time.After(5 * time.Second):
			t.Fatalf("%s never joined", name)
		}
	}

	// Alice transmits a tone; bob has no source, he only listens.
	src := client.NewToneSource(440, 1.5)
	a.SetSource(src)
	a.SetPTT(true)
	go a.StartCapture(ctx)

	n := sinkB.waitFor(10, 8*time.Second)
	if n < 10 {
		t.Fatalf("bob received %d frames, want >= 10", n)
	}
	for i, f := range sinkB.frames {
		if len(f) != audio.FrameSamples {
			t.Fatalf("frame %d has %d samples, want %d", i, len(f), audio.FrameSamples)
		}
	}
}

func TestPrivateChannelNeedsPassword(t *testing.T) {
	_, hs, _ := testServer(t)
	url := wsURL(hs)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Channel 3 is "Private" with password "secret" in DefaultConfig.
	s := newClient(t, url, "eve", 3, &client.DiscardSink{})
	go s.Connect(ctx)
	select {
	case <-s.Ready():
		t.Fatal("joined a password-protected channel without the password")
	case <-waitEvent(s, "wrong channel password", 5*time.Second):
	}

	// With the password it works.
	ok := newClient(t, url, "alice", 0, &client.DiscardSink{})
	go ok.Connect(ctx)
	<-ok.Ready()
	if err := ok.Join(3, "secret"); err != nil {
		t.Fatal(err)
	}
	joinDeadline := time.After(5 * time.Second)
	for {
		_, _, _, cur := ok.Snapshot()
		if cur == 3 {
			break
		}
		select {
		case <-joinDeadline:
			t.Fatalf("still in channel %d, want 3", cur)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// A client must not be able to register another peer's UDP address and
// receive that peer's audio.
func TestMediaAddrMustMatchConnection(t *testing.T) {
	_, hs, _ := testServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, wsURL(hs), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()

	write := func(addr string) {
		t.Helper()
		data, _ := json.Marshal(proto.MediaAddrRequest{Addr: addr})
		b, _ := json.Marshal(proto.Envelope{Type: proto.TMediaAddr, Data: data})
		if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatal(err)
		}
	}
	nextErr := func() proto.ErrorResponse {
		t.Helper()
		for {
			_, b, err := conn.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var env proto.Envelope
			if json.Unmarshal(b, &env) != nil || env.Type != proto.RError {
				continue
			}
			var e proto.ErrorResponse
			json.Unmarshal(env.Data, &e)
			return e
		}
	}

	// Foreign IP: rejected.
	write("203.0.113.7:5000")
	if e := nextErr(); e.Code != "bad-addr" {
		t.Fatalf("foreign addr: code = %q, want bad-addr", e.Code)
	}

	// Same IP, own port: accepted (no error frame).
	write("127.0.0.1:5000")
	short, stop := context.WithTimeout(ctx, 500*time.Millisecond)
	defer stop()
	if _, _, err := conn.Read(short); err == nil {
		t.Fatal("own addr was rejected")
	}
}

// Two peers behind one NAT share an IP. The second must not be able to
// claim the first one's UDP address and receive its audio.
func TestMediaAddrCannotBeStolen(t *testing.T) {
	_, hs, _ := testServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	dial := func() (*websocket.Conn, chan proto.ErrorResponse) {
		t.Helper()
		conn, _, err := websocket.Dial(ctx, wsURL(hs), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.CloseNow() })
		errs := make(chan proto.ErrorResponse, 8)
		go func() {
			for {
				_, b, err := conn.Read(ctx)
				if err != nil {
					return
				}
				var env proto.Envelope
				if json.Unmarshal(b, &env) != nil || env.Type != proto.RError {
					continue
				}
				var e proto.ErrorResponse
				json.Unmarshal(env.Data, &e)
				select {
				case errs <- e:
				default:
				}
			}
		}()
		return conn, errs
	}
	write := func(conn *websocket.Conn, addr string) {
		t.Helper()
		data, _ := json.Marshal(proto.MediaAddrRequest{Addr: addr})
		b, _ := json.Marshal(proto.Envelope{Type: proto.TMediaAddr, Data: data})
		if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatal(err)
		}
	}

	first, firstErrs := dial()
	second, secondErrs := dial()
	addr := "127.0.0.1:5001"
	write(first, addr)
	// First claim must be accepted: no error frame.
	select {
	case e := <-firstErrs:
		t.Fatalf("first claim rejected: %q", e.Code)
	case <-time.After(300 * time.Millisecond):
	}
	write(second, addr)
	select {
	case e := <-secondErrs:
		if e.Code != "bad-addr" {
			t.Fatalf("second claim: code = %q, want bad-addr", e.Code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second claim was silently accepted")
	}
}

func TestRestrictedRoleCannotSpeak(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := server.DefaultConfig()
	udp, _ := net.ListenPacket("udp", "127.0.0.1:0")
	defer udp.Close()
	cfg.MediaListen = udp.LocalAddr().String()
	// Everyone unknown lands in "listener": may enter and hear, may not speak.
	cfg.DefaultRole = "listener"

	srv := server.New(cfg, log)
	hs := httptest.NewServer(srv.Handler())
	defer hs.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv.ServeMedia(ctx, udp)

	sink := newCaptureSink()
	s := newClient(t, wsURL(hs), "muted-guy", 2, sink)
	go s.Connect(ctx)
	<-s.Ready()
	s.SetSource(client.NewToneSource(440, 1.0))
	s.SetPTT(true)
	go s.StartCapture(ctx)

	select {
	case <-waitEvent(s, "cannot speak", 5*time.Second):
	case <-time.After(6 * time.Second):
		t.Fatal("server did not reject speaking")
	}
}

// A muted sender must not reach anyone, even while it keeps pushing sealed
// frames at the relay. Mute is local (the server only sees "speaking"), so
// this checks the client stops transmitting and the peer's sink stays empty.
func TestMutedClientSendsNothing(t *testing.T) {
	_, hs, _ := testServer(t)
	url := wsURL(hs)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sinkA, sinkB := newCaptureSink(), newCaptureSink()
	a := newClient(t, url, "alice", 2, sinkA)
	b := newClient(t, url, "bob", 2, sinkB)
	go a.Connect(ctx)
	go b.Connect(ctx)
	for name, s := range map[string]*client.Session{"alice": a, "bob": b} {
		select {
		case <-s.Ready():
		case <-time.After(5 * time.Second):
			t.Fatalf("%s never joined", name)
		}
	}

	a.SetMuted(true)
	a.SetSource(client.NewToneSource(440, 1.5))
	a.SetPTT(true) // PTT overrides VAD, but not mute
	go a.StartCapture(ctx)

	if n := sinkB.waitFor(5, 2*time.Second); n != 0 {
		t.Fatalf("bob received %d frames from a muted sender, want 0", n)
	}
}

func TestReconnectsAfterNetworkDrop(t *testing.T) {
	if testing.Short() {
		t.Skip("takes a heartbeat timeout")
	}
	_, hs, _ := testServer(t)
	url := wsURL(hs)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s := newClient(t, url, "alice", 2, &client.DiscardSink{})
	go s.Connect(ctx)
	<-s.Ready()
	// Drop stale status lines so the wait below sees the reconnect itself.
	for len(s.Events) > 0 {
		<-s.Events
	}

	// Restart the listener on the same address: the old socket dies,
	// the client must dial again by itself.
	addr := hs.Listener.Addr().String()
	hs.Close()
	hs2 := httptest.NewUnstartedServer(hs.Config.Handler)
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Skipf("cannot rebind %s: %v", addr, err)
	}
	hs2.Listener = l
	hs2.Start()
	t.Cleanup(hs2.Close)

	// The session reports the drop, retries, and rejoins on its own.
	select {
	case <-waitEvent(s, "retry in", 10*time.Second):
	case <-time.After(11 * time.Second):
		t.Fatal("client never noticed the drop")
	}
	select {
	case <-waitEvent(s, "connected to", 10*time.Second):
	case <-time.After(11 * time.Second):
		t.Fatal("client did not reconnect after the network drop")
	}
}

var _ = proto.Version
