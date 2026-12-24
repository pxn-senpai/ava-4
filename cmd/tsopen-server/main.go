// Command tsopen-server runs a self-hosted voice server.
//
//	tsopen-server -config config.toml
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"tsopen/internal/server"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// flags holds the command-line options.
type flags struct {
	config      string
	verbose     bool
	showVersion bool
}

// parseFlags parses args (without the program name) into flags.
func parseFlags(args []string) (flags, error) {
	var f flags
	fs := flag.NewFlagSet("tsopen-server", flag.ContinueOnError)
	fs.StringVar(&f.config, "config", "config.toml", "path to config file")
	fs.BoolVar(&f.verbose, "v", false, "debug logging")
	fs.BoolVar(&f.showVersion, "version", false, "print version and exit")
	err := fs.Parse(args)
	return f, err
}

func main() {
	f, err := parseFlags(os.Args[1:])
	if err != nil {
		os.Exit(2)
	}
	if f.showVersion {
		fmt.Println("tsopen-server", version)
		return
	}

	lvl := slog.LevelInfo
	if f.verbose {
		lvl = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))

	cfg, err := server.LoadConfig(f.config)
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := server.New(cfg, log).Run(ctx); err != nil {
		log.Error("run", "err", err)
		os.Exit(1)
	}
}
