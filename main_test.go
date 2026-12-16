package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

func TestModelSpaceHTTPContract(t *testing.T) {
	t.Run("enrollment uses top-level credential fields", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				t.Errorf("method = %s, want POST", r.Method)
			}
			if r.URL.Path != "/api/v1/model-space/enroll" {
				t.Errorf("path = %s, want /api/v1/model-space/enroll", r.URL.Path)
			}
			if got := r.Header.Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", got)
			}
			var request enrollmentRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode enrollment request: %v", err)
			} else {
				if request.EnrollmentKey != "one-time-enrollment-key" {
					t.Errorf("enrollment key = %q", request.EnrollmentKey)
				}
				if request.Node.Name != "test-worker" || request.Node.Platform != "linux" {
					t.Errorf("unexpected worker identity: %#v", request.Node)
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(enrollmentResponse{
				NodeID: "node-123",
				NodeToken: "01234567890123456789012345678901",
				HeartbeatSeconds: 30,
			})
		}))
		defer server.Close()

		api := newAPIClient(server.URL, "")
		var response enrollmentResponse
		err := api.do(context.Background(), http.MethodPost, "/api/v1/model-space/enroll", enrollmentRequest{
			EnrollmentKey: "one-time-enrollment-key",
			Node: enrollmentNodeForTest(),
		}, &response)
		if err != nil {
			t.Fatalf("enrollment request failed: %v", err)
		}
		if response.NodeID != "node-123" || response.NodeToken != "01234567890123456789012345678901" || response.HeartbeatSeconds != 30 {
			t.Fatalf("unexpected top-level enrollment response: %#v", response)
		}
	})

	t.Run("heartbeat sends node bearer token and decodes top-level status", func(t *testing.T) {
		const token = "abcdefghijklmnopqrstuvwxyz0123456789"
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				t.Errorf("method = %s, want POST", r.Method)
			}
			if r.URL.Path != "/api/v1/model-space/nodes/node-123/heartbeat" {
				t.Errorf("path = %s", r.URL.Path)
			}
			if got := r.Header.Get("Authorization"); got != "Bearer "+token {
				t.Errorf("Authorization = %q", got)
			}
			var request heartbeatRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode heartbeat request: %v", err)
			} else if request.WorkerVersion == "" || request.Availability != "available" {
				t.Errorf("unexpected heartbeat request: %#v", request)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(heartbeatResponse{
				Enabled: boolPointerForTest(true),
				HeartbeatSeconds: 30,
			})
		}))
		defer server.Close()

		api := newAPIClient(server.URL, token)
		var response heartbeatResponse
		err := api.do(context.Background(), http.MethodPost, "/api/v1/model-space/nodes/node-123/heartbeat", heartbeatRequest{
			WorkerVersion: version,
			ObservedAt: time.Now().UTC(),
			Availability: "available",
			ActiveJobs: 0,
			Capabilities: capabilitiesForTest(),
		}, &response)
		if err != nil {
			t.Fatalf("heartbeat request failed: %v", err)
		}
		if response.Enabled == nil || !*response.Enabled || response.HeartbeatSeconds != 30 {
			t.Fatalf("unexpected top-level heartbeat response: %#v", response)
		}
	})
}

func enrollmentNodeForTest() enrollmentNode {
	var caps capabilities
	caps.CPU.LogicalProcessors = 4
	caps.Memory = memoryInfo{Status: "unknown"}
	caps.GPU = gpuInfo{Status: "unknown", Source: "nvidia-smi", Devices: []gpuDevice{}}
	caps.Runtimes.Ollama = ollamaInfo{Status: "unavailable", Endpoint: ollamaURL, InstalledModels: []ollamaModel{}, LoadedModels: []ollamaLoadedModel{}}
	return enrollmentNode{
		Name: "test-worker",
		WorkerVersion: version,
		Platform: "linux",
		Architecture: "amd64",
		Availability: "available",
		Capabilities: caps,
	}
}

func capabilitiesForTest() capabilities {
	return enrollmentNodeForTest().Capabilities
}

func boolPointerForTest(value bool) *bool {
	return &value
}

