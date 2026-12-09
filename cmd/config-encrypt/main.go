package main

import (
	"crypto/rand"
	"encoding/base64"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"strings"

	"github.com/yourusername/igh-silkroad/internal/config"
)

// config-encrypt 把明文加密成可直接写进 YAML 的 ENC[...] 值（NFR-072）。
//
// 用法：
//
//	IGH_CONFIG_KEY=<base64 32字节> config-encrypt -value 'postgres://...'
//	echo -n 'postgres://...' | config-encrypt
//
// 密钥不落盘：优先用环境变量，避免进入 shell history。也可用
// config-encrypt -gen-key 生成一把新密钥。
func main() {
	value := flag.String("value", "", "要加密的明文；留空则从 stdin 读取")
	genKey := flag.Bool("gen-key", false, "生成一把新的 32 字节密钥（base64）并退出")
	flag.Parse()

	if *genKey {
		key := make([]byte, 32)
		if _, err := io.ReadFull(rand.Reader, key); err != nil {
			log.Fatalf("生成密钥失败: %v", err)
		}
		fmt.Println(base64.StdEncoding.EncodeToString(key))
		return
	}

	key, err := keyFromEnv()
	if err != nil {
		log.Fatalf("❌ %v", err)
	}

	plain := *value
	if plain == "" {
		raw, err := io.ReadAll(io.LimitReader(os.Stdin, 64<<10))
		if err != nil {
			log.Fatalf("读取 stdin 失败: %v", err)
		}
		plain = strings.TrimRight(string(raw), "\r\n")
	}
	if strings.TrimSpace(plain) == "" {
		log.Fatalf("❌ 明文为空")
	}

	enc, err := config.EncryptSecret(plain, key)
	if err != nil {
		log.Fatalf("❌ 加密失败: %v", err)
	}
	fmt.Println(enc)
}

func keyFromEnv() ([]byte, error) {
	raw := strings.TrimSpace(os.Getenv("IGH_CONFIG_KEY"))
	if raw == "" {
		return nil, fmt.Errorf("未设置 IGH_CONFIG_KEY（可先用 -gen-key 生成）")
	}
	key, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("IGH_CONFIG_KEY 不是合法 base64: %w", err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("IGH_CONFIG_KEY 解码后必须为 32 字节，当前 %d", len(key))
	}
	return key, nil
}
