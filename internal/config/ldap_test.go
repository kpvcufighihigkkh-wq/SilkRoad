package config

import (
	"strings"
	"testing"
)

// 完整的 LDAP 预留配置可加载；登录行为不受影响（仅形状校验）。
func TestLDAPConfigLoads(t *testing.T) {
	clearConfigEnv(t)
	path := writeTempYAML(t, `
EDGE_ID: e1
CENTER_URL: http://center:9000
LDAP_URL: "ldaps://ad.example.local:636"
LDAP_BASE_DN: "DC=example,DC=local"
LDAP_BIND_DN: "CN=svc,DC=example,DC=local"
LDAP_BIND_PASSWORD: "secret"
LDAP_USER_FILTER: "(sAMAccountName={username})"
`)
	cfg, err := Load(path, RoleEdge)
	if err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	if cfg.LDAPURL != "ldaps://ad.example.local:636" || cfg.LDAPBaseDN == "" {
		t.Fatalf("LDAP 字段未加载: %+v", cfg)
	}
}

// 只填一半的目录参数必须启动即失败：接入真实实现后不会带着残缺配置连目录。
func TestLDAPConfigRejectsIncomplete(t *testing.T) {
	cases := []string{
		"LDAP_BIND_DN: \"CN=svc\"",                              // 缺 URL 与 BASE_DN
		"LDAP_URL: \"ldaps://ad.local\"",                        // 缺 BASE_DN
		"LDAP_URL: \"http://ad.local\"\nLDAP_BASE_DN: \"DC=x\"", // 协议不对
	}
	for _, extra := range cases {
		clearConfigEnv(t)
		path := writeTempYAML(t, "EDGE_ID: e1\nCENTER_URL: http://center:9000\n"+extra+"\n")
		if _, err := Load(path, RoleEdge); err == nil || !strings.Contains(err.Error(), "LDAP") {
			t.Errorf("配置 %q 应被拒绝，得到 %v", extra, err)
		}
	}
}

// 环境变量与其它键一样覆盖文件。
func TestLDAPConfigEnvOverride(t *testing.T) {
	clearConfigEnv(t)
	path := writeTempYAML(t, `
EDGE_ID: e1
CENTER_URL: http://center:9000
LDAP_URL: "ldap://file.local"
LDAP_BASE_DN: "DC=file"
`)
	t.Setenv("LDAP_URL", "ldaps://env.local")

	cfg, err := Load(path, RoleEdge)
	if err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	if cfg.LDAPURL != "ldaps://env.local" {
		t.Fatalf("LDAP_URL = %q, want 环境变量值", cfg.LDAPURL)
	}
}
