# SPEC-003：Wails v3 桌面壳、工作区版本快照与双模式对话 MVP

- **状态**：`ready`
- **里程碑**：M0 最小闭环 MVP（第 3 / 3 步 —— **完成后形成第一个可交互桌面 MVP**）
- **前置依赖**：[SPEC-001](SPEC-001.md)、[SPEC-002](SPEC-002.md) 全部通过
- **对应总规格**：[arch.md](../../arch.md) · [DESIGN.md](../../DESIGN.md) · [规格 03](../specs/03-运行时协议与隔离执行.md)

---

## 1. 最小闭环目标

交付 **第一个真正能点开、能选目录、能跟 AI 流式聊代码、且编码与审计双模式独立隔离的 Windows 11 桌面应用 MVP**：
- Wails v3 单进程承载 React 19（Tailwind + shadcn/ui + Zustand）桌面窗口；
- 用户点「打开文件夹」选中任意本地普通目录或 Git 仓库，配置禁读目录（默认屏蔽 `.env`/`.git`/`secrets`），系统生成 `revisions` SHA-256 文件清单（普通目录绝不建 `.git`）；
- 用户在左侧导航自由切换 **编码工作台** 与 **安全审计（侧边对话基础壳）**：两边各有独立 `sessions`（独立 `pi_session_path`）与草稿，切换**零模型请求**；
- 在设置页配置真实模型供应商与 API Key（经 DPAPI 加密保存），即可在对话中用 `@` 引用文件并实时流式接收 Pi 回复，刷新/重启窗口后历史消息与草稿完好恢复，关闭窗口零残留进程。

> 注：M0 阶段仅具只读与对话能力，尚无 Worktree 修改与容器测试环境，因此 **G0（原生 Pi）编码开发基准延后至 M1 底座齐备（`SPEC-006` 完工）时在同一产品入口建立**。

## 2. 严格越界清单（本 Spec 绝对不做）

- 不做 Tree-sitter 静态分析、不做死代码过滤（留给 `SPEC-004`/`007`）；
- 不做 Git Worktree 改代码与 Monaco Diff 审批（留给 `SPEC-005`）；
- 不做 Docker 容器与 `xterm.js` 终端（留给 `SPEC-006`）；
- 不做审计六阶段流水线（本步安全审计页只保留独立主会话和清晰占位入口，确保双会话隔离架构先跑通）。

---

## 3. 精确文件与接口契约

### 3.1 新增目录与文件
```text
cmd/yuanjian/
└── main.go                               # Wails v3 启动、加载前端产物、注册 Go Services、退出回收 Worker

internal/workspace/
├── scanner.go                            # OpenProject(), CreateRevision(), IsPathAllowed(), ReadAllowedSlice()
└── scanner_test.go                       # 普通目录/Git目录、中文路径、禁读目录防逃逸(../../.env)测试

internal/app/
├── project_service.go                    # Wails Service: OpenFolderDialog, ListRecent, UpdateScope, RefreshRevision
├── chat_service.go                       # Wails Service: OpenModeSession, SaveDraft, SendPrompt, CancelPrompt
├── settings_service.go                   # Wails Service: SaveProviderConfig, ListProviders
└── sse.go                                # 本地回环 SSE (/api/events?task_id=...&after_seq=...) 带随机 Token 鉴权

frontend/
├── package.json                          # react 19, vite, tailwindcss, shadcn/ui, zustand, lucide-react
├── src/
│   ├── App.tsx                           # 顶部项目/版本栏 + 左侧五大导航骨架（项目/编码/审计/任务/设置）
│   ├── stores/useWorkspaceStore.ts       # codingDraft / auditDraft 双模式独立持久化状态
│   └── views/
│       ├── ProjectsView.tsx              # 欢迎页「打开文件夹」+ 最近项目 + 禁读目录配置
│       ├── CodingView.tsx                # 文件树 + 主对话流 + @文件引用选择器
│       ├── AuditView.tsx                 # 独立审计会话壳 + 六阶段流水线入口占位
│       └── SettingsView.tsx              # 供应商模型配置 + API Key(写完隐藏原值) + 轻量用量统计展示
```

### 3.2 关键安全校验契约（`internal/workspace`）
- **路径逃逸防护**：所有 AI 通过 `read_file` / `list_dir` 传入的路径必须经 `filepath.Clean` + 解析符号链接（`filepath.EvalSymlinks`）后验证严格落在 `project.root_path` 之下，且不命中任一 `denied_paths` 前缀/glob；违规直接返回 `ErrPathDenied` 并记录日志。
- **双模式零开销切换**：前端切换 `编码 ↔ 审计` 仅调用 `SaveDraft` 与切换展示已加载会话，Go 侧**禁止**在此路径触发任何 `piworker.Prompt` 或 `ModelProxy` 调用。

---

## 4. 关键边界条件

1. **符号链接与 `../` 越界读**：测试目录下放一个指向系统外文件的软链或传入 `../secret.txt`，`ReadAllowedSlice` 必须 100% 拒绝。
2. **刷新不重复计费**：页面执行刷新（F5）后，仅通过 `after_seq` 恢复历史事件与会话消息，`model_calls` 记录数不得增加。
3. **无网络/未配 Key 友好提示**：未配 API Key 时仍可正常打开项目、浏览允许文件树、切换视图；点击发送时前端给出明确引导，不崩溃。
4. **关闭窗口全量清理**：点击右上角关闭窗口，1 秒内 Go 主进程与所有 `pi-runner` Node 子进程全部退出。

---

## 5. 原子任务拆解

- **T1**：实现 `internal/workspace`（目录识别、禁读规则、路径逃逸防护、SHA-256 Revision 清单生成）及完备单测。
- **T2**：实现 `internal/app` 三个核心 Wails Service 与本地回环 SSE 事件流，对接 `SPEC-001` Store 与 `SPEC-002` PiWorker/ModelProxy。
- **T3**：初始化 `cmd/yuanjian/main.go`（Wails v3 窗口与原生目录选择框）和 `frontend/`（React 19 + Tailwind + shadcn/ui 五大导航壳）。
- **T4**：实现 `ProjectsView`、`CodingView`（含 `@` 文件引用与流式对话）、`AuditView`（独立会话壳）、`SettingsView`（DPAPI 密钥保存）。
- **T5**：真实构建启动 Windows 桌面窗口，端到端走一遍打开目录、双模式切换、发消息调工具与关闭退出。

---

## 6. 验收命令与通过条件（DoD）

```powershell
# 1. Go 侧全量测试
$env:CGO_ENABLED="1"
go test -v -race -tags "sqlite_fts5 sqlite_json" ./internal/...

# 2. 前端类型检查与构建
Push-Location frontend; npm ci; npm run build; Pop-Location

# 3. Wails v3 构建并启动真实桌面端冒烟验证
wails3 build
```

**必须同时满足以下全部结果方可通过（M0 MVP 里程碑达成！）**：
- [ ] 真实打开 Windows 桌面窗口，选择普通文件夹后确认未生成 `.git`，选择 Git 仓库后顶部正确显示当前分支与提交；
- [ ] 在编码与审计各自输入不同草稿并来回切换 3 次、重启应用 1 次：草稿与各自 Pi 会话独立保留，切换期间 `model_calls` 增量严格为 `0`；
- [ ] 在编码模式用 `@` 引用文件并提问，真实观察到流式回复与 `read_file` 工具调用日志，且 `denied_paths` 内的 `.env` 被明确拒绝；
- [ ] 关闭应用窗口后，系统进程列表确认无残留 `yuanjian.exe` 或 `node.exe`。
