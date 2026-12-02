package service_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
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

// 自动生成的密码必须落到数据目录：现场常在无控制台的服务模式下启动，
// 日志可能被采集器吞掉；文件是唯一能交到运维手里的凭据。
func TestEnsureBootstrapAdmin_WritesGeneratedPasswordToDataDir(t *testing.T) {
	client := newTestClient(t)
	dir := t.TempDir()

	res, err := service.EnsureBootstrapAdmin(context.Background(), client, service.BootstrapAdminConfig{
		DataDir: dir,
	})
	if err != nil {
		t.Fatalf("EnsureBootstrapAdmin failed: %v", err)
	}
	if !res.Created || res.GeneratedPassword == "" {
		t.Fatalf("空库应创建并生成密码，got %+v", res)
	}

	wantPath := filepath.Join(dir, service.InitialAdminPasswordFileName)
	if res.PasswordFilePath != wantPath {
		t.Fatalf("PasswordFilePath = %q, want %q", res.PasswordFilePath, wantPath)
	}
	if !res.PasswordFileWritten {
		t.Fatal("本次确实写出了密码文件，PasswordFileWritten 应为 true")
	}
	data, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("初始密码文件未落盘: %v", err)
	}
	if !strings.Contains(string(data), res.GeneratedPassword) {
		t.Fatalf("文件内容不含生成的密码: %q", string(data))
	}

	// 0600 只在 POSIX 上有意义；Windows 的权限由 ACL 决定，不据此断言。
	if runtime.GOOS != "windows" {
		info, err := os.Stat(wantPath)
		if err != nil {
			t.Fatalf("stat 密码文件: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("密码文件权限 = %o, want 600", perm)
		}
	}
}

// 已存在的密码文件不得覆盖：它可能是上一次首次启动后运维尚未取走的凭据，
// 覆盖会让现场手里那份记录失效。
func TestEnsureBootstrapAdmin_DoesNotOverwriteExistingPasswordFile(t *testing.T) {
	client := newTestClient(t)
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, service.InitialAdminPasswordFileName)

	const existing = "previous-run-password\n"
	if err := os.WriteFile(path, []byte(existing), 0o600); err != nil {
		t.Fatalf("准备既有密码文件失败: %v", err)
	}

	res, err := service.EnsureBootstrapAdmin(ctx, client, service.BootstrapAdminConfig{DataDir: dir})
	if err != nil {
		t.Fatalf("EnsureBootstrapAdmin failed: %v", err)
	}
	if !res.Created {
		t.Fatal("空库仍应创建管理员")
	}
	if res.PasswordFileWritten {
		t.Fatal("文件已存在时 PasswordFileWritten 必须为 false，调用方才能提示改用 reset-password")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取密码文件失败: %v", err)
	}
	if string(data) != existing {
		t.Fatalf("既有密码文件被覆盖: %q", string(data))
	}

	// 管理员已存在时二次调用不得写文件（包括把被删掉的文件重新创建出来）。
	if err := os.Remove(path); err != nil {
		t.Fatalf("删除密码文件失败: %v", err)
	}
	res, err = service.EnsureBootstrapAdmin(ctx, client, service.BootstrapAdminConfig{DataDir: dir})
	if err != nil {
		t.Fatalf("第二次 EnsureBootstrapAdmin failed: %v", err)
	}
	if res.Created {
		t.Fatal("管理员已存在时不得再次建号")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("管理员已存在时不得写密码文件，stat err = %v", err)
	}
}

// 密码由 EDGE_ADMIN_PASSWORD 提供时不落盘：运维已经掌握该值，
// 多写一份明文文件只会扩大暴露面。
func TestEnsureBootstrapAdmin_ConfiguredPasswordDoesNotWriteFile(t *testing.T) {
	client := newTestClient(t)
	dir := t.TempDir()

	res, err := service.EnsureBootstrapAdmin(context.Background(), client, service.BootstrapAdminConfig{
		Username: "edgeadmin",
		Password: "strong-pass-1",
		DataDir:  dir,
	})
	if err != nil {
		t.Fatalf("EnsureBootstrapAdmin failed: %v", err)
	}
	if !res.Created {
		t.Fatal("空库未创建初始管理员")
	}
	if res.PasswordFilePath != "" {
		t.Errorf("配置密码不应返回落盘路径，got %q", res.PasswordFilePath)
	}
	path := filepath.Join(dir, service.InitialAdminPasswordFileName)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("配置密码不应写文件，stat err = %v", err)
	}
}
