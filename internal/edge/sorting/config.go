// Package sorting 实现自动分拣的决策层（EDGE-022）。
//
// 只回答「这枚丝锭应该去哪个分区」：等级 → 分区的映射写在
// EDGE_SORTING_FILE 里，随现场布局调整。执行机构（分拣机/推杆/输送带）
// 的通信协议尚未提供，因此本包不驱动硬件；决策结果通过接口交给工位
// 或后续的执行器集成使用。
package sorting

import (
	"bytes"
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// File 是分拣分区配置。
type File struct {
	Zones []Zone `yaml:"zones"`
}

// Zone 是一个分拣分区及其接受的等级。
type Zone struct {
	// Code 是分区编码（如 A/B/C），执行器与页面用它定位。
	Code string `yaml:"code" json:"code"`
	// Name 是展示名（如「A 区」）。
	Name string `yaml:"name" json:"name"`
	// Grades 是落入该分区的等级编码；一个等级只能属于一个分区。
	Grades []string `yaml:"grades" json:"grades"`
}

// LoadFile 读取分拣配置。文件不存在报错：配了 EDGE_SORTING_FILE
// 就说明本边端启用了自动分拣决策，静默空转会让现场以为在分拣。
func LoadFile(path string) (*File, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取分拣配置 %s 失败: %w", path, err)
	}
	f, err := ParseFile(data)
	if err != nil {
		return nil, fmt.Errorf("分拣配置 %s: %w", path, err)
	}
	return f, nil
}

// ParseFile 严格解析并校验分拣配置。
func ParseFile(data []byte) (*File, error) {
	var f File
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("解析失败: %w", err)
	}
	if err := f.normalizeAndValidate(); err != nil {
		return nil, err
	}
	return &f, nil
}

func (f *File) normalizeAndValidate() error {
	if len(f.Zones) == 0 {
		return fmt.Errorf("至少需要一个分区")
	}

	seenZone := make(map[string]bool, len(f.Zones))
	seenGrade := make(map[string]string)

	for i := range f.Zones {
		z := &f.Zones[i]
		z.Code = strings.TrimSpace(z.Code)
		z.Name = strings.TrimSpace(z.Name)
		if z.Code == "" {
			return fmt.Errorf("第 %d 个分区缺少 code", i+1)
		}
		if z.Name == "" {
			z.Name = z.Code // 名称缺省时用编码，便于展示
		}
		if seenZone[z.Code] {
			return fmt.Errorf("分区 code %q 重复", z.Code)
		}
		seenZone[z.Code] = true

		if len(z.Grades) == 0 {
			return fmt.Errorf("分区 %s 没有配置任何等级", z.Code)
		}
		cleaned := make([]string, 0, len(z.Grades))
		for _, g := range z.Grades {
			g = strings.TrimSpace(g)
			if g == "" {
				continue
			}
			if prev, ok := seenGrade[g]; ok {
				return fmt.Errorf("等级 %q 同时属于分区 %s 与 %s（必须唯一）", g, prev, z.Code)
			}
			seenGrade[g] = z.Code
			cleaned = append(cleaned, g)
		}
		if len(cleaned) == 0 {
			return fmt.Errorf("分区 %s 的等级列表为空", z.Code)
		}
		z.Grades = cleaned
	}
	return nil
}
