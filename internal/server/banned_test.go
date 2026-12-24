package server_test

// A banned identity must stop retrying: retrying hammers the server and
// never tells the user why they are refused. The session must also report
// itself closed so the manager can replace it on the next connect.

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"tsopen/internal/client"
	"tsopen/internal/server"
)

func TestBannedClientStopsRetrying(t *testing.T) {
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
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	t.Cleanup(hs.Close)
	t.Cleanup(func() { udp.Close() })
	srv.ServeMedia(ctx, udp)
	url := wsURL(hs)

	id, err := client.LoadOrCreateIdentity(filepath.Join(t.TempDir(), "identity.key"))
	if err != nil {
		t.Fatal(err)
	}
	s := client.New(client.Options{
		URL: url, Name: "troll", Channel: 1, Codec: "adpcm",
		Identity: id, Sink: newCaptureSink(), MediaAddr: "127.0.0.1:0",
		Log: log,
	})
	t.Cleanup(func() { s.Close() })

	done := make(chan error, 1)
	go func() { done <- s.Connect(ctx) }()

	select {
	case <-s.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("client never joined")
	}

	srv.AddBan(id.Fingerprint(), "test ban", time.Hour)

	select {
	case err := <-done:
		if !errors.Is(err, client.ErrBanned) {
			t.Fatalf("Connect err = %v, want ErrBanned", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("banned client kept retrying instead of giving up")
	}

	if !s.IsClosed() {
		t.Fatal("banned session does not report IsClosed")
	}

	// Manager must hand out a fresh session rather than the dead one.
	m := client.NewManager(ctx, log)
	t.Cleanup(m.Close)
	first, err := m.Add(client.Options{URL: url, Name: "troll", Channel: 1, Codec: "adpcm", Identity: id, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	waitClosed(t, first)
	second, err := m.Add(client.Options{URL: url, Name: "troll", Channel: 1, Codec: "adpcm", Identity: id, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	if second == first {
		t.Fatal("manager reused the banned session")
	}
}

func waitClosed(t *testing.T, s *client.Session) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s.IsClosed() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("session never closed after ban")
}
