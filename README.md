# House Worker

House Worker is an optional native companion that lets an explicitly enrolled machine contribute hardware and local-runtime information to House Model Space. It is separate from the House chat client and runs as an ordinary user process.

**Current scope: v0.1 pairing and resource-heartbeat foundation.** Pairing is supported by House builds that include the Model Space enrollment and heartbeat API. The worker does not execute remote inference jobs in this release.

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

There are deliberately no GitHub Actions workflows in this repository. GitHub is only the source-code host here; building, testing, and preparing distributable binaries remain local operations. You can distribute the generated artifacts through any hosting or transfer method you control.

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
./house-worker run
./house-worker forget
```

`run` sends an immediate heartbeat and continues at the server-selected interval. Stop with Ctrl+C. HTTP 401, 403, or 404 is treated as an unavailable or revoked node and stops the worker. Transient failures use bounded retries.

`forget` removes the local credential only; an owner must also revoke the node in House Model Space. Pausing a node in House causes `run` to exit at its next heartbeat; after the owner enables it again, start `house-worker run` manually to reconnect.

## Reported capabilities

The worker reports logical CPU count, host RAM where the platform query succeeds, NVIDIA GPU details when `nvidia-smi` is installed, and locally available Ollama installed/loaded model metadata. Ollama discovery is limited to `127.0.0.1:11434`; prompts and inference content are never read.

Hardware numbers are observations, not resource reservations or guaranteed capacity. v0.1 does not download models, run inference jobs, expose the local Ollama API, accept shell commands, or access House memories, conversations, credentials, or tools.

## Local credential storage

Configuration is kept under the current user's OS config directory in `house-worker/config.json`. Unix-like systems use a 0700 directory and 0600 file. Windows uses the current user's config directory and inherited profile ACLs. The node token is a local bearer secret; OS keychain integration/encryption is a future hardening step.

Set `HOUSE_WORKER_CONFIG_DIR` to override the config directory for portable deployments and tests.

## Protocol and integration status

See [docs/PROTOCOL.md](docs/PROTOCOL.md) for the enrollment and heartbeat contract. House now provides owner-controlled one-time enrollment-key issuance, a persistent worker registry, node-scoped credentials, heartbeats, and pause/revoke controls. Resource allocation and remote inference dispatch are not implemented yet.
