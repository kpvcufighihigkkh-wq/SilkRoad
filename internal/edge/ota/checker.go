// Package ota 实现边端的更新检查、下载、校验与安装钩子执行（ADR-22）。
//
// 边端只做执行：是否更新、更新到哪个版本由中心的更新任务决定。
// 下载后必须校验 SHA256 与服务端声明的大小；安装命令只来自
// OTA_HOOK（本地配置），中心无法让边端执行任意程序。
package ota

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Config 是边端 OTA 检查器的配置。
type Config struct {
	CenterURL string
	EdgeCode  string
	Token     string
	// Dir 是版本包存放根目录，按版本隔离。
	Dir string
	// Hook 是校验通过后执行的安装命令；空 = 只下载并校验，等待人工处理。
	Hook string
	// PublicKey 是 Ed25519 公钥（base64，CTR-089）。
	// 空 = 只校验 SHA256；非空时签名缺失或不匹配一律拒绝安装。
	PublicKey string
	// CurrentVersion 是本机版本号（构建时注入）。
	CurrentVersion string
	// Interval 是检查间隔。
	Interval time.Duration
}

// UpdateInfo 与中心 check 接口的响应体一致。
type UpdateInfo struct {
	TaskID       string `json:"task_id"`
	Version      string `json:"version"`
	FileName     string `json:"file_name"`
	Size         int64  `json:"size"`
	SHA256       string `json:"sha256"`
	Signature    string `json:"signature,omitempty"`
	Notes        string `json:"notes"`
	Forced       bool   `json:"forced"`
	DownloadPath string `json:"download_path"`
}

// Result 是一次更新执行的结果。
type Result struct {
	TaskID    string
	Version   string
	FilePath  string
	Installed bool
}

// Checker 周期性地向中心查询并执行更新任务。
type Checker struct {
	cfg Config
	// retryDelay 是下载失败后的退避基数；测试可注入更小的值。
	retryDelay time.Duration
	// pubKey 非空时强制校验版本包签名。
	pubKey ed25519.PublicKey
	http   *http.Client
}

// New 创建检查器。
func New(cfg Config) (*Checker, error) {
	cfg.CenterURL = strings.TrimRight(strings.TrimSpace(cfg.CenterURL), "/")
	cfg.EdgeCode = strings.TrimSpace(cfg.EdgeCode)
	cfg.Token = strings.TrimSpace(cfg.Token)
	cfg.Dir = strings.TrimSpace(cfg.Dir)
	cfg.Hook = strings.TrimSpace(cfg.Hook)
	if cfg.CenterURL == "" || cfg.EdgeCode == "" || cfg.Token == "" {
		return nil, errors.New("OTA 需要 CENTER_URL、EDGE_ID 与 CENTER_TOKEN")
	}
	if cfg.Dir == "" {
		cfg.Dir = "ota"
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 5 * time.Minute
	}

	var pubKey ed25519.PublicKey
	if raw := strings.TrimSpace(cfg.PublicKey); raw != "" {
		decoded, err := base64.StdEncoding.DecodeString(raw)
		if err != nil || len(decoded) != ed25519.PublicKeySize {
			return nil, errors.New("OTA_PUBLIC_KEY 必须是 base64 编码的 Ed25519 公钥（32 字节）")
		}
		pubKey = ed25519.PublicKey(decoded)
	}

	return &Checker{
		cfg:        cfg,
		retryDelay: 2 * time.Second,
		pubKey:     pubKey,
		http:       &http.Client{Timeout: 10 * time.Minute},
	}, nil
}

// Start 在后台按间隔检查更新，ctx 取消时退出。
func (c *Checker) Start(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(c.cfg.Interval)
		defer ticker.Stop()

		for {
			if _, err := c.Check(ctx); err != nil {
				log.Printf("⚠️  OTA 检查失败: %v", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// Check 执行一次检查；没有任务或已是最新时返回 (nil, nil)。
func (c *Checker) Check(ctx context.Context) (*Result, error) {
	info, err := c.fetchUpdate(ctx)
	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, nil
	}
	log.Printf("⬇️  发现更新任务: %s → %s（任务 %s）", c.cfg.CurrentVersion, info.Version, info.TaskID)

	if err := c.postStatus(ctx, info.TaskID, "downloading", ""); err != nil {
		// 状态上报失败不阻断下载：本次仍按任务执行，下一次检查会重新询问。
		log.Printf("⚠️  上报 downloading 失败: %v", err)
	}

	path, err := c.download(ctx, info)
	if err != nil {
		_ = c.postStatus(ctx, info.TaskID, "failed", err.Error())
		return nil, err
	}
	result := &Result{TaskID: info.TaskID, Version: info.Version, FilePath: path}

	if err := c.postStatus(ctx, info.TaskID, "downloaded", ""); err != nil {
		log.Printf("⚠️  上报 downloaded 失败: %v", err)
	}

	if c.cfg.Hook == "" {
		log.Printf("📦 版本包已下载并校验: %s（未配置 OTA_HOOK，等待人工处理）", path)
		return result, nil
	}

	if err := c.postStatus(ctx, info.TaskID, "installing", ""); err != nil {
		log.Printf("⚠️  上报 installing 失败: %v", err)
	}
	if err := c.runHook(ctx, info, path); err != nil {
		_ = c.postStatus(ctx, info.TaskID, "failed", err.Error())
		return result, fmt.Errorf("安装命令执行失败: %w", err)
	}

	if err := c.postStatus(ctx, info.TaskID, "installed", ""); err != nil {
		log.Printf("⚠️  上报 installed 失败: %v", err)
	}
	result.Installed = true
	log.Printf("✅ 版本 %s 安装完成: %s", info.Version, path)
	return result, nil
}

// fetchUpdate 向中心查询待执行的更新。
func (c *Checker) fetchUpdate(ctx context.Context) (*UpdateInfo, error) {
	endpoint := fmt.Sprintf("%s/v1/edges/%s/ota/check?current_version=%s",
		c.cfg.CenterURL, url.PathEscape(c.cfg.EdgeCode), url.QueryEscape(c.cfg.CurrentVersion))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("构造 OTA 检查请求失败: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.Token)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 OTA 检查失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OTA 检查返回 %d: %s", resp.StatusCode, truncate(string(body), 300))
	}

	var parsed struct {
		Data *UpdateInfo `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("解析 OTA 检查响应失败: %w", err)
	}
	return parsed.Data, nil
}

// download 下载版本包到 Dir/<version>/，带有限次重试。
//
// 只对网络错误、5xx 与校验失败重试；401/403/404 是配置或授权问题，
// 重试只会把同样的失败重复三遍。
func (c *Checker) download(ctx context.Context, info *UpdateInfo) (string, error) {
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		path, err := c.downloadOnce(ctx, info)
		if err == nil {
			return path, nil
		}
		lastErr = err

		var permanent *permanentError
		if errors.As(err, &permanent) {
			return "", err
		}
		if attempt < 3 {
			delay := time.Duration(attempt) * c.retryDelay
			log.Printf("⚠️  下载失败（第 %d 次），%s 后重试: %v", attempt, delay, err)
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(delay):
			}
		}
	}
	return "", lastErr
}

// downloadOnce 下载一次并校验大小与 SHA256。
func (c *Checker) downloadOnce(ctx context.Context, info *UpdateInfo) (string, error) {
	if err := os.MkdirAll(filepath.Join(c.cfg.Dir, info.Version), 0o755); err != nil {
		return "", fmt.Errorf("创建版本目录失败: %w", err)
	}
	dest := filepath.Join(c.cfg.Dir, info.Version, filepath.Base(info.FileName))
	tmp := dest + ".part"
	// 失败的半成品必须清理，否则下一次重试会写出一个无法区分的残文件。
	defer os.Remove(tmp)

	endpoint := c.cfg.CenterURL + info.DownloadPath
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("构造下载请求失败: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.Token)

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("下载版本包失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
			resp.StatusCode == http.StatusNotFound {
			return "", &permanentError{fmt.Errorf("下载被拒绝（%d）: %s", resp.StatusCode, truncate(string(body), 200))}
		}
		return "", fmt.Errorf("下载返回 %d: %s", resp.StatusCode, truncate(string(body), 200))
	}

	f, err := os.Create(tmp)
	if err != nil {
		return "", fmt.Errorf("创建下载文件失败: %w", err)
	}
	hasher := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, hasher), resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		return "", fmt.Errorf("写入版本包失败: %w", copyErr)
	}
	if closeErr != nil {
		return "", fmt.Errorf("关闭版本包失败: %w", closeErr)
	}

	if info.Size > 0 && n != info.Size {
		return "", fmt.Errorf("版本包大小不符：期望 %d，实际 %d", info.Size, n)
	}
	digest := hasher.Sum(nil)
	got := hex.EncodeToString(digest)
	if !strings.EqualFold(got, info.SHA256) {
		return "", fmt.Errorf("版本包 SHA256 校验失败：期望 %s，实际 %s", info.SHA256, got)
	}

	// 签名可选，但配置了公钥就必须有且匹配：否则「已启用签名校验」只是摆设。
	if c.pubKey != nil {
		raw, decodeErr := base64.StdEncoding.DecodeString(strings.TrimSpace(info.Signature))
		if decodeErr != nil || len(raw) != ed25519.SignatureSize {
			return "", fmt.Errorf("版本包签名缺失或格式非法（已配置 OTA_PUBLIC_KEY）")
		}
		if !ed25519.Verify(c.pubKey, digest, raw) {
			return "", fmt.Errorf("版本包签名校验失败")
		}
	}

	if err := os.Rename(tmp, dest); err != nil {
		return "", fmt.Errorf("保存版本包失败: %w", err)
	}
	return dest, nil
}

// runHook 执行本地配置的安装命令。
//
// 命令通过 shell 解释，便于现场写「解压 + 替换 + 重启服务」之类的组合。
// 版本信息通过环境变量传入，安装脚本无需解析命令行参数。
func (c *Checker) runHook(ctx context.Context, info *UpdateInfo, path string) error {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd", "/C", c.cfg.Hook)
	} else {
		cmd = exec.CommandContext(ctx, "/bin/sh", "-c", c.cfg.Hook)
	}
	cmd.Env = append(os.Environ(),
		"IGH_OTA_FILE="+path,
		"IGH_OTA_VERSION="+info.Version,
	)

	out, err := cmd.CombinedOutput()
	if len(out) > 0 {
		log.Printf("🔧 安装命令输出（%s）: %s", info.Version, truncate(string(out), 2000))
	}
	if err != nil {
		return fmt.Errorf("%w: %s", err, truncate(string(out), 300))
	}
	return nil
}

// postStatus 上报任务状态。失败返回错误由调用方决定是否阻断。
func (c *Checker) postStatus(ctx context.Context, taskID, status, message string) error {
	payload, err := json.Marshal(map[string]string{"status": status, "message": message})
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/v1/edges/%s/ota/tasks/%s/status",
		c.cfg.CenterURL, url.PathEscape(c.cfg.EdgeCode), url.PathEscape(taskID))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(payload)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.cfg.Token)

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("状态上报返回 %d: %s", resp.StatusCode, truncate(string(body), 200))
	}
	return nil
}

// permanentError 标记不可重试的下载错误。
type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

func truncate(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut]
}
