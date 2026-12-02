//go:build windows

package app

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/sys/windows/svc"
)

// serviceStopWait 是 SCM 停止指令下达后等待业务退出的上限。
//
// Serve 自身已把优雅关闭限制在 timeout+ε 内，这里只是兜底：
// 若初始化阶段卡住（DB 连接重试等），不能让 SCM 的 Stop 无限挂起。
const serviceStopWait = 20 * time.Second

// handler 把 SCM 的生命周期翻译成一个可取消的 ctx。
type handler struct {
	name string
	run  func(context.Context) error
}

// Execute 由 SCM 调用。StartPending → 起 run → Running → Stop/Shutdown 时取消。
func (h *handler) Execute(_ []string, r <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	changes <- svc.Status{State: svc.StartPending}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() { errCh <- h.run(ctx) }()

	changes <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}

	for {
		select {
		case err := <-errCh:
			// run 自己结束（初始化失败或内部停机）：如实报告退出码。
			if err != nil {
				return true, 1
			}
			return false, 0
		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				changes <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				changes <- svc.Status{State: svc.StopPending}
				cancel()
				select {
				case <-errCh:
				case <-time.After(serviceStopWait):
					// run 未在预算内退出：先交回控制权，避免 SCM 判定服务无响应。
					return true, 1
				}
				return false, 0
			}
		}
	}
}

// RunAsService 在 Windows 服务上下文中托管 run。
//
// 返回 handled=false 表示当前进程不是由 SCM 启动的，调用方应走普通前台路径。
// 用 svc.IsWindowsService 而不是命令行参数判断：SCM 拉起进程时不带任何参数，
// 靠参数判断只能得到"看起来像服务"的误判。
func RunAsService(name string, run func(context.Context) error) (handled bool, err error) {
	isService, err := svc.IsWindowsService()
	if err != nil {
		return false, fmt.Errorf("检测服务上下文失败: %w", err)
	}
	if !isService {
		return false, nil
	}
	if _, err := NewServicePlan(name, mustExecutable()); err != nil {
		return true, err
	}
	return true, svc.Run(name, &handler{name: name, run: run})
}

// ExecuteServiceAction 真正调用 sc.exe 执行安装/卸载/查询。
//
// 逐条执行 ServicePlan.CommandLines 的文本，用 cmd /c 交给系统解析：
// 这样与 dry-run 打印的字符串逐字一致，引号与空格语义不会因为
// "打印一套、exec 参数拼另一套"而分叉。参数已在 NewServicePlan 校验，
// 服务名与路径不含引号、换行，不存在命令注入。
func ExecuteServiceAction(w io.Writer, action, name, exePath string) error {
	parsed, err := ParseServiceAction(action)
	if err != nil {
		return err
	}
	if parsed == ServiceActionRun {
		return fmt.Errorf("run 是进程内托管动作，请直接启动进程或由 SCM 拉起")
	}
	plan, err := NewServicePlan(name, exePath)
	if err != nil {
		return err
	}
	lines, err := plan.CommandLines(parsed)
	if err != nil {
		return err
	}

	for _, line := range lines {
		fmt.Fprintln(w, "> "+line)
		out, err := exec.Command("cmd", "/c", line).CombinedOutput()
		if len(out) > 0 {
			fmt.Fprint(w, string(out))
		}
		if err != nil {
			// 卸载时服务可能本来就没在跑：stop 失败不应阻断 delete。
			if parsed == ServiceActionUninstall && strings.HasPrefix(line, "sc.exe stop ") {
				fmt.Fprintf(w, "# 警告：停止服务失败（可能未在运行），继续卸载: %v\n", err)
				continue
			}
			return fmt.Errorf("执行 %q 失败: %w", line, err)
		}
	}
	return nil
}

// mustExecutable 取当前进程的绝对路径；失败时返回空串，交由 NewServicePlan 报错。
func mustExecutable() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return exe
}
