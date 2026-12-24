// Package proto: versioned signaling protocol (JSON over WebSocket)
// and media framing (binary over UDP). This file is the contract; the
// server and every client import it, so a change here is a protocol bump.
package proto

const (
	Name    = "tsopen"
	Version = 1
)

// Signal message types, client -> server.
const (
	TLogin     = "login"    // LoginRequest
	TJoin      = "join"     // JoinRequest  (channel id, 0 = default)
	TLeave     = "leave"    // empty
	TChat      = "chat"     // ChatRequest  (channel, or DM target)
	TSpeak     = "speak"    // SpeakRequest (true/false)
	TMediaAddr = "media"    // MediaAddrRequest (client UDP addr)
	TMediaKey  = "key"      // MediaKeyRequest (ephemeral X25519 public key)
	TPing      = "ping"     // empty
	TChanEdit  = "chanEdit" // ChannelEditRequest (create/rename/move/delete)
	TResume    = "resume"   // ResumeRequest (reclaim a session after a drop)
	TMod       = "mod"      // ModRequest (server mute / kick / ban another member)
	TUsers     = "users"    // empty (list role assignments)
	TGrant     = "grant"    // GrantRequest (set a user's role)
	TShare     = "share"    // ShareRequest (screen share on/off)
)

// Signal message types, server -> client.
const (
	RWelcome   = "welcome"    // WelcomeResponse
	RJoined    = "joined"     // JoinedResponse
	RChat      = "chat"       // ChatEvent
	RSpeak     = "speak"      // SpeakEvent
	RPresence  = "presence"   // PresenceEvent
	RRoster    = "roster"     // RosterEvent
	RMediaKeys = "keys"       // MediaKeysResponse
	RError     = "error"      // ErrorResponse
	RPong      = "pong"       // empty
	RChanEdit  = "chanEdited" // ChannelEditResponse; roster follows
	RResumed   = "resumed"    // JoinedResponse; roster follows
	RChallenge = "challenge"  // ChallengeResponse; sign it and resend TResume
	RMod       = "mod"        // ModResponse; roster follows
	RUsers     = "users"      // UsersResponse
	RShare     = "share"      // ShareEvent; roster follows
)

// Envelope wraps every signaling message.
type Envelope struct {
	Type string `json:"type"`
	Seq  uint64 `json:"seq,omitempty"`
	// Data is the raw JSON of the payload; decode with DecodePayload.
	Data []byte `json:"data,omitempty"`
}

type LoginRequest struct {
	Name     string `json:"name"`
	Password string `json:"password,omitempty"` // server password
	Identity string `json:"identity"`           // stable client id (public key fingerprint)
}

type WelcomeResponse struct {
	ServerName string `json:"serverName"`
	Version    int    `json:"version"`
	SessionID  string `json:"sessionId"`
	// ResumeToken lets a reconnecting client reclaim this session id and
	// media id for as long as the server keeps the tombstone (ResumeTTL).
	// Empty when resume is disabled on the server.
	ResumeToken string    `json:"resumeToken,omitempty"`
	MediaID     uint32    `json:"mediaId"`
	Channels    []Channel `json:"channels"`
	Codecs      []string  `json:"codecs"`
	MediaPort   int       `json:"mediaPort"` // UDP port of the server
	Roles       []string  `json:"roles"`
}

// ResumeRequest is sent instead of LoginRequest when the client still holds
// a token. Identity must match the one that claimed the token, so a leaked
// token alone cannot hijack a session.
type ResumeRequest struct {
	Token    string `json:"token"`
	Identity string `json:"identity"`
	Channel  int    `json:"channel,omitempty"` // fallback channel if the old one is gone
	// Sig is ed25519 over ResumeProof(nonce, token, identity). The first
	// TResume has no Sig; the server answers RChallenge with a fresh nonce.
	Sig []byte `json:"sig,omitempty"`
}

// ChallengeResponse carries a one-shot nonce for a resume attempt.
type ChallengeResponse struct {
	Nonce []byte `json:"nonce"`
}

// ResumeProof is the exact byte string signed for a resume: nonce, token and
// identity concatenated, no separators (nonce is fixed 32 bytes).
func ResumeProof(nonce []byte, token, identity string) []byte {
	b := make([]byte, 0, len(nonce)+len(token)+len(identity))
	b = append(b, nonce...)
	b = append(b, token...)
	return append(b, identity...)
}

type Channel struct {
	ID       int    `json:"id"`
	Parent   int    `json:"parent,omitempty"`
	Name     string `json:"name"`
	Order    int    `json:"order"`
	MaxUsers int    `json:"maxUsers,omitempty"` // 0 = unlimited
	// HasPassword is exposed; the password itself never leaves the server.
	HasPassword bool     `json:"hasPassword,omitempty"`
	Permissions PermBits `json:"permissions,omitempty"`
}

type JoinRequest struct {
	ChannelID int    `json:"channelId"`
	Password  string `json:"password,omitempty"`
}

// ChannelEditRequest is one channel mutation. Action decides which fields
// matter: "create" uses Name/MaxUsers/Password, "edit" uses ID plus any field
// that should change (Pointers so "unset" and "leave alone" differ), "move"
// uses ID/Order, "delete" uses ID only.
type ChannelEditRequest struct {
	Action   string  `json:"action"` // create | edit | move | delete
	ID       int     `json:"id,omitempty"`
	Name     *string `json:"name,omitempty"`
	Order    *int    `json:"order,omitempty"`
	MaxUsers *int    `json:"maxUsers,omitempty"`
	Password *string `json:"password,omitempty"`
}

// ChannelEditResponse echoes the resulting channel (nil after delete).
type ChannelEditResponse struct {
	Action  string   `json:"action"`
	Channel *Channel `json:"channel,omitempty"`
	Deleted int      `json:"deleted,omitempty"`
}

type JoinedResponse struct {
	ChannelID int      `json:"channelId"`
	Members   []Member `json:"members"`
}

type Member struct {
	SessionID string `json:"sessionId"`
	MediaID   uint32 `json:"mediaId,omitempty"`
	Name      string `json:"name"`
	ChannelID int    `json:"channelId"`
	Speaking  bool   `json:"speaking"`
	Role      string `json:"role"`
	Muted     bool   `json:"muted"`
	Sharing   bool   `json:"sharing,omitempty"`
}

// ShareRequest turns the caller's screen share on or off. Video frames travel
// as sealed media of kind MediaKindVideo over the same relay as audio.
type ShareRequest struct {
	On bool `json:"on"`
}

// ShareEvent announces that a member started or stopped sharing.
type ShareEvent struct {
	SessionID string `json:"sessionId"`
	On        bool   `json:"on"`
}

type SpeakRequest struct {
	On bool `json:"on"`
}

type SpeakEvent struct {
	SessionID string `json:"sessionId"`
	On        bool   `json:"on"`
}

type PresenceEvent struct {
	Member Member `json:"member"`
	Left   bool   `json:"left,omitempty"`
}

type RosterEvent struct {
	Channels []Channel `json:"channels"`
	Members  []Member  `json:"members"`
}

type ChatRequest struct {
	ChannelID int    `json:"channelId"`    // 0 = current channel
	To        string `json:"to,omitempty"` // DM target session id
	Text      string `json:"text"`
}

// ModRequest is one moderation action against another member. Server mute is
// separate from the target's own self-mute: only the server can lift it.
// Durations are seconds; 0 means "until the target leaves".
type ModRequest struct {
	Action   string `json:"action"`             // mute | unmute | kick | ban
	Target   string `json:"target"`             // session id of the member
	Reason   string `json:"reason,omitempty"`   // shown to the target
	Duration int    `json:"duration,omitempty"` // ban/mute length, 0 = indefinite
}

// ModResponse is broadcast to everyone so rosters converge on one truth.
// For "mute"/"unmute" Muted carries the new server-mute state.
type ModResponse struct {
	Action   string `json:"action"`
	Target   string `json:"target,omitempty"`
	ByName   string `json:"byName,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Muted    bool   `json:"muted"` // always sent: false must mean "unmuted"
	Duration int    `json:"duration,omitempty"`
}

// GrantRequest sets the role of an identity. Identity is the ed25519 public
// key in hex, the same string the client sends at login, so the grant holds
// across restarts and reconnects.
type GrantRequest struct {
	Identity string `json:"identity"`
	Role     string `json:"role"`
}

// UserEntry is one identity's role assignment. Source says where it came
// from: "config" entries are read-only (the config file wins), "grant" ones
// came from a live TGrant and live in the state file.
type UserEntry struct {
	Identity string `json:"identity"`
	Name     string `json:"name,omitempty"`
	Role     string `json:"role"`
	Source   string `json:"source"`
	Online   bool   `json:"online"`
}

// UsersResponse is the whole role table, sent to any session holding
// PermGrant. Roles lists the assignable names.
type UsersResponse struct {
	Users []UserEntry `json:"users"`
	Roles []string    `json:"roles"`
}

type ChatEvent struct {
	From      string `json:"from"`
	FromName  string `json:"fromName"`
	ChannelID int    `json:"channelId"`
	To        string `json:"to,omitempty"`
	Text      string `json:"text"`
	TS        int64  `json:"ts"`
}

type MediaAddrRequest struct {
	Addr string `json:"addr"` // client's "ip:port" for UDP
}

// MediaKeyRequest carries a client's ephemeral X25519 public key (32 bytes).
type MediaKeyRequest struct {
	PublicKey []byte `json:"publicKey"`
}

// PeerKey is one other member's public key, addressed by media id.
type PeerKey struct {
	MediaID   uint32 `json:"mediaId"`
	PublicKey []byte `json:"publicKey"`
}

// MediaKeysResponse is the full key set: MediaID is our own id, Peers
// everyone else currently able to receive media.
type MediaKeysResponse struct {
	MediaID uint32    `json:"mediaId"`
	Peers   []PeerKey `json:"peers"`
}

type ErrorResponse struct {
	Code string `json:"code"` // e.g. "auth", "permission", "bad-channel"
	Text string `json:"text"`
}
