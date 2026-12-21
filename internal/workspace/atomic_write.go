package workspace

import (
	"os"
	"path/filepath"

	"github.com/oklog/ulid/v2"
)

// WriteRootAtomic 在同一目录写入并同步临时文件，再替换目标。
func WriteRootAtomic(root *os.Root, native string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(native)
	if dir != "." {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	temp := filepath.Join(dir, ".yuanjian-tmp-"+ulid.Make().String())
	f, err := root.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(temp) }()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return root.Rename(temp, native)
}
