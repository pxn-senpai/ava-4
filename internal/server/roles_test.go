package server_test

// Role grants over the real protocol: TUsers lists the table, TGrant sets a
// role, the ladder in grant() decides who may touch whom, and a grant
// outlives a restart because it lands in the state file.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"tsopen/internal/proto"
	"tsopen/internal/server"
)

// roleServer is modServer with a state file so grants can be restarted onto.
func roleServer(t *testing.T, stateFile string) *httptest.Server {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := server.DefaultConfig()
	cfg.Codec = "adpcm"
	cfg.ResumeTTL = time.Minute
	cfg.StateFile = stateFile
	cfg.Users["a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"] = server.UserConfig{Name: "root", Role: "admin"}
	cfg.Users["c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3"] = server.UserConfig{Name: "alice", Role: "moderator"}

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
	return hs
}

// users asks for the role table and returns it.
func (c *modClient) users(t *testing.T) proto.UsersResponse {
	t.Helper()
	c.send(t, proto.TUsers, struct{}{})
	env := c.readUntil(t, proto.RUsers, proto.RError)
	if env.Type != proto.RUsers {
		var e proto.ErrorResponse
		_ = json.Unmarshal(env.Data, &e)
		t.Fatalf("TUsers rejected: %s", e.Text)
	}
	var u proto.UsersResponse
	if err := json.Unmarshal(env.Data, &u); err != nil {
		t.Fatal(err)
	}
	return u
}

// roleOf finds one identity in a UsersResponse; ok is false when absent.
func roleOf(u proto.UsersResponse, id string) (string, bool) {
	for _, e := range u.Users {
		if e.Identity == id {
			return e.Role, true
		}
	}
	return "", false
}

func TestGrantSetsRoleForIdentity(t *testing.T) {
	hs := roleServer(t, "")
	url := wsURL(hs)

	root, _ := loginMod(t, url, "root", "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1")
	guest, _ := loginMod(t, url, "bob", "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2")

	root.send(t, proto.TGrant, proto.GrantRequest{Identity: "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2", Role: "moderator"})
	env := root.readUntil(t, proto.RUsers, proto.RError)
	if env.Type != proto.RUsers {
		t.Fatalf("grant rejected: %s", env.Data)
	}

	table := root.users(t)
	if r, ok := roleOf(table, "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2"); !ok || r != "moderator" {
		t.Fatalf("b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2 role = %q (present=%v), want moderator", r, ok)
	}
	// The grant is pushed to the live session, so bob's roster shows it. Bob's
	// queue also holds the roster from login time, so wait for the updated one.
	deadline := time.Now().Add(5 * time.Second)
	for {
		var rr proto.RosterEvent
		if err := json.Unmarshal(guest.readUntil(t, proto.RRoster).Data, &rr); err != nil {
			t.Fatal(err)
		}
		seen := false
		for _, m := range rr.Members {
			if m.Name != "bob" {
				continue
			}
			seen = true
			if m.Role == "moderator" {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("bob roster role never became moderator (present=%v)", seen)
		}
	}
}

func TestGrantAcceptsSessionID(t *testing.T) {
	hs := roleServer(t, "")
	url := wsURL(hs)

	root, _ := loginMod(t, url, "root", "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1")
	_, welBob := loginMod(t, url, "bob", "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2")

	root.send(t, proto.TGrant, proto.GrantRequest{Identity: welBob.SessionID, Role: "listener"})
	env := root.readUntil(t, proto.RUsers, proto.RError)
	if env.Type != proto.RUsers {
		t.Fatalf("grant by session id rejected: %s", env.Data)
	}
	// Resolved to the identity, so the grant outlives the session.
	if r, ok := roleOf(root.users(t), "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2"); !ok || r != "listener" {
		t.Fatalf("b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2 role = %q (present=%v), want listener", r, ok)
	}
}

func TestGrantRejectsRoleAboveOwn(t *testing.T) {
	hs := roleServer(t, "")
	url := wsURL(hs)

	alice, _ := loginMod(t, url, "alice", "c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3")
	loginMod(t, url, "bob", "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2")

	alice.send(t, proto.TGrant, proto.GrantRequest{Identity: "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2", Role: "admin"})
	if env := alice.readUntil(t, proto.RUsers, proto.RError); env.Type != proto.RError {
		t.Fatal("moderator granted admin, above their own rank")
	}
}

func TestGrantRejectsEqualOrHigherTarget(t *testing.T) {
	hs := roleServer(t, "")
	url := wsURL(hs)

	alice, _ := loginMod(t, url, "alice", "c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3")
	loginMod(t, url, "carol", "c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3") // second moderator, equal rank

	alice.send(t, proto.TGrant, proto.GrantRequest{Identity: "c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3", Role: "guest"})
	if env := alice.readUntil(t, proto.RUsers, proto.RError); env.Type != proto.RError {
		t.Fatal("moderator demoted an equal-rank moderator")
	}
}

func TestGrantRejectsConfigPinnedRole(t *testing.T) {
	hs := roleServer(t, "")
	url := wsURL(hs)

	root, _ := loginMod(t, url, "root", "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1")
	loginMod(t, url, "alice", "c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3")

	root.send(t, proto.TGrant, proto.GrantRequest{Identity: "c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3", Role: "guest"})
	if env := root.readUntil(t, proto.RUsers, proto.RError); env.Type != proto.RError {
		t.Fatal("admin overrode a role pinned in the config")
	}
	if r, _ := roleOf(root.users(t), "c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3"); r != "moderator" {
		t.Fatalf("c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3 role = %q, want moderator from config", r)
	}
}

func TestGrantRejectsUnknownRole(t *testing.T) {
	hs := roleServer(t, "")
	url := wsURL(hs)

	root, _ := loginMod(t, url, "root", "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1")
	loginMod(t, url, "bob", "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2")

	root.send(t, proto.TGrant, proto.GrantRequest{Identity: "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2", Role: "god"})
	if env := root.readUntil(t, proto.RUsers, proto.RError); env.Type != proto.RError {
		t.Fatal("unknown role accepted")
	}
}

func TestGuestCannotListOrGrantRoles(t *testing.T) {
	hs := roleServer(t, "")
	url := wsURL(hs)

	guest, _ := loginMod(t, url, "bob", "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2")
	loginMod(t, url, "vic", "d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4")

	guest.send(t, proto.TUsers, struct{}{})
	if env := guest.readUntil(t, proto.RUsers, proto.RError); env.Type != proto.RError {
		t.Fatal("guest listed the role table")
	}
	guest.send(t, proto.TGrant, proto.GrantRequest{Identity: "d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4", Role: "moderator"})
	if env := guest.readUntil(t, proto.RUsers, proto.RError); env.Type != proto.RError {
		t.Fatal("guest granted a role")
	}
}

// A grant is stored under an identity, so a target that is not a 64-hex
// ed25519 public key must be refused: otherwise a stale session id would
// persist as a user who can never log in.
func TestGrantRejectsNonIdentityTarget(t *testing.T) {
	hs := roleServer(t, "")
	url := wsURL(hs)

	root, _ := loginMod(t, url, "root", "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1")
	for _, bad := range []string{"e328f01e13761950", "not-a-key", "b2b2b2"} {
		root.send(t, proto.TGrant, proto.GrantRequest{Identity: bad, Role: "moderator"})
		if env := root.readUntil(t, proto.RUsers, proto.RError); env.Type != proto.RError {
			t.Fatalf("%q accepted as an identity", bad)
		}
	}
}

func TestGrantSurvivesRestart(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "state.json")

	hs := roleServer(t, stateFile)
	url := wsURL(hs)
	root, _ := loginMod(t, url, "root", "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1")
	root.send(t, proto.TGrant, proto.GrantRequest{Identity: "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2", Role: "listener"})
	if env := root.readUntil(t, proto.RUsers, proto.RError); env.Type != proto.RUsers {
		t.Fatalf("grant rejected: %s", env.Data)
	}

	// Second server, same file: the grant is still there.
	hs2 := roleServer(t, stateFile)
	root2, _ := loginMod(t, wsURL(hs2), "root", "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1")
	if r, ok := roleOf(root2.users(t), "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2"); !ok || r != "listener" {
		t.Fatalf("after restart b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2 role = %q (present=%v), want listener", r, ok)
	}
}
