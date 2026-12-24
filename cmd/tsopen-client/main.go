// Command tsopen-client is the desktop client: it can run a headless
// voice loop (WAV in/out) or serve the custom UI backend.
//
//	# headless: send a WAV to a server, save what comes back
//	tsopen-client -url ws://localhost:9987/ws -name alice \
//	    -channel 2 -in hello.wav -out heard.wav -seconds 10
//
//	# UI backend (open ui/index.html against it)
//	tsopen-client -ui :8090
package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"tsopen/internal/client"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// options holds the command-line flags.
type options struct {
	url, name, pass       string
	channel               int
	chPass, codec         string
	inWAV, outWAV, outDir string
	secs                  float64
	uiAddr, uiCert, uiKey string
	ident, media          string
	verbose, showVer      bool
}

// parseFlags parses args (without the program name) into options.
func parseFlags(args []string) (options, error) {
	var o options
	fs := flag.NewFlagSet("tsopen-client", flag.ContinueOnError)
	fs.StringVar(&o.url, "url", "ws://localhost:9987/ws", "server WebSocket URL")
	fs.StringVar(&o.name, "name", "guest", "display name")
	fs.StringVar(&o.pass, "password", "", "server password")
	fs.IntVar(&o.channel, "channel", 0, "channel id (0 = first)")
	fs.StringVar(&o.chPass, "channel-password", "", "channel password")
	fs.StringVar(&o.codec, "codec", "adpcm", "adpcm | pcm16 | opus")
	fs.StringVar(&o.inWAV, "in", "", "WAV to transmit (mono 48 kHz)")
	fs.StringVar(&o.outWAV, "out", "", "WAV to write received audio to")
	fs.StringVar(&o.outDir, "out-dir", "", "directory for per-speaker WAV recordings")
	fs.Float64Var(&o.secs, "seconds", 5, "how long to run")
	fs.StringVar(&o.uiAddr, "ui", "", "serve the UI backend on this address instead")
	fs.StringVar(&o.uiCert, "ui-cert", "", "TLS certificate for the UI backend")
	fs.StringVar(&o.uiKey, "ui-key", "", "TLS key for the UI backend")
	fs.StringVar(&o.ident, "identity", "identity.key", "identity key file")
	fs.StringVar(&o.media, "media", "", "local UDP bind for media, e.g. :0")
	fs.BoolVar(&o.verbose, "v", false, "debug logging")
	fs.BoolVar(&o.showVer, "version", false, "print version and exit")
	return o, fs.Parse(args)
}

// uiTLS loads the UI backend certificate. It returns nil when no certificate
// pair was given; a cert without a key (or vice versa) is also ignored.
func uiTLS(certFile, keyFile string) (*tls.Config, error) {
	if certFile == "" || keyFile == "" {
		return nil, nil
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}, nil
}

func main() {
	o, err := parseFlags(os.Args[1:])
	if err != nil {
		os.Exit(2)
	}
	if o.showVer {
		fmt.Println("tsopen-client", version)
		return
	}

	lvl := slog.LevelInfo
	if o.verbose {
		lvl = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	id, err := client.LoadOrCreateIdentity(o.ident)
	if err != nil {
		log.Error("identity", "err", err)
		os.Exit(1)
	}

	if o.uiAddr != "" {
		// The UI backend loads its own identities; point it at the same file
		// the flag named so sessions act as -identity instead of identity.key.
		os.Setenv("TSOPEN_IDENTITY", o.ident)
		mgr := client.NewManager(ctx, log)
		defer mgr.Close()
		bridge := client.NewWebBridge(mgr, log)
		tlsCfg, err := uiTLS(o.uiCert, o.uiKey)
		if err != nil {
			log.Error("ui tls", "err", err)
			os.Exit(1)
		}
		log.Info("ui backend", "addr", o.uiAddr, "api", "/api/state", "events", "/api/events")
		if err := bridge.Serve(o.uiAddr, tlsCfg); err != nil && ctx.Err() == nil {
			log.Error("ui", "err", err)
			os.Exit(1)
		}
		return
	}

	sink := &client.WAVSink{}
	if o.outDir != "" {
		sink.SplitPerPeer()
	}
	opts := client.Options{
		URL: o.url, Name: o.name, Password: o.pass, Channel: o.channel, ChPass: o.chPass,
		Codec: o.codec, Identity: id, Sink: sink, MediaAddr: o.media, Log: log,
	}
	if o.inWAV != "" {
		src, err := client.OpenWAV(o.inWAV)
		if err != nil {
			log.Error("input", "err", err)
			os.Exit(1)
		}
		opts.Source = src
	}
	s := client.New(opts)
	defer s.Close()

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case ev := <-s.Events:
				log.Info(ev)
			case c := <-s.Chat:
				log.Info("chat", "from", c.FromName, "text", c.Text)
			}
		}
	}()

	connCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		if err := s.Connect(connCtx); err != nil && connCtx.Err() == nil {
			log.Error("session", "err", err)
		}
	}()
	go func() {
		if err := s.StartCapture(connCtx); err != nil && connCtx.Err() == nil {
			log.Error("capture", "err", err)
		}
	}()

	if o.outDir != "" {
		go func() {
			t := time.NewTicker(2 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-connCtx.Done():
					return
				case <-t.C:
					_, members, _, _ := s.Snapshot()
					for _, m := range members {
						if m.MediaID != 0 && m.Name != "" {
							sink.Name(m.MediaID, m.Name)
						}
					}
				}
			}
		}()
	}

	select {
	case <-ctx.Done():
	case <-time.After(time.Duration(o.secs * float64(time.Second))):
	}
	recv, lost := s.Stats()
	log.Info("stats", "frames", recv, "lost", lost)
	if o.outWAV != "" {
		if err := sink.Write(o.outWAV); err != nil {
			log.Error("output", "err", err)
		}
	}
	if o.outDir != "" {
		files, err := sink.WriteDir(o.outDir)
		if err != nil {
			log.Error("output-dir", "err", err)
		}
		log.Info("recorded", "files", files)
	}
}
