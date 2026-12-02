package app

import (
	"fmt"
	"io"
)

// DryRunService 打印服务安装/卸载/查询将要执行的命令，不执行任何系统更改。
//
// 本切片不做 SCM 集成：注册服务、写注册表、改系统环境都需要管理员权限并
// 真装主机才能验证，留到下一批。现场要的是「先看清楚会动什么」，
// 因此这里只输出计划，并明确标注未执行。
//
// 命令按 Windows sc.exe 的语法给出（注意 binPath= 后有空格），
// 服务名与可执行路径由调用方决定，避免中心/边端各自硬编码。
func DryRunService(w io.Writer, action, name, exePath string) error {
	switch action {
	case "install":
		fmt.Fprintln(w, "# [dry-run] 以下命令未执行任何更改；真正注册服务需管理员权限并在真机验证")
		fmt.Fprintf(w, "sc.exe create %s binPath= \"%s\" start= auto\n", name, exePath)
		fmt.Fprintf(w, "sc.exe description %s \"IGH %s\"\n", name, name)
		// 失败自启：5s/10s/30s 三次重启，计数一天后重置。
		fmt.Fprintf(w, "sc.exe failure %s reset= 86400 actions= restart/5000/restart/10000/restart/30000\n", name)
		fmt.Fprintf(w, "sc.exe start %s\n", name)
		fmt.Fprintln(w, "# 注意：服务 CWD 与配置目录、依赖 PostgreSQL、服务账户 ACL 本切片未覆盖")
	case "uninstall":
		fmt.Fprintln(w, "# [dry-run] 以下命令未执行任何更改；真正卸载服务需管理员权限并在真机验证")
		fmt.Fprintf(w, "sc.exe stop %s\n", name)
		fmt.Fprintf(w, "sc.exe delete %s\n", name)
	case "status":
		fmt.Fprintln(w, "# [dry-run] 以下命令未执行任何更改")
		fmt.Fprintf(w, "sc.exe query %s\n", name)
	default:
		return fmt.Errorf("未知的服务动作 %q（支持 install|uninstall|status）", action)
	}
	return nil
}
