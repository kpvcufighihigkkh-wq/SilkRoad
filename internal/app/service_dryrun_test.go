package app

import (
	"bytes"
	"strings"
	"testing"
)

// 服务管理的 dry-run：只打印将要执行的命令，不注册、不改注册表。
// 真正执行 sc.exe / SCM 调用需要管理员权限并修改系统状态，本切片明确不做，
// 但现场需要一份可核对的命令清单，所以这里守住「打印什么、不打印什么」。
func TestDryRunService_PrintsPlanWithoutExecuting(t *testing.T) {
	const exe = `F:\igh-silkroad\bin\igh-edge.exe`

	cases := []struct {
		action   string
		mustHave []string
	}{
		{
			action: "install",
			mustHave: []string{
				`sc.exe create igh-edge`,
				`binPath= "` + exe + `"`,
				"start= auto",
				"sc.exe description igh-edge",
				"sc.exe failure igh-edge",
			},
		},
		{
			action: "uninstall",
			mustHave: []string{
				"sc.exe stop igh-edge",
				"sc.exe delete igh-edge",
			},
		},
		{
			action:   "status",
			mustHave: []string{"sc.exe query igh-edge"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.action, func(t *testing.T) {
			var out bytes.Buffer
			if err := DryRunService(&out, tc.action, "igh-edge", exe); err != nil {
				t.Fatalf("DryRunService(%q) = %v, want nil", tc.action, err)
			}
			text := out.String()
			for _, want := range tc.mustHave {
				if !strings.Contains(text, want) {
					t.Errorf("输出缺少 %q\n完整输出:\n%s", want, text)
				}
			}
			// 必须明示这是预演，避免运维误以为服务已被安装。
			if !strings.Contains(text, "dry-run") || !strings.Contains(text, "未执行") {
				t.Errorf("输出必须明确标注 dry-run 且未执行任何更改\n完整输出:\n%s", text)
			}
		})
	}
}

// 未知动作必须报错而不是静默成功：拼错的 install 若不报错，
// 运维会以为服务已装好。
func TestDryRunService_RejectsUnknownAction(t *testing.T) {
	var out bytes.Buffer
	if err := DryRunService(&out, "restart", "igh-edge", "igh-edge.exe"); err == nil {
		t.Fatal("未知动作必须返回错误")
	}
	if out.Len() != 0 {
		t.Errorf("未知动作不应有输出，实际:\n%s", out.String())
	}
}
