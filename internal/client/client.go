// Package client: desktop-side session logic. One Session = one server
// connection; Manager runs several at once (multi-server).
package client

import (
	"context"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"tsopen/internal/audio"
	"tsopen/internal/proto"

	"github.com/coder/websocket"
)

// ErrBanned is terminal: a banned identity must not retry, or it hammers
// the server and never learns why it is refused.
var ErrBanned = errors.New("banned")

// Sink receives decoded playback frames.
type Sink interface{ Play([]int16) }

// PeerSink is a Sink that wants to know who a frame came from. Sessions
// use it when set, so recordings can be split per speaker.
type PeerSink interface {
	Sink
	PlayPeer(mediaID uint32, pcm []int16)
}

// Source produces 20 ms capture frames.
type Source interface{ Next() ([]int16, bool) }

type Identity struct {
	Priv ed25519.PrivateKey
	Pub  ed25519.PublicKey
}

// LoadOrCreateIdentity reads a hex seed from path or makes a new one.
func LoadOrCreateIdentity(path string) (*Identity, error) {
	if b, err := os.ReadFile(path); err == nil {
		seed, err := hex.DecodeString(string(b))
		if err != nil || len(seed) != ed25519.SeedSize {
			return nil, fmt.Errorf("identity %s: bad seed", path)
		}
		priv := ed25519.NewKeyFromSeed(seed)
		return &Identity{Priv: priv, Pub: priv.Public().(ed25519.PublicKey)}, nil
	}
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, []byte(hex.EncodeToString(seed)), 0600); err != nil {
		return nil, err
	}
	priv := ed25519.NewKeyFromSeed(seed)
	return &Identity{Priv: priv, Pub: priv.Public().(ed25519.PublicKey)}, nil
}

func (i *Identity) Fingerprint() string { return hex.EncodeToString(i.Pub) }

// Sign proves possession of the identity key; the server can verify it
// with the fingerprint alone (no shared secret on the wire).
func (i *Identity) Sign(challenge []byte) []byte { return ed25519.Sign(i.Priv, challenge) }

// Options per session.
type Options struct {
	URL       string // ws://host:9987/ws or wss://
	Name      string
	Password  string // server password
	Channel   int
	ChPass    string
	Identity  *Identity
	Codec     string
	Sink      Sink
	Source    Source
	MediaAddr string // local UDP bind, "" = disabled (WS media only)
	// RekeyInterval rotates the ephemeral X25519 key. Zero means the
	// default; negative disables rotation.
	RekeyInterval time.Duration
	// VideoSink gets each reassembled screen-share JPEG with its sender's
	// media id. Nil drops video frames.
	VideoSink func(from uint32, jpeg []byte)
	Log       *slog.Logger
}

// Session is one connection to one server.
type Session struct {
	opt        Options
	log        *slog.Logger
	conn       *websocket.Conn
	udp        net.PacketConn
	sendMu     sync.Mutex
	enc        audio.Codec
	decMu      sync.Mutex
	decs       map[uint32]audio.Codec // per sender
	codecMu    sync.RWMutex
	codec      string // negotiated codec; opt.Codec stays immutable
	jitter     map[uint32]*proto.JitterBuffer
	replay     map[uint32]*proto.ReplayWindow
	video      map[uint32]*proto.VideoReassembler
	videoFrame map[uint32]uint32 // sender -> frame id currently being assembled
	jmu        sync.Mutex
	agc        *audio.AGC
	ns         *audio.NoiseSuppressor
	vad        *audio.VAD
	ec         *audio.EchoCanceller

	mu        sync.RWMutex
	sessionID string
	channel   int
	channels  []proto.Channel
	members   map[string]proto.Member
	speaking  map[string]bool
	mediaID   uint32
	mediaPort int
	// roleTable is the last UsersResponse the server sent; empty until the UI
	// asks for it. Guarded by mu.
	roleTable proto.UsersResponse
	// resumeToken lets a reconnect reclaim the same session and media id.
	// Guarded by mu; empty when the server has resume off.
	resumeToken string

	// grantAck carries the server's answer to a TGrant: nil for success (the
	// RUsers follow-up), the error text for a rejection. Buffered so the read
	// loop never blocks. Guarded by mu.
	grantAck chan string
	// grantMu serialises grants: one in flight keeps its ack unambiguous.
	grantMu sync.Mutex

	// End-to-end media keys: our ephemeral private key plus one AEAD per
	// peer media id. The server only ever sees public keys.
	e2ePriv   *ecdh.PrivateKey
	keysMu    sync.RWMutex
	keys      map[uint32]*peerKeys
	rekeyOnce sync.Once
	badMedia  atomic.Uint64

	speakOn   atomic.Bool
	ptt       atomic.Bool
	muted     atomic.Bool
	sharing   atomic.Bool
	videoSeq  atomic.Uint32
	loss      atomic.Uint64
	recv      atomic.Uint64
	closed    atomic.Bool
	ready     chan struct{}
	readyOnce sync.Once
	Chat      chan proto.ChatEvent // buffered 32
	Events    chan string          // human-readable status lines
}

func New(o Options) *Session {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Codec == "" {
		o.Codec = "adpcm"
	}
	return &Session{
		opt:      o,
		log:      o.Log,
		codec:    o.Codec,
		decs:     map[uint32]audio.Codec{},
		jitter:   map[uint32]*proto.JitterBuffer{},
		replay:   map[uint32]*proto.ReplayWindow{},
		video:    map[uint32]*proto.VideoReassembler{},
		agc:      audio.NewAGC(),
		ns:       audio.NewNoiseSuppressor(),
		vad:      audio.NewVAD(),
		ec:       audio.NewEchoCanceller(512, 0.05),
		members:  map[string]proto.Member{},
		speaking: map[string]bool{},
		keys:     map[uint32]*peerKeys{},
		ready:    make(chan struct{}),
		Chat:     make(chan proto.ChatEvent, 32),
		Events:   make(chan string, 32),
	}
}

// Ready is closed once the client has joined a channel for the first time.
func (s *Session) Ready() <-chan struct{} { return s.ready }

// IsClosed reports whether the session stopped for good (closed or banned).
func (s *Session) IsClosed() bool { return s.closed.Load() }

func (s *Session) event(f string, a ...any) {
	select {
	case s.Events <- fmt.Sprintf(f, a...):
	default:
	}
}

// Connect dials, logs in and joins, then starts the read/media loops.
// It retries with exponential backoff until ctx is done, so a dropped
// network recovers on its own.
func (s *Session) Connect(ctx context.Context) error {
	s.rekeyOnce.Do(func() { go s.rekeyLoop(ctx) })
	backoff := 200 * time.Millisecond
	for {
		err := s.connectOnce(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			backoff = 200 * time.Millisecond
			err = s.readLoop(ctx)
		}
		if errors.Is(err, ErrBanned) {
			s.event("%v", err)
			s.closed.Store(true)
			return err
		}
		if s.closed.Load() || ctx.Err() != nil {
			return ctx.Err()
		}
		s.event("disconnected (%v), retry in %s", err, backoff)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < 8*time.Second {
			backoff *= 2
		}
	}
}

func (s *Session) connectOnce(ctx context.Context) error {
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(dctx, s.opt.URL, &websocket.DialOptions{
		HTTPHeader: map[string][]string{"User-Agent": {"tsopen-client/" + fmt.Sprint(proto.Version)}},
	})
	if err != nil {
		return err
	}
	conn.SetReadLimit(1 << 20)
	s.conn = conn

	if s.udp == nil && s.opt.MediaAddr != "" {
		pc, err := net.ListenPacket("udp", s.opt.MediaAddr)
		if err != nil {
			conn.CloseNow()
			return fmt.Errorf("udp bind: %w", err)
		}
		s.udp = pc
		go s.mediaLoop(ctx, pc)
	}

	id := ""
	if s.opt.Identity != nil {
		id = s.opt.Identity.Fingerprint()
	}
	s.mu.RLock()
	tok := s.resumeToken
	s.mu.RUnlock()
	resuming := tok != ""
	if resuming {
		// First leg asks for a challenge; the signed second leg follows once
		// the server hands out a nonce. No signature means nobody can replay
		// a sniffed token on ws://.
		err = s.send(proto.TResume, proto.ResumeRequest{Token: tok, Identity: id, Channel: s.opt.Channel})
	} else {
		err = s.send(proto.TLogin, proto.LoginRequest{Name: s.opt.Name, Password: s.opt.Password, Identity: id})
	}
	if err != nil {
		conn.CloseNow()
		return err
	}
	// Wait for welcome so we know the codec list and media port.
	w, err := s.readEnvelope(ctx)
	if err != nil {
		conn.CloseNow()
		return err
	}
	if resuming && w.Type == proto.RChallenge {
		var ch proto.ChallengeResponse
		if err := json.Unmarshal(w.Data, &ch); err != nil || s.opt.Identity == nil {
			conn.CloseNow()
			return fmt.Errorf("bad resume challenge")
		}
		sig := s.opt.Identity.Sign(proto.ResumeProof(ch.Nonce, tok, id))
		if err := s.send(proto.TResume, proto.ResumeRequest{Token: tok, Identity: id, Channel: s.opt.Channel, Sig: sig}); err != nil {
			conn.CloseNow()
			return err
		}
		if w, err = s.readEnvelope(ctx); err != nil {
			conn.CloseNow()
			return err
		}
	}
	if w.Type == proto.RError {
		conn.CloseNow()
		var e proto.ErrorResponse
		json.Unmarshal(w.Data, &e)
		if resuming {
			if e.Code == "banned" {
				return fmt.Errorf("%w: %s", ErrBanned, e.Text)
			}
			// Stale token: drop it so the next attempt logs in cleanly.
			s.mu.Lock()
			s.resumeToken = ""
			s.mu.Unlock()
			s.event("resume refused (%s), logging in fresh", e.Text)
			return fmt.Errorf("resume rejected: %s", e.Text)
		}
		if e.Code == "banned" {
			return fmt.Errorf("%w: %s", ErrBanned, e.Text)
		}
		return fmt.Errorf("login rejected: %s", e.Text)
	}
	if w.Type != proto.RWelcome {
		conn.CloseNow()
		return fmt.Errorf("unexpected %q after login", w.Type)
	}
	var wel proto.WelcomeResponse
	if err := json.Unmarshal(w.Data, &wel); err != nil {
		conn.CloseNow()
		return err
	}
	s.mu.Lock()
	s.sessionID = wel.SessionID
	s.mediaID = wel.MediaID
	s.channels = wel.Channels
	s.mediaPort = wel.MediaPort
	s.resumeToken = wel.ResumeToken
	s.mu.Unlock()

	if priv, err := proto.NewEphemeralKey(); err == nil {
		s.keysMu.Lock()
		s.e2ePriv = priv
		s.keysMu.Unlock()
		s.send(proto.TMediaKey, proto.MediaKeyRequest{PublicKey: priv.PublicKey().Bytes()})
	}

	if s.udp != nil {
		s.send(proto.TMediaAddr, proto.MediaAddrRequest{Addr: s.udp.LocalAddr().String()})
	}
	codecName := s.opt.Codec
	if codecName == "" && len(wel.Codecs) > 0 {
		codecName = wel.Codecs[0]
	}
	s.setCodec(codecName)
	if !resuming {
		if err := s.join(s.opt.Channel, s.opt.ChPass); err != nil {
			return err
		}
		s.event("connected to %s as %s (%s)", s.opt.URL, wel.ServerName, wel.SessionID)
	}
	// On resume the server keeps our seat; RResumed carries the channel and
	// member list and is handled like RJoined in the read loop.
	return nil
}

func (s *Session) join(ch int, pass string) error {
	if ch == 0 {
		s.mu.RLock()
		for _, c := range s.channels {
			ch = c.ID
			break
		}
		s.mu.RUnlock()
	}
	s.channel = ch
	return s.send(proto.TJoin, proto.JoinRequest{ChannelID: ch, Password: pass})
}

// Join switches channel at runtime.
func (s *Session) Join(ch int, pass string) error {
	s.mu.Lock()
	s.channel = ch
	s.mu.Unlock()
	return s.send(proto.TJoin, proto.JoinRequest{ChannelID: ch, Password: pass})
}

// EditChannel asks the server to create, rename, reorder, retune or delete a
// channel. The server checks permissions and answers with RChanEdit; the new
// channel list arrives as a roster update.
func (s *Session) EditChannel(req proto.ChannelEditRequest) error {
	return s.send(proto.TChanEdit, req)
}

func (s *Session) send(typ string, payload any) error {
	var raw []byte
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		raw = b
	}
	b, err := json.Marshal(proto.Envelope{Type: typ, Data: raw})
	if err != nil {
		return err
	}
	conn := s.conn
	if conn == nil {
		return errors.New("not connected")
	}
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return conn.Write(ctx, websocket.MessageText, b)
}

func (s *Session) readEnvelope(ctx context.Context) (proto.Envelope, error) {
	var env proto.Envelope
	for {
		typ, data, err := s.conn.Read(ctx)
		if err != nil {
			return env, err
		}
		if typ != websocket.MessageText {
			s.onMedia(data)
			continue
		}
		if err := json.Unmarshal(data, &env); err != nil {
			continue
		}
		return env, nil
	}
}

func (s *Session) readLoop(ctx context.Context) error {
	for {
		typ, data, err := s.conn.Read(ctx)
		if err != nil {
			return err
		}
		if typ == websocket.MessageBinary {
			s.onMedia(data) // browser-style media over WS
			continue
		}
		var env proto.Envelope
		if json.Unmarshal(data, &env) != nil {
			continue
		}
		s.onSignal(env)
	}
}

func (s *Session) onSignal(env proto.Envelope) {
	switch env.Type {
	case proto.RJoined, proto.RResumed:
		var r proto.JoinedResponse
		if json.Unmarshal(env.Data, &r) == nil {
			s.mu.Lock()
			s.channel = r.ChannelID
			for _, m := range r.Members {
				s.members[m.SessionID] = m
			}
			s.mu.Unlock()
			// A share never survives a reconnect: the server drops it on
			// drop and the frame ids would be stale anyway.
			s.sharing.Store(false)
			s.event("joined channel %d (%d members)", r.ChannelID, len(r.Members))
			s.readyOnce.Do(func() { close(s.ready) })
		}
	case proto.RPresence:
		var p proto.PresenceEvent
		if json.Unmarshal(env.Data, &p) == nil {
			s.mu.Lock()
			if p.Left {
				delete(s.members, p.Member.SessionID)
				delete(s.speaking, p.Member.SessionID)
			} else {
				s.members[p.Member.SessionID] = p.Member
			}
			s.mu.Unlock()
		}
	case proto.RRoster:
		var r proto.RosterEvent
		if json.Unmarshal(env.Data, &r) == nil {
			s.mu.Lock()
			s.channels = r.Channels
			s.members = map[string]proto.Member{}
			for _, m := range r.Members {
				s.members[m.SessionID] = m
			}
			s.mu.Unlock()
		}
	case proto.RSpeak:
		var e proto.SpeakEvent
		if json.Unmarshal(env.Data, &e) == nil {
			s.mu.Lock()
			s.speaking[e.SessionID] = e.On
			s.mu.Unlock()
		}
	case proto.RShare:
		var e proto.ShareEvent
		if json.Unmarshal(env.Data, &e) == nil {
			s.mu.Lock()
			if m, ok := s.members[e.SessionID]; ok {
				m.Sharing = e.On
				s.members[e.SessionID] = m
			}
			s.mu.Unlock()
		}
	case proto.RChat:
		var c proto.ChatEvent
		if json.Unmarshal(env.Data, &c) == nil {
			select {
			case s.Chat <- c:
			default:
			}
		}
	case proto.RMod:
		var m proto.ModResponse
		if json.Unmarshal(env.Data, &m) == nil {
			if m.Action == "mute" || m.Action == "unmute" {
				s.event("%s %s by %s", m.Action, m.Target, m.ByName)
			} else {
				s.event("%s was %s by %s", m.Target, m.Action, m.ByName)
			}
		}
	case proto.RUsers:
		var u proto.UsersResponse
		if json.Unmarshal(env.Data, &u) == nil {
			s.mu.Lock()
			s.roleTable = u
			ack := s.grantAck
			s.mu.Unlock()
			if ack != nil {
				select {
				case ack <- "":
				default:
				}
			}
		}
	case proto.RError:
		var e proto.ErrorResponse
		if json.Unmarshal(env.Data, &e) == nil {
			s.event("server error: %s (%s)", e.Text, e.Code)
			s.mu.Lock()
			ack := s.grantAck
			s.mu.Unlock()
			if ack != nil {
				select {
				case ack <- e.Text:
				default:
				}
			}
		}
	case proto.RChanEdit:
		var r proto.ChannelEditResponse
		if json.Unmarshal(env.Data, &r) == nil {
			if r.Channel != nil {
				s.event("channel %s: %q", r.Action, r.Channel.Name)
			} else {
				s.event("channel %s: %d", r.Action, r.Deleted)
			}
		}
	case proto.RPong:
		// keepalive answered; nothing to do
	case proto.RMediaKeys:
		var r proto.MediaKeysResponse
		if json.Unmarshal(env.Data, &r) == nil {
			s.setMediaKeys(r)
		}
	}
}

// rekeyLoop rotates the ephemeral X25519 key on an interval so a long
// session does not ride one key pair forever. Only the public half is
// announced; peers keep the previous key for one grace window.
func (s *Session) rekeyLoop(ctx context.Context) {
	every := s.opt.RekeyInterval
	if every == 0 {
		every = 5 * time.Minute
	}
	if every < 0 {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		priv, err := proto.NewEphemeralKey()
		if err != nil {
			s.event("rekey failed: %v", err)
			continue
		}
		s.keysMu.Lock()
		s.e2ePriv = priv
		s.keysMu.Unlock()
		if err := s.send(proto.TMediaKey, proto.MediaKeyRequest{PublicKey: priv.PublicKey().Bytes()}); err != nil {
			s.event("rekey announce failed: %v", err)
			continue
		}
		s.log.Debug("media key rotated")
	}
}

// setMediaKeys replaces the pairwise key set with one expanded from our
// ephemeral private key and each peer's public key.
//
// Frames already in flight are still sealed with the previous key, so the
// old set is kept for a short grace window instead of being dropped.
func (s *Session) setMediaKeys(r proto.MediaKeysResponse) {
	s.keysMu.RLock()
	priv := s.e2ePriv
	s.keysMu.RUnlock()
	if priv == nil {
		return
	}
	keys := make(map[uint32]*peerKeys, len(r.Peers))
	for _, p := range r.Peers {
		aead, err := proto.E2EKey(priv, p.PublicKey)
		if err != nil {
			s.event("media key for %d rejected: %v", p.MediaID, err)
			continue
		}
		keys[p.MediaID] = &peerKeys{cur: aead}
	}
	s.keysMu.Lock()
	for id, old := range s.keys {
		if nk, ok := keys[id]; ok && old.cur != nil {
			nk.prev = old.cur
		}
	}
	s.keys = keys
	s.keysMu.Unlock()
}

func (s *Session) mediaKey(id uint32) cipher.AEAD {
	s.keysMu.RLock()
	defer s.keysMu.RUnlock()
	if k := s.keys[id]; k != nil {
		return k.cur
	}
	return nil
}

// peerKeys is one peer's current AEAD plus the previous one, so a frame
// sealed just before a rekey is still accepted.
type peerKeys struct {
	cur  cipher.AEAD
	prev cipher.AEAD
}

// mediaAEAD resolves a sender id to an AEAD, falling back to the previous
// key after a rekey.
func (s *Session) mediaAEAD(src uint32) cipher.AEAD {
	s.keysMu.RLock()
	defer s.keysMu.RUnlock()
	k := s.keys[src]
	if k == nil {
		return nil
	}
	return &keyPair{cur: k.cur, prev: k.prev}
}

// keyPair is a cipher.AEAD that opens with either of two keys. Only Open
// is meaningful: we never seal with it.
type keyPair struct {
	cur  cipher.AEAD
	prev cipher.AEAD
}

func (k *keyPair) NonceSize() int { return k.cur.NonceSize() }
func (k *keyPair) Overhead() int  { return k.cur.Overhead() }

func (k *keyPair) Seal(dst, nonce, plain, aad []byte) []byte {
	return k.cur.Seal(dst, nonce, plain, aad)
}

func (k *keyPair) Open(dst, nonce, ct, aad []byte) ([]byte, error) {
	if out, err := k.cur.Open(dst, nonce, ct, aad); err == nil {
		return out, nil
	}
	if k.prev == nil {
		return nil, proto.ErrMediaAuth
	}
	return k.prev.Open(dst, nonce, ct, aad)
}

// sealFor encrypts one media frame separately for every member of the
// current channel. The relay needs the cleartext dst/src to route, but
// cannot read or alter the payload.
func (s *Session) sealFor(plain []byte) [][]byte {
	s.mu.RLock()
	mediaID := s.mediaID
	peers := make([]uint32, 0, len(s.members))
	for _, m := range s.members {
		if m.MediaID != 0 && m.MediaID != mediaID {
			peers = append(peers, m.MediaID)
		}
	}
	s.mu.RUnlock()
	out := make([][]byte, 0, len(peers))
	for _, id := range peers {
		aead := s.mediaKey(id)
		if aead == nil {
			continue
		}
		sealed, err := proto.SealMedia(aead, id, mediaID, plain)
		if err != nil {
			continue
		}
		out = append(out, sealed)
	}
	return out
}

// ---- media ----

func (s *Session) mediaLoop(ctx context.Context, pc net.PacketConn) {
	buf := make([]byte, proto.MaxFrame)
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		pc.SetReadDeadline(time.Now().Add(time.Second))
		n, _, err := pc.ReadFrom(buf)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return
		}
		s.onMedia(buf[:n])
	}
}

// onMedia: parse, reorder, decode, play.
func (s *Session) onMedia(b []byte) {
	// Only sealed frames are accepted: an unsealed frame carries no
	// authenticated identity, so anyone on the network could inject one
	// with an arbitrary sender.
	if !proto.IsSealed(b) {
		s.badMedia.Add(1)
		return
	}
	src, plain, err := proto.OpenMedia(b, s.mediaAEAD)
	if err != nil {
		s.badMedia.Add(1)
		return
	}
	// src is authenticated as AAD; the inner header is not. Trust src
	// for replay/jitter bookkeeping, and drop frames that disagree.
	if h, err := proto.ParseMedia(plain); err == nil && h.Sender != src {
		s.badMedia.Add(1)
		return
	}
	h, err := proto.ParseMedia(plain)
	if err != nil {
		return
	}
	if h.Kind == proto.MediaKindVideo {
		s.onVideo(h)
		return
	}
	if h.Kind != proto.MediaKindAudio {
		return
	}
	s.jmu.Lock()
	jb := s.jitter[h.Sender]
	if jb == nil {
		jb = proto.NewJitterBuffer(3)
		s.jitter[h.Sender] = jb
	}
	rw := s.replay[h.Sender]
	if rw == nil {
		rw = proto.NewReplayWindow(64)
		s.replay[h.Sender] = rw
	}
	if !rw.Accept(h.Seq) {
		s.jmu.Unlock()
		s.badMedia.Add(1)
		return
	}
	ready, lost := jb.Push(h.Seq, append([]byte(nil), h.Payload...))
	s.jmu.Unlock()
	s.loss.Add(uint64(lost))
	s.recv.Add(uint64(len(ready)))

	dec := s.decoder(h.Sender)
	ps, isPeer := s.opt.Sink.(PeerSink)
	for _, f := range ready {
		pcm := dec.Decode(f)
		if s.opt.Sink != nil {
			if isPeer {
				ps.PlayPeer(h.Sender, pcm)
			} else {
				s.opt.Sink.Play(pcm)
			}
			s.ec.PushReference(pcm)
		}
	}
}

// onVideo feeds one screen-share fragment to its sender's reassembler and
// hands the completed JPEG to the sink. Fragments of one frame share TS (the
// frame id); a fragment from an older frame is dropped so it cannot reset the
// frame being assembled, and duplicate indexes die in the reassembler.
func (s *Session) onVideo(h proto.MediaHeader) {
	s.jmu.Lock()
	if s.videoFrame == nil {
		s.videoFrame = map[uint32]uint32{}
	}
	if cur, seen := s.videoFrame[h.Sender]; seen && h.TS != cur {
		if int32(h.TS-cur) < 0 {
			s.jmu.Unlock()
			s.badMedia.Add(1)
			return
		}
		s.videoFrame[h.Sender] = h.TS
	} else if !seen {
		s.videoFrame[h.Sender] = h.TS
	}
	ra := s.video[h.Sender]
	if ra == nil {
		ra = &proto.VideoReassembler{}
		s.video[h.Sender] = ra
	}
	jpeg, ok := ra.Push(h)
	s.jmu.Unlock()
	if !ok {
		return
	}
	s.recv.Add(1)
	if s.opt.VideoSink != nil {
		s.opt.VideoSink(h.Sender, jpeg)
	}
}

func (s *Session) decoder(sender uint32) audio.Codec {
	s.decMu.Lock()
	defer s.decMu.Unlock()
	d := s.decs[sender]
	if d == nil {
		d, _ = audio.New(s.codecName())
		if d == nil {
			d, _ = audio.New("adpcm")
		}
		s.decs[sender] = d
	}
	return d
}

func (s *Session) setCodec(name string) {
	s.codecMu.Lock()
	s.codec = name
	s.codecMu.Unlock()
}

func (s *Session) codecName() string {
	s.codecMu.RLock()
	defer s.codecMu.RUnlock()
	return s.codec
}

// StartCapture pulls frames from the Source, applies DSP, gates on
// PTT/VAD, encodes and transmits. Blocks until the source ends.
func (s *Session) StartCapture(ctx context.Context) error {
	if s.opt.Source == nil {
		return nil
	}
	enc, err := audio.New(s.codecName())
	if err != nil {
		return err
	}
	var seq, ts uint32
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		pcm, ok := s.opt.Source.Next()
		if !ok {
			return nil
		}
		s.ns.Process(pcm)
		s.ec.Process(pcm)
		s.agc.Process(pcm)
		active := s.vad.Process(pcm)
		// Push-to-talk overrides VAD: hold the key, hold the mic.
		if s.ptt.Load() {
			active = true
		}
		// Mute wins over everything, PTT included.
		if s.muted.Load() {
			active = false
		}
		if active != s.speakOn.Load() {
			s.speakOn.Store(active)
			s.send(proto.TSpeak, proto.SpeakRequest{On: active})
		}
		if !active {
			continue
		}
		frame := enc.Encode(pcm)
		if len(frame) == 0 {
			continue
		}
		// mediaID arrives with the welcome message, which races StartCapture;
		// read it per frame and drop frames until the session is logged in.
		s.mu.RLock()
		me := s.mediaID
		s.mu.RUnlock()
		if me == 0 {
			continue
		}
		h := proto.MediaHeader{Kind: proto.MediaKindAudio, Sender: me, Seq: seq, TS: ts, Payload: frame}
		seq++
		ts += uint32(len(pcm))
		out := h.Marshal()
		for _, sealed := range s.sealFor(out) {
			s.sendMedia(ctx, sealed)
		}
	}
}

func (s *Session) sendMedia(ctx context.Context, frame []byte) {
	if s.udp != nil {
		da, err := net.ResolveUDPAddr("udp", s.serverMediaAddr())
		if err == nil {
			s.udp.WriteTo(frame, da)
			return
		}
	}
	conn := s.conn
	if conn != nil {
		wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		conn.Write(wctx, websocket.MessageBinary, frame)
		cancel()
	}
}

func (s *Session) serverMediaAddr() string {
	host := "127.0.0.1"
	var port int
	if u := s.opt.URL; u != "" {
		if h, p, err := net.SplitHostPort(stripScheme(u)); err == nil {
			host = h
			port, _ = net.LookupPort("udp", p)
		}
	}
	s.mu.RLock()
	mp := s.mediaPort
	s.mu.RUnlock()
	if mp != 0 {
		port = mp
	}
	return net.JoinHostPort(host, fmt.Sprint(port))
}

func stripScheme(u string) string {
	for _, p := range []string{"ws://", "wss://", "http://", "https://"} {
		if len(u) > len(p) && u[:len(p)] == p {
			return u[len(p):]
		}
	}
	return u
}

// Setters used by UI / hotkeys.
func (s *Session) SetPTT(on bool)             { s.ptt.Store(on) }
func (s *Session) SetMuted(m bool)            { s.muted.Store(m) }
func (s *Session) ToggleMute() bool           { v := !s.muted.Load(); s.muted.Store(v); return v }
func (s *Session) SetSource(src Source)       { s.opt.Source = src }
func (s *Session) Stats() (recv, lost uint64) { return s.recv.Load(), s.loss.Load() }
func (s *Session) SessionID() string          { s.mu.RLock(); defer s.mu.RUnlock(); return s.sessionID }

// SetShare turns this client's screen share on or off. The server gates it on
// PermSpeak/mute; frames are only sent while the session believes it is on.
func (s *Session) SetShare(on bool) error {
	if on {
		s.mu.RLock()
		me := s.mediaID
		s.mu.RUnlock()
		if me == 0 {
			return errors.New("not logged in")
		}
	}
	if err := s.send(proto.TShare, proto.ShareRequest{On: on}); err != nil {
		return err
	}
	s.sharing.Store(on)
	return nil
}

// Sharing reports the local share flag set by SetShare.
func (s *Session) Sharing() bool { return s.sharing.Load() }

// SendVideoFrame splits one JPEG into sealed fragments and transmits them to
// the current channel. A no-op unless SetShare(true) is active. Frames are
// best-effort: a dropped fragment drops that frame on the receiver.
func (s *Session) SendVideoFrame(ctx context.Context, jpeg []byte) error {
	if !s.sharing.Load() {
		return errors.New("not sharing")
	}
	s.mu.RLock()
	me := s.mediaID
	s.mu.RUnlock()
	if me == 0 {
		return errors.New("not logged in")
	}
	frame := s.videoSeq.Add(1)
	for _, h := range proto.SplitVideo(frame, jpeg) {
		h.Sender = me
		out := h.Marshal()
		for _, sealed := range s.sealFor(out) {
			s.sendMedia(ctx, sealed)
		}
	}
	return nil
}

// SendChat posts one message to the current channel, or to a session id
// when to is non-empty.
func (s *Session) SendChat(text, to string) error {
	return s.send(proto.TChat, proto.ChatRequest{Text: text, To: to})
}

// Moderate asks the server to mute/unmute/kick/ban another member. The
// server enforces rank and PermKick; errors come back via the Event log.
func (s *Session) Moderate(action, target, reason string, duration int) error {
	return s.send(proto.TMod, proto.ModRequest{Action: action, Target: target, Reason: reason, Duration: duration})
}

// Users returns the cached role table and asks the server for a fresh one.
func (s *Session) Users() proto.UsersResponse {
	s.mu.RLock()
	u := s.roleTable
	s.mu.RUnlock()
	_ = s.send(proto.TUsers, struct{}{})
	return u
}

// Grant sets the role of an identity (ed25519 pubkey hex).
func (s *Session) Grant(identity, role string) error {
	if identity == "" {
		return errors.New("grant: identity required")
	}
	// TGrant is answered with RUsers (ok) or RError (refused), so wait for one
	// of them instead of reporting success blindly.
	s.grantMu.Lock()
	defer s.grantMu.Unlock()
	ack := make(chan string, 1)
	s.mu.Lock()
	s.grantAck = ack
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.grantAck = nil
		s.mu.Unlock()
	}()
	if err := s.send(proto.TGrant, proto.GrantRequest{Identity: identity, Role: role}); err != nil {
		return err
	}
	select {
	case text := <-ack:
		if text != "" {
			return errors.New("grant rejected: " + text)
		}
		return nil
	case <-time.After(5 * time.Second):
		return errors.New("grant: no answer from server")
	}
}

// MemberCount is how many peers the roster currently holds.
func (s *Session) MemberCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.members)
}

func (s *Session) Snapshot() (chans []proto.Channel, members []proto.Member, speaking map[string]bool, cur int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	chans = append(chans, s.channels...)
	for _, m := range s.members {
		members = append(members, m)
	}
	speaking = map[string]bool{}
	for k, v := range s.speaking {
		speaking[k] = v
	}
	return chans, members, speaking, s.channel
}

// Close tears the session down for good (no reconnect).
func (s *Session) Close() error {
	s.closed.Store(true)
	if s.conn != nil {
		s.conn.CloseNow()
	}
	if s.udp != nil {
		s.udp.Close()
	}
	return nil
}
