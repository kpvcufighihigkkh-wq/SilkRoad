//go:build !windows

package app

import (
	"context"
	"fmt"
	"io"
)

// RunAsService 在非 Windows 平台没有服务上下文，永远返回 handled=false，
// 调用方继续走普通前台启动路径。
func RunAsService(_ string, _ func(context.Context) error) (bool, error) {
	return false, nil
}

// ExecuteServiceAction 在非 Windows 平台没有 SCM 可操作。
//
// 明确报错而不是静默成功：Linux 上敲 -service install 若"什么都没发生却成功"，
// 运维会以为服务已经装好。
func ExecuteServiceAction(_ io.Writer, action, _, _ string) error {
	return fmt.Errorf("当前平台不支持 Windows 服务模式（action=%s）", action)
}
