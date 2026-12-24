package client

import (
	"context"
	"log/slog"
	"sync"

	"tsopen/internal/proto"
)

// Manager runs several Sessions at once (multi-server, multi-session).
type Manager struct {
	mu       sync.Mutex
	sessions map[string]*Session
	ctx      context.Context
	cancel   context.CancelFunc
	log      *slog.Logger
}

func NewManager(parent context.Context, log *slog.Logger) *Manager {
	if log == nil {
		log = slog.Default()
	}
	ctx, cancel := context.WithCancel(parent)
	return &Manager{sessions: map[string]*Session{}, ctx: ctx, cancel: cancel, log: log}
}

// Add opens a session to url and starts it in the background.
// Adding the same URL twice is a no-op unless the old session is dead
// (e.g. banned), in which case it is replaced.
func (m *Manager) Add(o Options) (*Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.sessions[o.URL]; ok {
		if !s.IsClosed() {
			return s, nil
		}
		s.Close()
		delete(m.sessions, o.URL)
	}
	if o.Log == nil {
		o.Log = m.log
	}
	s := New(o)
	m.sessions[o.URL] = s
	go func() {
		if err := s.Connect(m.ctx); err != nil && m.ctx.Err() == nil {
			m.log.Warn("session ended", "url", o.URL, "err", err)
		}
	}()
	return s, nil
}

func (m *Manager) Get(url string) *Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[url]
}

// Remove closes and forgets one session.
func (m *Manager) Remove(url string) {
	m.mu.Lock()
	s := m.sessions[url]
	delete(m.sessions, url)
	m.mu.Unlock()
	if s != nil {
		s.Close()
	}
}

func (m *Manager) List() []*Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		out = append(out, s)
	}
	return out
}

func (m *Manager) Close() {
	m.cancel()
	for _, s := range m.List() {
		s.Close()
	}
}

// RosterView is a flat, UI-ready snapshot for the JSON API.
type RosterView struct {
	URL      string          `json:"url"`
	Session  string          `json:"session"`
	SelfID   string          `json:"selfId"`
	Channel  int             `json:"channel"`
	Channels []proto.Channel `json:"channels"`
	Members  []proto.Member  `json:"members"`
	Speaking map[string]bool `json:"speaking"`
	Recv     uint64          `json:"recv"`
	Lost     uint64          `json:"lost"`
}

func (s *Session) View() RosterView {
	ch, mem, sp, cur := s.Snapshot()
	r, l := s.Stats()
	return RosterView{URL: s.opt.URL, Session: s.SessionID(), SelfID: s.SessionID(), Channel: cur, Channels: ch, Members: mem, Speaking: sp, Recv: r, Lost: l}
}
