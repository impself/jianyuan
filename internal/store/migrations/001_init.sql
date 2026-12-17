-- 001_init.sql —— Yuanjian 初始 Schema。
-- 表、索引与 FTS5 虚表的定义逐字取自 docs/specs/04-数据模型与核心状态机.md 第 2 节
-- （18 张核心表 + knowledge_fts + 7 个索引）。
-- 注意：本文件一旦被任何数据库应用过，其内容 SHA-256 就会记入 schema_migrations。
-- 之后的结构变更必须新增迁移文件（002_xxx.sql）；修改已应用的文件会让 Open 直接报错。

-- 1. 项目与范围配置
CREATE TABLE projects (
    project_id      TEXT PRIMARY KEY,
    root_path       TEXT NOT NULL UNIQUE,       -- Windows 规范化绝对路径
    name            TEXT NOT NULL,
    is_git_repo     INTEGER NOT NULL DEFAULT 0, -- 0=普通目录, 1=Git仓库
    allowed_paths        TEXT NOT NULL DEFAULT '["."]', -- JSON 数组
    denied_paths         TEXT NOT NULL DEFAULT '[".env",".git","secrets"]', -- 安全禁读目录（JSON 数组）
    context_ignore_paths TEXT NOT NULL DEFAULT '[]', -- 用户检索降噪偏好（与代码死活解耦）
    gate_preset          TEXT NOT NULL DEFAULT 'personal' CHECK (gate_preset IN ('personal','team','strict')),
    settings_json   TEXT NOT NULL DEFAULT '{}', -- 模型默认、Semgrep开关、高风险路径规则等
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL
);

-- 2. 锁定文件清单的版本快照
CREATE TABLE revisions (
    revision_id      TEXT PRIMARY KEY,
    project_id       TEXT NOT NULL REFERENCES projects(project_id) ON DELETE CASCADE,
    base_revision_id TEXT REFERENCES revisions(revision_id),
    git_branch       TEXT,
    commit_oid       TEXT,
    manifest_hash    TEXT NOT NULL,             -- 所有允许文件 (path, sha256) 排序后的总摘要
    manifest_art_id  TEXT NOT NULL,             -- 完整文件清单 JSON Artifact
    created_at       INTEGER NOT NULL
);
CREATE INDEX idx_revisions_project ON revisions(project_id, created_at DESC);

-- 3. L1 Tree-sitter 符号表（同时服务 Coding 死代码过滤与安全可达性分析）
CREATE TABLE symbols (
    revision_id        TEXT NOT NULL REFERENCES revisions(revision_id) ON DELETE CASCADE,
    path               TEXT NOT NULL,
    symbol_ref         TEXT NOT NULL,           -- 如 "pkg/auth.VerifyJWT" 或 "parser.c::parse_hdr"
    kind               TEXT NOT NULL,           -- function | method | class | struct | route
    language           TEXT NOT NULL,
    start_line         INTEGER NOT NULL,
    end_line           INTEGER NOT NULL,
    file_hash          TEXT NOT NULL,
    reachability       TEXT NOT NULL DEFAULT 'unknown' CHECK (reachability IN ('entry','reachable','unreferenced','unreachable','unknown')),
    is_deprecated      INTEGER NOT NULL DEFAULT 0, -- 1=带 @deprecated 声明（仅抑制复用推荐，不屏蔽阅读）
    attacker_reachable INTEGER NOT NULL DEFAULT 0,
    entry_distance     INTEGER NOT NULL DEFAULT -1, -- -1 表示不可达，0 表示外部入口
    PRIMARY KEY (revision_id, path, symbol_ref)
);
CREATE INDEX idx_symbols_reachability ON symbols(revision_id, reachability, attacker_reachable);

-- 4. L1 调用图边
CREATE TABLE symbol_edges (
    revision_id   TEXT NOT NULL REFERENCES revisions(revision_id) ON DELETE CASCADE,
    caller_path   TEXT NOT NULL,
    caller_ref    TEXT NOT NULL,
    callee_path   TEXT NOT NULL,
    callee_ref    TEXT NOT NULL,
    confidence    TEXT NOT NULL DEFAULT 'exact' CHECK (confidence IN ('exact','heuristic')),
    PRIMARY KEY (revision_id, caller_path, caller_ref, callee_path, callee_ref)
);
CREATE INDEX idx_edges_callee ON symbol_edges(revision_id, callee_path, callee_ref);

-- 5. Pi 会话（编码、审计主会话及各后台独立会话）
CREATE TABLE sessions (
    session_id        TEXT PRIMARY KEY,
    project_id        TEXT NOT NULL REFERENCES projects(project_id) ON DELETE CASCADE,
    revision_id       TEXT NOT NULL REFERENCES revisions(revision_id),
    mode              TEXT NOT NULL CHECK (mode IN ('coding','audit')),
    role              TEXT NOT NULL CHECK (role IN ('main','reviewer','hunter','verifier','patch_prover','cleanup')),
    pi_session_path   TEXT NOT NULL UNIQUE,     -- <DATA_DIR>/sessions/<id>.jsonl
    parent_session_id TEXT REFERENCES sessions(session_id),
    draft_text        TEXT NOT NULL DEFAULT '', -- 切换视图保留的未发送草稿
    updated_at        INTEGER NOT NULL
);

-- 6. ScanFlow 统一任务表
CREATE TABLE tasks (
    task_id         TEXT PRIMARY KEY,
    project_id      TEXT NOT NULL REFERENCES projects(project_id) ON DELETE CASCADE,
    revision_id     TEXT NOT NULL REFERENCES revisions(revision_id),
    base_rev_id     TEXT REFERENCES revisions(revision_id),
    parent_task_id  TEXT REFERENCES tasks(task_id),
    session_id      TEXT REFERENCES sessions(session_id),
    kind            TEXT NOT NULL CHECK (kind IN (
                        'coding_edit','coding_review','deadcode_cleanup',
                        'audit_change','audit_business','audit_full','audit_recheck',
                        'repair'
                    )),
    state           TEXT NOT NULL CHECK (state IN (
                        'queued','running','waiting_approval','shelved','paused',
                        'completed','partial','failed','cancelled'
                    )),
    current_stage   TEXT NOT NULL DEFAULT 'init', -- 审计对应 stage0..stage5
    priority        INTEGER NOT NULL DEFAULT 100,
    retry_count     INTEGER NOT NULL DEFAULT 0,   -- 返工共享计数（默认上限 2）
    limits_json     TEXT NOT NULL DEFAULT '{}',   -- 轻量护栏: max_cost_usd, max_steps, max_duration_sec, max_concurrency
    config_json     TEXT NOT NULL DEFAULT '{}',   -- 场景参数、业务文档引用、修复单关联 finding_occurrence_id
    draft_art_id    TEXT,                         -- shelved 草案暂存时的分组补丁包 Artifact（释放写锁后可恢复）
    summary_art_id  TEXT,                         -- 阶段检查点或最终覆盖快照 Artifact
    pause_reason    TEXT,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL,
    ended_at        INTEGER
);
CREATE INDEX idx_tasks_project_state ON tasks(project_id, state, created_at DESC);

-- 7. 任务事件流（按 seq 单调递增，支撑 SSE 断线重放与审计追踪）
CREATE TABLE task_events (
    task_id      TEXT NOT NULL REFERENCES tasks(task_id) ON DELETE CASCADE,
    seq          INTEGER NOT NULL,
    kind         TEXT NOT NULL,                 -- stage_changed | progress | paused | approval_needed | finished | error
    payload_json TEXT NOT NULL,
    created_at   INTEGER NOT NULL,
    PRIMARY KEY (task_id, seq)
);

-- 8. 项目级独占写锁（确保同项目修改全程串行）
CREATE TABLE worktree_leases (
    project_id    TEXT PRIMARY KEY REFERENCES projects(project_id) ON DELETE CASCADE,
    task_id       TEXT NOT NULL UNIQUE REFERENCES tasks(task_id) ON DELETE CASCADE,
    worktree_path TEXT NOT NULL,
    selection_hash TEXT,                        -- 当前用户勾选的 Hunk 组合摘要
    acquired_at   INTEGER NOT NULL
);

-- 9. 安全审计阶段 1 切片工作项（A / B / C 分档）
CREATE TABLE work_items (
    item_id        TEXT PRIMARY KEY,
    task_id        TEXT NOT NULL REFERENCES tasks(task_id) ON DELETE CASCADE,
    file_path      TEXT NOT NULL,
    entry_symbol   TEXT,                        -- 大文件二次切分时的入口符号，整文件为 NULL
    tier           TEXT NOT NULL CHECK (tier IN ('A','B','C')),
    risk_score     REAL NOT NULL DEFAULT 0,
    state          TEXT NOT NULL CHECK (state IN ('queued','running','completed','skipped','failed')),
    brief_art_id   TEXT,                        -- 阶段 0 静态简报 JSON Artifact
    session_id     TEXT REFERENCES sessions(session_id),
    skip_reason    TEXT,
    updated_at     INTEGER NOT NULL
);
CREATE INDEX idx_work_items_task_tier ON work_items(task_id, tier, risk_score DESC);

-- 10. 漏洞长期档案（跨版本稳定 ID）
CREATE TABLE findings (
    finding_id    TEXT PRIMARY KEY,
    project_id    TEXT NOT NULL REFERENCES projects(project_id) ON DELETE CASCADE,
    title         TEXT NOT NULL,
    vuln_class    TEXT NOT NULL,                -- 如 buffer_overflow | sql_injection | auth_bypass | business_logic
    cwe_id        TEXT,
    canonical_id  TEXT REFERENCES findings(finding_id), -- 合并重复档案后指向主档案
    created_at    INTEGER NOT NULL
);

-- 11. 漏洞在具体版本的实例（处置状态 / 跨版本变化 / 依据有效性 / 五级证据阶梯）
CREATE TABLE finding_occurrences (
    occurrence_id   TEXT PRIMARY KEY,
    finding_id      TEXT NOT NULL REFERENCES findings(finding_id) ON DELETE CASCADE,
    task_id         TEXT NOT NULL REFERENCES tasks(task_id),
    revision_id     TEXT NOT NULL REFERENCES revisions(revision_id),
    file_path       TEXT NOT NULL,
    start_line      INTEGER NOT NULL,
    end_line        INTEGER NOT NULL,
    symbol_ref      TEXT,
    file_hash       TEXT NOT NULL,
    -- 核心四维状态（绝不混用）
    disposition     TEXT NOT NULL DEFAULT 'pending' CHECK (disposition IN (
                        'pending','confirmed','excluded','fixing','verifying','resolved','restricted_closed'
                    )),
    change_kind     TEXT NOT NULL DEFAULT 'new' CHECK (change_kind IN ('new','persisted','regressed','unchecked')),
    validity        TEXT NOT NULL DEFAULT 'valid' CHECK (validity IN ('valid','stale','needs_recheck')),
    evidence_level  TEXT NOT NULL DEFAULT 'E0' CHECK (evidence_level IN ('E0','E1','E2','E3','E4')),
    -- 严重度与详情引用
    severity        TEXT NOT NULL DEFAULT 'medium' CHECK (severity IN ('critical','high','medium','low','info')),
    acceptance_kind TEXT CHECK (acceptance_kind IN ('static','runtime','risk_accepted')),
    variant_round   INTEGER NOT NULL DEFAULT 0, -- 0=首轮狩猎, 1..3=变体循环轮次
    detail_art_id   TEXT NOT NULL,              -- 完整漏洞陈述、调用链、污点路径、根因与建议补丁 JSON
    updated_at      INTEGER NOT NULL
);
CREATE INDEX idx_occurrences_project_rev ON finding_occurrences(revision_id, disposition, evidence_level);

-- 12. 独立对抗盲复核记录（一经提交不可覆盖）
CREATE TABLE finding_reviews (
    review_id         TEXT PRIMARY KEY,
    occurrence_id     TEXT NOT NULL REFERENCES finding_occurrences(occurrence_id) ON DELETE CASCADE,
    round             INTEGER NOT NULL CHECK (round IN (1, 2)),
    session_id        TEXT NOT NULL REFERENCES sessions(session_id),
    model_name        TEXT NOT NULL,
    is_heterogeneous  INTEGER NOT NULL DEFAULT 0, -- 是否与 Hunter 异构模型
    package_art_id    TEXT NOT NULL,            -- 实际发给盲复核的中性材料包原件（用于核验隔离）
    verdict           TEXT NOT NULL CHECK (verdict IN ('support','reject','insufficient')),
    evidence_art_id   TEXT NOT NULL,            -- 支持依据、反证与缺失材料 JSON
    created_at        INTEGER NOT NULL,
    UNIQUE (occurrence_id, round)
);

-- 13. 受控容器执行与补丁判据记录
CREATE TABLE executions (
    execution_id    TEXT PRIMARY KEY,
    task_id         TEXT REFERENCES tasks(task_id),
    occurrence_id   TEXT REFERENCES finding_occurrences(occurrence_id),
    revision_id     TEXT NOT NULL REFERENCES revisions(revision_id),
    kind            TEXT NOT NULL CHECK (kind IN ('build','test','lint','semgrep','poc_repro','patch_proof','mcp','skill_script','terminal')),
    status          TEXT NOT NULL CHECK (status IN ('blocked','running','passed','failed','timeout','unknown')),
    runtime_backend TEXT,                       -- docker | podman | none
    image_ref       TEXT,
    isolation_json  TEXT NOT NULL DEFAULT '{}', -- 挂载、禁读遮罩、network=none、CPU/内存限额
    command_text    TEXT NOT NULL,
    build_art_hash  TEXT,                       -- 编译产物 SHA-256（防拿旧产物假验证）
    exit_code       INTEGER,
    output_art_id   TEXT,                       -- 完整 stdout/stderr 日志原件
    reason          TEXT,                       -- blocked/failed 原因
    started_at      INTEGER NOT NULL,
    ended_at        INTEGER
);

-- 14. 大文件原件索引（SHA-256 完整性核验与引用保护）
CREATE TABLE artifacts (
    artifact_id   TEXT PRIMARY KEY,
    project_id    TEXT REFERENCES projects(project_id) ON DELETE CASCADE,
    kind          TEXT NOT NULL,                -- manifest | diff | review | brief | log | poc | report_manifest | report_export
    sha256        TEXT NOT NULL,
    bytes         INTEGER NOT NULL,
    storage_path  TEXT NOT NULL,                -- 相对 <DATA_DIR>/artifacts/ 路径
    protected     INTEGER NOT NULL DEFAULT 0,   -- 1=被已发布报告或确认证据引用，禁止自动清理
    created_at    INTEGER NOT NULL
);

-- 15. L2–L4 知识库元数据（正文原件为 Markdown，支持离线重建 FTS5）
CREATE TABLE knowledge_entries (
    entry_id       TEXT PRIMARY KEY,
    project_id     TEXT REFERENCES projects(project_id) ON DELETE CASCADE, -- NULL 表示全局经验
    layer          TEXT NOT NULL CHECK (layer IN ('L2','L3','L4')),
    title          TEXT NOT NULL,
    markdown_path  TEXT NOT NULL,               -- 原件路径
    content_sha256 TEXT NOT NULL,
    status         TEXT NOT NULL DEFAULT 'candidate' CHECK (status IN ('candidate','active','stale','archived')),
    bindings_json  TEXT NOT NULL DEFAULT '[]',  -- [{path, symbol, file_hash}] 用于代码变更自动失效
    updated_at     INTEGER NOT NULL
);
-- FTS5 离线全文检索虚表（仅索引 status='active' 的条目，可随时 DROP/重建）
CREATE VIRTUAL TABLE knowledge_fts USING fts5(
    entry_id UNINDEXED,
    project_id UNINDEXED,
    layer UNINDEXED,
    title,
    body,
    tokenize = 'unicode61'
);

-- 16. 冻结报告快照与多格式导出记录
CREATE TABLE reports (
    report_id        TEXT PRIMARY KEY,
    project_id       TEXT NOT NULL REFERENCES projects(project_id) ON DELETE CASCADE,
    audit_task_id    TEXT NOT NULL REFERENCES tasks(task_id),
    revision_id      TEXT NOT NULL REFERENCES revisions(revision_id),
    version          INTEGER NOT NULL,
    manifest_art_id  TEXT NOT NULL,             -- 冻结的三区条目、证据摘要与当时人工决定快照
    exports_json     TEXT NOT NULL DEFAULT '[]',-- 历次导出记录 [{format, audience, path, status, at}]
    published_by     TEXT NOT NULL,
    published_at     INTEGER NOT NULL,
    UNIQUE (audit_task_id, version)
);

-- 17. 轻量模型调用流水（防重发、统计 Token 与估算消耗）
CREATE TABLE model_calls (
    call_id         TEXT PRIMARY KEY,
    task_id         TEXT REFERENCES tasks(task_id),
    session_id      TEXT NOT NULL REFERENCES sessions(session_id),
    provider        TEXT NOT NULL,
    model           TEXT NOT NULL,
    state           TEXT NOT NULL CHECK (state IN ('sending','settled','released','unknown')),
    input_tokens    INTEGER NOT NULL DEFAULT 0,
    cached_tokens   INTEGER NOT NULL DEFAULT 0,
    output_tokens   INTEGER NOT NULL DEFAULT 0,
    est_cost_usd    REAL NOT NULL DEFAULT 0,
    created_at      INTEGER NOT NULL,
    settled_at      INTEGER
);
CREATE INDEX idx_model_calls_task ON model_calls(task_id, state);

-- 18. 统一人工决定、审批与门禁豁免审计表（只追加，不可覆盖）
CREATE TABLE approvals (
    approval_id    TEXT PRIMARY KEY,
    project_id     TEXT NOT NULL REFERENCES projects(project_id) ON DELETE CASCADE,
    task_id        TEXT REFERENCES tasks(task_id),
    occurrence_id  TEXT REFERENCES finding_occurrences(occurrence_id),
    action         TEXT NOT NULL,               -- apply_hunks | exec_container | git_commit | git_push | git_pr | gate_waive | finding_decide | risk_accept
    target_ref     TEXT NOT NULL,               -- 分支名 / 命令 / 选区哈希 / 漏洞ID
    decision       TEXT NOT NULL CHECK (decision IN ('approved','rejected','waived')),
    actor          TEXT NOT NULL,               -- 本地操作者署名
    reason         TEXT,
    basis_json     TEXT NOT NULL DEFAULT '{}',  -- 变更前后的状态或 selection_hash
    created_at     INTEGER NOT NULL
);
