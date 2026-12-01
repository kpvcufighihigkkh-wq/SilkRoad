package service_test

import (
	"context"
	"strings"
	"testing"

	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/user"
	"github.com/yourusername/igh-silkroad/internal/service"
)

func mustCountUsers(t *testing.T, client *ent.Client) int {
	t.Helper()

	n, err := service.CountUsers(context.Background(), client)
	if err != nil {
		t.Fatalf("CountUsers failed: %v", err)
	}
	return n
}

// 空库 + 显式配置：创建恰好一个 admin，且密码可登录。
func TestEnsureBootstrapAdmin_CreatesConfiguredAdmin(t *testing.T) {
	client := newTestClient(t)
	ctx := context.Background()

	res, err := service.EnsureBootstrapAdmin(ctx, client, service.BootstrapAdminConfig{
		Username: "edgeadmin",
		Password: "strong-pass-1",
	})
	if err != nil {
		t.Fatalf("EnsureBootstrapAdmin failed: %v", err)
	}
	if !res.Created {
		t.Fatal("空库未创建初始管理员")
	}
	if res.GeneratedPassword != "" {
		t.Errorf("显式提供密码时不应返回生成密码，got %q", res.GeneratedPassword)
	}
	if got := mustCountUsers(t, client); got != 1 {
		t.Fatalf("用户数 = %d, want 1", got)
	}

	u, err := client.User.Query().Where(user.UsernameEQ("edgeadmin")).Only(ctx)
	if err != nil {
		t.Fatalf("reload bootstrap admin: %v", err)
	}
	if u.Role != user.RoleAdmin {
		t.Errorf("role = %q, want admin", u.Role)
	}
	if !u.IsActive {
		t.Error("初始管理员必须处于启用状态")
	}
	// 边端 bootstrap 与中心共用 UserService：落库必须是 bcrypt（NFR-011）。
	if !strings.HasPrefix(u.PasswordHash, "$2") {
		t.Errorf("初始管理员 password_hash = %q, want $2 前缀（bcrypt）", u.PasswordHash)
	}

	// 密码必须走与中心一致的校验路径
	if _, err := service.NewUserService(client).ValidateLogin(ctx, "edgeadmin", "strong-pass-1"); err != nil {
		t.Errorf("初始管理员无法登录: %v", err)
	}
}

// 幂等：二次启动不得新增，更不得覆盖既有账号的密码。
func TestEnsureBootstrapAdmin_IdempotentAndNeverOverwrites(t *testing.T) {
	client := newTestClient(t)
	ctx := context.Background()

	// 先放一个与 bootstrap 无关的账号（模拟非空库）
	mustCreateUser(t, service.NewUserService(client), "admin", "existing", "operator")

	res, err := service.EnsureBootstrapAdmin(ctx, client, service.BootstrapAdminConfig{
		Username: "edgeadmin",
		Password: "strong-pass-2",
	})
	if err != nil {
		t.Fatalf("EnsureBootstrapAdmin failed: %v", err)
	}
	if res.Created {
		t.Fatal("非空库不得再创建初始管理员")
	}
	if got := mustCountUsers(t, client); got != 1 {
		t.Fatalf("用户数 = %d, want 1（不得新增）", got)
	}

	// 既有账号的密码必须保持不变
	if _, err := service.NewUserService(client).ValidateLogin(ctx, "existing", "secret123"); err != nil {
		t.Errorf("既有账号密码被覆盖: %v", err)
	}

	// 连续调用仍不新增
	res, err = service.EnsureBootstrapAdmin(ctx, client, service.BootstrapAdminConfig{
		Username: "edgeadmin",
		Password: "strong-pass-2",
	})
	if err != nil {
		t.Fatalf("第二次 EnsureBootstrapAdmin failed: %v", err)
	}
	if res.Created {
		t.Fatal("第二次调用不得创建账号")
	}
}

// 未提供密码时生成长度 20 的随机强密码，且只通过返回值暴露一次。
func TestEnsureBootstrapAdmin_GeneratesRandomPassword(t *testing.T) {
	client := newTestClient(t)
	ctx := context.Background()

	res, err := service.EnsureBootstrapAdmin(ctx, client, service.BootstrapAdminConfig{})
	if err != nil {
		t.Fatalf("EnsureBootstrapAdmin failed: %v", err)
	}
	if !res.Created {
		t.Fatal("空库未创建初始管理员")
	}
	if res.Username != "edgeadmin" {
		t.Errorf("默认用户名 = %q, want edgeadmin", res.Username)
	}
	if len(res.GeneratedPassword) != 20 {
		t.Fatalf("生成密码长度 = %d, want 20", len(res.GeneratedPassword))
	}
	for _, banned := range []string{"admin123", "edge123", "password", "123456"} {
		if res.GeneratedPassword == banned {
			t.Errorf("生成密码命中了硬编码值 %q", banned)
		}
	}

	if _, err := service.NewUserService(client).ValidateLogin(ctx, "edgeadmin", res.GeneratedPassword); err != nil {
		t.Errorf("生成密码无法登录: %v", err)
	}

	// 密码明文不得入库
	u, err := client.User.Query().Where(user.UsernameEQ("edgeadmin")).Only(ctx)
	if err != nil {
		t.Fatalf("reload bootstrap admin: %v", err)
	}
	if u.PasswordHash == res.GeneratedPassword {
		t.Error("password_hash 出现了明文")
	}
}

// 配置了过短密码或非法用户名时必须启动失败（返回 error），不能静默建号。
func TestEnsureBootstrapAdmin_RejectsInvalidConfig(t *testing.T) {
	cases := []struct {
		name string
		cfg  service.BootstrapAdminConfig
	}{
		{"密码过短", service.BootstrapAdminConfig{Username: "edgeadmin", Password: "short"}},
		{"密码空串但显式空", service.BootstrapAdminConfig{Username: "edgeadmin", Password: ""}},
		{"用户名过短", service.BootstrapAdminConfig{Username: "ab", Password: "strong-pass-1"}},
		{"用户名过长", service.BootstrapAdminConfig{Username: strings.Repeat("a", 51), Password: "strong-pass-1"}},
		{"用户名含空格", service.BootstrapAdminConfig{Username: "edge admin", Password: "strong-pass-1"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 空串密码是「未提供」的语义，会走随机生成而不是报错；
			// 该用例断言的是用户名非法时仍然失败。
			if tc.cfg.Password == "" && tc.cfg.Username == "edgeadmin" {
				t.Skip("空密码是『未提供』，由随机生成覆盖")
			}

			client := newTestClient(t)
			res, err := service.EnsureBootstrapAdmin(context.Background(), client, tc.cfg)
			if err == nil {
				t.Fatalf("非法配置被接受（res=%+v）", res)
			}
			if res != nil && res.Created {
				t.Error("失败路径不得创建账号")
			}
			if got := mustCountUsers(t, client); got != 0 {
				t.Errorf("失败路径写入了 %d 个账号", got)
			}
		})
	}
}

// EDGE_BOOTSTRAP_DISABLE=1 的语义由调用方通过 Disabled 传入：
// 空库时返回 Skipped + UserCount=0，供 main 打印高危告警，且不建号。
func TestEnsureBootstrapAdmin_DisabledNeverCreates(t *testing.T) {
	client := newTestClient(t)

	res, err := service.EnsureBootstrapAdmin(context.Background(), client, service.BootstrapAdminConfig{
		Disabled: true,
	})
	if err != nil {
		t.Fatalf("EnsureBootstrapAdmin failed: %v", err)
	}
	if !res.Skipped {
		t.Error("Disabled=true 时 Skipped 必须为 true")
	}
	if res.UserCount != 0 {
		t.Errorf("UserCount = %d, want 0", res.UserCount)
	}
	if res.Created {
		t.Error("Disabled=true 不得创建账号")
	}
	if got := mustCountUsers(t, client); got != 0 {
		t.Errorf("用户数 = %d, want 0", got)
	}
}
