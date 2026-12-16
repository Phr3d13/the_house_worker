package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"
)

type houseWorkerCommand struct {
	Type                     string            `json:"type"`
	RequestID                string            `json:"request_id"`
	ProtocolVersion          int               `json:"protocol_version"`
	NodeID                   string            `json:"node_id"`
	HeartbeatIntervalSeconds int               `json:"heartbeat_interval_seconds"`
	Request                  *inferenceRequest `json:"request"`
}

type workerActiveJob struct {
	request         inferenceRequest
	cancel          context.CancelFunc
	cancelRequested bool
	mu              sync.Mutex
}

func workerConnectionLoop(ctx context.Context, api *apiClient, cfg config, runtimeEngine *houseRuntime) error {
	const initialBackoff = 5 * time.Second
	backoff := initialBackoff
	heartbeatInterval := time.Duration(normalizeInterval(cfg.HeartbeatSeconds)) * time.Second
	for {
		connectedAt := time.Time{}
		err := runWorkerConnection(ctx, api, cfg, runtimeEngine, func() {
			connectedAt = time.Now()
		})
		if ctx.Err() != nil {
			return nil
		}
		// A connection that survives at least one heartbeat interval was
		// genuinely established. Start the next recovery cycle at the initial
		// delay instead of carrying forward stale backoff from an old outage.
		if shouldResetWorkerReconnectBackoff(connectedAt, time.Now(), heartbeatInterval) {
			backoff = initialBackoff
		}

		var statusErr *httpStatusError
		if errors.As(err, &statusErr) &&
			(statusErr.StatusCode == http.StatusUnauthorized ||
				statusErr.StatusCode == http.StatusForbidden ||
				statusErr.StatusCode == http.StatusNotFound) {
			return fmt.Errorf("House rejected the worker connection (HTTP %d); stopping: %s",
				statusErr.StatusCode, statusErr.Body)
		}

		fmt.Fprintf(os.Stderr, "House worker connection lost: %v · retrying in %s\n", err, backoff)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return nil
		case <-timer.C:
		}
		if backoff < 60*time.Second {
			backoff *= 2
			if backoff > 60*time.Second {
				backoff = 60 * time.Second
			}
		}
	}
}

func runWorkerConnection(parent context.Context, api *apiClient, cfg config, runtimeEngine *houseRuntime, onConnected func()) error {
	return runWorkerConnectionWithCapabilities(parent, api, cfg, runtimeEngine, collectCapabilities, onConnected)
}

func shouldResetWorkerReconnectBackoff(connectedAt, disconnectedAt time.Time, heartbeatInterval time.Duration) bool {
	return !connectedAt.IsZero() && heartbeatInterval > 0 &&
		disconnectedAt.Sub(connectedAt) >= heartbeatInterval
}

// The injectable capability collector keeps the persistent HTTP handshake
// testable without running platform hardware probes or a real inference daemon.
func runWorkerConnectionWithCapabilities(
	parent context.Context,
	api *apiClient,
	cfg config,
	runtimeEngine *houseRuntime,
	collect func(*houseRuntime) capabilities,
	onConnected func(),
) error {
	if collect == nil {
		return errors.New("worker capability collector is required")
	}
	connectCtx, cancel := context.WithCancel(parent)
	defer cancel()

	pipeReader, pipeWriter := io.Pipe()
	defer pipeWriter.Close()

	request, err := http.NewRequestWithContext(
		connectCtx,
		http.MethodPost,
		api.base+"/api/v1/model-space/nodes/"+url.PathEscape(cfg.NodeID)+"/connect",
		pipeReader,
	)
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/x-ndjson")
	request.Header.Set("Accept", "application/x-ndjson")
	request.Header.Set("Authorization", "Bearer "+cfg.NodeToken)

	client := &http.Client{
		Timeout: 0,
		Transport: &http.Transport{
			Proxy:               nil,
			MaxIdleConns:        4,
			MaxIdleConnsPerHost: 2,
			IdleConnTimeout:     30 * time.Second,
		},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return &httpStatusError{
			StatusCode: response.StatusCode,
			Body:       string(data),
		}
	}

	var writeMu sync.Mutex
	encoder := json.NewEncoder(pipeWriter)
	writeMessage := func(message any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		if err := encoder.Encode(message); err != nil {
			_ = pipeWriter.CloseWithError(err)
			cancel()
			return err
		}
		return nil
	}

	var activeMu sync.Mutex
	var active *workerActiveJob
	connected := false
	handshakeComplete := false

	heartbeat := func() error {
		caps := collect(runtimeEngine)
		activeMu.Lock()
		activeJobs := 0
		if active != nil {
			activeJobs = 1
		}
		activeMu.Unlock()
		availability := "available"
		if activeJobs > 0 {
			availability = "busy"
		}
		return writeMessage(map[string]any{
			"type":             "heartbeat",
			"protocol_version": 2,
			"worker_version":   version,
			"availability":     availability,
			"active_jobs":      activeJobs,
			"capabilities":     caps,
		})
	}

	helloCaps := collect(runtimeEngine)
	if err := writeMessage(map[string]any{
		"type":             "hello",
		"protocol_version": 2,
		"worker_version":   version,
		"availability":     "available",
		"active_jobs":      0,
		"capabilities":     helloCaps,
	}); err != nil {
		return err
	}

	heartbeatInterval := time.Duration(normalizeInterval(cfg.HeartbeatSeconds)) * time.Second
	heartbeatDone := make(chan struct{})
	defer close(heartbeatDone)
	go func() {
		ticker := time.NewTicker(heartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-heartbeatDone:
				return
			case <-connectCtx.Done():
				return
			case <-ticker.C:
				_ = heartbeat()
			}
		}
	}()

	startJob := func(job inferenceJob) {
		activeMu.Lock()
		if active != nil {
			activeMu.Unlock()
			_ = writeMessage(map[string]any{
				"type": "event",
				"event": map[string]any{
					"schema_version": 1,
					"request_id":     job.Request.RequestID,
					"sequence":       1,
					"type":           "failed",
					"occurred_at":    time.Now().UTC().Format(time.RFC3339Nano),
					"data": map[string]any{
						"code":      "worker_busy",
						"message":   "Worker already has an active inference job",
						"retryable": true,
					},
				},
			})
			return
		}

		jobCtx := connectCtx
		var jobCancel context.CancelFunc
		if job.Request.DeadlineAt != "" {
			if deadline, parseErr := time.Parse(time.RFC3339Nano, job.Request.DeadlineAt); parseErr == nil {
				jobCtx, jobCancel = context.WithDeadline(connectCtx, deadline)
			}
		}
		if jobCancel == nil {
			jobCtx, jobCancel = context.WithCancel(connectCtx)
		}

		current := &workerActiveJob{
			request: job.Request,
			cancel:  jobCancel,
		}
		active = current
		activeMu.Unlock()

		go func() {
			_ = heartbeat()
			defer jobCancel()
			workerRunInferenceJob(jobCtx, current, runtimeEngine, writeMessage)
			activeMu.Lock()
			if active == current {
				active = nil
			}
			activeMu.Unlock()
			_ = heartbeat()
		}()
	}

	cancelJob := func(requestID string) {
		activeMu.Lock()
		current := active
		if current != nil && current.request.RequestID == requestID {
			current.mu.Lock()
			current.cancelRequested = true
			current.mu.Unlock()
			current.cancel()
		}
		activeMu.Unlock()
	}

	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		var message houseWorkerCommand
		if err := json.Unmarshal(scanner.Bytes(), &message); err != nil {
			_ = pipeWriter.CloseWithError(err)
			return fmt.Errorf("decode House worker command: %w", err)
		}
		switch message.Type {
		case "connected":
			if connected || message.ProtocolVersion != 2 || message.NodeID != cfg.NodeID {
				return errors.New("House sent an invalid Model Space connection acknowledgement")
			}
			connected = true
		case "hello_ack":
			if !connected || handshakeComplete ||
				message.ProtocolVersion != 2 || message.NodeID != cfg.NodeID {
				return errors.New("House sent an invalid Model Space hello acknowledgement")
			}
			handshakeComplete = true
			if onConnected != nil {
				onConnected()
			}
		case "ping":
			if err := writeMessage(map[string]any{"type": "pong"}); err != nil {
				return err
			}
		case "job":
			if !handshakeComplete {
				return errors.New("House sent an inference job before completing the worker handshake")
			}
			if message.Request == nil {
				return errors.New("House sent an empty inference job")
			}
			startJob(inferenceJob{Request: *message.Request})
		case "cancel":
			cancelJob(message.RequestID)
		case "disabled":
			cancel()
			return errors.New("House disabled this worker")
		default:
			return fmt.Errorf("unsupported House worker command: %s", message.Type)
		}
	}
	if err := scanner.Err(); err != nil {
		cancel()
		return err
	}
	cancel()
	activeMu.Lock()
	current := active
	active = nil
	activeMu.Unlock()
	if current != nil {
		current.cancel()
	}
	return errors.New("House closed the worker connection")
}

func workerRunInferenceJob(
	ctx context.Context,
	active *workerActiveJob,
	runtimeEngine *houseRuntime,
	writeMessage func(any) error,
) {
	sequence := 1
	emit := func(eventType string, data map[string]any) error {
		event := map[string]any{
			"schema_version": 1,
			"request_id":     active.request.RequestID,
			"sequence":       sequence,
			"type":           eventType,
			"occurred_at":    time.Now().UTC().Format(time.RFC3339Nano),
			"data":           data,
		}
		sequence++
		return writeMessage(map[string]any{
			"type":  "event",
			"event": event,
		})
	}

	err := runtimeEngine.infer(ctx, active.request, emit)
	if err == nil {
		return
	}

	active.mu.Lock()
	cancelRequested := active.cancelRequested
	active.mu.Unlock()

	if cancelRequested {
		_ = emit("cancelled", map[string]any{
			"confirmed": false,
			"reason":    "House cancelled the local runtime request, but the bundled backend provides no independent stop acknowledgement",
		})
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		_ = emit("cancelled", map[string]any{
			"confirmed": false,
			"reason":    "Worker inference deadline expired",
		})
		return
	}
	if errors.Is(err, context.Canceled) {
		return
	}

	_ = emit("failed", map[string]any{
		"code":      "worker_inference_failed",
		"message":   err.Error(),
		"retryable": false,
	})
}
