package server

// Minimal TOML-ish config loader: we only need flat key = value and
// [[channel]] tables, so a hand parser beats a dependency.
// Ceiling: no nested tables, no arrays of non-tables. Upgrade: pull
// BurntSushi/toml if the config grows.

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type ChannelConfig struct {
	Name     string
	Password string
	Role     string // minimum role required to join; "" = anyone
	MaxUsers int
}

type Config struct {
	Name        string
	Listen      string // "0.0.0.0:9987" for WS
	MediaListen string // "0.0.0.0:9988" for UDP
	Password    string // server password, "" = open
	Codec       string
	TLSCert     string
	TLSKey      string
	DefaultRole string
	// ResumeTTL keeps a dropped session claimable by its owner for this
	// long. Zero uses DefaultResumeTTL; negative disables resume.
	ResumeTTL time.Duration
	// StateFile persists channels and bans across restarts. "" = memory only.
	StateFile string
	Users     map[string]UserConfig // identity fingerprint -> role
	Channels  []ChannelConfig
}

type UserConfig struct {
	Name string
	Role string
}

func DefaultConfig() *Config {
	return &Config{
		Name:        "tsopen",
		Listen:      "0.0.0.0:9987",
		MediaListen: "0.0.0.0:9988",
		Codec:       "adpcm",
		DefaultRole: "guest",
		Users:       map[string]UserConfig{},
		Channels: []ChannelConfig{
			{Name: "Lobby"},
			{Name: "General"},
			{Name: "Private", Password: "secret"},
		},
	}
}

func LoadConfig(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	c := &Config{DefaultRole: "guest", Codec: "adpcm", Users: map[string]UserConfig{}}
	var cur *ChannelConfig
	sc := bufio.NewScanner(f)
	line := 0
	for sc.Scan() {
		line++
		s := strings.TrimSpace(sc.Text())
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		if s == "[[channel]]" {
			c.Channels = append(c.Channels, ChannelConfig{})
			cur = &c.Channels[len(c.Channels)-1]
			continue
		}
		if s == "[[user]]" {
			return nil, fmt.Errorf("line %d: [[user]] unsupported; use users.<id> = \"role\"", line)
		}
		k, v, ok := strings.Cut(s, "=")
		if !ok {
			return nil, fmt.Errorf("line %d: expected key = value", line)
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if strings.HasPrefix(v, "\"") {
			u, err := strconv.Unquote(v)
			if err != nil {
				return nil, fmt.Errorf("line %d: %v", line, err)
			}
			v = u
		}
		if cur != nil && !strings.HasPrefix(k, "server.") {
			switch k {
			case "name":
				cur.Name = v
			case "password":
				cur.Password = v
			case "role":
				cur.Role = v
			case "max_users":
				cur.MaxUsers, _ = strconv.Atoi(v)
			default:
				return nil, fmt.Errorf("line %d: unknown channel key %q", line, k)
			}
			continue
		}
		cur = nil
		key := strings.TrimPrefix(k, "server.")
		switch {
		case key == "name":
			c.Name = v
		case key == "listen":
			c.Listen = v
		case key == "media_listen":
			c.MediaListen = v
		case key == "password":
			c.Password = v
		case key == "codec":
			c.Codec = v
		case key == "tls_cert":
			c.TLSCert = v
		case key == "tls_key":
			c.TLSKey = v
		case key == "default_role":
			c.DefaultRole = v
		case key == "state_file":
			c.StateFile = v
		case key == "resume_ttl":
			// Seconds the server holds a dropped session for resume.
			// Unset or 0 keeps the default; negative disables resume.
			n, err := strconv.Atoi(v)
			if err != nil {
				return nil, fmt.Errorf("line %d: resume_ttl must be seconds", line)
			}
			c.ResumeTTL = time.Duration(n) * time.Second
		case strings.HasPrefix(key, "users."):
			id := strings.TrimPrefix(key, "users.")
			if i := strings.IndexByte(v, ':'); i >= 0 {
				c.Users[id] = UserConfig{Name: v[:i], Role: v[i+1:]}
			} else {
				c.Users[id] = UserConfig{Role: v}
			}
		default:
			return nil, fmt.Errorf("line %d: unknown key %q", line, k)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if c.Listen == "" || c.MediaListen == "" {
		return nil, fmt.Errorf("listen and media_listen required")
	}
	return c, nil
}
