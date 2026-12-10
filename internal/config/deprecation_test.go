package config

import (
	"strings"
	"testing"
	"time"
)

// 标量写法用分号分隔多条；日期按 UTC 零点；替代路径进入结构体。
func TestParseDeprecatedRoutesScalar(t *testing.T) {
	got, err := ParseDeprecatedRoutes([]string{
		"GET /v1/lots 2027-06-01 /v2/lots; POST /v1/lots/legacy",
	})
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("得到 %d 条, want 2", len(got))
	}
	if got[0].Method != "GET" || got[0].Path != "/v1/lots" ||
		got[0].Successor != "/v2/lots" ||
		!got[0].Sunset.Equal(time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("第一条解析异常: %+v", got[0])
	}
	if got[1].Sunset.IsZero() == false || got[1].Successor != "" {
		t.Errorf("第二条应无日期与替代路径: %+v", got[1])
	}
}

// YAML 序列与标量都必须能解码到 Config.DeprecatedRoutes。
func TestLoadDeprecatedRoutesFromYAML(t *testing.T) {
	clearConfigEnv(t)
	path := writeTempYAML(t, `
EDGE_ID: e1
CENTER_URL: http://center:9000
DEPRECATED_ROUTES:
  - "GET /v1/old 2027-06-01 /v1/new"
  - "DELETE /v1/gone"
`)
	cfg, err := Load(path, RoleEdge)
	if err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	if len(cfg.DeprecatedRoutes) != 2 || cfg.DeprecatedRoutes[1].Method != "DELETE" {
		t.Fatalf("解析结果异常: %+v", cfg.DeprecatedRoutes)
	}
}

// 环境变量覆盖文件：与其它键同样的优先级约定。
func TestDeprecatedRoutesEnvOverridesFile(t *testing.T) {
	clearConfigEnv(t)
	path := writeTempYAML(t, `
EDGE_ID: e1
CENTER_URL: http://center:9000
DEPRECATED_ROUTES: "GET /v1/file"
`)
	t.Setenv("DEPRECATED_ROUTES", "POST /v1/env 2027-01-01")

	cfg, err := Load(path, RoleEdge)
	if err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	if len(cfg.DeprecatedRoutes) != 1 || cfg.DeprecatedRoutes[0].Method != "POST" {
		t.Fatalf("环境变量未覆盖: %+v", cfg.DeprecatedRoutes)
	}
}

// 写坏必须加载即失败：公告被静默忽略比启动失败更难排查。
func TestParseDeprecatedRoutesRejectsBadEntries(t *testing.T) {
	cases := []string{
		"GET",                              // 缺路径
		"FETCH /v1/x",                      // 方法不支持
		"GET v1/x",                         // 路径不以 / 开头
		"GET /v1/x not-a-date",             // 日期非法
		"GET /v1/x 2027-06-01 /v2/x extra", // 字段过多
	}
	for _, entry := range cases {
		if _, err := ParseDeprecatedRoutes([]string{entry}); err == nil {
			t.Errorf("%q 应被拒绝", entry)
		}
	}
}

// 重复项说明配置复制粘贴没改干净，必须拒绝。
func TestParseDeprecatedRoutesRejectsDuplicates(t *testing.T) {
	_, err := ParseDeprecatedRoutes([]string{"GET /v1/x; GET /v1/x"})
	if err == nil || !strings.Contains(err.Error(), "重复") {
		t.Fatalf("重复项应报错，得到 %v", err)
	}
}

// 清单变化必须出现在 Diff 里，热更新审计才能看到。
func TestDiffReportsDeprecatedRoutes(t *testing.T) {
	prev := defaultsFor(RoleCenter)
	next := prev
	next.DeprecatedRoutes = []DeprecatedRoute{{Method: "GET", Path: "/v1/old"}}

	got := Diff(&prev, &next)
	found := false
	for _, key := range got {
		if key == "DEPRECATED_ROUTES" {
			found = true
		}
	}
	if !found {
		t.Fatalf("Diff 未包含 DEPRECATED_ROUTES: %v", got)
	}
}

// 示例配置必须仍可通过严格解码（新增键与 KnownFields 不冲突）。
func TestExampleConfigsParseDeprecatedRoutes(t *testing.T) {
	for _, role := range []Role{RoleCenter, RoleEdge} {
		path := "../../configs/" + string(role) + ".example.yaml"
		if _, err := Load(path, role); err != nil {
			t.Errorf("%s 示例配置加载失败: %v", role, err)
		}
	}
}
