package config

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Diff 只报告键名，且覆盖本次新增的热更新字段。
func TestDiffReportsChangedKeys(t *testing.T) {
	clearConfigEnv(t)
	prev, err := Load("", RoleEdge)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	next := *prev
	next.AlarmWebhook = "http://192.168.1.50:9000/hooks"
	next.EdgeLoginAllowedCIDRs = []string{"10.0.0.0/8"}

	got := Diff(prev, &next)
	want := map[string]bool{"ALARM_WEBHOOK": false, "EDGE_LOGIN_ALLOWED_CIDRS": false}
	for _, k := range got {
		if _, ok := want[k]; ok {
			want[k] = true
		}
	}
	for k, seen := range want {
		if !seen {
			t.Errorf("Diff 未报告变化键 %s（得到 %v）", k, got)
		}
	}
	if len(got) != len(want) {
		t.Errorf("Diff 报告了多余键: %v", got)
	}
}

// 文件内容变化后，Watcher 重新加载、应用可热更字段，并回调带出变更键。
func TestWatcherReloadsAndApplies(t *testing.T) {
	clearConfigEnv(t)

	path := writeTempYAML(t, "EDGE_ID: edge-001\nALARM_WEBHOOK: \"\"\n")
	initial, err := Load(path, RoleEdge)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	type event struct {
		applied     []string
		needRestart []string
		hash        string
		next        *Config
	}
	events := make(chan event, 4)

	w := NewWatcher(path, RoleEdge, initial, 5*time.Millisecond,
		func(_, next *Config, applied, needRestart []string, hash string) {
			events <- event{applied: applied, needRestart: needRestart, hash: hash, next: next}
		},
		WithHotApply(func(prev, next *Config) []string {
			if prev.AlarmWebhook != next.AlarmWebhook {
				return []string{"ALARM_WEBHOOK"}
			}
			return nil
		}),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w.Start(ctx)

	// 修改文件：只改可热更字段。
	if err := os.WriteFile(path, []byte("EDGE_ID: edge-001\nALARM_WEBHOOK: \"http://h:9000/hook\"\n"), 0o600); err != nil {
		t.Fatalf("写配置: %v", err)
	}

	select {
	case ev := <-events:
		if len(ev.applied) != 1 || ev.applied[0] != "ALARM_WEBHOOK" {
			t.Errorf("applied = %v, want [ALARM_WEBHOOK]", ev.applied)
		}
		if len(ev.needRestart) != 0 {
			t.Errorf("needRestart = %v, want 空", ev.needRestart)
		}
		if ev.next.AlarmWebhook != "http://h:9000/hook" {
			t.Errorf("新配置未加载: %q", ev.next.AlarmWebhook)
		}
		if len(ev.hash) != 64 {
			t.Errorf("hash 长度 = %d, want 64", len(ev.hash))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("等待热更新回调超时")
	}
}

// 写坏的配置不得替换运行中的配置，也不触发回调；修好后能再次加载。
func TestWatcherKeepsOldConfigOnError(t *testing.T) {
	clearConfigEnv(t)

	path := writeTempYAML(t, "EDGE_ID: edge-001\n")
	initial, err := Load(path, RoleEdge)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	called := 0
	w := NewWatcher(path, RoleEdge, initial, time.Hour,
		func(_, _ *Config, _, _ []string, _ string) { called++ })

	if err := os.WriteFile(path, []byte("NOT_A_KEY: x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Reload(); err == nil {
		t.Fatal("非法配置必须返回错误")
	}
	if called != 0 {
		t.Error("非法配置不得触发回调")
	}
	if w.current.EdgeID != "edge-001" {
		t.Errorf("旧配置被替换: %q", w.current.EdgeID)
	}

	// 修好后重新加载。
	if err := os.WriteFile(path, []byte("EDGE_ID: edge-002\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Reload(); err != nil {
		t.Fatalf("修好后加载失败: %v", err)
	}
	if w.current.EdgeID != "edge-002" {
		t.Errorf("EdgeID = %q, want edge-002", w.current.EdgeID)
	}
	if called != 1 {
		t.Errorf("回调次数 = %d, want 1", called)
	}
}

// 路径为空时 Watcher 是空操作：纯环境变量部署行为不变。
func TestWatcherNoPathIsNoop(t *testing.T) {
	clearConfigEnv(t)
	cfg, err := Load("", RoleEdge)
	if err != nil {
		t.Fatal(err)
	}

	called := false
	w := NewWatcher("", RoleEdge, cfg, 5*time.Millisecond,
		func(_, _ *Config, _, _ []string, _ string) { called = true })
	w.Start(context.Background())

	changed, err := w.Reload()
	if changed || err != nil {
		t.Fatalf("无路径时 Reload = %v, %v", changed, err)
	}
	if called {
		t.Fatal("无路径时不得触发回调")
	}
}

// 只改注释（内容哈希变化但键值不变）时不触发回调。
func TestWatcherIgnoresCommentOnlyChange(t *testing.T) {
	clearConfigEnv(t)

	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("EDGE_ID: edge-001\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	initial, err := Load(path, RoleEdge)
	if err != nil {
		t.Fatal(err)
	}

	called := false
	w := NewWatcher(path, RoleEdge, initial, time.Hour,
		func(_, _ *Config, _, _ []string, _ string) { called = true })

	if err := os.WriteFile(path, []byte("# just a comment\nEDGE_ID: edge-001\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if called {
		t.Error("仅注释变化不应触发回调")
	}
}
