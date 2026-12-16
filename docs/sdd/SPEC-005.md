# SPEC-005：MinGit 影子基线、独占 Worktree 写锁与 Monaco 逐 Hunk 审批

- **状态**：`draft`
- **里程碑**：M1 硬核底座
- **前置依赖**：[SPEC-003](SPEC-003.md)
- **对应总规格**：[规格 03 第 5 节](../specs/03-运行时协议与隔离执行.md) · [DESIGN.md](../../DESIGN.md)

---

## 1. 最小闭环目标

打通安全受控的代码修改基础设施：
- 封装内嵌 **MinGit**，同时支持 **Git 仓库** 与 **普通文件夹（数据目录影子裸仓，原目录零 `.git` 污染）** 创建独立 Worktree；
- 用 SQLite `worktree_leases` 强制实现 **同项目活跃修改全程串行**，同时提供 **「保存草案并释放写锁（Shelve Draft）」** 与 **「恢复草案（Resume Draft）」**，避免单个长审批修复单阻塞其他日常开发任务；
- 给 Coding Pi 会话开放受控 Worktree 写入工具（`edit_worktree_file`、`write_worktree_file`），前端集成 **Monaco DiffEditor** 支持 **「功能修改（feature）」与「伴随清理（cleanup）」分栏独立逐 Hunk 勾选审批**、重算 `selection_hash` 与落盘前原文件 SHA-256 防冲突保护。

## 2. 严格越界清单

- 不做合入前独立评审 Agent 与容器编译测试（留给 `SPEC-006` / `SPEC-008`）；
- 不做 Git Push / PR 远程门禁（留给 `SPEC-008`）。

---

## 3. 精确文件与接口契约

```text
internal/gitws/
├── mingit.go            # 定位内嵌 MinGit，统一封装超时/环境变量/UTF-8 路径配置 (-c core.quotepath=false)
├── shadow.go            # 普通目录影子裸仓 (<DATA_DIR>/shadow-git/<id>.git) 基线快照与 Worktree 切出
├── lease.go             # AcquireLease() / ReleaseLease() / ShelveDraft() / ResumeDraft() (释放写锁与恢复重核)
├── hunks.go             # Unified Diff 分组解析(feature/cleanup)、按选中 Hunk 组装 patch、计算 selection_hash、防冲突应用
└── gitws_test.go        # 覆盖普通目录/Git目录、并发抢锁排队、Shelve释放与恢复重核、分组Hunk应用、原文件冲突中止

frontend/src/components/
└── DiffApprovalPanel.tsx # Monaco DiffEditor + 功能/清理双分栏复选框 + 暂存草案释放锁按钮 + 冲突提示
```

---

## 4. 关键边界条件

1. **普通目录零污染**：在无 `.git` 文件夹上发起修改、审批应用并释放后，用户原目录中绝对不得出现 `.git` 目录或临时文件。
2. **改选 Hunk 失效旧批准**：用户勾选 Hunk 1+2 后取消 Hunk 2，`selection_hash` 必须立即变化，之前针对旧哈希的检查/批准状态必须自动失效。
3. **落盘冲突零覆盖**：审批弹窗打开期间，人工用记事本改了原文件某一行；点击「应用所选修改」时，Go 比对 SHA-256 不一致，**立即中止应用**，原文件保持用户版本，Worktree 草案完整保留。
4. **写锁排他 + 暂存草案不阻塞**：同项目同时发起两个修改任务，第二个排队；对第一个点击「保存草案并释放写锁」后，任务转为 `shelved` 且 `worktree_leases` 立即释放，第二个立刻获得写锁继续编码；后续恢复第一个草案时，必须重新核对最新基线 SHA-256 与选区哈希。

---

## 5. 原子任务拆解

- **T1**：实现 `mingit.go` 与 `shadow.go`，支持中文路径与 CRLF 保留。
- **T2**：实现 `lease.go`（`worktree_leases` 事务抢锁/释放 + 崩溃重启清理）及并发单测。
- **T3**：实现 `hunks.go`（Diff 解析、选区 Patch 构造、原文件 SHA-256 防冲突校验与原子应用）。
- **T4**：将 `edit_worktree_file` 接入编码模式 Pi 工具路由，暴露 Wails Service 方法。
- **T5**：前端接入 `@monaco-editor/react` 实现 `DiffApprovalPanel.tsx` 联调完整审批流。

---

## 6. 验收命令与通过条件（DoD）

```powershell
$env:CGO_ENABLED="1"
go test -v -race -tags "sqlite_fts5 sqlite_json" ./internal/gitws/...
Push-Location frontend; npm run build; Pop-Location
```
- [ ] 普通目录完成一次 AI 改代码 → 仅勾 1 个 Hunk 应用 → 原目录无 `.git` 且仅该 Hunk 生效；
- [ ] 并发发起第二个同项目修改任务确认处于排队状态；对第一个执行「保存草案并释放写锁」后第二个立即启动，随后恢复第一个草案时确认重新核对基线与选区；
- [ ] 审批前手工修改原文件，点击应用触发冲突拦截且用户手工修改 100% 保留。
