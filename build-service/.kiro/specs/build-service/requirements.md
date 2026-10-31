# Requirements Document

## Introduction

`build-service` 是 polyforge 的多端构建平台。它从 GitLab（或兼容 Git 的远端）拉取代码，按构建目标配置调用对应工具链，产出可交给后续发布流程使用的构建产物，并通过 MCP 让 agent 触发构建、查询状态和取得产物路径。

本 Spec 只覆盖 MVP：macOS desktop 一个构建目标、本机单实例构建、单个构建并发。平台核不知道 macOS、Xcode、`.xcodeproj` 等具体知识；macOS 构建是第一个构建目标 plugin。新增 iOS、Android、Windows、Linux 时增加 plugin 与目标配置，平台核不改。新增同 toolchain 的项目或分支时只增加目标配置。

MVP 的核心闭环是：

```text
MCP build.start
  -> 从 Git 配置的 URL/ref 拉代码
  -> 调用 macOS 构建 plugin
  -> 生成包含 .app 的 zip
  -> MCP build.status / build.artifact 查询结果
```

现有 `polyforge-kit-architecture` Spec 把构建能力放在 CI/CD 子项目，并记录四个子项目。本次以用户已确认的最新定位为准：build-service 是独立子项目，CI 继续由 GitLab 承担，构建平台只负责产出构建产物。总架构蓝图中的旧分类需要在后续架构修订中同步，本 Spec 不直接修改旧蓝图。

## Glossary

- **Build_Service**：本子项目整体，负责配置加载、任务编排、状态持久化、产物保存和 MCP 门面。
- **Platform_Core**：`build-service` 的平台核，只处理与具体平台无关的机制：配置、Git 拉取、任务生命周期、plugin 调度、产物保存和 MCP 编排。下文简称 **平台核**。
- **Build_Target**：一份构建目标配置，声明代码来源、使用哪个 plugin、plugin 设置和产物名称。
- **Build_Plugin**：具体平台的构建能力实现，负责调用平台工具链并把构建结果交回平台核。macOS 是 MVP 唯一实现。
- **Build_Job**：一次构建请求及其持久化状态。每次 `build.start` 创建一个新 job。
- **Source_Fetcher**：平台核中负责从 Git URL 拉取指定 ref 的机制。
- **Artifact**：构建成功后的文件产物。MVP 固定为包含 `.app` 的 zip，并带绝对路径、大小和 SHA-256。
- **Job_Store**：以本地 JSON 持久化 Build_Job 的存储层。
- **MCP_Facade**：把平台核能力暴露为 MCP tool 的薄壳。
- **Terminal_State**：`succeeded`、`failed`、`interrupted` 三种不再变化的 job 状态。
- **Release_Downstream**：后续发布上架能力。它只消费构建结果，不反向依赖 macOS plugin 内部实现。

## Requirements

### Requirement 1: 完成 macOS desktop 最小构建闭环

**User Story:** 作为使用 polyforge 的 agent，我想通过 MCP 从一个 Git 仓库构建 macOS desktop 产物并取得结果，以便把开发代码持续变成可交付应用。

#### Acceptance Criteria

1. THE Build_Service SHALL 从配置指定的 Git URL 和 ref 拉取代码，调用 macOS Build_Plugin，产出一个包含可启动 `.app` bundle 的 zip。
2. THE Build_Service SHALL 通过 MCP 提供触发构建、查询状态和取得产物信息三个能力。
3. THE Build_Service SHALL 在单台 macOS 主机上以单进程运行，不依赖云端构建节点、数据库服务或容器运行时。
4. THE Build_Service SHALL 在 MVP 中只注册 `macos-desktop` 一个 Build_Target，并只启用 macOS Build_Plugin。
5. THE Build_Service SHALL NOT 在 MVP 中实现多任务队列、分布式构建、签名、公证、上传产物仓库、灰度发布或自动上架。
6. WHEN 一个构建 job 到达 Terminal_State，THE Build_Service SHALL 保留其可查询状态，直至运行数据被人工清理。

### Requirement 2: 平台核与构建目标 plugin 严格分离

**User Story:** 作为 polyforge 架构维护者，我想让平台核对具体构建目标零知识，以便后续增加平台时只增加 plugin，不改核心流程。

#### Acceptance Criteria

1. THE Platform_Core SHALL 只通过稳定的 Build_Plugin 接口调用具体构建能力。
2. THE Platform_Core SHALL NOT import 或判断 macOS、Xcode、`.xcodeproj`、`xcodebuild`、iOS、Android 等目标专属实现或标识。
3. THE Build_Service SHALL 在进程启动时通过注册表装配 Build_Plugin；平台核不得直接构造具体 plugin。
4. WHEN 目标配置引用了未注册的 plugin 标识，THE Build_Service SHALL 拒绝注册该 Build_Target 并报告配置错误。
5. WHEN 两个 Build_Plugin 使用相同标识，THE Build_Service SHALL 拒绝重复注册且保持注册表不变。
6. WHEN 新增 iOS、Android、Windows 或 Linux 构建能力，实现者 SHALL 只新增 Build_Plugin、启动装配和 Build_Target 配置，不修改 Build_Job、Source_Fetcher、Artifact_Store 或 MCP_Facade 的通用流程。
7. WHEN 在已有 platform plugin 上新增仓库、分支或项目配置，使用者 SHALL 只新增 Build_Target 配置，不修改 Go 代码。
8. THE Build_Service SHALL 提供一个自动检查，证明平台核包不依赖任何具体 platform plugin 包。

### Requirement 3: 构建目标配置可验证且不承载密钥

**User Story:** 作为平台维护者，我想用一份配置声明构建目标，以便审查、替换和扩展目标而不把配置写死在代码里。

#### Acceptance Criteria

1. A Build_Target configuration SHALL 包含稳定的 `id`、非空 `plugin` 标识、Git `source` 配置和 plugin 专属 `settings`。
2. THE Git source configuration SHALL 包含 `kind`、`url`、`ref`，并可包含只保存环境变量名的 `token_env` 和 `username`。
3. THE Build_Service SHALL 在启动时验证每份配置的必填字段、目标 ID 唯一性和 plugin 可解析性。
4. IF 一份 Build_Target 配置无效，THEN THE Build_Service SHALL 拒绝该目标并报告文件名和字段级原因，不得以半有效状态注册。
5. THE Build_Service SHALL 只把 plugin 的 `settings` 交给对应 Build_Plugin 解释；平台核不得解析 Xcode 专属设置。
6. THE Build_Service SHALL 禁止在配置文件中出现 token、密码、签名凭据或其他秘密值；凭据只能通过环境变量名间接引用。
7. THE Build_Service SHALL 拒绝包含 URL userinfo 的 Git URL，防止凭据进入配置文件。

### Requirement 4: Git 拉取链路使用系统 git 并保护凭据

**User Story:** 作为构建平台使用者，我想复用系统 git 从 GitLab 或兼容远端拉取代码，以便不自造 Git 客户端和鉴权协议。

#### Acceptance Criteria

1. THE Source_Fetcher SHALL 调用系统 `git` 完成初始化、fetch 和 checkout。
2. THE Source_Fetcher SHALL 支持无凭据 HTTPS/SSH 地址、仅用于测试和本地验收的本地 Git 仓库路径或 `file://` URL，以及通过指定环境变量提供 HTTPS token 的私有仓库。
3. THE Source_Fetcher SHALL 把 token 只放入子进程环境；token SHALL NOT 出现在命令参数、日志、配置文件或持久化 job 记录中。
4. THE Source_Fetcher SHALL 使用 argv 直接启动 git，不通过 shell 拼接命令。
5. WHEN fetch 和 checkout 成功，THE Build_Service SHALL 在 job 记录中保存请求 ref 和解析后的 commit SHA。
6. IF 代码拉取失败，THEN job SHALL 进入 `failed`，状态中的错误信息不得包含 token。
7. THE Source_Fetcher SHALL 能用本地 Git fixture 验证完整拉取路径；在没有真实 GitLab 项目时，验收报告 SHALL 明确写“拉取链路用本地 fixture 验证，真实远端待配置”。

### Requirement 5: 单并发异步构建与明确状态机

**User Story:** 作为 agent，我想触发构建后立即拿到 job 标识并轮询状态，以便构建期间继续做其他工作。

#### Acceptance Criteria

1. WHEN 收到有效 `build.start` 请求，THE Build_Service SHALL 创建 job、立即返回 `job_id`，并在后台执行构建。
2. WHILE 一个 job 处于 `running`，THE Build_Service SHALL 拒绝新的构建请求，返回 `build_busy` 和占用中的 `job_id`，且不创建新 job。
3. THE Build_Job state SHALL 只能取 `running`、`succeeded`、`failed`、`interrupted`。
4. THE Build_Job stage SHALL 在运行期取 `fetching`、`building`、`storing_artifact`，终态时可保留最后阶段或取 `finished`。
5. WHEN job 成功完成，THE Build_Service SHALL 把 state 置为 `succeeded` 并记录完整 Artifact 元数据。
6. WHEN Git 拉取、plugin 构建或产物保存失败，THE Build_Service SHALL 把 state 置为 `failed`，记录稳定错误码和脱敏消息。
7. THE Build_Service SHALL 为每个 job 记录创建、开始和结束时间。
8. THE Build_Service SHALL 允许 `build.start` 的请求级 ref 覆盖配置默认 ref；未覆盖时使用配置值。
9. THE Build_Service SHALL NOT 自动重试失败构建。

### Requirement 6: Job 使用本地 JSON 持久化并支持重启识别

**User Story:** 作为本机开发者，我想在服务重启后知道之前构建发生了什么，以便不会把遗留任务误判为仍在运行。

#### Acceptance Criteria

1. THE Job_Store SHALL 为每个 Build_Job 在本地数据目录写入一份 JSON 记录。
2. THE Job_Store SHALL 通过写临时文件后 rename 的方式原子替换 job 记录。
3. WHEN Build_Service 启动，THE Job_Store SHALL 把所有仍为 `running` 的遗留 job 改为 `interrupted`，记录结束时间和中断原因。
4. THE Job_Store SHALL 支持按 job ID 查询，并保持写入与读取之间的并发安全。
5. THE Build_Service SHALL 明确只支持单个进程独占一个数据目录；MVP 不实现跨进程锁或分布式协调。
6. THE 持久化 job 记录 SHALL NOT 包含 token、环境变量值或签名秘密。

### Requirement 7: 产物可定位、可校验并保留发布接缝

**User Story:** 作为后续发布流程的调用者，我想根据稳定元数据取得构建产物并校验完整性，以便安全进入上架或分发阶段。

#### Acceptance Criteria

1. THE macOS Build_Plugin SHALL 把 `.app` bundle 打成单个 zip 并返回 workspace 内的临时产物文件。
2. THE Build_Service SHALL 把 plugin 返回的临时产物复制到数据目录下的 artifact store，并返回绝对路径、文件名、文件大小和 SHA-256。
3. THE Artifact SHALL NOT 在 job 成功前可取得。
4. WHEN 请求未成功 job 的产物，THE Build_Service SHALL 返回 `artifact_not_ready`，不得返回不完整文件。
5. THE Build_Service SHALL 拒绝把 artifact store 之外的路径登记为最终产物。
6. THE Build_Job SHALL 保存 `target_id`、请求 ref、解析 commit SHA、artifact 名称和 SHA-256，供 Release_Downstream 消费。
7. THE Artifact_Store SHALL 通过独立接口隔离本地保存实现；后续增加对象存储或上传时不得要求修改 Build_Plugin。
8. THE MVP SHALL 只返回本机路径和元数据，不实现远端下载 URL。

### Requirement 8: MCP 对外能力最小且完整

**User Story:** 作为 Codex、Claude Code 或 mako 中的 agent，我想通过 streamable HTTP MCP 调用构建平台，以便把构建能力纳入自动化开发流程。

#### Acceptance Criteria

1. THE Build_Service SHALL 暴露一个 MCP streamable HTTP endpoint，默认只监听 loopback 地址。
2. THE MCP_Facade SHALL 恰好暴露 `build.start`、`build.status`、`build.artifact` 三个 tool。
3. `build.start` SHALL 接收 `target_id` 和可选 `ref`，返回新建 job 的 `job_id`、`state` 和 `created_at`。
4. `build.status` SHALL 接收 `job_id`，返回 state、stage、时间戳、脱敏错误和当前 artifact 元数据。
5. `build.artifact` SHALL 接收 `job_id`，返回 artifact 的绝对路径、文件名、字节数和 SHA-256。
6. `build.start` SHALL 被声明为非幂等；`build.status` 和 `build.artifact` SHALL 被声明为只读能力。
7. WHEN 请求引用不存在的 target 或 job，THE MCP_Facade SHALL 返回稳定错误码 `invalid_target` 或 `job_not_found`。
8. WHEN 构建忙、构建失败或产物未就绪，THE MCP_Facade SHALL 返回对应稳定错误码和可行动的安全消息。
9. THE MCP_Facade SHALL 只做参数校验、调用平台核和结果映射，不得包含平台构建业务判断。
10. THE Build_Service SHALL 能由真实 MCP 客户端完成 `tools/list` 和三个 tool 的调用。

### Requirement 9: macOS 第一个 plugin 实现

**User Story:** 作为 macOS 开发者，我想让平台通过 Xcode 原生工具链构建应用，以便产物与日常 Xcode 构建一致。

#### Acceptance Criteria

1. THE macOS Build_Plugin SHALL 使用系统 `xcodebuild`，不引入自有构建引擎。
2. THE plugin settings SHALL 包含 `project_path`、`scheme`、`configuration`、`output_dir` 和 `artifact_name`。
3. THE macOS Build_Plugin SHALL 在拉取后的 workspace 内运行，并拒绝逃逸 workspace 的项目路径或输出路径。
4. THE macOS Build_Plugin SHALL 以 `CODE_SIGNING_ALLOWED=NO` 构建 MVP 产物，不读取或修改签名证书。
5. WHEN `xcodebuild` 失败，THE plugin SHALL 返回可诊断错误，构建日志写入该 job 的日志文件。
6. WHEN `xcodebuild` 成功，THE plugin SHALL 验证目标路径是包含 `Info.plist` 和可执行文件的 `.app` bundle。
7. THE macOS Build_Plugin SHALL 使用系统 `ditto` 创建 zip，保留 `.app` bundle 结构。
8. THE macOS Build_Plugin SHALL 把 stdout 和 stderr 写入 job 日志，但不得记录 token 或其他秘密环境变量。
9. THE macOS Build_Plugin SHALL NOT 负责 Git 拉取、job 状态机、MCP 协议或最终 artifact store 保存。

### Requirement 10: 安全、权限与错误边界

**User Story:** 作为平台维护者，我想让本地构建服务只能访问必要资源并暴露可理解错误，以便不因构建工具扩大攻击面。

#### Acceptance Criteria

1. THE Build_Service SHALL 默认只绑定 `127.0.0.1`，MVP 不提供公网访问。
2. THE Build_Service SHALL NOT 通过 shell 执行 URL、ref、路径或 plugin settings 拼接出的命令。
3. THE Build_Service SHALL 校验 job、artifact 和目标文件路径位于声明的数据目录或 workspace 内。
4. WHEN 调用子进程，THE Build_Service SHALL 从环境中移除已配置的 source token 变量，避免把拉取凭据传给 xcodebuild。
5. THE Build_Service SHALL 把错误映射为稳定类别：`invalid_argument`、`invalid_target`、`build_busy`、`job_not_found`、`artifact_not_ready`、`build_failed`、`prerequisite_missing`、`internal`。
6. THE 对外错误消息 SHALL 不包含内部堆栈、token、完整环境变量或配置文件中的秘密值。
7. THE Build_Service SHALL 在服务启动时检测 `git` 和 `xcodebuild` 是否可执行；缺失时报告 `prerequisite_missing`。

### Requirement 11: 为 CI 触发、更多平台和发布上架保留稳定接缝

**User Story:** 作为 polyforge 总架构，我想让当前 MVP 的边界能自然长出 CI 触发、多平台构建与发布上架，以便后续不重写平台核。

#### Acceptance Criteria

1. THE Build_Service SHALL 允许 CI 或其他 agent 通过同一个 `build.start` 传入 ref 来触发指定源码版本构建。
2. THE Release_Downstream SHALL 只依赖 Build_Job 和 Artifact 的稳定元数据，不依赖 macOS Build_Plugin 内部类型。
3. WHEN 增加新 platform plugin，THE MCP_Facade SHALL 继续使用同一组三个 tool，不增加平台专属 tool。
4. WHEN 后续引入对象存储，Artifact_Store 实现可替换，而 Build_Plugin、MCP tool 和 job 状态机保持不变。
5. WHEN 后续引入构建队列或分布式节点，现有 Build_Job 契约可扩展调度字段，但不得改变“一次 start 对应一个 job”的语义。
6. THE MVP SHALL NOT 实现 GitLab webhook、流水线回调、签名、公证、自动发布或产物上传。
7. THE 多并发队列的翻盘条件 SHALL 是：出现可证明的构建等待需求，且单并发成为真实瓶颈。
8. THE 远端 artifact store 的翻盘条件 SHALL 是：构建机和消费产物的机器不再相同，或需要长期保留/权限分发。

### Requirement 12: 使用真实工具链完成可诚实报告的验收

**User Story:** 作为总架构，我想看到真实构建产物和可复现证据，而不是只看到 mock 测试，以便确认 MVP 闭环成立。

#### Acceptance Criteria

1. THE Build_Service SHALL 提供一个最小 macOS 样例工程和本地 Git fixture，用于验证从 Git 到产物的完整链路。
2. THE 验收测试 SHALL 通过 MCP 调用触发构建、轮询到 `succeeded`，并调用 `build.artifact` 取得 zip。
3. THE 验收 SHALL 验证 zip 中包含 `.app`、bundle 内包含有效 `Info.plist` 和 Mach-O 可执行文件。
4. THE 验收 SHALL 验证 artifact 的路径、大小和 SHA-256 与实际文件一致。
5. THE 验收 SHALL 覆盖构建忙冲突、未知 target、未知 job、artifact 未就绪和重启后 running job 变 interrupted。
6. THE 验收 SHALL 覆盖平台核不依赖具体 macOS plugin 的自动检查。
7. THE 最终汇报 SHALL 给出实际 artifact 路径、大小、SHA-256、MCP 调用结果摘要和测试命令结果。
8. IF 未配置真实 GitLab 项目，THEN 最终汇报 SHALL 只声明本地 Git fixture 验证通过，并明确真实 GitLab 拉取待配置，不得称其为已验证。
