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

func main() {
	var (
		url     = flag.String("url", "ws://localhost:9987/ws", "server WebSocket URL")
		name    = flag.String("name", "guest", "display name")
		pass    = flag.String("password", "", "server password")
		channel = flag.Int("channel", 0, "channel id (0 = first)")
		chPass  = flag.String("channel-password", "", "channel password")
		codec   = flag.String("codec", "adpcm", "adpcm | pcm16 | opus")
		inWAV   = flag.String("in", "", "WAV to transmit (mono 48 kHz)")
		outWAV  = flag.String("out", "", "WAV to write received audio to")
		outDir  = flag.String("out-dir", "", "directory for per-speaker WAV recordings")
		secs    = flag.Float64("seconds", 5, "how long to run")
		uiAddr  = flag.String("ui", "", "serve the UI backend on this address instead")
		uiCert  = flag.String("ui-cert", "", "TLS certificate for the UI backend")
		uiKey   = flag.String("ui-key", "", "TLS key for the UI backend")
		ident   = flag.String("identity", "identity.key", "identity key file")
		media   = flag.String("media", "", "local UDP bind for media, e.g. :0")
		verbose = flag.Bool("v", false, "debug logging")
		showVer = flag.Bool("version", false, "print version and exit")
	)
	flag.Parse()
	if *showVer {
		fmt.Println("tsopen-client", version)
		return
	}

	lvl := slog.LevelInfo
	if *verbose {
		lvl = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	id, err := client.LoadOrCreateIdentity(*ident)
	if err != nil {
		log.Error("identity", "err", err)
		os.Exit(1)
	}

	if *uiAddr != "" {
		// The UI backend loads its own identities; point it at the same file
		// the flag named so sessions act as -identity instead of identity.key.
		os.Setenv("TSOPEN_IDENTITY", *ident)
		mgr := client.NewManager(ctx, log)
		defer mgr.Close()
		bridge := client.NewWebBridge(mgr, log)
		var tlsCfg *tls.Config
		if *uiCert != "" && *uiKey != "" {
			cert, err := tls.LoadX509KeyPair(*uiCert, *uiKey)
			if err != nil {
				log.Error("ui tls", "err", err)
				os.Exit(1)
			}
			tlsCfg = &tls.Config{
				Certificates: []tls.Certificate{cert},
				MinVersion:   tls.VersionTLS12,
			}
		}
		log.Info("ui backend", "addr", *uiAddr, "api", "/api/state", "events", "/api/events")
		if err := bridge.Serve(*uiAddr, tlsCfg); err != nil && ctx.Err() == nil {
			log.Error("ui", "err", err)
			os.Exit(1)
		}
		return
	}

	sink := &client.WAVSink{}
	if *outDir != "" {
		sink.SplitPerPeer()
	}
	opts := client.Options{
		URL: *url, Name: *name, Password: *pass, Channel: *channel, ChPass: *chPass,
		Codec: *codec, Identity: id, Sink: sink, MediaAddr: *media, Log: log,
	}
	if *inWAV != "" {
		src, err := client.OpenWAV(*inWAV)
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

	if *outDir != "" {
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
	case <-time.After(time.Duration(*secs * float64(time.Second))):
	}
	recv, lost := s.Stats()
	log.Info("stats", "frames", recv, "lost", lost)
	if *outWAV != "" {
		if err := sink.Write(*outWAV); err != nil {
			log.Error("output", "err", err)
		}
	}
	if *outDir != "" {
		files, err := sink.WriteDir(*outDir)
		if err != nil {
			log.Error("output-dir", "err", err)
		}
		log.Info("recorded", "files", files)
	}
}
