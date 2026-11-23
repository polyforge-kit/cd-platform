# polyforge publish-service

`publish-service` is the release half of `cd-platform`. It consumes a verified
artifact from `build-service`, signs and notarizes the first supported macOS
target, stores the distributable archive, and exposes the workflow through MCP.

```text
GitLab / local Git fixture
  -> build-service : build.start / build.status / build.artifact / build.list / build.log
  -> artifact handoff : absolute path + lowercase SHA-256
  -> publish-service : publish.start / publish.status / publish.artifact / publish.list / publish.log
```

The two services are independent Go modules. Their stable seam is a file path
and checksum, not a shared Go package or database.

## Publish Targets

| Target | Toolchain | Current state |
|---|---|---|
| `macos-developer-id` | `ditto`, `plutil`, `codesign`, `notarytool`, `stapler`, `spctl` | Implemented |
| iOS App Store | App Store Connect upload | Deferred, no placeholder plugin |
| Android store | Google Play upload | Deferred, no placeholder plugin |
| Web deployment | Static asset upload | Deferred, no placeholder plugin |

The platform core owns jobs, source-artifact intake, artifact storage, and MCP.
It has no knowledge of Apple commands or release channels.
`cmd/publish-service/main.go` is the only concrete-plugin assembly point.
`internal/architecture` enforces this boundary with a structural test.

## Prerequisites

- macOS with the Apple command-line tools.
- Go `1.27.3`.
- A Developer ID Application certificate and private key in Keychain.
- A notarization credential profile created with `notarytool`.
- An unsigned or re-signable Electron `.app` archive produced by
  `build-service`.

No npm package or global build tool is installed by this service.

Configure the two Keychain references outside the repository:

```sh
security find-identity -v -p codesigning
export PUBLISH_CODESIGN_IDENTITY='Developer ID Application: ...'
export PUBLISH_NOTARY_KEYCHAIN_PROFILE='polyforge-notary'
```

Create the notary profile interactively if it does not exist:

```sh
xcrun notarytool store-credentials "$PUBLISH_NOTARY_KEYCHAIN_PROFILE" \
  --apple-id '<apple-id>'
```

`notarytool` prompts for the remaining credentials. Do not put certificate
bytes, API keys, passwords, or Keychain secrets in this repository, target
JSON, job records, logs, command arguments, or MCP inputs. The identity and
profile names are non-secret Keychain references and may appear in child argv.

## Run

From this directory:

```sh
go run ./cmd/publish-service
```

The default MCP endpoint is `http://127.0.0.1:8911/mcp`.

| Variable | Default |
|---|---|
| `PUBLISH_SERVICE_MCP_ADDR` | `127.0.0.1:8911` |
| `PUBLISH_SERVICE_DATA_DIR` | `../../.mako/publish-service` |
| `PUBLISH_SERVICE_TARGETS_DIR` | `./configs` |
| `PUBLISH_SERVICE_ARTIFACT_ROOTS` | `../../.mako/build-service/artifacts` |
| `PUBLISH_SERVICE_MAX_PUBLISH_SECONDS` | `3600` |

`PUBLISH_SERVICE_ARTIFACT_ROOTS` is an OS path list. A source artifact must
resolve inside one of these roots. The service copies and verifies it inside
the publish job workspace before a plugin can read it.

The checked-in target at `configs/macos-developer-id.json` requires:

- `PUBLISH_CODESIGN_IDENTITY`
- `PUBLISH_NOTARY_KEYCHAIN_PROFILE`

If either is absent, the publish job fails with `prerequisite_missing`. It does
not fall back to ad-hoc signing or skip notarization.

## MCP Tools

The service exposes exactly five tools. Adding a publish target does not add
or change the tool contract.

### `publish.start`

```json
{
  "target_id": "macos-developer-id",
  "artifact_path": "/absolute/path/to/PolyforgeElectronSample-macos.zip",
  "artifact_sha256": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
  "version": "1.2.3",
  "request_id": "<pipeline_run_id>:publish"
}
```

This is asynchronous. The default concurrency is one publish job. A second
start returns `publish_busy` with `active_job_id` and is not queued. Omitting
`request_id` preserves the original non-idempotent behavior. A provided key
must be 1-128 safe characters; the same key and exact normalized target,
artifact path, artifact SHA-256, and version returns the persisted job across
retries and restarts. Reusing the key with different input returns
`idempotency_conflict`; an explicitly empty key is invalid. The exact input
snapshot is durable in the publish job record.

### `publish.status`

```json
{"job_id":"publish-..."}
```

Returns the target, plugin, release version, state, stage, timestamps, source
metadata, published metadata, and a stable redacted error when applicable.

### `publish.artifact`

```json
{"job_id":"publish-..."}
```

Only a succeeded job can return its absolute artifact path, byte size, SHA-256,
content type, version, and producer service/job identity. This tool only reads
the named publish job; it never selects a latest build or publish artifact.

### `publish.list`

```json
{"states":["running","failed"],"target_id":"macos-developer-id","limit":20}
```

All fields are optional. `states` is a non-empty, duplicate-free OR filter;
`limit` defaults to 20 and accepts 1 through 100. The response contains
`items`, `has_more`, and `issues`, with items ordered by `updated_at`,
`created_at`, then `job_id`, all descending. Healthy items include existing,
service-owned job-record, log, and artifact `evidence_refs`. A corrupt
individual job record becomes a safe `corrupt_job_record` issue without hiding
healthy jobs. The list does not verify artifact hashes or claim Apple trust.

### `publish.log`

```json
{"job_id":"publish-...","after":0,"limit_bytes":65536}
```

The service resolves only the named job's owner-managed `publish.log`; callers
cannot pass a path. `after` is a raw byte offset and `limit_bytes` accepts 1
through 262144. The response contains redacted `text`, `next_after`, `eof`, and
`truncated`. Partial lines at chunk boundaries are conservatively replaced with
`[REDACTED]`. Log content is evidence and is never parsed into job state.

## macOS Release Sequence

The `macos-developer-id` plugin performs:

1. `ditto -x -k` extraction and exactly-one-`.app` validation.
2. `plutil` validation of `Info.plist` and `CFBundleExecutable`.
3. `codesign --force --deep --options runtime --timestamp --sign <identity>`.
4. `codesign --verify --deep --strict`.
5. `notarytool submit --wait --keychain-profile <profile>`.
6. Require an `Accepted` result, then `stapler staple` and `stapler validate`.
7. Gatekeeper assessment with `spctl`.
8. Final bundle-preserving `.zip` creation with `ditto`.

The output name is:

```text
<app-bundle-stem>-<version>-macos.zip
```

DMG generation is deferred. The local artifact store is the downstream seam
for future release upload, channels, rollback, and approval workflows.

## Data Layout

```text
$PUBLISH_SERVICE_DATA_DIR/
  jobs/<publish-job-id>/job.json
  jobs/<publish-job-id>/publish.log
  jobs/<publish-job-id>/workspace/
  artifacts/<publish-job-id>/<distributable>.zip
```

Job JSON is written with `0600` permissions through temp-file, sync, close, and
rename. On restart, persisted `running` jobs become `interrupted`.

`updated_at` changes only when persisted job content changes; identical saves
do not refresh it. Legacy records derive it from `finished_at`, then
`started_at`, then `created_at`. Startup recovery remains fail-closed if a valid
job directory contains a corrupt record.

The source artifact path in a job record points to the verified job-local copy,
not the caller's original path.

## Verification Boundary

Default automated integration uses a deterministic `.app` zip and an injected
fake Apple command runner. It verifies:

- `publish.start -> running -> succeeded -> publish.artifact`.
- Exactly five MCP tools, their annotations, and bounded input schemas.
- `publish_busy`, `artifact_not_ready`, unknown targets, and unknown jobs.
- Requested and copied source SHA-256.
- Final zip contents, size, and SHA-256.
- Command sequence and absence of secret sentinels from argv, child
  environment, job JSON, logs, and MCP results.
- `Property 1`: platform-core packages have no concrete plugin knowledge.
- `Property 5`: provider secrets are not persisted or passed to child tools.

This proves orchestration, not Apple trust. A fake `codesign` does not create a
Developer ID signature and a fake `notarytool` is not an Apple decision.

The cross-service acceptance consumes a real artifact produced by the
`build-service` Electron integration. Run the build acceptance with retained
data, then pass its `build.artifact` path and SHA-256:

```sh
cd ../build-service
POLYFORGE_KEEP_E2E=1 go test ./integration \
  -run TestMCPEndToEndMacOSBuild -count=1 -v

cd ../publish-service
PUBLISH_CROSS_SERVICE_ACCEPTANCE=1 \
PUBLISH_CROSS_SERVICE_ARTIFACT_PATH='<build artifact path>' \
PUBLISH_CROSS_SERVICE_ARTIFACT_SHA256='<build artifact SHA-256>' \
go test ./integration \
  -run TestCrossServiceBuildArtifactPublishWithFakeApple -count=1 -v
```

The cross-service test uses the fake Apple runner, so it proves the build
artifact can be consumed and packaged. It does not prove real signing,
notarization, or Gatekeeper acceptance.

Real Apple acceptance is separately gated:

```sh
PUBLISH_REAL_APPLE_ACCEPTANCE=1 \
PUBLISH_CODESIGN_IDENTITY='Developer ID Application: ...' \
PUBLISH_NOTARY_KEYCHAIN_PROFILE='polyforge-notary' \
PUBLISH_REAL_APPLE_ARTIFACT_PATH='/absolute/path/to/unsigned.zip' \
PUBLISH_REAL_APPLE_VERSION='1.2.3' \
go test ./integration \
  -run TestRealAppleDeveloperIDAcceptance -count=1 -v
```

Without the opt-in flag, identity, profile, and artifact path, the test skips
before invoking Apple commands. The current development host has no configured
Developer ID identity, so real signing and notarization remain unverified.

The local fixture proves the Git pull path only for a local Git repository.
No real GitLab remote is configured. The build integration uses the minimal
Electron fixture; real `maker-desktop` and `mako-desktop` projects still need
target configuration and acceptance.

## Deferred

- iOS, Android, and Web publish implementations.
- DMG creation, release upload, App Store Connect APIs, and web deployment.
- Release channels, rollback, approval workflow, and release database.
- Queues, multiple concurrent jobs, distributed workers, and RPC.
- Dockerized Apple toolchain. Apple signing and notarization remain
  Keychain-bound on a macOS host.
