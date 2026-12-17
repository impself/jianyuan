package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/oklog/ulid/v2"
)

var (
	// ErrArtifactNotFound：索引里没有这个 artifact_id。
	ErrArtifactNotFound = errors.New("store: artifact not found")
	// ErrArtifactCorrupted：索引里有记录，但磁盘上的内容无法通过 SHA-256 核验
	//（被改动、截断、文件丢失，或存储路径非法）。此时 data 恒为 nil，绝不会返回损坏内容。
	ErrArtifactCorrupted = errors.New("store: artifact corrupted")
)

// digestPrefix 是规格 04 约定的文件摘要格式：sha256:<hex>。
const digestPrefix = "sha256:"

// artifactKinds 是 artifacts.kind 允许的取值（规格 04 的列注释）。
var artifactKinds = map[string]bool{
	"manifest": true, "diff": true, "review": true, "brief": true, "log": true, "poc": true,
	"report_manifest": true, "report_export": true,
}

// ArtifactMeta 是 artifacts 表的一行：一份大文件原件在库中的索引。
type ArtifactMeta struct {
	ArtifactID  string
	ProjectID   string // 空串表示不属于任何项目（库中为 NULL）
	Kind        string
	SHA256      string // sha256:<64 位小写十六进制>
	Bytes       int64
	StoragePath string // 相对 <DATA_DIR>/artifacts/ 的路径，形如 ab/abcdef…
	Protected   bool
}

// PutArtifact 把 data 作为一份原件落盘并在索引里登记，返回索引行。
//
// 文件路径由内容的 SHA-256 决定（前 2 位作目录，完整摘要作文件名）。
// 顺序固定为先写文件、再写索引：文件写成功而索引写失败，只会留下一个无人引用的文件
// （可由后续清理回收）；反过来则可能留下指向不存在文件的索引记录。
func (d *DB) PutArtifact(ctx context.Context, projectID, kind string, data []byte, protected bool) (*ArtifactMeta, error) {
	kind = strings.TrimSpace(kind)
	if !artifactKinds[kind] {
		return nil, fmt.Errorf("store: invalid artifact kind %q", kind)
	}
	digest := digestSHA256(data)
	hexSum := strings.TrimPrefix(digest, digestPrefix)
	if err := d.writeArtifactFile(hexSum, data); err != nil {
		return nil, err
	}

	meta := &ArtifactMeta{
		ArtifactID:  newID(),
		ProjectID:   projectID,
		Kind:        kind,
		SHA256:      digest,
		Bytes:       int64(len(data)),
		StoragePath: hexSum[:2] + "/" + hexSum,
		Protected:   protected,
	}
	err := d.WriteTx(ctx, func(tx *sql.Tx) error {
		var owner any // NULL 表示不属于任何项目
		if projectID != "" {
			owner = projectID
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO artifacts
			(artifact_id, project_id, kind, sha256, bytes, storage_path, protected, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			meta.ArtifactID, owner, kind, digest, meta.Bytes, meta.StoragePath, protected, nowMillis())
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("store: index artifact: %w", err)
	}
	return meta, nil
}

// GetArtifact 只读索引行，不读文件，也不核验内容。
func (d *DB) GetArtifact(ctx context.Context, artifactID string) (*ArtifactMeta, error) {
	m := &ArtifactMeta{}
	var projectID sql.NullString
	err := d.ReadDB().QueryRowContext(ctx, `SELECT artifact_id, project_id, kind, sha256, bytes, storage_path, protected
		FROM artifacts WHERE artifact_id = ?`, artifactID).
		Scan(&m.ArtifactID, &projectID, &m.Kind, &m.SHA256, &m.Bytes, &m.StoragePath, &m.Protected)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s", ErrArtifactNotFound, artifactID)
	}
	if err != nil {
		return nil, fmt.Errorf("store: get artifact: %w", err)
	}
	m.ProjectID = projectID.String
	return m, nil
}

// ReadArtifact 读取原件，并重新计算 SHA-256 与索引比对。
// 核验失败时返回 ErrArtifactCorrupted 且 data 为 nil。
func (d *DB) ReadArtifact(ctx context.Context, artifactID string) ([]byte, *ArtifactMeta, error) {
	meta, err := d.GetArtifact(ctx, artifactID)
	if err != nil {
		return nil, nil, err
	}
	data, err := d.readVerified(meta)
	if err != nil {
		return nil, meta, err
	}
	return data, meta, nil
}

// VerifyArtifact 只核验、不返回内容：重新读取原件并比对 SHA-256。
func (d *DB) VerifyArtifact(ctx context.Context, artifactID string) error {
	_, _, err := d.ReadArtifact(ctx, artifactID)
	return err
}

// writeArtifactFile 把 data 原子地写到 artifacts/<摘要前 2 位>/<完整摘要>。
//
// 路径由内容决定，所以同一内容重复写入会落到同一个文件。规则：文件一旦就位就永不覆盖。
// Windows 上 Go 的 os.Rename 是覆盖式改名（MoveFileEx + REPLACE_EXISTING），而覆盖一个正被读取的
// 文件会失败（Access is denied）。所以“改名到位”这一步由 artifactMu 串行化，并要求拿到锁之后
// 重新检查目标：并发写同一内容时只有第一个写者真正改名，其余的核验后直接复用。
func (d *DB) writeArtifactFile(hexSum string, data []byte) error {
	want := digestPrefix + hexSum
	dir := filepath.Join(d.artifactDir, hexSum[:2])
	final := filepath.Join(dir, hexSum)

	// 快路径（锁外，尽力而为）：已就位且校验通过就直接复用，大多数重复写入在这里返回。
	// 这里读不出来不急着报错：目标可能正被另一个写者改名到位，留给锁内的检查下结论。
	if present, err := checkTarget(final, want); err == nil && present {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("store: create artifact bucket: %w", err)
	}
	// 临时文件与目标在同一目录，保证 os.Rename 只是同一卷内的原子改名。
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("store: create temp artifact file: %w", err)
	}
	// 到 rename 成功为止，任何失败都要清掉临时文件；rename 成功后它已不存在，Remove 会失败并被忽略。
	defer os.Remove(tmp.Name())

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("store: write artifact: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("store: flush artifact: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("store: close temp artifact file: %w", err)
	}

	// 发布：写临时文件在锁外进行，不阻塞别人；只有改名这一步进锁，且进锁后必须重新检查。
	d.artifactMu.Lock()
	defer d.artifactMu.Unlock()
	if present, err := checkTarget(final, want); present || err != nil {
		return err
	}
	// 目标刚才还不存在，本进程内没有读者持有它，改名不会撞上“Access is denied”。
	if err := os.Rename(tmp.Name(), final); err != nil {
		return fmt.Errorf("store: move artifact into place: %w", err)
	}
	return nil
}

// checkTarget 报告 path 处是否已有内容与 want 一致的原件。
// 已就位返回 (true, nil)；不存在返回 (false, nil)；存在但内容不对返回 (false, err)——
// 这种情况不去覆盖：悄悄替换掉一个对不上摘要的文件，等于掩盖原件已损坏的事实。
func checkTarget(path, want string) (present bool, err error) {
	existing, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("store: check artifact %s: %w", path, err)
	}
	if digestSHA256(existing) != want {
		return false, fmt.Errorf("%w: %s holds %s, want %s",
			ErrArtifactCorrupted, path, digestSHA256(existing), want)
	}
	return true, nil
}

// readVerified 读取 meta 指向的文件并核验。文件缺失、路径非法或内容与索引不符都归为
// ErrArtifactCorrupted，且不返回任何内容；单纯的 I/O 失败（权限等）如实返回原因。
func (d *DB) readVerified(meta *ArtifactMeta) ([]byte, error) {
	// 存储路径来自数据库：只接受 artifacts/ 目录内的相对路径，防止被改成 ../../ 之后读到任意文件。
	if !filepath.IsLocal(filepath.FromSlash(meta.StoragePath)) {
		return nil, fmt.Errorf("%w: %s: storage path %q escapes the artifact dir",
			ErrArtifactCorrupted, meta.ArtifactID, meta.StoragePath)
	}
	path := filepath.Join(d.artifactDir, filepath.FromSlash(meta.StoragePath))
	// 打开文件的那一下与“改名到位”互斥（见 artifactMu）。只在这一步持锁，读取在锁外进行。
	d.artifactMu.Lock()
	f, err := os.Open(path)
	d.artifactMu.Unlock()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// 同时保留 os.ErrNotExist 作为原因：调用方可以区分“文件缺失”和“内容被改”。
			return nil, fmt.Errorf("%w: %s: file %s is missing: %w",
				ErrArtifactCorrupted, meta.ArtifactID, meta.StoragePath, err)
		}
		// 其他读取失败（权限等）是 I/O 问题而不是内容损坏：如实返回，不冒充“已损坏”。
		return nil, fmt.Errorf("store: read artifact %s (%s): %w", meta.ArtifactID, meta.StoragePath, err)
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("store: read artifact %s (%s): %w", meta.ArtifactID, meta.StoragePath, err)
	}
	if int64(len(data)) != meta.Bytes || digestSHA256(data) != meta.SHA256 {
		return nil, fmt.Errorf("%w: %s: sha256 mismatch (index %s, actual %s)",
			ErrArtifactCorrupted, meta.ArtifactID, meta.SHA256, digestSHA256(data))
	}
	return data, nil
}

// digestSHA256 计算规格 04 约定格式的摘要：sha256:<64 位小写十六进制>。
func digestSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return digestPrefix + hex.EncodeToString(sum[:])
}

// newID 生成一个 ULID（按时间排序的唯一 ID），用作主键。
func newID() string {
	return ulid.Make().String()
}
