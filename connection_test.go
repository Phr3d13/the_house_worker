package main

import (
	"encoding/json"
	"testing"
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
