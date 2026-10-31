# Design Document: build-service

## Revision Status

- v1.0, 2026-10-30: accepted baseline. It implemented one `macos-desktop`
  target using an xcodebuild plugin and is frozen at local commit `143f3fd`.
- v1.1, 2026-10-30: architecture approved without changes. Correct the plugin dimension from
  operating system to build target (toolchain x platform), make
  `macos-electron` the first real target, reserve `ios`, `android`, and `web`,
  and defer distributed CD. This revision is the implementation baseline.

This incremental design supersedes conflicting v1.0 statements in this file.
Per the current task boundary, `requirements.md` remains the accepted v1.0
baseline while the concrete scope correction is carried by this revision and
the appended implementation tasks.

## Overview

`build-service` 的本质是一个本地构建微内核：平台核负责“任务、源码、调度、产物、MCP”这些所有构建目标共用的机制，Build_Plugin 负责“某个构建目标的工具链如何产出文件”这一变化点。Plugin 的维度是构建目标，即技术栈 x 平台，不是操作系统。`macos-electron` 是第一个真实 plugin，不是平台核的一部分。

这个设计不实现通用 CI。代码提交到测试由 GitLab 负责；build-service 接收一次构建请求，拉取指定源码版本，调用一个 plugin，保存产物。CI、agent、后续发布系统都通过同一组稳定接口进入。

```mermaid
graph LR
    A[Codex / Claude Code / mako / CI] -->|MCP build.*| M[MCP_Facade]
    M --> S[Build_Service 平台核]
    S --> J[Job_Store]
    S --> G[Source_Fetcher]
    S --> R[Plugin_Registry]
    R --> P[macos-electron Build_Plugin]
    S --> T[Artifact_Store]
    P --> N[npm ci]
    P --> E[electron-builder]
    P --> D[ditto]
    G --> GI[system git]
    T --> F[(local artifact files)]
```

### MVP Scope

本次只立住一条闭环：

1. 加载一个 `macos-electron` 目标配置。
2. MCP 调用 `build.start`。
3. 平台核从配置的 Git URL/ref 拉取代码。
4. 平台核按配置 id 解析 `macos-electron` plugin，并传入 workspace、settings 和脱敏环境。
5. plugin 在目标工程中执行 `npm ci`，再调用工程锁定的 `electron-builder` 生成 `.app`。
6. plugin 用 `ditto` 把 `.app` 打成 zip。
7. 平台核把 zip 保存到 artifact store，计算大小和 SHA-256。
8. MCP 查询 job 状态和 artifact 信息。

首个真实验证对象使用最小 Electron fixture。真实 `maker-desktop` /
`mako-desktop` 工程接入在 plugin 闭环通过后通过 target 配置验证，不在本轮
实现中假装已验证。选择 fixture 的原因是它能让构建输入、版本和验收断言完全
确定，不依赖尚未提供的真实仓库、凭据和产品构建配置。

MVP 不做的内容：iOS/Android/Web plugin 实现、Docker 环境固化、队列、多并发、分布式节点、签名、公证、DMG、自动发布、产物上传、远端下载、鉴权、UI。

### 与现有总架构 Spec 的差异

现有 `polyforge-kit-architecture` 把构建能力放在 CI/CD 子项目中，并写的是四个子项目。用户已确认的最新定位是五个子项目，其中构建平台独立，CI 继续由 GitLab 承担。本 Spec 以最新定位为准；旧蓝图需要后续单独修订，本 Spec 不修改它。

## Architecture

### 分层与 owner

| 层 | owner | 职责 | 明确不做 |
|---|---|---|---|
| MCP_Facade | 本服务 | 校验 MCP 入参、调用平台核、映射结构化结果与错误 | Git、目标工具链、状态机业务 |
| Build_Service 平台核 | 本服务 | 目标注册、单并发 job 生命周期、Git 拉取、plugin 调度、日志、artifact store 编排 | 平台工具链细节 |
| Build_Plugin | 每个构建目标实现 | 解释目标 settings，调用该技术栈与平台的工具链，产出 workspace 内临时文件 | Job 持久化、MCP、最终 artifact 路径 |
| Job_Store | 本服务 | 原子持久化 job JSON、启动恢复 | 执行构建 |
| Source_Fetcher | 本服务 | 系统 git 拉取与 commit 解析 | 目标 workspace 构建 |
| Artifact_Store | 本服务 | 接收 plugin 临时文件、保存、计算校验和 | 上传、发布 |

依赖方向固定为：

```text
cmd/build-service
  -> mcp
  -> build core
  -> buildtarget (interface)
  <- plugins/macoselectron
```

`buildtarget` 只定义接口和通用数据。每个具体 plugin 依赖
`buildtarget`，反向依赖不存在。平台核包不 import 任何 `plugins/*`。具体
plugin 只在 `cmd/build-service/main.go` 装配，这是唯一允许同时认识核与具体
构建目标 plugin 的位置。

四个构建目标的代码状态固定如下：

| target_id | 构建含义 | 工具链 | v1.1 状态 |
|---|---|---|---|
| `macos-electron` | Electron macOS desktop | npm + electron-builder + ditto | 唯一真实实现 |
| `ios` | iOS 应用 | xcodebuild + 签名环境 | 仅保留扩展位和配置示例，不注册空壳 |
| `android` | Android 应用 | Gradle + Android SDK | 仅保留扩展位和配置示例，不注册空壳 |
| `web` | Web 静态资源 | 包管理器 build | 仅保留扩展位和配置示例，不注册空壳 |

“占位”只表示文档和不可加载的配置示例。`ios`、`android`、`web` 不创建返回
`not implemented` 的 Go plugin，也不在 `main.go` 注册。这样服务启动目录中
不会出现看似可用但实际永远失败的 target。

### 目录结构

```text
build-service/
  cmd/build-service/main.go
  configs/
    macos-electron.json
    examples/             # 文档用途；Loader 不读取子目录
      ios.json.example
      android.json.example
      web.json.example
  fixtures/
    sample-electron-app/
  internal/
    app/                 # 启动装配、配置加载、依赖连接
    build/               # 通用 job、服务编排、状态机
    buildtarget/         # plugin 接口、target 配置、注册表
    source/              # 系统 git 拉取
    artifact/            # Artifact_Store 接口与本地实现
    jobstore/            # JSON job 持久化
    mcpfacade/           # MCP 三个 tool
    plugins/macoselectron/ # npm + electron-builder + ditto
  go.mod
  go.sum
  README.md
```

目录按领域而不是按技术类型拆。`build` 不包含 Git、npm 或
electron-builder 细节；`source` 和 `plugins/macoselectron` 各自拥有自己的
实现。

v1.0 的 xcodebuild plugin 保留在本地里程碑提交 `143f3fd`。它不再作为当前
active target 注册；将来实现 `ios` plugin 时，从该基线迁移并补上签名、归档
和 iOS artifact 校验，而不是把 iOS 逻辑塞回 macOS plugin。

## Components and Interfaces

### Build_Plugin 契约

```go
package buildtarget

type Plugin interface {
    ID() string
    Validate(settings json.RawMessage) error
    Build(ctx context.Context, req BuildRequest) (ArtifactCandidate, error)
}

type BuildRequest struct {
    TargetID  string
    Workspace string
    SourceRef string
    CommitSHA string
    Settings  json.RawMessage
    Log       io.Writer
    Env       []string
}

type ArtifactCandidate struct {
    Path        string
    FileName    string
    ContentType string
}
```

契约只描述所有构建目标共同需要的输入和输出，不出现 Electron、Xcode、
Gradle 或 Web 工具链名词。具体 plugin 的 settings 由 plugin 自己定义和
校验。`Env` 已由平台核移除 source token；plugin 不得自行从父进程恢复该
变量。

### Target 配置契约

```go
type Target struct {
    ID       string          `json:"id"`
    Plugin   string          `json:"plugin"`
    Source   SourceConfig    `json:"source"`
    Settings json.RawMessage `json:"settings"`
}

type SourceConfig struct {
    Kind     string `json:"kind"`
    URL      string `json:"url"`
    Ref      string `json:"ref"`
    TokenEnv string `json:"token_env,omitempty"`
    Username string `json:"username,omitempty"`
}
```

默认配置示例：

```json
{
  "id": "macos-electron",
  "plugin": "macos-electron",
  "source": {
    "kind": "git",
    "url": "https://gitlab.example.com/group/sample-electron-app.git",
    "ref": "main",
    "token_env": "GITLAB_TOKEN",
    "username": "oauth2"
  },
  "settings": {
    "project_dir": ".",
    "output_dir": "dist",
    "artifact_name": "PolyforgeElectronSample.app"
  }
}
```

真实 GitLab URL 未提供时，该文件保持占位；端到端验收用测试临时生成的目标配置指向本地 Git fixture。

`configs/examples/*.json.example` 只用于记录后续目标形状，不属于 active
target catalog。每个目标真正实现时才补严格 settings schema，不提前虚构其
命令和产物契约。

### 配置校验与启动装配

配置包只拥有通用配置知识，不解析任何 platform 专属 `settings`：

1. target 顶层字段和 `source` 使用严格 JSON 解码，未知字段直接拒绝；`kind` 在 MVP 只允许 `git`。
2. 配置包校验必填字段、目标 ID 唯一性、来源 URL 形式、URL userinfo 禁止规则和 `token_env` 环境变量名格式。
3. 配置包把 `settings` 当作不透明 `json.RawMessage`，不得 import 或识别任何具体 plugin。
4. `cmd/build-service/main.go` 先构造 Registry 并注册具体 plugin，再把 Registry 交给启动装配层。
5. 启动装配层通过 `PluginResolver` 解析每个 target 的 plugin ID，并调用 `Plugin.Validate(settings)`；只有通过后才把 target 放入可触发目录。
6. 每个 plugin 必须严格解码自己的 settings，拒绝未知字段和秘密字段。平台核不对 settings 做启发式秘密值扫描，秘密禁止由“顶层/来源严格 schema + plugin 严格 schema + 凭据只允许环境变量引用”共同落实。

因此 `main.go` 是唯一认识具体 plugin 的装配位置，配置包和平台核都只依赖
`buildtarget` 接口。v1.1 只注册 `macos-electron`。

### Plugin Registry

```go
type Registry struct {
    plugins map[string]Plugin
}

func (r *Registry) Register(p Plugin) error
func (r *Registry) Resolve(id string) (Plugin, error)
```

注册规则：

- plugin ID 必须非空且唯一。
- target 的 `plugin` 必须能解析。
- `Validate` 在服务启动加载配置时执行。
- 未注册 plugin 的 target 不进入可触发集合。

### Build_Service 编排

```go
type Service struct {
    targets      *TargetCatalog
    jobs         JobRepository
    source       SourceFetcher
    plugins      PluginResolver
    artifacts    ArtifactStore
    activeMu     sync.Mutex
    activeJobID  string
}
```

`Start` 的核心顺序：

1. 解析 target 和可选 ref。
2. 在 `activeMu` 内检查是否有 running job；有则返回 `build_busy`。
3. 生成 job ID，持久化 `running/fetching`，设置 active job。
4. 在后台 goroutine 拉取源码。
5. 记录解析后的 commit SHA，更新为 `running/building`。
6. 调 `Plugin.Build`。
7. 更新为 `running/storing_artifact`，调 `ArtifactStore.Put`。
8. 持久化 `succeeded` 与 artifact 元数据，释放 active job。
9. 任一步失败则持久化 `failed`、错误码、脱敏消息，释放 active job。

不实现队列。忙时冲突返回正在构建的 job ID，调用方自行等待或稍后重试。

### Job 状态机

```mermaid
stateDiagram-v2
    [*] --> running: start
    running --> succeeded: artifact stored
    running --> failed: fetch/build/store error
    running --> interrupted: process restart
    succeeded --> [*]
    failed --> [*]
    interrupted --> [*]
```

运行阶段为：

```text
fetching -> building -> storing_artifact -> finished
```

job 失败时保留最后一次 stage，便于判断失败发生在拉取、构建还是保存阶段。

### Job 持久化

数据布局：

```text
$BUILD_SERVICE_DATA_DIR/
  jobs/
    <job-id>/
      job.json
      build.log
      workspace/
        repo/
  artifacts/
    <job-id>/
      <artifact-name>
```

job 记录形状：

```json
{
  "version": 1,
  "job_id": "job-...",
  "target_id": "macos-electron",
  "plugin_id": "macos-electron",
  "requested_ref": "main",
  "resolved_commit": "abc123",
  "state": "succeeded",
  "stage": "finished",
  "created_at": "2026-10-30T12:00:00Z",
  "started_at": "2026-10-30T12:00:00Z",
  "finished_at": "2026-10-30T12:08:00Z",
  "error": null,
  "artifact": {
    "name": "PolyforgeElectronSample-macos.zip",
    "path": "/absolute/data/artifacts/job-.../PolyforgeElectronSample-macos.zip",
    "size_bytes": 123456,
    "sha256": "..."
  }
}
```

Job_Store 写 `job.json.tmp` 后 rename。服务启动时扫描所有 `running` job 并改为 `interrupted`。MVP 假设一个数据目录只有一个服务进程，不增加文件锁。

### Source_Fetcher

命令使用 argv，不经过 shell：

```text
git init <repo>
git -C <repo> remote add origin <url>
git -C <repo> --config-env=http.extraHeader=BUILD_GIT_AUTH_HEADER fetch --depth 1 --no-tags origin <ref>
git -C <repo> checkout --detach FETCH_HEAD
git -C <repo> rev-parse HEAD
```

当配置了 `token_env`：

- 平台核从该环境变量读取 token。
- 在内存中构造 `Authorization: Basic base64(username:token)`。
- 只通过 `BUILD_GIT_AUTH_HEADER` 子进程环境传给 git。
- git 命令参数只出现变量名，不出现值。
- 日志只记录 `git fetch <url> <ref>`，不记录环境变量。
- 调 plugin 前从 `Env` 中删除原始 token 变量。

无 `token_env` 时沿用 SSH agent 或公开仓库访问。Git URL 不允许 userinfo，防止配置中夹带凭据。

Source URL 在 MVP 接受以下形式：

- `https://host/path/repo.git`，不允许 URL userinfo。
- `ssh://user@host/path/repo.git`，或 OpenSSH 的 SCP-like `user@host:path/repo.git`；用户名不是秘密，但不接受带密码的 URL。
- 供测试和本地验收使用的绝对本地路径或 `file://` URL。使用本地来源时 `token_env` 必须为空。

当 `token_env` 非空时，配置必须同时提供 `username`。该环境变量缺失或为空时，启动校验或 job 创建返回可诊断错误，不尝试匿名回退。

### Artifact_Store

```go
type Store interface {
    Put(ctx context.Context, jobID string, candidate buildtarget.ArtifactCandidate) (Artifact, error)
    Resolve(jobID string) (Artifact, error)
}
```

本地实现只接收 workspace 内、存在且非空的普通文件。它把文件复制到 `$DATA/artifacts/<jobID>/`，再流式计算 SHA-256。

这层是发布接缝：

- MVP 的实现是本地文件。
- 后续对象存储替换 `Store` 实现即可。
- Release_Downstream 消费 `Build_Job` 和 `Artifact` 元数据，不需要 import
  `plugins/macoselectron` 或后续任何具体 plugin。
- 后续上传动作在 artifact store 或独立 release 服务中完成，不进入 Build_Plugin。

### MCP_Facade

使用 `github.com/modelcontextprotocol/go-sdk v1.8.0`，默认在 `http://127.0.0.1:8910/mcp` 提供 streamable HTTP MCP。选择 8910 是为了避开 team-service 的 8900。

#### `build.start`

输入：

```json
{
  "target_id": "macos-electron",
  "ref": "main"
}
```

`ref` 可选，缺省使用 target 配置。输出：

```json
{
  "job_id": "job-...",
  "state": "running",
  "created_at": "2026-10-30T12:00:00Z"
}
```

非幂等：每次成功调用创建一个新 job。

#### `build.status`

输入：

```json
{ "job_id": "job-..." }
```

输出：

```json
{
  "job_id": "job-...",
  "target_id": "macos-electron",
  "state": "running",
  "stage": "building",
  "requested_ref": "main",
  "resolved_commit": "abc123",
  "created_at": "2026-10-30T12:00:00Z",
  "started_at": "2026-10-30T12:00:00Z",
  "finished_at": null,
  "error": null,
  "artifact": null
}
```

只读且幂等。

#### `build.artifact`

输入：

```json
{ "job_id": "job-..." }
```

成功输出：

```json
{
  "name": "PolyforgeElectronSample-macos.zip",
  "path": "/absolute/data/artifacts/job-.../PolyforgeElectronSample-macos.zip",
  "size_bytes": 123456,
  "sha256": "..."
}
```

只有在 job 为 `succeeded` 且 artifact 记录存在时返回。其他状态返回 `artifact_not_ready`。只读且幂等。

### macos-electron Build_Plugin

plugin ID 固定为 `macos-electron`。它是 v1.1 唯一实现并注册的构建目标。
settings schema：

```json
{
  "project_dir": ".",
  "output_dir": "dist",
  "artifact_name": "PolyforgeElectronSample.app"
}
```

字段职责：

- `project_dir` 是 workspace/repo 内 Electron 工程目录，必须 containment。
- `output_dir` 是 electron-builder 输出目录，必须 containment。
- `artifact_name` 是期望的 `.app` bundle 名称，必须只有 basename。

执行步骤：

1. 严格解码 settings，拒绝未知字段、绝对路径、逃逸路径和带目录的 artifact name。
2. 检查 `project_dir/package.json`、`project_dir/package-lock.json`、`node`、`npm`、`ditto` 和 `plutil`。
3. 在 `<workspace>/repo/<project_dir>` 执行：

   ```text
   npm ci --no-audit --no-fund
   ./node_modules/.bin/electron-builder \
     --mac dir \
     --arm64 \
     --publish never \
     --config.directories.output=<workspace>/repo/<project_dir>/<output_dir>
   ```

   两个命令都使用 argv，不经过 shell。`electron-builder` 必须来自项目
   `devDependencies`，不调用全局安装或临时 `npx` 下载。
   `--config.directories.output` 使用校验后的绝对路径，确保配置中的
   `output_dir` 真正控制产物位置，而不只是事后搜索目录。

4. 构建环境设置 `CSC_IDENTITY_AUTO_DISCOVERY=false`，且不提供签名、
   公证或发布凭据。v1.1 只生成未使用开发者证书签名的 `.app`。
5. 在 `<project_dir>/<output_dir>` 下递归寻找唯一一个匹配
   `artifact_name` 的 `.app`。零个或多个候选均失败，避免猜错产物。
6. 验证 bundle 至少包含：

   ```text
   Contents/Info.plist
   Contents/MacOS/<CFBundleExecutable>
   Contents/Frameworks/Electron Framework.framework
   ```

   使用 `plutil` 读取 `CFBundleExecutable`，并验证其是 Mach-O executable。
7. 用 `ditto -c -k --keepParent` 打包到 workspace 内临时 zip。
8. 返回 zip 的 `ArtifactCandidate`，content type 为 `application/zip`。

plugin 不负责 Git、job 状态、artifact 最终保存或 MCP。平台核只知道一个
plugin 返回了候选文件，不知道 `npm`、`electron-builder` 或 `.app` 的存在。

选择 `.app` zip 而不是 `.dmg` 作为首个 artifact：

- `.app` 已能验证 Electron 产品是否真实可运行。
- zip 沿用已验收的 artifact path、大小和 SHA-256 契约。
- 避免在未实现签名、公证时提前引入 DMG license、挂载和分发行为。

### ios / android / web 扩展位

这三个目标共享同一个 `buildtarget.Plugin` 接口，但 v1.1 不创建空壳 Go
实现：

- `ios` 将来使用 xcodebuild、签名环境和 iOS 归档产物；v1.0 xcodebuild
  代码从里程碑提交迁移和补强。
- `android` 将来使用 Gradle 与 Android SDK，产出 apk/aab。
- `web` 将来使用目标仓库声明的包管理器与 build script，产出静态资源包。

当前只提供 `configs/examples/*.json.example`。这些文件不在 active
`configs/` 根层，Loader 不读取，MCP 也不会把它们报告为可用 target。需要
实现某个目标时，再增加对应 plugin、严格 settings、target JSON 和验收测试。

### Electron fixture 与真实工程边界

首个 fixture 放在 `fixtures/sample-electron-app`，使用最小 BrowserWindow
和固定 `package-lock.json`，可以离线复用 npm 缓存，但首次安装依赖需要
registry。它验证以下内容：

- npm 工具链安装
- electron-builder macOS arm64 打包
- `.app` 与 Electron Framework 结构
- MCP target `macos-electron` 全链路

fixture 通过不等于 `maker-desktop` 或 `mako-desktop` 已验证。真实工程必须
在后续有仓库访问后，用独立 target 配置再次跑完整闭环；如产品工程需要
build script、extraResources 或自定义 electron-builder 配置，再以增量
settings 或新 target 配置接入。

### 平台核零知识检查

实现时增加静态结构测试，至少检查：

- `internal/build`、`internal/buildtarget`、`internal/source`、
  `internal/artifact`、`internal/jobstore`、`internal/mcpfacade` 不 import
  任何 `internal/plugins/*`。
- 这些包源码不出现 `npm`、`electron`、`electron-builder`、
  `xcodebuild`、`gradle`、`macos-electron` 等具体目标知识。
- `cmd/build-service` 是唯一装配具体 plugin 的位置。

这不是形式检查，而是扩展性命脉：新增或替换构建目标 plugin 时，平台核包
不能有 diff。

## Error Handling

统一错误码：

| 错误码 | 场景 | MCP 表现 |
|---|---|---|
| `invalid_argument` | 入参缺失、格式错误 | `isError` + 稳定消息 |
| `invalid_target` | target 不存在或配置未注册 | `isError` |
| `build_busy` | 已有 running job | `isError`，带 active job ID |
| `job_not_found` | job ID 不存在 | `isError` |
| `artifact_not_ready` | job 未成功或 artifact 未落盘 | `isError` |
| `build_failed` | Git、plugin 或 artifact 保存失败 | `isError` |
| `prerequisite_missing` | git/node/npm/ditto/plutil 或项目内 electron-builder 不可用 | 启动错误或 job 错误 |
| `internal` | 未分类内部错误 | 安全消息，不返回堆栈与秘密 |

错误记录进 job JSON 时只保存稳定错误码和脱敏消息。完整命令输出保存在
`build.log`，但写日志前必须确保不包含 token。npm registry token、
`NODE_AUTH_TOKEN`、GitLab token、Apple 签名秘密都不传入 build command，
也不写入 job、日志或 MCP 结果。

v1.1 fixture 只使用公开 npm registry，不需要 npm 认证，因此不向 npm 子进程
注入任何 npm token。私有 registry 或私有 npm 包认证不在一轮闭环内；将来
接入时必须单独设计凭据环境变量和脱敏边界，不能把 token 放进 argv、配置、
job JSON、日志或 MCP 结果。

## Security and Runtime Configuration

环境变量：

| 变量 | 用途 | 默认 |
|---|---|---|
| `BUILD_SERVICE_MCP_ADDR` | MCP streamable HTTP 地址 | `127.0.0.1:8910` |
| `BUILD_SERVICE_DATA_DIR` | job、workspace、artifact 根目录 | `../../.mako/build-service`（从 `build-service/` 运行时） |
| `BUILD_SERVICE_TARGETS_DIR` | target JSON 配置目录 | `./configs` |
| `BUILD_SERVICE_MAX_BUILD_SECONDS` | 单次 plugin 构建超时 | `1800` |

source token 变量由 target 的 `token_env` 指定，例如 `GITLAB_TOKEN`。服务禁止把该值写入磁盘。

MCP 只监听 loopback。MVP 没有鉴权；把地址改成非 loopback 属于超出本 Spec 的高风险变更，需另行设计和审核。

### Electron toolchain reproducibility

本机已具备：

| 工具 | 固定版本/环境 |
|---|---|
| macOS | 26.5.1 arm64 |
| Node | `v24.19.0` |
| npm | `11.17.0` |

Electron fixture 新增并锁定：

| npm dependency | 固定版本 | 用途 |
|---|---|---|
| `electron` | `45.1.0` | fixture 运行时 |
| `electron-builder` | `26.18.0` | macOS `.app` 打包 |

两者写入 fixture `devDependencies`，并提交 `package-lock.json`。plugin 只用
`npm ci` 安装锁文件声明的依赖，再执行项目内
`node_modules/.bin/electron-builder`。不安装全局 electron-builder。

MVP 不引入 Docker，理由：

- build-service 当前部署在唯一一台 Apple Silicon Mac，Docker 不能替代
  macOS/Apple 工具链，也不能提供真正的跨平台构建。
- 当前可复现性主要由精确 Node/npm 版本、Electron/electron-builder 精确
  版本、`package-lock.json` 和 `npm ci` 保证。
- 首个里程碑应优先证明 Electron 构建闭环；立即容器化会增加挂载、缓存、
  Electron 下载和 artifact 权限问题，却不减少产品构建风险。

Docker 作为环境一致性增强项后置，挂以下翻盘条件：出现第二台构建机器、
目标机器工具链漂移导致可复现失败、接入 Linux/Windows 构建节点，或需要把
单个 plugin 的工具链作为不可变镜像分发。届时 Docker 只封装目标工具链，
平台核、MCP、job 和 artifact 语义保持不变。

## Correctness Properties

### Property 1: 平台核扩展隔离

对任意已注册构建目标 plugin，新增或替换 plugin 不要求修改平台核包：

```text
core_packages ∩ concrete_plugin_packages = ∅
```

自动结构测试验证该关系。

### Property 2: 单并发不变量

任意时刻最多一个 job 处于 `running`：

```text
∀ t: count(job.state == running, t) ≤ 1
```

并发 `build.start` 竞争测试验证只有一个成功。

### Property 3: 终态稳定性

```text
state ∈ {succeeded, failed, interrupted} ⟹ state 不再变化
```

### Property 4: Artifact 完整性

```text
job.state == succeeded
  ⟹ artifact.path 存在
  ∧ artifact.size_bytes == file_size(artifact.path)
  ∧ artifact.sha256 == sha256(artifact.path)
```

### Property 5: 密钥不落盘

```text
token 不出现在 job.json、配置、build.log、错误结果或 argv 中
```

测试使用唯一哨兵 token 搜索持久化文件和输出。

## Testing Strategy

### 单元测试

- target 顶层/source 未知字段、唯一 ID、未知 plugin、本地 fixture URL 与 userinfo 拒绝规则。
- plugin registry 重复 ID、解析、`macos-electron` settings 校验。
- job 状态转换、单并发冲突、失败与 artifact 未就绪。
- JSON 原子写入、读取、启动后 running -> interrupted。
- Git URL 拒绝 userinfo；token 只进入子进程环境。
- `macos-electron` 路径越界、缺少 package lock、npm 失败、
  electron-builder 失败、多 `.app` 候选和非 `.app` 产物校验。
- plugin 不调用全局 electron-builder，不传递签名、公证或发布凭据。
- MCP `tools/list` 恰好三个名称，输入输出映射，错误码映射。

### 集成测试

1. 测试辅助程序把 `fixtures/sample-electron-app` 初始化为临时 Git 仓库并提交。
2. 测试创建临时 target 配置，URL 指向该本地仓库，`ref` 指向 fixture 分支。
3. 启动真实 build-service，使用真实 MCP streamable HTTP client。
4. 调 `build.start`，轮询 `build.status` 到 `succeeded`。
5. 调 `build.artifact`，校验 zip、`.app`、`Info.plist`、`Electron
   Framework.framework`、Mach-O 可执行文件、大小和 SHA-256。
6. 校验 target catalog 只有 `macos-electron`，未注册的 `ios`、`android`
   或 `web` 返回 `invalid_target`，且不存在空壳 plugin 注册。

该测试覆盖“本地 Git fixture 拉取链路 + 本机 Electron 构建”，但不等于真实
GitLab 远端、真实 maker/mako 工程或 Docker 环境已验证。最终报告必须分别
陈述这些边界。

### 手工验收

- 解压 artifact，确认输出为 arm64 Electron `.app`，打开后样例桌面窗口可启动。
- 检查 `build.log` 中无 token 哨兵。
- 第二次构建期间触发第三次构建，确认 `build_busy` 和 active job ID。
- 服务重启后检查未完成 job 的 `interrupted` 状态。

### 依赖

| 依赖 | 固定版本 | 理由 |
|---|---|---|
| Go | `1.27.3` | 与现有 Go 服务一致，标准库足够承载平台核。 |
| `github.com/modelcontextprotocol/go-sdk` | `v1.8.0` | 官方 Go MCP SDK，提供 streamable HTTP 和类型化 tool。 |
| system `git` | 当前机器 `2.50.1` | 不自造 Git 客户端；运行时检测。 |
| system Node | `v24.19.0` | Electron/npm 工具链运行时，运行时检测。 |
| system npm | `11.17.0` | 运行 `npm ci`，运行时检测。 |
| npm `electron` | `45.1.0` | Electron fixture 运行时，由 package lock 固定。 |
| npm `electron-builder` | `26.18.0` | 生成 macOS arm64 `.app`，由 package lock 固定。 |
| system `ditto` | macOS 自带 | 正确保留 `.app` bundle 元数据和结构。 |
| system `plutil` | macOS 自带 | 读取 `CFBundleExecutable`，不手写 plist 解析器。 |

不新增 Docker、Web 框架、数据库、队列、对象存储或配置框架。

## Future Seams

### 增加构建目标

- 同 plugin、不同工程：新增 target JSON，不改平台核。
- 新构建目标 plugin：新增 `internal/plugins/<target-id>`，实现同一个
  `buildtarget.Plugin`，在 `main.go` 注册，再新增 target JSON。
- `ios`、`android`、`web` 只在实际实现时创建 plugin，不提前注册空壳。
- MCP tool、job 状态机、Git 拉取、artifact store 不变。

### 接入 GitLab CI 触发

GitLab CI 或 agent 使用 `build.start(target_id, ref)`。MVP 不实现 webhook；后续可在 MCP 之外增加 CI provider adapter，但仍调用 Build_Service 同一个 `Start`。

### 发布上架

Release_Downstream 读取稳定 `Build_Job`/`Artifact`：

- target ID
- resolved commit
- artifact name、size、sha256
- 本地 path

后续发布服务负责签名、公证、上传、分发。Build_Plugin 不承担发布职责。

### 队列与分布式

当前是一台 Apple Silicon Mac 上的单节点构建服务。单并发成为真实瓶颈时，
再引入持久队列和 worker。当前 `Build_Job` 已有 job ID、状态和时间字段，
可扩展 lease/worker 字段，不需要改变 MCP 语义。

当前不实现 CD 总服务、RPC 或构建节点调度。只有出现当前 Mac 无法承担的
目标机器时才抽分布式 CD，典型翻盘条件是 Windows 构建、Linux 原生构建或
多台异平台构建机。届时增加 node registry/heartbeat、lease 和 remote
worker，但 Build_Plugin 契约、三个 MCP tool、job 对外语义和 Artifact_Store
接缝保持不变。现有 plugin 解耦是这项后置演进的预留接缝，不提前实现协议。

## Open Questions

以下事项需要总架构在实现前确认：

1. 采用最小 Electron fixture 作为 v1.1 首个真实验证对象，真实
   maker/mako 接入后置。
2. 允许在 fixture 的 `devDependencies` 新增 Electron `45.1.0` 和
   electron-builder `26.18.0`，并首次执行 `npm ci` 下载依赖。
3. Docker 环境固化后置；v1.1 用精确版本、package lock 和 `npm ci` 保证
   可复现性。

真实 GitLab URL、凭据、maker/mako 仓库配置和 Apple 签名证书仍未提供，
作为运行配置事项处理。实现验收时必须分开报告本地 fixture、真实远端和
Docker 三层验证边界。
