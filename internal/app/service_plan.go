package app

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// ServiceStartAuto 是 sc.exe 的自启取值（start= auto）。
// 单独定义常量而不是散落字符串：dry-run 输出与真实安装必须用同一个值，
// 否则"看到的命令"与"实际装的参数"会悄悄分叉。
const ServiceStartAuto = "auto"

// ServiceAction 是 -service 子命令的动作。
type ServiceAction string

const (
	ServiceActionInstall   ServiceAction = "install"
	ServiceActionUninstall ServiceAction = "uninstall"
	ServiceActionStatus    ServiceAction = "status"
	// ServiceActionRun 是进程内托管动作（由 SCM 或前台直接启动），
	// 没有对应的 sc.exe 命令。
	ServiceActionRun ServiceAction = "run"
)

// ParseServiceAction 解析动作字符串。
//
// 大小写与首尾空白一律不容错：运维手敲 "Install" 时若被悄悄接受，
// 现场会误以为已经按标准动作执行过；报错能让人确认自己敲的是什么。
func ParseServiceAction(raw string) (ServiceAction, error) {
	switch ServiceAction(raw) {
	case ServiceActionInstall, ServiceActionUninstall, ServiceActionStatus, ServiceActionRun:
		return ServiceAction(raw), nil
	default:
		return "", fmt.Errorf("未知的服务动作 %q（支持 install|uninstall|status|run）", raw)
	}
}

// RecoveryAction 是失败重启策略的一项。
type RecoveryAction struct {
	// Delay 是本次重启前等待的时长。
	Delay time.Duration
}

// ServicePlan 是一次服务安装/卸载/查询的完整计划。
//
// 把名称、镜像路径、自启方式与失败重启策略固化在一个结构里：
// dry-run 打印的值与真实安装时交给 SCM/sc.exe 的值来自同一处，
// 不会出现"打印一套、执行另一套"。
type ServicePlan struct {
	Name        string
	DisplayName string
	Description string
	Executable  string
	StartType   string
	// RecoveryResetPeriod 是失败计数重置周期（sc.exe failure reset= 的秒数来源）。
	RecoveryResetPeriod time.Duration
	RecoveryActions     []RecoveryAction
}

// NewServicePlan 校验参数并构造安装计划。
//
// 服务名与镜像路径是运维手输入口：非法值必须在接触 SCM 之前拒绝。
// 服务名含空格/引号会让 sc.exe 与 CreateService 的解析分叉，装出半残服务；
// 相对路径在服务模式下 CWD 不是安装目录，启动即失败。
func NewServicePlan(name, exePath string) (*ServicePlan, error) {
	if err := validateServiceName(name); err != nil {
		return nil, err
	}
	if exePath == "" {
		return nil, fmt.Errorf("可执行文件路径不能为空")
	}
	if strings.ContainsAny(exePath, "\"\r\n") {
		return nil, fmt.Errorf("可执行文件路径不能含引号或换行: %q", exePath)
	}
	clean := filepath.Clean(exePath)
	if !filepath.IsAbs(clean) {
		return nil, fmt.Errorf("可执行文件路径必须是绝对路径: %q", exePath)
	}

	return &ServicePlan{
		Name:        name,
		DisplayName: "IGH " + name,
		Description: "IGH " + name,
		Executable:  clean,
		StartType:   ServiceStartAuto,
		// 一天重置一次失败计数：现场偶发重启不应让服务永久处于"失败次数已满"。
		RecoveryResetPeriod: 24 * time.Hour,
		RecoveryActions: []RecoveryAction{
			{Delay: 5 * time.Second},
			{Delay: 10 * time.Second},
			{Delay: 30 * time.Second},
		},
	}, nil
}

// validateServiceName 校验服务名。
//
// 允许字母、数字、点、下划线、连字符；不允许空格与引号。
// 长度上限取 SCM 的 256 字符限制。
func validateServiceName(name string) error {
	if name == "" {
		return fmt.Errorf("服务名不能为空")
	}
	if len(name) > 256 {
		return fmt.Errorf("服务名过长（%d > 256）", len(name))
	}
	if strings.HasPrefix(name, ".") {
		return fmt.Errorf("服务名不能以点开头: %q", name)
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.', r == '_', r == '-':
		default:
			return fmt.Errorf("服务名含非法字符 %q: %q", r, name)
		}
	}
	return nil
}

// BinaryPathName 返回 sc.exe binPath= 的取值。
//
// 必须带引号：安装目录常含空格，无引号时 SCM 会在空格处截断镜像路径。
func (p *ServicePlan) BinaryPathName() string {
	return `"` + p.Executable + `"`
}

// CommandLines 返回该动作对应的 sc.exe 命令序列。
//
// 真实安装与 dry-run 都从这里取值。run 是进程内托管动作，
// 没有 sc.exe 计划，必须报错而不是返回空列表——
// 空列表会让 dry-run 显示"成功但什么都没打印"。
func (p *ServicePlan) CommandLines(action ServiceAction) ([]string, error) {
	switch action {
	case ServiceActionInstall:
		lines := []string{
			fmt.Sprintf(`sc.exe create %s binPath= %s start= %s`, p.Name, p.BinaryPathName(), p.StartType),
			fmt.Sprintf(`sc.exe description %s "%s"`, p.Name, p.Description),
		}
		lines = append(lines, fmt.Sprintf(`sc.exe failure %s reset= %d actions= %s`,
			p.Name, int(p.RecoveryResetPeriod.Seconds()), p.recoveryActionsArg()))
		lines = append(lines, fmt.Sprintf(`sc.exe start %s`, p.Name))
		return lines, nil
	case ServiceActionUninstall:
		return []string{
			fmt.Sprintf(`sc.exe stop %s`, p.Name),
			fmt.Sprintf(`sc.exe delete %s`, p.Name),
		}, nil
	case ServiceActionStatus:
		return []string{fmt.Sprintf(`sc.exe query %s`, p.Name)}, nil
	case ServiceActionRun:
		return nil, fmt.Errorf("run 是进程内托管动作，没有 sc.exe 计划")
	default:
		return nil, fmt.Errorf("未知的服务动作 %q", action)
	}
}

// recoveryActionsArg 渲染 sc.exe failure 的 actions 列表，
// 形如 restart/5000/restart/10000/restart/30000（单位毫秒）。
func (p *ServicePlan) recoveryActionsArg() string {
	parts := make([]string, 0, len(p.RecoveryActions))
	for _, a := range p.RecoveryActions {
		parts = append(parts, fmt.Sprintf("restart/%d", a.Delay.Milliseconds()))
	}
	return strings.Join(parts, "/")
}
