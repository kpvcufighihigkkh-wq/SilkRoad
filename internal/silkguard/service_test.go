package silkguard

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testConfig 返回一份可提升的最小配置（不连数据库、不隔离对端）。
func testConfig(t *testing.T, centerURL string) *Config {
	t.Helper()
	cfg := defaults()
	cfg.NodeID = "test-node"
	cfg.PeerURL = centerURL
	cfg.CenterURL = centerURL
	cfg.PeerCenterURL = "http://127.0.0.1:1" // 必然不可达
	cfg.PromoteCommand = "promote"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("测试配置非法: %v", err)
	}
	cfg.Source = "test"
	return cfg
}

func newTestService(t *testing.T, cfg *Config) *Service {
	t.Helper()
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

// 对端心跳到达后 lastPeerSeen 更新，响应带本机角色。
func TestHeartbeatUpdatesPeerState(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1")
	s := newTestService(t, cfg)

	body, _ := json.Marshal(Heartbeat{NodeID: "peer", Role: "active"})
	req := httptest.NewRequest(http.MethodPost, "/heartbeat", strings.NewReader(string(body)))
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("heartbeat = %d, want 200", rec.Code)
	}
	s.mu.RLock()
	seen, peerRole := s.seenPeer, s.peerRole
	s.mu.RUnlock()
	if !seen || peerRole != RoleActive {
		t.Fatalf("seen=%v peerRole=%q", seen, peerRole)
	}
}

// 对端失联 + 对端 center 不可达 + 提升命令成功 → 本机提升并激活本机 center。
func TestEvaluatePromotesWhenPeerLost(t *testing.T) {
	activated := 0
	center := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/internal/ha/activate" {
			activated++
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer center.Close()

	cfg := testConfig(t, center.URL)
	s := newTestService(t, cfg)
	now := time.Now()
	s.now = func() time.Time { return now }
	s.startedAt = now.Add(-time.Minute)
	s.seenPeer = true
	s.lastPeerSeen = now.Add(-time.Minute) // 远超 10s 超时

	ranCommand := false
	s.runCommand = func(context.Context, string) (string, error) {
		ranCommand = true
		return "", nil
	}

	s.Evaluate(context.Background())

	if !ranCommand {
		t.Fatal("应执行提升命令")
	}
	if got := s.CurrentRole(); got != RoleActive {
		t.Fatalf("role = %s, want active", got)
	}
	if activated != 1 {
		t.Errorf("center 激活调用 %d 次, want 1", activated)
	}
	if s.Snapshot().FailoverCount != 1 {
		t.Errorf("FailoverCount = %d, want 1", s.Snapshot().FailoverCount)
	}
}

// 对端 center 仍健康（只是 SilkGuard 心跳丢了）时不得提升，避免双主。
func TestEvaluateRefusesWhenPeerCenterHealthy(t *testing.T) {
	peerCenter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer peerCenter.Close()

	cfg := testConfig(t, "http://127.0.0.1:1")
	cfg.PeerCenterURL = peerCenter.URL
	s := newTestService(t, cfg)
	now := time.Now()
	s.now = func() time.Time { return now }
	s.startedAt = now.Add(-time.Minute)
	s.seenPeer = true
	s.lastPeerSeen = now.Add(-time.Minute)

	ranCommand := false
	s.runCommand = func(context.Context, string) (string, error) {
		ranCommand = true
		return "", nil
	}

	s.Evaluate(context.Background())

	if ranCommand {
		t.Fatal("对端 center 仍健康时不得提升")
	}
	if got := s.CurrentRole(); got != RoleStandby {
		t.Fatalf("role = %s, want standby", got)
	}
}

// 从未见过对端、也没有对端 center 可确认时，不得自行提升。
// 这是防止「配置写错把自己当备机」的一台机器顶掉主库。
func TestEvaluateRefusesWithoutPeerEvidence(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1")
	cfg.PeerCenterURL = ""
	s := newTestService(t, cfg)
	now := time.Now()
	s.now = func() time.Time { return now }
	s.startedAt = now.Add(-time.Hour)
	s.seenPeer = false

	ranCommand := false
	s.runCommand = func(context.Context, string) (string, error) {
		ranCommand = true
		return "", nil
	}

	s.Evaluate(context.Background())

	if ranCommand {
		t.Fatal("没有对端失联证据时不得提升")
	}
	if got := s.CurrentRole(); got != RoleStandby {
		t.Fatalf("role = %s, want standby", got)
	}
}

// 提升命令失败时保持 standby，并记录原因。
func TestEvaluateKeepsStandbyOnPromoteFailure(t *testing.T) {
	center := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer center.Close()

	cfg := testConfig(t, center.URL)
	s := newTestService(t, cfg)
	now := time.Now()
	s.now = func() time.Time { return now }
	s.startedAt = now.Add(-time.Minute)
	s.seenPeer = true
	s.lastPeerSeen = now.Add(-time.Minute)
	s.runCommand = func(context.Context, string) (string, error) {
		return "boom", context.DeadlineExceeded
	}

	s.Evaluate(context.Background())

	if got := s.CurrentRole(); got != RoleStandby {
		t.Fatalf("role = %s, want standby", got)
	}
	if s.Snapshot().LastError == "" {
		t.Fatal("提升失败必须记录原因")
	}
}

// 示例配置必须能加载并通过校验，防止文档与代码漂移。
func TestExampleConfigLoads(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "..", "configs", "silkguard.example.yaml"))
	if err != nil {
		t.Fatalf("示例配置无法加载: %v", err)
	}
	if cfg.Role != RoleStandby || cfg.Listen == "" {
		t.Errorf("示例配置字段异常: %+v", cfg)
	}
}

// 未知键必须报错：拼错的键被忽略会让运维以为配置生效了。
func TestConfigRejectsUnknownKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "silkguard.yaml")
	body := "NODE_ID: n1\nPEER_URL: http://127.0.0.1:9\nCENTER_URL: http://127.0.0.1:9\nNOT_A_KEY: x\n"
	if err := writeFile(path, body); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "NOT_A_KEY") {
		t.Fatalf("未知键必须报错并点名，得到 %v", err)
	}
}

// timeout 不大于 interval 的配置必须拒绝：那会让每次心跳都判定失联。
func TestConfigRejectsBadTimeouts(t *testing.T) {
	cfg := defaults()
	cfg.NodeID = "n1"
	cfg.PeerURL = "http://127.0.0.1:9"
	cfg.CenterURL = "http://127.0.0.1:9"
	cfg.HeartbeatInterval = 5 * time.Second
	cfg.HeartbeatTimeout = 5 * time.Second
	if err := cfg.Validate(); err == nil {
		t.Fatal("timeout <= interval 必须被拒绝")
	}
}

func writeFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o600)
}

// 计划内切换：请求对端提升成功后，本机降为 STANDBY 并通知 center（HA-011）。
func TestSwitchoverPromotesPeerAndDemotesSelf(t *testing.T) {
	peerPromotes := 0
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/promote" {
			peerPromotes++
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer peer.Close()

	standbyCalls := 0
	center := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/ha/standby" {
			standbyCalls++
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer center.Close()

	cfg := testConfig(t, center.URL)
	cfg.Role = RoleActive
	cfg.PeerURL = peer.URL
	s := newTestService(t, cfg)
	s.role = RoleActive

	req := httptest.NewRequest(http.MethodPost, "/switchover", nil)
	req.RemoteAddr = "127.0.0.1:5000"
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("switchover = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if peerPromotes != 1 {
		t.Errorf("对端 /promote 调用 %d 次, want 1", peerPromotes)
	}
	if got := s.CurrentRole(); got != RoleStandby {
		t.Errorf("切换后角色 = %s, want standby", got)
	}
	if standbyCalls != 1 {
		t.Errorf("center standby 调用 %d 次, want 1", standbyCalls)
	}
}

// 对端提升失败时必须保持 ACTIVE，不做半切换。
func TestSwitchoverKeepsActiveWhenPeerFails(t *testing.T) {
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer peer.Close()

	center := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer center.Close()

	cfg := testConfig(t, center.URL)
	cfg.Role = RoleActive
	cfg.PeerURL = peer.URL
	s := newTestService(t, cfg)
	s.role = RoleActive

	req := httptest.NewRequest(http.MethodPost, "/switchover", nil)
	req.RemoteAddr = "127.0.0.1:5000"
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("对端失败时 = %d, want 502", rec.Code)
	}
	if got := s.CurrentRole(); got != RoleActive {
		t.Errorf("角色 = %s, want active（不得半切换）", got)
	}
}

// 非对端/非回环来源不得触发切换。
func TestSwitchoverRejectsUntrustedSource(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1")
	cfg.Role = RoleActive
	s := newTestService(t, cfg)
	s.role = RoleActive

	req := httptest.NewRequest(http.MethodPost, "/switchover", nil)
	req.RemoteAddr = "203.0.113.9:5000"
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("外部来源 = %d, want 403", rec.Code)
	}
	if got := s.CurrentRole(); got != RoleActive {
		t.Errorf("角色被意外改变: %s", got)
	}
}

// 接受对端提升请求：执行 pg promote 并激活本机 center。
func TestPromoteActivatesLocalNode(t *testing.T) {
	activateCalls := 0
	center := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/ha/activate" {
			activateCalls++
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer center.Close()

	cfg := testConfig(t, center.URL)
	cfg.Role = RoleStandby
	s := newTestService(t, cfg)

	ran := ""
	s.runCommand = func(_ context.Context, cmdline string) (string, error) {
		ran = cmdline
		return "", nil
	}

	req := httptest.NewRequest(http.MethodPost, "/promote", nil)
	req.RemoteAddr = "127.0.0.1:5000"
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("promote = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if ran != "promote" {
		t.Errorf("执行命令 = %q, want promote", ran)
	}
	if got := s.CurrentRole(); got != RoleActive {
		t.Errorf("角色 = %s, want active", got)
	}
	if activateCalls != 1 {
		t.Errorf("center activate 调用 %d 次, want 1", activateCalls)
	}
}

// 备机启动时若本机 PG 仍是 Primary，配置了回退命令就执行一次（HA-008）。
func TestRecoverOldPrimaryRunsRewind(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1")
	cfg.Role = RoleStandby
	cfg.RewindCommand = "rewind"
	s := newTestService(t, cfg)

	s.queryRecovery = func(context.Context) (bool, error) { return false, nil } // 不在恢复模式 = 旧主
	ran := ""
	s.runCommand = func(_ context.Context, cmdline string) (string, error) {
		ran = cmdline
		return "", nil
	}

	s.recoverOldPrimary(context.Background())
	if ran != "rewind" {
		t.Errorf("回退命令 = %q, want rewind", ran)
	}

	// 正常备机（在恢复模式）不得执行回退。
	ran = ""
	s.queryRecovery = func(context.Context) (bool, error) { return true, nil }
	s.recoverOldPrimary(context.Background())
	if ran != "" {
		t.Errorf("正常备机不应执行回退，得到 %q", ran)
	}
}
