package dict

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// 存储布局（DESIGN.md §5.1）：
//
//	<dir>/
//	  common.json           常用词典（跨应用，始终生效）
//	  groups/
//	    hermes-home.json    一个分组一个文件
//	    hermes-work.json
//
// 一组成员一个文件的好处：写入只重写这个分组，不再重写整份词典；
// 读取按需加载，分组数量增长时内存不会线性膨胀。
const (
	groupsSubdir = "groups"
	commonFile   = "common.json"
	groupExt     = ".json"
)

func (e *Engine) groupsDir() string { return filepath.Join(e.dir, groupsSubdir) }

func (e *Engine) groupPath(name string) string {
	return filepath.Join(e.groupsDir(), name+groupExt)
}

func (e *Engine) commonPath() string { return filepath.Join(e.dir, commonFile) }

// readGroupFile 读取并规整一个分组文件。
func readGroupFile(path string) (Group, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Group{}, err
	}
	var g Group
	if err := json.Unmarshal(data, &g); err != nil {
		return Group{}, fmt.Errorf("解析 %s 失败: %w", filepath.Base(path), err)
	}
	return normalizeGroup(g)
}

// writeGroupFile 以"临时文件 + fsync + rename"原子写入单个分组。
func writeGroupFile(path string, g Group) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("dict: 无法创建目录 %s: %w", filepath.Dir(path), err)
	}
	data, err := json.MarshalIndent(g, "", "  ")
	if err != nil {
		return fmt.Errorf("dict: 序列化分组失败: %w", err)
	}
	data = append(data, '\n')
	return writeAtomic(path, data)
}

// listGroupFiles 扫描分组目录，返回 name -> 绝对路径。
func listGroupFiles(dir string) (map[string]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	out := make(map[string]string, len(entries))
	for _, en := range entries {
		if en.IsDir() || en.Type()&os.ModeSymlink != 0 {
			continue
		}
		name, ok := strings.CutSuffix(en.Name(), groupExt)
		if !ok || !groupNameRe.MatchString(name) {
			continue
		}
		// 跳过原子写留下的临时文件
		if strings.HasPrefix(name, ".") {
			continue
		}
		out[name] = filepath.Join(dir, en.Name())
	}
	return out, nil
}

// legacyDoc 是 v1 的单文件词典格式，仅用于一次性迁移。
type legacyDoc struct {
	Groups        map[string]Group `json:"groups"`
	DefaultGroups []string         `json:"default_groups"`
}

// importLegacy 把 v1 的单文件词典切分成分组文件（幂等，不覆盖已存在的分组），
// 完成后把旧文件改名成 *.imported 保留一份备份。
func (e *Engine) importLegacy() {
	if e.legacy == "" {
		return
	}
	st, err := os.Stat(e.legacy)
	if err != nil || st.IsDir() {
		return
	}

	data, err := os.ReadFile(e.legacy)
	if err != nil {
		e.log.Error("读取旧词典失败，跳过迁移", "path", e.legacy, "err", err)
		return
	}
	var doc legacyDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		e.log.Error("旧词典格式无法解析，跳过迁移", "path", e.legacy, "err", err)
		return
	}

	imported, skipped := 0, 0
	for name, g := range doc.Groups {
		if !groupNameRe.MatchString(name) {
			e.log.Warn("旧词典里有非法分组名，已跳过", "group", name)
			continue
		}
		norm, err := normalizeGroup(g)
		if err != nil {
			e.log.Warn("旧词典里的分组内容非法，已跳过", "group", name, "err", err)
			continue
		}
		target := e.groupPath(name)
		if _, err := os.Stat(target); err == nil {
			skipped++ // 目标已存在，以目标为准
			continue
		}
		if err := writeGroupFile(target, norm); err != nil {
			e.log.Error("迁移分组失败", "group", name, "err", err)
			continue
		}
		imported++
	}

	backup := e.legacy + ".imported"
	if err := os.Rename(e.legacy, backup); err != nil {
		e.log.Warn("旧词典已导入，但备份改名失败", "path", e.legacy, "err", err)
	}
	e.log.Info("旧词典已迁移为分组文件",
		"source", e.legacy, "imported", imported, "skipped", skipped, "backup", backup)
	if len(doc.DefaultGroups) > 0 {
		e.log.Warn("旧词典的 default_groups 已不再使用（分组只由请求决定）",
			"default_groups", doc.DefaultGroups)
	}
}

// writeAtomic 以"临时文件 + fsync + rename"的方式原子替换目标文件。
func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".dict-*.tmp")
	if err != nil {
		return fmt.Errorf("dict: 无法在 %s 创建临时文件: %w", dir, err)
	}
	tmp := f.Name()
	defer func() {
		if tmp != "" {
			_ = os.Remove(tmp)
		}
	}()

	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("dict: 写入临时文件失败: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("dict: fsync 失败: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("dict: 关闭临时文件失败: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("dict: rename 到 %s 失败: %w", path, err)
	}
	tmp = ""

	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
