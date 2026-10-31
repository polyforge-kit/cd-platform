# Implementation Plan: build-service

## Overview

按“契约与核 → Git 拉取 → macOS plugin → MCP → 真实构建验收”的顺序实现。先证明平台核不依赖具体 plugin，再接入第一个 plugin。所有任务完成后必须产出真实 macOS zip artifact，并用 MCP 客户端走完整闭环。

## Tasks

- [x] 1. 建立 build-service Go 子项目骨架
  - 创建 `build-service/go.mod`，模块名 `github.com/xt-line/polyforge-kit/build-service`，Go 固定 `1.27.3`
  - 锁定依赖 `github.com/modelcontextprotocol/go-sdk v1.8.0`
  - 按 design 建立 `cmd/build-service`、`internal/app`、`internal/build`、`internal/buildtarget`、`internal/source`、`internal/artifact`、`internal/jobstore`、`internal/mcpfacade`、`internal/plugins/macos`
  - 建立 `configs/`、`fixtures/sample-macos-app/`、README 和运行数据目录忽略规则
  - _Requirements: 1.1, 1.3, 2.1_

- [x] 2. 实现通用 domain 与 target 配置
  - 定义 `Target`、`SourceConfig`、`BuildJob`、`Artifact`、状态与阶段枚举、稳定错误码
  - 实现 target 顶层与 `source` 的严格 JSON 加载、必填字段校验、ID 唯一性和 URL 形式校验
  - 保持 `settings` 为不透明数据；由启动装配层解析 plugin 后调用 `Plugin.Validate`
  - 拒绝 URL userinfo、本地来源携带 token、绝对/逃逸项目路径和配置文件中的秘密字段
  - 增加配置与状态转换单元测试
  - _Requirements: 3.1-3.7, 5.3-5.8_

- [x] 3. 实现 plugin 契约与注册表
  - 定义 `buildtarget.Plugin` 接口、`BuildRequest`、`ArtifactCandidate`
  - 实现 plugin 注册、重复 ID 拒绝、启动时 `Validate`
  - 在 `cmd/build-service` 完成唯一装配点
  - 增加注册表测试和“平台核不 import 具体 plugin”的结构测试
  - _Requirements: 2.1-2.8_

- [x] 4. 实现 Job_Store
  - 为每个 job 创建目录并写入 `job.json`
  - 使用 temp + rename 原子替换
  - 实现按 job ID 查询、列表扫描、并发安全
  - 启动时把遗留 `running` job 原子改为 `interrupted` 并记录原因和结束时间
  - 覆盖损坏记录、重启恢复和并发读写测试
  - _Requirements: 5.3-5.7, 6.1-6.6_

- [x] 5. 实现 Source_Fetcher
  - 用系统 git 的 init、remote add、fetch、checkout、rev-parse 完成拉取
  - 明确支持 HTTPS、SSH、绝对本地路径和 `file://` fixture 来源
  - 支持配置 ref 和请求级 ref 覆盖
  - 从 `token_env` 读取 token，只用子进程环境传递 HTTP auth header
  - 确保 token 不出现在 argv、日志或 job 文件
  - 解析并返回 commit SHA
  - 用临时本地 Git 仓库覆盖公开 URL、token 哨兵、无效 ref 和 fetch 失败
  - _Requirements: 4.1-4.7, 10.2, 10.4_

- [x] 6. 实现 Artifact_Store 本地保存
  - 定义 `Store` 接口和本地文件实现
  - 只接收 workspace 内存在的普通文件
  - 复制到 `$DATA/artifacts/<job-id>/` 并流式计算大小与 SHA-256
  - 拒绝 artifact store 之外路径和未成功 job 的读取
  - 增加文件校验、路径 containment 和重复保存测试
  - _Requirements: 7.1-7.8, 10.3_

- [x] 7. 实现 macOS Build_Plugin
  - 实现 settings schema 和 `Validate`
  - 检测 `xcodebuild`、`ditto`
  - 用 `CONFIGURATION_BUILD_DIR`、`CODE_SIGNING_ALLOWED=NO` 执行 Release 构建
  - 将 stdout/stderr 写入 job log，环境移除 token 变量
  - 校验 `.app/Contents/Info.plist` 和可执行文件
  - 用 `ditto` 生成保留 bundle 结构的 zip
  - 对命令失败、路径越界、非 `.app` 产物做单元测试
  - _Requirements: 9.1-9.9, 10.1-10.4_

- [x] 8. 实现 Build_Service 状态机与单并发编排
  - 实现 `Start`、后台 goroutine、`fetching → building → storing_artifact → finished`
  - 用进程内锁保证最多一个 running job，忙时返回 active job ID
  - 成功写 artifact 元数据；失败写稳定错误码和脱敏消息
  - 记录创建、开始、结束时间与 resolved commit
  - 不实现自动重试和队列
  - 覆盖并发 start 竞争、成功、拉取失败、plugin 失败、artifact 保存失败
  - _Requirements: 1.1-1.6, 5.1-5.9, 7.6-7.8, 11.1-11.5_

- [x] 9. 实现 MCP_Facade
  - 用 go-sdk v1.8.0 注册 `build.start`、`build.status`、`build.artifact`
  - 实现输入输出 DTO 和稳定错误映射
  - `build.start` 标记非幂等；查询 tool 标记只读
  - 默认监听 `127.0.0.1:8910`，在 `/mcp` 提供 streamable HTTP MCP
  - 增加 `tools/list` 恰好三个 tool 的测试和真实 MCP client 调用测试
  - _Requirements: 8.1-8.10, 10.5-10.6_

- [x] 10. 建立最小 macOS 样例工程与 Git fixture
  - 在 `fixtures/sample-macos-app` 创建可构建的 Swift/AppKit `.xcodeproj`
  - 样例应用不依赖外部包、不签名、能生成 `.app`
  - 测试辅助逻辑在临时目录初始化 Git 仓库、提交 fixture、创建对应 target 配置
  - 不提交嵌套 `.git` 目录
  - _Requirements: 9.1-9.8, 12.1, 12.3_

- [x] 11. 端到端闭环验证
  - 启动真实 build-service，使用真实 MCP streamable HTTP 客户端
  - 调 `build.start` 构建本地 fixture，轮询状态直到 `succeeded`
  - 调 `build.artifact` 取得 zip
  - 解压并验证 `.app`、`Info.plist`、Mach-O 可执行文件、大小、SHA-256
  - 测试构建忙冲突、未知 target、未知 job、artifact 未就绪
  - 测试服务重启后 running job 变 interrupted
  - _Requirements: 12.1-12.7_

- [x] 12. 启动装配、配置与文档
  - `main.go` 加载环境变量、target 配置、注册 macOS plugin，启动遗留 job 恢复和 MCP server
  - 增加默认 `configs/macos-desktop.json` 占位配置
  - README 写清启动、MCP client 配置、三个 tool 示例、数据目录、环境变量和后置边界
  - 写明 MCP endpoint 为 `http://127.0.0.1:8910/mcp`
  - 明确 GitLab 真实远端未配置时只能用本地 fixture 验证
  - _Requirements: 1.3, 8.1, 10.1, 10.4, 10.7, 12.8_

- [x] 13. 总自查与架构门禁
  - 运行 `go test ./...`、`go vet ./...`
  - 运行平台核零知识结构测试
  - 用唯一 token 哨兵搜索 job JSON、日志、argv 和错误结果
  - 检查只暴露三个 MCP tool、无队列、无签名/发布代码
  - 记录真实 artifact 路径、字节数、SHA-256、commit SHA
  - 最终汇报区分“本地 fixture 已验证”和“真实 GitLab 待配置”
  - _Requirements: 2.2-2.8, 8.2, 11.1-11.8, 12.3-12.8_

## v1.1 Incremental Tasks

以下任务属于构建目标维度修正。只有在 Design v1.1 审核通过后才开始执行。

- [x] 14. 固化 v1.0 已验收里程碑
  - 在 `build-service/` 初始化独立 Git 仓
  - 提交源码、Spec 三件套、build-service 版 `.gitignore`
  - 不配置 remote、不 push
  - 基线提交：`143f3fd chore: freeze build-service MVP milestone`

- [x] 15. 将 active target 从 macOS xcodebuild 迁移到 macOS Electron
  - 将 active target 改为 `macos-electron`，plugin ID 同样为 `macos-electron`
  - `main.go` 只注册 Electron plugin，仍保持唯一具体 plugin 装配点
  - 移除当前 active xcodebuild plugin 路径和 xcodebuild target 配置
  - 不创建 `ios`、`android`、`web` 空壳 Go plugin
  - 在 `configs/examples/` 增加三个不可加载的 `.json.example` 配置
  - 保留 v1.0 xcodebuild 实现于 Git 里程碑提交，供未来 iOS plugin 迁移

- [x] 16. 新增最小 Electron fixture 并锁定工具链
  - 创建 `fixtures/sample-electron-app`，包含最小 BrowserWindow、`package.json` 和 `package-lock.json`
  - 锁定 Electron `45.1.0`、electron-builder `26.18.0`
  - 记录 Node `v24.19.0`、npm `11.17.0` 前置版本并在运行时检测
  - 首次执行 `npm ci` 获取 npm 依赖；`node_modules`、`dist` 和 `.app` 不提交
  - fixture 不包含嵌套 `.git`，由测试辅助逻辑初始化临时 Git 仓库

- [x] 17. 实现 `macos-electron` Build_Plugin
  - 实现严格 settings：`project_dir`、`output_dir`、`artifact_name`
  - 拒绝未知字段、绝对/逃逸路径和带目录的 artifact name
  - 检测 node、npm、ditto、plutil 和项目内 electron-builder
  - 用 argv 执行 `npm ci --no-audit --no-fund`
  - 用 argv 执行项目内 `electron-builder --mac dir --arm64 --publish never --config.directories.output=<absolute-output-dir>`
  - 禁用开发者签名身份自动发现，不提供签名、公证和发布凭据
  - 校验唯一 `.app`、`Info.plist`、Mach-O executable 和 Electron Framework
  - 用 `ditto -c -k --keepParent` 生成 zip 并返回 artifact candidate
  - 覆盖 npm 失败、electron-builder 失败、零/多 `.app`、路径越界和缺 package lock

- [x] 18. 更新 MCP 集成测试为 Electron 全链路
  - 本地 Git fixture 拉取后，通过 `build.start(target_id=macos-electron)` 触发真实构建
  - 轮询 `build.status` 到 `succeeded`，再调用 `build.artifact`
  - 校验 arm64 `.app`、Info.plist、Mach-O、Electron Framework、大小和 SHA-256
  - 校验 `ios`、`android`、`web` 未注册时返回 `invalid_target`
  - 保留忙冲突、未知 job、artifact 未就绪和重启 interrupted 测试
  - 测试报告分开写明本地 fixture、真实 GitLab、真实 maker/mako 和 Docker 边界

- [x] 19. 更新架构与安全门禁
  - Property 1 静态检查扩展到 npm/electron/electron-builder/xcodebuild/gradle 等具体目标知识
  - 确认平台核包不 import 任何 `internal/plugins/*`
  - 确认 `main.go` 仍是唯一具体 plugin 装配点
  - Property 5 继续用唯一哨兵 token 搜索 argv、job JSON、日志和 MCP 结果
  - 增加检查：Electron child process 不继承 npm/Apple/发布凭据
  - 明确 fixture 使用公开 npm registry，不注入 npm token；私有 registry 认证后置

- [x] 20. 更新启动配置与文档
  - 将 active 配置改为 `configs/macos-electron.json`
  - README 写清四种构建目标、当前仅 `macos-electron` 可用、其他目标不注册空壳
  - README 写清 npm 依赖安装、版本锁定和首次构建可能联网
  - 明确 Docker 后置及翻盘条件
  - 明确 `.app` zip 为首个 artifact，DMG、签名、公证、发布后置

- [x] 21. v1.1 总验收
  - 运行 `go test ./...`、`go vet ./...`
  - 单独真跑 Property 1 和 Property 5
  - 生成并保留真实 Electron arm64 `.app` zip
  - 记录 job ID、commit、artifact path、size、SHA-256
  - 手工解压并确认样例 Electron 窗口可启动
  - 如实分开报告：本机 fixture 已验证、真实 GitLab 待配置、真实 maker/mako 未验证、Docker 未验证
