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
			"temperature": 0.2,
			"top_p": 0.9,
			"max_output_tokens": 128,
			"stop": []any{"END"},
			"keep_alive": "5m",
		},
		Thinking: &thinking,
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
