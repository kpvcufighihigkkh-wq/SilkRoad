package service

import (
	"context"
	"crypto/rand"
	"fmt"
	"math/big"
	"strings"

	"github.com/yourusername/igh-silkroad/internal/database/ent"
)

// 边端初始管理员的约束。
//
// 密码下限取 8 位而非 CreateUserRequest 上的 6 位：那只是 gin 的 binding 标签，
// 服务层并不校验，bootstrap 与 cmd/edge-user 必须自己把关。生成密码用 20 位，
// 是为了让首次启动在完全没有运维输入的情况下也不会退化成弱口令。
const (
	DefaultBootstrapAdminUsername = "edgeadmin"
	BootstrapPasswordLength       = 20
	MinBootstrapPasswordLength    = 8
	minBootstrapUsernameLength    = 3
	maxBootstrapUsernameLength    = 50
)

// 生成密码的字符集刻意去掉 0/O、1/l/I 等易混淆字符：
// 这个密码只出现在一次日志里，现场往往靠人眼抄写到工位机。
const passwordAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"

// BootstrapAdminConfig 控制首次启动的初始管理员创建。
//
// Disabled 对应 EDGE_BOOTSTRAP_DISABLE=1：账号由外部预置时跳过创建，
// 但调用方仍需要 UserCount 来决定是否打印「空库无账号」的高危告警。
type BootstrapAdminConfig struct {
	Username string
	Password string
	Disabled bool
}

// BootstrapAdminResult 描述本次初始化的结果。
//
// GeneratedPassword 只用于调用方打印一次；它绝不入库、不写文件。
type BootstrapAdminResult struct {
	Created           bool
	Skipped           bool
	UserCount         int
	Username          string
	GeneratedPassword string
}

// CountUsers 返回本地用户数，供启动流程判断是否为空库。
func CountUsers(ctx context.Context, client *ent.Client) (int, error) {
	return client.User.Query().Count(ctx)
}

// EnsureBootstrapAdmin 在空库上创建边端初始管理员。
//
// 幂等的关键在「先数用户」：只要库里已有任意账号就直接返回，绝不覆盖。
// 边端离线时无法从中心补账号，一旦首次启动把既有账号覆盖掉，现场就只能
// 进入容器/主机改库。二次启动、或多台实例共用一个库时，这个判断同样成立。
//
// 密码来源只有两处：EDGE_ADMIN_PASSWORD，或本函数用 crypto/rand 生成。
// 仓库里不存在任何写死的边端默认密码 —— 写死在多处就迟早有一处被漏改。
func EnsureBootstrapAdmin(ctx context.Context, client *ent.Client, cfg BootstrapAdminConfig) (*BootstrapAdminResult, error) {
	count, err := client.User.Query().Count(ctx)
	if err != nil {
		return nil, fmt.Errorf("统计本地用户失败: %w", err)
	}

	res := &BootstrapAdminResult{UserCount: count}

	if cfg.Disabled {
		res.Skipped = true
		return res, nil
	}
	if count > 0 {
		return res, nil
	}

	username := strings.TrimSpace(cfg.Username)
	if username == "" {
		username = DefaultBootstrapAdminUsername
	}
	if err := validateBootstrapUsername(username); err != nil {
		return nil, err
	}

	password := cfg.Password
	generated := false
	switch {
	case password == "":
		password, err = GeneratePassword(BootstrapPasswordLength)
		if err != nil {
			return nil, fmt.Errorf("生成初始管理员密码失败: %w", err)
		}
		generated = true
	case len(password) < MinBootstrapPasswordLength:
		return nil, fmt.Errorf("EDGE_ADMIN_PASSWORD 至少需要 %d 位", MinBootstrapPasswordLength)
	}

	// 复用 UserService 而不是直接 client.User.Create：哈希算法、角色枚举、
	// 用户名唯一性全部收敛在同一条代码路径上，两端不会再分叉。
	if _, err := NewUserService(client).CreateUser(ctx, "admin", &CreateUserRequest{
		Username: username,
		Password: password,
		RealName: "边端管理员",
		Role:     "admin",
	}); err != nil {
		return nil, fmt.Errorf("创建初始管理员失败: %w", err)
	}

	res.Created = true
	res.Username = username
	if generated {
		res.GeneratedPassword = password
	}
	return res, nil
}

// GeneratePassword 生成指定长度的随机密码。
//
// 导出供 cmd/edge-user 复用：重置密码与首次初始化必须使用同一套字符集，
// 否则运维在两条路径上会得到不同风格的密码，且很容易在其中一处重新
// 引入硬编码。
func GeneratePassword(length int) (string, error) {
	if length <= 0 {
		return "", fmt.Errorf("密码长度必须为正数")
	}

	limit := big.NewInt(int64(len(passwordAlphabet)))
	var b strings.Builder
	b.Grow(length)

	for i := 0; i < length; i++ {
		n, err := rand.Int(rand.Reader, limit)
		if err != nil {
			return "", err
		}
		b.WriteByte(passwordAlphabet[n.Int64()])
	}

	return b.String(), nil
}

// validateBootstrapUsername 校验初始管理员用户名。
//
// 这里拒绝空白字符：用户名会出现在登录日志与运维口头传达中，带空格的名字
// 在 shell 参数、curl 示例里都极易被截断或转义错误。
func validateBootstrapUsername(username string) error {
	if len(username) < minBootstrapUsernameLength || len(username) > maxBootstrapUsernameLength {
		return fmt.Errorf("EDGE_ADMIN_USERNAME 长度必须在 %d-%d 之间",
			minBootstrapUsernameLength, maxBootstrapUsernameLength)
	}
	if strings.ContainsAny(username, " \t\r\n") {
		return fmt.Errorf("EDGE_ADMIN_USERNAME 不得包含空白字符")
	}
	return nil
}
