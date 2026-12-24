package server_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"testing"
	"time"

	"tsopen/internal/proto"
	"tsopen/internal/server"

	"github.com/coder/websocket"
)

// modServer is a testServer whose roles give alice moderation rights.
func modServer(t *testing.T) (*server.Server, *httptest.Server) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := server.DefaultConfig()
	cfg.Codec = "adpcm"
	cfg.ResumeTTL = time.Minute
	cfg.Users["fp-mod"] = server.UserConfig{Name: "alice", Role: "moderator"}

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

// modClient stays connected so it can receive unsolicited RMod / errors.
type modClient struct {
	conn *websocket.Conn
}

func loginMod(t *testing.T, url, name, identity string) (*modClient, proto.WelcomeResponse) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	raw, _ := json.Marshal(proto.LoginRequest{Name: name, Identity: identity})
	env, _ := json.Marshal(proto.Envelope{Type: proto.TLogin, Data: raw})
	if err := conn.Write(ctx, websocket.MessageText, env); err != nil {
		t.Fatal(err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var reply proto.Envelope
	if err := json.Unmarshal(data, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Type != proto.RWelcome {
		t.Fatalf("login reply = %q, want %q", reply.Type, proto.RWelcome)
	}
	var wel proto.WelcomeResponse
	if err := json.Unmarshal(reply.Data, &wel); err != nil {
		t.Fatal(err)
	}
	return &modClient{conn: conn}, wel
}

// send posts one request without waiting for the reply.
func (c *modClient) send(t *testing.T, typ string, req any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	raw, _ := json.Marshal(req)
	env, _ := json.Marshal(proto.Envelope{Type: typ, Data: raw})
	if err := c.conn.Write(ctx, websocket.MessageText, env); err != nil {
		t.Fatal(err)
	}
}

// readUntil returns the first envelope of one of the wanted types.
func (c *modClient) readUntil(t *testing.T, want ...string) proto.Envelope {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, data, err := c.conn.Read(ctx)
		cancel()
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		var env proto.Envelope
		if err := json.Unmarshal(data, &env); err != nil {
			t.Fatal(err)
		}
		for _, w := range want {
			if env.Type == w {
				return env
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no envelope of %v arrived in time (last was %q)", want, env.Type)
		}
	}
}

func TestModeratorMutesAndUnmutes(t *testing.T) {
	_, hs := modServer(t)
	url := wsURL(hs)

	alice, _ := loginMod(t, url, "alice", "fp-mod")
	bob, welB := loginMod(t, url, "bob", "fp-guest")

	// Moderator mutes bob.
	alice.send(t, proto.TMod, proto.ModRequest{Action: "mute", Target: welB.SessionID})
	env := bob.readUntil(t, proto.RMod, proto.RError)
	if env.Type == proto.RError {
		t.Fatalf("mute failed: %s", env.Data)
	}
	var mod proto.ModResponse
	if err := json.Unmarshal(env.Data, &mod); err != nil {
		t.Fatal(err)
	}
	if mod.Action != "mute" || mod.Target != welB.SessionID || !mod.Muted {
		t.Fatalf("bad mod event: %+v", mod)
	}

	// Bob tries to speak while server-muted; the gate must reject him.
	bob.send(t, proto.TSpeak, proto.SpeakRequest{On: true})
	errEnv := bob.readUntil(t, proto.RError)
	if errEnv.Type != proto.RError {
		t.Fatal("server-muted bob was allowed to speak")
	}
	var er proto.ErrorResponse
	if err := json.Unmarshal(errEnv.Data, &er); err != nil {
		t.Fatal(err)
	}
	if er.Code != "muted" {
		t.Fatalf("speak error code = %q, want %q", er.Code, "muted")
	}

	alice.send(t, proto.TMod, proto.ModRequest{Action: "unmute", Target: welB.SessionID})
	env = bob.readUntil(t, proto.RMod)
	if err := json.Unmarshal(env.Data, &mod); err != nil {
		t.Fatal(err)
	}
	if mod.Action != "unmute" || mod.Muted {
		t.Fatalf("bad unmute event: %+v", mod)
	}
}

func TestModerationRejectsSameRank(t *testing.T) {
	_, hs := modServer(t)
	url := wsURL(hs)

	// Two moderators: neither outranks the other.
	alice, _ := loginMod(t, url, "alice", "fp-mod")
	_, welB := loginMod(t, url, "carol", "fp-mod")

	alice.send(t, proto.TMod, proto.ModRequest{Action: "mute", Target: welB.SessionID})
	env := alice.readUntil(t, proto.RError, proto.RMod)
	if env.Type != proto.RError {
		t.Fatal("moderator muted an equal-rank moderator")
	}
}

func TestGuestCannotModerate(t *testing.T) {
	_, hs := modServer(t)
	url := wsURL(hs)

	guest, _ := loginMod(t, url, "bob", "fp-guest")
	_, welV := loginMod(t, url, "victor", "fp-guest")

	guest.send(t, proto.TMod, proto.ModRequest{Action: "kick", Target: welV.SessionID})
	env := guest.readUntil(t, proto.RError, proto.RMod)
	if env.Type != proto.RError {
		t.Fatal("guest without PermKick performed a kick")
	}
}

func TestKickDropsWithoutResumeTombstone(t *testing.T) {
	_, hs := modServer(t)
	url := wsURL(hs)

	alice, _ := loginMod(t, url, "alice", "fp-mod")
	bobID := newResumeID(t)
	_, welB := loginMod(t, url, "bob", bobID)

	alice.send(t, proto.TMod, proto.ModRequest{Action: "kick", Target: welB.SessionID})

	// Bob reconnects with his old resume token; a kick must have burned it.
	reply := resumeSigned(t, url, welB.ResumeToken, bobID)
	if reply.Type != proto.RError {
		t.Fatal("kicked member reclaimed its session via resume")
	}
}

func TestBanBlocksRelogin(t *testing.T) {
	_, hs := modServer(t)
	url := wsURL(hs)

	alice, _ := loginMod(t, url, "alice", "fp-mod")
	_, welB := loginMod(t, url, "bob", "fp-guest")

	alice.send(t, proto.TMod, proto.ModRequest{Action: "ban", Target: welB.SessionID, Duration: int(time.Hour.Seconds())})

	// Bob may not log back in with the banned identity.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	raw, _ := json.Marshal(proto.LoginRequest{Name: "bob", Identity: "fp-guest"})
	env, _ := json.Marshal(proto.Envelope{Type: proto.TLogin, Data: raw})
	if err := conn.Write(ctx, websocket.MessageText, env); err != nil {
		t.Fatal(err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var reply proto.Envelope
	if err := json.Unmarshal(data, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Type != proto.RError {
		t.Fatal("banned member logged back in")
	}
	var er proto.ErrorResponse
	if err := json.Unmarshal(reply.Data, &er); err != nil {
		t.Fatal(err)
	}
	if er.Code != "banned" {
		t.Fatalf("relogin error code = %q, want %q", er.Code, "banned")
	}
}
