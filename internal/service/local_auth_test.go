package service_test

import (
	"context"
	"errors"
	"testing"

	"github.com/yourusername/igh-silkroad/internal/auth"
	"github.com/yourusername/igh-silkroad/internal/database/ent/user"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// 本地提供者沿用 ValidateLogin 的语义：成功、凭证错误、账号停用三类结果。
func TestLocalProviderAuthenticate(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewUserService(client)
	mustCreateUser(t, svc, "admin", "alice", "operator")

	provider := service.NewLocalProvider(svc)
	if provider.Name() != "local" {
		t.Errorf("Name() = %q", provider.Name())
	}

	id, err := provider.Authenticate(context.Background(), "alice", "secret123")
	if err != nil {
		t.Fatalf("正确密码应通过: %v", err)
	}
	if id.Username != "alice" || id.Role != "operator" || id.UserID == "" {
		t.Fatalf("身份异常: %+v", id)
	}

	if _, err := provider.Authenticate(context.Background(), "alice", "wrong"); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Errorf("错误密码 err = %v, want ErrInvalidCredentials", err)
	}
	if _, err := provider.Authenticate(context.Background(), "nobody", "secret123"); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Errorf("不存在用户 err = %v, want ErrInvalidCredentials", err)
	}

	// 停用账号必须与凭证错误区分，审计才能识别前员工尝试登录。
	if err := client.User.Update().Where(user.UsernameEQ("alice")).SetIsActive(false).Exec(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Authenticate(context.Background(), "alice", "secret123"); !errors.Is(err, auth.ErrAccountDisabled) {
		t.Errorf("停用账号 err = %v, want ErrAccountDisabled", err)
	}
}
