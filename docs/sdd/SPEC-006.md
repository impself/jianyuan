# SPEC-006：Windows 容器隔离执行器、Semgrep 旁路与 MCP 透传

- **状态**：`draft`
- **里程碑**：M1 硬核底座
- **前置依赖**：[SPEC-003](SPEC-003.md)
- **对应总规格**：[规格 03 第 6 节](../specs/03-运行时协议与隔离执行.md) · [规格 05 第 1 节](../specs/05-桌面界面与质量验收标准.md)

---

## 1. 最小闭环目标

建立统一的受控外部执行防线，所有外部进程（构建、单测、终端、PoC、Semgrep、Skill 脚本、命令型 MCP）全部收口到本模块：
- 自动探测本机 **Docker Desktop 或 Podman**；
- 执行强制施加 **五重隔离**（`--network=none` 默认断网、禁读目录只读空挂载遮罩、`--cpus/--memory/--pids-limit` 限额、`--security-opt=no-new-privileges`、按 `yuanjian.run_id` label 退出回收）；
- 实现 **容器化 Semgrep 旁路执行器**（结果归一化为 `StaticSignal`）与 **命令型 MCP stdio 容器透传**；
- **无容器优雅降级**：Docker/Podman 不可用时统一拒绝外部执行并记 `executions(status='blocked')`，只读阅读/对话/Worktree 编辑照常运行；
- 前端接入底部折叠 **`xterm.js`** 终端实时渲染容器输出流；
- **M1 里程碑收口（建立开发期 G0 基线）**：待 `SPEC-004`、`SPEC-005` 与本 Spec 全部完成后，系统已具备完整的「原生 Pi + Worktree 修改 + 容器编译测试」基础编码能力；此时在 **开发基准集（`eval/dev-bench/`，与最终独立验收集严格分离）** 上关闭全部智能增强开关跑完 **G0（平台内原生 Pi 基线）**，留档至 `eval/dev-bench/baseline-g0.json` 供 M2 消融调试对比。

## 2. 严格越界清单

- 不实现漏洞 PoC 自动编写与补丁判据编排（留给 `SPEC-011`）；
- 不实现自动触发编码评审流程（留给 `SPEC-008`）。

---

## 3. 精确文件与接口契约

```text
internal/sandbox/
├── runtime.go           # ContainerRuntime 检测 (docker / podman / none) 与孤儿容器 label 清理
├── runner.go            # RunIsolated(ctx, ExecSpec) 五重隔离参数装配、流式输出推送、日志存 Artifact、写入 executions
├── semgrep.go           # 容器化 semgrep scan --json 调用与 StaticSignal 归一化解析
├── mcp_bridge.go        # 命令型 MCP 容器内 stdio 透传与授权撤销即杀容器
└── sandbox_test.go      # 分别覆盖无容器降级测试 + 有容器五重隔离实证测试

frontend/src/components/
└── TerminalDrawer.tsx   # xterm.js 底部折叠抽屉 + 容器状态徽章 + 历史日志回放
```

---

## 4. 关键边界条件

1. **禁读目录逃逸测试**：在项目内放 `.env`（含哨兵字符串 `SECRET_CANARY_999`）并加入 `denied_paths`，容器内运行 `cat /workspace/.env` 必须读不到该哨兵字符串（被空只读挂载遮罩）。
2. **默认断网实证**：未授权网络时容器内尝试连接外部 IP/DNS 必须立即失败。
3. **超时强杀无残留**：运行 `sleep 60` 并设 2 秒超时，2 秒后立即强杀容器、`status='timeout'`，且 `docker ps -a --filter label=yuanjian.app=1` 为空。
4. **无容器彻底拒绝**：强制关闭/模拟无容器运行时，申请终端、构建、Semgrep、Skill 脚本、命令型 MCP 全部返回 `ErrContainerUnavailable` 且在 `executions` 留存 `blocked` 记录。

---

## 5. 原子任务拆解

- **T1**：实现 `runtime.go` 自动探测 Docker/Podman 与启动/退出孤儿清理。
- **T2**：实现 `runner.go` 五重隔离、Windows 路径转换、流式 stdout/stderr 经 SSE 推送并落盘 Artifact 与 `executions`。
- **T3**：实现 `semgrep.go` 旁路调用与 JSON 结果归一化。
- **T4**：实现 `mcp_bridge.go` 命令型 MCP 容器透传及 `SKILL.md` 默认只读校验。
- **T5**：前端集成 `@xterm/xterm` 底部抽屉与顶部容器状态指示，分别在有/无容器环境下跑通验收。
- **T6（M1 收口：留档开发基准集 G0）**：确认 `SPEC-004/005/006` 全绿后，在 `eval/dev-bench/`（开发基准集）通过 Yuanjian 统一平台入口运行 G0（全关闭智能 Feature Flag），冻结开发期 G0 成绩至 `eval/dev-bench/baseline-g0.json`。

---

## 6. 验收命令与通过条件（DoD）

```powershell
$env:CGO_ENABLED="1"
go test -v -race -tags "sqlite_fts5 sqlite_json" ./internal/sandbox/...
```
- [ ] 无容器测试：5 类外部执行全部被拒并写入 `executions(status='blocked')`，只读对话不受影响；
- [ ] 有容器实测：禁读目录 `.env` 哨兵不可读、默认断网生效、超时容器被强杀零残留；
- [ ] 桌面端底部 `xterm.js` 抽屉可实时看到 ANSI 彩色输出并在结束后回放历史日志；
- [ ] M1 三件套齐备后，已在开发基准集（`eval/dev-bench/`）留档 `baseline-g0.json`（含通过率、冗余率、Token 与耗时，**未触碰独立验收集**）。
