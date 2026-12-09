// Package retention 实现边端 SQLite 的分类型保留策略与自动清理（EDGE-053/054）。
//
// 只删除**已同步**的旧记录：未同步（pending/failed）的数据是边端唯一副本，
// 清理它是不可恢复的数据丢失，任何保留期配置都不能越权删除。
// 有子记录仍引用时也保留父记录（外键），避免清理制造悬空引用或失败。
package retention

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"

	"gopkg.in/yaml.v3"
)

// defaultDays 是未配置保留期时的默认值。
//
// 30 天足够覆盖现场排查与补传窗口；再长只会在边端小盘上堆积
// 已同步的历史数据。
const defaultDays = 30

// knownTables 是允许配置保留期的表，键为表名。
//
// 白名单而不是任意表名：配置写错时必须启动失败，
// 不能出现「表名拼错所以从未清理」这种静默失效。
var knownTables = []string{
	"bobbin_grades",
	"bobbins",
	"cartons",
	"barrels",
	"pallets",
	"doffings",
}

// File 是保留期配置文件（EDGE_RETENTION_FILE）。
type File struct {
	// DefaultDays 是未在 tables 中列出的表的保留天数。
	DefaultDays int `yaml:"default_days"`
	// Vacuum 为 true 时，清理后执行 VACUUM 回收文件空间。默认开启。
	Vacuum *bool `yaml:"vacuum"`
	// Tables 按类型覆盖保留天数；0 表示该类数据永不自动删除。
	Tables map[string]int `yaml:"tables"`
}

// LoadFile 读取保留期配置。文件不存在报错：配了 EDGE_RETENTION_FILE
// 就说明本边端启用了清理，静默不清理会让盘满得更晚才发现。
func LoadFile(path string) (*File, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取保留期配置 %s 失败: %w", path, err)
	}
	f, err := ParseFile(data)
	if err != nil {
		return nil, fmt.Errorf("保留期配置 %s: %w", path, err)
	}
	return f, nil
}

// ParseFile 严格解析并校验保留期配置。
func ParseFile(data []byte) (*File, error) {
	var f File
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		// 空文件：全部走默认值，与「未配置任何覆盖」等价。
		if errors.Is(err, io.EOF) {
			if err := f.normalizeAndValidate(); err != nil {
				return nil, err
			}
			return &f, nil
		}
		return nil, fmt.Errorf("解析失败: %w", err)
	}
	if err := f.normalizeAndValidate(); err != nil {
		return nil, err
	}
	return &f, nil
}

func (f *File) normalizeAndValidate() error {
	if f.DefaultDays == 0 {
		f.DefaultDays = defaultDays
	}
	if f.DefaultDays < 0 {
		return fmt.Errorf("default_days 不能为负数，当前为 %d", f.DefaultDays)
	}

	known := make(map[string]bool, len(knownTables))
	for _, t := range knownTables {
		known[t] = true
	}
	for name, days := range f.Tables {
		if !known[name] {
			return fmt.Errorf("未知的保留期表 %q（可用：%v）", name, knownTables)
		}
		if days < 0 {
			return fmt.Errorf("表 %s 的保留天数不能为负数，当前为 %d", name, days)
		}
	}
	return nil
}

// daysFor 返回某张表的保留天数；0 表示不清理。
func (f *File) daysFor(table string) int {
	if d, ok := f.Tables[table]; ok {
		return d
	}
	return f.DefaultDays
}

// vacuumEnabled 判断清理后是否执行 VACUUM（默认开启）。
func (f *File) vacuumEnabled() bool {
	return f.Vacuum == nil || *f.Vacuum
}
