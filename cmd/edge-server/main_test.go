package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// configEnvKeys 与 internal/config 的环境变量键一致（日志键按边端取）。
// 测试必须全部清空，否则宿主机残留的配置会让「默认值」断言失真。
var configEnvKeys = []string{
	"ENV", "PORT", "JWT_SECRET", "DATABASE_URL", "DATABASE_PATH",
	"AUTO_MIGRATE", "TRUSTED_PROXIES", "EDGE_TOKEN_TTL", "UI_DIR",
	"EDGE_ID", "CENTER_URL", "CENTER_TOKEN", "SYNC_INTERVAL",
	"EDGE_ADMIN_USERNAME", "EDGE_ADMIN_PASSWORD", "EDGE_BOOTSTRAP_DISABLE",
	"EDGE_LOGIN_ALLOWED_CIDRS", "EDGE_LOG_FILE",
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
// SYNC_INTERVAL 的「非法值」处理已从静默回退改为启动即报错（见 config 包），
// 这里守住「未配置时默认 5m」这一现状。
func TestLoadConfigDefaults(t *testing.T) {
	clearConfigEnv(t)

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.Port != 8081 {
		t.Errorf("Port = %d, want 8081", cfg.Port)
	}
	if cfg.EdgeID != "edge-001" {
		t.Errorf("EdgeID = %q, want edge-001", cfg.EdgeID)
	}
	if cfg.DatabasePath != "./edge.db" {
		t.Errorf("DatabasePath = %q, want ./edge.db", cfg.DatabasePath)
	}
	if cfg.SyncInterval != 5*time.Minute {
		t.Errorf("SyncInterval = %s, want 5m", cfg.SyncInterval)
	}
}

// -config 必须优先于 CONFIG_FILE。
func TestLoadConfigFlagWinsOverEnvFile(t *testing.T) {
	clearConfigEnv(t)

	flagFile := writeTempYAML(t, "EDGE_ID: flag-edge\n")
	envFile := writeTempYAML(t, "EDGE_ID: env-edge\n")
	t.Setenv("CONFIG_FILE", envFile)

	cfg, err := loadConfig(flagFile)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.EdgeID != "flag-edge" {
		t.Errorf("EdgeID = %q, want flag-edge", cfg.EdgeID)
	}
}

// CONFIG_FILE 指向不存在的文件时回退纯环境变量，而不是启动失败。
func TestLoadConfigMissingFileFallsBack(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("PORT", "18081")

	cfg, err := loadConfig(filepath.Join(t.TempDir(), "nope.yaml"))
	if err != nil {
		t.Fatalf("缺文件时必须回退: %v", err)
	}
	if cfg.Port != 18081 {
		t.Errorf("Port = %d, want 18081（回退后环境变量仍须生效）", cfg.Port)
	}
}
