package app

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testServiceExe 构造一个跨平台都成立的绝对可执行路径。
// 用临时目录而不是硬编码盘符：这些纯函数测试不应依赖测试机的盘符，
// 交叉编译（GOOS=linux）后的类型检查也不受影响。
func testServiceExe(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "igh-edge.exe")
}

// 安装计划必须把「服务名、binPath、自启、失败重启策略」固化在同一个纯函数里。
// 真正的 SCM 安装与 dry-run 都从这里取值，避免计划与实际命令各写一份。
func TestNewServicePlan(t *testing.T) {
	exe := testServiceExe(t)

	plan, err := NewServicePlan("igh-edge", exe)
	if err != nil {
		t.Fatalf("NewServicePlan: %v", err)
	}

	if plan.Name != "igh-edge" {
		t.Errorf("Name = %q, want igh-edge", plan.Name)
	}
	if want := filepath.Clean(exe); plan.Executable != want {
		t.Errorf("Executable = %q, want %q", plan.Executable, want)
	}
	if plan.DisplayName == "" || !strings.Contains(plan.DisplayName, "igh-edge") {
		t.Errorf("DisplayName = %q，必须包含服务名", plan.DisplayName)
	}
	if plan.Description == "" {
		t.Error("Description 不能为空：sc.exe description 需要它")
	}
	if plan.StartType != ServiceStartAuto {
		t.Errorf("StartType = %q, want %q（服务必须自启）", plan.StartType, ServiceStartAuto)
	}
	if plan.RecoveryResetPeriod != 24*time.Hour {
		t.Errorf("RecoveryResetPeriod = %s, want 24h", plan.RecoveryResetPeriod)
	}

	wantDelays := []time.Duration{5 * time.Second, 10 * time.Second, 30 * time.Second}
	if len(plan.RecoveryActions) != len(wantDelays) {
		t.Fatalf("RecoveryActions 数量 = %d, want %d", len(plan.RecoveryActions), len(wantDelays))
	}
	for i, want := range wantDelays {
		if plan.RecoveryActions[i].Delay != want {
			t.Errorf("RecoveryActions[%d].Delay = %s, want %s", i, plan.RecoveryActions[i].Delay, want)
		}
	}

	// binPath 是 SCM 实际使用的镜像路径：必须带引号，服务安装在含空格目录时才不会断。
	if got, want := plan.BinaryPathName(), `"`+filepath.Clean(exe)+`"`; got != want {
		t.Errorf("BinaryPathName = %q, want %q", got, want)
	}
}

// 计划参数是运维手输入口，非法值必须在接触 SCM 之前被拒绝。
// 尤其是服务名含空格/引号：sc.exe 与 CreateService 的解析会分叉，装出半残服务。
func TestNewServicePlanRejectsInvalidInput(t *testing.T) {
	absExe := testServiceExe(t)

	cases := []struct {
		name    string
		svcName string
		exe     string
	}{
		{"空服务名", "", absExe},
		{"服务名含空格", "igh edge", absExe},
		{"服务名含引号", `igh"edge`, absExe},
		{"服务名以点开头", ".igh-edge", absExe},
		{"服务名过长", strings.Repeat("a", 257), absExe},
		{"空可执行路径", "igh-edge", ""},
		{"相对可执行路径", "igh-edge", filepath.Join("bin", "igh-edge.exe")},
		{"可执行路径含引号", "igh-edge", absExe + `"`},
		{"可执行路径含换行", "igh-edge", absExe + "\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewServicePlan(tc.svcName, tc.exe); err == nil {
				t.Fatal("非法参数必须返回错误")
			}
		})
	}
}

// 合法但风格不同的服务名必须被接受：现场可能用点、下划线或大写。
func TestNewServicePlanAcceptsReasonableNames(t *testing.T) {
	exe := testServiceExe(t)
	for _, name := range []string{"igh-center", "igh_edge", "IGH.Edge.1", "a"} {
		if _, err := NewServicePlan(name, exe); err != nil {
			t.Errorf("服务名 %q 应被接受: %v", name, err)
		}
	}
}

func TestParseServiceAction(t *testing.T) {
	valid := map[string]ServiceAction{
		"install":   ServiceActionInstall,
		"uninstall": ServiceActionUninstall,
		"status":    ServiceActionStatus,
		"run":       ServiceActionRun,
	}
	for raw, want := range valid {
		got, err := ParseServiceAction(raw)
		if err != nil {
			t.Errorf("ParseServiceAction(%q) 返回错误: %v", raw, err)
			continue
		}
		if got != want {
			t.Errorf("ParseServiceAction(%q) = %q, want %q", raw, got, want)
		}
	}

	for _, raw := range []string{"", "Install", "restart", " install", "install "} {
		if _, err := ParseServiceAction(raw); err == nil {
			t.Errorf("ParseServiceAction(%q) 必须报错（大小写与空白都不容错）", raw)
		}
	}
}

// dry-run 与真实安装共用同一份计划：命令必须直接由 ServicePlan 渲染。
func TestServicePlanCommandLines(t *testing.T) {
	exe := testServiceExe(t)
	plan, err := NewServicePlan("igh-center", exe)
	if err != nil {
		t.Fatalf("NewServicePlan: %v", err)
	}

	install, err := plan.CommandLines(ServiceActionInstall)
	if err != nil {
		t.Fatalf("CommandLines(install): %v", err)
	}
	installText := strings.Join(install, "\n")
	for _, want := range []string{
		`sc.exe create igh-center binPath= "` + filepath.Clean(exe) + `" start= auto`,
		`sc.exe description igh-center "` + plan.Description + `"`,
		`sc.exe failure igh-center reset= 86400 actions= restart/5000/restart/10000/restart/30000`,
		`sc.exe start igh-center`,
	} {
		if !strings.Contains(installText, want) {
			t.Errorf("install 命令缺少 %q\n完整输出:\n%s", want, installText)
		}
	}

	uninstall, err := plan.CommandLines(ServiceActionUninstall)
	if err != nil {
		t.Fatalf("CommandLines(uninstall): %v", err)
	}
	uninstallText := strings.Join(uninstall, "\n")
	for _, want := range []string{`sc.exe stop igh-center`, `sc.exe delete igh-center`} {
		if !strings.Contains(uninstallText, want) {
			t.Errorf("uninstall 命令缺少 %q\n完整输出:\n%s", want, uninstallText)
		}
	}

	status, err := plan.CommandLines(ServiceActionStatus)
	if err != nil {
		t.Fatalf("CommandLines(status): %v", err)
	}
	if got := strings.Join(status, "\n"); !strings.Contains(got, `sc.exe query igh-center`) {
		t.Errorf("status 命令缺少 sc.exe query\n完整输出:\n%s", got)
	}

	// run 是进程内托管动作，没有可执行的 sc.exe 计划；
	// 若静默返回空列表，dry-run 会给出「看起来成功但什么都没打印」的假象。
	if _, err := plan.CommandLines(ServiceActionRun); err == nil {
		t.Fatal("run 动作不应有 sc.exe 计划，必须报错")
	}
}

// DryRunService 的输出必须逐行来自 ServicePlan.CommandLines，而不是另一份手写文本。
func TestDryRunServiceUsesPlanCommands(t *testing.T) {
	exe := testServiceExe(t)
	plan, err := NewServicePlan("igh-edge", exe)
	if err != nil {
		t.Fatalf("NewServicePlan: %v", err)
	}
	lines, err := plan.CommandLines(ServiceActionInstall)
	if err != nil {
		t.Fatalf("CommandLines: %v", err)
	}

	var out bytes.Buffer
	if err := DryRunService(&out, "install", "igh-edge", exe); err != nil {
		t.Fatalf("DryRunService: %v", err)
	}
	text := out.String()
	for _, line := range lines {
		if !strings.Contains(text, line) {
			t.Errorf("dry-run 输出缺少计划命令 %q\n完整输出:\n%s", line, text)
		}
	}

	// run 不能预演：它不接触 SCM，但预演它也不会给出任何有用的命令。
	if err := DryRunService(&out, "run", "igh-edge", exe); err == nil {
		t.Fatal("DryRunService(run) 必须报错")
	}
}
