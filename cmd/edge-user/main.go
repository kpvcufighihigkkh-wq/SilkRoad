// edge-user 是边端本地账号的运维入口。
//
// 边端账号与中心账号各自独立（离线可用、密码哈希不出本机），因此没有管理
// 界面；增删改账号只能通过本工具。它直接打开 EDGE-SERVER 所用的同一个
// SQLite 文件，因此必须在维护窗口、服务停止时执行 —— modernc SQLite 的
// 多进程并发写会报 "database is locked"。
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/user"
	"github.com/yourusername/igh-silkroad/internal/service"
	_ "modernc.org/sqlite"
)

const usage = `edge-user —— 边端本地账号运维工具

用法:
  edge-user create -username <名字> [-password <密码>] [-role operator|admin] [-full-name <姓名>]
  edge-user list
  edge-user reset-password -username <名字> [-password <新密码>]
  edge-user disable -username <名字>
  edge-user enable  -username <名字>

说明:
  - 省略 -password 时自动生成 20 位随机密码，并只打印一次。
  - 密码至少 8 位；角色只允许 operator（工位账号）或 admin（维护账号）。
  - 数据库路径取自 DATABASE_PATH（默认 ./edge.db），必须与 edge-server 一致。
  - 请先停止 edge-server 再执行，避免 SQLite 并发写报 database is locked。`

func main() {
	log.SetFlags(0)

	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}

	cmd := os.Args[1]
	if cmd == "-h" || cmd == "--help" || cmd == "help" {
		fmt.Println(usage)
		return
	}

	client, err := openClient()
	if err != nil {
		log.Fatalf("❌ %v", err)
	}
	defer client.Close()

	ctx := context.Background()

	// 先探一次用户表：路径写错、或库还没被 edge-server 初始化时，给出可操作的
	// 提示，而不是把一串 SQL 错误甩给现场。
	if _, err := client.User.Query().Limit(1).Exist(ctx); err != nil {
		log.Fatalf("❌ 读取用户表失败（数据库可能尚未初始化，请先启动一次 edge-server）: %v", err)
	}

	svc := service.NewUserService(client)

	switch cmd {
	case "create":
		runCreate(ctx, svc, os.Args[2:])
	case "list":
		runList(ctx, svc)
	case "reset-password":
		runResetPassword(ctx, svc, os.Args[2:])
	case "disable":
		runSetActive(ctx, client, os.Args[2:], false)
	case "enable":
		runSetActive(ctx, client, os.Args[2:], true)
	default:
		fmt.Fprintf(os.Stderr, "未知命令 %q\n\n%s\n", cmd, usage)
		os.Exit(2)
	}
}

func openClient() (*ent.Client, error) {
	dbPath := os.Getenv("DATABASE_PATH")
	if dbPath == "" {
		dbPath = "./edge.db"
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("打开数据库 %s 失败: %w", dbPath, err)
	}

	if _, err := db.Exec("PRAGMA foreign_keys = ON;"); err != nil {
		db.Close()
		return nil, fmt.Errorf("启用外键失败: %w", err)
	}

	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, db)))
	log.Printf("数据库: %s", dbPath)
	return client, nil
}

func runCreate(ctx context.Context, svc *service.UserService, args []string) {
	fs := flag.NewFlagSet("create", flag.ExitOnError)
	username := fs.String("username", "", "登录用户名（3-50 位，不含空白）")
	password := fs.String("password", "", "登录密码（至少 8 位；省略则随机生成）")
	role := fs.String("role", "operator", "角色：operator（工位）或 admin（维护）")
	fullName := fs.String("full-name", "", "真实姓名（默认与用户名相同）")
	fs.Parse(args)

	name := strings.TrimSpace(*username)
	if err := validateUsername(name); err != nil {
		log.Fatalf("❌ %v", err)
	}

	// 边端账号只用于工位与维护：viewer/inspector 会让人误以为这里也有
	// 完整的 RBAC 体系，实际边端没有对应的业务区分。
	if *role != "operator" && *role != "admin" {
		log.Fatalf("❌ 角色只允许 operator 或 admin，得到 %q", *role)
	}

	pwd, generated, err := resolvePassword(*password)
	if err != nil {
		log.Fatalf("❌ %v", err)
	}

	realName := strings.TrimSpace(*fullName)
	if realName == "" {
		realName = name
	}

	created, err := svc.CreateUser(ctx, "admin", &service.CreateUserRequest{
		Username: name,
		Password: pwd,
		RealName: realName,
		Role:     *role,
	})
	if err != nil {
		log.Fatalf("❌ 创建账号失败: %v", err)
	}

	log.Printf("✅ 已创建账号 %s（角色 %s，ID %s）", created.Username, created.Role, created.ID)
	if generated {
		log.Printf("⚠️  一次性临时密码（仅显示这一次）：%s", pwd)
		log.Println("⚠️  请立即转交使用人并在首次登录后重置。")
	}
}

func runList(ctx context.Context, svc *service.UserService) {
	users, total, err := svc.ListUsers(ctx, 1, 500, "")
	if err != nil {
		log.Fatalf("❌ 查询账号失败: %v", err)
	}

	if total == 0 {
		log.Println("（没有任何账号：所有工位写接口都会返回 401）")
		return
	}

	fmt.Printf("%-36s  %-20s  %-10s  %-9s  %s\n", "ID", "USERNAME", "ROLE", "ACTIVE", "FULL_NAME")
	for _, u := range users {
		fmt.Printf("%-36s  %-20s  %-10s  %-9t  %s\n", u.ID, u.Username, u.Role, u.IsActive, u.RealName)
	}
	fmt.Printf("\n共 %d 个账号\n", total)
}

func runResetPassword(ctx context.Context, svc *service.UserService, args []string) {
	fs := flag.NewFlagSet("reset-password", flag.ExitOnError)
	username := fs.String("username", "", "要重置密码的用户名")
	password := fs.String("password", "", "新密码（至少 8 位；省略则随机生成）")
	fs.Parse(args)

	name := strings.TrimSpace(*username)
	if name == "" {
		log.Fatal("❌ 必须提供 -username")
	}

	pwd, generated, err := resolvePassword(*password)
	if err != nil {
		log.Fatalf("❌ %v", err)
	}

	u, err := svc.GetUserByUsername(ctx, name)
	if err != nil {
		log.Fatalf("❌ 用户 %q 不存在: %v", name, err)
	}

	if err := svc.ResetPassword(ctx, u.ID.String(), "admin", pwd); err != nil {
		log.Fatalf("❌ 重置密码失败: %v", err)
	}

	log.Printf("✅ 已重置 %s 的密码", name)
	if generated {
		log.Printf("⚠️  一次性临时密码（仅显示这一次）：%s", pwd)
	}
}

func runSetActive(ctx context.Context, client *ent.Client, args []string, active bool) {
	fs := flag.NewFlagSet("set-active", flag.ExitOnError)
	username := fs.String("username", "", "目标用户名")
	fs.Parse(args)

	name := strings.TrimSpace(*username)
	if name == "" {
		log.Fatal("❌ 必须提供 -username")
	}

	u, err := client.User.Query().Where(user.UsernameEQ(name)).Only(ctx)
	if err != nil {
		log.Fatalf("❌ 用户 %q 不存在: %v", name, err)
	}

	if err := client.User.UpdateOneID(u.ID).SetIsActive(active).Exec(ctx); err != nil {
		log.Fatalf("❌ 更新账号状态失败: %v", err)
	}

	state := "启用"
	if !active {
		state = "停用"
	}
	log.Printf("✅ 已%s账号 %s；该账号已签发的 token 会在下一请求被拒绝。", state, name)
}

// resolvePassword 返回最终密码及是否为新生成。
func resolvePassword(raw string) (string, bool, error) {
	if raw != "" {
		if len(raw) < service.MinBootstrapPasswordLength {
			return "", false, fmt.Errorf("密码至少需要 %d 位", service.MinBootstrapPasswordLength)
		}
		return raw, false, nil
	}

	pwd, err := service.GeneratePassword(service.BootstrapPasswordLength)
	if err != nil {
		return "", false, fmt.Errorf("生成密码失败: %w", err)
	}
	return pwd, true, nil
}

func validateUsername(name string) error {
	if len(name) < 3 || len(name) > 50 {
		return fmt.Errorf("用户名长度必须在 3-50 之间")
	}
	if strings.ContainsAny(name, " \t\r\n") {
		return fmt.Errorf("用户名不得包含空白字符")
	}
	return nil
}
