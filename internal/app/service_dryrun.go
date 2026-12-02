package app

import (
	"fmt"
	"io"
)

// DryRunService 打印服务安装/卸载/查询将要执行的命令，不执行任何系统更改。
//
// 命令全部来自 ServicePlan.CommandLines：dry-run 与真实安装共用同一份计划，
// 避免"看到的命令"和"实际执行的命令"各写一份而悄悄分叉。
func DryRunService(w io.Writer, action, name, exePath string) error {
	parsed, err := ParseServiceAction(action)
	if err != nil {
		return err
	}
	if parsed == ServiceActionRun {
		// run 不接触 SCM，也没有可预演的命令；静默成功会让人以为见到了计划。
		return fmt.Errorf("run 是进程内托管动作，无法预演")
	}

	plan, err := NewServicePlan(name, exePath)
	if err != nil {
		return err
	}
	lines, err := plan.CommandLines(parsed)
	if err != nil {
		return err
	}

	fmt.Fprintln(w, "# [dry-run] 以下命令未执行任何更改；真正注册服务需管理员权限并在真机验证")
	for _, line := range lines {
		fmt.Fprintln(w, line)
	}
	if parsed == ServiceActionInstall {
		fmt.Fprintln(w, "# 注意：服务 CWD 与配置目录、依赖 PostgreSQL、服务账户 ACL 本切片未覆盖")
	}
	return nil
}
