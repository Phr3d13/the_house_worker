# House Model Space worker protocol (v2)

This repository implements the worker side of House Model Space enrollment, runtime provisioning, persistent inference dispatch, and streamed inference results.

## Security boundary

- Enrollment uses a short-lived, single-use key created by an authenticated House owner. It is not a House owner API key and is not persisted by the worker.
- House returns a distinct node-scoped bearer credential. The worker sends it only to the same House origin and only in the Authorization header.
- HTTPS is required for remote House addresses. HTTP is allowed only on localhost or a loopback IP. TLS verification is never disabled, and redirects are rejected.
- The worker has no House conversation, resident-memory, file-system, settings, or general tool permissions.
- The worker accepts only the defined Model Space protocol messages. It does not accept shell commands, arbitrary executable payloads, or arbitrary URLs from House.
- The runtime executable and libraries are accepted only after matching the SHA-256 digests supplied by House.
- The worker runtime binds to loopback only. Its local inference API is not exposed as a Model Space service.

## Enrollment

`POST /api/v1/model-space/enroll`

Request:

```json
{
  "enrollment_key": "single-use-owner-created-key",
  "node": {
    "name": "office-gpu",
    "worker_version": "0.2.0",
    "platform": "linux",
    "architecture": "amd64",
    "availability": "available",
    "capabilities": {
      "cpu": { "logical_processors": 16, "architecture": "amd64", "model": "Example CPU" },
      "memory": {
        "status": "available",
        "total_bytes": 137000000000,
        "available_bytes": 113000000000
      },
      "gpu": { "status": "available", "source": "native-hardware-probes", "devices": [{ "name": "NVIDIA GPU", "vendor": "nvidia", "vendor_id": "10de", "driver_version": "550.90", "backends": ["cuda", "vulkan"] }] },
      "compute": { "available_backends": ["cpu", "cuda", "vulkan"] },
      "runtimes": {
        "house": {
          "status": "unavailable",
          "engine": "house-ollama",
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

House atomically consumes the enrollment key, checks its expiry and single-use state, creates the node record, and issues an independently revocable high-entropy credential. The House registry stores only hashes of enrollment keys and node credentials. Never log enrollment keys or node credentials.

## Runtime manifest

`GET /api/v1/model-space/nodes/{node_id}/runtime`

Authentication:

```http
Authorization: Bearer <node-scoped-credential>
```

The response contains the exact House-managed runtime identity and a list of files:

```json
{
  "success": true,
  "protocol_version": 2,
  "runtime_id": "house-ollama-managed-0123456789abcdef",
  "engine": "house-ollama",
  "backend": "cuda",
  "runtime_version": "0.40.22",
  "selection_reason": "Selected the highest-ranked compatible backend reported by the worker.",
  "platform": "linux",
  "architecture": "amd64",
  "entrypoint": "ollama",
  "files": [
    {
      "path": "ollama",
      "size_bytes": 123456789,
      "sha256": "…",
      "executable": true
    }
  ],
  "environment": {
    "num_parallel": "1",
    "context_length": "65536",
    "flash_attention": "true",
    "kv_cache_type": "q8_0"
  }
}
```

The worker rejects a manifest whose protocol version, runtime identity, platform, architecture, entrypoint, file paths, file sizes, or SHA-256 digests fail validation.

House uses Go platform names for workers (`linux`, `windows`, `darwin`) and normalizes its own Windows `win32` name to `windows`. House ranks the worker's reported backend capabilities and selects the best backend for which a package is available. It prefers CUDA, ROCm, Metal, Vulkan, then CPU. House can use its host runtime when the target OS/architecture matches and that runtime contains the selected backend. Otherwise, stage packages under `<dataDir>/model-space/runtimes/<platform>-<architecture>/<backend>`, or the configured `HOUSE_MODEL_SPACE_RUNTIME_ROOT`. Backend directory names are `cpu`, `cuda`, `rocm`, `vulkan`, and `metal`. Windows bundles use `ollama.exe`; Linux and macOS bundles use `ollama`. A legacy flat target directory is supported when unambiguous, but new packages should use backend-specific directories. See the [House Model Space deployment guide](https://github.com/Phr3d13/the_house/blob/main/docs/MODEL_SPACE.md).

## Runtime files

`GET /api/v1/model-space/nodes/{node_id}/runtime/file?path=<manifest-path>`

The request is authenticated with the node credential. House serves only paths already present in the runtime manifest. The worker downloads each file to a private temporary file, verifies the exact byte count and SHA-256 digest, then renames it into the immutable runtime cache.

For runtime bundles, House materializes in-bundle file symlinks as ordinary manifest files after resolving them inside the bundle root. Directory symlinks and links escaping the bundle are excluded.

## Persistent connection

`POST /api/v1/model-space/nodes/{node_id}/connect`

Authentication:

```http
Authorization: Bearer <node-scoped-credential>
Content-Type: application/x-ndjson
Accept: application/x-ndjson
```

The worker initiates one long-lived outbound HTTP request. House responds with a long-lived NDJSON stream on the response body. This keeps the worker behind normal outbound firewall/NAT rules; House does not open an inbound connection to the worker.

The worker request body carries worker-originated messages. House response data carries House-originated commands.

### Worker to House messages

Hello:

```json
{
  "type": "hello",
  "protocol_version": 2,
  "worker_version": "0.2.0",
  "availability": "available",
  "active_jobs": 0,
  "capabilities": { "runtimes": { "house": {} } }
}
```

Heartbeat:

```json
{
  "type": "heartbeat",
  "protocol_version": 2,
  "worker_version": "0.2.0",
  "availability": "busy",
  "active_jobs": 1,
  "capabilities": { "runtimes": { "house": {} } }
}
```

Inference event:

```json
{
  "type": "event",
  "event": {
    "schema_version": 1,
    "request_id": "turn-request-id",
    "sequence": 7,
    "type": "content.delta",
    "occurred_at": "2026-12-16T09:00:00.000Z",
    "data": { "text": "hello" }
  }
}
```

The embedded event follows House's provider-neutral inference event contract. Terminal events are `completed`, `failed`, or `cancelled`.

## House to worker messages

Connected:

```json
{ "type": "connected", "protocol_version": 2, "node_id": "stable-node-id" }
```

Hello acknowledgement:

```json
{
  "type": "hello_ack",
  "protocol_version": 2,
  "node_id": "stable-node-id",
  "heartbeat_interval_seconds": 30
}
```

Inference job:

```json
{
  "type": "job",
  "request": {
    "request_id": "turn-request-id",
    "turn_id": "turn-id",
    "resident_id": "resident-id",
    "model": {
      "provider_id": "model-space",
      "model_id": "qwen3:4b"
    },
    "messages": [],
    "tools": [],
    "options": {
      "temperature": 0.7,
      "max_output_tokens": 1024
    },
    "deadline_at": "2026-12-16T09:15:00.000Z"
  }
}
```

Cancellation:

```json
{
  "type": "cancel",
  "request_id": "turn-request-id",
  "reason": "House requested inference cancellation"
}
```

House may also send `ping` and the worker responds with `pong`. A disabled node receives:

```json
{ "type": "disabled", "reason": "node_disabled" }
```

and the worker stops.

## Model selection

The provider ID `model-space` distinguishes worker-hosted models from the House server's normal local `ollama` provider.

House only dispatches a job to a worker that currently advertises the requested model in its House-managed runtime inventory. The worker never decides which resident should use a model.

Model weights are transferred separately from the persistent v2 inference stream through node-authenticated HTTP endpoints. The persistent connection remains reserved for heartbeats, job dispatch, inference events, and cancellation.

The enrolled worker may list House-installed models:

`GET /api/v1/model-space/nodes/{node_id}/models/transfer/catalog`

It may request a transfer plan for one exact installed model:

`GET /api/v1/model-space/nodes/{node_id}/models/transfer/manifest?model={model-name}`

The plan contains the named Ollama manifest, its SHA-256 digest, the unique content-addressed blobs referenced by that model, and a short-lived transfer grant. The grant is bound to that worker node and the exact digest set in the plan; blob requests outside that set are rejected. Grants expire after six hours. The worker downloads each blob through:

`GET /api/v1/model-space/nodes/{node_id}/models/transfer/blob?digest=sha256:{hex}&transfer_id={grant}`

Blob downloads support a single open-ended `Range: bytes={offset}-` request for resumption. The worker verifies the expected byte count and SHA-256 digest before atomically installing each blob. Interrupted downloads remain as private `.partial` files and can be resumed by repeating the same install command. The model's named manifest is installed only after all its referenced blobs pass verification, so an incomplete model is never advertised to House.

The worker CLI exposes:

```sh
house-worker models
house-worker install --model qwen3:4b
```

Only the selected model and its referenced blobs are transferred; the House model store is not mirrored wholesale. A worker advertises a model only after its completed manifest is visible in the worker's private model cache.

## Cancellation semantics

Cancellation is intentionally conservative.

House's inference broker accepts cancellation confirmation only when the provider reports a confirmed stop. The worker therefore does **not** claim that the bundled backend stopped merely because its local request context was cancelled.

For the current runtime:

- a normal completion emits `completed`;
- a runtime error emits `failed`;
- House cancellation emits `cancelled` with `confirmed: false`;
- a worker deadline expiry emits `cancelled` with `confirmed: false`.

An unconfirmed cancellation remains an inference-ownership uncertainty at the House broker rather than being silently treated as successful cancellation.

## Legacy heartbeat endpoint

The House server retains:

`POST /api/v1/model-space/nodes/{node_id}/heartbeat`

for compatibility with the v0.1 worker protocol. v0.2 workers use the persistent connection for live heartbeats and inference.

## Owner controls and lifecycle

Owners create enrollment keys, review workers, and pause, enable, or revoke nodes.

Disabling or revoking a node closes its active persistent connection. Re-enabling a disabled node does not start a stopped worker process; the owner/user must run `house-worker run` again on that machine.

## Capability semantics

- CPU is logical processor count, not a compute quota.
- Memory and GPU values are observations, not reservations or guarantees.
- GPU inventory uses platform-native discovery and best-effort probes such as `nvidia-smi`, `vulkaninfo`, and `rocminfo`; unsupported vendors or missing utilities may leave acceleration backends unknown.
- Runtime model inventory comes from the worker's House-managed runtime.
- Worker runtime files are private user-space assets. They are not installed as system packages.
- House capabilities and tools remain House-owned. Tool definitions can cross the connection as part of an inference request; tool execution never moves into the worker.

Resource reservation and distributed single-model inference remain future capabilities.
