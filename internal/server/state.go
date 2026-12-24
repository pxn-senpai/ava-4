package server

// On-disk state: channels and bans survive a restart. The file is plain JSON
// because the only writers are the config loader and the admin actions, so a
// dependency would be overkill. Ceiling: one file, whole-state rewrite, no
// history. Upgrade: WAL or SQLite if the ban list or channel count grows past
// a few thousand entries.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// lockState takes an exclusive sidecar lock (<state>.lock) so a second server
// pointed at the same file cannot silently clobber it. The returned func
// releases it. Called from Run, so tests that mount only the Handler or
// ServeMedia are never locked out by a previous instance in the same process.
// Ceiling: flock, Unix only. Upgrade: O_EXCL pidfile if Windows matters.
func (s *Server) lockState() (func(), error) {
	path := s.cfg.StateFile
	if path == "" {
		return func() {}, nil
	}
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("state lock %s: %w", path, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("state file %s is locked by another server", path)
	}
	return func() { f.Close() }, nil
}

// stateFile is what hits the disk.
type stateFile struct {
	Channels []ChannelConfig `json:"channels"`
	Bans     []Ban           `json:"bans"`
	// Users is the live role table: identity -> role. Config users win over
	// these, so a role set here is an override the config did not define.
	Users map[string]string `json:"users,omitempty"`
}

// loadState replaces the in-memory channels and bans with what is on disk.
// A missing file is not an error: the config channels are used and the file
// appears on the first change.
func (s *Server) loadState() error {
	path := s.cfg.StateFile
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var st stateFile
	if err := json.Unmarshal(raw, &st); err != nil {
		return fmt.Errorf("state file %s: %w", path, err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if len(st.Channels) > 0 {
		s.chans = s.chans[:0]
		for i, c := range st.Channels {
			if c.Name == "" {
				c.Name = fmt.Sprintf("Channel %d", i)
			}
			s.chans = append(s.chans, &channel{
				Channel:  channelProto(i+1, c),
				password: c.Password,
				minRole:  c.Role,
			})
		}
	}
	s.bans = append(s.bans[:0], st.Bans...)
	if s.roles == nil {
		s.roles = map[string]string{}
	}
	for id, role := range st.Users {
		s.roles[id] = role
	}
	s.pruneBansLocked()
	return nil
}

// persist writes the current channels and bans. Call it after any mutation
// that must outlive the process; it takes the lock itself so callers do not
// have to hold it. A write failure is logged, never fatal: a running server
// with stale state beats a dead one.
func (s *Server) persist() {
	path := s.cfg.StateFile
	if path == "" {
		return
	}
	s.mu.Lock()
	st := stateFile{}
	for _, c := range s.chans {
		st.Channels = append(st.Channels, ChannelConfig{
			Name: c.Name, Password: c.password, Role: c.minRole, MaxUsers: c.MaxUsers,
		})
	}
	st.Bans = append(st.Bans, s.bans...)
	if len(s.roles) > 0 {
		st.Users = make(map[string]string, len(s.roles))
		for id, role := range s.roles {
			st.Users[id] = role
		}
	}
	s.mu.Unlock()

	if err := writeState(path, st); err != nil {
		s.log.Error("state write failed", "path", path, "err", err)
		return
	}
	s.log.Info("state written", "path", path, "channels", len(st.Channels), "bans", len(st.Bans))
}

// writeState writes to a temp file and renames, so a crash mid-write cannot
// leave a truncated state file behind. Mode 0600: channels carry passwords.
func writeState(path string, st stateFile) error {
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".state-*.json")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// RemoveBan deletes every ban for identity and reports whether it removed
// one. Expired entries are cleaned up at the same time.
func (s *Server) RemoveBan(identity string) bool {
	s.mu.Lock()
	had := false
	kept := s.bans[:0]
	for _, b := range s.bans {
		if b.Identity == identity {
			had = true
			continue
		}
		kept = append(kept, b)
	}
	s.bans = kept
	s.pruneBansLocked()
	s.mu.Unlock()
	if had {
		s.persist()
	}
	return had
}

// Bans returns a copy of the ban list, expired entries excluded.
func (s *Server) Bans() []Ban {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneBansLocked()
	return append([]Ban(nil), s.bans...)
}
