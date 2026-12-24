package server_test

// Persistence over real paths: channels are mutated through the admin
// WebSocket edit, bans through AddBan/RemoveBan, restarts through a second
// server on the same file. The roster is read from a logged-in client, so
// nothing here touches server internals.

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"tsopen/internal/client"
	"tsopen/internal/proto"
	"tsopen/internal/server"
)

// stateEnv is a running server whose channels and bans live in a file, with
// the identity at idPath holding admin so channel edits are allowed.
type stateEnv struct {
	srv *server.Server
	url string
	id  string // path of the admin identity
}

func startStateEnv(t *testing.T, path, idPath string) *stateEnv {
	t.Helper()
	id, err := client.LoadOrCreateIdentity(idPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := server.DefaultConfig()
	cfg.Codec = "adpcm"
	cfg.StateFile = path
	cfg.Users[id.Fingerprint()] = server.UserConfig{Name: "admin", Role: "admin"}

	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.MediaListen = udp.LocalAddr().String()
	srv := server.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(hs.Close)
	t.Cleanup(func() { udp.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	srv.ServeMedia(ctx, udp)
	return &stateEnv{srv: srv, url: wsURL(hs), id: idPath}
}

// rosterNames returns "name@order" for every channel, in roster order.
func rosterNames(s *client.Session) []string {
	chans, _, _, _ := s.Snapshot()
	out := make([]string, 0, len(chans))
	for _, c := range chans {
		out = append(out, c.Name+"@"+string(rune('0'+c.Order)))
	}
	return out
}

// TestChannelsSurviveRestart: a create, a rename and a delete must all be on
// disk when the process comes back.
func TestChannelsSurviveRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	idPath := filepath.Join(t.TempDir(), "admin.key")

	first := startStateEnv(t, path, idPath)
	admin := loggedIn(t, first.url, "admin", 1, idPath)

	name := "Gaming"
	if err := admin.EditChannel(proto.ChannelEditRequest{Action: "create", Name: &name}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "Gaming in roster", func() bool {
		_, ok := hasChannel(roster(admin), "Gaming")
		return ok
	})

	renamed := "General chat"
	if err := admin.EditChannel(proto.ChannelEditRequest{Action: "edit", ID: 2, Name: &renamed}); err != nil {
		t.Fatal(err)
	}
	if err := admin.EditChannel(proto.ChannelEditRequest{Action: "delete", ID: 3}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "delete from roster", func() bool {
		_, ok := hasChannel(roster(admin), "Private")
		return !ok
	})
	admin.Close()

	second := startStateEnv(t, path, idPath)
	viewer := loggedIn(t, second.url, "viewer", 1, idPath)
	waitFor(t, "persisted roster", func() bool {
		got := rosterNames(viewer)
		want := []string{"Lobby@0", "General chat@1", "Gaming@2"}
		if len(got) != len(want) {
			return false
		}
		for i := range want {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	})
}

// banned reports whether identity appears in the server's ban list.
func banned(s *server.Server, identity string) bool {
	for _, b := range s.Bans() {
		if b.Identity == identity {
			return true
		}
	}
	return false
}

// TestBansSurviveRestart keeps a permanent ban and a timed one alive.
func TestBansSurviveRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	first := startStateEnv(t, path, filepath.Join(t.TempDir(), "a.key"))
	first.srv.AddBan("fp-mallory", "spam", 0)
	first.srv.AddBan("fp-troll", "noise", time.Hour)

	restarted := startStateEnv(t, path, filepath.Join(t.TempDir(), "b.key"))
	if got := len(restarted.srv.Bans()); got != 2 {
		t.Fatalf("bans after restart = %d, want 2", got)
	}
	if !banned(restarted.srv, "fp-mallory") {
		t.Fatal("permanent ban lost")
	}
	if !banned(restarted.srv, "fp-troll") {
		t.Fatal("timed ban lost")
	}
}

// TestExpiredBanDroppedOnRestart: a ban whose deadline passed while the
// server was down must not come back.
func TestExpiredBanDroppedOnRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	first := startStateEnv(t, path, filepath.Join(t.TempDir(), "a.key"))
	first.srv.AddBan("fp-gone", "temp", 40*time.Millisecond)
	time.Sleep(80 * time.Millisecond)

	restarted := startStateEnv(t, path, filepath.Join(t.TempDir(), "b.key"))
	if got := len(restarted.srv.Bans()); got != 0 {
		t.Fatalf("expired ban survived restart: %d entries", got)
	}
}

// TestUnbanPersists: lifting a ban must stick across a restart.
func TestUnbanPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	first := startStateEnv(t, path, filepath.Join(t.TempDir(), "a.key"))
	first.srv.AddBan("fp-mallory", "spam", 0)
	if !first.srv.RemoveBan("fp-mallory") {
		t.Fatal("RemoveBan reported nothing removed")
	}
	restarted := startStateEnv(t, path, filepath.Join(t.TempDir(), "b.key"))
	if banned(restarted.srv, "fp-mallory") {
		t.Fatal("unbanned identity still banned after restart")
	}
}

// TestStateFileIsPrivate: the file holds channel passwords.
func TestStateFileIsPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	first := startStateEnv(t, path, filepath.Join(t.TempDir(), "a.key"))
	first.srv.AddBan("fp-x", "r", 0)
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("state file mode = %o, want 600", perm)
	}
}

// TestCorruptStateDoesNotWipeConfig: a broken file must not take the server
// down or silently drop the configured channels.
func TestCorruptStateDoesNotWipeConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := startStateEnv(t, path, filepath.Join(t.TempDir(), "a.key"))
	viewer := loggedIn(t, env.url, "viewer", 1, filepath.Join(t.TempDir(), "v.key"))
	waitFor(t, "config channels after corrupt state", func() bool {
		return len(roster(viewer)) > 0
	})
}
