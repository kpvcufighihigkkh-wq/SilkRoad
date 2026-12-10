package auth

import (
	"context"
	"errors"
	"testing"
)

// 按注册顺序尝试：前一个返回凭证错误时继续，成功后记录实际提供者。
func TestRegistryTriesProvidersInOrder(t *testing.T) {
	var calls []string
	local := ProviderFunc{ProviderName: "local", Fn: func(context.Context, string, string) (*Identity, error) {
		calls = append(calls, "local")
		return nil, ErrInvalidCredentials
	}}
	ldap := ProviderFunc{ProviderName: "ldap", Fn: func(_ context.Context, username, _ string) (*Identity, error) {
		calls = append(calls, "ldap")
		return &Identity{Username: username, Role: "operator"}, nil
	}}

	id, err := NewRegistry(local, ldap).Authenticate(context.Background(), "alice", "pw")
	if err != nil {
		t.Fatalf("认证失败: %v", err)
	}
	if id.Provider != "ldap" || id.Username != "alice" {
		t.Fatalf("身份异常: %+v", id)
	}
	if len(calls) != 2 || calls[0] != "local" || calls[1] != "ldap" {
		t.Fatalf("调用顺序 = %v, want [local ldap]", calls)
	}
}

// 目录服务故障必须中止链路，不能回落到后续提供者 —— 那是认证降级。
func TestRegistryStopsOnHardError(t *testing.T) {
	down := ProviderFunc{ProviderName: "ldap", Fn: func(context.Context, string, string) (*Identity, error) {
		return nil, errors.New("directory unavailable")
	}}
	called := false
	fallback := ProviderFunc{ProviderName: "local", Fn: func(context.Context, string, string) (*Identity, error) {
		called = true
		return &Identity{Username: "alice"}, nil
	}}

	_, err := NewRegistry(down, fallback).Authenticate(context.Background(), "alice", "pw")
	if err == nil {
		t.Fatal("目录故障时必须返回错误")
	}
	if called {
		t.Fatal("目录故障后不得回落到后续提供者")
	}
}

// 空注册表对任何登录都返回凭证错误，且不 panic。
func TestRegistryEmpty(t *testing.T) {
	_, err := NewRegistry().Authenticate(context.Background(), "alice", "pw")
	if !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("err = %v, want ErrInvalidCredentials", err)
	}
}

// Provider 返回成功却没有身份属于实现错误，必须显式失败。
func TestRegistryRejectsNilIdentity(t *testing.T) {
	p := ProviderFunc{ProviderName: "broken", Fn: func(context.Context, string, string) (*Identity, error) {
		return nil, nil
	}}
	if _, err := NewRegistry(p).Authenticate(context.Background(), "u", "p"); err == nil {
		t.Fatal("成功但无身份必须报错")
	}
}

// 预留的 LDAP 实现必须明确报告「尚未实现」，且不被默认注册。
func TestLDAPProviderNotImplemented(t *testing.T) {
	p := &LDAPProvider{Config: LDAPConfig{URL: "ldaps://ad.example.local"}}
	if _, err := p.Authenticate(context.Background(), "u", "p"); !errors.Is(err, ErrProviderNotImplemented) {
		t.Fatalf("err = %v, want ErrProviderNotImplemented", err)
	}
	if names := NewRegistry().Names(); len(names) != 0 {
		t.Fatalf("空注册表不应有提供者: %v", names)
	}
}

func TestRegistryNames(t *testing.T) {
	reg := NewRegistry(
		ProviderFunc{ProviderName: "local", Fn: nil},
		ProviderFunc{ProviderName: "ldap", Fn: nil},
	)
	if got := reg.Names(); len(got) != 2 || got[0] != "local" || got[1] != "ldap" {
		t.Fatalf("Names() = %v", got)
	}
}
