# Design Document: cd-platform

## Revision Status

- v1.0, 2026-10-31: initial platform design for review. It preserves the
  accepted `build-service` v1.1 baseline and defines the first real
  `publish-service` milestone.
- v1.1, 2026-11-01: move the canonical Spec source to
  `docs/spec/cd-platform/` and clarify the cross-service handoff inputs.
- v1.2, 2026-11-08: define additive read-only discovery for build and publish
  jobs. This revision is spec-only; implementation waits for architecture
  review of this document plus the sibling `requirements.md` and `tasks.md`.
- v1.3, 2026-11-23: formalize the Portal/Gateway seam with optional persisted
  start idempotency, owner-resolved bounded log reads, and explicit artifact
  producer identity. This supersedes earlier exact-four-tool and unconditional
  non-idempotency statements.

`build-service` remains governed by its existing service-level spec in
`build-service/.kiro/specs/build-service/`. That spec records the accepted
three-tool baseline; this v1.2 platform revision supersedes only its
exactly-three-tool statements by adding `build.list` and `updated_at`. It does
not retroactively rewrite other historical requirements.

## Overview

CD 的本质是两次 artifact 交接：`build-service` 把源码变成可校验的构建产物，
`publish-service` 把该产物变成可分发产物。两段共享的是文件与校验和，不是内存
对象、数据库或 Go 类型。这个最小契约让两个服务可以独立启动、独立失败、独立
保留运行数据。

```text
Git / GitLab
    |
    v
build-service (MCP 127.0.0.1:8910)
    |  target: macos-electron
    |  output: .app zip + absolute path + size + SHA-256
    v
artifact handoff: artifact_path + artifact_sha256
    |
    v
publish-service (MCP 127.0.0.1:8911)
    |  target: macos-developer-id
    |  plugin: ditto unpack -> codesign -> notarytool -> stapler -> ditto zip
    v
distributable .app zip + release version + audit job
```

### Current Build Baseline

The accepted build service currently provides:

- One registered build target: `macos-electron`.
- A real `npm ci` + project-local `electron-builder` + `ditto` plugin path.
- Five implemented MCP tools: `build.start`, `build.status`, `build.artifact`,
  `build.list`, and `build.log`.
- Single-running-job semantics with `build_busy`, no queue.
- Atomic JSON job persistence and restart recovery to `interrupted`.
- Local artifact storage with path containment, size, and SHA-256.
- Structural protection that platform-core packages contain no concrete plugin
  knowledge.
- Secret-sentinel tests proving source tokens do not enter argv, job JSON,
  logs, or MCP results.
- Verification through a local Git fixture. Real GitLab and real
  maker/mako projects remain configuration work and are not claimed as tested.

The v1.3 seam changes start only additively through optional request
idempotency and adds a read-only log tool. It does not rename the existing
build module, extract shared packages, or change build execution.

### Read-Only Discovery Scope

The Leader path needs facts after conversational `job_id` context has been
lost. Each service therefore adds one local query tool:

- `build.list`: recent persisted build jobs, optionally filtered by states and
  target.
- `publish.list`: recent persisted publish jobs, optionally filtered by states
  and target.

No filter means “recent”. `states=["running"]` and `states=["failed"]` provide
the other two required views; multiple states use OR semantics. These tools
read the service's existing JSON job store; they do not infer liveness, trigger
work, join build to publish, or query test state.

### Portal/Gateway Seam

Each service now exposes five tools by adding `build.log` or `publish.log`.
`build.start` and `publish.start` accept an optional `request_id` matching
`[A-Za-z0-9][A-Za-z0-9._:-]{0,127}`. Omission preserves legacy
non-idempotent behavior; explicit empty input is invalid. The Gateway uses
`<pipeline_run_id>:build` and `<pipeline_run_id>:publish`. The service persists
the key, a SHA-256 digest of normalized input, and an exact input snapshot in
the job record before returning success. A repeated key and digest returns the
existing job, including after restart; a changed digest returns
`idempotency_conflict` before the single-concurrency busy check.

Log tools accept only `job_id`, optional raw byte offset `after`, and optional
`limit_bytes` from 1 through 262144. The job store derives the path, rejects
unknown jobs, missing logs, escaping paths, and invalid offsets, and returns
`text`, `next_after`, `eof`, and `truncated`. Durable logs remain redacted;
partial first or last lines at a byte boundary are conservatively hidden. Log
content is evidence and never drives state or stage.

Build and publish artifact results include producer service/job identity,
absolute path, byte size, SHA-256, and content type. Publish still requires an
explicit artifact path, SHA-256, and version and never selects a latest build.

### MVP Scope

The publish milestone proves one complete local macOS release path:

1. An agent reads a succeeded build through `build.artifact`.
2. The agent calls `publish.start` with the returned path and SHA-256 plus a
   release version.
3. `publish-service` validates the source artifact against an allowed root,
   copies it into a job-local workspace, and confirms its SHA-256.
4. The `macos-developer-id` plugin extracts exactly one `.app`.
5. It signs the app with a Developer ID identity from Keychain.
6. It notarizes a submission zip with `notarytool` using a credential profile
   from Keychain.
7. It staples and validates the notarization ticket.
8. It verifies Gatekeeper assessment and creates the final `.app` zip.
9. `publish-service` stores the final zip atomically, computes SHA-256, and
   exposes it through `publish.artifact`.

The default automated acceptance uses a deterministic app-zip fixture and
injected fake Apple command executables. That proves orchestration, command
shape, error handling, state transitions, and security. It does not prove a real
Apple certificate or notary decision. A separately gated real acceptance runs
only when Keychain credentials are supplied.

### Explicit Non-Goals

- No build execution/plugin changes or artifact-store migration beyond the
  explicit producer metadata required by the Portal seam.
- No shared Go package for jobs, MCP, redaction, or artifact stores.
- No App Store Connect app upload, Google Play upload, or Web deployment.
- No iOS, Android, or Web placeholder plugins.
- No DMG, auto-update feed, release channels, rollback, approval workflow, or
  release database.
- No queue, multi-jobs, distributed publish workers, RPC, or remote artifact
  download.
- No UI, database, Docker, or public MCP binding.
- No automatic build or publish trigger, test-service integration, Registry,
  Agent polling loop, or cross-service job database.
- No rewriting of `CFBundleShortVersionString`; `version` is a release record
  and filename input only.

## Architecture

### Service and Ownership Boundaries

| Area | Owner | Responsibility | Must not own |
|---|---|---|---|
| `build-service` | Existing build service | Git fetch, build jobs, build plugins, build artifact store, `build.*` MCP | Signing, notarization, publish records |
| `publish-service` core | New publish service | Source artifact validation, publish jobs, plugin orchestration, final artifact store, `publish.*` MCP | Developer ID, Apple notarization, `.app`, `.dmg`, target-specific tooling |
| `macos-developer-id` plugin | Concrete publish plugin | App extraction, codesign, notarytool, stapling, Gatekeeper checks, final zip | Job persistence, MCP protocol, final artifact path ownership |
| Shared handoff | Cross-service contract | Absolute build artifact path + lowercase SHA-256; size is derived during intake | Go implementation types, a size input, or direct filesystem assumptions inside the other service |

The artifact path is a deployment convention, not a shared code dependency.
`publish-service` uses an explicit allowlist of readable artifact roots. It
copies the source into its own workspace before the plugin sees it.

### No Shared Go Layer in MVP

`publish-service` gets its own job model, job store, artifact store, secure
writer, MCP facade, plugin registry, and startup assembly. We do not add a
`cd-platform/shared` module.

Reasons:

1. Build and publish jobs have different schemas, stages, error codes, IDs, and
   MCP inputs. A shared job contract would collect the union of both domains.
2. Atomic JSON writing looks similar but is not yet the same stable contract.
   It is small enough to implement explicitly in each service.
3. The user-visible MCP contracts differ. Sharing an implementation would still
   not share the tool surface.
4. A premature shared package makes independent service builds harder and
   couples future changes across two service owners.

Flip condition for extraction: at least two services need the same stable
contract, extraction removes repeated correctness-critical logic, and both
services can test one versioned package. That condition is not present in the
first publish implementation.

### Dependency Direction

```text
cmd/publish-service
  -> internal/app
  -> internal/mcpfacade
  -> internal/publish
  -> internal/publishtarget
  -> internal/sourceartifact
  -> internal/artifact
  -> internal/jobstore
  -> internal/secure

internal/plugins/macosdeveloper
  -> internal/publishtarget
```

`internal/publish`, `internal/publishtarget`, `internal/sourceartifact`,
`internal/artifact`, `internal/jobstore`, and `internal/mcpfacade` must not
import any `internal/plugins/*` package. Only `cmd/publish-service/main.go`
assembles the concrete plugin.

### Directory Structure

```text
cd-platform/
  docs/spec/cd-platform/
    requirements.md
    design.md
    tasks.md
  build-service/                  # accepted baseline, unchanged
  publish-service/
    cmd/publish-service/main.go
    configs/
      macos-developer-id.json
    fixtures/
      sample-app-artifact/
    internal/
      app/                        # runtime config and target loading
      publishtarget/              # target, plugin interface, registry
      publish/                    # generic job lifecycle and orchestration
      sourceartifact/             # allowed-root intake, copy, hash verification
      artifact/                   # final local artifact store
      jobstore/                   # publish job JSON persistence
      mcpfacade/                  # five MCP tools after v1.3 implementation
      secure/                     # env allowlist and redacting writer
      plugins/macosdeveloper/     # first concrete publish plugin
    go.mod
    go.sum
    README.md
```

`publish-service` is an independent Go module. It does not import
`build-service/internal/*`.

## Components and Interfaces

### Publish Plugin Contract

```go
package publishtarget

type Plugin interface {
    ID() string
    Validate(settings json.RawMessage) error
    Publish(ctx context.Context, request PublishRequest) (ArtifactCandidate, error)
}

type SourceArtifact struct {
    Name      string
    Path      string
    SizeBytes int64
    SHA256    string
}

type PublishRequest struct {
    TargetID       string
    Version        string
    SourceArtifact SourceArtifact
    Workspace      string
    Settings       json.RawMessage
    Log            io.Writer
    Env            []string
}

type ArtifactCandidate struct {
    Path        string
    FileName    string
    ContentType string
}
```

The core knows only that a plugin consumed a verified local artifact and
returned a contained candidate. It does not know what signing, notarization,
extension, or distribution format the plugin used.

### Publish Target Contract

```go
type Target struct {
    ID       string          `json:"id"`
    Plugin   string          `json:"plugin"`
    Settings json.RawMessage `json:"settings"`
}
```

Example active configuration:

```json
{
  "id": "macos-developer-id",
  "plugin": "macos-developer-id",
  "settings": {
    "input_format": "app_zip",
    "distribution_format": "zip",
    "output_dir": "dist",
    "signing_identity_env": "PUBLISH_CODESIGN_IDENTITY",
    "notary_profile_env": "PUBLISH_NOTARY_KEYCHAIN_PROFILE"
  }
}
```

The config loader validates only generic fields and opaque JSON. The concrete
plugin strictly decodes settings, rejects unknown fields, validates environment
variable names, and enforces containment of `output_dir`.

### Publish Job

```json
{
  "version": 1,
  "job_id": "publish-...",
  "target_id": "macos-developer-id",
  "plugin_id": "macos-developer-id",
  "release_version": "1.1.0",
  "state": "running",
  "stage": "publishing",
  "created_at": "2026-10-31T10:00:00Z",
  "started_at": "2026-10-31T10:00:00Z",
  "finished_at": null,
  "source_artifact": {
    "name": "PolyforgeElectronSample-macos.zip",
    "path": "/absolute/data/jobs/publish-.../workspace/input/PolyforgeElectronSample-macos.zip",
    "size_bytes": 121032425,
    "sha256": "983c3f3d..."
  },
  "published_artifact": null,
  "error": null
}
```

`source_artifact.path` in the job record points to the job-local snapshot, not
the caller's original path. The original path may appear only in a request log
line if needed for diagnosis and contains no secret.

### Publish Core Orchestration

The service constructor receives target catalog, job repository, source
artifact verifier, plugin resolver, final artifact store, timeout, clock, and
ID generator. No concrete plugin is a constructor dependency.

`Start` sequence:

1. Resolve `target_id`.
2. Validate `version` and source SHA-256 shape.
3. Under the single-job mutex, reject a second start with `publish_busy`.
4. Generate `publish-<random>` and persist `running/verifying_artifact`.
5. Return the job immediately.
6. In the background, copy and hash the source artifact into the job workspace.
7. Reject a missing root, symlink escape, regular-file violation, empty file,
   or checksum mismatch with `source_artifact_invalid`.
8. Persist source metadata and stage `publishing`.
9. Resolve the plugin and call `Publish` with the verified snapshot, sanitized
   environment, and redacting log writer.
10. Persist stage `storing_artifact`.
11. Copy the plugin candidate into the final artifact store atomically.
12. Verify the stored file's size and SHA-256.
13. Persist `succeeded/finished` with final artifact metadata.
14. Release the active job. On failure, persist a redacted terminal error and
    release it.

There is no automatic retry and no queue.

### State Machine

```mermaid
stateDiagram-v2
    [*] --> running: publish.start
    running --> succeeded: signed, notarized, stored artifact
    running --> failed: verification/plugin/store error
    running --> interrupted: service restart
    succeeded --> [*]
    failed --> [*]
    interrupted --> [*]
```

Stages:

```text
verifying_artifact -> publishing -> storing_artifact -> finished
```

Stages remain platform-neutral. The macOS plugin writes detailed signing,
notarization, and packaging progress into `publish.log`; the generic core does
not add plugin-specific stage values.

### Job Store

Data layout:

```text
$PUBLISH_SERVICE_DATA_DIR/
  jobs/
    publish-.../
      job.json
      publish.log
      workspace/
        input/
        work/
        output/
  artifacts/
    publish-.../
      <distributable>.zip
```

`job.json` is written to a uniquely named temp file in the job directory,
chmodded to `0600`, flushed, closed, and renamed. `publish-` IDs are validated
against a strict pattern before path construction.

On startup, all persisted `running` jobs become `interrupted` with a stable
message and finish time. Recovery also sets `updated_at` to that recovery time
before MCP binds. Terminal jobs remain unchanged. The service supports one
process per data directory.

New records set `updated_at=created_at`. A save compares persisted content while
excluding `updated_at`: changed content receives the UTC persistence time, while
an otherwise identical save performs no rewrite and does not refresh the time.
Timestamps are UTC RFC 3339 values. A legacy record without `updated_at` is
projected in memory using `finished_at`, otherwise `started_at`, otherwise
`created_at`; reads do not rewrite legacy records.

Both stores already expose `List`. The read-only service query takes one scan
snapshot, then filters, sorts, and limits healthy items. Invalid-ID directories
are not jobs and are ignored. A valid job-ID directory with a missing,
unreadable, undecodable, ID-mismatched, unknown-state/stage, or zero-`created_at`
record produces a safe `corrupt_job_record` issue; it does not hide healthy
items. Issues contain the expected job ID and record path when determinable,
never raw corrupt content, and sort by job ID then path ascending.

Failure to read or completely enumerate the data root prevents a trustworthy
snapshot and returns `internal` without items. Startup recovery remains stricter:
any corrupt valid-ID record prevents MCP from binding, so no persisted
`running` state is presented without recovery.

### Source Artifact Intake

Runtime configuration provides one or more allowed artifact roots using
`os.PathListSeparator`. The caller path must be absolute. The verifier:

1. Resolves the root and source through `filepath.EvalSymlinks`.
2. Requires the resolved source to be contained by a resolved root.
3. Requires a non-empty regular file.
4. Streams the source into the job-local input path while computing size and
   SHA-256.
5. Rejects any checksum mismatch and deletes the partial copy.

This converts an external path into a private job snapshot and removes a
post-validation TOCTOU gap before the plugin runs.

### Final Artifact Store

The generic store accepts a candidate only when:

- It is inside the job workspace after symlink resolution.
- It is a non-empty regular file.
- Its filename is a basename with no path separators.

The store copies it to `$DATA/artifacts/<job-id>/`, computes size and SHA-256
while copying, fsyncs, renames into place, and verifies the stored file.
`Resolve` rejects a path outside that job's artifact directory or any metadata
mismatch.

The interface is local-first:

```go
type Store interface {
    Put(ctx context.Context, jobID string, candidate publishtarget.ArtifactCandidate) (PublishedArtifact, error)
    Resolve(jobID string, artifact PublishedArtifact) error
}
```

A future object store can replace this implementation without changing the
plugin contract or MCP tools.

## macOS Developer ID Plugin

### Toolchain

The concrete plugin runs on macOS and uses only system tools:

| Tool | Purpose |
|---|---|
| `ditto` | Safe extraction and bundle-preserving zip creation |
| `plutil` | Read `CFBundleExecutable` from `Info.plist` |
| `codesign` | Developer ID signing and signature verification |
| `xcrun notarytool` | Apple notarization submission and result |
| `xcrun stapler` | Staple and validate the notarization ticket |
| `spctl` | Gatekeeper assessment |

No npm package is added to `publish-service`. The plugin consumes the built
artifact, not source code.

### Identity and Notary Credentials

Security takes priority over accepting raw API-key material in service input.
The MVP uses two non-secret environment references:

- `PUBLISH_CODESIGN_IDENTITY`: the Keychain identity name used by `codesign`.
- `PUBLISH_NOTARY_KEYCHAIN_PROFILE`: the profile name created by
  `xcrun notarytool store-credentials`.

The Developer ID certificate/private key and the notarization credential stay
in macOS Keychain. The service never reads certificate bytes or App Store
Connect private-key bytes. The profile and identity names are not secrets and
may appear in the child argv. Secret content never does.

This is a deliberate interpretation of “Apple API key goes through environment
variables”: the environment identifies the Keychain-backed credential rather
than carrying private-key bytes into the service. Passing raw API-key content
through env would still require materializing it to a file for `notarytool`;
that would violate the stronger no-secret-file boundary. Architecture approval
is required for this Keychain decision.

### Plugin Execution

`Publish` performs this sequence with argv-only commands:

1. Strictly decode settings and require `input_format=app_zip`,
   `distribution_format=zip`.
2. Resolve and validate the sanitized environment names.
3. Extract the source zip into `workspace/work/extracted` with `ditto -x -k`.
4. Find exactly one `.app` bundle and verify `Info.plist` and the executable
   named by `CFBundleExecutable`.
5. Run:

   ```text
   codesign --force --deep --options runtime --timestamp \
     --sign <identity> <app>
   codesign --verify --deep --strict --verbose=2 <app>
   ```

6. Create a notarization zip with:

   ```text
   ditto -c -k --keepParent <app> <workspace>/work/notarization.zip
   ```

7. Submit and wait:

   ```text
   xcrun notarytool submit <notarization.zip> --wait \
     --keychain-profile <profile> --output-format json
   ```

8. Parse the JSON result and require `status=Accepted`; record the submission
   ID but never any credential value.
9. Staple and validate:

   ```text
   xcrun stapler staple <app>
   xcrun stapler validate <app>
   ```

10. Gatekeeper assessment:

    ```text
    spctl --assess --type execute --verbose=4 <app>
    ```

11. Create the final zip with:

    ```text
    ditto -c -k --keepParent <app> <workspace>/output/<safe-name>.zip
    ```

12. Return the contained output candidate to the core.

The first implementation uses `codesign --deep` for the Electron bundle because
it is the smallest path that exercises real Developer ID signing without adding
an Electron-specific signing package. It must still be proven by real
credential acceptance. If real notarization/runtime testing exposes entitlement
or nested-code issues, the next increment replaces only the signing step with
inside-out signing or `@electron/osx-sign`; the platform core and MCP contract
remain unchanged. This follow-up dependency is not approved or installed in
MVP.

### Child Process Environment

The plugin does not pass `os.Environ()` to child processes. It builds a minimal
allowlist such as `HOME`, `PATH`, `TMPDIR`, `LANG`, `LC_ALL`, `USER`, and
`LOGNAME`, then strips any key containing token, secret, password, API-key,
certificate, npm, GitLab, or Apple credential markers. The identity and profile
values are passed only as explicit, non-secret argv values.

`codesign` and `notarytool` access credentials through Keychain. No child
process receives an Apple password, private key, API key, or session token.

### Output Naming

The final basename is derived from the validated app bundle name and validated
release version:

```text
<app-bundle-stem>-<version>-macos.zip
```

Version accepts a bounded safe character set. The plugin never accepts a
caller-supplied path for the final file. The core independently validates the
returned candidate's filename and containment.

## MCP Contract

The server uses `github.com/modelcontextprotocol/go-sdk v1.8.0` and serves
streamable HTTP at `http://127.0.0.1:8911/mcp`.

`build-service` remains at `http://127.0.0.1:8910/mcp`. v1.3 adds one log tool
to each service, so build and publish expose five tools each.

### `build.list` and `publish.list`

Both tools use the same query envelope:

```json
{
  "states": ["running", "failed"],
  "target_id": "macos-electron",
  "limit": 20
}
```

All fields are optional. When present, `states` is a non-empty, duplicate-free
array of `running`, `succeeded`, `failed`, or `interrupted`; an item matches any
listed state. `target_id` is an exact historical-value filter and is not checked
against the current target catalog. `limit` defaults to 20 and accepts 1
through 100. This matches the cross-domain `test.list` query semantics.

The service calls its existing job-store `List` once, applies exact filters,
sorts by `(updated_at, created_at, job_id)` descending, and applies `limit`
last. The response is:

```json
{
  "items": [],
  "has_more": false,
  "issues": []
}
```

Each item is the corresponding service's status output, including the new
`updated_at`. Build items carry requested ref, resolved commit, and build
artifact metadata when present. Publish items carry release version, source
artifact metadata, and published artifact metadata when present. This reuses
one projection per service rather than creating a second summary model.

`has_more` means only that healthy matches were truncated by `limit`; issues do
not affect it. Issues describe the complete scan and are not hidden by state or
target filters. Each corrupt valid-ID record becomes:

```json
{
  "code": "corrupt_job_record",
  "job_id": "job-...",
  "path": "/absolute/data/jobs/job-.../job.json"
}
```

Healthy items also contain `evidence_refs`. Only existing regular files inside
the service-owned job/workspace/artifact roots after path resolution are
included: the job record, the build/publish log, and any source or final
artifact paths recorded by the job. Refs use `{ "kind", "path" }`, with kind
values `job_record`, `log`, or `artifact`; ordering is that kind order followed
by path ascending. A missing, escaping, or non-regular log/artifact is omitted,
not promoted to a corruption issue.

The two tools are read-only and idempotent. Apart from checking evidence-path
existence, they do not rehash/read artifact content or probe Git, GitLab, child
processes, Apple, or test-service state. `build.artifact` and
`publish.artifact` remain the reads that validate stored-file integrity. A
recorded publish success from the fake Apple runner remains fake-toolchain
evidence, never proof of Developer ID signing or Apple notarization.

### `publish.start`

Input:

```json
{
  "target_id": "macos-developer-id",
  "artifact_path": "/absolute/path/to/PolyforgeElectronSample-macos.zip",
  "artifact_sha256": "983c3f3d9136017343e13384857e58240e6950669d3417b8e3837ce1c3396e00",
  "version": "1.1.0"
}
```

Output:

```json
{
  "job_id": "publish-...",
  "state": "running",
  "created_at": "2026-10-31T10:00:00Z"
}
```

Without `request_id`, each accepted request creates one job. With a valid
`request_id`, retries use the persisted normalized-input digest and return the
same job; changed input returns `idempotency_conflict`.

### `publish.status`

Input:

```json
{"job_id": "publish-..."}
```

Output includes target, plugin, release version, state, stage, source artifact
metadata, timestamps including `updated_at`, redacted error, and published
artifact metadata when available. `build.status` gains the same `updated_at`
field. Both changes are additive. Read-only and idempotent.

### `publish.artifact`

Input:

```json
{"job_id": "publish-..."}
```

Success output:

```json
{
  "name": "PolyforgeElectronSample-1.1.0-macos.zip",
  "path": "/absolute/data/artifacts/publish-.../PolyforgeElectronSample-1.1.0-macos.zip",
  "size_bytes": 98765432,
  "sha256": "...",
  "content_type": "application/zip",
  "version": "1.1.0"
}
```

Only a succeeded job with a verified stored file can return this result.

## Error Handling

| Error code | Scenario | MCP behavior |
|---|---|---|
| `invalid_argument` | Missing or malformed version/path/SHA/job ID | error with safe message |
| `invalid_target` | Target is not configured | error |
| `idempotency_conflict` | Reused request ID with different normalized input | error |
| `publish_busy` | Another publish job is running | error with `active_job_id` |
| `job_not_found` | Unknown publish job | error |
| `log_not_ready` | Job exists but its durable log is not ready | error |
| `invalid_log_offset` | Negative or beyond-EOF log offset | error |
| `source_artifact_invalid` | Missing, outside allowed roots, not regular, empty, or SHA mismatch | error before plugin |
| `artifact_not_ready` | Job not succeeded or final file unavailable | error |
| `prerequisite_missing` | Apple tool, identity, or Keychain profile unavailable | error or startup error |
| `publish_failed` | Signing, notarization, stapling, packaging, or storage failed | error with safe message |
| `internal` | Unclassified internal failure | generic safe error |

Notary rejection is `publish_failed`. The job log may record the submission ID
and Apple status, but not credentials or raw environment. No stack traces,
secret values, or full command environments enter MCP results or job JSON.

## Runtime Configuration

| Variable | Default | Purpose |
|---|---|---|
| `PUBLISH_SERVICE_MCP_ADDR` | `127.0.0.1:8911` | Loopback MCP address |
| `PUBLISH_SERVICE_DATA_DIR` | `../../.mako/publish-service` | Jobs, workspaces, final artifacts |
| `PUBLISH_SERVICE_TARGETS_DIR` | `./configs` | Publish target JSON directory |
| `PUBLISH_SERVICE_ARTIFACT_ROOTS` | `../../.mako/build-service/artifacts` | Path-list of readable build artifact roots |
| `PUBLISH_SERVICE_MAX_PUBLISH_SECONDS` | `3600` | End-to-end publish timeout |

The target settings identify the signing identity and notary profile environment
variables. The corresponding values are non-secret Keychain references. If an
identity or profile is missing, the job fails with `prerequisite_missing`.

The MCP address must be loopback by default. Binding non-loopback is outside
this spec and requires separate threat-model review.

## Dependencies and Reproducibility

| Dependency | Pinned version / source | Reason |
|---|---|---|
| Go | `1.27.3` | Existing polyforge Go baseline |
| `github.com/modelcontextprotocol/go-sdk` | `v1.8.0` | MCP streamable HTTP and typed tools |
| `pgregory.net/rapid` | `v1.3.0` | Property-based tests |
| `codesign` | macOS system | Developer ID signing and verification |
| `xcrun notarytool` | macOS system, verified `1.1.2 (41)` on current host | Apple notarization |
| `xcrun stapler` | macOS system | Staple and validate ticket |
| `ditto` | macOS system | Bundle-preserving archive operations |
| `plutil` | macOS system | Read bundle executable name |
| `spctl` | macOS system | Gatekeeper assessment |

No new system dependency needs installation on the current host. No global npm
package is required. The only new Go module dependency for the new service is
the already approved rapid version for property tests; the MCP SDK revision
matches `build-service`.

## Correctness Properties

### Property 1: Publish core zero plugin knowledge

```text
publish_core_packages ∩ concrete_plugin_packages = ∅
```

The structural test scans imports and core source for concrete publishing
knowledge, and verifies that `cmd/publish-service/main.go` is the only assembly
point.

### Property 2: Source artifact integrity

```text
plugin_invoked
  ⟹ source_copy.sha256 == requested.sha256
    ∧ source_copy.size > 0
    ∧ source_copy is inside the publish job workspace
```

Property-based tests generate arbitrary paths, checksum strings, and file
contents; invalid or escaping paths must never reach the plugin.

### Property 3: Final artifact integrity

```text
job.state == succeeded
  ⟹ final_artifact.path exists
    ∧ final_artifact.size == file_size(final_artifact.path)
    ∧ final_artifact.sha256 == sha256(final_artifact.path)
```

### Property 4: Single publish concurrency

```text
∀ t: count(job.state == running, t) ≤ 1
```

Concurrent start tests prove exactly one job is created.

### Property 5: Secret non-disclosure

For every sentinel secret in the test environment:

```text
secret ∉ job_json
  ∧ secret ∉ publish_log
  ∧ secret ∉ child_argv
  ∧ secret ∉ MCP_result
  ∧ secret ∉ error
```

The test covers Source-type sentinels and Apple credential sentinels. Keychain
identity/profile references are non-secret and are tested separately from raw
credential values.

### Property 6: Terminal stability

```text
state ∈ {succeeded, failed, interrupted}
  ⟹ no later state change
```

## Testing Strategy

### Unit and Property Tests

- Strict target JSON parsing, unknown fields, duplicate IDs, and plugin
  validation.
- Plugin registry duplicate and unregistered-ID behavior.
- Source artifact path containment, symlink escape, non-regular file, empty
  file, and arbitrary SHA mismatch using rapid.
- Job state transitions, single concurrency, terminal stability, atomic JSON,
  and restart recovery.
- Final artifact copy, atomic rename, size, SHA-256, and candidate containment.
- macOS settings validation, output containment, safe version validation, and
  final name derivation.
- Fake command runner command sequence for extraction, codesign, notarytool,
  stapler, spctl, and final zip.
- Missing identity/profile and malformed notary JSON returning
  `prerequisite_missing` or `publish_failed`.
- Redaction across streamed log chunks and generated sentinel secrets.
- MCP `tools/list` exactly five tools per service, input/output DTOs,
  annotations, and error mappings.
- Deterministic multi-state filtering, total ordering, limit/`has_more`,
  idempotent-save timestamps, legacy fallback, evidence refs, partial success
  with sorted corruption issues, and fail-closed startup recovery.

### Default Integration Test

1. Build a small deterministic local app-zip fixture with one `.app`,
   `Info.plist`, and executable shape.
2. Provide fake `ditto`, `codesign`, `xcrun`, `plutil`, and `spctl` executables
   through an injected command-runner test seam.
3. Start real `publish-service` with a temporary data root and allowed artifact
   root.
4. Call `publish.start` through a real MCP streamable HTTP client.
5. Poll `publish.status` to `succeeded`.
6. Call `publish.artifact` and verify final zip exists and its size and SHA-256
   match metadata.
7. Assert exact fake-tool call order and that no sentinel secret appeared in
   argv, job JSON, log, or MCP output.

This test is labeled “fake Apple toolchain orchestration verified”. It must not
claim Developer ID signing or Apple notarization success.

### Real Apple Acceptance

The gated test runs only when explicitly enabled and Keychain contains the
required identity/profile. It consumes a real unsigned Electron build fixture
or a supplied local build artifact, performs the complete chain, and verifies
the generated final zip. It records:

- publish job ID and release version
- source artifact path, size, SHA-256
- final artifact path, size, SHA-256
- `codesign --verify` result
- notary submission ID and `Accepted` status
- stapler and Gatekeeper results

If credentials are not configured, the test is skipped and the report states
“签名公证链路代码就绪、真实证书验证待配置”.

### Cross-Service Acceptance

The CD acceptance sequence is:

1. Run `go test ./...` and `go vet ./...` in `build-service`.
2. Run `go test ./...` and `go vet ./...` in `publish-service`.
3. Run Property 1 independently in `publish-service`.
4. Run Property 5 independently in `publish-service`.
5. Use the build-service local Git fixture to produce an app zip.
6. Feed its path and SHA-256 into the default fake-Apple publish integration.
7. If Real Apple credentials are present, run the gated real acceptance and
   report both results separately.
8. Clearly separate real GitLab presence from local Git fixture verification.

## Future Seams

### New Publish Target

Add a concrete plugin package, plugin validation, startup assembly, target JSON,
and target-specific tests. Keep the source artifact verifier, artifact store,
and five MCP tool names unchanged. A target ID represents a release channel
and platform, never a new MCP tool.

### Release Catalog

The persisted Publish_Job already carries target, plugin, release version,
source artifact metadata, final artifact metadata, timestamps, and terminal
state. A future release catalog can index those records without changing
plugins. The MVP does not implement uniqueness, promotion, rollback, or a
database.

### Object Storage

Replace `artifact.Store` with an object-store implementation when artifacts must
be shared across machines or access-controlled. Keep local paths and SHA-256 as
the handoff shape until the remote-download contract is separately designed.

### Distributed CD

Queue and worker coordination enter only after a measured single-mac bottleneck
or a genuinely different host is required. The first split would add
node/lease/queue semantics around the existing publish job, not change plugin
contracts or MCP tool names.

## Leader Integration Boundary

`cd-platform` owns only `build.*`, `publish.*`, and their job models. The first
Leader mainline uses a cross-domain Skill to call `build.list`, `publish.list`,
and the separate test fact source directly. This milestone does not add a
Gateway projection service or define a unified Gateway tool/schema. Any future
projection requires a separate architecture decision.
