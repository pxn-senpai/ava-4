package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseFlagsDefaults(t *testing.T) {
	o, err := parseFlags(nil)
	if err != nil {
		t.Fatal(err)
	}
	if o.url != "ws://localhost:9987/ws" || o.name != "guest" || o.codec != "adpcm" {
		t.Fatalf("unexpected defaults: %+v", o)
	}
	if o.secs != 5 || o.uiAddr != "" || o.ident != "identity.key" || o.verbose || o.showVer {
		t.Fatalf("unexpected defaults: %+v", o)
	}
}

func TestParseFlagsValues(t *testing.T) {
	o, err := parseFlags([]string{
		"-url", "wss://voice.example/ws", "-name", "bob", "-channel", "3",
		"-ui", ":9000", "-seconds", "2.5", "-codec", "pcm16",
		"-in", "a.wav", "-out-dir", "rec", "-v",
	})
	if err != nil {
		t.Fatal(err)
	}
	if o.url != "wss://voice.example/ws" || o.name != "bob" || o.channel != 3 {
		t.Fatalf("unexpected values: %+v", o)
	}
	if o.uiAddr != ":9000" || o.secs != 2.5 || o.codec != "pcm16" {
		t.Fatalf("unexpected values: %+v", o)
	}
	if o.inWAV != "a.wav" || o.outDir != "rec" || !o.verbose {
		t.Fatalf("unexpected values: %+v", o)
	}
}

func TestParseFlagsRejectsUnknown(t *testing.T) {
	if _, err := parseFlags([]string{"-nope"}); err == nil {
		t.Fatal("want error for unknown flag")
	}
}

func TestUITLSWithoutPair(t *testing.T) {
	for _, pair := range [][2]string{{"", ""}, {"cert.pem", ""}, {"", "key.pem"}} {
		cfg, err := uiTLS(pair[0], pair[1])
		if err != nil || cfg != nil {
			t.Fatalf("uiTLS(%q, %q) = %v, %v; want nil, nil", pair[0], pair[1], cfg, err)
		}
	}
}

func TestUITLSRejectsMissingFiles(t *testing.T) {
	if _, err := uiTLS("missing-cert.pem", "missing-key.pem"); err == nil {
		t.Fatal("want error for missing certificate files")
	}
}

// writeCertPair writes a throwaway self-signed certificate and key.
func writeCertPair(t *testing.T) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "tsopen-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile = filepath.Join(dir, "cert.pem")
	keyFile = filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile
}

func TestUITLSLoadsPair(t *testing.T) {
	certFile, keyFile := writeCertPair(t)
	cfg, err := uiTLS(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfg == nil || len(cfg.Certificates) != 1 {
		t.Fatalf("want a config with one certificate, got %+v", cfg)
	}
	if cfg.MinVersion != tls.VersionTLS12 {
		t.Fatalf("MinVersion = %x, want TLS 1.2", cfg.MinVersion)
	}
}
