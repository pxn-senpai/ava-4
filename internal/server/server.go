package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"tsopen/internal/proto"

	"github.com/coder/websocket"
)

// Server holds all session state. One mutex guards the whole map: the
// critical sections are microseconds, and correctness beats contention
// at this scale.
type Server struct {
	cfg     *Config
	log     *slog.Logger
	mu      sync.Mutex
	chans   []*channel
	sess    map[string]*session
	byMedia map[uint32]*session
	byAddr  map[string]*session
	bans    []Ban
	// roles is the live role table (identity -> role) set by TGrant. It
	// shadows nothing: config users still win, so an operator can pin a role
	// in the config file and the UI cannot loosen it.
	roles map[string]string
	// resume maps a live token to the session it can reclaim, and tombstones
	// holds dropped sessions whose owner may still come back for ResumeTTL.
	resume     map[string]string
	tombstones map[string]resumable
	nextID     atomic.Uint32
	nextChan   atomic.Int64
	started    time.Time
	// authLim throttles password/identity attempts per peer IP; chatLim
	// throttles chat per session. Both are in-process token buckets.
	authLim *limiter
	chatLim *limiter
}

type channel struct {
	proto.Channel
	password string
	minRole  string
}

// Ban is one refused identity. Expires==0 means permanent.
type Ban struct {
	Identity string
	Reason   string
	Expires  time.Time
}

// resumable is what survives a dropped session: the identity that owned it,
// the ids the client must keep, and where it sat when the link died.
type resumable struct {
	id       string
	identity string
	name     string
	mediaID  uint32
	ch       int
	speaking bool
	sharing  bool
	expires  time.Time
}

// DefaultResumeTTL is how long a dropped session stays claimable.
const DefaultResumeTTL = 2 * time.Minute

type session struct {
	id       string
	name     string
	identity string
	role     string
	mediaID  uint32
	pubKey   []byte // ephemeral X25519 public key for E2E media
	addr     string
	ip       string // peer IP from the signaling connection
	conn     *websocket.Conn
	send     chan outMsg
	ch       int
	speaking bool
	sharing  bool
	muted    bool
	// serverMuted is set by a moderator; unlike muted (self-mute) only the
	// server can lift it and the roster exposes it to everyone.
	serverMuted bool
	// noResume suppresses the resume tombstone for kicked members.
	noResume bool
	// chal is the one-shot resume nonce this connection must sign. Cleared
	// after every verify attempt; a new connection starts with none.
	chal   []byte
	closed atomic.Bool
}

// outMsg is one queued outbound WebSocket message: signaling text or a
// media frame for clients that cannot use UDP (browsers).
type outMsg struct {
	bin  bool
	data []byte
}

// Login and chat limits. A real user types far below these; a script
// guessing the server password or flooding a channel hits them fast.
const (
	authRate  = 0.5 // attempts per second, sustained
	authBurst = 10  // attempts allowed back to back
	chatRate  = 2   // messages per second, sustained
	chatBurst = 10
)

func New(cfg *Config, log *slog.Logger) *Server {
	s := &Server{
		cfg:        cfg,
		log:        log,
		sess:       map[string]*session{},
		byMedia:    map[uint32]*session{},
		byAddr:     map[string]*session{},
		started:    time.Now(),
		authLim:    newLimiter(authRate, authBurst),
		chatLim:    newLimiter(chatRate, chatBurst),
		resume:     map[string]string{},
		tombstones: map[string]resumable{},
		roles:      map[string]string{},
	}
	// Media ids start at 1 so a peer that has not logged in yet (id 0)
	// can never be mistaken for a real session.
	s.nextID.Store(1)
	s.nextChan.Store(int64(len(cfg.Channels)))
	for i, c := range cfg.Channels {
		if c.Name == "" {
			c.Name = fmt.Sprintf("Channel %d", i)
		}
		s.chans = append(s.chans, &channel{
			Channel:  channelProto(i+1, c),
			password: c.Password,
			minRole:  c.Role,
		})
	}
	if err := s.loadState(); err != nil {
		log.Error("state load failed, using config", "path", cfg.StateFile, "err", err)
	}
	return s
}

// AddBan refuses an identity for d (0 = permanent) and drops its sessions.
func (s *Server) AddBan(identity, reason string, d time.Duration) {
	if identity == "" {
		return
	}
	var exp time.Time
	if d > 0 {
		exp = time.Now().Add(d)
	}
	s.mu.Lock()
	s.bans = append(s.bans, Ban{Identity: identity, Reason: reason, Expires: exp})
	var drop []*session
	for _, x := range s.sess {
		if x.identity == identity {
			drop = append(drop, x)
		}
	}
	s.mu.Unlock()
	for _, x := range drop {
		x.sendErr("banned", "you are banned: "+reason)
		x.conn.Close(websocket.StatusPolicyViolation, "banned")
	}
	s.persist()
}

// isBanned reports an active ban for identity and prunes expired ones.
func (s *Server) isBanned(identity string) (Ban, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneBansLocked()
	for _, b := range s.bans {
		if b.Identity == identity {
			return b, true
		}
	}
	return Ban{}, false
}

// pruneBansLocked drops expired bans. Caller holds s.mu.
func (s *Server) pruneBansLocked() {
	now := time.Now()
	kept := s.bans[:0]
	for _, b := range s.bans {
		if b.Expires.IsZero() || b.Expires.After(now) {
			kept = append(kept, b)
		}
	}
	s.bans = kept
}

// channelProto builds the wire view of a configured channel. id is the
// channel's 1-based id, which is also its display order plus one.
func channelProto(id int, c ChannelConfig) proto.Channel {
	return proto.Channel{ID: id, Name: c.Name, Order: id - 1, MaxUsers: c.MaxUsers, HasPassword: c.Password != ""}
}

// Run starts the UDP media relay and the WebSocket/HTTP listener.
func (s *Server) Run(ctx context.Context) error {
	unlock, err := s.lockState()
	if err != nil {
		return err
	}
	defer unlock()
	udp, err := net.ListenPacket("udp", s.cfg.MediaListen)
	if err != nil {
		return fmt.Errorf("udp listen: %w", err)
	}
	defer udp.Close()
	go s.mediaLoop(ctx, udp)

	srv := &http.Server{Addr: s.cfg.Listen, Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sh, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		srv.Shutdown(sh)
	}()
	s.log.Info("listening", "ws", s.cfg.Listen, "udp", s.cfg.MediaListen, "channels", len(s.chans))
	if s.cfg.TLSCert != "" && s.cfg.TLSKey != "" {
		srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		return ignoreClosed(srv.ListenAndServeTLS(s.cfg.TLSCert, s.cfg.TLSKey))
	}
	return ignoreClosed(srv.ListenAndServe())
}

// ignoreClosed treats a graceful shutdown as a clean exit.
func ignoreClosed(err error) error {
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Handler is the HTTP surface (WS signaling, health, optional static UI).
// Exported so tests can mount it on httptest.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", s.handleWS)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	if dir := os.Getenv("TSOPEN_WEB"); dir != "" {
		mux.Handle("/", http.FileServer(http.Dir(dir)))
	}
	return mux
}

// ServeMedia runs the relay loop on an already-bound socket (tests).
func (s *Server) ServeMedia(ctx context.Context, pc net.PacketConn) {
	go s.mediaLoop(ctx, pc)
}

// ---- media relay ----

func (s *Server) mediaLoop(ctx context.Context, pc net.PacketConn) {
	buf := make([]byte, proto.MaxFrame)
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		pc.SetReadDeadline(time.Now().Add(time.Second))
		n, addr, err := pc.ReadFrom(buf)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return
		}
		src := s.sessionByAddr(addr.String())
		if src == nil {
			continue
		}
		s.relay(pc, src, buf[:n])
	}
}

// relay forwards one media frame to everyone in the sender's channel.
// Server is authoritative for sender and channel: a client cannot spoof
// who is talking or into which channel. Peers with a registered UDP
// address get UDP; the rest (browser clients) get a binary WS frame.
// relay forwards one sealed frame to its addressed recipient. The payload
// stays opaque: the server has no key. Routing is only trusted after the
// claimed sender matches the address the frame actually came from.
func (s *Server) relay(pc net.PacketConn, src *session, raw []byte) {
	dstID, srcID, ok := proto.MediaRoute(raw)
	if !ok || srcID != src.mediaID {
		return
	}
	s.mu.Lock()
	dst := s.byMedia[dstID]
	// Speaking state is read under the same lock that resolved the
	// recipient: checking src.speaking/muted without the lock raced with
	// setSpeaking and with session teardown.
	allowed := (src.speaking || src.sharing) && !src.muted && !src.serverMuted
	s.mu.Unlock()
	if dst == nil || dst.id == src.id || dst.ch != src.ch || !allowed {
		return
	}
	if dst.addr != "" && pc != nil {
		if da, err := net.ResolveUDPAddr("udp", dst.addr); err == nil {
			pc.WriteTo(raw, da)
			return
		}
	}
	dst.sendBin(raw)
}

// registerKey stores a client's ephemeral public key and pushes the full
// key set to everyone. Only public halves ever reach the server.
func (s *Server) registerKey(x *session, req proto.MediaKeyRequest) {
	if len(req.PublicKey) != 32 {
		x.sendErr("bad-key", "expected 32-byte X25519 public key")
		return
	}
	s.mu.Lock()
	x.pubKey = append([]byte(nil), req.PublicKey...)
	s.mu.Unlock()
	s.broadcastMediaKeys()
}

func (s *Server) broadcastMediaKeys() {
	s.mu.Lock()
	type entry struct {
		sess *session
		resp proto.MediaKeysResponse
	}
	var all []*session
	for _, x := range s.sess {
		all = append(all, x)
	}
	out := make([]entry, 0, len(all))
	for _, x := range all {
		r := proto.MediaKeysResponse{MediaID: x.mediaID}
		for _, o := range all {
			if o.id == x.id || o.pubKey == nil {
				continue
			}
			r.Peers = append(r.Peers, proto.PeerKey{MediaID: o.mediaID, PublicKey: o.pubKey})
		}
		out = append(out, entry{x, r})
	}
	s.mu.Unlock()
	for _, e := range out {
		e.sess.sendMsg(proto.RMediaKeys, e.resp)
	}
}

func (s *Server) sessionByAddr(a string) *session {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.byAddr[a]
}

func (s *Server) sessionsInChannel(ch int) []*session {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*session
	for _, x := range s.sess {
		if x.ch == ch && !x.closed.Load() {
			out = append(out, x)
		}
	}
	return out
}

// ---- websocket signaling ----

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		// Same-origin only unless explicitly opened. Set OriginPatterns
		// here if you host the UI on another domain.
		InsecureSkipVerify: r.Header.Get("Origin") == "",
	})
	if err != nil {
		return
	}
	sess := &session{
		id:   newID(),
		role: s.cfg.DefaultRole,
		conn: conn,
		send: make(chan outMsg, 64),
		ch:   firstChannelID(s.chans),
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		sess.ip = host
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go sess.writer(ctx)
	defer s.drop(sess)
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if typ == websocket.MessageBinary {
			// Media over WebSocket: fallback for clients without UDP.
			s.relay(nil, sess, data)
			continue
		}
		if typ != websocket.MessageText {
			continue
		}
		var env proto.Envelope
		if err := json.Unmarshal(data, &env); err != nil {
			sess.sendErr("bad-message", "malformed envelope")
			continue
		}
		s.dispatch(sess, env, &env.Data)
	}
}

func (s *Server) drop(x *session) {
	if !x.closed.CompareAndSwap(false, true) {
		return
	}
	s.mu.Lock()
	delete(s.sess, x.id)
	if s.byMedia[x.mediaID] == x {
		delete(s.byMedia, x.mediaID)
	}
	if x.addr != "" && s.byAddr[x.addr] == x {
		delete(s.byAddr, x.addr)
	}
	s.mu.Unlock()
	x.conn.CloseNow()
	if x.mediaID == 0 {
		// Never logged in: no presence to retract, no roster to refresh.
		return
	}
	// Keep the session claimable for a moment so a flaky link can come back
	// with the same session and media id instead of a new identity.
	if ttl := s.resumeTTL(); ttl > 0 && !x.noResume {
		s.mu.Lock()
		s.expireTombstonesLocked()
		s.tombstones[x.id] = resumable{
			id: x.id, identity: x.identity, name: x.name, mediaID: x.mediaID,
			ch: x.ch, speaking: x.speaking, sharing: x.sharing, expires: time.Now().Add(ttl),
		}
		s.mu.Unlock()
	}
	s.broadcastPresence(proto.Member{SessionID: x.id, MediaID: x.mediaID, Name: x.name, ChannelID: x.ch, Role: x.role}, true)
	s.broadcastRoster()
}

// mediaPortLocked is the UDP port clients should talk to, 0 if unparsable.
func (s *Server) mediaPortLocked() int {
	if _, p, err := net.SplitHostPort(s.cfg.MediaListen); err == nil {
		n, _ := strconv.Atoi(p)
		return n
	}
	return 0
}

// resumeTTL is the effective window, 0 when resume is disabled.
func (s *Server) resumeTTL() time.Duration {
	switch {
	case s.cfg.ResumeTTL < 0:
		return 0
	case s.cfg.ResumeTTL == 0:
		return DefaultResumeTTL
	}
	return s.cfg.ResumeTTL
}

// issueTokenLocked mints a fresh resume token for x, invalidating older ones.
// Caller holds s.mu.
func (s *Server) issueTokenLocked(x *session) string {
	if s.resumeTTL() == 0 {
		return ""
	}
	for t, id := range s.resume {
		if id == x.id {
			delete(s.resume, t)
		}
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	tok := hex.EncodeToString(b)
	s.resume[tok] = x.id
	return tok
}

// resumeSession lets a reconnecting client keep its session and media id, so
// peers keep the E2E key binding and it keeps its channel seat.
func (s *Server) resumeSession(x *session, req proto.ResumeRequest) {
	if !s.authLim.allow(x.ip) {
		x.sendErr("rate-limited", "too many attempts, slow down")
		return
	}
	if req.Identity == "" || req.Token == "" {
		x.sendErr("bad-resume", "session expired, log in again")
		return
	}
	if b, ok := s.isBanned(req.Identity); ok {
		x.sendErr("banned", "you are banned: "+b.Reason)
		return
	}
	s.mu.Lock()
	s.expireTombstonesLocked()
	oldID, ok := s.resume[req.Token]
	var t resumable
	if ok {
		t, ok = s.tombstones[oldID]
	}
	if !ok || t.identity != req.Identity {
		s.mu.Unlock()
		x.sendErr("bad-resume", "session expired, log in again")
		return
	}
	// A leaked token is not enough on a plain ws:// link: the caller must
	// prove it holds the identity key the token is bound to.
	pub, err := hex.DecodeString(req.Identity)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		s.mu.Unlock()
		x.chal = nil
		x.sendErr("bad-resume", "session expired, log in again")
		return
	}
	if len(req.Sig) == 0 {
		nonce := make([]byte, 32)
		if _, err := rand.Read(nonce); err != nil {
			s.mu.Unlock()
			x.sendErr("bad-resume", "session expired, log in again")
			return
		}
		x.chal = nonce
		s.mu.Unlock()
		x.sendMsg(proto.RChallenge, proto.ChallengeResponse{Nonce: nonce})
		return
	}
	if len(x.chal) != 32 || !ed25519.Verify(pub, proto.ResumeProof(x.chal, req.Token, req.Identity), req.Sig) {
		x.chal = nil
		s.mu.Unlock()
		x.sendErr("bad-resume", "session expired, log in again")
		return
	}
	x.chal = nil
	delete(s.resume, req.Token)
	delete(s.tombstones, oldID)

	ch := t.ch
	if s.channelByIDLocked(ch) == nil {
		ch = firstChannelID(s.chans)
	}
	x.id, x.identity, x.mediaID = t.id, t.identity, t.mediaID
	x.ch, x.speaking = ch, t.speaking
	x.sharing = false // a share does not survive a drop: its frame ids would be stale
	// Role may have been granted while the session was dropped; the display
	// name is whatever the config pins, else what the session had before.
	x.role = s.roleOfLocked(t.identity)
	x.name = t.name
	if u, ok := s.cfg.Users[t.identity]; ok && u.Name != "" {
		x.name = u.Name
	}
	s.sess[x.id] = x
	s.byMedia[x.mediaID] = x
	tok := s.issueTokenLocked(x)
	chans := s.channelListLocked()
	mediaPort := s.mediaPortLocked()
	s.mu.Unlock()

	// Welcome goes first: the client is blocked waiting for it. The client
	// then re-registers its ephemeral key and UDP address, which republishes
	// the key to everyone in the channel.
	x.sendMsg(proto.RWelcome, proto.WelcomeResponse{
		ServerName:  s.cfg.Name,
		Version:     proto.Version,
		SessionID:   x.id,
		ResumeToken: tok,
		MediaID:     x.mediaID,
		Channels:    chans,
		Codecs:      codecNames(s.cfg.Codec),
		MediaPort:   mediaPort,
		Roles:       roleNames(),
	})
	x.sendMsg(proto.RResumed, proto.JoinedResponse{ChannelID: ch, Members: s.membersIn(ch)})
	s.broadcastPresence(proto.Member{SessionID: x.id, MediaID: x.mediaID, Name: x.name, ChannelID: ch, Role: x.role}, false)
	s.broadcastRoster()
}

// expireTombstonesLocked drops sessions nobody reclaimed in time.
func (s *Server) expireTombstonesLocked() {
	now := time.Now()
	for id, t := range s.tombstones {
		if now.After(t.expires) {
			delete(s.tombstones, id)
			for tok, sid := range s.resume {
				if sid == id {
					delete(s.resume, tok)
				}
			}
		}
	}
}

func (s *session) writer(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case m, ok := <-s.send:
			if !ok {
				return
			}
			wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			mt := websocket.MessageText
			if m.bin {
				mt = websocket.MessageBinary
			}
			err := s.conn.Write(wctx, mt, m.data)
			cancel()
			if err != nil {
				return
			}
		}
	}
}

// send queues one envelope. Payload may be nil, a struct, or json.RawMessage.
func (x *session) sendMsg(typ string, payload any) {
	var raw []byte
	switch p := payload.(type) {
	case nil:
	case []byte:
		raw = p
	default:
		b, err := json.Marshal(p)
		if err != nil {
			return
		}
		raw = b
	}
	b, err := json.Marshal(proto.Envelope{Type: typ, Data: raw})
	if err != nil {
		return
	}
	select {
	case x.send <- outMsg{data: b}:
	default: // slow client: drop rather than block the hub
	}
}

func (x *session) sendBin(b []byte) {
	// The queue owns the buffer: a slow consumer must never see bytes
	// the relay loop overwrites on its next read.
	cp := append([]byte(nil), b...)
	select {
	case x.send <- outMsg{bin: true, data: cp}:
	default:
	}
}

func (x *session) sendErr(code, text string) {
	x.sendMsg(proto.RError, proto.ErrorResponse{Code: code, Text: text})
}

func (s *Server) dispatch(x *session, env proto.Envelope, data *[]byte) {
	switch env.Type {
	case proto.TLogin:
		var req proto.LoginRequest
		if !decode(x, *data, &req) {
			return
		}
		s.login(x, req)
	case proto.TJoin:
		var req proto.JoinRequest
		if !decode(x, *data, &req) {
			return
		}
		s.join(x, req)
	case proto.TMediaAddr:
		var req proto.MediaAddrRequest
		if !decode(x, *data, &req) {
			return
		}
		s.registerAddr(x, req)
	case proto.TMediaKey:
		var req proto.MediaKeyRequest
		if !decode(x, *data, &req) {
			return
		}
		s.registerKey(x, req)
	case proto.TSpeak:
		var req proto.SpeakRequest
		if !decode(x, *data, &req) {
			return
		}
		s.setSpeaking(x, req.On)
	case proto.TShare:
		var req proto.ShareRequest
		if !decode(x, *data, &req) {
			return
		}
		s.setSharing(x, req.On)
	case proto.TChat:
		var req proto.ChatRequest
		if !decode(x, *data, &req) {
			return
		}
		s.chat(x, req)
	case proto.TChanEdit:
		var req proto.ChannelEditRequest
		if !decode(x, *data, &req) {
			return
		}
		s.chanEdit(x, req)
	case proto.TResume:
		var req proto.ResumeRequest
		if !decode(x, *data, &req) {
			return
		}
		s.resumeSession(x, req)
	case proto.TMod:
		var req proto.ModRequest
		if !decode(x, *data, &req) {
			return
		}
		s.moderate(x, req)
	case proto.TUsers:
		s.sendUsers(x)
	case proto.TGrant:
		var req proto.GrantRequest
		if !decode(x, *data, &req) {
			return
		}
		s.grant(x, req)
	case proto.TPing:
		x.sendMsg(proto.RPong, nil)
	default:
		x.sendErr("bad-type", "unknown message type "+env.Type)
	}
}

func decode(x *session, raw []byte, v any) bool {
	if len(raw) == 0 {
		x.sendErr("bad-message", "missing payload")
		return false
	}
	if err := json.Unmarshal(raw, v); err != nil {
		x.sendErr("bad-message", err.Error())
		return false
	}
	return true
}

func (s *Server) login(x *session, req proto.LoginRequest) {
	if !s.authLim.allow(x.ip) {
		x.sendErr("rate-limited", "too many attempts, slow down")
		return
	}
	if s.cfg.Password != "" && req.Password != s.cfg.Password {
		x.sendErr("auth", "wrong server password")
		return
	}
	if b, ok := s.isBanned(req.Identity); ok {
		x.sendErr("banned", "you are banned: "+b.Reason)
		return
	}
	if req.Name == "" || len(req.Name) > 32 {
		x.sendErr("bad-name", "name must be 1..32 chars")
		return
	}
	role, cfgName := s.roleOf(req.Identity)
	name := req.Name
	if cfgName != "" {
		name = cfgName
	}
	s.mu.Lock()
	x.name, x.identity, x.role, x.mediaID = name, req.Identity, role, s.nextID.Add(1)
	s.sess[x.id] = x
	s.byMedia[x.mediaID] = x
	s.expireTombstonesLocked()
	token := s.issueTokenLocked(x)
	chans := s.channelListLocked()
	mediaPort := s.mediaPortLocked()
	s.mu.Unlock()

	x.sendMsg(proto.RWelcome, proto.WelcomeResponse{
		ServerName:  s.cfg.Name,
		Version:     proto.Version,
		SessionID:   x.id,
		ResumeToken: token,
		MediaID:     x.mediaID,
		Channels:    chans,
		Codecs:      codecNames(s.cfg.Codec),
		MediaPort:   mediaPort,
		Roles:       roleNames(),
	})
	s.broadcastPresence(proto.Member{SessionID: x.id, MediaID: x.mediaID, Name: x.name, ChannelID: x.ch, Role: x.role}, false)
	s.broadcastRoster()
}

func (s *Server) registerAddr(x *session, req proto.MediaAddrRequest) {
	host, _, err := net.SplitHostPort(req.Addr)
	if err != nil {
		x.sendErr("bad-addr", "expected ip:port")
		return
	}
	// Bind the media address to the signaling peer: otherwise any client
	// could claim another peer's ip:port and receive its audio.
	if x.ip != "" && !sameHost(host, x.ip) {
		x.sendErr("bad-addr", "addr must match your connection")
		return
	}
	s.mu.Lock()
	if x.addr != "" && s.byAddr[x.addr] == x {
		delete(s.byAddr, x.addr)
	}
	// Same host is not enough: two clients behind one NAT share an IP, so
	// a same-host address may belong to another peer. Never steal it.
	if owner := s.byAddr[req.Addr]; owner != nil && owner != x {
		s.mu.Unlock()
		x.sendErr("bad-addr", "addr already in use")
		return
	}
	x.addr = req.Addr
	s.byAddr[req.Addr] = x
	s.mu.Unlock()
}

func sameHost(a, b string) bool {
	if a == b {
		return true
	}
	pa, err := netip.ParseAddr(a)
	if err != nil {
		return false
	}
	pb, err := netip.ParseAddr(b)
	if err != nil {
		return false
	}
	return pa.Unmap() == pb.Unmap()
}

func (s *Server) join(x *session, req proto.JoinRequest) {
	s.mu.Lock()
	ch := s.channelByIDLocked(req.ChannelID)
	if ch == nil {
		s.mu.Unlock()
		x.sendErr("bad-channel", "no such channel")
		return
	}
	perms := s.effectivePerms(x, ch)
	occupied := 0
	for _, o := range s.sess {
		if o.ch == ch.ID {
			occupied++
		}
	}
	s.mu.Unlock()

	if !perms.Has(proto.PermJoinChannel) {
		x.sendErr("permission", "not allowed in this channel")
		return
	}
	if ch.password != "" && req.Password != ch.password {
		x.sendErr("permission", "wrong channel password")
		return
	}
	if ch.MaxUsers > 0 && occupied >= ch.MaxUsers {
		x.sendErr("full", "channel is full")
		return
	}
	s.movingFrom(x, ch.ID)
	x.sendMsg(proto.RJoined, proto.JoinedResponse{ChannelID: ch.ID, Members: s.membersIn(ch.ID)})
	s.broadcastRoster()
}

func (s *Server) movingFrom(x *session, to int) {
	s.mu.Lock()
	old := x.ch
	x.ch = to
	x.speaking = false
	wasSharing := x.sharing
	x.sharing = false
	m := proto.Member{SessionID: x.id, MediaID: x.mediaID, Name: x.name, ChannelID: to, Role: x.role}
	s.mu.Unlock()
	if wasSharing {
		s.broadcastAll(proto.RShare, proto.ShareEvent{SessionID: x.id, On: false})
	}
	if old != to {
		s.broadcastPresence(proto.Member{SessionID: x.id, MediaID: x.mediaID, Name: x.name, ChannelID: old, Role: x.role}, true)
	}
	s.broadcastPresence(m, false)
}

func (s *Server) setSpeaking(x *session, on bool) {
	s.mu.Lock()
	perms := s.effectivePerms(x, s.channelByIDLocked(x.ch))
	if on && (!perms.Has(proto.PermSpeak) || x.muted || x.serverMuted) {
		s.mu.Unlock()
		if x.serverMuted {
			x.sendErr("muted", "you are muted by a moderator")
		} else {
			x.sendErr("permission", "cannot speak here")
		}
		return
	}
	x.speaking = on
	ch := x.ch
	s.mu.Unlock()
	for _, o := range s.sessionsInChannel(ch) {
		o.sendMsg(proto.RSpeak, proto.SpeakEvent{SessionID: x.id, On: on})
	}
}

// setSharing gates screen share on PermSpeak, role perms and the same
// mute state as audio. One sharer per channel: starting a share drops any
// other sharer so the relay never has to carry two video streams.
func (s *Server) setSharing(x *session, on bool) {
	s.mu.Lock()
	perms := s.effectivePerms(x, s.channelByIDLocked(x.ch))
	if on && (!perms.Has(proto.PermSpeak) || x.muted || x.serverMuted) {
		s.mu.Unlock()
		if x.serverMuted {
			x.sendErr("muted", "you are muted by a moderator")
		} else {
			x.sendErr("permission", "cannot share here")
		}
		return
	}
	if x.sharing == on {
		s.mu.Unlock()
		return
	}
	ch := x.ch
	x.sharing = on
	var evicted []*session
	if on {
		for _, o := range s.sess {
			if o.ch == ch && o.sharing && o.id != x.id {
				o.sharing = false
				evicted = append(evicted, o)
			}
		}
	}
	s.mu.Unlock()
	for _, o := range evicted {
		s.broadcastAll(proto.RShare, proto.ShareEvent{SessionID: o.id, On: false})
	}
	s.broadcastAll(proto.RShare, proto.ShareEvent{SessionID: x.id, On: on})
	s.broadcastRoster()
}

func (s *Server) chat(x *session, req proto.ChatRequest) {
	if !s.chatLim.allow(x.id) {
		x.sendErr("rate-limited", "chatting too fast")
		return
	}
	if req.Text == "" || len(req.Text) > 4000 {
		x.sendErr("bad-message", "text must be 1..4000 chars")
		return
	}
	ev := proto.ChatEvent{From: x.id, FromName: x.name, Text: req.Text, TS: time.Now().UnixMilli()}
	if req.To != "" {
		s.mu.Lock()
		dst := s.sess[req.To]
		s.mu.Unlock()
		if dst == nil {
			x.sendErr("bad-target", "no such user")
			return
		}
		ev.To = req.To
		dst.sendMsg(proto.RChat, ev)
		x.sendMsg(proto.RChat, ev) // echo so the sender sees it in its DM view
		return
	}
	s.mu.Lock()
	target := x.ch
	if req.ChannelID != 0 {
		target = req.ChannelID
	}
	perms := s.effectivePerms(x, s.channelByIDLocked(target))
	s.mu.Unlock()
	if !perms.Has(proto.PermChat) {
		x.sendErr("permission", "cannot chat here")
		return
	}
	ev.ChannelID = target
	for _, o := range s.sessionsInChannel(target) {
		o.sendMsg(proto.RChat, ev)
	}
}

// moderate applies one moderation action from x against req.Target. Rank
// rule: nobody acts on an equal-or-higher rank. Server mute is a gate in
// setSpeaking; kick drops without a resume tombstone; ban goes through
// AddBan (drops the target and persists).
func (s *Server) moderate(x *session, req proto.ModRequest) {
	s.mu.Lock()
	t, ok := s.sess[req.Target]
	if !ok {
		s.mu.Unlock()
		x.sendErr("bad-target", "no such member")
		return
	}
	actorPerms := s.effectivePerms(x, s.channelByIDLocked(x.ch))
	if !actorPerms.Has(proto.PermKick) || rank(t.role) >= rank(x.role) {
		s.mu.Unlock()
		x.sendErr("permission", "you cannot moderate that member")
		return
	}
	if req.Action == "mute" || req.Action == "unmute" {
		t.serverMuted = req.Action == "mute"
	}
	// Kick/ban: a kicked user must not reclaim its session via TResume.
	if req.Action == "kick" || req.Action == "ban" {
		t.noResume = true
	}
	s.mu.Unlock()

	switch req.Action {
	case "mute", "unmute":
		s.broadcastAll(proto.RMod, proto.ModResponse{Action: req.Action, Target: t.id, ByName: x.name, Reason: req.Reason, Muted: req.Action == "mute"})
		s.broadcastRoster()
	case "kick":
		s.broadcastAll(proto.RMod, proto.ModResponse{Action: "kick", Target: t.id, ByName: x.name, Reason: req.Reason})
		t.sendErr("kicked", "kicked by "+x.name+": "+req.Reason)
		s.drop(t)
	case "ban":
		d := time.Duration(req.Duration) * time.Second
		s.AddBan(t.identity, req.Reason, d) // AddBan drops the target and persists
	default:
		// Unknown action must not leave an optimistic mute behind.
		s.mu.Lock()
		if cur, ok := s.sess[req.Target]; ok {
			cur.serverMuted = false
		}
		s.mu.Unlock()
		x.sendErr("bad-action", "unknown mod action "+req.Action)
	}
}

// roleOf resolves an identity's role: the config file wins, then the live
// grant table, then the default. Name is the config display name, if any.
func (s *Server) roleOf(identity string) (string, string) {
	if u, ok := s.cfg.Users[identity]; ok && u.Role != "" {
		return u.Role, u.Name
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.roleOfLocked(identity), ""
}

// roleOfLocked is roleOf for callers that already hold s.mu.
func (s *Server) roleOfLocked(identity string) string {
	if u, ok := s.cfg.Users[identity]; ok && u.Role != "" {
		return u.Role
	}
	if r, ok := s.roles[identity]; ok && r != "" {
		return r
	}
	return s.cfg.DefaultRole
}

// sendUsers answers TUsers with the whole role table.
func (s *Server) sendUsers(x *session) {
	s.mu.Lock()
	if !s.effectivePerms(x, s.channelByIDLocked(x.ch)).Has(proto.PermGrant) {
		s.mu.Unlock()
		x.sendErr("permission", "you cannot list roles")
		return
	}
	seen := make(map[string]bool, len(s.cfg.Users))
	out := make([]proto.UserEntry, 0, len(s.cfg.Users)+len(s.roles))
	for id, u := range s.cfg.Users {
		seen[id] = true
		out = append(out, proto.UserEntry{Identity: id, Name: u.Name, Role: u.Role, Source: "config"})
	}
	for id, role := range s.roles {
		if seen[id] {
			continue // config wins; do not show a shadowed entry
		}
		out = append(out, proto.UserEntry{Identity: id, Role: role, Source: "grant"})
	}
	for _, t := range s.sess {
		for i := range out {
			if out[i].Identity == t.identity {
				out[i].Online = true
			}
		}
	}
	s.mu.Unlock()

	sort.Slice(out, func(i, j int) bool {
		if rank(out[i].Role) != rank(out[j].Role) {
			return rank(out[i].Role) > rank(out[j].Role)
		}
		return out[i].Identity < out[j].Identity
	})
	x.sendMsg(proto.RUsers, proto.UsersResponse{Users: out, Roles: roleNames()})
}

// grant sets the role of an identity and pushes it onto every live session
// that identity owns. Rules: you need PermGrant, you may not hand out a role
// above your own, and you may not touch a member of equal-or-higher rank —
// the same ladder moderation uses.
func (s *Server) grant(x *session, req proto.GrantRequest) {
	if req.Identity == "" {
		x.sendErr("bad-target", "identity required")
		return
	}
	if _, ok := proto.RolePerms[req.Role]; !ok {
		x.sendErr("bad-role", "unknown role "+req.Role)
		return
	}
	// The UI knows session ids, not identities. Accept either: resolve a live
	// session id to the identity behind it so the grant outlives the session.
	target := req.Identity
	s.mu.Lock()
	for _, t := range s.sess {
		if t.id == req.Identity {
			target = t.identity
			break
		}
	}
	s.mu.Unlock()
	if target == "" {
		x.sendErr("bad-target", "unknown session or identity")
		return
	}
	// A grant is stored under the target identity, so refuse anything that is
	// not a real ed25519 public key hex: a stray session id would persist as a
	// user who can never log in.
	if b, err := hex.DecodeString(target); err != nil || len(b) != ed25519.PublicKeySize {
		x.sendErr("bad-target", "not an identity: "+target)
		return
	}
	req.Identity = target
	if _, pinned := s.cfg.Users[req.Identity]; pinned {
		x.sendErr("config-pinned", "role is pinned in the server config")
		return
	}
	cur, _ := s.roleOf(req.Identity) // takes the lock: call it before locking

	s.mu.Lock()
	if !s.effectivePerms(x, s.channelByIDLocked(x.ch)).Has(proto.PermGrant) {
		s.mu.Unlock()
		x.sendErr("permission", "you cannot change roles")
		return
	}
	if rank(req.Role) > rank(x.role) {
		s.mu.Unlock()
		x.sendErr("permission", "you cannot grant a role above your own")
		return
	}
	if req.Identity != x.identity && rank(cur) >= rank(x.role) {
		s.mu.Unlock()
		x.sendErr("permission", "you cannot change a member of equal or higher rank")
		return
	}
	if s.roles == nil {
		s.roles = make(map[string]string)
	}
	s.roles[req.Identity] = req.Role
	for _, t := range s.sess {
		if t.identity == req.Identity {
			t.role = req.Role
		}
	}
	s.mu.Unlock()

	s.log.Info("role granted", "by", x.name, "identity", req.Identity, "role", req.Role)
	s.persist()
	s.broadcastRoster()
	s.sendUsers(x)
}

func (s *Server) broadcastPresence(m proto.Member, left bool) {
	for _, o := range s.all() {
		o.sendMsg(proto.RPresence, proto.PresenceEvent{Member: m, Left: left})
	}
}

func (s *Server) broadcastRoster() {
	r := proto.RosterEvent{Channels: s.channelList(), Members: s.allMembers()}
	for _, o := range s.all() {
		o.sendMsg(proto.RRoster, r)
	}
}

// broadcastAll sends one signaling message to every connected session.
func (s *Server) broadcastAll(t string, v any) {
	for _, o := range s.all() {
		o.sendMsg(t, v)
	}
}

func (s *Server) all() []*session {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*session, 0, len(s.sess))
	for _, x := range s.sess {
		out = append(out, x)
	}
	return out
}

func (s *Server) membersIn(ch int) []proto.Member {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []proto.Member
	for _, x := range s.sess {
		if x.ch == ch {
			out = append(out, proto.Member{SessionID: x.id, MediaID: x.mediaID, Name: x.name, ChannelID: x.ch, Speaking: x.speaking, Role: x.role, Muted: x.serverMuted, Sharing: x.sharing})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (s *Server) allMembers() []proto.Member {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []proto.Member
	for _, x := range s.sess {
		out = append(out, proto.Member{SessionID: x.id, MediaID: x.mediaID, Name: x.name, ChannelID: x.ch, Speaking: x.speaking, Role: x.role, Muted: x.serverMuted, Sharing: x.sharing})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (s *Server) channelList() []proto.Channel {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.channelListLocked()
}

func (s *Server) channelListLocked() []proto.Channel {
	out := make([]proto.Channel, 0, len(s.chans))
	for _, c := range s.chans {
		out = append(out, c.Channel)
	}
	return out
}

func (s *Server) channelByIDLocked(id int) *channel {
	for _, c := range s.chans {
		if c.ID == id {
			return c
		}
	}
	return nil
}

// chanEdit applies one channel mutation. Every branch validates under the
// lock and only touches memory on success, so a rejected request changes
// nothing. Clients are moved out of a deleted channel before it disappears.
func (s *Server) chanEdit(x *session, req proto.ChannelEditRequest) {
	if x.id == "" {
		x.sendErr("auth", "log in first")
		return
	}
	s.mu.Lock()
	// Channel 0 is the lobby: always present, never editable.
	if !s.effectivePerms(x, s.channelByIDLocked(x.ch)).Has(proto.PermEditChannels) {
		s.mu.Unlock()
		x.sendErr("permission", "cannot edit channels")
		return
	}

	var ch *channel
	switch req.Action {
	case "create":
		if req.Name == nil || *req.Name == "" || len(*req.Name) > 64 {
			s.mu.Unlock()
			x.sendErr("bad-name", "name must be 1..64 chars")
			return
		}
		if req.MaxUsers != nil && *req.MaxUsers < 0 {
			s.mu.Unlock()
			x.sendErr("bad-limit", "maxUsers must be >= 0")
			return
		}
		id := int(s.nextChan.Add(1))
		ch = &channel{Channel: proto.Channel{ID: id, Name: *req.Name, Order: len(s.chans)}}
		if req.MaxUsers != nil {
			ch.MaxUsers = *req.MaxUsers
		}
		if req.Password != nil && *req.Password != "" {
			ch.password = *req.Password
			ch.HasPassword = true
		}
		s.chans = append(s.chans, ch)

	case "edit":
		ch = s.channelByIDLocked(req.ID)
		if ch == nil || ch.ID == 0 {
			s.mu.Unlock()
			x.sendErr("bad-channel", "no such channel")
			return
		}
		if req.Name != nil {
			if *req.Name == "" || len(*req.Name) > 64 {
				s.mu.Unlock()
				x.sendErr("bad-name", "name must be 1..64 chars")
				return
			}
			ch.Name = *req.Name
		}
		if req.MaxUsers != nil {
			if *req.MaxUsers < 0 {
				s.mu.Unlock()
				x.sendErr("bad-limit", "maxUsers must be >= 0")
				return
			}
			ch.MaxUsers = *req.MaxUsers
		}
		if req.Password != nil {
			ch.password = *req.Password
			ch.HasPassword = *req.Password != ""
		}

	case "move":
		ch = s.channelByIDLocked(req.ID)
		if ch == nil || ch.ID == 0 {
			s.mu.Unlock()
			x.sendErr("bad-channel", "no such channel")
			return
		}
		if req.Order != nil {
			ch.Order = *req.Order
		}

	case "delete":
		ch = s.channelByIDLocked(req.ID)
		if ch == nil || ch.ID == 0 {
			s.mu.Unlock()
			x.sendErr("bad-channel", "no such channel")
			return
		}
		for i, c := range s.chans {
			if c == ch {
				s.chans = append(s.chans[:i], s.chans[i+1:]...)
				break
			}
		}

	default:
		s.mu.Unlock()
		x.sendErr("bad-action", "action must be create, edit, move or delete")
		return
	}

	// Members of a deleted channel fall back to the lobby.
	var moved []*session
	if req.Action == "delete" {
		for _, o := range s.sess {
			if o.ch == ch.ID {
				o.ch = 0
				moved = append(moved, o)
			}
		}
	}
	s.mu.Unlock()

	for _, o := range moved {
		o.sendMsg(proto.RJoined, proto.JoinedResponse{ChannelID: 0})
	}
	resp := proto.ChannelEditResponse{Action: req.Action}
	if req.Action == "delete" {
		resp.Deleted = ch.ID
	} else {
		echo := ch.Channel
		resp.Channel = &echo
	}
	x.sendMsg(proto.RChanEdit, resp)
	s.broadcastRoster()
	s.persist()
}

// effectivePerms = role perms, intersected with the channel's permission
// mask when the channel restricts itself. Admins bypass channel masks.
func (s *Server) effectivePerms(x *session, ch *channel) proto.PermBits {
	p := proto.RolePerms[x.role]
	if ch == nil || ch.ID == 0 {
		return p
	}
	if ch.minRole != "" {
		if rank(x.role) < rank(ch.minRole) {
			return 0
		}
	}
	if ch.Channel.Permissions != 0 && x.role != "admin" {
		p &= ch.Channel.Permissions
	}
	return p
}

func rank(role string) int {
	switch role {
	case "admin":
		return 3
	case "moderator":
		return 2
	case "guest":
		return 1
	}
	return 0
}

func roleNames() []string { return []string{"admin", "moderator", "guest", "listener", "restricted"} }

func firstChannelID(cs []*channel) int {
	if len(cs) == 0 {
		return 0
	}
	return cs[0].ID
}

func codecNames(primary string) []string {
	out := []string{primary}
	for _, n := range []string{"opus", "adpcm", "pcm16"} {
		if n != primary {
			out = append(out, n)
		}
	}
	return out
}

func newID() string {
	var b [8]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
