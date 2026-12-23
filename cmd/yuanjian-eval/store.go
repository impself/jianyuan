package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/oklog/ulid/v2"
)

const evalSchemaSQL = `
CREATE TABLE IF NOT EXISTS eval_runs (
    eval_id           TEXT PRIMARY KEY,
    app_sha256        TEXT NOT NULL,
    language          TEXT NOT NULL,
    project_ref       TEXT NOT NULL,
    revision_id       TEXT NOT NULL,
    model_config_json TEXT NOT NULL,
    started_at        INTEGER NOT NULL,
    reviewer          TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS eval_cases (
    case_id            TEXT PRIMARY KEY,
    eval_id            TEXT NOT NULL REFERENCES eval_runs(eval_id) ON DELETE CASCADE,
    category           TEXT NOT NULL,
    input_sha256       TEXT NOT NULL,
    gold_label         TEXT NOT NULL,
    required_refs_json TEXT NOT NULL DEFAULT '[]'
);

CREATE TABLE IF NOT EXISTS eval_observations (
    obs_id            TEXT PRIMARY KEY,
    case_id           TEXT NOT NULL REFERENCES eval_cases(case_id) ON DELETE CASCADE,
    task_id           TEXT NOT NULL,
    system_verdict    TEXT NOT NULL,
    evidence_level    TEXT NOT NULL,
    raw_artifact_path TEXT NOT NULL,
    exit_code         INTEGER NOT NULL,
    recorded_at       INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS eval_metrics (
    eval_id     TEXT NOT NULL REFERENCES eval_runs(eval_id) ON DELETE CASCADE,
    metric_code TEXT NOT NULL,
    language    TEXT NOT NULL,
    numerator   INTEGER NOT NULL,
    denominator INTEGER NOT NULL,
    threshold   TEXT NOT NULL,
    passed      INTEGER NOT NULL,
    signed_by   TEXT NOT NULL,
    PRIMARY KEY (eval_id, metric_code, language)
);
`

type evalDB struct {
	sql *sql.DB
}

func openEvalDB(evalDir string) (*evalDB, error) {
	if strings.TrimSpace(evalDir) == "" {
		return nil, errors.New("eval: eval-dir is required")
	}
	abs, err := filepath.Abs(evalDir)
	if err != nil {
		return nil, fmt.Errorf("eval: resolve eval-dir: %w", err)
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, fmt.Errorf("eval: create eval-dir: %w", err)
	}
	dbPath := filepath.Join(abs, "eval.db")
	dsn := dbPath + "?_journal_mode=WAL&_foreign_keys=1&_busy_timeout=5000"
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("eval: open eval.db: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(evalSchemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("eval: init schema: %w", err)
	}
	return &evalDB{sql: db}, nil
}

func (e *evalDB) close() error {
	if e == nil || e.sql == nil {
		return nil
	}
	return e.sql.Close()
}

// evalBundle 表示一份离线导入的评测快照（与在线库物理隔离，仅用于写入 eval.db 复算）。
type evalBundle struct {
	Run          evalRunRecord        `json:"run"`
	Cases        []evalCaseRecord     `json:"cases"`
	Observations []evalObsRecord      `json:"observations"`
	CodingGroups []codingGroupPayload `json:"coding_groups,omitempty"`
}

type evalRunRecord struct {
	EvalID      string          `json:"eval_id"`
	AppSHA256   string          `json:"app_sha256"`
	Language    string          `json:"language"`
	ProjectRef  string          `json:"project_ref"`
	RevisionID  string          `json:"revision_id"`
	ModelConfig json.RawMessage `json:"model_config"`
	StartedAt   int64           `json:"started_at"`
	Reviewer    string          `json:"reviewer"`
}

type evalCaseRecord struct {
	CaseID       string   `json:"case_id"`
	Category     string   `json:"category"` // security | ref | coding | interrupt | isolation
	InputSHA256  string   `json:"input_sha256"`
	GoldLabel    string   `json:"gold_label"` // support | reject | insufficient | pass | ...
	RequiredRefs []string `json:"required_refs,omitempty"`
}

type evalObsRecord struct {
	ObsID           string `json:"obs_id"`
	CaseID          string `json:"case_id"`
	TaskID          string `json:"task_id"`
	SystemVerdict   string `json:"system_verdict"` // JSON 或枚举：support | reject | insufficient | pass | fail
	EvidenceLevel   string `json:"evidence_level"` // E0..E4
	RawArtifactPath string `json:"raw_artifact_path"`
	ExitCode        int    `json:"exit_code"`
	RecordedAt      int64  `json:"recorded_at"`
}

func (e *evalDB) importBundle(ctx context.Context, b evalBundle) (string, error) {
	runID := strings.TrimSpace(b.Run.EvalID)
	if runID == "" {
		runID = ulid.Make().String()
	}
	if strings.TrimSpace(b.Run.AppSHA256) == "" {
		return "", errors.New("eval: run.app_sha256 is required")
	}
	if strings.TrimSpace(b.Run.Language) == "" {
		return "", errors.New("eval: run.language is required")
	}
	modelCfg := string(b.Run.ModelConfig)
	if strings.TrimSpace(modelCfg) == "" {
		modelCfg = "{}"
	}
	startedAt := b.Run.StartedAt
	if startedAt == 0 {
		startedAt = time.Now().UTC().UnixMilli()
	}
	reviewer := strings.TrimSpace(b.Run.Reviewer)
	if reviewer == "" {
		reviewer = "unassigned"
	}

	tx, err := e.sql.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO eval_runs
		(eval_id, app_sha256, language, project_ref, revision_id, model_config_json, started_at, reviewer)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		runID, b.Run.AppSHA256, strings.ToLower(b.Run.Language), b.Run.ProjectRef, b.Run.RevisionID, modelCfg, startedAt, reviewer); err != nil {
		return "", fmt.Errorf("eval: insert run: %w", err)
	}
	for _, c := range b.Cases {
		refsRaw, _ := json.Marshal(c.RequiredRefs)
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO eval_cases
			(case_id, eval_id, category, input_sha256, gold_label, required_refs_json)
			VALUES (?, ?, ?, ?, ?, ?)`,
			c.CaseID, runID, strings.ToLower(c.Category), c.InputSHA256, c.GoldLabel, string(refsRaw)); err != nil {
			return "", fmt.Errorf("eval: insert case %s: %w", c.CaseID, err)
		}
	}
	for _, o := range b.Observations {
		obsID := strings.TrimSpace(o.ObsID)
		if obsID == "" {
			obsID = ulid.Make().String()
		}
		recAt := o.RecordedAt
		if recAt == 0 {
			recAt = time.Now().UTC().UnixMilli()
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO eval_observations
			(obs_id, case_id, task_id, system_verdict, evidence_level, raw_artifact_path, exit_code, recorded_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			obsID, o.CaseID, o.TaskID, o.SystemVerdict, o.EvidenceLevel, o.RawArtifactPath, o.ExitCode, recAt); err != nil {
			return "", fmt.Errorf("eval: insert observation %s: %w", obsID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return runID, nil
}

func (e *evalDB) saveMetrics(ctx context.Context, evalID string, results []metricResult, signedBy string) error {
	tx, err := e.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, m := range results {
		passed := 0
		if m.Status == statusPass {
			passed = 1
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO eval_metrics
			(eval_id, metric_code, language, numerator, denominator, threshold, passed, signed_by)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			evalID, m.Code, m.Language, m.Numerator, m.Denominator, m.Threshold, passed, signedBy); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (e *evalDB) loadRuns(ctx context.Context) ([]evalRunRecord, error) {
	rows, err := e.sql.QueryContext(ctx, `SELECT eval_id, app_sha256, language, project_ref, revision_id, model_config_json, started_at, reviewer
		FROM eval_runs ORDER BY language, started_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []evalRunRecord
	for rows.Next() {
		var r evalRunRecord
		var modelRaw string
		if err := rows.Scan(&r.EvalID, &r.AppSHA256, &r.Language, &r.ProjectRef, &r.RevisionID, &modelRaw, &r.StartedAt, &r.Reviewer); err != nil {
			return nil, err
		}
		r.ModelConfig = json.RawMessage(modelRaw)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (e *evalDB) loadCasesAndObs(ctx context.Context, evalID string) ([]evalCaseRecord, map[string]evalObsRecord, error) {
	cRows, err := e.sql.QueryContext(ctx, `SELECT case_id, category, input_sha256, gold_label, required_refs_json FROM eval_cases WHERE eval_id = ? ORDER BY case_id`, evalID)
	if err != nil {
		return nil, nil, err
	}
	var cases []evalCaseRecord
	for cRows.Next() {
		var c evalCaseRecord
		var refsRaw string
		if err := cRows.Scan(&c.CaseID, &c.Category, &c.InputSHA256, &c.GoldLabel, &refsRaw); err != nil {
			_ = cRows.Close()
			return nil, nil, err
		}
		_ = json.Unmarshal([]byte(refsRaw), &c.RequiredRefs)
		cases = append(cases, c)
	}
	if err := errors.Join(cRows.Err(), cRows.Close()); err != nil {
		return nil, nil, err
	}

	oRows, err := e.sql.QueryContext(ctx, `SELECT o.obs_id, o.case_id, o.task_id, o.system_verdict, o.evidence_level, o.raw_artifact_path, o.exit_code, o.recorded_at
		FROM eval_observations o JOIN eval_cases c ON c.case_id = o.case_id
		WHERE c.eval_id = ? ORDER BY o.recorded_at ASC`, evalID)
	if err != nil {
		return nil, nil, err
	}
	obsMap := map[string]evalObsRecord{}
	for oRows.Next() {
		var o evalObsRecord
		if err := oRows.Scan(&o.ObsID, &o.CaseID, &o.TaskID, &o.SystemVerdict, &o.EvidenceLevel, &o.RawArtifactPath, &o.ExitCode, &o.RecordedAt); err != nil {
			_ = oRows.Close()
			return nil, nil, err
		}
		// 同一 case 取最先提交的独立系统观测（防止后续人工修正覆盖主评分）。
		if _, exists := obsMap[o.CaseID]; !exists {
			obsMap[o.CaseID] = o
		}
	}
	if err := errors.Join(oRows.Err(), oRows.Close()); err != nil {
		return nil, nil, err
	}
	return cases, obsMap, nil
}
