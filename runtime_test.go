package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestInspectModelCapabilitiesUsesAndCachesHouseRuntimeMetadata(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/show" {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		var body struct {
			Model   string `json:"model"`
			Verbose bool   `json:"verbose"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		if body.Model != "vision-model:latest" || body.Verbose {
			t.Fatalf("unexpected request body: %#v", body)
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"capabilities":["completion","tools","vision","unknown","vision"]}`))
	}))
	defer server.Close()

	runtime := &houseRuntime{baseURL: server.URL}
	client := &http.Client{Timeout: time.Second}
	first, firstError := runtime.inspectModelCapabilities(context.Background(), client, "vision-model:latest")
	if firstError != "" {
		t.Fatalf("first inspection returned error: %s", firstError)
	}
	if len(first) != 3 || first[0] != "completion" || first[1] != "tools" || first[2] != "vision" {
		t.Fatalf("unexpected normalized capabilities: %#v", first)
	}

	// Returned slices are copies, so a caller cannot corrupt the cache.
	first[0] = "corrupted"
	second, secondError := runtime.inspectModelCapabilities(context.Background(), client, "vision-model:latest")
	if secondError != "" {
		t.Fatalf("cached inspection returned error: %s", secondError)
	}
	if len(second) != 3 || second[0] != "completion" {
		t.Fatalf("cached capabilities were modified: %#v", second)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("metadata endpoint calls = %d, want 1", got)
	}
}
