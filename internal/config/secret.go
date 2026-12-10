package config

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// secretKeyEnv 是配置解密主密钥的环境变量名（base64 编码的 32 字节）。
//
// 密钥只从环境变量读，不写进 YAML：写进配置文件的密钥等于没有加密。
const secretKeyEnv = "IGH_CONFIG_KEY"

// encPrefix 标记一个加密值：ENC[base64(nonce||ciphertext)]。
//
// 只对敏感字段生效（JWT_SECRET、DATABASE_URL、CENTER_TOKEN、
// EDGE_ADMIN_PASSWORD、ALARM_WEBHOOK）。普通字段即使带这个前缀也按字面量处理，
// 避免把路径/名称里的方括号误判成密文。
const encPrefix = "ENC["

// secretField 描述一个敏感字段的读取与回写。
type secretField struct {
	key string
	get func(*Config) string
	set func(*Config, string)
}

func secretFields() []secretField {
	return []secretField{
		{"JWT_SECRET", func(c *Config) string { return c.JWTSecret }, func(c *Config, v string) { c.JWTSecret = v }},
		{"DATABASE_URL", func(c *Config) string { return c.DatabaseURL }, func(c *Config, v string) { c.DatabaseURL = v }},
		{"CENTER_TOKEN", func(c *Config) string { return c.CenterToken }, func(c *Config, v string) { c.CenterToken = v }},
		{"EDGE_ADMIN_PASSWORD", func(c *Config) string { return c.EdgeAdminPassword }, func(c *Config, v string) { c.EdgeAdminPassword = v }},
		{"ALARM_WEBHOOK", func(c *Config) string { return c.AlarmWebhook }, func(c *Config, v string) { c.AlarmWebhook = v }},
		{"LDAP_BIND_PASSWORD", func(c *Config) string { return c.LDAPBindPassword }, func(c *Config, v string) { c.LDAPBindPassword = v }},
	}
}

// resolveSecrets 解密配置里的 ENC[...] 值（NFR-072）。
//
// 需要加密时密钥缺失、格式错误、解密失败都按启动失败处理：
// 带着一个"看起来是密文其实是错误值"的配置运行，比启动失败更难排查。
func (c *Config) resolveSecrets() error {
	needed := false
	for _, f := range secretFields() {
		if strings.HasPrefix(strings.TrimSpace(f.get(c)), encPrefix) {
			needed = true
			break
		}
	}
	if !needed {
		return nil
	}

	key, err := loadSecretKey()
	if err != nil {
		return err
	}

	for _, f := range secretFields() {
		raw := strings.TrimSpace(f.get(c))
		if !strings.HasPrefix(raw, encPrefix) {
			continue
		}
		plain, err := DecryptSecret(raw, key)
		if err != nil {
			// 错误信息只点名字段，绝不回显密文或明文。
			return fmt.Errorf("%s 解密失败: %w", f.key, err)
		}
		f.set(c, plain)
	}
	return nil
}

// loadSecretKey 读取并校验 IGH_CONFIG_KEY。
func loadSecretKey() ([]byte, error) {
	raw := strings.TrimSpace(os.Getenv(secretKeyEnv))
	if raw == "" {
		return nil, fmt.Errorf("配置含加密值，但未设置 %s（base64 编码的 32 字节密钥）", secretKeyEnv)
	}
	key, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("%s 不是合法 base64: %w", secretKeyEnv, err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("%s 解码后长度必须为 32 字节（AES-256），当前为 %d", secretKeyEnv, len(key))
	}
	return key, nil
}

// EncryptSecret 用 AES-256-GCM 加密一个值，返回 ENC[...] 形式。
//
// 每次加密使用随机 nonce：同一明文两次加密结果不同，避免从配置中看出
// 两个部署是否使用了相同口令。
func EncryptSecret(plain string, key []byte) (string, error) {
	if len(key) != 32 {
		return "", errors.New("密钥长度必须为 32 字节")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return encPrefix + base64.StdEncoding.EncodeToString(sealed) + "]", nil
}

// DecryptSecret 解密 ENC[...]；非加密值原样返回。
func DecryptSecret(value string, key []byte) (string, error) {
	raw := strings.TrimSpace(value)
	if !strings.HasPrefix(raw, encPrefix) {
		return value, nil
	}
	if !strings.HasSuffix(raw, "]") {
		return "", errors.New("加密值缺少结尾的 ]")
	}
	if len(key) != 32 {
		return "", errors.New("密钥长度必须为 32 字节")
	}

	body := raw[len(encPrefix) : len(raw)-1]
	sealed, err := base64.StdEncoding.DecodeString(body)
	if err != nil {
		return "", errors.New("密文不是合法 base64")
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(sealed) < gcm.NonceSize() {
		return "", errors.New("密文长度不足")
	}

	nonce, ciphertext := sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", errors.New("解密失败（密钥错误或密文被篡改）")
	}
	return string(plain), nil
}
