package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yourusername/igh-silkroad/internal/config"
)

// configEnvKeys 与 internal/config 的环境变量键一致（日志键按中心端取）。
// 测试必须全部清空，否则宿主机残留的配置会让「默认值」断言失真。
var configEnvKeys = []string{
	"ENV", "PORT", "JWT_SECRET", "DATABASE_URL", "DATABASE_PATH",
	"AUTO_MIGRATE", "TRUSTED_PROXIES", "EDGE_TOKEN_TTL", "UI_DIR",
	"EDGE_ID", "CENTER_URL", "CENTER_TOKEN", "SYNC_INTERVAL",
	"EDGE_ADMIN_USERNAME", "EDGE_ADMIN_PASSWORD", "EDGE_BOOTSTRAP_DISABLE",
	"EDGE_LOGIN_ALLOWED_CIDRS", "CENTER_LOG_FILE",
}

func clearConfigEnv(t *testing.T) {
	t.Helper()
	for _, key := range configEnvKeys {
		t.Setenv(key, "")
	}
	t.Setenv("CONFIG_FILE", "")
}

func writeTempYAML(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatalf("写临时配置失败: %v", err)
	}
	return p
}

// 不带任何配置文件时必须与改动前一致：纯环境变量 + 今天的默认值。
func TestLoadConfigDefaults(t *testing.T) {
	clearConfigEnv(t)

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.Port != 8201 {
		t.Errorf("Port = %d, want 8201", cfg.Port)
	}
	if cfg.DatabaseURL != "postgres://igh:igh_dev_password@localhost:5433/igh?sslmode=disable" {
		t.Errorf("DatabaseURL = %q, want 改动前的默认值", cfg.DatabaseURL)
	}
	if cfg.TrustedProxies != "127.0.0.1/32,::1/128" {
		t.Errorf("TrustedProxies = %q, want 改动前的默认值", cfg.TrustedProxies)
	}
	if cfg.EdgeTokenTTL != 30*24*time.Hour {
		t.Errorf("EdgeTokenTTL = %s, want 720h", cfg.EdgeTokenTTL)
	}
	if cfg.UIDir != "web/dist" {
		t.Errorf("UIDir = %q, want web/dist", cfg.UIDir)
	}
}

// -config 必须优先于 CONFIG_FILE。
func TestLoadConfigFlagWinsOverEnvFile(t *testing.T) {
	clearConfigEnv(t)

	flagFile := writeTempYAML(t, "PORT: 18201\n")
	envFile := writeTempYAML(t, "PORT: 18202\n")
	t.Setenv("CONFIG_FILE", envFile)

	cfg, err := loadConfig(flagFile)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.Port != 18201 {
		t.Errorf("Port = %d, want 18201", cfg.Port)
	}
}

// CONFIG_FILE 指向不存在的文件时回退纯环境变量，而不是启动失败。
func TestLoadConfigMissingFileFallsBack(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("PORT", "18203")

	cfg, err := loadConfig(filepath.Join(t.TempDir(), "nope.yaml"))
	if err != nil {
		t.Fatalf("缺文件时必须回退: %v", err)
	}
	if cfg.Port != 18203 {
		t.Errorf("Port = %d, want 18203（回退后环境变量仍须生效）", cfg.Port)
	}
}

// 中心端配置必须与示例文件同源：示例是现场照抄的模板，漂移会直接误导部署。
func TestLoadConfigExampleFile(t *testing.T) {
	clearConfigEnv(t)

	cfg, err := loadConfig(filepath.Join("..", "..", "configs", "center.example.yaml"))
	if err != nil {
		t.Fatalf("示例配置无法加载: %v", err)
	}
	if cfg.Role != config.RoleCenter {
		t.Errorf("Role = %q, want center", cfg.Role)
	}
	if cfg.Port != 8201 {
		t.Errorf("Port = %d, want 8201", cfg.Port)
	}
}
