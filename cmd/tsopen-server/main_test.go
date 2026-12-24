package main

import "testing"

func TestParseFlagsDefaults(t *testing.T) {
	f, err := parseFlags(nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.config != "config.toml" || f.verbose || f.showVersion {
		t.Fatalf("unexpected defaults: %+v", f)
	}
}

func TestParseFlagsValues(t *testing.T) {
	f, err := parseFlags([]string{"-config", "/etc/tsopen.toml", "-v", "-version"})
	if err != nil {
		t.Fatal(err)
	}
	if f.config != "/etc/tsopen.toml" || !f.verbose || !f.showVersion {
		t.Fatalf("unexpected values: %+v", f)
	}
}

func TestParseFlagsRejectsUnknown(t *testing.T) {
	if _, err := parseFlags([]string{"-nope"}); err == nil {
		t.Fatal("want error for unknown flag")
	}
}
