# House Worker

House Worker is an optional native companion that lets an explicitly enrolled machine contribute hardware and **House-managed local inference** to House Model Space. It is separate from the House chat client and runs as an ordinary user process.

**Current scope: v0.3 persistent Model Space inference and verified model provisioning.** The worker provisions a House-owned inference runtime selected for the worker's detected hardware, verifies every runtime file against House-provided SHA-256 digests, starts that runtime in its own user-space cache, and keeps one authenticated outbound connection to House for inference jobs and streamed results.

**A worker does not require Ollama to be installed separately.** The executable and its runtime libraries come from House. The worker never launches an Ollama binary from the system PATH and never exposes its local inference daemon to the network.

## Build, test, and release locally

**No GitHub Actions, hosted runners, or online build service is required.** Go 1.23 or newer is the only build dependency; the worker has no third-party Go dependencies. The checked-in local scripts are the supported build and release path:

```sh
make format      # apply gofmt to the Go sources on first checkout or after edits
make check       # gofmt validation, unit tests, and go vet
make race        # optional Go race detector (requires local CGO toolchain)
make build       # cross-compile all six supported targets into dist/
make release     # check, build, package, and checksum a local release bundle
```

The build matrix is Linux amd64/arm64, Windows amd64/arm64, and macOS amd64/arm64. Cross-compilation is performed by the Go toolchain on your own machine; no target operating system or remote runner is needed. `make release` leaves the binaries, per-binary checksums, and an all-platforms tarball under `dist/`. It does not upload anything.

There are deliberately no GitHub Actions workflows in this repository. GitHub is only the source-code host here; building, testing, and preparing distributable binaries remain local operations.

The executable is a normal user-space binary. It does not require root, system package installation, a background service, or a phone number.

## Pair with House

On a House server with the Model Space API and owner WebUI controls:

```sh
./house-worker pair
```

The command asks for the House address, a node display name, and a one-time enrollment key. The key prompt is hidden on supported terminals. For automation, use a private key file:

```sh
./house-worker pair --house https://house.example.com:8000 --name office-gpu --key-file /path/to/private-key
```

The key file must be a regular file and, on Unix-like systems, must not be readable by group or other users. Do not place the key in command-line arguments or use a House owner API key.

Remote House addresses require HTTPS. Plain HTTP is allowed only for localhost and loopback IPs. Certificate verification remains enabled, and redirects are rejected.

## Run and manage

```sh
./house-worker status
./house-worker models
./house-worker install --model qwen3:4b
./house-worker run
./house-worker forget
```

`models` lists the models currently installed in House and available to this enrolled worker. `install --model NAME` transfers one exact model into the worker's private model cache. It verifies every content-addressed blob with SHA-256, retains incomplete `.partial` files, and resumes from the last received byte when the same command is run again. The model manifest is installed atomically only after every required blob is verified. No House owner API key is used; transfer requests use the worker's node-scoped credential.\n\n`run` provisions the House-managed inference runtime into the worker's user cache when necessary, starts it on loopback, establishes the outbound Model Space connection, and waits for House jobs. It may remain running while `install` is used from a second terminal; the model store is shared and Ollama discovers the model after the manifest is installed. Stop with Ctrl+C.

The worker reconnects after transient connection loss using bounded backoff. HTTP 401, 403, or 404 from the worker connection is treated as an unavailable or revoked node and stops the worker.

Pausing a node closes its active Model Space connection immediately. After the owner enables the node again, `house-worker run` must be started manually.

## House-managed runtime

On first run, the worker asks House for a runtime manifest containing:

- the exact runtime identity, platform, architecture, and selected backend;
- the bundled inference executable;
- required runtime libraries;
- House's configured inference environment values and selection explanation.

House chooses from the worker's reported capabilities and the packages it has available. It prefers a compatible accelerator and falls back to a staged CPU package when the preferred backend is unavailable. The worker does not choose packages itself or launch an Ollama binary from the system PATH.

Runtime bundles are staged under `<dataDir>/model-space/runtimes/<platform>-<architecture>/<backend>` (or the directory configured by `HOUSE_MODEL_SPACE_RUNTIME_ROOT`). Backend directory names are `cpu`, `cuda`, `rocm`, `vulkan`, or `metal`. The executable is `ollama.exe` on Windows and `ollama` on Linux/macOS; supporting libraries may be placed under `build/lib/ollama` or `lib/ollama`. A legacy flat bundle under `<platform>-<architecture>` is still supported, but new packages should use the backend-specific layout. House documents the layout and selection behavior in [the Model Space deployment guide](https://github.com/Phr3d13/the_house/blob/main/docs/MODEL_SPACE.md).

Each file is downloaded over the authenticated House connection, written to a private temporary file, SHA-256 verified against the manifest, and atomically renamed into the worker runtime cache.

Runtime files are cached under `HOUSE_WORKER_RUNTIME_DIR` or the operating system's user cache directory. Model data is kept under `HOUSE_WORKER_MODELS_DIR` or the corresponding user cache directory.

The worker launches only the verified House runtime executable and binds it to a loopback-only port selected by the operating system.

## Inference jobs

House remains the authority for the resident turn. A worker receives only the bounded inference request needed for the selected model invocation:

- request, turn, and resident IDs;
- selected `model-space/<model>` model;
- House-assembled messages and relevant image data;
- currently exposed tool definitions;
- inference options and response format;
- an absolute deadline.

The worker returns House inference-contract events over the same authenticated connection: activity, streamed content deltas, tool calls, usage, completion, cancellation, or failure.

**The worker does not execute House tools.** Tool definitions are data supplied to the local model. Any resulting tool call is streamed back to House, where normal House authorization and execution remain in force.

Model weights are provisioned explicitly, one selected model at a time, from the House-managed model store. The worker receives a manifest describing only the blobs reachable from that model, downloads those blobs with byte-range resume support, verifies their SHA-256 digests, and installs the named manifest last. A worker advertises only models whose completed manifests are visible to its local House-managed runtime. The transfer does not copy the entire House model store.

## Reported capabilities

The worker reports CPU architecture/model and logical processor count, host RAM where the platform query succeeds, GPU vendor/device and driver details where available, detected CUDA/ROCm/Vulkan/Metal backends, and the installed/loaded models exposed by its House-managed runtime. Probes are best-effort: missing optional vendor utilities do not prevent CPU participation.

Hardware numbers are observations, not resource reservations or guaranteed capacity. The worker does not expose its local runtime API to other machines, accept shell commands, or access House memories, conversations, credentials, or general tools.

## Local credential storage

Configuration is kept under the current user's OS config directory in `house-worker/config.json`. Unix-like systems use a 0700 directory and 0600 file. Windows uses the current user's config directory and inherited profile ACLs. The node token is a local bearer secret; OS keychain integration/encryption remains a future hardening step.

Set `HOUSE_WORKER_CONFIG_DIR` to override the config directory for portable deployments and tests.

Optional runtime/model cache overrides:

```sh
HOUSE_WORKER_RUNTIME_DIR=/path/to/runtime-cache
HOUSE_WORKER_MODELS_DIR=/path/to/model-cache
```

## Protocol and integration status

See [docs/PROTOCOL.md](docs/PROTOCOL.md) for the v2 enrollment, runtime-provisioning, persistent-connection, inference-job, event, and cancellation contract.

House provides owner-controlled one-time enrollment-key issuance, a persistent worker registry, node-scoped credentials, live worker sessions, runtime provisioning, streamed inference dispatch, and pause/revoke controls.

Resource reservation and distributed single-model inference are not implemented yet.
