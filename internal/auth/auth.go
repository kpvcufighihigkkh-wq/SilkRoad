// Package auth 定义统一认证提供者接口（NFR-016，LDAP/AD 预留位）。
//
// 需求原文是「中心端预留接口，当前不实现」：本包把接口与失败语义固定下来，
// 登录流程只依赖 Registry；后续接入 LDAP/AD 时新增一个 Provider 实现并注册
// 即可，不改 handler。当前只注册本地账号认证，行为与引入本包之前一致。
package auth

import (
	"context"
	"errors"
	"fmt"
)

// ErrInvalidCredentials 表示「不是这个用户 / 密码不对」。
//
// Registry 只在这一类错误上继续尝试下一个提供者；其它错误（目录不可达、
// 数据库故障）必须中止整条链 —— 目录服务宕机时回落到本地口令会让「停用
// 的域账号仍能用本地旧密码登录」，这是认证降级，不是可用性优化。
var ErrInvalidCredentials = errors.New("用户名或密码错误")

// ErrAccountDisabled 表示账号存在但已停用。与凭证错误分开，
// 是为了让审计能区分「撞库」与「前员工继续尝试登录」。
var ErrAccountDisabled = errors.New("账号已停用")

// ErrProviderNotImplemented 是预留实现返回的统一错误。
var ErrProviderNotImplemented = errors.New("认证提供者尚未实现")

// Identity 是认证成功后的身份。字段刻意与本地用户表解耦：
// 外部目录（LDAP/AD）没有本地 UUID，映射到本地角色需要单独的策略，
// 届时由接入方决定，而不是让 Provider 直接操作 ent。
type Identity struct {
	// UserID 是本地用户 ID；来自外部目录时为空。
	UserID string
	// Username 是登录名。
	Username string
	// DisplayName 是展示名（本地 real_name / 目录 displayName）。
	DisplayName string
	// Role 是映射到本系统的角色（admin / operator / viewer）。
	Role string
	// Provider 是实际通过认证的提供者名，供审计使用。
	Provider string
}

// Provider 认证提供者。本地账号与 LDAP/AD 共用这一接口。
type Provider interface {
	// Name 返回提供者名（审计与日志用），必须稳定。
	Name() string
	// Authenticate 校验凭证。只有 ErrInvalidCredentials 会让 Registry
	// 继续尝试下一个提供者；其余错误一律向上返回。
	Authenticate(ctx context.Context, username, password string) (*Identity, error)
}

// ProviderFunc 把函数适配成 Provider，减少接入时的小类型样板。
type ProviderFunc struct {
	ProviderName string
	Fn           func(ctx context.Context, username, password string) (*Identity, error)
}

func (p ProviderFunc) Name() string { return p.ProviderName }

func (p ProviderFunc) Authenticate(ctx context.Context, username, password string) (*Identity, error) {
	return p.Fn(ctx, username, password)
}

// Registry 按注册顺序尝试提供者。
type Registry struct {
	providers []Provider
}

// NewRegistry 创建注册表。空注册表对任何登录都返回 ErrInvalidCredentials。
func NewRegistry(providers ...Provider) *Registry {
	return &Registry{providers: providers}
}

// Register 追加一个提供者（启动期调用，非并发安全）。
func (r *Registry) Register(p Provider) {
	if p != nil {
		r.providers = append(r.providers, p)
	}
}

// Names 返回已注册的提供者名，供启动日志说明「当前认证链」。
func (r *Registry) Names() []string {
	names := make([]string, 0, len(r.providers))
	for _, p := range r.providers {
		names = append(names, p.Name())
	}
	return names
}

// Authenticate 依次尝试提供者。
func (r *Registry) Authenticate(ctx context.Context, username, password string) (*Identity, error) {
	for _, p := range r.providers {
		identity, err := p.Authenticate(ctx, username, password)
		switch {
		case err == nil && identity == nil:
			// 实现错误：成功却没人。按内部故障处理，避免 nil 身份流入调用方。
			return nil, fmt.Errorf("认证提供者 %s 返回空身份", p.Name())
		case err == nil:
			identity.Provider = p.Name()
			return identity, nil
		case errors.Is(err, ErrInvalidCredentials):
			continue
		default:
			return nil, err
		}
	}
	return nil, ErrInvalidCredentials
}

// LDAPConfig 是 LDAP/AD 接入所需的连接参数（NFR-016 预留）。
//
// 只定义形状、不发起连接：真实实现需要引入目录客户端并处理组到角色的
// 映射策略，这些依赖现场目录结构，需求明确为「当前不实现」。
type LDAPConfig struct {
	URL          string
	BaseDN       string
	BindDN       string
	BindPassword string
	UserFilter   string
}

// LDAPProvider 是预留实现。任何登录尝试都返回 ErrProviderNotImplemented，
// 不会被默认注册 —— 配置里填了 LDAP 地址也不会静默改变登录行为。
type LDAPProvider struct {
	Config LDAPConfig
}

func (p *LDAPProvider) Name() string { return "ldap" }

func (p *LDAPProvider) Authenticate(context.Context, string, string) (*Identity, error) {
	return nil, fmt.Errorf("%w: LDAP/AD（NFR-016 预留）", ErrProviderNotImplemented)
}
