package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHouseWorkerCommandDecodesInferenceJobEnvelope(t *testing.T) {
	payload := []byte(`{
		"type": "job",
		"request": {
			"request_id": "request-123",
			"turn_id": "turn-456",
			"resident_id": "resident-789",
			"model": {
				"provider_id": "model-space",
				"model_id": "qwen3:4b"
			},
			"messages": [{"role": "user", "content": "hello"}],
			"tools": [],
			"options": {"max_output_tokens": 128},
			"deadline_at": "2026-12-16T10:00:00Z"
		}
	}`)

	var command houseWorkerCommand
	if err := json.Unmarshal(payload, &command); err != nil {
		t.Fatalf("decode worker command: %v", err)
	}
	if command.Type != "job" {
		t.Fatalf("command type = %q, want job", command.Type)
	}
	if command.Request == nil {
		t.Fatal("job request was not decoded")
	}
	if command.Request.RequestID != "request-123" {
		t.Fatalf("request ID = %q, want request-123", command.Request.RequestID)
	}
	if command.Request.TurnID != "turn-456" || command.Request.ResidentID != "resident-789" {
		t.Fatalf("turn/resident IDs were not decoded: %#v", command.Request)
	}
	if command.Request.Model.ProviderID != "model-space" || command.Request.Model.ModelID != "qwen3:4b" {
		t.Fatalf("model was not decoded: %#v", command.Request.Model)
	}
	if len(command.Request.Messages) != 1 || command.Request.Messages[0]["content"] != "hello" {
		t.Fatalf("messages were not decoded: %#v", command.Request.Messages)
	}
}

func TestRunWorkerConnectionPerformsV2Handshake(t *testing.T) {
	const nodeID = "worker-node"
	const nodeToken = "01234567890123456789012345678901"
	helloMessages := make(chan struct {
		Type            string         `json:"type"`
		ProtocolVersion int            `json:"protocol_version"`
		WorkerVersion   string         `json:"worker_version"`
		Availability    string         `json:"availability"`
		ActiveJobs      int            `json:"active_jobs"`
		Capabilities    map[string]any `json:"capabilities"`
	}, 1)
	handlerErrors := make(chan error, 1)

	house := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost ||
			r.URL.Path != "/api/v1/model-space/nodes/"+nodeID+"/connect" ||
			r.Header.Get("Authorization") != "Bearer "+nodeToken {
			handlerErrors <- fmt.Errorf("unexpected worker request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
			handlerErrors <- fmt.Errorf("enable full-duplex House test response: %w", err)
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			handlerErrors <- errors.New("test House server does not support streaming")
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()

		encoder := json.NewEncoder(w)
		if err := encoder.Encode(map[string]any{
			"type": "connected", "protocol_version": 2, "node_id": nodeID,
		}); err != nil {
			handlerErrors <- err
			return
		}
		flusher.Flush()

		scanner := bufio.NewScanner(r.Body)
		if !scanner.Scan() {
			if err := scanner.Err(); err != nil {
				handlerErrors <- err
			} else {
				handlerErrors <- errors.New("worker closed request before sending hello")
			}
			return
		}
		var hello struct {
			Type            string         `json:"type"`
			ProtocolVersion int            `json:"protocol_version"`
			WorkerVersion   string         `json:"worker_version"`
			Availability    string         `json:"availability"`
			ActiveJobs      int            `json:"active_jobs"`
			Capabilities    map[string]any `json:"capabilities"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &hello); err != nil {
			handlerErrors <- err
			return
		}
		helloMessages <- hello
		if err := encoder.Encode(map[string]any{
			"type": "hello_ack", "protocol_version": 2, "node_id": nodeID,
			"heartbeat_interval_seconds": 30,
		}); err != nil {
			handlerErrors <- err
			return
		}
		flusher.Flush()
	}))
	defer house.Close()

	api := newAPIClient(house.URL, "")
	cfg := config{
		NodeID: nodeID, NodeToken: nodeToken, HeartbeatSeconds: 30,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	connected := make(chan struct{}, 1)
	err := runWorkerConnectionWithCapabilities(ctx, api, cfg, nil, func(*houseRuntime) capabilities {
		return capabilities{}
	}, func() {
		connected <- struct{}{}
	})
	if err == nil || !strings.Contains(err.Error(), "House closed the worker connection") {
		t.Fatalf("runWorkerConnection error = %v, want House stream closure", err)
	}

	select {
	case <-connected:
		// The reconnect loop uses this handshake boundary to measure whether
		// a recovered connection survived at least one heartbeat interval.
	default:
		t.Fatal("worker did not report its completed handshake")
	}

	select {
	case handlerErr := <-handlerErrors:
		t.Fatalf("House test handler failed: %v", handlerErr)
	case hello := <-helloMessages:
		if hello.Type != "hello" || hello.ProtocolVersion != 2 {
			t.Fatalf("worker hello type/version = %q/%d", hello.Type, hello.ProtocolVersion)
		}
		if hello.WorkerVersion != version || hello.Availability != "available" || hello.ActiveJobs != 0 {
			t.Fatalf("unexpected worker hello: %#v", hello)
		}
		if hello.Capabilities == nil {
			t.Fatal("worker hello omitted capabilities")
		}
	default:
		t.Fatal("House did not receive the worker hello message")
	}
}

func TestWorkerReconnectBackoffResetsOnlyAfterStableConnection(t *testing.T) {
	connectedAt := time.Date(2026, time.December, 16, 10, 0, 0, 0, time.UTC)
	heartbeat := 30 * time.Second

	if shouldResetWorkerReconnectBackoff(time.Time{}, connectedAt.Add(time.Hour), heartbeat) {
		t.Fatal("backoff reset without an established connection")
	}
	if shouldResetWorkerReconnectBackoff(connectedAt, connectedAt.Add(heartbeat-time.Millisecond), heartbeat) {
		t.Fatal("backoff reset before one heartbeat interval")
	}
	if !shouldResetWorkerReconnectBackoff(connectedAt, connectedAt.Add(heartbeat), heartbeat) {
		t.Fatal("backoff did not reset after one heartbeat interval")
	}
	if shouldResetWorkerReconnectBackoff(connectedAt, connectedAt.Add(time.Hour), 0) {
		t.Fatal("backoff reset with a disabled heartbeat interval")
	}
}

func TestHouseWorkerCommandDecodesV2HandshakeAcknowledgements(t *testing.T) {
	payloads := []string{
		`{"type":"connected","protocol_version":2,"node_id":"worker-node"}`,
		`{"type":"hello_ack","protocol_version":2,"node_id":"worker-node","heartbeat_interval_seconds":30}`,
	}
	for _, payload := range payloads {
		var command houseWorkerCommand
		if err := json.Unmarshal([]byte(payload), &command); err != nil {
			t.Fatalf("decode handshake command: %v", err)
		}
		if command.ProtocolVersion != 2 || command.NodeID != "worker-node" {
			t.Fatalf("handshake fields were not decoded: %#v", command)
		}
	}
}
