package main

import (
	"os"
	"path/filepath"
	"runtime"
	"runtime"
	"testing"
	"time"
)

func TestValidateHouseURL(t *testing.T) {
	cases := []struct {
		input string
		wantErr bool
	}{
		{"https://house.example.com:8000", false},
		{"https://house.example.com/base/", false},
		{"http://localhost:8000", false},
		{"http://127.0.0.1:8000", false},
		{"http://[::1]:8000", false},
		{"http://192.168.1.20:8000", true},
		{"https://user:secret@house.example.com", true},
		{"https://house.example.com/?token=x", true},
		{"https://house.example.com/#fragment", true},
		{"ftp://house.example.com", true},
		{"not a url", true},
	}
	for _, tc := range cases {
		_, err := validateHouseURL(tc.input)
		if (err != nil) != tc.wantErr {
			t.Errorf("validateHouseURL(%q) error = %v, wantErr %v", tc.input, err, tc.wantErr)
		}
	}
}

func TestValidBearer(t *testing.T) {
	for _, token := range []string{
		"01234567890123456789012345678901",
		"AbC-_0123456789.abcdefghijklmnopqrstuvwxyz",
	} {
		if !validBearer(token) {
			t.Errorf("validBearer(%q) = false", token)
		}
	}
	for _, token := range []string{"", "short", "has space 123456789012345678", "newline\n012345678901234567890"} {
		if validBearer(token) {
			t.Errorf("validBearer(%q) = true", token)
		}
	}
}

func TestNormalizeInterval(t *testing.T) {
	for input, want := range map[int]int{-1:30, 0:30, 1:30, 9:30, 10:10, 30:30, 300:300, 301:300, 900:300} {
		if got := normalizeInterval(input); got != want {
			t.Errorf("normalizeInterval(%d) = %d, want %d", input, got, want)
		}
	}
}

func TestConfigRoundTripAndPermissions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "house-worker", "config.json")
	want := config{
		Version: 1,
		HouseURL: "https://house.example.com",
		NodeID: "node-123",
		NodeToken: "01234567890123456789012345678901",
		NodeName: "office-gpu",
		PairedAt: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC),
		HeartbeatSeconds: 30,
	}
	if err := saveConfig(path, want); err != nil {
		t.Fatal(err)
	}
	got, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.NodeID != want.NodeID || got.NodeToken != want.NodeToken || got.HouseURL != want.HouseURL || got.NodeName != want.NodeName {
		t.Fatalf("config round trip mismatch: got %#v want %#v", got, want)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil { t.Fatal(err) }
		if info.Mode().Perm() != 0600 {
			t.Errorf("config permissions = %o, want 600", info.Mode().Perm())
		}
	}
}
