package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yourusername/igh-silkroad/api/middleware"
)

// clearConfigEnv 清空全部已知配置环境变量。
//
// 测试机（尤其是现场那台）可能已经导出了其中几个键；不清空的话
// 「默认值」相关断言会读到宿主机环境，测试结果不可复现。
func clearConfigEnv(t *testing.T) {
	t.Helper()
	for _, key := range knownEnvKeys {
		t.Setenv(key, "")
	}
}

// writeTempYAML 写一个临时配置文件，权限 0600（配置可能含密钥）。
func writeTempYAML(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatalf("写临时配置失败: %v", err)
	}
	return p
}

// 同一键在文件与环境中并存时必须取环境变量：现场用文件固化基线，
// 运维临时用环境变量覆盖单个值，这是配置外部化的核心优先级约定。
func TestLoadEnvOverridesFile(t *testing.T) {
	clearConfigEnv(t)

	path := writeTempYAML(t, `
EDGE_ID: file-edge
CENTER_URL: http://file-center:9000
SYNC_INTERVAL: 10m
PORT: 9000
`)
	t.Setenv("EDGE_ID", "env-edge")
	t.Setenv("PORT", "9001")

	cfg, err := Load(path, RoleEdge)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.EdgeID != "env-edge" {
		t.Errorf("EdgeID = %q, want env-edge（环境变量必须覆盖文件）", cfg.EdgeID)
	}
	if cfg.Port != 9001 {
		t.Errorf("Port = %d, want 9001（环境变量必须覆盖文件）", cfg.Port)
	}
	// 文件里独有的键必须生效，不能被「回退默认值」吞掉。
	if cfg.CenterURL != "http://file-center:9000" {
		t.Errorf("CenterURL = %q, want 文件值", cfg.CenterURL)
	}
	if cfg.SyncInterval != 10*time.Minute {
		t.Errorf("SyncInterval = %s, want 10m", cfg.SyncInterval)
	}
	if !strings.Contains(cfg.Source, path) {
		t.Errorf("Source = %q 必须包含文件路径 %q", cfg.Source, path)
	}
	if !strings.Contains(cfg.Source, "环境变量") {
		t.Errorf("Source = %q 必须注明环境变量覆盖", cfg.Source)
	}
}

// 严格解码：未知键必须报错。拼错的键若被静默忽略，运维会以为配置生效了。
func TestLoadRejectsUnknownKey(t *testing.T) {
	clearConfigEnv(t)
	path := writeTempYAML(t, "EDGE_ID: e\nNOT_A_REAL_KEY: x\n")

	_, err := Load(path, RoleEdge)
	if err == nil {
		t.Fatal("含未知键的配置必须报错")
	}
	if !strings.Contains(err.Error(), "NOT_A_REAL_KEY") {
		t.Errorf("错误信息必须点名未知键，得到 %v", err)
	}
	if !strings.Contains(err.Error(), path) {
		t.Errorf("错误信息必须包含文件路径，得到 %v", err)
	}
}

// 显式给出的非法值必须报错，而不是静默回退：
// PORT=0 会让进程绑定随机端口，EDGE_TOKEN_TTL=-1s 会让设备凭证立即过期。
func TestLoadRejectsInvalidValues(t *testing.T) {
	cases := []struct {
		name  string
		key   string
		value string
	}{
		{"端口越界", "PORT", "70000"},
		{"端口为零", "PORT", "0"},
		{"端口非数字", "PORT", "abc"},
		{"凭证有效期负数", "EDGE_TOKEN_TTL", "-1s"},
		{"凭证有效期为零", "EDGE_TOKEN_TTL", "0s"},
		{"同步间隔负数", "SYNC_INTERVAL", "-5m"},
		{"同步间隔为零", "SYNC_INTERVAL", "0"},
		{"同步间隔无单位", "SYNC_INTERVAL", "5"},
		{"布尔值非法", "AUTO_MIGRATE", "maybe"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			t.Setenv(tc.key, tc.value)

			if _, err := Load("", RoleCenter); err == nil {
				t.Fatalf("%s=%q 必须被拒绝", tc.key, tc.value)
			}
		})
	}
}

// 配置文件不存在时回退纯环境变量，且各字段等于改动前的默认值。
// 这是保证「不配置 CONFIG_FILE 的现有部署行为完全不变」的关键。
func TestLoadMissingFileFallsBackToDefaults(t *testing.T) {
	clearConfigEnv(t)
	missing := filepath.Join(t.TempDir(), "nope.yaml")

	center, err := Load(missing, RoleCenter)
	if err != nil {
		t.Fatalf("缺文件时必须回退而非报错: %v", err)
	}
	checkCenterDefaults(t, center)
	if !strings.Contains(center.Source, "不存在") {
		t.Errorf("Source = %q 必须说明配置文件不存在", center.Source)
	}

	edge, err := Load(missing, RoleEdge)
	if err != nil {
		t.Fatalf("缺文件时必须回退而非报错: %v", err)
	}
	checkEdgeDefaults(t, edge)

	// 缺文件并不妨碍环境变量生效。
	t.Setenv("PORT", "9999")
	edge, err = Load(missing, RoleEdge)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if edge.Port != 9999 {
		t.Errorf("Port = %d, want 9999（缺文件不应吞掉环境变量）", edge.Port)
	}
}

// 未提供任何配置文件时同样是纯环境变量，字段等于今天的默认值。
func TestLoadNoPathUsesEnvDefaults(t *testing.T) {
	clearConfigEnv(t)

	edge, err := Load("", RoleEdge)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	checkEdgeDefaults(t, edge)
	if edge.Source != "环境变量" {
		t.Errorf("Source = %q, want \"环境变量\"", edge.Source)
	}
}

func checkCenterDefaults(t *testing.T, cfg *Config) {
	t.Helper()
	want := map[string]any{
		"Env":            "development",
		"Port":           8201,
		"JWTSecret":      DefaultCenterJWTSecret,
		"DatabaseURL":    "postgres://igh:igh_dev_password@localhost:5433/igh?sslmode=disable",
		"AutoMigrate":    false,
		"TrustedProxies": "127.0.0.1/32,::1/128",
		"EdgeTokenTTL":   DefaultEdgeTokenTTL,
		"UIDir":          "web/dist",
		"LogFile":        "",
	}
	got := map[string]any{
		"Env":            cfg.Env,
		"Port":           cfg.Port,
		"JWTSecret":      cfg.JWTSecret,
		"DatabaseURL":    cfg.DatabaseURL,
		"AutoMigrate":    cfg.AutoMigrate,
		"TrustedProxies": cfg.TrustedProxies,
		"EdgeTokenTTL":   cfg.EdgeTokenTTL,
		"UIDir":          cfg.UIDir,
		"LogFile":        cfg.LogFile,
	}
	for key, wantVal := range want {
		if got[key] != wantVal {
			t.Errorf("中心端默认 %s = %v, want %v", key, got[key], wantVal)
		}
	}
}

func checkEdgeDefaults(t *testing.T, cfg *Config) {
	t.Helper()
	want := map[string]any{
		"Env":            "development",
		"Port":           8081,
		"JWTSecret":      DefaultEdgeJWTSecret,
		"DatabasePath":   "./edge.db",
		"EdgeID":         "edge-001",
		"CenterURL":      "http://localhost:8201",
		"CenterToken":    "",
		"SyncInterval":   5 * time.Minute,
		"AutoMigrate":    false,
		"UIDir":          "",
		"DatabaseURL":    "",
		"TrustedProxies": "",
		"EdgeTokenTTL":   time.Duration(0),
		"LogFile":        "",
	}
	got := map[string]any{
		"Env":            cfg.Env,
		"Port":           cfg.Port,
		"JWTSecret":      cfg.JWTSecret,
		"DatabasePath":   cfg.DatabasePath,
		"EdgeID":         cfg.EdgeID,
		"CenterURL":      cfg.CenterURL,
		"CenterToken":    cfg.CenterToken,
		"SyncInterval":   cfg.SyncInterval,
		"AutoMigrate":    cfg.AutoMigrate,
		"UIDir":          cfg.UIDir,
		"DatabaseURL":    cfg.DatabaseURL,
		"TrustedProxies": cfg.TrustedProxies,
		"EdgeTokenTTL":   cfg.EdgeTokenTTL,
		"LogFile":        cfg.LogFile,
	}
	for key, wantVal := range want {
		if got[key] != wantVal {
			t.Errorf("边端默认 %s = %v, want %v", key, got[key], wantVal)
		}
	}
}

// -config 参数优先于 CONFIG_FILE 环境变量。
func TestLoadFromFlagPrecedence(t *testing.T) {
	clearConfigEnv(t)

	flagFile := writeTempYAML(t, "EDGE_ID: from-flag\n")
	envFile := writeTempYAML(t, "EDGE_ID: from-env-file\n")
	t.Setenv("CONFIG_FILE", envFile)

	cfg, err := LoadFromFlag(flagFile, RoleEdge)
	if err != nil {
		t.Fatalf("LoadFromFlag: %v", err)
	}
	if cfg.EdgeID != "from-flag" {
		t.Errorf("EdgeID = %q, want from-flag（-config 必须优先）", cfg.EdgeID)
	}

	cfg, err = LoadFromFlag("", RoleEdge)
	if err != nil {
		t.Fatalf("LoadFromFlag: %v", err)
	}
	if cfg.EdgeID != "from-env-file" {
		t.Errorf("EdgeID = %q, want from-env-file（未给 -config 时读 CONFIG_FILE）", cfg.EdgeID)
	}
}

// 全部键都要真正接到环境变量上：漏接一个，现场覆盖就会失效。
// 日志落盘键按角色区分（EDGE_LOG_FILE / CENTER_LOG_FILE），下面分别验证。
func TestLoadEveryEnvKey(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("ENV", "production")
	t.Setenv("PORT", "9123")
	t.Setenv("JWT_SECRET", "secret-x")
	t.Setenv("DATABASE_URL", "postgres://u:p@h:1/db")
	t.Setenv("DATABASE_PATH", "/tmp/edge.db")
	t.Setenv("AUTO_MIGRATE", "true")
	t.Setenv("TRUSTED_PROXIES", "10.0.0.0/8, 192.168.1.1")
	t.Setenv("EDGE_TOKEN_TTL", "48h")
	t.Setenv("UI_DIR", "/srv/ui")
	t.Setenv("EDGE_ID", "edge-042")
	t.Setenv("CENTER_URL", "http://center:8201")
	t.Setenv("CENTER_TOKEN", "tok")
	t.Setenv("SYNC_INTERVAL", "90s")
	t.Setenv("EDGE_ADMIN_USERNAME", "admin")
	t.Setenv("EDGE_ADMIN_PASSWORD", "pw")
	t.Setenv("EDGE_BOOTSTRAP_DISABLE", "1")
	t.Setenv("EDGE_LOGIN_ALLOWED_CIDRS", "10.0.0.0/8, 192.168.30.0/24")
	t.Setenv("CENTER_LOG_FILE", "/var/log/igh-center")
	t.Setenv("EDGE_LOG_FILE", "/var/log/igh-edge")

	cfg, err := Load("", RoleCenter)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	checks := []struct {
		key  string
		got  any
		want any
	}{
		{"ENV", cfg.Env, "production"},
		{"PORT", cfg.Port, 9123},
		{"JWT_SECRET", cfg.JWTSecret, "secret-x"},
		{"DATABASE_URL", cfg.DatabaseURL, "postgres://u:p@h:1/db"},
		{"DATABASE_PATH", cfg.DatabasePath, "/tmp/edge.db"},
		{"AUTO_MIGRATE", cfg.AutoMigrate, true},
		{"TRUSTED_PROXIES", cfg.TrustedProxies, "10.0.0.0/8, 192.168.1.1"},
		{"EDGE_TOKEN_TTL", cfg.EdgeTokenTTL, 48 * time.Hour},
		{"UI_DIR", cfg.UIDir, "/srv/ui"},
		{"EDGE_ID", cfg.EdgeID, "edge-042"},
		{"CENTER_URL", cfg.CenterURL, "http://center:8201"},
		{"CENTER_TOKEN", cfg.CenterToken, "tok"},
		{"SYNC_INTERVAL", cfg.SyncInterval, 90 * time.Second},
		{"EDGE_ADMIN_USERNAME", cfg.EdgeAdminUsername, "admin"},
		{"EDGE_ADMIN_PASSWORD", cfg.EdgeAdminPassword, "pw"},
		{"EDGE_BOOTSTRAP_DISABLE", cfg.EdgeBootstrapDisable, true},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s 未从环境变量生效：got %v, want %v", c.key, c.got, c.want)
		}
	}

	// 切片键不能用 != 比较，单独断言；值必须已按逗号拆分并去空白。
	if got := strings.Join(cfg.EdgeLoginAllowedCIDRs, ","); got != "10.0.0.0/8,192.168.30.0/24" {
		t.Errorf("EDGE_LOGIN_ALLOWED_CIDRS 未从环境变量生效：got %v", cfg.EdgeLoginAllowedCIDRs)
	}

	// 中心端只认 CENTER_LOG_FILE；EDGE_LOG_FILE 同时存在也不得串键。
	if cfg.LogFile != "/var/log/igh-center" {
		t.Errorf("CENTER_LOG_FILE 未生效：LogFile = %q", cfg.LogFile)
	}

	// 边端反过来只认 EDGE_LOG_FILE。
	edgeCfg, err := Load("", RoleEdge)
	if err != nil {
		t.Fatalf("Load(RoleEdge): %v", err)
	}
	if edgeCfg.LogFile != "/var/log/igh-edge" {
		t.Errorf("EDGE_LOG_FILE 未生效：LogFile = %q", edgeCfg.LogFile)
	}
}

// knownEnvKeys 必须恰好是现有的 36 个键，多一个少一个都说明覆盖清单漂移。
func TestKnownEnvKeysCoverage(t *testing.T) {
	want := []string{
		"ENV", "PORT", "JWT_SECRET", "DATABASE_URL", "DATABASE_PATH",
		"AUTO_MIGRATE", "TRUSTED_PROXIES", "EDGE_TOKEN_TTL", "UI_DIR",
		"EDGE_ID", "CENTER_URL", "CENTER_TOKEN", "SYNC_INTERVAL",
		"EDGE_ADMIN_USERNAME", "EDGE_ADMIN_PASSWORD", "EDGE_BOOTSTRAP_DISABLE",
		"EDGE_LOGIN_ALLOWED_CIDRS", "EDGE_LOG_FILE", "CENTER_LOG_FILE",
		"EDGE_PLC_FILE", "EDGE_PRINTER_FILE", "EDGE_RETENTION_FILE",
		"ALARM_WEBHOOK", "EDGE_SORTING_FILE", "OTA_DIR", "OTA_HOOK",
		"OTA_PUBLIC_KEY", "OTA_ROLLBACK_HOOK", "TLS_CERT_FILE", "TLS_KEY_FILE",
		"DEPRECATED_ROUTES", "LDAP_URL", "LDAP_BASE_DN", "LDAP_BIND_DN",
		"LDAP_BIND_PASSWORD", "LDAP_USER_FILTER",
	}
	if len(knownEnvKeys) != len(want) {
		t.Fatalf("knownEnvKeys 有 %d 个，want %d", len(knownEnvKeys), len(want))
	}
	set := make(map[string]bool, len(knownEnvKeys))
	for _, k := range knownEnvKeys {
		set[k] = true
	}
	for _, k := range want {
		if !set[k] {
			t.Errorf("knownEnvKeys 缺少 %s", k)
		}
	}
}

func validCenterConfig() Config {
	return Config{
		Role:           RoleCenter,
		Env:            "development",
		Port:           8201,
		JWTSecret:      DefaultCenterJWTSecret,
		DatabaseURL:    "postgres://igh:igh_dev_password@localhost:5433/igh?sslmode=disable",
		TrustedProxies: "127.0.0.1/32,::1/128",
		EdgeTokenTTL:   DefaultEdgeTokenTTL,
		UIDir:          "web/dist",
	}
}

func validEdgeConfig() Config {
	return Config{
		Role:         RoleEdge,
		Env:          "development",
		Port:         8081,
		JWTSecret:    DefaultEdgeJWTSecret,
		DatabasePath: "./edge.db",
		EdgeID:       "edge-001",
		CenterURL:    "http://localhost:8201",
		SyncInterval: 5 * time.Minute,
	}
}

func TestValidateAcceptsValidConfigs(t *testing.T) {
	center := validCenterConfig()
	if err := center.Validate(); err != nil {
		t.Errorf("合法中心端配置被拒绝: %v", err)
	}
	edge := validEdgeConfig()
	if err := edge.Validate(); err != nil {
		t.Errorf("合法边端配置被拒绝: %v", err)
	}
}

func TestValidateRejectsInvalidConfigs(t *testing.T) {
	cases := []struct {
		name   string
		base   func() Config
		mutate func(*Config)
	}{
		{"端口 70000", validCenterConfig, func(c *Config) { c.Port = 70000 }},
		{"端口 0", validCenterConfig, func(c *Config) { c.Port = 0 }},
		{"端口负数", validCenterConfig, func(c *Config) { c.Port = -1 }},
		{"JWT 为空", validCenterConfig, func(c *Config) { c.JWTSecret = "" }},
		{"JWT 全空白", validCenterConfig, func(c *Config) { c.JWTSecret = "   " }},
		{"凭证有效期 -1s", validCenterConfig, func(c *Config) { c.EdgeTokenTTL = -time.Second }},
		{"凭证有效期 0", validCenterConfig, func(c *Config) { c.EdgeTokenTTL = 0 }},
		{"代理不可解析", validCenterConfig, func(c *Config) { c.TrustedProxies = "not-a-cidr" }},
		{"中心端缺 DATABASE_URL", validCenterConfig, func(c *Config) { c.DatabaseURL = "" }},
		{"边端缺 DATABASE_PATH", validEdgeConfig, func(c *Config) { c.DatabasePath = "" }},
		{"边端同步间隔 0", validEdgeConfig, func(c *Config) { c.SyncInterval = 0 }},
		{"边端同步间隔负数", validEdgeConfig, func(c *Config) { c.SyncInterval = -time.Minute }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.base()
			tc.mutate(&cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatal("非法配置必须被 Validate 拒绝")
			}
		})
	}
}

// 示例配置不许漂移：直接加载仓库里的两份示例，必须通过校验。
func TestExampleConfigsPassValidation(t *testing.T) {
	clearConfigEnv(t)
	root := filepath.Join("..", "..", "configs")

	cases := []struct {
		file     string
		role     Role
		wantPort int
	}{
		{"center.example.yaml", RoleCenter, 8201},
		{"edge.example.yaml", RoleEdge, 8081},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			cfg, err := Load(filepath.Join(root, tc.file), tc.role)
			if err != nil {
				t.Fatalf("示例配置无法加载（已漂移？）: %v", err)
			}
			if err := cfg.Validate(); err != nil {
				t.Fatalf("示例配置未通过校验（已漂移？）: %v", err)
			}
			if cfg.Port != tc.wantPort {
				t.Errorf("端口 = %d, want %d（示例应与开发约定一致）", cfg.Port, tc.wantPort)
			}
		})
	}
}

// 默认值与 middleware 的默认凭证有效期必须同源，避免两处常量各改一处。
func TestDefaultEdgeTokenTTLMatchesMiddleware(t *testing.T) {
	if DefaultEdgeTokenTTL != middleware.DefaultEdgeTokenTTL {
		t.Fatalf("DefaultEdgeTokenTTL = %s, want %s",
			DefaultEdgeTokenTTL, middleware.DefaultEdgeTokenTTL)
	}
}

// HTTPS 证书必须成对且可加载（NFR-015）：只配一个或文件写错都要启动即失败。
func TestValidateTLS(t *testing.T) {
	certPath, keyPath := writeSelfSignedCert(t)

	cases := []struct {
		name string
		cert string
		key  string
		ok   bool
	}{
		{"都未配置", "", "", true},
		{"只配证书", certPath, "", false},
		{"只配私钥", "", keyPath, false},
		{"文件不存在", certPath + ".nope", keyPath, false},
		{"有效证书对", certPath, keyPath, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validCenterConfig()
			cfg.TLSCertFile = tc.cert
			cfg.TLSKeyFile = tc.key
			err := cfg.Validate()
			if tc.ok && err != nil {
				t.Fatalf("应通过校验: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("应被拒绝")
			}
		})
	}
}

// writeSelfSignedCert 生成一份临时自签证书，供 TLS 校验用例使用。
func writeSelfSignedCert(t *testing.T) (certPath, keyPath string) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成私钥失败: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "igh-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("签发证书失败: %v", err)
	}

	dir := t.TempDir()
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("编码私钥失败: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}
