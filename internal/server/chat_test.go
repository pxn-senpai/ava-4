package server_test

// Chat: delivered to channel members, kept out of other channels, DM
// routed to one session, and flood limited.

import (
	"context"
	"testing"
	"time"

	"tsopen/internal/client"
	"tsopen/internal/proto"
)

// nextChat waits for a chat event whose text equals want.
func nextChat(s *client.Session, want string, d time.Duration) (proto.ChatEvent, bool) {
	deadline := time.After(d)
	for {
		select {
		case ev := <-s.Chat:
			if ev.Text == want {
				return ev, true
			}
		case <-deadline:
			return proto.ChatEvent{}, false
		}
	}
}

func TestChatReachesChannelMembersOnly(t *testing.T) {
	_, hs, _ := testServer(t)
	url := wsURL(hs)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sink := newCaptureSink()
	a := newClient(t, url, "alice", 2, sink)
	b := newClient(t, url, "bob", 2, newCaptureSink())
	c := newClient(t, url, "carol", 1, newCaptureSink())
	for _, s := range []*client.Session{a, b, c} {
		go s.Connect(ctx)
	}
	for _, s := range []*client.Session{a, b, c} {
		select {
		case <-s.Ready():
		case <-time.After(10 * time.Second):
			t.Fatal("client never became ready")
		}
	}

	if err := a.SendChat("hello channel 2", ""); err != nil {
		t.Fatal(err)
	}
	ev, ok := nextChat(b, "hello channel 2", 5*time.Second)
	if !ok {
		t.Fatal("bob did not receive the message")
	}
	if ev.FromName != "alice" {
		t.Fatalf("sender name = %q, want alice", ev.FromName)
	}
	if _, ok := nextChat(c, "hello channel 2", 700*time.Millisecond); ok {
		t.Fatal("message leaked into the lobby")
	}
	// Channel chat is a broadcast: the sender sees its own line too.
	if _, ok := nextChat(a, "hello channel 2", 5*time.Second); !ok {
		t.Fatal("sender did not see its own channel message")
	}
}

func TestChatDirectMessageOnlyReachesTarget(t *testing.T) {
	_, hs, _ := testServer(t)
	url := wsURL(hs)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := newClient(t, url, "alice", 2, newCaptureSink())
	b := newClient(t, url, "bob", 2, newCaptureSink())
	for _, s := range []*client.Session{a, b} {
		go s.Connect(ctx)
		select {
		case <-s.Ready():
		case <-time.After(10 * time.Second):
			t.Fatal("client never became ready")
		}
	}
	// Wait for the roster so the DM target id is known.
	if !waitForMembers(t, a, 2, 5*time.Second) {
		t.Fatal("alice never saw bob")
	}
	var bobID string
	_, members, _, _ := a.Snapshot()
	for _, m := range members {
		if m.Name == "bob" {
			bobID = m.SessionID
		}
	}
	if bobID == "" {
		t.Fatal("bob missing from alice roster")
	}

	if err := a.SendChat("psst", bobID); err != nil {
		t.Fatal(err)
	}
	ev, ok := nextChat(b, "psst", 5*time.Second)
	if !ok {
		t.Fatal("bob did not receive the DM")
	}
	if ev.To != bobID {
		t.Fatalf("event To = %q, want %q", ev.To, bobID)
	}
	// The sender gets an echo of its own DM so its DM pane shows it, but
	// no channel broadcast: bob must not see a second copy.
	if _, ok := nextChat(b, "psst", 500*time.Millisecond); ok {
		t.Fatal("DM delivered twice to the target")
	}
}

// A script flooding the channel gets cut off; a human rate is unaffected.
func TestChatFloodIsRateLimited(t *testing.T) {
	_, hs, _ := testServer(t)
	url := wsURL(hs)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := newClient(t, url, "alice", 2, newCaptureSink())
	go a.Connect(ctx)
	select {
	case <-a.Ready():
	case <-time.After(10 * time.Second):
		t.Fatal("client never became ready")
	}
	limited := waitEvent(a, "rate-limited", 5*time.Second)

	var errs int
	for i := 0; i < 60; i++ {
		if err := a.SendChat("flood", ""); err != nil {
			errs++
		}
	}
	if errs > 0 {
		t.Fatalf("%d sends failed outright, expected throttling not disconnects", errs)
	}
	select {
	case <-limited:
	case <-time.After(5 * time.Second):
		t.Fatal("flood was never rate limited")
	}
}

func waitForMembers(t *testing.T, s *client.Session, n int, d time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if s.MemberCount() >= n {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}
