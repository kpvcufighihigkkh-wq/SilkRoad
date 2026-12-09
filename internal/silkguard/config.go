// Package silkguard 实现 IGH-SilkGuard 双机热备服务（ADR-19）。
//
// 职责：主备心跳、PostgreSQL 流复制状态监控、故障提升（pg promote）、
// 脑裂隔离与 igh-center 角色切换通知。SilkGuard 是独立进程，与
// igh-center 解耦：它只通过 HTTP 调用 center 的内部 HA 接口。
package silkguard

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Role 是节点在集群中的角色。
type Role string

const (
	// RoleActive 是本机写模式：PostgreSQL 已提升为 Primary，接受边端写入。
	RoleActive Role = "active"
	// RoleStandby 是热备：PostgreSQL 为 Replica，等待接管。
	RoleStandby Role = "standby"
)

// Config 是 SilkGuard 的运行配置。
type Config struct {
	// Source 描述配置来源，供启动日志使用（不含密钥）。
	Source string

	// NodeID 是本节点标识，用于心跳与日志。
	NodeID string
	// Role 是初始角色。
	Role Role
	// Listen 是 HTTP 监听地址（心跳与状态接口）。
	Listen string
	// PeerURL 是对端 SilkGuard 地址，如 http://192.168.1.102:8888。
	PeerURL string

	// HeartbeatInterval 是发送心跳的间隔。
	HeartbeatInterval time.Duration
	// HeartbeatTimeout 是判定对端失联的时长；必须大于 interval。
	HeartbeatTimeout time.Duration

	// PostgresDSN 是本机 PostgreSQL 连接串；空 = 不监控数据库，
	// 只按心跳判断（适用于数据库由外部编排管理的部署）。
	PostgresDSN string
	// ReplicationLagQuery 是可选的单值查询（字节），用于判断复制延迟；
	// 空 = 跳过延迟检查。
	ReplicationLagQuery string
	// MaxLagBytes 是允许提升的最大复制延迟。
	MaxLagBytes int64
	// PromoteCommand 是本机 PostgreSQL 的升级命令（如 pg_ctl promote -D ...）。
	// 空 = 不自动提升，只记录严重告警并等待人工介入。
	PromoteCommand string
	// PromoteTimeout 是等待提升完成的最长时间。
	PromoteTimeout time.Duration
	// RewindCommand 是旧主重加入时的回退命令（HA-008，如 pg_rewind）。
	// 空 = 只记录严重告警并等待人工处理。
	RewindCommand string
	// RewindTimeout 是回退命令的最长执行时间。
	RewindTimeout time.Duration

	// CenterURL 是本机 igh-center 地址。
	CenterURL string
	// PeerCenterURL 是对端 igh-center 地址；用于在提升前二次确认对端确实不可用。
	// 空 = 跳过这项确认（仅凭心跳与网络判断）。
	PeerCenterURL      string
	CenterHealthPath   string
	CenterActivatePath string
	CenterStandbyPath  string

	// FencingCommand 是提升前隔离对端的命令（如 ssh root@peer systemctl stop igh-center）。
	// 空 = 不隔离。执行失败只告警，不阻断提升。
	FencingCommand string
	FencingTimeout time.Duration

	// LogFile 是日志落盘目录；空 = 仅 stdout。
	LogFile string
}

// envOverrides 是允许从环境变量覆盖的键：部署时可只替换地址与口令，
// 不必为每台主机维护一份完整 YAML。
var envOverrides = []struct {
	env string
	key string
}{
	{"SILKGUARD_ROLE", "ROLE"},
	{"SILKGUARD_LISTEN", "LISTEN"},
	{"SILKGUARD_PEER_URL", "PEER_URL"},
	{"SILKGUARD_CENTER_URL", "CENTER_URL"},
	{"SILKGUARD_PEER_CENTER_URL", "PEER_CENTER_URL"},
	{"SILKGUARD_POSTGRES_DSN", "POSTGRES_DSN"},
	{"SILKGUARD_REWIND_COMMAND", "REWIND_COMMAND"},
}

// Load 加载配置：默认值 → YAML → 环境变量，然后校验。
func Load(path string) (*Config, error) {
	cfg := defaults()

	source := "内置默认值"
	if strings.TrimSpace(path) != "" {
		data, err := os.ReadFile(path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			return nil, fmt.Errorf("SilkGuard 配置文件不存在: %s", path)
		case err != nil:
			return nil, fmt.Errorf("读取 SilkGuard 配置失败 %s: %w", path, err)
		default:
			if err := cfg.applyYAML(data); err != nil {
				return nil, fmt.Errorf("解析 SilkGuard 配置 %s 失败: %w", path, err)
			}
			source = "文件 " + path
		}
	}
	if cfg.applyEnv() {
		source += "（环境变量覆盖）"
	}
	cfg.Source = source

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// fileConfig 是 YAML 原始映射。
type fileConfig struct {
	NodeID  string `yaml:"NODE_ID"`
	Role    string `yaml:"ROLE"`
	Listen  string `yaml:"LISTEN"`
	PeerURL string `yaml:"PEER_URL"`

	HeartbeatInterval *string `yaml:"HEARTBEAT_INTERVAL"`
	HeartbeatTimeout  *string `yaml:"HEARTBEAT_TIMEOUT"`

	PostgresDSN         string  `yaml:"POSTGRES_DSN"`
	ReplicationLagQuery string  `yaml:"REPLICATION_LAG_QUERY"`
	MaxLagBytes         *int64  `yaml:"MAX_LAG_BYTES"`
	PromoteCommand      string  `yaml:"PROMOTE_COMMAND"`
	PromoteTimeout      *string `yaml:"PROMOTE_TIMEOUT"`
	RewindCommand       string  `yaml:"REWIND_COMMAND"`
	RewindTimeout       *string `yaml:"REWIND_TIMEOUT"`

	CenterURL          string `yaml:"CENTER_URL"`
	PeerCenterURL      string `yaml:"PEER_CENTER_URL"`
	CenterHealthPath   string `yaml:"CENTER_HEALTH_PATH"`
	CenterActivatePath string `yaml:"CENTER_ACTIVATE_PATH"`
	CenterStandbyPath  string `yaml:"CENTER_STANDBY_PATH"`

	FencingCommand string  `yaml:"FENCING_COMMAND"`
	FencingTimeout *string `yaml:"FENCING_TIMEOUT"`

	LogFile string `yaml:"LOG_FILE"`
}

func (c *Config) applyYAML(data []byte) error {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var fc fileConfig
	if err := dec.Decode(&fc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}

	if fc.NodeID != "" {
		c.NodeID = fc.NodeID
	}
	if fc.Role != "" {
		c.Role = Role(strings.TrimSpace(fc.Role))
	}
	if fc.Listen != "" {
		c.Listen = fc.Listen
	}
	if fc.PeerURL != "" {
		c.PeerURL = fc.PeerURL
	}
	if fc.HeartbeatInterval != nil && *fc.HeartbeatInterval != "" {
		d, err := parsePositive("HEARTBEAT_INTERVAL", *fc.HeartbeatInterval)
		if err != nil {
			return err
		}
		c.HeartbeatInterval = d
	}
	if fc.HeartbeatTimeout != nil && *fc.HeartbeatTimeout != "" {
		d, err := parsePositive("HEARTBEAT_TIMEOUT", *fc.HeartbeatTimeout)
		if err != nil {
			return err
		}
		c.HeartbeatTimeout = d
	}
	if fc.PostgresDSN != "" {
		c.PostgresDSN = fc.PostgresDSN
	}
	if fc.ReplicationLagQuery != "" {
		c.ReplicationLagQuery = fc.ReplicationLagQuery
	}
	if fc.MaxLagBytes != nil {
		c.MaxLagBytes = *fc.MaxLagBytes
	}
	if fc.PromoteCommand != "" {
		c.PromoteCommand = fc.PromoteCommand
	}
	if fc.PromoteTimeout != nil && *fc.PromoteTimeout != "" {
		d, err := parsePositive("PROMOTE_TIMEOUT", *fc.PromoteTimeout)
		if err != nil {
			return err
		}
		c.PromoteTimeout = d
	}
	if fc.RewindCommand != "" {
		c.RewindCommand = fc.RewindCommand
	}
	if fc.RewindTimeout != nil && *fc.RewindTimeout != "" {
		d, err := parsePositive("REWIND_TIMEOUT", *fc.RewindTimeout)
		if err != nil {
			return err
		}
		c.RewindTimeout = d
	}
	if fc.CenterURL != "" {
		c.CenterURL = fc.CenterURL
	}
	if fc.PeerCenterURL != "" {
		c.PeerCenterURL = fc.PeerCenterURL
	}
	if fc.CenterHealthPath != "" {
		c.CenterHealthPath = fc.CenterHealthPath
	}
	if fc.CenterActivatePath != "" {
		c.CenterActivatePath = fc.CenterActivatePath
	}
	if fc.CenterStandbyPath != "" {
		c.CenterStandbyPath = fc.CenterStandbyPath
	}
	if fc.FencingCommand != "" {
		c.FencingCommand = fc.FencingCommand
	}
	if fc.FencingTimeout != nil && *fc.FencingTimeout != "" {
		d, err := parsePositive("FENCING_TIMEOUT", *fc.FencingTimeout)
		if err != nil {
			return err
		}
		c.FencingTimeout = d
	}
	if fc.LogFile != "" {
		c.LogFile = fc.LogFile
	}
	return nil
}

// applyEnv 用环境变量覆盖，返回是否生效。
func (c *Config) applyEnv() bool {
	applied := false
	for _, item := range envOverrides {
		v := strings.TrimSpace(os.Getenv(item.env))
		if v == "" {
			continue
		}
		switch item.key {
		case "ROLE":
			c.Role = Role(v)
		case "LISTEN":
			c.Listen = v
		case "PEER_URL":
			c.PeerURL = v
		case "CENTER_URL":
			c.CenterURL = v
		case "PEER_CENTER_URL":
			c.PeerCenterURL = v
		case "POSTGRES_DSN":
			c.PostgresDSN = v
		case "REWIND_COMMAND":
			c.RewindCommand = v
		}
		applied = true
	}
	return applied
}

// Validate 校验配置。写错的配置必须启动即失败：热备参数错了，
// 故障时才发现就晚了。
func (c *Config) Validate() error {
	if strings.TrimSpace(c.NodeID) == "" {
		return errors.New("NODE_ID 不能为空")
	}
	switch c.Role {
	case RoleActive, RoleStandby:
	default:
		return fmt.Errorf("ROLE 必须是 active 或 standby，当前为 %q", c.Role)
	}
	if strings.TrimSpace(c.Listen) == "" {
		return errors.New("LISTEN 不能为空")
	}
	if err := validateHTTPURL("PEER_URL", c.PeerURL); err != nil {
		return err
	}
	if err := validateHTTPURL("CENTER_URL", c.CenterURL); err != nil {
		return err
	}
	if c.PeerCenterURL != "" {
		if err := validateHTTPURL("PEER_CENTER_URL", c.PeerCenterURL); err != nil {
			return err
		}
	}
	if c.HeartbeatInterval <= 0 {
		return fmt.Errorf("HEARTBEAT_INTERVAL 必须为正数，当前为 %s", c.HeartbeatInterval)
	}
	if c.HeartbeatTimeout <= c.HeartbeatInterval {
		return fmt.Errorf("HEARTBEAT_TIMEOUT（%s）必须大于 HEARTBEAT_INTERVAL（%s）",
			c.HeartbeatTimeout, c.HeartbeatInterval)
	}
	if c.MaxLagBytes < 0 {
		return fmt.Errorf("MAX_LAG_BYTES 不能为负数，当前为 %d", c.MaxLagBytes)
	}
	if c.PromoteTimeout <= 0 {
		return fmt.Errorf("PROMOTE_TIMEOUT 必须为正数，当前为 %s", c.PromoteTimeout)
	}
	if c.RewindTimeout <= 0 {
		return fmt.Errorf("REWIND_TIMEOUT 必须为正数，当前为 %s", c.RewindTimeout)
	}
	if c.FencingTimeout <= 0 {
		return fmt.Errorf("FENCING_TIMEOUT 必须为正数，当前为 %s", c.FencingTimeout)
	}
	if c.PostgresDSN == "" && c.PromoteCommand != "" {
		// 没有 DSN 时无法验证提升结果，但仍允许执行命令（由运维自行确认）。
		// 这不是错误，只在启动日志里提示。
		return nil
	}
	return nil
}

func validateHTTPURL(key, raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("%s 必须是合法的 http(s) 地址，当前为 %q", key, raw)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%s 只支持 http/https，当前为 %q", key, raw)
	}
	return nil
}

func parsePositive(key, raw string) (time.Duration, error) {
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("%s=%q 不是合法时长（示例 2s、10m）: %w", key, raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s=%q 必须为正数", key, raw)
	}
	return d, nil
}

func defaults() *Config {
	return &Config{
		Role:               RoleStandby,
		Listen:             ":8888",
		HeartbeatInterval:  2 * time.Second,
		HeartbeatTimeout:   10 * time.Second,
		MaxLagBytes:        10 << 20,
		PromoteTimeout:     30 * time.Second,
		RewindTimeout:      10 * time.Minute,
		CenterURL:          "http://localhost:8201",
		CenterHealthPath:   "/health",
		CenterActivatePath: "/internal/ha/activate",
		CenterStandbyPath:  "/internal/ha/standby",
		FencingTimeout:     10 * time.Second,
	}
}
