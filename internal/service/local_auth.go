package service

import (
	"context"

	"github.com/yourusername/igh-silkroad/internal/auth"
)

// LocalProvider 把本地用户表接入 auth.Provider（NFR-016）。
//
// 放在 service 包而不是 auth 包：认证接口不应该反向依赖 ent 与口令哈希，
// 否则以后接入 LDAP 时会把「本地库」变成所有提供者的编译期依赖。
type LocalProvider struct {
	users *UserService
}

func NewLocalProvider(users *UserService) *LocalProvider {
	return &LocalProvider{users: users}
}

func (p *LocalProvider) Name() string { return "local" }

// Authenticate 复用 ValidateLogin，保留惰性哈希迁移与停用判断。
func (p *LocalProvider) Authenticate(ctx context.Context, username, password string) (*auth.Identity, error) {
	u, err := p.users.ValidateLogin(ctx, username, password)
	switch err {
	case nil:
	case ErrUserNotFound, ErrInvalidPassword:
		// 用户名不存在与密码错误对外合并：区分二者会扩大账号枚举面。
		return nil, auth.ErrInvalidCredentials
	case ErrUserInactive:
		return nil, auth.ErrAccountDisabled
	default:
		return nil, err
	}

	return &auth.Identity{
		UserID:      u.ID.String(),
		Username:    u.Username,
		DisplayName: u.FullName,
		Role:        string(u.Role),
	}, nil
}
