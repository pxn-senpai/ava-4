package server_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"tsopen/internal/client"
	"tsopen/internal/proto"
	"tsopen/internal/server"

	"github.com/coder/websocket"
)

// resumeServer is testServer plus an explicit resume window.
func resumeServer(t *testing.T, ttl time.Duration) (*server.Server, *httptest.Server) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := server.DefaultConfig()
	cfg.Codec = "adpcm"
	cfg.ResumeTTL = ttl

	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.MediaListen = udp.LocalAddr().String()

	srv := server.New(cfg, log)
	hs := httptest.NewServer(srv.Handler())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	t.Cleanup(hs.Close)
	t.Cleanup(func() { udp.Close() })
	srv.ServeMedia(ctx, udp)
	return srv, hs
}

// proxy forwards TCP to upstream and can cut every live link on demand, which
// is the only honest way to simulate a network drop in-process.
type proxy struct {
	ln     net.Listener
	target string
	mu     sync.Mutex
	conns  map[net.Conn]struct{}
}

func newProxy(t *testing.T, target string) *proxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &proxy{ln: ln, target: target, conns: map[net.Conn]struct{}{}}
	go p.serve()
	t.Cleanup(func() { ln.Close(); p.cut() })
	return p
}

func (p *proxy) url() string { return "ws://" + p.ln.Addr().String() + "/ws" }

func (p *proxy) serve() {
	for {
		in, err := p.ln.Accept()
		if err != nil {
			return
		}
		out, err := net.Dial("tcp", p.target)
		if err != nil {
			in.Close()
			continue
		}
		p.mu.Lock()
		p.conns[in], p.conns[out] = struct{}{}, struct{}{}
		p.mu.Unlock()
		go func() { io.Copy(out, in); p.cutOne(in) }()
		go func() { io.Copy(in, out); p.cutOne(out) }()
	}
}

func (p *proxy) cutOne(c net.Conn) {
	p.mu.Lock()
	delete(p.conns, c)
	p.mu.Unlock()
	c.Close()
}

// cut drops every link in flight, like a cable pull.
func (p *proxy) cut() {
	p.mu.Lock()
	conns := p.conns
	p.conns = map[net.Conn]struct{}{}
	p.mu.Unlock()
	for c := range conns {
		c.Close()
	}
}

// handshake dials, sends one envelope and returns the first reply.
func handshake(t *testing.T, url, typ string, req any) proto.Envelope {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	raw, _ := json.Marshal(req)
	env, _ := json.Marshal(proto.Envelope{Type: typ, Data: raw})
	if err := conn.Write(ctx, websocket.MessageText, env); err != nil {
		t.Fatal(err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var out proto.Envelope
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestResumeReclaimsSession(t *testing.T) {
	_, hs := resumeServer(t, time.Minute)
	url := wsURL(hs)
	id := newResumeID(t)

	wel := handshake(t, url, proto.TLogin, proto.LoginRequest{Name: "alice", Identity: id})
	if wel.Type != proto.RWelcome {
		t.Fatalf("login reply = %q, want %q", wel.Type, proto.RWelcome)
	}
	var first proto.WelcomeResponse
	if err := json.Unmarshal(wel.Data, &first); err != nil {
		t.Fatal(err)
	}
	if first.ResumeToken == "" {
		t.Fatal("server issued no resume token")
	}

	got := resumeSigned(t, url, first.ResumeToken, id)
	if got.Type != proto.RWelcome {
		t.Fatalf("resume reply = %q, want %q", got.Type, proto.RWelcome)
	}
	var again proto.WelcomeResponse
	if err := json.Unmarshal(got.Data, &again); err != nil {
		t.Fatal(err)
	}
	if again.SessionID != first.SessionID || again.MediaID != first.MediaID {
		t.Fatalf("resume gave session %q/media %d, want %q/%d",
			again.SessionID, again.MediaID, first.SessionID, first.MediaID)
	}
	if again.ResumeToken == first.ResumeToken {
		t.Fatal("resume token was not rotated")
	}
}

// TestResumeRejectsWrongIdentity: a leaked token alone must not hijack a seat.
func TestResumeRejectsWrongIdentity(t *testing.T) {
	_, hs := resumeServer(t, time.Minute)
	url := wsURL(hs)
	id := newResumeID(t)

	wel := handshake(t, url, proto.TLogin, proto.LoginRequest{Name: "alice", Identity: id})
	var first proto.WelcomeResponse
	json.Unmarshal(wel.Data, &first)

	got := handshake(t, url, proto.TResume, proto.ResumeRequest{Token: first.ResumeToken, Identity: newResumeID(t)})
	if got.Type != proto.RError {
		t.Fatalf("resume with foreign identity = %q, want %q", got.Type, proto.RError)
	}
}

// TestResumeNeedsSignature: on plain ws:// a sniffed token plus the public
// fingerprint is not enough; the caller must sign the server's nonce.
func TestResumeNeedsSignature(t *testing.T) {
	_, hs := resumeServer(t, time.Minute)
	url := wsURL(hs)
	id := newResumeID(t)

	wel := handshake(t, url, proto.TLogin, proto.LoginRequest{Name: "alice", Identity: id})
	var first proto.WelcomeResponse
	json.Unmarshal(wel.Data, &first)

	// First leg: no signature, so the server must only hand out a nonce.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	send := func(req proto.ResumeRequest) proto.Envelope {
		raw, _ := json.Marshal(req)
		env, _ := json.Marshal(proto.Envelope{Type: proto.TResume, Data: raw})
		if err := conn.Write(ctx, websocket.MessageText, env); err != nil {
			t.Fatal(err)
		}
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var out proto.Envelope
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	chal := send(proto.ResumeRequest{Token: first.ResumeToken, Identity: id})
	if chal.Type != proto.RChallenge {
		t.Fatalf("unsigned resume = %q, want %q", chal.Type, proto.RChallenge)
	}
	// Second leg with a bogus signature is refused.
	bad := make([]byte, ed25519.SignatureSize)
	got := send(proto.ResumeRequest{Token: first.ResumeToken, Identity: id, Sig: bad})
	if got.Type != proto.RError {
		t.Fatalf("bogus signature resume = %q, want %q", got.Type, proto.RError)
	}
}

func TestExpiredResumeFallsBackToLogin(t *testing.T) {
	_, hs := resumeServer(t, 50*time.Millisecond)
	url := wsURL(hs)
	id := newResumeID(t)

	wel := handshake(t, url, proto.TLogin, proto.LoginRequest{Name: "alice", Identity: id})
	var first proto.WelcomeResponse
	json.Unmarshal(wel.Data, &first)

	time.Sleep(120 * time.Millisecond)
	got := resumeSigned(t, url, first.ResumeToken, id)
	if got.Type != proto.RError {
		t.Fatalf("expired resume = %q, want %q", got.Type, proto.RError)
	}
}

var (
	testResumeKeysMu sync.Mutex
	testResumeKeys   = map[string]ed25519.PrivateKey{}
)

func newResumeID(t *testing.T) string {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := hex.EncodeToString(pub)
	testResumeKeysMu.Lock()
	testResumeKeys[id] = priv
	testResumeKeysMu.Unlock()
	return id
}

// resumeSigned runs the two-leg resume: ask for a challenge, sign the proof,
// resend, return the server's answer.
func resumeSigned(t *testing.T, url, token, identity string) proto.Envelope {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	send := func(req proto.ResumeRequest) proto.Envelope {
		raw, _ := json.Marshal(req)
		env, _ := json.Marshal(proto.Envelope{Type: proto.TResume, Data: raw})
		if err := conn.Write(ctx, websocket.MessageText, env); err != nil {
			t.Fatal(err)
		}
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var out proto.Envelope
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	first := send(proto.ResumeRequest{Token: token, Identity: identity})
	if first.Type != proto.RChallenge {
		return first
	}
	// The test key is seeded from identity so it can sign; see newSignerID.
	var ch proto.ChallengeResponse
	json.Unmarshal(first.Data, &ch)
	testResumeKeysMu.Lock()
	priv := testResumeKeys[identity]
	testResumeKeysMu.Unlock()
	if priv == nil {
		t.Fatal("resumeSigned: unknown test identity")
	}
	sig := ed25519.Sign(priv, proto.ResumeProof(ch.Nonce, token, identity))
	return send(proto.ResumeRequest{Token: token, Identity: identity, Sig: sig})
}

// TestSessionResumesAfterDrop is the real case: a live client whose link dies
// reconnects on its own and keeps its session, media id and channel seat.
func TestSessionResumesAfterDrop(t *testing.T) {
	_, hs := resumeServer(t, time.Minute)
	p := newProxy(t, hs.Listener.Addr().String())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	id, err := client.LoadOrCreateIdentity(t.TempDir() + "/id.key")
	if err != nil {
		t.Fatal(err)
	}
	s := client.New(client.Options{
		URL: p.url(), Name: "alice", Channel: 2, Codec: "adpcm",
		Identity: id, MediaAddr: "127.0.0.1:0",
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	defer s.Close()
	go s.Connect(ctx)
	select {
	case <-s.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("never joined")
	}
	first := s.SessionID()
	_, _, _, firstCh := s.Snapshot()

	p.cut()

	// Wait for the client to actually notice the drop and rejoin, otherwise
	// the assertions below pass on the pre-drop state.
	dropped, rejoined := false, false
	dropDeadline := time.After(6 * time.Second)
	for !rejoined {
		select {
		case ev := <-s.Events:
			if strings.HasPrefix(ev, "disconnected") {
				dropped = true
			}
			if dropped && strings.HasPrefix(ev, "joined channel") {
				rejoined = true
			}
		case <-dropDeadline:
			t.Fatal("client never dropped or never resumed")
		}
	}
	if got := s.SessionID(); got != first {
		t.Fatalf("after resume session = %q, want %q", got, first)
	}
	if _, _, _, ch := s.Snapshot(); ch != firstCh {
		t.Fatalf("after resume channel = %d, want %d", ch, firstCh)
	}
	if s.MemberCount() == 0 {
		t.Fatal("roster empty after resume")
	}
}
