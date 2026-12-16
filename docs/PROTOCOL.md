# House Model Space worker protocol (v1)

This repository implements the worker side of the first Model Space pairing and heartbeat slice. House server builds containing the Model Space registry and owner controls implement the matching endpoints. Older House builds without those routes will return an HTTP error (normally 404).

## Security boundary

- Enrollment uses a short-lived, single-use key created by an authenticated House owner. It is not a House owner API key and is not persisted by the worker.
- House returns a distinct node-scoped bearer credential. The worker sends it only to the same House origin and only in the Authorization header.
- HTTPS is required for remote House addresses. HTTP is allowed only on localhost or a loopback IP. TLS verification is never disabled, and redirects are rejected.
- The worker has no House conversation, resident-memory, file-system, settings, or general tool permissions.
- v0.1 executes no remote jobs and accepts no commands or executable payloads from House.

## Enrollment

`POST /api/v1/model-space/enroll`

Request:

```json
{
  "enrollment_key": "single-use-owner-created-key",
  "node": {
    "name": "office-gpu",
    "worker_version": "0.1.0",
    "platform": "linux",
    "architecture": "amd64",
    "availability": "available",
    "capabilities": {
      "cpu": { "logical_processors": 16 },
      "memory": {
        "status": "available",
        "total_bytes": 137000000000,
        "available_bytes": 113000000000
      },
      "gpu": { "status": "unknown", "source": "nvidia-smi", "devices": [] },
      "runtimes": {
        "ollama": {
          "status": "unavailable",
          "endpoint": "http://127.0.0.1:11434",
          "installed_models": [],
          "loaded_models": []
        }
      }
    }
  }
}
```

Success response:

```json
{
  "node_id": "stable-node-id",
  "node_token": "opaque-high-entropy-node-scoped-secret",
  "heartbeat_interval_seconds": 30
}
```

House atomically consumes the enrollment key, checks its expiry and single-use state, creates the node record, and issues an independently revocable high-entropy credential. The House registry stores only a hash of the enrollment key and node credential. Never log enrollment keys or node credentials.

## Heartbeat

`POST /api/v1/model-space/nodes/{node_id}/heartbeat`

Authentication:

```http
Authorization: Bearer <node-scoped-credential>
```

Request:

```json
{
  "worker_version": "0.1.0",
  "observed_at": "2026-12-15T19:00:00Z",
  "availability": "available",
  "active_jobs": 0,
  "capabilities": {}
}
```

Response:

```json
{
  "enabled": true,
  "heartbeat_interval_seconds": 30
}
```

- Successful 2xx is an accepted heartbeat.
- `enabled: false` tells the worker to stop reporting.
- HTTP 401, 403, or 404 is treated as a rejected/revoked/unavailable node; the worker stops instead of retrying forever.
- Other failures use bounded retry from 5 to 60 seconds.
- House updates last-seen time and the latest observation only after authenticating the node token and validating the payload. The current registry caps capability observations at 64 KiB and treats heartbeat presence as online for three heartbeat intervals.
- CPU/RAM/VRAM values are observations, not reservations or guarantees.

## Owner controls

The House owner WebUI creates enrollment keys with a configurable lifetime from 1 to 60 minutes. Keys are single-use and their raw value is shown only once. Owners can review enrolled workers and recent key status, pause or enable a worker, revoke a worker credential, and revoke unused keys. Pausing causes the worker to stop after its next heartbeat; enabling it again does not start the local process, so run `house-worker run` on that machine. A revoked worker must pair again using a new key.

## Capability semantics

- Memory and GPU report `available` or `unknown`; unknown does not mean no device or zero capacity.
- CPU is logical processor count, not a compute quota.
- NVIDIA telemetry is read from `nvidia-smi`. Other GPU vendors remain unknown in v0.1.
- Host memory is queried on Linux, macOS, and Windows; failed queries remain unknown.
- Ollama discovery is fixed to `127.0.0.1:11434`. Only version, model names/sizes, loaded VRAM, and context lengths are inspected.
- No worker-side physical resource reservation occurs in this version.
