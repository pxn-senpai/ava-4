package server_test

// Channel management over the real WebSocket path: create, rename, move,
// delete, plus the permission check that keeps guests out.

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"testing"
	"time"

	"tsopen/internal/client"
	"tsopen/internal/proto"
	"tsopen/internal/server"
)

// adminServer starts a server where the identity at idPath is an admin.
// DefaultConfig grants nobody a role, so the identity must be listed.
func adminServer(t *testing.T, idPath string) (*httptest.Server, *server.Server) {
	t.Helper()
	seed, err := client.LoadOrCreateIdentity(idPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := server.DefaultConfig()
	cfg.Codec = "adpcm"
	cfg.Users[seed.Fingerprint()] = server.UserConfig{Name: "admin", Role: "admin"}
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
	return hs, srv
}

// loggedIn connects one client, waits until it is ready and returns it.
func loggedIn(t *testing.T, url, name string, ch int, idPath ...string) *client.Session {
	t.Helper()
	path := t.TempDir() + "/id.key"
	if len(idPath) > 0 {
		path = idPath[0]
	}
	id, err := client.LoadOrCreateIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	s := client.New(client.Options{
		URL: url, Name: name, Channel: ch, Codec: "adpcm",
		Identity: id, Sink: newCaptureSink(), MediaAddr: "127.0.0.1:0",
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	t.Cleanup(func() { s.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go s.Connect(ctx)
	select {
	case <-s.Ready():
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not become ready", name)
	}
	return s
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

func hasChannel(roster []proto.Channel, name string) (proto.Channel, bool) {
	for _, c := range roster {
		if c.Name == name {
			return c, true
		}
	}
	return proto.Channel{}, false
}

// roster is the channel list as the client last saw it.
func roster(s *client.Session) []proto.Channel {
	chans, _, _, _ := s.Snapshot()
	return chans
}

func TestChannelCreateRenameMoveDelete(t *testing.T) {
	idPath := t.TempDir() + "/admin.key"
	hs, _ := adminServer(t, idPath)
	s := loggedIn(t, wsURL(hs), "admin", 1, idPath)

	name := "Ops"
	if err := s.EditChannel(proto.ChannelEditRequest{Action: "create", Name: &name}); err != nil {
		t.Fatal(err)
	}
	var created proto.Channel
	waitFor(t, "created channel in roster", func() bool {
		c, ok := hasChannel(roster(s), "Ops")
		created = c
		return ok
	})

	renamed, order := "Ops desk", 7
	if err := s.EditChannel(proto.ChannelEditRequest{Action: "edit", ID: created.ID, Name: &renamed}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "rename in roster", func() bool {
		_, ok := hasChannel(roster(s), "Ops desk")
		return ok
	})

	if err := s.EditChannel(proto.ChannelEditRequest{Action: "move", ID: created.ID, Order: &order}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "reorder in roster", func() bool {
		c, ok := hasChannel(roster(s), "Ops desk")
		return ok && c.Order == order
	})

	if err := s.EditChannel(proto.ChannelEditRequest{Action: "delete", ID: created.ID}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "delete from roster", func() bool {
		_, ok := hasChannel(roster(s), "Ops desk")
		return !ok
	})
}

func TestChannelEditNeedsPermission(t *testing.T) {
	_, hs, _ := testServer(t)
	guest := loggedIn(t, wsURL(hs), "guest", 1) // DefaultRole is guest: no channel rights
	errEv := waitEvent(guest, "cannot edit channels", 5*time.Second)

	name := "Sneaky"
	if err := guest.EditChannel(proto.ChannelEditRequest{Action: "create", Name: &name}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-errEv:
	case <-time.After(5 * time.Second):
		t.Fatal("guest channel create was not refused")
	}
	if _, ok := hasChannel(roster(guest), "Sneaky"); ok {
		t.Fatal("guest created a channel anyway")
	}
}

func TestDeleteChannelMovesMembersToLobby(t *testing.T) {
	idPath := t.TempDir() + "/admin.key"
	hs, _ := adminServer(t, idPath)
	admin := loggedIn(t, wsURL(hs), "admin", 1, idPath)

	name := "Temp"
	if err := admin.EditChannel(proto.ChannelEditRequest{Action: "create", Name: &name}); err != nil {
		t.Fatal(err)
	}
	var ch proto.Channel
	waitFor(t, "temp channel", func() bool {
		c, ok := hasChannel(roster(admin), "Temp")
		ch = c
		return ok
	})

	member := loggedIn(t, wsURL(hs), "member", ch.ID)
	moved := waitEvent(member, "joined channel", 5*time.Second)

	if err := admin.EditChannel(proto.ChannelEditRequest{Action: "delete", ID: ch.ID}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-moved:
	case <-time.After(5 * time.Second):
		t.Fatal("member was not moved out of the deleted channel")
	}
}

func TestBannedIdentityCannotLogIn(t *testing.T) {
	idPath := t.TempDir() + "/bad.key"
	hs, srv := adminServer(t, idPath)
	url := wsURL(hs)
	loggedIn(t, url, "troll", 1, idPath)

	// Ban that identity, then try a fresh session with the same key.
	id, err := client.LoadOrCreateIdentity(idPath)
	if err != nil {
		t.Fatal(err)
	}
	srv.AddBan(id.Fingerprint(), "spam", 0)

	second := client.New(client.Options{
		URL: url, Name: "troll2", Channel: 1, Codec: "adpcm",
		Identity: id, Sink: newCaptureSink(), MediaAddr: "127.0.0.1:0",
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	t.Cleanup(func() { second.Close() })
	banned := waitEvent(second, "banned", 5*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go second.Connect(ctx)
	select {
	case <-banned:
	case <-second.Ready():
		t.Fatal("banned identity was let in")
	case <-time.After(5 * time.Second):
		t.Fatal("no ban error arrived")
	}
	cancel()
	second.Close()
}
