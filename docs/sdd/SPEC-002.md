# SPEC-002：Pi Runner 薄壳、JSONL 工具接管与回环 ModelProxy

- **状态**：`ready`
- **里程碑**：M0 最小闭环 MVP（第 2 / 3 步）
- **前置依赖**：[SPEC-001](SPEC-001.md) 通过
- **对应总规格**：[规格 03：运行时协议与隔离执行](../specs/03-运行时协议与隔离执行.md)

---

## 1. 最小闭环目标

打通 **Go 控制面 ↔ `pi-runner`（官方 Pi SDK）↔ 本机回环 `ModelProxy` ↔ 真实 LLM** 的完整控制闭环：
- `pi-runner` 以子进程运行官方 `@earendil-works/pi-coding-agent@1.10.0`，**完全禁用 Pi 内置文件/Shell 工具**，仅注册 Go 下发的只读代理工具（本步先接 `read_file` 与 `list_dir` 两个最小工具）；
- Go 启动本机回环 `ModelProxy` 托管供应商 API Key（Windows DPAPI 加密存储），拦截转发模型请求，写入 `model_calls`（Token + 估算费用 + 简单上限熔断 + 崩溃未知不重发）；
- 主进程退出或取消时，通过 Windows Job Object 100% 回收 `pi-runner` 子进程。

做完本 Spec 后，用一个 Go 集成测试/小 CLI 就能真正发起多轮对话、触发 Pi 调用 Go 代理的 `read_file` 读取测试文件并流式打印回复，同时在 SQLite 里查到真实 `model_calls` 账目！

## 2. 严格越界清单（本 Spec 绝对不做）

- 不做 Wails 桌面界面与 React；
- 不做代码写入工具、不做 Worktree、不做 Docker 容器；
- 不做 8 并发 ScanFlow 调度（本步只验证单会话生命周期与多会话句柄独立）。

---

## 3. 精确文件与接口契约

### 3.1 新增目录与文件
```text
pi-runner/
├── package.json                          # 精确锁定 "@earendil-works/pi-coding-agent": "1.10.0"
├── tsconfig.json
└── src/
    ├── index.ts                          # stdin/stdout 双向 JSONL 主循环（单行 ≤ 4MiB，stderr 专打日志）
    ├── protocol.ts                       # Go ↔ Runner 协议类型定义（v=1）
    └── bridge-tools.ts                   # 禁用内置工具，将 customTools.execute 桥接为 tool_call/tool_result

internal/secrets/
└── dpapi_windows.go                      # Windows CryptProtectData / CryptUnprotectData 加密存取供应商 Key

internal/modelproxy/
├── proxy.go                              # 127.0.0.1:0 随机端口回环代理、run_token 校验、Key 注入、熔断拦截
├── ledger.go                             # model_calls 写入: sending → settled / released / unknown; StartupRecover()
└── proxy_test.go                         # Mock 上游 HTTP Server 压测: 密钥不泄漏、超限返回429、崩溃标unknown

internal/piworker/
├── protocol.go                           # JSONL 帧结构（对应规格 03 第 2.3 节）
├── job_windows.go                        # Windows Job Object (KILL_ON_JOB_CLOSE) 绑定子进程
├── worker.go                             # Spawn(), SendPrompt(), Cancel(), Close() + 工具回调分发器
└── worker_test.go                        # 真实拉起 node pi-runner/dist/index.js 联调测试
```

### 3.2 核心 Go 接口签名
```go
// internal/modelproxy
type RunGuard struct {
    RunToken       string
    TaskID         string
    SessionID      string
    Provider       string
    MaxCostUSD     float64 // 0 表示不限
    MaxSteps       int
}
func (p *Proxy) RegisterRun(g RunGuard) (proxyURL string)
func (p *Proxy) RevokeRun(runToken string)
func (p *Proxy) RecoverUnknownCalls(ctx context.Context) (int, error) // 启动时将遗留 sending 置 unknown

// internal/piworker
type ToolHandler func(ctx context.Context, toolName string, args json.RawMessage) (content string, artifactID string, err error)
type EventSink func(ev RunnerEvent)

func Spawn(ctx context.Context, cfg SpawnConfig, tools ToolHandler, onEvent EventSink) (*Worker, error)
func (w *Worker) Prompt(ctx context.Context, text string, maxTurns int) (*TurnResult, error)
func (w *Worker) Cancel() error
func (w *Worker) Close() error
```

---

## 4. 关键边界条件

1. **API Key 零泄漏验证**：子进程 `pi-runner` 启动时的 `cmd.Env` 仅包含白名单键（`PATH`, `YUANJIAN_PROXY_URL`, `YUANJIAN_RUN_TOKEN`, `YUANJIAN_SESSION_DIR`）；即便在子进程内打印 `process.env` 也绝不能出现任何 API Key。
2. **工具绕过拦截**：即使 Prompt 诱导模型调用内置 `bash` 或读 `denied_paths` 内的 `.env`，`pi-runner` 中不存在 `bash` 工具且 Go `ToolHandler` 拒绝越界路径返回明确错误。
3. **单行 4 MiB 保护**：若 `ToolHandler` 返回超长文本（如 > 256 KiB），Go 自动存入 `artifacts/` 并截断正文附 `artifact_id`，防止撑爆 JSONL 管道或上下文。
4. **崩溃不重发**：模拟进程在 `state='sending'` 时强退，重跑 `RecoverUnknownCalls` 后该笔 `call_id` 转为 `unknown`，绝不自动发起二次 HTTP 请求。
5. **异常退出无僵尸**：杀死测试父进程或调用 `Close()` 后，任务管理器中不得遗留 `node.exe` 子进程。

---

## 5. 原子任务拆解

- **T1**：搭建 `pi-runner/`，安装锁定版本 Pi SDK，参照 [openCode/pi 显式配置示例](../../openCode/pi/packages/coding-agent/examples/sdk/12-full-control.ts) 编写 `index.ts` 与 `bridge-tools.ts`，构建 `dist/index.js`。
- **T2**：实现 `internal/secrets/dpapi_windows.go` 并编写加密/解密单测。
- **T3**：实现 `internal/modelproxy`（回环监听、Token 鉴权、Header 注入、SSE/非流式响应透传与 Token 解析、轻量上限拦截、`model_calls` 状态机）及基于本地 `httptest.Server` 的全自动单测。
- **T4**：实现 `internal/piworker`（Windows Job Object、`stdin/stdout` JSONL 编解码、`ToolHandler` 回调、超时与 `Cancel`）。
- **T5**：实现四层分级测试（见第 6 节：协议单测 + `httptest.Server` 故障单测 + 真实 Pi SDK 集成测试 + **必跑真实模型端到端验收测试**）。

---

## 6. 分层测试界定、验收命令与通过条件（DoD）

| 测试层次 | 验证目标 | 能否独立签收 SPEC-002 |
| --- | --- | --- |
| 协议单元测试 | JSONL 消息格式、状态转换、4 MiB 长度限制 | 否 |
| `httptest.Server` 故障测试 | 断连转 `unknown`、超时、429 费用/步数熔断、Key 零泄漏 | 否 |
| 真实 Pi SDK 集成测试 | 官方 SDK 1.10.0、便携 Node 子进程、禁用内置工具与工具回调 | 否 |
| **真实模型端到端验收** | 实际模型端点调用、`read_file` 工具执行、流式回复与 `model_calls settled` 记录 | **必须通过** |

```powershell
# 1. 构建 pi-runner
Push-Location pi-runner; npm ci; npm run build; Pop-Location

# 2. 日常自动化测试（协议单测 + httptest 故障测试 + Pi SDK 子进程集成测试）
$env:CGO_ENABLED="1"
go test -v -race -tags "sqlite_fts5 sqlite_json" ./internal/secrets/... ./internal/modelproxy/... ./internal/piworker/...

# 3. 签收必跑：真实模型端到端验收测试（须配置已授权的真实云端或本地模型端点）
go test -v -tags "sqlite_fts5 sqlite_json real_llm" -run TestRealModelEndToEnd ./internal/piworker/...
```

**必须同时满足以下全部结果方可签收为 `done`（缺少真实模型实测只能记 `待验收/受阻`）**：
- [ ] `pi-runner` 真实启动并输出 `{"type":"ready","sdk_version":"1.10.0",...}`；
- [ ] 核验 `pi-runner` 环境中不存在供应商 API Key，且内置 `bash`/`write`/`edit` 工具不可调用；
- [ ] `httptest.Server` 故障测试通过：超额返回 `429` 阻断后续请求、`RecoverUnknownCalls` 将遗留 `sending` 转为 `unknown` 且零重发；
- [ ] **真实模型端到端验收通过**：真实模型经 `ModelProxy` 完整跑通 `prompt → tool_call(read_file) → Go 校验权限返回 → text_delta → turn_end`，SQLite `model_calls` 正确记为 `settled` 并留存原始日志证据；
- [ ] 测试结束确认无残留 `node.exe` 子进程。
