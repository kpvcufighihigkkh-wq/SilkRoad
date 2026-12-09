package config

import (
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"
)

func newTestKey(t *testing.T) []byte {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("生成测试密钥失败: %v", err)
	}
	return key
}

// 加解密往返；同一明文两次加密结果必须不同（随机 nonce）。
func TestEncryptDecryptRoundTrip(t *testing.T) {
	key := newTestKey(t)
	plain := "postgres://igh:p@ssw0rd@db:5432/igh?sslmode=disable"

	first, err := EncryptSecret(plain, key)
	if err != nil {
		t.Fatalf("EncryptSecret: %v", err)
	}
	second, err := EncryptSecret(plain, key)
	if err != nil {
		t.Fatalf("EncryptSecret: %v", err)
	}
	if first == second {
		t.Error("同一明文两次加密结果相同，nonce 未随机化")
	}
	if !strings.HasPrefix(first, "ENC[") || !strings.HasSuffix(first, "]") {
		t.Errorf("密文格式 = %q, want ENC[...]", first)
	}
	if strings.Contains(first, "ssw0rd") {
		t.Error("密文中不得出现明文")
	}

	got, err := DecryptSecret(first, key)
	if err != nil {
		t.Fatalf("DecryptSecret: %v", err)
	}
	if got != plain {
		t.Errorf("解密结果 = %q, want %q", got, plain)
	}
}

// 非加密值必须原样返回：普通字段不应被误判。
func TestDecryptSecretPassesPlaintext(t *testing.T) {
	got, err := DecryptSecret("plain-value", newTestKey(t))
	if err != nil {
		t.Fatalf("DecryptSecret: %v", err)
	}
	if got != "plain-value" {
		t.Errorf("got %q", got)
	}
}

// 错误密钥、损坏密文、缺结尾括号都必须报错。
func TestDecryptSecretRejectsBadInput(t *testing.T) {
	key := newTestKey(t)
	enc, err := EncryptSecret("secret", key)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		value string
		key   []byte
	}{
		{"错误密钥", enc, newTestKey(t)},
		{"缺结尾括号", strings.TrimSuffix(enc, "]"), key},
		{"非 base64", "ENC[!!!]", key},
		{"密文过短", "ENC[" + base64.StdEncoding.EncodeToString([]byte("x")) + "]", key},
		{"密钥长度错误", enc, key[:16]},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecryptSecret(tc.value, tc.key); err == nil {
				t.Fatal("非法输入必须报错")
			}
		})
	}
}

// 配置里的 ENC[...] 必须在 Load 时解密；密钥缺失或错误则启动失败。
func TestLoadDecryptsSecrets(t *testing.T) {
	key := newTestKey(t)
	enc, err := EncryptSecret("encrypted-jwt-secret", key)
	if err != nil {
		t.Fatal(err)
	}

	clearConfigEnv(t)
	path := writeTempYAML(t, "EDGE_ID: e\nJWT_SECRET: "+enc+"\n")

	t.Setenv("IGH_CONFIG_KEY", base64.StdEncoding.EncodeToString(key))
	cfg, err := Load(path, RoleEdge)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.JWTSecret != "encrypted-jwt-secret" {
		t.Errorf("JWTSecret = %q, want 解密后的明文", cfg.JWTSecret)
	}

	// 缺密钥。
	clearConfigEnv(t)
	t.Setenv("IGH_CONFIG_KEY", "")
	if _, err := Load(path, RoleEdge); err == nil || !strings.Contains(err.Error(), "IGH_CONFIG_KEY") {
		t.Fatalf("缺密钥必须报错并点名，得到 %v", err)
	}

	// 错误密钥。
	clearConfigEnv(t)
	t.Setenv("IGH_CONFIG_KEY", base64.StdEncoding.EncodeToString(newTestKey(t)))
	if _, err := Load(path, RoleEdge); err == nil || !strings.Contains(err.Error(), "JWT_SECRET") {
		t.Fatalf("错误密钥必须报错并点名字段，得到 %v", err)
	}
}

// 含加密值时错误信息不得泄露密文或明文。
func TestLoadSecretErrorsDoNotLeak(t *testing.T) {
	key := newTestKey(t)
	enc, err := EncryptSecret("super-secret-value", key)
	if err != nil {
		t.Fatal(err)
	}

	clearConfigEnv(t)
	path := writeTempYAML(t, "EDGE_ID: e\nJWT_SECRET: "+enc+"\n")
	t.Setenv("IGH_CONFIG_KEY", base64.StdEncoding.EncodeToString(newTestKey(t)))
	t.Setenv("JWT_SECRET", "")

	_, err = Load(path, RoleEdge)
	if err == nil {
		t.Fatal("错误密钥必须失败")
	}
	msg := err.Error()
	if strings.Contains(msg, "super-secret-value") || strings.Contains(msg, enc) {
		t.Errorf("错误信息泄露了敏感值: %s", msg)
	}
}
