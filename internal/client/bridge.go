package client

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"tsopen/internal/proto"
)

// WebBridge is the desktop backend for the custom UI: it holds the
// Manager and exposes a small JSON API over WebSocket at /api.
//
//	GET  /api/state            -> {"sessions":[RosterView...]}
//	POST /api/session          <- {"url","name","password","channel","codec"}
//	POST /api/speak            <- {"url","on"}      (PTT)
//	POST /api/mute             <- {"url"}           (toggle)
//	POST /api/join             <- {"url","channel","password"}
//	POST /api/channel          <- {"url","action","id","name","order","maxUsers","password"}
//	POST /api/chat             <- {"url","text","to"}
//	POST /api/share            <- {"url","on"}      (screen share on/off)
//	POST /api/mic              <- {"url","pcm"}     (base64 PCM16 from the browser)
//	POST /api/video            <- {"url","jpeg"}    (base64 JPEG frame out)
//	GET  /api/video?url=       -> latest received JPEG frame (image/jpeg)
//	GET  /api/events           (WebSocket: pushes state + chat + speak)
type WebBridge struct {
	mgr   *Manager
	log   *slog.Logger
	token string
	mu    sync.Mutex
	subs  map[chan []byte]struct{}

	mm   sync.Mutex
	mics map[string]*micSource

	fm   sync.Mutex
	last map[string]frameImage // newest inbound screen-share frame per session url
}

type frameImage struct {
	from uint32
	data []byte
}

func NewWebBridge(mgr *Manager, log *slog.Logger) *WebBridge {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		panic("client: cannot generate UI token: " + err.Error())
	}
	return &WebBridge{mgr: mgr, log: log, token: hex.EncodeToString(raw), subs: map[chan []byte]struct{}{}, mics: map[string]*micSource{}, last: map[string]frameImage{}}
}

func (b *WebBridge) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/state", b.guard(http.MethodGet, b.state))
	mux.HandleFunc("/api/session", b.guard("", b.sessionRoute))
	mux.HandleFunc("/api/speak", b.guard(http.MethodPost, b.speak))
	mux.HandleFunc("/api/mute", b.guard(http.MethodPost, b.mute))
	mux.HandleFunc("/api/mod", b.guard(http.MethodPost, b.mod))
	mux.HandleFunc("/api/roles", b.guard(http.MethodGet, b.roles))
	mux.HandleFunc("/api/grant", b.guard(http.MethodPost, b.grant))
	mux.HandleFunc("/api/join", b.guard(http.MethodPost, b.join))
	mux.HandleFunc("/api/channel", b.guard(http.MethodPost, b.channel))
	mux.HandleFunc("/api/chat", b.guard(http.MethodPost, b.chat))
	mux.HandleFunc("/api/share", b.guard(http.MethodPost, b.share))
	mux.HandleFunc("/api/mic", b.guard(http.MethodPost, b.mic))
	mux.HandleFunc("/api/video", b.guard("", b.video))
	mux.HandleFunc("/api/events", b.guard(http.MethodGet, b.events))
	mux.Handle("/", uiHandler(b.token))
	return mux
}

// guard rejects requests that do not carry the per-process UI token, and
// enforces the HTTP method when one is given. The token is handed to the UI in
// index.html only, so other origins cannot read it (same-origin policy) and
// cross-site requests cannot guess it.
func (b *WebBridge) guard(method string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if method != "" && r.Method != method {
			w.Header().Set("Allow", method)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		tok := r.Header.Get("X-TSOPEN-Token")
		if tok == "" {
			tok = r.URL.Query().Get("token")
		}
		if subtle.ConstantTimeCompare([]byte(tok), []byte(b.token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h(w, r)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func readJSON[T any](w http.ResponseWriter, r *http.Request) (T, bool) {
	var v T
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		http.Error(w, "content type must be application/json", http.StatusUnsupportedMediaType)
		return v, false
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&v); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return v, false
	}
	return v, true
}

func (b *WebBridge) state(w http.ResponseWriter, r *http.Request) {
	views := []RosterView{}
	for _, s := range b.mgr.List() {
		views = append(views, s.View())
	}
	writeJSON(w, map[string]any{"sessions": views})
}

func (b *WebBridge) newSession(w http.ResponseWriter, r *http.Request) {
	req, ok := readJSON[struct {
		URL      string `json:"url"`
		Name     string `json:"name"`
		Password string `json:"password"`
		Channel  int    `json:"channel"`
		Codec    string `json:"codec"`
		Identity string `json:"identity"` // optional seed file; empty = bridge default
	}](w, r)
	if !ok {
		return
	}
	if req.URL == "" || req.Name == "" {
		http.Error(w, "url and name required", http.StatusBadRequest)
		return
	}
	// A caller may name a seed file to act as a specific identity (the server
	// maps fingerprints to roles); otherwise fall back to the bridge default.
	path := identityPath()
	if req.Identity != "" {
		path = req.Identity
	}
	id, err := LoadOrCreateIdentity(path)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s, err := b.mgr.Add(Options{
		URL: req.URL, Name: req.Name, Password: req.Password,
		Channel: req.Channel, Codec: req.Codec, Identity: id,
		Sink: webSink{b: b, url: req.URL}, Log: b.log,
		VideoSink: func(from uint32, jpeg []byte) {
			b.fm.Lock()
			b.last[req.URL] = frameImage{from: from, data: append([]byte(nil), jpeg...)}
			b.fm.Unlock()
			b.Publish(map[string]any{"type": "video", "url": req.URL, "from": from})
		},
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// One capture loop per session: the browser feeds it through /api/mic.
	b.mm.Lock()
	mic, fresh := b.mics[req.URL]
	if !fresh {
		mic = newMicSource()
		b.mics[req.URL] = mic
	}
	b.mm.Unlock()
	if fresh {
		s.SetSource(mic)
		go func() {
			if err := s.StartCapture(context.Background()); err != nil && !errors.Is(err, context.Canceled) {
				b.log.Warn("capture stopped", "url", req.URL, "err", err)
			}
		}()
	}
	// Forward chat events from this session to every UI subscriber.
	go func() {
		for c := range s.Chat {
			from := c.FromName
			if from == "" {
				from = c.From
			}
			b.Publish(map[string]any{"type": "chat", "url": req.URL, "from": from, "text": c.Text})
		}
	}()
	writeJSON(w, s.View())
}

// sessionRoute dispatches /api/session by method: POST joins, DELETE leaves.
func (b *WebBridge) sessionRoute(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		b.newSession(w, r)
	case http.MethodDelete:
		b.closeSession(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// closeSession (DELETE /api/session?url=) disconnects and forgets a session,
// dropping its capture source and last video frame.
func (b *WebBridge) closeSession(w http.ResponseWriter, r *http.Request) {
	url := r.URL.Query().Get("url")
	if url == "" {
		http.Error(w, "url required", http.StatusBadRequest)
		return
	}
	if b.mgr.Get(url) == nil {
		http.Error(w, "no such session", http.StatusNotFound)
		return
	}
	b.mgr.Remove(url) // closes the session
	b.mm.Lock()
	delete(b.mics, url)
	b.mm.Unlock()
	b.fm.Lock()
	delete(b.last, url)
	b.fm.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (b *WebBridge) speak(w http.ResponseWriter, r *http.Request) {
	req, ok := readJSON[struct {
		URL string `json:"url"`
		On  bool   `json:"on"`
	}](w, r)
	if !ok {
		return
	}
	if s := b.mgr.Get(req.URL); s != nil {
		s.SetPTT(req.On)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (b *WebBridge) mute(w http.ResponseWriter, r *http.Request) {
	req, ok := readJSON[struct {
		URL string `json:"url"`
	}](w, r)
	if !ok {
		return
	}
	if s := b.mgr.Get(req.URL); s != nil {
		s.ToggleMute()
	}
	w.WriteHeader(http.StatusNoContent)
}

// mod forwards one moderation action to the session. The server enforces
// rank and PermKick, so this endpoint stays dumb.
func (b *WebBridge) mod(w http.ResponseWriter, r *http.Request) {
	req, ok := readJSON[struct {
		URL      string `json:"url"`
		Action   string `json:"action"`
		Target   string `json:"target"`
		Reason   string `json:"reason,omitempty"`
		Duration int    `json:"duration,omitempty"`
	}](w, r)
	if !ok {
		return
	}
	s := b.mgr.Get(req.URL)
	if s == nil {
		http.Error(w, "no such session", http.StatusNotFound)
		return
	}
	if err := s.Moderate(req.Action, req.Target, req.Reason, req.Duration); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// roles returns the role table. TUsers is async on the wire, so we ask, then
// wait briefly for the reply to land instead of returning a stale snapshot.
func (b *WebBridge) roles(w http.ResponseWriter, r *http.Request) {
	s := b.mgr.Get(r.URL.Query().Get("url"))
	if s == nil {
		http.Error(w, "no such session", http.StatusNotFound)
		return
	}
	u := s.Users()
	for i := 0; i < 40 && len(u.Roles) == 0; i++ {
		time.Sleep(25 * time.Millisecond)
		u = s.Users()
	}
	if len(u.Roles) == 0 {
		http.Error(w, "server did not answer the role query", http.StatusGatewayTimeout)
		return
	}
	writeJSON(w, u)
}

func (b *WebBridge) grant(w http.ResponseWriter, r *http.Request) {
	req, ok := readJSON[struct {
		URL      string `json:"url"`
		Identity string `json:"identity"`
		Role     string `json:"role"`
	}](w, r)
	if !ok {
		return
	}
	s := b.mgr.Get(req.URL)
	if s == nil {
		http.Error(w, "no such session", http.StatusNotFound)
		return
	}
	if err := s.Grant(req.Identity, req.Role); err != nil {
		code := http.StatusBadGateway
		if strings.Contains(err.Error(), "grant rejected") {
			code = http.StatusForbidden
		}
		http.Error(w, err.Error(), code)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (b *WebBridge) join(w http.ResponseWriter, r *http.Request) {
	req, ok := readJSON[struct {
		URL      string `json:"url"`
		Channel  int    `json:"channel"`
		Password string `json:"password"`
	}](w, r)
	if !ok {
		return
	}
	s := b.mgr.Get(req.URL)
	if s == nil {
		http.Error(w, "no such session", http.StatusNotFound)
		return
	}
	if err := s.Join(req.Channel, req.Password); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// channel applies one channel mutation (create/edit/move/delete). The server
// checks permissions; errors surface through the session event stream.
func (b *WebBridge) channel(w http.ResponseWriter, r *http.Request) {
	req, ok := readJSON[struct {
		URL      string  `json:"url"`
		Action   string  `json:"action"`
		ID       int     `json:"id"`
		Name     *string `json:"name"`
		Order    *int    `json:"order"`
		MaxUsers *int    `json:"maxUsers"`
		Password *string `json:"password"`
	}](w, r)
	if !ok {
		return
	}
	s := b.mgr.Get(req.URL)
	if s == nil {
		http.Error(w, "no such session", http.StatusNotFound)
		return
	}
	err := s.EditChannel(proto.ChannelEditRequest{
		Action: req.Action, ID: req.ID, Name: req.Name, Order: req.Order,
		MaxUsers: req.MaxUsers, Password: req.Password,
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (b *WebBridge) chat(w http.ResponseWriter, r *http.Request) {
	req, ok := readJSON[struct {
		URL  string `json:"url"`
		Text string `json:"text"`
		To   string `json:"to"`
	}](w, r)
	if !ok {
		return
	}
	s := b.mgr.Get(req.URL)
	if s == nil {
		http.Error(w, "no such session", http.StatusNotFound)
		return
	}
	if err := s.send(proto.TChat, proto.ChatRequest{Text: req.Text, To: req.To}); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (b *WebBridge) share(w http.ResponseWriter, r *http.Request) {
	req, ok := readJSON[struct {
		URL string `json:"url"`
		On  bool   `json:"on"`
	}](w, r)
	if !ok {
		return
	}
	s := b.mgr.Get(req.URL)
	if s == nil {
		http.Error(w, "no such session", http.StatusNotFound)
		return
	}
	if err := s.SetShare(req.On); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// mic accepts browser microphone audio and hands it to the session's capture
// loop. Frames are dropped rather than queued when the session falls behind.
func (b *WebBridge) mic(w http.ResponseWriter, r *http.Request) {
	req, ok := readJSON[struct {
		URL string `json:"url"`
		PCM string `json:"pcm"`
	}](w, r)
	if !ok {
		return
	}
	pcm, err := pcmFromBase64(req.PCM)
	if err != nil {
		http.Error(w, "invalid pcm", http.StatusBadRequest)
		return
	}
	b.mm.Lock()
	src := b.mics[req.URL]
	b.mm.Unlock()
	if src == nil {
		http.Error(w, "unknown session", http.StatusNotFound)
		return
	}
	src.Push(pcm)
	w.WriteHeader(http.StatusNoContent)
}

// video is the screen-share channel: POST carries one base64 JPEG frame out
// to the session's channel, GET returns the newest inbound frame. The browser
// polls GET at its own pace so a slow tab never back-pressures the session.
func (b *WebBridge) video(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		url := r.URL.Query().Get("url")
		b.fm.Lock()
		f, ok := b.last[url]
		b.fm.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Frame-From", strconv.FormatUint(uint64(f.from), 10))
		w.Write(f.data)
		return
	}
	req, ok := readJSON[struct {
		URL  string `json:"url"`
		JPEG []byte `json:"jpeg"`
	}](w, r)
	if !ok {
		return
	}
	if len(req.JPEG) == 0 || len(req.JPEG) > proto.MaxVideoFrame {
		http.Error(w, "frame must be 1.."+strconv.Itoa(proto.MaxVideoFrame)+" bytes", http.StatusBadRequest)
		return
	}
	s := b.mgr.Get(req.URL)
	if s == nil {
		http.Error(w, "no such session", http.StatusNotFound)
		return
	}
	if err := s.SendVideoFrame(r.Context(), req.JPEG); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (b *WebBridge) Publish(v any) {
	msg, err := json.Marshal(v)
	if err != nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.subs {
		select {
		case ch <- msg:
		default:
		}
	}
}

func (b *WebBridge) events(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: r.Header.Get("Origin") == ""})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ch := make(chan []byte, 32)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.subs, ch)
		b.mu.Unlock()
	}()

	ctx := r.Context()
	// Push state twice a second so the UI stays live without polling.
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	views := func() []RosterView {
		out := []RosterView{}
		for _, s := range b.mgr.List() {
			out = append(out, s.View())
		}
		return out
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			bts, _ := json.Marshal(map[string]any{"type": "state", "sessions": views()})
			wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := conn.Write(wctx, websocket.MessageText, bts)
			cancel()
			if err != nil {
				return
			}
		case m := <-ch:
			wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := conn.Write(wctx, websocket.MessageText, m)
			cancel()
			if err != nil {
				return
			}
		}
	}
}

// ServeTLS runs the bridge on addr; tlsCfg nil means plain HTTP.
func (b *WebBridge) Serve(addr string, tlsCfg *tls.Config) error {
	srv := &http.Server{Addr: addr, Handler: b.Handler(), TLSConfig: tlsCfg, ReadHeaderTimeout: 10 * time.Second}
	if tlsCfg != nil {
		return srv.ListenAndServeTLS("", "")
	}
	return srv.ListenAndServe()
}

func identityPath() string {
	if p := os.Getenv("TSOPEN_IDENTITY"); p != "" {
		return p
	}
	return "identity.key"
}
