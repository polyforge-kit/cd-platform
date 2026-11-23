# Requirements Document

## Introduction

`cd-platform` 是 polyforge 的本地 CD 平台仓库，包含两个平级服务：

- `build-service`：从 GitLab 或兼容 Git 的远端拉取源码，调用构建目标 plugin，产出可交付 artifact。
- `publish-service`：消费构建 artifact，调用发布目标 plugin，完成签名、公证、分发产物和版本记录。

本 Spec 覆盖 CD 平台现状与下一里程碑。`build-service` 与
`publish-service` 已实现并通过当前自动化验收；本次在不改变 start 行为的
前提下，增加按最近、运行中或失败状态发现 job 的只读事实入口。真实目标仍仅为
`macos-electron` 构建与 `macos-developer-id` 发布。整体闭环是：

```text
GitLab / local Git
  -> build-service
  -> macOS Electron app zip + SHA-256
  -> publish-service
  -> Developer ID signing
  -> Apple notarization
  -> ticket stapling
  -> distributable macOS app zip
  -> MCP publish.start / publish.status / publish.artifact
```

本 Spec 不是重构 `build-service` 的依据。两个服务在同一个 `cd-platform` 仓内独立运行、独立持有 job 与数据目录，并通过稳定的 artifact 元数据契约连接。

## Glossary

- **CD_Platform**：`cd-platform` 仓及其中的 `build-service`、`publish-service` 两个服务。
- **Build_Service**：现有构建服务，负责 Git 拉取、构建目标 plugin 调度、构建 artifact 保存和 `build.*` MCP 门面。
- **Publish_Service**：本次新增发布服务，负责任务编排、源 artifact 校验、发布目标 plugin 调度、发布 artifact 保存和 `publish.*` MCP 门面。
- **Publish_Platform_Core**：`publish-service` 的平台核，只处理通用 artifact 输入校验、任务生命周期、plugin 调度、最终 artifact 保存和 MCP 编排。
- **Publish_Target**：一份发布目标配置，声明发布能力使用哪个 plugin 及 plugin 设置。
- **Publish_Plugin**：某个发布目标的实现，负责解释自己的设置并调用对应发布工具链。
- **Publish_Job**：一次 `publish.start` 请求及其持久化状态。
- **Source_Artifact**：从 `build-service` 接收的构建产物路径与 SHA-256。
- **Published_Artifact**：发布成功后可由下游分发的产物，MVP 为已签名、已公证并已 staple 的 `.app` zip。
- **Artifact_Store**：`publish-service` 的本地最终产物存储。
- **Publish_Job_Store**：以本地 JSON 原子持久化 Publish_Job 的存储层。
- **MCP_Facade**：把 `publish-service` 能力暴露为 MCP tool 的薄壳。
- **Terminal_State**：`succeeded`、`failed`、`interrupted` 三种不再变化的 job 状态。
- **Keychain_Profile**：由 `xcrun notarytool store-credentials` 写入 macOS Keychain 的公证凭据引用。服务只持有 profile 名称，不持有 Apple API key 内容。
- **Real_Apple_Acceptance**：使用真实 Developer ID 证书和真实 Apple 公证凭据执行的门禁验收。

## Requirements

### Requirement 1: 保持已验收的 build-service 基线

**User Story:** 作为 polyforge 总架构，我想让新增发布能力建立在已验收构建服务之上，以便 CD 平台演进不破坏现有产物链路。

#### Acceptance Criteria

1. THE CD_Platform SHALL contain `build-service` and `publish-service` as sibling directories with independent Go modules and independent runtime data directories.
2. THE Build_Service SHALL retain its current accepted target `macos-electron` and the behavior of its existing `build.start`, `build.status`, and `build.artifact` MCP tools; read-only discovery SHALL be additive.
3. THE Build_Service SHALL continue to expose build artifact metadata containing absolute path, byte size, and SHA-256.
4. WHEN `publish-service` consumes a build result, THE Publish_Service SHALL depend only on the artifact path and SHA-256 contract, not on `build-service` internal Go packages or macOS build plugin types.
5. THE Publish_Service SHALL NOT require any source-code checkout or Git credential. It SHALL operate from the previously built artifact.
6. WHEN this milestone changes only `publish-service`, THE Build_Service behavior and tests SHALL remain unchanged.
7. THE CD_Platform SHALL keep `build-service` and `publish-service` runnable on the same Apple Silicon Mac on separate loopback MCP endpoints.

### Requirement 2: 完成 build artifact 到 publish artifact 的最小闭环

**User Story:** 作为使用 polyforge 的 agent，我想把一次构建结果交给发布服务完成 macOS 签名和公证，以便无需手工操作即可得到可分发的应用包。

#### Acceptance Criteria

1. THE Publish_Service SHALL accept `target_id`, absolute `artifact_path`, lowercase `artifact_sha256`, and non-empty `version` in a publish request.
2. THE Publish_Service SHALL verify that the source artifact exists, is a non-empty regular file, is inside a configured allowed artifact root, and matches the supplied SHA-256 before invoking a Publish_Plugin.
3. THE Publish_Service SHALL copy the verified source artifact into the new Publish_Job workspace before plugin execution, creating an immutable job-local snapshot.
4. WHEN source artifact validation fails, THE Publish_Service SHALL reject the request or fail the job with `source_artifact_invalid` and SHALL NOT invoke the Publish_Plugin.
5. THE first active Publish_Target SHALL be `macos-developer-id`, consuming a `.app` zip produced by `build-service`.
6. THE `macos-developer-id` Publish_Plugin SHALL sign with Developer ID Application identity, notarize with Apple, staple the ticket, verify the signature and assessment, and produce one distributable `.app` zip.
7. WHEN all plugin steps succeed, THE Publish_Service SHALL store the final artifact and return its absolute path, byte size, SHA-256, content type, and release version.
8. THE Publish_Service SHALL NOT mark a job `succeeded` until the final artifact metadata has been persisted and its file integrity has been rechecked.

### Requirement 3: Publish_Platform_Core 与 Publish_Plugin 严格分离

**User Story:** 作为 CD 平台维护者，我想让平台核对具体发布目标零知识，以便增加 iOS、Android 或 Web 发布目标时只增加 plugin 和配置。

#### Acceptance Criteria

1. THE Publish_Platform_Core SHALL invoke concrete publishing capability only through a stable `Publish_Plugin` interface.
2. THE Publish_Platform_Core SHALL NOT import, construct, type-switch, or identify any concrete plugin package.
3. THE Publish_Platform_Core source SHALL NOT contain `codesign`, `notarytool`, `stapler`, `Developer ID`, `Apple`, `macos-developer-id`, `.app`, `.dmg`, `App Store`, `Google Play`, or Web deployment knowledge.
4. THE concrete `macos-developer-id` plugin SHALL live outside platform-core packages and SHALL be assembled only in `cmd/publish-service/main.go`.
5. WHEN a Publish_Target references an unregistered plugin, THE Publish_Service SHALL reject that target during startup with the file name and plugin ID.
6. WHEN two Publish_Plugins use the same ID, THE registry SHALL reject the later registration and preserve the existing registration.
7. THE Publish_Service SHALL provide an automated structural property test proving that platform-core packages do not import or contain concrete plugin knowledge.
8. WHEN adding another publish target, implementers SHALL add a plugin, startup assembly, target configuration, and target-specific tests without modifying the generic job state machine, MCP facade, source artifact verifier, or artifact store.

### Requirement 4: Publish_Target 配置严格、可验证且不承载秘密

**User Story:** 作为平台维护者，我想用配置声明发布目标，以便扩展渠道而不把具体渠道硬编码进平台核。

#### Acceptance Criteria

1. A Publish_Target configuration SHALL contain a stable `id`, a non-empty `plugin`, and plugin-specific `settings`.
2. THE configuration loader SHALL reject unknown top-level fields, duplicate target IDs, empty IDs, empty plugin IDs, and invalid settings values.
3. THE Publish_Platform_Core SHALL treat plugin `settings` as opaque JSON and SHALL delegate their schema validation to the resolved Publish_Plugin.
4. THE `macos-developer-id` settings SHALL contain `input_format`, `distribution_format`, `output_dir`, `signing_identity_env`, and `notary_profile_env`.
5. THE MVP SHALL accept only `input_format=app_zip` and `distribution_format=zip`.
6. THE plugin SHALL validate that environment-reference settings are valid environment variable names and SHALL NOT accept secret values directly in settings.
7. THE plugin SHALL reject unknown settings fields, absolute or workspace-escaping `output_dir`, and distribution names containing path separators.
8. IF a target is invalid, THEN the service SHALL refuse startup rather than register a partially valid target.

### Requirement 5: macOS Developer ID 发布链路

**User Story:** 作为 macOS 用户，我想让构建出的 Electron app 被 Developer ID 签名、公证并 staple，以便产物可以分发。

#### Acceptance Criteria

1. THE `macos-developer-id` plugin SHALL accept only a zip whose archived content contains exactly one `.app` bundle.
2. THE plugin SHALL extract the app with system `ditto`, reject an archive escaping the job workspace, and verify the app contains `Contents/Info.plist` and its declared executable.
3. THE plugin SHALL run system `codesign` through argv with hardened runtime, secure timestamp, force signing, and the configured Developer ID identity.
4. THE plugin SHALL verify the signature with `codesign --verify --deep --strict`.
5. THE plugin SHALL create a notarization submission zip with `ditto`, submit it with `xcrun notarytool submit --wait --output-format json`, and require an `Accepted` result.
6. THE plugin SHALL staple the accepted ticket to the `.app`, validate it with `xcrun stapler validate`, and require a successful Gatekeeper assessment with `spctl --assess --type execute`.
7. THE plugin SHALL package the signed, notarized, and stapled `.app` with `ditto` as the final `.zip`.
8. THE plugin SHALL write detailed command output to the job publish log while redacting all configured secret values.
9. THE plugin SHALL NOT silently skip signing or notarization when credentials are missing. Missing prerequisites SHALL fail the job with `prerequisite_missing`.
10. THE plugin SHALL NOT use shell interpolation for artifact paths, identity names, profile names, version strings, or tool output.
11. THE MVP SHALL NOT mutate the app's `CFBundleShortVersionString`; `version` is the release record and naming input for this publish attempt.
12. THE MVP SHALL produce `.zip` only. DMG creation, app cast/update feeds, and automatic upload are deferred.

### Requirement 6: 发布状态机、单并发和重启恢复

**User Story:** 作为 agent，我想触发发布后立即获得 job ID 并轮询状态，以便在等待签名和公证期间继续其他工作。

#### Acceptance Criteria

1. WHEN a valid `publish.start` request is accepted, THE Publish_Service SHALL create a Publish_Job, return `job_id` immediately, and run publishing in the background.
2. WHILE one Publish_Job is `running`, THE Publish_Service SHALL reject another start with `publish_busy` and the active job ID, without creating a queued job.
3. THE Publish_Job state SHALL be one of `running`, `succeeded`, `failed`, or `interrupted`.
4. THE Publish_Job stage SHALL be one of `verifying_artifact`, `publishing`, `storing_artifact`, or `finished`.
5. WHEN source verification, plugin execution, or final artifact storage fails, THE job SHALL enter `failed` with a stable code and a redacted message.
6. WHEN the service starts, it SHALL atomically change every persisted `running` job to `interrupted`.
7. THE terminal state of a Publish_Job SHALL never transition again.
8. THE Publish_Service SHALL NOT automatically retry signing, notarization, or publication.
9. THE Publish_Service SHALL record creation, start, finish, target, plugin, release version, source artifact metadata, final artifact metadata, and terminal error in the job record.

### Requirement 7: 本地 JSON 持久化与版本记录

**User Story:** 作为发布负责人，我想知道某个版本使用了哪个构建产物、经历了什么状态、最终产出了什么文件，以便审计和重试。

#### Acceptance Criteria

1. THE Publish_Job_Store SHALL persist one JSON record per job under the configured data directory.
2. THE store SHALL atomically replace records using a temporary file, file sync, and rename.
3. THE store SHALL support create, save, get, list, and restart recovery with concurrency safety.
4. A Publish_Job record SHALL include `version`, `target_id`, `plugin_id`, source artifact name/path/size/SHA-256, final artifact metadata when available, timestamps, state, stage, and error.
5. THE Publish_Service SHALL allow repeated publish attempts of the same version as distinct jobs; it SHALL NOT claim a unique release registry in MVP.
6. THE persisted job record SHALL NOT contain Developer ID private material, Apple API key content, passwords, notarization tokens, or environment variable values.
7. THE Publish_Service SHALL support only one process per data directory and SHALL NOT implement cross-process locking in MVP.

### Requirement 8: 发布产物保存与完整性

**User Story:** 作为下游分发流程，我想取得可校验的发布产物，以便确认文件没有被替换或截断。

#### Acceptance Criteria

1. THE Publish_Plugin SHALL return a final artifact candidate located inside the job workspace.
2. THE Publish_Service SHALL copy the candidate into the local artifact store using a temporary file and atomic rename.
3. THE Publish_Service SHALL stream-calculate final artifact byte size and SHA-256.
4. THE Publish_Service SHALL re-read and verify the stored file before marking the job successful.
5. THE Publish_Service SHALL reject source or output paths that escape their configured roots, including symlink escapes.
6. THE Publish_Service SHALL return final artifact metadata only for a `succeeded` job with an existing verified file.
7. THE Artifact_Store SHALL be an interface so a future object store can replace the local implementation without changing Publish_Plugin or MCP tools.

### Requirement 9: MCP 对外能力稳定且最小

**User Story:** 作为 Codex、Claude Code 或其他 agent，我想通过 MCP 触发、查询并取得发布结果，以便把 CD 发布纳入自动化流程。

#### Acceptance Criteria

1. THE Publish_Service SHALL expose a streamable HTTP MCP endpoint at `http://127.0.0.1:8911/mcp` by default.
2. THE MCP_Facade SHALL expose exactly `publish.start`, `publish.status`, `publish.artifact`, `publish.list`, and `publish.log`.
3. `publish.start` SHALL accept `target_id`, `artifact_path`, `artifact_sha256`, `version`, and optional `request_id`, and return `job_id`, `state`, and `created_at`.
4. `publish.status` SHALL accept `job_id` and return target, plugin, version, state, stage, source artifact metadata, timestamps including `updated_at`, redacted error, and published artifact metadata when available.
5. `publish.artifact` SHALL accept `job_id` and return the published artifact name, absolute path, size, SHA-256, content type, and version.
6. `publish.start` SHALL remain a mutating tool with no unconditional idempotency hint; `publish.status`, `publish.artifact`, `publish.list`, and `publish.log` SHALL be read-only and idempotent.
7. THE MCP_Facade SHALL map missing target, missing job, busy service, invalid source artifact, not-ready artifact, missing prerequisite, publish failure, and internal failure to stable error codes.
8. THE MCP_Facade SHALL only validate wire inputs, call the publish core, and map results. It SHALL NOT contain signing, notarization, plugin, or release-channel business logic.
9. Adding a new Publish_Target SHALL use a new `target_id` and SHALL NOT add a target-specific MCP tool.
10. THE Publish_Service SHALL be callable by a real MCP client for `tools/list` and all five tools.
11. `publish.list` SHALL implement the filtering, ordering, limit, evidence, recovery, and corruption semantics in Requirement 14 without requiring a `job_id`.

### Requirement 10: 凭据、安全与日志边界

**User Story:** 作为安全负责人，我想让签名证书和 Apple 公证凭据只在受控环境中被引用，以便服务不泄漏发布秘密。

#### Acceptance Criteria

1. THE service SHALL bind MCP to loopback only unless a separately reviewed security change explicitly allows otherwise.
2. THE Developer ID certificate and private key SHALL reside in macOS Keychain. Target settings SHALL contain only the environment variable name whose value identifies the signing identity.
3. THE Apple notarization credential SHALL be provisioned as a macOS Keychain profile through `notarytool store-credentials`. The service SHALL receive only the environment variable name whose value identifies the profile.
4. THE Publish_Service SHALL NOT accept App Store Connect API private-key content, certificate files, passwords, or notarization tokens in target JSON, MCP input, job JSON, command arguments, or logs.
5. THE plugin SHALL read only the configured identity and profile environment variables from its sanitized environment and SHALL launch child processes with a minimal environment allowlist rather than the full parent environment.
6. THE plugin SHALL remove `APPLE_*`, token, secret, password, API-key, certificate, npm, and GitLab credential variables before launching `codesign`, `xcrun`, `ditto`, `plutil`, and `spctl`.
7. THE service SHALL write command output only through a redacting writer configured with every secret value available to the service.
8. THE job JSON, logs, artifact names, errors, and MCP results SHALL NOT contain secret values.
9. WHEN the signing identity or notary Keychain profile is absent, THE job SHALL fail with `prerequisite_missing`; the service SHALL NOT fall back to ad-hoc signing as a successful distributed release.
10. THE service SHALL use direct argv process execution and SHALL NOT pass user-controlled values through a shell.

### Requirement 11: 真实证书缺失时的诚实验证边界

**User Story:** 作为总架构，我想知道哪些 Apple 发布步骤被机器真实验证，哪些只有编排级验证，以便不把模拟结果当成真实公证结果。

#### Acceptance Criteria

1. THE default test suite SHALL cover publish core, plugin orchestration, security redaction, path containment, state transitions, and all five MCP tools without requiring real Apple credentials.
2. THE default integration test SHALL use a deterministic local app-zip fixture and injected fake Apple command executables to verify exact command sequencing and argv safety.
3. THE fake toolchain SHALL produce a test-only distribution artifact, and the report SHALL clearly label it as not signed by a Developer ID and not notarized by Apple.
4. THE suite SHALL include a credential-gated Real_Apple_Acceptance test that is skipped unless explicitly enabled and all required Keychain-backed credentials are present.
5. WHEN Real_Apple_Acceptance is not run, THE final report SHALL state “签名公证链路代码就绪、真实证书验证待配置” and SHALL NOT claim real signing or notarization success.
6. WHEN Real_Apple_Acceptance is run, THE report SHALL include the publish job ID, source artifact SHA-256, final artifact path, byte size, SHA-256, signing verification output summary, notary submission ID, notarization status, stapler validation, and Gatekeeper assessment.
7. THE CD integration acceptance SHALL separately report the build-service local Git fixture result and the absence or presence of a real GitLab remote.

### Requirement 12: 正确的扩展接缝与后置边界

**User Story:** 作为 polyforge 总架构，我想让当前单机 CD 平台自然长出更多发布渠道和分布式节点，以便不提前建设用不到的基础设施。

#### Acceptance Criteria

1. WHEN adding iOS App Store distribution, implementers SHALL add an `ios-app-store` Publish_Plugin and target configuration without changing publish core or MCP tool names.
2. WHEN adding Android distribution, implementers SHALL add an Android Publish_Plugin and target configuration without changing publish core or MCP tool names.
3. WHEN adding Web deployment, implementers SHALL add a Web Publish_Plugin and target configuration without changing publish core or MCP tool names.
4. THE MVP SHALL NOT create placeholder Go plugins for iOS, Android, or Web.
5. THE MVP SHALL NOT implement DMG creation, upload to external stores, App Store Connect upload, Google Play upload, Web hosting, release channels, rollback, approval workflows, a queue, distributed workers, a database, or a UI.
6. THE service SHALL expose a version-record and MCP contract that can later feed a release catalog without requiring publish plugin changes.
7. A cross-service shared Go layer SHALL NOT be created in MVP unless at least two concrete services require the same stable contract and extraction materially removes duplication.
8. Queue and distributed-worker flip conditions SHALL be: multiple concurrent release requests become a measured bottleneck, publishing must run on another host, or a remote caller needs asynchronous work isolation.
9. Object-store flip conditions SHALL be: artifacts must be consumed from another machine, retained under access control, or delivered over the network.

### Requirement 13: 可复现、可测试的实现基线

**User Story:** 作为维护者，我想让新增服务与现有系统使用一致的 Go、MCP 和属性测试版本，以便平台依赖可复现。

#### Acceptance Criteria

1. THE Publish_Service SHALL use Go `1.27.3`.
2. THE Publish_Service SHALL pin `github.com/modelcontextprotocol/go-sdk` to `v1.8.0`.
3. THE Publish_Service SHALL pin `pgregory.net/rapid` to `v1.3.0` for property-based tests.
4. THE Publish_Service SHALL use only Go standard library, the pinned MCP SDK, the pinned rapid dependency, and macOS system tools.
5. THE Publish_Service SHALL detect `codesign`, `xcrun`, `ditto`, `plutil`, and `spctl` before publishing and return `prerequisite_missing` when a required tool is unavailable.
6. THE solution SHALL run `go test ./...` and `go vet ./...` in both service modules before acceptance.
7. THE solution SHALL run Property 1 (platform core zero plugin knowledge) and Property 5 (secret non-disclosure) as independently named tests.
8. THE solution SHALL NOT add Docker, a database, a queue, a web framework, or an object-storage SDK in MVP.

### Requirement 14: 无需 job_id 的只读 job 发现

**User Story:** 作为 Leader agent，我想直接查询最近、运行中或失败的构建与发布
job，以便不依赖对话上下文保存 job ID，也能取得可追溯的全局状态事实。

#### Acceptance Criteria

1. THE Build_Service SHALL expose `build.list`; THE Publish_Service SHALL expose `publish.list`; neither tool SHALL create, retry, cancel, or otherwise mutate a job.
2. EACH list tool SHALL accept optional `states`, exact `target_id`, and `limit`; omitted filters SHALL match all persisted jobs, `limit` SHALL default to 20, and valid limits SHALL be integers from 1 through 100.
3. IF `states` is present, THEN it SHALL be a non-empty, duplicate-free array containing only `running`, `succeeded`, `failed`, or `interrupted`, and a job SHALL match any listed state. `target_id` SHALL match persisted jobs exactly and SHALL NOT require the target to remain in the current runtime configuration.
4. EACH service SHALL call its existing Job_Store `List` once, filter the returned snapshot, order matches by `updated_at` descending, then `created_at` descending, then `job_id` descending, and apply `limit` last.
5. EACH list result SHALL return `items`, `has_more`, and `issues`; `has_more` SHALL be true exactly when healthy matching items were omitted by `limit`. Issues SHALL NOT affect `has_more`; cursor pagination and unbounded history enumeration are outside this milestone.
6. EACH list item SHALL use that service's status-result shape and SHALL include `job_id`, target, state, stage, redacted error, `created_at`, `started_at`, `finished_at`, and `updated_at`.
7. A build list item SHALL additionally expose `requested_ref`, `resolved_commit` when known, and stored build artifact metadata when available. A publish list item SHALL additionally expose release version, source artifact metadata when available, and published artifact metadata when available.
8. NEW job records SHALL set `updated_at=created_at`. A save that changes persisted job content SHALL set `updated_at` to the UTC persistence time; a save whose content is identical when `updated_at` is excluded from comparison SHALL NOT rewrite the record or refresh `updated_at`. A legacy record without `updated_at` SHALL be read without rewrite using `finished_at`, otherwise `started_at`, otherwise `created_at` as its deterministic fallback.
9. BEFORE either MCP server starts, every valid persisted `running` job SHALL become `interrupted/finished` with error code `interrupted`, and its `finished_at` and `updated_at` SHALL equal the recovery time. Terminal jobs SHALL remain unchanged.
10. A non-job directory or directory with an invalid job ID SHALL be ignored. During list, each valid job-ID directory with a missing, unreadable, undecodable, ID-mismatched, unknown-state/stage, or zero-`created_at` record SHALL yield one safe `corrupt_job_record` issue while healthy items remain available. Issues SHALL describe the complete scan regardless of state/target filters. Each issue SHALL include the traceable `job_id` and record `path` when determinable, SHALL NOT expose raw corrupt content, and SHALL be ordered by `job_id` ascending then `path` ascending.
11. IF the data root cannot be read or enumeration cannot complete into a trustworthy snapshot, THEN list SHALL return `internal` and no items. Startup recovery SHALL remain fail-closed on any corrupt valid-ID record and SHALL not bind MCP with a persisted `running` job left unrecovered.
12. EACH healthy list item SHALL include stable `evidence_refs` for actual existing regular files among its job record, build/publish log, and persisted artifact paths only when the resolved path remains inside the service-owned job/workspace/artifact roots. Absent, escaping, or non-regular files SHALL be omitted. Evidence refs SHALL be ordered by `kind` in `job_record`, `log`, `artifact` order and then by path ascending.
13. List and status SHALL report service-local facts only. List MAY check local evidence-path existence but SHALL NOT probe Git/GitLab, child processes, Apple services, artifact hashes/content, or test-service state. Existing `build.artifact` and `publish.artifact` SHALL remain the file-integrity verification reads.
14. THE first Leader integration SHALL use a cross-domain Skill to call both service-local list tools directly. THE CD_Platform SHALL NOT add a Gateway projection service, cross-service database, queue, Registry, UI, Agent loop, or automatic build/publish/test trigger for job discovery.

### Requirement 15: Portal/Gateway 正式接缝

**User Story:** 作为 Gateway 编排方，我需要在网络响应丢失和进程重启后安全重试启动，并按 job 读取可分页证据，而不重复创建任务或选择隐式 artifact。

#### Acceptance Criteria

1. THE Build_Service SHALL accept only the real target `macos-electron`; THE Publish_Service SHALL accept only `macos-developer-id` in the current runtime configuration.
2. `build.start` and `publish.start` SHALL accept an optional `request_id` of 1 through 128 characters matching `[A-Za-z0-9][A-Za-z0-9._:-]*`; an omitted field SHALL preserve legacy non-idempotent behavior and an explicitly empty field SHALL return `invalid_argument`.
3. BEFORE returning a newly created job, EACH service SHALL persist `request_id`, a SHA-256 digest of normalized start input, and the exact normalized input snapshot. The Gateway convention SHALL be `<pipeline_run_id>:build` and `<pipeline_run_id>:publish`.
4. A repeated request ID with the same digest SHALL return the existing job before busy evaluation, including after restart. A repeated ID with different input SHALL return `idempotency_conflict`. An unrelated start while a job is running SHALL return `build_busy` or `publish_busy` with `active_job_id`; no queue SHALL be created.
5. EACH service SHALL expose a read-only idempotent `*.log` tool accepting only `job_id`, optional `after >= 0`, and optional `limit_bytes` from 1 through 262144. The service SHALL derive the owner log path and SHALL NOT accept a caller path.
6. Log results SHALL contain redacted `text`, `next_after`, `eof`, and `truncated`. Unknown jobs SHALL return `job_not_found`, missing logs `log_not_ready`, and invalid offsets `invalid_log_offset`. Partial first and last lines crossing byte chunks SHALL be conservatively redacted. Log text SHALL NOT determine job state or stage.
7. Build and publish artifact results SHALL include producer service, producer job ID, absolute path, byte size, SHA-256, and content type. `publish.start` SHALL continue to require an explicit artifact path, SHA-256, and version and SHALL persist their exact normalized snapshot. No tool SHALL select a latest build implicitly.
8. The implementation SHALL retain separate state and stage, real error codes, evidence refs, single concurrency, historical jobs, and the fake-Apple versus real-Apple verification boundary. It SHALL NOT add scheduler, cancel, retry, queue, Gateway changes, or new platform targets.
