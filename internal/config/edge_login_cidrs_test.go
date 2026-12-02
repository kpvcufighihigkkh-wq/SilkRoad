package config

import (
	"net/netip"
	"strings"
	"testing"
)

// 边端登录 IP 白名单：YAML 序列与逗号字符串两种写法都要能解析。
// 现场两种风格都有人写，只支持一种会让另一批人误以为配置没生效。
func TestEdgeLoginCIDRs_YAMLForms(t *testing.T) {
	clearConfigEnv(t)

	cases := []struct {
		name string
		body string
		want []string
	}{
		{
			name: "序列形式",
			body: "EDGE_LOGIN_ALLOWED_CIDRS:\n  - 10.0.0.0/8\n  - 2001:db8::/32\n",
			want: []string{"10.0.0.0/8", "2001:db8::/32"},
		},
		{
			name: "逗号字符串形式",
			body: `EDGE_LOGIN_ALLOWED_CIDRS: "10.0.0.0/8, 192.168.1.0/24"`,
			want: []string{"10.0.0.0/8", "192.168.1.0/24"},
		},
		{
			name: "空序列",
			body: "EDGE_LOGIN_ALLOWED_CIDRS: []\n",
			want: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(writeTempYAML(t, tc.body), RoleEdge)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if len(cfg.EdgeLoginAllowedCIDRs) != len(tc.want) {
				t.Fatalf("EdgeLoginAllowedCIDRs = %v, want %v", cfg.EdgeLoginAllowedCIDRs, tc.want)
			}
			for i, want := range tc.want {
				if cfg.EdgeLoginAllowedCIDRs[i] != want {
					t.Errorf("第 %d 项 = %q, want %q", i, cfg.EdgeLoginAllowedCIDRs[i], want)
				}
			}
		})
	}
}

// 空列表是开发默认（不限制），必须能正常加载；生产漏配由文档拦截，
// 而不是让本地开发因为没写白名单就起不来。
func TestEdgeLoginCIDRs_EmptyMeansUnrestricted(t *testing.T) {
	clearConfigEnv(t)

	cfg, err := Load("", RoleEdge)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.EdgeLoginAllowedCIDRs) != 0 {
		t.Errorf("默认应为空列表，got %v", cfg.EdgeLoginAllowedCIDRs)
	}
	prefixes, err := cfg.LoginAllowedPrefixes()
	if err != nil {
		t.Fatalf("LoginAllowedPrefixes: %v", err)
	}
	if len(prefixes) != 0 {
		t.Errorf("空列表不应产生任何前缀，got %v", prefixes)
	}
}

// 非法 CIDR 必须启动即失败：默默忽略会让现场以为白名单已生效，
// 实际任何人都能登录。
func TestEdgeLoginCIDRs_InvalidRejected(t *testing.T) {
	clearConfigEnv(t)

	for _, body := range []string{
		`EDGE_LOGIN_ALLOWED_CIDRS: "10.0.0.0/33"`,
		`EDGE_LOGIN_ALLOWED_CIDRS: "not-a-cidr"`,
		"EDGE_LOGIN_ALLOWED_CIDRS:\n  - 10.0.0.0/8\n  - 2001:zz::/32\n",
	} {
		if _, err := Load(writeTempYAML(t, body), RoleEdge); err == nil {
			t.Errorf("非法配置未被拒绝: %s", body)
		}
	}

	t.Setenv("EDGE_LOGIN_ALLOWED_CIDRS", "10.0.0.0/8,10.0.0.0/99")
	if _, err := Load("", RoleEdge); err == nil {
		t.Error("环境变量里的非法 CIDR 未被拒绝")
	}
}

// 环境变量覆盖文件，与其它键的优先级一致。
func TestEdgeLoginCIDRs_EnvOverridesFile(t *testing.T) {
	clearConfigEnv(t)

	path := writeTempYAML(t, `EDGE_LOGIN_ALLOWED_CIDRS: "10.0.0.0/8"`)
	t.Setenv("EDGE_LOGIN_ALLOWED_CIDRS", "192.168.5.0/24,2001:db8::/32")

	cfg, err := Load(path, RoleEdge)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := []string{"192.168.5.0/24", "2001:db8::/32"}
	if len(cfg.EdgeLoginAllowedCIDRs) != len(want) {
		t.Fatalf("EdgeLoginAllowedCIDRs = %v, want %v", cfg.EdgeLoginAllowedCIDRs, want)
	}
	for i := range want {
		if cfg.EdgeLoginAllowedCIDRs[i] != want[i] {
			t.Errorf("第 %d 项 = %q, want %q", i, cfg.EdgeLoginAllowedCIDRs[i], want[i])
		}
	}
}

// 解析后的前缀要掩掉主机位（10.1.2.3/8 -> 10.0.0.0/8），
// 否则 Contains 的语义会依赖输入里的主机位，容易让人误判。
func TestEdgeLoginCIDRs_PrefixesMasked(t *testing.T) {
	clearConfigEnv(t)

	cfg, err := Load("", RoleEdge)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	cfg.EdgeLoginAllowedCIDRs = []string{"10.1.2.3/8", "2001:db8::5/32"}

	prefixes, err := cfg.LoginAllowedPrefixes()
	if err != nil {
		t.Fatalf("LoginAllowedPrefixes: %v", err)
	}
	want := []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("2001:db8::/32"),
	}
	if len(prefixes) != len(want) {
		t.Fatalf("prefixes = %v, want %v", prefixes, want)
	}
	for i := range want {
		if prefixes[i] != want[i] {
			t.Errorf("第 %d 项 = %v, want %v", i, prefixes[i], want[i])
		}
	}
}

// 空白项（如 "10.0.0.0/8, ,192.168.0.0/16"）应被跳过，而不是当成非法值。
func TestEdgeLoginCIDRs_BlankEntriesSkipped(t *testing.T) {
	clearConfigEnv(t)

	t.Setenv("EDGE_LOGIN_ALLOWED_CIDRS", " 10.0.0.0/8 , , 192.168.0.0/16 ")

	cfg, err := Load("", RoleEdge)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.EdgeLoginAllowedCIDRs) != 2 {
		t.Fatalf("EdgeLoginAllowedCIDRs = %v, want 2 项", cfg.EdgeLoginAllowedCIDRs)
	}
	for _, item := range cfg.EdgeLoginAllowedCIDRs {
		if strings.TrimSpace(item) != item || item == "" {
			t.Errorf("存在未清理的空白项: %q", item)
		}
	}
}
