# polyforge build-service

Local-first build service for polyforge. One platform core owns jobs, Git
fetching, scheduling, artifact storage, and MCP. Build plugins own concrete
toolchains. The current implementation registers one real target:
`macos-electron`.

## Build Targets

| Target | Toolchain | Current state |
|---|---|---|
| `macos-electron` | Node, npm, electron-builder, ditto | Implemented |
| `ios` | xcodebuild and signing environment | Configuration example only |
| `android` | Gradle and Android SDK | Configuration example only |
| `web` | Package build producing static assets | Configuration example only |

The reserved targets in `configs/examples/` are not loaded by the service. They
do not have placeholder Go plugins and return `invalid_target` until a real
implementation and active configuration are added.

The platform core has no knowledge of Electron, Xcode, Gradle, or any concrete
plugin. `cmd/build-service/main.go` is the only assembly point that imports a
concrete plugin.

GitLab remains the CI system for commit and test pipelines. This service starts
from a target's Git source ref and builds the artifact. Signing, notarization,
DMG packaging, release upload, queues, distributed workers, and a web UI are
not implemented.

## Prerequisites

The checked-in `macos-electron` fixture is pinned to:

- Node `v24.19.0`
- npm `11.17.0`
- Electron `45.1.0`
- electron-builder `26.18.0`

It also requires the macOS tools `git`, `ditto`, and `plutil`. The plugin runs
`npm ci` in the checked-out project and then invokes the project-local
`node_modules/.bin/electron-builder`; it does not use a global electron-builder.
The first build may download npm dependencies from the public registry.
`package-lock.json` is checked in so `npm ci` installs the locked dependency
graph.

Docker environment packaging is intentionally deferred. The current target is
one Apple Silicon Mac with pinned source and npm dependency versions. Docker
becomes justified when a second build machine, toolchain drift, or a Linux or
Windows build node enters scope.

## Run

```sh
cd build-service
go run ./cmd/build-service
```

The default MCP endpoint is `http://127.0.0.1:8910/mcp`.

| Variable | Default |
|---|---|
| `BUILD_SERVICE_MCP_ADDR` | `127.0.0.1:8910` |
| `BUILD_SERVICE_DATA_DIR` | `../../.mako/build-service` |
| `BUILD_SERVICE_TARGETS_DIR` | `./configs` |
| `BUILD_SERVICE_MAX_BUILD_SECONDS` | `1800` |

`configs/macos-electron.json` uses a placeholder GitLab URL. Replace the URL
and ref with a real Electron project, then set the environment variable named
by `source.token_env`. Tokens are read only through that environment reference.
They are not accepted in target JSON, command arguments, job records, logs, or
MCP results. The platform removes the source token and Git auth header before
calling the plugin, and the macOS plugin removes npm, Apple signing, and GitHub
release credential variables before starting child processes.

## MCP Tools

The service exposes exactly five tools:

- `build.start` with `{"target_id":"macos-electron","ref":"main","request_id":"<pipeline_run_id>:build"}`
- `build.status` with `{"job_id":"job-..."}`
- `build.artifact` with `{"job_id":"job-..."}`
- `build.list` with optional `states`, exact `target_id`, and `limit`
- `build.log` with `job_id`, optional byte offset `after`, and optional `limit_bytes`

`build.start` is asynchronous. The MVP runs at most one build at a time; another
start returns `build_busy` with `active_job_id` and does not queue work. An
omitted `request_id` preserves the original non-idempotent behavior. A provided
key must be 1-128 safe characters; the same key and normalized target/ref
returns the persisted job across retries and restarts, while different input
returns `idempotency_conflict`. An explicitly empty key is invalid.
Adding a future build target does not add or change MCP tools; callers use a
different `target_id`.

`build.list` needs no job ID. With no filters it returns the most recently
updated jobs; use `{"states":["running"]}` or `{"states":["failed"]}` for
those views. `states` is a non-empty, duplicate-free OR filter and `limit`
defaults to 20 with a maximum of 100. Results use `items`, `has_more`, and
`issues`, ordered by `updated_at`, `created_at`, then `job_id`, all descending.
Each healthy item includes existing, service-owned `evidence_refs`. A corrupt
individual job record appears as a safe `corrupt_job_record` issue without
hiding healthy jobs.

`build.log` resolves only the selected job's service-owned `build.log`; callers
cannot provide a path. `after` is a zero-based raw byte offset and
`limit_bytes` defaults to 65536 with a maximum of 262144. The result contains
redacted `text`, `next_after`, `eof`, and `truncated`. Partial lines at chunk
boundaries are conservatively replaced with `[REDACTED]`. Log text is evidence,
not a source of job state.

## Artifact

The `macos-electron` plugin builds an arm64 `.app` with electron-builder and
archives it with `ditto` as:

```text
<product-name>-macos.zip
```

The zip preserves the `.app` bundle structure. Before storing the artifact, the
plugin verifies the unique bundle, `Info.plist`, arm64 Mach-O executable, and
`Electron Framework.framework`. The platform then copies the zip into the
artifact store and reports producer service/job identity, its absolute path,
byte size, SHA-256, and content type.

## Data Layout

```text
$BUILD_SERVICE_DATA_DIR/
  jobs/<job-id>/job.json
  jobs/<job-id>/build.log
  jobs/<job-id>/workspace/
  artifacts/<job-id>/<artifact>.zip
```

Job records are replaced atomically with a temporary file and rename. On
startup, jobs left in `running` are changed to `interrupted`. `updated_at`
changes only when persisted job content changes; legacy records derive it from
`finished_at`, then `started_at`, then `created_at`. Recovery remains
fail-closed if a valid job directory contains a corrupt record.

## Verification Boundary

The integration test uses a local Git repository built from the minimal
Electron fixture, then exercises the MCP contract through a real streamable
HTTP client. It verifies the
arm64 app bundle, `Info.plist`, Mach-O executable, Electron Framework, archive
size, and SHA-256.

This fixture does not prove the real `maker-desktop` or `mako-desktop` project
can build, and no real GitLab remote is configured or verified. Those remain
configuration and integration work after the fixture-based MVP.
