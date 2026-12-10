package config

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"reflect"
	"strings"
	"time"
)

// DefaultWatchInterval 是配置文件轮询间隔（NFR-073）。
//
// 轮询而不是 fsnotify：现场多为 Windows 主机 + 网络盘，文件事件在
// 网络盘上不可靠；30 秒轮询的代价可以忽略，行为在各平台一致。
const DefaultWatchInterval = 30 * time.Second

// Watcher 监视配置文件并热更新可在线生效的字段（NFR-073 / HA-012）。
//
// 只处理无需重建组件就能生效的字段；其余字段记录为「需重启」，
// 绝不在运行中的进程里静默丢弃新值。每次成功加载都会把变更键名
// 交给回调，用于审计与版本追踪（NFR-074）。
type Watcher struct {
	path     string
	role     Role
	current  *Config
	interval time.Duration
	lastHash [32]byte
	onReload func(prev, next *Config, applied, needRestart []string, hash string)
	// apply 尝试把变更中可热更新的字段应用到运行中的服务，
	// 返回实际生效的键名。nil 表示本服务没有任何可热更新字段。
	apply func(prev, next *Config) []string
}

// WatcherOption 配置 Watcher 的可选行为。
type WatcherOption func(*Watcher)

// WithHotApply 注入热更新应用函数；返回的键名视为已生效。
func WithHotApply(fn func(prev, next *Config) []string) WatcherOption {
	return func(w *Watcher) { w.apply = fn }
}

// NewWatcher 创建监视器。initial 是启动时已加载的配置。
//
// path 为空（纯环境变量启动）时 Start 立即返回：没有文件可监视，
// 行为与引入热更新之前完全一致。
func NewWatcher(path string, role Role, initial *Config, interval time.Duration, onReload func(prev, next *Config, applied, needRestart []string, hash string), opts ...WatcherOption) *Watcher {
	if interval <= 0 {
		interval = DefaultWatchInterval
	}
	w := &Watcher{
		path:     strings.TrimSpace(path),
		role:     role,
		current:  initial,
		interval: interval,
		onReload: onReload,
	}
	if w.path != "" {
		// 记录启动时的文件哈希：下一次轮询只有内容真的变了才重新加载。
		if data, err := os.ReadFile(w.path); err == nil {
			w.lastHash = sha256.Sum256(data)
		}
	}
	for _, opt := range opts {
		opt(w)
	}
	return w
}

// Start 启动后台轮询；ctx 取消时退出。
func (w *Watcher) Start(ctx context.Context) {
	if w == nil || w.path == "" || w.current == nil {
		return
	}

	go func() {
		ticker := time.NewTicker(w.interval)
		defer ticker.Stop()
		errorLogged := false

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				changed, err := w.Reload()
				switch {
				case err != nil && !errorLogged:
					// 新配置写坏：保留旧配置继续服务，只记录一次原因。
					// 启动期要求「写坏即失败」，运行期则不能因为一次编辑失手
					// 让正在提供服务的进程退出。
					log.Printf("⚠️  配置文件热更新失败，继续使用旧配置: %v", err)
					errorLogged = true
				case err == nil:
					errorLogged = false
					if changed {
						log.Println("✅ 配置文件已重新加载")
					}
				}
			}
		}
	}()
}

// Reload 立即检查一次（测试与 SIGHUP 使用）。
func (w *Watcher) Reload() (bool, error) {
	if w == nil || w.path == "" {
		return false, nil
	}

	data, err := os.ReadFile(w.path)
	if err != nil {
		return false, fmt.Errorf("读取配置文件失败: %w", err)
	}
	sum := sha256.Sum256(data)
	if sum == w.lastHash {
		return false, nil
	}
	// 无论加载成功与否都记下哈希：坏文件不该每个轮询周期都刷一遍日志；
	// 修好后内容变化，哈希不同，自然会被重新加载。
	w.lastHash = sum
	return w.applyData(data, sum)
}

// applyData 用新内容重新加载。只有校验通过才替换 current 并回调。
func (w *Watcher) applyData(data []byte, sum [32]byte) (bool, error) {
	next, err := loadFromBytes(w.path, data, w.role)
	if err != nil {
		return false, err
	}
	prev := w.current
	if prev == nil {
		w.current = next
		return true, nil
	}

	changed := Diff(prev, next)
	if len(changed) == 0 {
		// 只改了注释等不影响键值的部分：更新 current，不触发回调。
		w.current = next
		return true, nil
	}

	var applied []string
	if w.apply != nil {
		applied = w.apply(prev, next)
	}
	appliedSet := make(map[string]bool, len(applied))
	for _, k := range applied {
		appliedSet[k] = true
	}
	var needRestart []string
	for _, k := range changed {
		if !appliedSet[k] {
			needRestart = append(needRestart, k)
		}
	}

	w.current = next
	hash := hex.EncodeToString(sum[:])
	log.Printf("🔁 配置已重新加载: 生效 %v, 需重启 %v, 版本 %s", applied, needRestart, hash[:12])
	if w.onReload != nil {
		w.onReload(prev, next, applied, needRestart, hash)
	}
	return true, nil
}

// Diff 返回两个配置之间变化的 YAML 键名（不含任何值）。
func Diff(prev, next *Config) []string {
	if prev == nil || next == nil {
		return nil
	}
	var out []string
	add := func(changed bool, key string) {
		if changed {
			out = append(out, key)
		}
	}

	add(prev.Env != next.Env, "ENV")
	add(prev.Port != next.Port, "PORT")
	add(prev.JWTSecret != next.JWTSecret, "JWT_SECRET")
	add(prev.DatabaseURL != next.DatabaseURL, "DATABASE_URL")
	add(prev.DatabasePath != next.DatabasePath, "DATABASE_PATH")
	add(prev.AutoMigrate != next.AutoMigrate, "AUTO_MIGRATE")
	add(prev.TrustedProxies != next.TrustedProxies, "TRUSTED_PROXIES")
	add(prev.EdgeTokenTTL != next.EdgeTokenTTL, "EDGE_TOKEN_TTL")
	add(prev.UIDir != next.UIDir, "UI_DIR")
	add(prev.EdgeID != next.EdgeID, "EDGE_ID")
	add(prev.CenterURL != next.CenterURL, "CENTER_URL")
	add(prev.CenterToken != next.CenterToken, "CENTER_TOKEN")
	add(prev.SyncInterval != next.SyncInterval, "SYNC_INTERVAL")
	add(prev.EdgeAdminUsername != next.EdgeAdminUsername, "EDGE_ADMIN_USERNAME")
	add(prev.EdgeAdminPassword != next.EdgeAdminPassword, "EDGE_ADMIN_PASSWORD")
	add(prev.EdgeBootstrapDisable != next.EdgeBootstrapDisable, "EDGE_BOOTSTRAP_DISABLE")
	add(!reflect.DeepEqual(prev.EdgeLoginAllowedCIDRs, next.EdgeLoginAllowedCIDRs), "EDGE_LOGIN_ALLOWED_CIDRS")
	add(prev.EdgePLCFile != next.EdgePLCFile, "EDGE_PLC_FILE")
	add(prev.EdgePrinterFile != next.EdgePrinterFile, "EDGE_PRINTER_FILE")
	add(prev.EdgeRetentionFile != next.EdgeRetentionFile, "EDGE_RETENTION_FILE")
	add(prev.AlarmWebhook != next.AlarmWebhook, "ALARM_WEBHOOK")
	add(prev.EdgeSortingFile != next.EdgeSortingFile, "EDGE_SORTING_FILE")
	add(prev.OTADir != next.OTADir, "OTA_DIR")
	add(prev.OTAHook != next.OTAHook, "OTA_HOOK")
	add(prev.OTAPublicKey != next.OTAPublicKey, "OTA_PUBLIC_KEY")
	add(prev.OTARollbackHook != next.OTARollbackHook, "OTA_ROLLBACK_HOOK")
	add(prev.TLSCertFile != next.TLSCertFile, "TLS_CERT_FILE")
	add(prev.TLSKeyFile != next.TLSKeyFile, "TLS_KEY_FILE")
	add(!reflect.DeepEqual(prev.DeprecatedRoutes, next.DeprecatedRoutes), "DEPRECATED_ROUTES")
	add(prev.LDAPURL != next.LDAPURL, "LDAP_URL")
	add(prev.LDAPBaseDN != next.LDAPBaseDN, "LDAP_BASE_DN")
	add(prev.LDAPBindDN != next.LDAPBindDN, "LDAP_BIND_DN")
	add(prev.LDAPBindPassword != next.LDAPBindPassword, "LDAP_BIND_PASSWORD")
	add(prev.LDAPUserFilter != next.LDAPUserFilter, "LDAP_USER_FILTER")
	add(prev.LogFile != next.LogFile, "LOG_FILE")
	return out
}
