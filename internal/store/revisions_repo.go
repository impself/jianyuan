// revisions 表的仓储。

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Revision 是 revisions 表的一行：某个项目某一时刻的文件清单快照。
// 快照一经创建就不应再改，所以没有 Update。
type Revision struct {
	RevisionID     string
	ProjectID      string
	BaseRevisionID *string
	GitBranch      *string
	CommitOID      *string
	ManifestHash   string // sha256:<hex>
	ManifestArtID  string
	CreatedAt      int64 // UTC 毫秒
}

const revisionColumns = `revision_id, project_id, base_revision_id, git_branch, commit_oid, manifest_hash,
	manifest_art_id, created_at`

// CreateRevision 插入一个版本快照。RevisionID 为空时自动生成 ULID。
func (d *DB) CreateRevision(ctx context.Context, tx *sql.Tx, r *Revision) error {
	if r == nil {
		return errors.New("store: revision is nil")
	}
	if r.ProjectID == "" || r.ManifestHash == "" || r.ManifestArtID == "" {
		return errors.New("store: revision ProjectID, ManifestHash and ManifestArtID are required")
	}
	if r.RevisionID == "" {
		r.RevisionID = newID()
	}
	if r.CreatedAt == 0 {
		r.CreatedAt = nowMillis()
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO revisions (`+revisionColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		r.RevisionID, r.ProjectID, nullable(r.BaseRevisionID), nullable(r.GitBranch),
		nullable(r.CommitOID), r.ManifestHash, r.ManifestArtID, r.CreatedAt)
	return err
}

// GetRevision 按主键读取版本快照；不存在时返回 ErrNotFound。
func (d *DB) GetRevision(ctx context.Context, revisionID string) (*Revision, error) {
	r := &Revision{}
	err := d.ReadDB().QueryRowContext(ctx, `SELECT `+revisionColumns+` FROM revisions WHERE revision_id = ?`, revisionID).
		Scan(&r.RevisionID, &r.ProjectID, &r.BaseRevisionID, &r.GitBranch, &r.CommitOID,
			&r.ManifestHash, &r.ManifestArtID, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: revision %s", ErrNotFound, revisionID)
	}
	if err != nil {
		return nil, fmt.Errorf("store: scan revision: %w", err)
	}
	return r, nil
}

// ListRevisions 按创建时间从新到旧返回一个项目的全部版本快照。
func (d *DB) ListRevisions(ctx context.Context, projectID string) ([]*Revision, error) {
	rows, err := d.ReadDB().QueryContext(ctx, `SELECT `+revisionColumns+`
		FROM revisions WHERE project_id = ? ORDER BY created_at DESC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("store: list revisions: %w", err)
	}
	defer rows.Close()
	var out []*Revision
	for rows.Next() {
		r := &Revision{}
		if err := rows.Scan(&r.RevisionID, &r.ProjectID, &r.BaseRevisionID, &r.GitBranch, &r.CommitOID,
			&r.ManifestHash, &r.ManifestArtID, &r.CreatedAt); err != nil {
			return nil, fmt.Errorf("store: scan revision: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// LatestRevision 返回项目最近创建的版本快照；还没有快照时返回 ErrNotFound。
func (d *DB) LatestRevision(ctx context.Context, projectID string) (*Revision, error) {
	r := &Revision{}
	err := d.ReadDB().QueryRowContext(ctx, `SELECT `+revisionColumns+`
		FROM revisions WHERE project_id = ? ORDER BY created_at DESC, revision_id DESC LIMIT 1`, projectID).
		Scan(&r.RevisionID, &r.ProjectID, &r.BaseRevisionID, &r.GitBranch, &r.CommitOID,
			&r.ManifestHash, &r.ManifestArtID, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: latest revision of project %s", ErrNotFound, projectID)
	}
	if err != nil {
		return nil, fmt.Errorf("store: scan latest revision: %w", err)
	}
	return r, nil
}

// DeleteRevision 删除一个版本快照（级联删除其 symbols 与 symbol_edges）。
// 若仍有 sessions、tasks 等引用它，会被外键约束拒绝并返回错误。
func (d *DB) DeleteRevision(ctx context.Context, tx *sql.Tx, revisionID string) error {
	res, err := tx.ExecContext(ctx, `DELETE FROM revisions WHERE revision_id = ?`, revisionID)
	return errIfNoRows(res, err, "revision", revisionID)
}
