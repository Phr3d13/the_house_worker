package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBuildOllamaChatPayloadMatchesHouseAdapterMapping(t *testing.T) {
	thinking := true
	request := inferenceRequest{
		Messages: []map[string]any{
			{
				"role": "tool", "content": "tool result", "name": "house_datetime",
				"tool_call_id": "call-1",
			},
			{
				"role": "user", "content": "inspect this",
				"images": []any{"data:image/png;base64,QUJD"},
			},
			{
				"role": "assistant", "content": "",
				"tool_calls": []any{
					map[string]any{"name": "house_datetime", "arguments": map[string]any{}},
				},
			},
		},
		Tools: []map[string]any{
			{"type": "function", "function": map[string]any{"name": "house_datetime"}},
		},
		Options: map[string]any{
			"temperature":       0.2,
			"top_p":             0.9,
			"max_output_tokens": 128,
			"stop":              []any{"END"},
			"keep_alive":        "5m",
		},
		Thinking:       &thinking,
		ResponseFormat: map[string]any{"type": "json"},
	}
	request.Model.ModelID = "qwen3:4b"

	encoded, err := buildOllamaChatPayload(request)
	if err != nil {
		t.Fatalf("build Ollama payload: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(encoded, &body); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if body["model"] != "qwen3:4b" || body["keep_alive"] != "5m" {
		t.Fatalf("model or top-level keep_alive mismatch: %#v", body)
	}
	options, ok := body["options"].(map[string]any)
	if !ok || options["num_predict"] != float64(128) || options["temperature"] != 0.2 || options["top_p"] != 0.9 {
		t.Fatalf("Ollama options were not mapped correctly: %#v", body["options"])
	}
	if _, exists := options["keep_alive"]; exists {
		t.Fatal("keep_alive must be top-level, not inside Ollama options")
	}

	messages, ok := body["messages"].([]any)
	if !ok || len(messages) != 3 {
		t.Fatalf("unexpected message list: %#v", body["messages"])
	}
	toolMessage := messages[0].(map[string]any)
	if toolMessage["tool_name"] != "house_datetime" || toolMessage["role"] != "tool" {
		t.Fatalf("tool result was not mapped: %#v", toolMessage)
	}
	userMessage := messages[1].(map[string]any)
	images, ok := userMessage["images"].([]any)
	if !ok || len(images) != 1 || images[0] != "QUJD" {
		t.Fatalf("image data URL was not converted to base64: %#v", userMessage)
	}
	assistantMessage := messages[2].(map[string]any)
	toolCalls, ok := assistantMessage["tool_calls"].([]any)
	if !ok || len(toolCalls) != 1 {
		t.Fatalf("assistant tool calls were not mapped: %#v", assistantMessage)
	}
	if _, ok := toolCalls[0].(map[string]any)["function"]; !ok {
		t.Fatalf("tool call function wrapper is missing: %#v", toolCalls[0])
	}
	if body["think"] != true || body["format"] == nil || body["tools"] == nil {
		t.Fatalf("thinking, response format, or tool definitions missing: %#v", body)
	}
}

func TestWaitReadyAcceptsHealthyRuntimeWithoutVersionMetadata(t *testing.T) {
	for _, testCase := range []struct {
		name          string
		response      string
		wantVersion   string
	}{
		{name: "empty version", response: `{"version":""}`},
		{name: "version present", response: `{"version":"0.6.0-house"}`, wantVersion: "0.6.0-house"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/version" {
					http.NotFound(w, r)
					return
				}
				requests.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(testCase.response))
			}))
			defer server.Close()

			runtimeEngine := &houseRuntime{
				baseURL: server.URL,
				done:    make(chan struct{}),
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()

			if err := runtimeEngine.waitReady(ctx); err != nil {
				t.Fatalf("healthy runtime was rejected: %v", err)
			}
			if runtimeEngine.version != testCase.wantVersion {
				t.Fatalf("runtime version = %q, want %q", runtimeEngine.version, testCase.wantVersion)
			}
			if got := requests.Load(); got != 1 {
				t.Fatalf("readiness requests = %d, want 1", got)
			}
		})
	}
}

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

func validRuntimeManifestForTest() runtimeManifest {
	return runtimeManifest{
		Success:         true,
		ProtocolVersion: 2,
		RuntimeID:       "house-ollama-linux-amd64-test-a1b2c3d4",
		Engine:          "house-ollama",
		Backend:         "cpu",
		Platform:        runtime.GOOS,
		Architecture:    runtime.GOARCH,
		Entrypoint:      "ollama",
		Files: []runtimeFile{{
			Path:       "ollama",
			SizeBytes:  1,
			SHA256:     strings.Repeat("a", 64),
			Executable: true,
		}},
	}
}

func TestEnsureRuntimeFileRestoresExecutablePermission(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix executable permissions are not used on Windows")
	}

	content := []byte("test llama-server helper")
	digest := sha256.Sum256(content)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet ||
			r.URL.Path != "/api/v1/model-space/nodes/worker-node/runtime/file" ||
			r.URL.Query().Get("path") != "build/lib/ollama/llama-server" {
			t.Errorf("unexpected runtime file request: %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer worker-token" {
			t.Errorf("runtime file request omitted node authorization")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write(content)
	}))
	defer server.Close()

	api := &apiClient{
		base:   server.URL,
		token:  "worker-token",
		nodeID: "worker-node",
	}
	root := t.TempDir()
	file := runtimeFile{
		Path:       "build/lib/ollama/llama-server",
		SizeBytes:  int64(len(content)),
		SHA256:     hex.EncodeToString(digest[:]),
		Executable: true,
	}
	if err := ensureRuntimeFile(context.Background(), api, root, file); err != nil {
		t.Fatalf("install executable runtime helper: %v", err)
	}

	installed := filepath.Join(root, filepath.FromSlash(file.Path))
	info, err := os.Stat(installed)
	if err != nil {
		t.Fatalf("stat installed runtime helper: %v", err)
	}
	if info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("installed runtime helper permissions = %o, want an executable bit", info.Mode().Perm())
	}
}

func TestValidateRuntimeManifestAcceptsHouseV2Manifest(t *testing.T) {
	manifest := validRuntimeManifestForTest()
	if err := validateRuntimeManifest(manifest, runtime.GOOS, runtime.GOARCH); err != nil {
		t.Fatalf("valid runtime manifest rejected: %v", err)
	}
}

func TestValidateRuntimeManifestAcceptsWindowsEntrypointWithoutUnixExecutableFlag(t *testing.T) {
	manifest := validRuntimeManifestForTest()
	manifest.Platform = "windows"
	manifest.Architecture = "amd64"
	manifest.Entrypoint = "ollama.exe"
	manifest.Files[0].Path = "ollama.exe"
	manifest.Files[0].Executable = false

	if err := validateRuntimeManifest(manifest, "windows", "amd64"); err != nil {
		t.Fatalf("valid Windows runtime manifest rejected: %v", err)
	}
}

func TestValidateRuntimeManifestRejectsUnsafeOrIncompatibleData(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*runtimeManifest)
	}{
		{
			name: "unsupported protocol",
			mutate: func(manifest *runtimeManifest) {
				manifest.ProtocolVersion = 1
			},
		},
		{
			name: "failed manifest",
			mutate: func(manifest *runtimeManifest) {
				manifest.Success = false
			},
		},
		{
			name: "wrong platform",
			mutate: func(manifest *runtimeManifest) {
				manifest.Platform = "another-os"
			},
		},
		{
			name: "wrong architecture",
			mutate: func(manifest *runtimeManifest) {
				manifest.Architecture = "another-arch"
			},
		},
		{
			name: "unsupported backend",
			mutate: func(manifest *runtimeManifest) {
				manifest.Backend = "unknown-accelerator"
			},
		},
		{
			name: "unsafe runtime ID",
			mutate: func(manifest *runtimeManifest) {
				manifest.RuntimeID = "../outside"
			},
		},
		{
			name: "unsafe file path",
			mutate: func(manifest *runtimeManifest) {
				manifest.Files[0].Path = "../outside"
			},
		},
		{
			name: "malformed digest",
			mutate: func(manifest *runtimeManifest) {
				manifest.Files[0].SHA256 = "not-a-digest"
			},
		},
		{
			name: "duplicate file",
			mutate: func(manifest *runtimeManifest) {
				manifest.Files = append(manifest.Files, manifest.Files[0])
			},
		},
		{
			name: "entrypoint is not executable",
			mutate: func(manifest *runtimeManifest) {
				manifest.Files[0].Executable = false
			},
		},
		{
			name: "oversized file",
			mutate: func(manifest *runtimeManifest) {
				manifest.Files[0].SizeBytes = 8*1024*1024*1024 + 1
			},
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			manifest := validRuntimeManifestForTest()
			testCase.mutate(&manifest)
			if err := validateRuntimeManifest(manifest, runtime.GOOS, runtime.GOARCH); err == nil {
				t.Fatal("invalid runtime manifest was accepted")
			}
		})
	}
}
