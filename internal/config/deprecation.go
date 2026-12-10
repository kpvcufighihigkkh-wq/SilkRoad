package config

import (
	"fmt"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// DeprecatedRoute 描述一条已公告废弃的 API 路由（NFR-052）。
//
// 为什么由配置而不是代码常量决定：废弃是运营决策，新版本发布节奏与
// 客户迁移进度不一致；把清单放进配置，换一个部署就能调整，不必重新
// 编译。清单为空时中间件零开销，行为与引入之前完全一致。
type DeprecatedRoute struct {
	// Method 是 HTTP 方法（大写）。
	Method string
	// Path 是 Gin 路由模式，例如 /v1/lots/:id。
	Path string
	// Sunset 是计划下线时间；零值表示未公告具体日期。
	Sunset time.Time
	// Successor 是替代接口路径（可选），写入 Link 响应头。
	Successor string
}

// ParseDeprecatedRoutes 解析废弃路由清单。
//
// 每一项的格式为：METHOD PATH [SUNSET] [SUCCESSOR]
//
//	GET /v1/lots 2027-06-01 /v2/lots
//
// SUNSET 支持 2006-01-02（按 UTC 零点）或 RFC3339。标量写法里用
// 分号/换行分隔多项；YAML 序列则每一项是一条。格式错误一律报错：
// 运营以为公告已生效、实际因为一个笔误被忽略，比启动失败更糟。
func ParseDeprecatedRoutes(entries []string) ([]DeprecatedRoute, error) {
	var out []DeprecatedRoute
	seen := make(map[string]struct{}, len(entries))

	for _, raw := range entries {
		for _, entry := range splitRouteEntries(raw) {
			rt, err := parseDeprecatedRoute(entry)
			if err != nil {
				return nil, err
			}
			key := rt.Method + " " + rt.Path
			if _, dup := seen[key]; dup {
				return nil, fmt.Errorf("DEPRECATED_ROUTES 重复项 %q", key)
			}
			seen[key] = struct{}{}
			out = append(out, rt)
		}
	}
	return out, nil
}

// splitRouteEntries 把标量里的分号与换行拆成独立项。
func splitRouteEntries(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool {
		return r == ';' || r == '\n' || r == '\r'
	})
}

func parseDeprecatedRoute(entry string) (DeprecatedRoute, error) {
	fields := strings.Fields(entry)
	if len(fields) < 2 || len(fields) > 4 {
		return DeprecatedRoute{}, fmt.Errorf("DEPRECATED_ROUTES 项 %q 格式应为 METHOD PATH [SUNSET] [SUCCESSOR]", entry)
	}

	rt := DeprecatedRoute{
		Method: strings.ToUpper(fields[0]),
		Path:   fields[1],
	}
	switch rt.Method {
	case "GET", "POST", "PUT", "PATCH", "DELETE":
	default:
		return DeprecatedRoute{}, fmt.Errorf("DEPRECATED_ROUTES 项 %q 的方法 %q 不受支持", entry, fields[0])
	}
	if !strings.HasPrefix(rt.Path, "/") {
		return DeprecatedRoute{}, fmt.Errorf("DEPRECATED_ROUTES 项 %q 的路径必须以 / 开头", entry)
	}

	if len(fields) >= 3 {
		sunset, err := parseSunset(fields[2])
		if err != nil {
			return DeprecatedRoute{}, fmt.Errorf("DEPRECATED_ROUTES 项 %q: %w", entry, err)
		}
		rt.Sunset = sunset
	}
	if len(fields) == 4 {
		rt.Successor = fields[3]
	}
	return rt, nil
}

func parseSunset(raw string) (time.Time, error) {
	if raw == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.ParseInLocation("2006-01-02", raw, time.UTC); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("SUNSET=%q 不是合法日期（示例 2027-06-01）", raw)
}

// routeList 让 DEPRECATED_ROUTES 同时接受 YAML 序列与分号/换行分隔标量。
// 两种写法在现场都有人用，与 EDGE_LOGIN_ALLOWED_CIDRS 的处理保持一致。
type routeList []string

func (l *routeList) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		var s string
		if err := value.Decode(&s); err != nil {
			return err
		}
		*l = routeList(splitRouteEntries(s))
	case yaml.SequenceNode:
		var items []string
		if err := value.Decode(&items); err != nil {
			return err
		}
		*l = routeList(items)
	default:
		return fmt.Errorf("DEPRECATED_ROUTES 必须是分号分隔字符串或字符串序列")
	}
	return nil
}
