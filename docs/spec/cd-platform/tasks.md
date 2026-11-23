# Implementation Plan: cd-platform publish-service

## Overview

Implement `publish-service` as an independent sibling of the accepted
`build-service`. First establish the generic publish kernel and security
contract, then add the macOS Developer ID plugin and MCP integration. A fake
Apple toolchain proves orchestration by default; a separately gated acceptance
proves real signing and notarization only when Keychain credentials exist.

The implementation gate is approval of all three spec files. No task starts
before that approval.

Tasks 1-16 record the completed v1.1 baseline. Task 17 is the unimplemented
v1.2 transaction and remains gated on a new architecture review.

## Tasks

- [x] 1. Create the independent publish-service skeleton
  - Create `publish-service/go.mod` with module
    `github.com/polyforge-kit/cd-platform/publish-service`
  - Pin Go `1.27.3`, MCP SDK `v1.8.0`, and rapid `v1.3.0`
  - Create `cmd/publish-service`, `configs/`, `fixtures/`, and the
    `internal/{app,publishtarget,publish,sourceartifact,artifact,jobstore,mcpfacade,secure,plugins/macosdeveloper}`
    directories
  - Add root-compatible ignore rules for runtime data, logs, artifact stores,
    test outputs, build binaries, and temporary fixture products
  - _Requirements: 1.1, 1.7, 13.1-13.7_

- [x] 2. Define the publish domain and strict target configuration
  - Define `Publish_Job`, state, stage, source/published artifact metadata,
    stable errors, timeout, and ID format
  - Implement strict generic target JSON decoding with duplicate-ID rejection
  - Keep `settings` opaque to platform core and delegate validation to plugins
  - Add `macos-developer-id` configuration with environment-reference fields
    and no secret values
  - Add unit tests for unknown fields, empty IDs, duplicate targets, invalid
    env names, absolute/escaping output paths, and unsafe versions
  - _Requirements: 3.1-3.8, 4.1-4.8, 6.3-6.9, 7.1-7.7_

- [x] 3. Implement plugin contract and registry
  - Define `publishtarget.Plugin`, `PublishRequest`, `SourceArtifact`, and
    `ArtifactCandidate`
  - Implement registry registration, duplicate rejection, and resolution
  - Add a prerequisite-checker optional interface for concrete tools
  - Add unit tests for duplicate IDs, missing plugins, and validation failures
  - Create the structural Property 1 test that rejects any concrete plugin
    import or concrete release-channel knowledge in platform core
  - _Requirements: 3.1-3.8, 13.7_

- [x] 4. Implement the publish job store
  - Persist one `job.json` per `publish-` job with `0600` permissions
  - Write temp file, sync, close, and rename atomically
  - Implement create, save, get, list, and concurrent safety
  - On startup, atomically change every persisted `running` job to
    `interrupted`
  - Reject malformed IDs, path traversal, mismatched records, and corruption
  - Test restart recovery, terminal stability, and concurrent reads/writes
  - _Requirements: 6.3-6.9, 7.1-7.7_

- [x] 5. Implement source artifact intake and validation
  - Validate absolute source path, configured allowed roots, symlink
    containment, regular file status, and non-empty content
  - Stream-copy the source into the job-local input directory while computing
    size and SHA-256
  - Compare with caller-provided checksum before plugin invocation
  - Remove partial copies on failure and never pass the original path to a
    plugin
  - Add rapid property tests for arbitrary invalid paths, escaping symlinks,
    checksum mismatches, and empty files
  - _Requirements: 2.1-2.4, 8.5, 10.10, 13.3_

- [x] 6. Implement the final local artifact store
  - Define the final artifact store interface
  - Accept only non-empty regular files inside the job workspace
  - Reject filenames containing path separators or parent traversal
  - Copy with a 0600 temp file, fsync, and atomic rename
  - Compute size and SHA-256 while copying and verify after rename
  - Return absolute path, basename, size, SHA-256, and content type
  - Test candidate containment, symlink escape, integrity mismatch, and
    canceled contexts
  - _Requirements: 2.7-2.8, 8.1-8.7_

- [x] 7. Implement publish core state machine and single concurrency
  - Implement `Start`, `Status`, `Artifact`, and `Wait`
  - Persist `running/verifying_artifact` before launching the background job
  - Enforce exactly one running publish job; return `publish_busy` with the
    active ID and do not queue
  - Advance through `publishing`, `storing_artifact`, and `finished`
  - Record target, plugin, version, source metadata, timestamps, errors, and
    final metadata
  - Release the active slot on every terminal path and never automatically
    retry
  - Add concurrent start, success, source failure, plugin failure, store
    failure, timeout, and terminal-state tests
  - _Requirements: 2.5-2.8, 6.1-6.9, 7.1-7.7_

- [x] 8. Implement secure env and redaction boundary
  - Add `secure.WithoutEnv`/allowlist helpers for child processes
  - Add a streaming redacting writer that handles boundary-split secrets
  - Remove Apple, token, secret, password, API-key, certificate, npm, GitLab,
    and Git credentials from child environments
  - Keep only non-secret Keychain identity/profile references in argv
  - Add unit tests with unique sentinel secrets across small writes
  - Add the independently named Property 5 test that searches job JSON, logs,
    argv, errors, MCP results, and artifact names
  - _Requirements: 10.1-10.10, 13.7_

- [x] 9. Implement the macOS Developer ID plugin
  - Strictly decode `input_format=app_zip`, `distribution_format=zip`,
    `output_dir`, `signing_identity_env`, and `notary_profile_env`
  - Detect system `ditto`, `plutil`, `codesign`, `xcrun`, and `spctl`
  - Extract with `ditto -x -k`; require exactly one `.app` bundle and validate
    `Info.plist` plus the declared executable
  - Sign with `codesign --force --deep --options runtime --timestamp` using the
    configured Keychain identity
  - Verify with `codesign --verify --deep --strict`
  - Create submission zip, run `xcrun notarytool submit --wait
    --keychain-profile ... --output-format json`, parse JSON, and require
    `Accepted`
  - Staple and validate with `xcrun stapler`, assess with `spctl`, and create
    the final `.app` zip with `ditto`
  - Write every command result to the redacted publish log and fail rather than
    skip signing or notarization when credentials are absent
  - Add tests for missing prerequisites, rejected notarization, malformed JSON,
    path escapes, non-app content, and final naming
  - _Requirements: 4.4-4.8, 5.1-5.12, 10.1-10.10, 13.4-13.5_

- [x] 10. Implement the MCP facade
  - Use go-sdk `v1.8.0` to register exactly `publish.start`,
    `publish.status`, and `publish.artifact`
  - Define typed input/output DTOs with JSON schema annotations
  - Mark `publish.start` non-idempotent and the two reads read-only/idempotent
  - Map all stable error codes without leaking implementation details
  - Add `tools/list` tests asserting exactly three tool names
  - Add a real streamable HTTP MCP client integration test for all three tools
  - _Requirements: 9.1-9.10, 10.9-10.10_

- [x] 11. Implement startup assembly and loopback runtime
  - `main.go` loads runtime config and strict targets
  - Register only `macosdeveloper.New()` in the concrete assembly point
  - Resolve and validate targets; reject unregistered plugins
  - Recover persisted running jobs before serving MCP
  - Start streamable HTTP MCP on `127.0.0.1:8911`
  - Use timeout, signal shutdown, and wait for active publish completion where
    safe
  - Add tests for loopback validation, data/target directories, allowed roots,
    and missing prerequisites
  - _Requirements: 3.4-3.8, 6.6, 9.1, 10.1, 13.1-13.7_

- [x] 12. Build deterministic app-zip fixture and fake Apple toolchain
  - Add a minimal fixture archive containing exactly one `.app`,
    `Info.plist`, and an executable-shaped file
  - Add test-only fake `ditto`, `plutil`, `codesign`, `xcrun`, and `spctl`
    executables or an equivalent injected command runner
  - Fake output must model successful signing, accepted notarization JSON,
    successful stapling/assessment, and final zip creation
  - Add failure variants for rejected notarization, nonzero codesign, missing
    ticket, and malformed JSON
  - Ensure fixture files are generated or small enough to commit; do not commit
    generated `.app`, `.zip`, or large binary products
  - _Requirements: 5.1-5.12, 11.1-11.3_

- [x] 13. Add cross-service acceptance with build-service output
  - Run the local build-service Electron fixture and get a real app zip path
    plus SHA-256 through `build.artifact`
  - Submit those values to the default fake-Apple publish integration
  - Verify `publish.status` reaches `succeeded` and `publish.artifact` returns
    the final file with matching size and SHA-256
  - Verify a wrong SHA fails with `source_artifact_invalid`
  - Report local Git fixture verification separately from real GitLab
  - _Requirements: 1.1-1.7, 2.1-2.8, 11.7_

- [x] 14. Add credential-gated Real Apple Acceptance
  - Add an opt-in test flag and require the configured identity/profile env
    references to be present
  - Skip cleanly when credentials are absent and label the result honestly
  - When enabled, run the complete real signing, notarization, stapling,
    Gatekeeper, and packaging chain
  - Verify final artifact path, size, SHA-256, signature, notary submission ID,
    accepted status, stapler result, and Gatekeeper result
  - Never print or persist certificate material, API key content, passwords, or
    Keychain secrets
  - _Requirements: 10.1-10.10, 11.4-11.6_
  - _Acceptance status: the credential-gated path is implemented and safely
    skipped on this host because no valid Developer ID identity is configured;
    real Apple signing and notarization remain unverified._

- [x] 15. Update documentation and runtime examples
  - Write `publish-service/README.md` with prerequisites, run command, data
    layout, config shape, environment reference variables, MCP endpoint, and
    all three tool examples
  - Document the build artifact to publish handoff and the artifact-root
    allowlist
  - Document Keychain provisioning commands without storing secret values
  - Document fake-Apple verification versus real Apple acceptance boundaries
  - Document unregistered ios/android/web targets, DMG, upload, queues, and
    distributed workers as deferred
  - _Requirements: 4.1-4.8, 9.1-9.10, 11.1-11.7, 12.1-12.9_

- [x] 16. Final self-review and architecture report
  - Run `go test ./... -count=1` and `go vet ./...` in both service modules
  - Run `TestProperty1PublishCoreHasNoConcretePluginKnowledge` independently
  - Run `TestProperty5PublishSecretsNeverPersistedOrPassedToChild` independently
  - Run the default fake-Apple MCP integration and record exact tool results
  - If credentials exist, run Real Apple Acceptance and record all evidence;
    otherwise explicitly report the skipped gate
  - Record build artifact job/path/size/SHA-256 and final publish job/path/
    size/SHA-256
  - Verify no generated runtime data, app, dmg, zip, node_modules, or secrets
    are staged for commit
  - Report separately: local Git fixture, real GitLab, fake Apple toolchain,
    real Developer ID signing, real notarization, and cross-service integration
  - _Requirements: 1.1-1.7, 2.1-2.8, 10.1-10.10, 11.1-11.7, 13.1-13.8_

- [x] 17. Add read-only build and publish job discovery after spec approval
  - Add `updated_at` to both job models and status outputs, with no refresh on
    identical saves, deterministic legacy fallback, and restart recovery
  - Reuse each existing job-store `List` through a service query that applies
    `states` OR filtering, exact target filtering, total ordering, limit, and
    precise `has_more`
  - Expose `build.list` and `publish.list` as read-only, idempotent MCP tools;
    preserve all start behavior
  - Return healthy `items` plus stable sorted `corrupt_job_record` issues and
    existing-file `evidence_refs`; reserve `internal` for untrustworthy scans
  - Keep startup fail-closed during interrupted-job recovery
  - Test recent/running/failed and multi-state queries, duplicate/empty states,
    tie ordering, bounds, idempotent saves, legacy records, corrupt records,
    scan failure, evidence refs, annotations, and commit/artifact evidence
  - After code implementation, update both service READMEs with implemented
    behavior and retain the fake-Apple versus real-Apple verification boundary
  - Do not implement until architecture approves the v1.2 spec transaction
  - _Requirements: 1.2, 9.2-9.11, 14.1-14.14_

- [x] 18. Implement the formal Portal/Gateway service seam
  - Add optional persisted `request_id` idempotency to build and publish start,
    with normalized input digests, exact input snapshots, restart recovery,
    conflicts, and structured busy `active_job_id`
  - Add owner-resolved bounded `build.log` and `publish.log` tools with stable
    errors, byte cursors, conservative boundary redaction, and no state parsing
  - Add explicit producer service/job identity to build and publish artifacts;
    keep publish input path, SHA-256, and version explicit
  - Add official MCP client schema/error tests, job-store recovery tests, and
    log offset, containment, EOF, truncation, and split-sensitive-line tests
  - Keep only `macos-electron` and `macos-developer-id`; do not add Gateway,
    scheduler, cancel, retry, queue, or real Apple execution
  - _Requirements: 15.1-15.8_
