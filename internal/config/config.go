// Package config 负责 igh-silkroad 的配置加载（NFR-042 配置外部化）。
//
// 设计取舍：YAML 文件固化部署基线，环境变量覆盖单个值，内置默认值兜底。
// 优先级固定为「环境变量 > YAML 文件 > 内置默认值」——现场用文件描述整套
// 配置，运维临时改一个值不必改文件；不提供 CONFIG_FILE 时纯环境变量启动，
// 与引入本包之前的行为完全一致，现有部署无需迁移。
package config

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Role 区分中心端与边端：两者的端口、数据库类型、默认密钥都不同，
// 同一个 YAML schema 必须按角色套用各自的默认值。
type Role string

const (
	RoleCenter Role = "center"
	RoleEdge   Role = "edge"
)

// 与改动前各 main / server 包中的默认值保持一致。
//
// 这些常量集中在这里，是因为 main 还需要用「默认 JWT 密钥」判断生产环境
// 是否漏配——如果两处各写一份字面量，改动一处就会让判断失效。
const (
	// DefaultEdgeTokenTTL 与 api/middleware.DefaultEdgeTokenTTL 同值，
	// 由单元测试守住两者不漂移（config 不反向依赖 HTTP 层，避免分层倒置）。
	DefaultEdgeTokenTTL = 30 * 24 * time.Hour

	DefaultCenterJWTSecret = "igh-secret-key-change-in-production"
	DefaultEdgeJWTSecret   = "edge-secret-key-change-in-production"

	defaultEnv               = "development"
	defaultCenterPort        = 8201
	defaultEdgePort          = 8081
	defaultCenterDatabaseURL = "postgres://igh:igh_dev_password@localhost:5433/igh?sslmode=disable"
	defaultEdgeDatabasePath  = "./edge.db"
	defaultEdgeID            = "edge-001"
	defaultEdgeCenterURL     = "http://localhost:8201"
	defaultSyncInterval      = 5 * time.Minute
	defaultTrustedProxies    = "127.0.0.1/32,::1/128"
	defaultUIDir             = "web/dist"
)

// knownEnvKeys 是允许从环境变量覆盖的全部键，与 YAML 键一一对应
// （日志落盘键除外：EDGE_LOG_FILE / CENTER_LOG_FILE 只走环境变量，
// 因为服务模式下的日志目录是主机属性，不随业务配置发布）。
// 测试会断言清单与实现一致，防止漏接或私自扩张。
var knownEnvKeys = []string{
	"ENV",
	"PORT",
	"JWT_SECRET",
	"DATABASE_URL",
	"DATABASE_PATH",
	"AUTO_MIGRATE",
	"TRUSTED_PROXIES",
	"EDGE_TOKEN_TTL",
	"UI_DIR",
	"EDGE_ID",
	"CENTER_URL",
	"CENTER_TOKEN",
	"SYNC_INTERVAL",
	"EDGE_ADMIN_USERNAME",
	"EDGE_ADMIN_PASSWORD",
	"EDGE_BOOTSTRAP_DISABLE",
	"EDGE_LOGIN_ALLOWED_CIDRS",
	"EDGE_LOG_FILE",
	"CENTER_LOG_FILE",
	"EDGE_PLC_FILE",
	"EDGE_PRINTER_FILE",
	"EDGE_RETENTION_FILE",
	"ALARM_WEBHOOK",
	"EDGE_SORTING_FILE",
	"OTA_DIR",
	"OTA_HOOK",
	"OTA_PUBLIC_KEY",
	"OTA_ROLLBACK_HOOK",
	"TLS_CERT_FILE",
	"TLS_KEY_FILE",
	"DEPRECATED_ROUTES",
	"LDAP_URL",
	"LDAP_BASE_DN",
	"LDAP_BIND_DN",
	"LDAP_BIND_PASSWORD",
	"LDAP_USER_FILTER",
}

// Config 是加载并校验完成后的强类型配置。
type Config struct {
	Role Role

	// Source 描述值从哪来（文件/环境变量），供启动日志使用。
	// 只含路径与来源，绝不含任何密钥值。
	Source string

	Env            string
	Port           int
	JWTSecret      string
	DatabaseURL    string
	DatabasePath   string
	AutoMigrate    bool
	TrustedProxies string
	EdgeTokenTTL   time.Duration
	UIDir          string

	EdgeID               string
	CenterURL            string
	CenterToken          string
	SyncInterval         time.Duration
	EdgeAdminUsername    string
	EdgeAdminPassword    string
	EdgeBootstrapDisable bool

	// EdgePLCFile 是 PLC 点表与规则配置文件路径（EDGE-002）。
	//
	// 空 = 不采集 PLC。与主配置分开的原因：点表随现场机械布局变化，
	// 改它不应触碰数据库连接、口令这类启动关键项。
	EdgePLCFile string

	// EdgePrinterFile 是标签打印机配置文件路径（EDGE-040）。
	//
	// 空 = 本边端不打印。打印机 IP 与标签模板随工位变化，与主配置分开。
	EdgePrinterFile string

	// EdgeRetentionFile 是分类型保留期配置路径（EDGE-053/054）。
	//
	// 空 = 不自动清理。清理只删已同步的旧记录，未同步数据永不删除。
	EdgeRetentionFile string

	// EdgeSortingFile 是自动分拣分区配置路径（EDGE-022）。
	//
	// 空 = 不启用分拣决策。分区与执行机构协议分开：决策先落地，
	// 执行器接入后再消费同一套决策结果。
	EdgeSortingFile string

	// AlarmWebhook 是告警 Webhook 接收地址（ADR-16 / CTR-063）。
	//
	// 空 = 不投递。触发与解除都会 POST 一条 JSON；投递失败只记日志，
	// 不影响告警落库与解除。
	AlarmWebhook string

	// OTADir 是更新包的存储根目录（ADR-22 / CTR-090）。
	//
	// 中心端用于保存上传的版本包，边端用于暂存下载结果。空值使用
	// 「数据目录下的 ota」：版本包必须落在固定位置，重启后还要能查到。
	OTADir string

	// OTAHook 是边端校验通过后执行的安装命令（ADR-22）。
	//
	// 空 = 只下载并校验，把包放在暂存目录等人工处理。中心不负责替换
	// 现场程序文件：装包动作与安装路径因部署方式而异，必须由现场
	// 显式配置，不能由本程序猜。
	OTAHook string

	// OTAPublicKey 是边端校验更新包签名用的 Ed25519 公钥（base64，CTR-089）。
	//
	// 空 = 只校验 SHA256，不验证签名（兼容未启用签名的部署）；
	// 配置后，版本包没有签名或签名不符一律拒绝安装。
	OTAPublicKey string

	// OTARollbackHook 是安装失败后执行的本地回滚命令（EDGE-086）。
	//
	// 空 = 不自动回滚，只把失败原因上报中心等待人工处理。回滚命令由
	// 现场编写（例如恢复上一个版本的备份并重启服务），本程序不猜测
	// 安装布局；执行时通过 IGH_OTA_PREVIOUS_VERSION 告知更新前版本。
	OTARollbackHook string

	// EdgeLoginAllowedCIDRs 是边端登录来源 IP 白名单（EDGE-065）。
	//
	// 空列表 = 不限制，这是开发默认值；生产必须填写：边端工位账号一旦
	// 泄露，没有 IP 限制就意味着车间里任何一台能访问 8081 的机器都能登录。
	// 非法 CIDR 在 Validate 阶段被拒绝，配置写坏必须启动即失败。
	EdgeLoginAllowedCIDRs []string

	// LogFile 是日志落盘目录，空 = 仅 stdout（开发默认）。
	// 由角色各自的键填充：边端 EDGE_LOG_FILE、中心端 CENTER_LOG_FILE。
	// 只接受「目录」这一定义：文件名由服务按角色与当天日期生成
	// （edge-2026-12-02.log / center-2026-12-02.log），避免运维在配置里
	// 写死文件名、跨日被覆盖。目录不可用时由启动流程报错拒绝启动。
	LogFile string

	// TLSCertFile / TLSKeyFile 是 HTTPS 服务端证书与私钥（NFR-015）。
	//
	// 两者要么都配、要么都不配：只配一个几乎必然是漏填，启动即失败。
	// 配置后本进程以 HTTPS 提供服务；边端访问中心时使用 CENTER_URL 的
	// https:// 地址，证书须由系统信任（生产用企业 CA 或公网证书）。
	TLSCertFile string
	TLSKeyFile  string

	// DeprecatedRoutes 是已公告废弃的 API 路由（NFR-052）。
	//
	// 命中清单的请求会带上 Deprecation / Sunset / Link 响应头；清单为空
	// 时代码路径完全不变。解析失败在加载阶段即报错，不允许带病启动。
	DeprecatedRoutes []DeprecatedRoute

	// LDAP/AD 接入参数（NFR-016 预留）。
	//
	// 需求明确「预留接口，当前不实现」：这里只固定配置形状与校验，
	// 登录仍只走本地账号。填写这些键不会改变认证行为，启动日志会告警，
	// 避免现场误以为已经接入目录服务。
	LDAPURL          string
	LDAPBaseDN       string
	LDAPBindDN       string
	LDAPBindPassword string
	LDAPUserFilter   string
}

// fileConfig 是 YAML 的原始映射。标量用指针，是为了区分「未写」与「写了零值」：
// 显式 PORT: 0 必须报错，而不是被当成未配置而回退默认端口。
type fileConfig struct {
	Env                  string    `yaml:"ENV"`
	Port                 *int      `yaml:"PORT"`
	JWTSecret            string    `yaml:"JWT_SECRET"`
	DatabaseURL          string    `yaml:"DATABASE_URL"`
	DatabasePath         string    `yaml:"DATABASE_PATH"`
	AutoMigrate          *bool     `yaml:"AUTO_MIGRATE"`
	TrustedProxies       string    `yaml:"TRUSTED_PROXIES"`
	EdgeTokenTTL         *string   `yaml:"EDGE_TOKEN_TTL"`
	UIDir                string    `yaml:"UI_DIR"`
	EdgeID               string    `yaml:"EDGE_ID"`
	CenterURL            string    `yaml:"CENTER_URL"`
	CenterToken          string    `yaml:"CENTER_TOKEN"`
	SyncInterval         *string   `yaml:"SYNC_INTERVAL"`
	EdgeAdminUsername    string    `yaml:"EDGE_ADMIN_USERNAME"`
	EdgeAdminPassword    string    `yaml:"EDGE_ADMIN_PASSWORD"`
	EdgeBootstrapDisable *bool     `yaml:"EDGE_BOOTSTRAP_DISABLE"`
	EdgePLCFile          string    `yaml:"EDGE_PLC_FILE"`
	EdgePrinterFile      string    `yaml:"EDGE_PRINTER_FILE"`
	EdgeRetentionFile    string    `yaml:"EDGE_RETENTION_FILE"`
	AlarmWebhook         string    `yaml:"ALARM_WEBHOOK"`
	EdgeSortingFile      string    `yaml:"EDGE_SORTING_FILE"`
	OTADir               string    `yaml:"OTA_DIR"`
	OTAHook              string    `yaml:"OTA_HOOK"`
	OTAPublicKey         string    `yaml:"OTA_PUBLIC_KEY"`
	OTARollbackHook      string    `yaml:"OTA_ROLLBACK_HOOK"`
	TLSCertFile          string    `yaml:"TLS_CERT_FILE"`
	TLSKeyFile           string    `yaml:"TLS_KEY_FILE"`
	DeprecatedRoutes     routeList `yaml:"DEPRECATED_ROUTES"`
	LDAPURL              string    `yaml:"LDAP_URL"`
	LDAPBaseDN           string    `yaml:"LDAP_BASE_DN"`
	LDAPBindDN           string    `yaml:"LDAP_BIND_DN"`
	LDAPBindPassword     string    `yaml:"LDAP_BIND_PASSWORD"`
	LDAPUserFilter       string    `yaml:"LDAP_USER_FILTER"`

	// 列表项允许写成 YAML 序列，也允许写成逗号分隔字符串 —— 与
	// TRUSTED_PROXIES 的现场写法保持一致，两种都有人用。
	EdgeLoginAllowedCIDRs cidrList `yaml:"EDGE_LOGIN_ALLOWED_CIDRS"`
}

// cidrList 让同一个键同时接受 YAML 序列与逗号分隔标量。
//
// 只支持一种写法会让现场另一批人把配置写成对方的形式，而严格解码会
// 直接报类型错误——那至少是显式失败；若未来有人改成宽松解析，拼错的
// 项就会被静默忽略。这里统一在解码期归一为切片，校验期再逐项验 CIDR。
type cidrList []string

func (l *cidrList) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		var s string
		if err := value.Decode(&s); err != nil {
			return err
		}
		*l = splitCIDRList(s)
	case yaml.SequenceNode:
		var items []string
		if err := value.Decode(&items); err != nil {
			return err
		}
		*l = normalizeCIDRList(items)
	default:
		return errors.New("EDGE_LOGIN_ALLOWED_CIDRS 必须是逗号分隔字符串或字符串序列")
	}
	return nil
}

// splitCIDRList 按逗号拆分并清理空项。
func splitCIDRList(raw string) []string {
	return normalizeCIDRList(strings.Split(raw, ","))
}

// normalizeCIDRList 去空白、丢弃空项；返回 nil 表示「未配置/空列表」。
func normalizeCIDRList(items []string) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ResolvePath 返回实际使用的配置文件路径：-config 优先，其次 CONFIG_FILE。
// 两者都没有时返回空串（纯环境变量启动）。热更新监视器需要同一个路径。
func ResolvePath(flagValue string) string {
	if p := strings.TrimSpace(flagValue); p != "" {
		return p
	}
	return strings.TrimSpace(os.Getenv("CONFIG_FILE"))
}

// LoadFromFlag 解析配置路径：-config 参数优先，其次 CONFIG_FILE 环境变量。
// 两者都没有时返回纯环境变量配置（现有部署的启动方式）。
func LoadFromFlag(flagValue string, role Role) (*Config, error) {
	return Load(ResolvePath(flagValue), role)
}

// Load 按「默认值 → YAML → 环境变量」的顺序合成配置并校验。
//
// 文件不存在时不报错、回退纯环境变量：CONFIG_FILE 可能指向一个尚未投放的
// 路径（例如滚动发布期间先上新二进制、后放配置）。这种回退会在 Source 中
// 明确标注，启动日志能看出「文件被忽略了」，不会静默漂移。
// 其余读取/解析错误一律返回 —— 配置写坏必须启动即失败。
func Load(path string, role Role) (*Config, error) {
	source := "环境变量"
	if path != "" {
		data, err := os.ReadFile(path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			source = fmt.Sprintf("环境变量（配置文件 %s 不存在，已忽略）", path)
		case err != nil:
			return nil, fmt.Errorf("读取配置文件 %s 失败: %w", path, err)
		default:
			return loadFromBytes(path, data, role)
		}
	}

	cfg := defaultsFor(role)
	if _, err := cfg.applyEnv(); err != nil {
		return nil, err
	}
	cfg.Source = source

	// 解密 ENC[...] 敏感值（NFR-072）。必须在 Validate 之前：
	// 加密的 DATABASE_URL / JWT_SECRET 解密后才是可校验的真实值。
	if err := cfg.resolveSecrets(); err != nil {
		return nil, err
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// loadFromBytes 从已读入的文件内容合成配置，供 Load 与热更新 Watcher 共用。
//
// 环境变量仍然最后覆盖：热更新时进程环境不会变，重复套用是幂等的；
// 这样「文件改了但同名环境变量存在」时，运维看到的热更新结果与重启一致。
func loadFromBytes(path string, data []byte, role Role) (*Config, error) {
	cfg := defaultsFor(role)

	fc, err := decodeFile(path, data)
	if err != nil {
		return nil, err
	}
	if err := cfg.applyFile(fc); err != nil {
		return nil, fmt.Errorf("配置文件 %s: %w", path, err)
	}

	source := "文件 " + path
	if applied, err := cfg.applyEnv(); err != nil {
		return nil, err
	} else if applied {
		source += "（环境变量覆盖）"
	}
	cfg.Source = source

	if err := cfg.resolveSecrets(); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// decodeFile 严格解码 YAML：未知键直接报错。
// 拼错的键被静默忽略，现场会误以为配置已生效，排查成本远高于启动失败。
func decodeFile(path string, data []byte) (*fileConfig, error) {
	var fc fileConfig
	if len(bytes.TrimSpace(data)) == 0 {
		return &fc, nil
	}

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&fc); err != nil {
		if errors.Is(err, io.EOF) {
			return &fc, nil
		}
		return nil, fmt.Errorf("解析配置文件 %s 失败: %w", path, err)
	}
	return &fc, nil
}

func (c *Config) applyFile(f *fileConfig) error {
	if f.Env != "" {
		c.Env = f.Env
	}
	if f.Port != nil {
		c.Port = *f.Port
	}
	if f.JWTSecret != "" {
		c.JWTSecret = f.JWTSecret
	}
	if f.DatabaseURL != "" {
		c.DatabaseURL = f.DatabaseURL
	}
	if f.DatabasePath != "" {
		c.DatabasePath = f.DatabasePath
	}
	if f.AutoMigrate != nil {
		c.AutoMigrate = *f.AutoMigrate
	}
	if f.TrustedProxies != "" {
		c.TrustedProxies = f.TrustedProxies
	}
	if f.EdgeTokenTTL != nil && *f.EdgeTokenTTL != "" {
		ttl, err := parsePositiveDuration("EDGE_TOKEN_TTL", *f.EdgeTokenTTL)
		if err != nil {
			return err
		}
		c.EdgeTokenTTL = ttl
	}
	if f.UIDir != "" {
		c.UIDir = f.UIDir
	}
	if f.EdgeID != "" {
		c.EdgeID = f.EdgeID
	}
	if f.CenterURL != "" {
		c.CenterURL = f.CenterURL
	}
	if f.CenterToken != "" {
		c.CenterToken = f.CenterToken
	}
	if f.SyncInterval != nil && *f.SyncInterval != "" {
		interval, err := parsePositiveDuration("SYNC_INTERVAL", *f.SyncInterval)
		if err != nil {
			return err
		}
		c.SyncInterval = interval
	}
	if f.EdgeAdminUsername != "" {
		c.EdgeAdminUsername = f.EdgeAdminUsername
	}
	if f.EdgeAdminPassword != "" {
		c.EdgeAdminPassword = f.EdgeAdminPassword
	}
	if f.EdgeBootstrapDisable != nil {
		c.EdgeBootstrapDisable = *f.EdgeBootstrapDisable
	}
	if f.EdgePLCFile != "" {
		c.EdgePLCFile = f.EdgePLCFile
	}
	if f.EdgePrinterFile != "" {
		c.EdgePrinterFile = f.EdgePrinterFile
	}
	if f.EdgeRetentionFile != "" {
		c.EdgeRetentionFile = f.EdgeRetentionFile
	}
	if f.AlarmWebhook != "" {
		c.AlarmWebhook = f.AlarmWebhook
	}
	if f.EdgeSortingFile != "" {
		c.EdgeSortingFile = f.EdgeSortingFile
	}
	if f.OTADir != "" {
		c.OTADir = f.OTADir
	}
	if f.OTAHook != "" {
		c.OTAHook = f.OTAHook
	}
	if f.OTAPublicKey != "" {
		c.OTAPublicKey = f.OTAPublicKey
	}
	if f.OTARollbackHook != "" {
		c.OTARollbackHook = f.OTARollbackHook
	}
	if f.TLSCertFile != "" {
		c.TLSCertFile = f.TLSCertFile
	}
	if f.TLSKeyFile != "" {
		c.TLSKeyFile = f.TLSKeyFile
	}
	if f.EdgeLoginAllowedCIDRs != nil {
		c.EdgeLoginAllowedCIDRs = []string(f.EdgeLoginAllowedCIDRs)
	}
	if len(f.DeprecatedRoutes) > 0 {
		routes, err := ParseDeprecatedRoutes([]string(f.DeprecatedRoutes))
		if err != nil {
			return err
		}
		c.DeprecatedRoutes = routes
	}
	if f.LDAPURL != "" {
		c.LDAPURL = f.LDAPURL
	}
	if f.LDAPBaseDN != "" {
		c.LDAPBaseDN = f.LDAPBaseDN
	}
	if f.LDAPBindDN != "" {
		c.LDAPBindDN = f.LDAPBindDN
	}
	if f.LDAPBindPassword != "" {
		c.LDAPBindPassword = f.LDAPBindPassword
	}
	if f.LDAPUserFilter != "" {
		c.LDAPUserFilter = f.LDAPUserFilter
	}
	return nil
}

// applyEnv 用环境变量覆盖当前值。空字符串视同未设置，
// 与改动前 getEnv/os.Getenv 的语义保持一致。
func (c *Config) applyEnv() (bool, error) {
	applied := false
	setStr := func(key string, dst *string) {
		if v := os.Getenv(key); v != "" {
			*dst = v
			applied = true
		}
	}

	setStr("ENV", &c.Env)
	setStr("JWT_SECRET", &c.JWTSecret)
	setStr("DATABASE_URL", &c.DatabaseURL)
	setStr("DATABASE_PATH", &c.DatabasePath)
	setStr("TRUSTED_PROXIES", &c.TrustedProxies)
	setStr("UI_DIR", &c.UIDir)
	setStr("EDGE_ID", &c.EdgeID)
	setStr("CENTER_URL", &c.CenterURL)
	setStr("CENTER_TOKEN", &c.CenterToken)
	setStr("EDGE_ADMIN_USERNAME", &c.EdgeAdminUsername)
	setStr("EDGE_ADMIN_PASSWORD", &c.EdgeAdminPassword)
	setStr("EDGE_PLC_FILE", &c.EdgePLCFile)
	setStr("EDGE_PRINTER_FILE", &c.EdgePrinterFile)
	setStr("EDGE_RETENTION_FILE", &c.EdgeRetentionFile)
	setStr("ALARM_WEBHOOK", &c.AlarmWebhook)
	setStr("EDGE_SORTING_FILE", &c.EdgeSortingFile)
	setStr("OTA_DIR", &c.OTADir)
	setStr("OTA_HOOK", &c.OTAHook)
	setStr("OTA_PUBLIC_KEY", &c.OTAPublicKey)
	setStr("OTA_ROLLBACK_HOOK", &c.OTARollbackHook)
	setStr("TLS_CERT_FILE", &c.TLSCertFile)
	setStr("TLS_KEY_FILE", &c.TLSKeyFile)
	setStr("LDAP_URL", &c.LDAPURL)
	setStr("LDAP_BASE_DN", &c.LDAPBaseDN)
	setStr("LDAP_BIND_DN", &c.LDAPBindDN)
	setStr("LDAP_BIND_PASSWORD", &c.LDAPBindPassword)
	setStr("LDAP_USER_FILTER", &c.LDAPUserFilter)

	// 逗号分隔字符串覆盖 YAML：环境变量优先的约定与其它键一致。
	if v := os.Getenv("EDGE_LOGIN_ALLOWED_CIDRS"); v != "" {
		c.EdgeLoginAllowedCIDRs = splitCIDRList(v)
		applied = true
	}
	if v := os.Getenv("DEPRECATED_ROUTES"); v != "" {
		routes, err := ParseDeprecatedRoutes([]string{v})
		if err != nil {
			return applied, err
		}
		c.DeprecatedRoutes = routes
		applied = true
	}

	// 日志落盘目录按角色取值：中心端不读 EDGE_LOG_FILE，边端也不读
	// CENTER_LOG_FILE，避免同一台机器上两套服务互相串用日志目录。
	switch c.Role {
	case RoleEdge:
		setStr("EDGE_LOG_FILE", &c.LogFile)
	case RoleCenter:
		setStr("CENTER_LOG_FILE", &c.LogFile)
	}

	if v := os.Getenv("PORT"); v != "" {
		port, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return applied, fmt.Errorf("环境变量 PORT=%q 不是合法整数: %w", v, err)
		}
		c.Port = port
		applied = true
	}
	if v := os.Getenv("AUTO_MIGRATE"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return applied, fmt.Errorf("环境变量 AUTO_MIGRATE=%q 不是合法布尔值（true/false/1/0）: %w", v, err)
		}
		c.AutoMigrate = b
		applied = true
	}
	if v := os.Getenv("EDGE_BOOTSTRAP_DISABLE"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return applied, fmt.Errorf("环境变量 EDGE_BOOTSTRAP_DISABLE=%q 不是合法布尔值（true/false/1/0）: %w", v, err)
		}
		c.EdgeBootstrapDisable = b
		applied = true
	}
	if v := os.Getenv("EDGE_TOKEN_TTL"); v != "" {
		ttl, err := parsePositiveDuration("EDGE_TOKEN_TTL", v)
		if err != nil {
			return applied, err
		}
		c.EdgeTokenTTL = ttl
		applied = true
	}
	if v := os.Getenv("SYNC_INTERVAL"); v != "" {
		interval, err := parsePositiveDuration("SYNC_INTERVAL", v)
		if err != nil {
			return applied, err
		}
		c.SyncInterval = interval
		applied = true
	}

	return applied, nil
}

// parsePositiveDuration 解析 Go 时长字符串并要求为正。
//
// 非正值必须在这里拦下：SYNC_INTERVAL 传给 time.NewTicker 会直接 panic，
// EDGE_TOKEN_TTL 为负则签发出的设备凭证立即过期（401 不计重试，同步静默停止）。
func parsePositiveDuration(key, raw string) (time.Duration, error) {
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("%s=%q 不是合法时长（示例 5m、720h）: %w", key, raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s=%q 必须为正数", key, raw)
	}
	return d, nil
}

// Validate 校验配置的可用性。按角色只校验该端真正使用的存储字段：
// 中心端用 PostgreSQL（DATABASE_URL），边端用 SQLite（DATABASE_PATH）——
// 两边都强制要求会让现有纯环境变量部署直接起不来。
func (c *Config) Validate() error {
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("PORT 必须在 1-65535 之间，当前为 %d", c.Port)
	}
	if strings.TrimSpace(c.JWTSecret) == "" {
		return errors.New("JWT_SECRET 不能为空")
	}
	// 直接构造的负值无论哪个角色都拒绝（Validate 也要能独立被调用）。
	if c.EdgeTokenTTL < 0 {
		return fmt.Errorf("EDGE_TOKEN_TTL 必须为正数，当前为 %s", c.EdgeTokenTTL)
	}
	if c.SyncInterval < 0 {
		return fmt.Errorf("SYNC_INTERVAL 必须为正数，当前为 %s", c.SyncInterval)
	}

	switch c.Role {
	case RoleCenter:
		if strings.TrimSpace(c.DatabaseURL) == "" {
			return errors.New("DATABASE_URL 不能为空（中心端使用 PostgreSQL）")
		}
		if c.EdgeTokenTTL <= 0 {
			return fmt.Errorf("EDGE_TOKEN_TTL 必须为正数，当前为 %s", c.EdgeTokenTTL)
		}
	case RoleEdge:
		if strings.TrimSpace(c.DatabasePath) == "" {
			return errors.New("DATABASE_PATH 不能为空（边端使用 SQLite）")
		}
		if c.SyncInterval <= 0 {
			return fmt.Errorf("SYNC_INTERVAL 必须为正数，当前为 %s", c.SyncInterval)
		}
	default:
		return fmt.Errorf("未知的配置角色 %q", c.Role)
	}

	if err := validateTrustedProxies(c.TrustedProxies); err != nil {
		return err
	}
	// HTTPS 证书必须成对且可加载（NFR-015）：启动时就把配错的文件挑出来，
	// 而不是等第一次握手失败。
	if err := c.validateTLS(); err != nil {
		return err
	}
	// LDAP/AD 预留（NFR-016）：只校验配置形状，不发起连接、不改变认证行为。
	if err := c.validateLDAP(); err != nil {
		return err
	}
	// 边端登录白名单与其它配置一样：写坏必须启动即失败，不能带病运行。
	_, err := c.LoginAllowedPrefixes()
	return err
}

// validateTLS 校验证书/私钥成对且能组成有效密钥对。
func (c *Config) validateTLS() error {
	cert := strings.TrimSpace(c.TLSCertFile)
	key := strings.TrimSpace(c.TLSKeyFile)
	if cert == "" && key == "" {
		return nil
	}
	if cert == "" || key == "" {
		return errors.New("TLS_CERT_FILE 与 TLS_KEY_FILE 必须同时配置")
	}
	if _, err := tls.LoadX509KeyPair(cert, key); err != nil {
		return fmt.Errorf("HTTPS 证书加载失败（TLS_CERT_FILE/TLS_KEY_FILE）: %w", err)
	}
	return nil
}

// validateLDAP 校验 LDAP/AD 预留配置的成对性（NFR-016）。
//
// 全部留空是默认状态。填了任一键却没有 URL / BASE_DN，说明配置只写了一半，
// 启动即失败；这样接入真实实现后不会带着残缺参数连目录。
func (c *Config) validateLDAP() error {
	if c.LDAPURL == "" && c.LDAPBaseDN == "" && c.LDAPBindDN == "" &&
		c.LDAPBindPassword == "" && c.LDAPUserFilter == "" {
		return nil
	}
	if strings.TrimSpace(c.LDAPURL) == "" {
		return errors.New("LDAP_URL 不能为空（已填写其它 LDAP 配置项）")
	}
	if !strings.HasPrefix(c.LDAPURL, "ldap://") && !strings.HasPrefix(c.LDAPURL, "ldaps://") {
		return fmt.Errorf("LDAP_URL=%q 必须使用 ldap:// 或 ldaps://", c.LDAPURL)
	}
	if strings.TrimSpace(c.LDAPBaseDN) == "" {
		return errors.New("LDAP_BASE_DN 不能为空（已填写其它 LDAP 配置项）")
	}
	return nil
}

// LoginAllowedPrefixes 解析边端登录 IP 白名单。
//
// 返回空切片表示不限制（开发默认）。校验与运行时共用同一份解析逻辑：
// 启动时 Validate 调用它拒绝非法 CIDR，handler 拿到的就已经是可信值，
// 运行期不会因为格式问题走到「解析失败于是放行」的坏分支。
func (c *Config) LoginAllowedPrefixes() ([]netip.Prefix, error) {
	if len(c.EdgeLoginAllowedCIDRs) == 0 {
		return nil, nil
	}

	prefixes := make([]netip.Prefix, 0, len(c.EdgeLoginAllowedCIDRs))
	for _, raw := range c.EdgeLoginAllowedCIDRs {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		p, err := netip.ParsePrefix(raw)
		if err != nil {
			return nil, fmt.Errorf("EDGE_LOGIN_ALLOWED_CIDRS 项 %q 不是合法 CIDR: %w", raw, err)
		}
		p = p.Masked()
		// 统一成 IPv4：handler 会把 RemoteAddr 的 IPv4-mapped IPv6
		// （::ffff:10.0.0.1）Unmap 成 10.0.0.1，前缀不跟着归一就永远不命中。
		if p.Addr().Is4In6() && p.Bits() >= 96 {
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		prefixes = append(prefixes, p)
	}
	return prefixes, nil
}

// validateTrustedProxies 逐项校验代理地址，允许 CIDR 或裸 IP。
// 未配置（空串）是合法的：applyTrustedProxies 会回退到「只信本机回环」。
func validateTrustedProxies(raw string) error {
	for _, part := range strings.Split(raw, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		if _, _, err := net.ParseCIDR(entry); err != nil {
			if net.ParseIP(entry) == nil {
				return fmt.Errorf("TRUSTED_PROXIES 项 %q 既不是 CIDR 也不是 IP", entry)
			}
		}
	}
	return nil
}

// defaultsFor 返回与改动前一致的默认值（不含任何密钥以外的新增必填项）。
func defaultsFor(role Role) Config {
	cfg := Config{
		Role: role,
		Env:  defaultEnv,
	}

	switch role {
	case RoleCenter:
		cfg.Port = defaultCenterPort
		cfg.JWTSecret = DefaultCenterJWTSecret
		cfg.DatabaseURL = defaultCenterDatabaseURL
		cfg.TrustedProxies = defaultTrustedProxies
		cfg.EdgeTokenTTL = DefaultEdgeTokenTTL
		cfg.UIDir = defaultUIDir
	case RoleEdge:
		cfg.Port = defaultEdgePort
		cfg.JWTSecret = DefaultEdgeJWTSecret
		cfg.DatabasePath = defaultEdgeDatabasePath
		cfg.EdgeID = defaultEdgeID
		cfg.CenterURL = defaultEdgeCenterURL
		cfg.SyncInterval = defaultSyncInterval
	}

	return cfg
}
