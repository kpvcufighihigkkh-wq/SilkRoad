package silkguard

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	_ "github.com/lib/pq"
)

// Heartbeat 是主备之间交换的心跳消息。
type Heartbeat struct {
	NodeID    string    `json:"node_id"`
	Role      string    `json:"role"`
	Timestamp time.Time `json:"timestamp"`
	// PostgresInRecovery 为 nil 表示本机未配置数据库监控。
	PostgresInRecovery *bool `json:"postgres_in_recovery,omitempty"`
	CenterHealthy      *bool `json:"center_healthy,omitempty"`
}

// Status 是服务状态快照。
type Status struct {
	NodeID        string    `json:"node_id"`
	Role          string    `json:"role"`
	PeerRole      string    `json:"peer_role,omitempty"`
	LastPeerSeen  time.Time `json:"last_peer_seen,omitempty"`
	StartedAt     time.Time `json:"started_at"`
	LastFailover  time.Time `json:"last_failover,omitempty"`
	FailoverCount int       `json:"failover_count"`
	LastError     string    `json:"last_error,omitempty"`
	Postgres      string    `json:"postgres,omitempty"`
}

// Service 是 SilkGuard 的核心：心跳、监控与提升流程。
type Service struct {
	cfg *Config

	// 可注入点（测试用）。
	now           func() time.Time
	runCommand    func(context.Context, string) (string, error)
	queryRecovery func(context.Context) (bool, error)

	http       *http.Client
	db         *sql.DB
	startedAt  time.Time
	cancel     context.CancelFunc
	httpServer *http.Server

	// switchMu 串行化计划内切换与被对端提升，避免两条路径同时切主。
	switchMu sync.Mutex

	mu            sync.RWMutex
	role          Role
	peerRole      Role
	seenPeer      bool
	lastPeerSeen  time.Time
	lastFailover  time.Time
	failoverCount int
	lastError     string
	promoting     bool
}

// New 创建服务。配置须已通过 Validate。
func New(cfg *Config) (*Service, error) {
	s := &Service{
		cfg:       cfg,
		now:       time.Now,
		http:      &http.Client{Timeout: 5 * time.Second},
		role:      cfg.Role,
		startedAt: time.Now(),
	}
	s.runCommand = runShellCommand

	if strings.TrimSpace(cfg.PostgresDSN) != "" {
		db, err := sql.Open("postgres", cfg.PostgresDSN)
		if err != nil {
			return nil, fmt.Errorf("打开 PostgreSQL 失败: %w", err)
		}
		s.db = db
	}

	s.httpServer = &http.Server{
		Addr:              cfg.Listen,
		Handler:           s.handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	return s, nil
}

// Start 启动 HTTP 服务与后台循环，阻塞到关闭。
func (s *Service) Start() error {
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel

	log.Printf("🛡️  SilkGuard 启动: node=%s role=%s listen=%s peer=%s",
		s.cfg.NodeID, s.role, s.cfg.Listen, s.cfg.PeerURL)
	if s.cfg.PromoteCommand == "" {
		log.Println("⚠️  未配置 PROMOTE_COMMAND：检测到对端故障时只记录严重告警，需人工提升")
	} else if s.db == nil {
		log.Println("⚠️  未配置 POSTGRES_DSN：提升后无法校验 PostgreSQL 是否已切主")
	}
	if s.cfg.RewindCommand == "" {
		log.Println("ℹ️  未配置 REWIND_COMMAND：旧主重加入时需要人工执行 pg_rewind")
	}

	// 旧主恢复协调（HA-008）：备机启动时若本机 PG 仍是 Primary，
	// 说明上次切换后原主尚未回退，直接加入会形成双主。
	s.recoverOldPrimary(ctx)

	// 启动时把本机角色同步给 center：备机默认 RW 会让边端误写到副本。
	go func() {
		if err := s.notifyCenter(ctx, s.role); err != nil {
			log.Printf("⚠️  启动时同步 center 模式失败（稍后由人工或切换流程纠正）: %v", err)
		}
	}()

	go s.heartbeatLoop(ctx)
	go s.monitorLoop(ctx)

	err := s.httpServer.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown 优雅关闭。
func (s *Service) Shutdown(ctx context.Context) error {
	if s.cancel != nil {
		s.cancel()
	}
	if s.db != nil {
		defer s.db.Close()
	}
	return s.httpServer.Shutdown(ctx)
}

// heartbeatLoop 周期性向对端发送心跳。
func (s *Service) heartbeatLoop(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.HeartbeatInterval)
	defer ticker.Stop()

	for {
		if err := s.sendHeartbeat(ctx); err != nil {
			// 发送失败不改变角色：对端是否失联由「是否收到对端心跳」判定，
			// 单向能发不能收正是需要识别的不对称故障。
			log.Printf("⚠️  心跳发送失败: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) sendHeartbeat(ctx context.Context) error {
	inRecovery := s.postgresInRecovery(ctx)
	centerHealthy := s.centerHealthy(ctx)

	hb := Heartbeat{
		NodeID:             s.cfg.NodeID,
		Role:               string(s.currentRole()),
		Timestamp:          s.now(),
		PostgresInRecovery: inRecovery,
		CenterHealthy:      centerHealthy,
	}
	body, err := json.Marshal(hb)
	if err != nil {
		return err
	}

	endpoint := strings.TrimRight(s.cfg.PeerURL, "/") + "/heartbeat"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("对端心跳返回 %d", resp.StatusCode)
	}
	return nil
}

// monitorLoop 周期性判定是否需要提升。
func (s *Service) monitorLoop(ctx context.Context) {
	interval := s.cfg.HeartbeatInterval / 2
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.Evaluate(ctx)
		}
	}
}

// Evaluate 执行一次故障判定；条件满足时提升本机（导出便于测试）。
func (s *Service) Evaluate(ctx context.Context) {
	s.mu.Lock()
	if s.role == RoleActive || s.promoting {
		s.mu.Unlock()
		return
	}
	seen := s.seenPeer
	last := s.lastPeerSeen
	s.mu.Unlock()

	now := s.now()
	// 从未收到对端心跳：可能是对端从未启动，也可能是配置写错。
	// 只有配置了对端 center 地址（可做二次确认）才允许继续，否则拒绝提升 ——
	// 误配一台「以为自己是备机」的机器不该把主库顶掉。
	overdue := false
	switch {
	case seen && now.Sub(last) > s.cfg.HeartbeatTimeout:
		overdue = true
	case !seen && now.Sub(s.startedAt) > s.cfg.HeartbeatTimeout && s.cfg.PeerCenterURL != "":
		log.Printf("⚠️  启动以来从未收到对端心跳，且对端 center 不可确认，按失联处理")
		overdue = true
	}
	if !overdue {
		return
	}

	// 二次确认对端 center：对端若仍能提供 /health 200，说明只是 SilkGuard
	// 失联/网络分区，此时提升会造成双主。
	if s.cfg.PeerCenterURL != "" && s.peerCenterHealthy(ctx) {
		log.Printf("⚠️  对端 SilkGuard 心跳超时，但对端 center 仍健康，暂不提升")
		s.setError("对端 center 仍健康，拒绝提升")
		return
	}

	// 本机数据库健康与复制延迟。
	if s.db != nil {
		inRecovery, err := s.inRecovery(ctx)
		if err != nil {
			log.Printf("⚠️  本机 PostgreSQL 不可用，无法提升: %v", err)
			s.setError("本机 PostgreSQL 不可用: " + err.Error())
			return
		}
		if lag, ok := s.replicationLag(ctx); ok && lag > s.cfg.MaxLagBytes {
			log.Printf("⚠️  复制延迟 %d 字节超过上限 %d，暂不提升", lag, s.cfg.MaxLagBytes)
			s.setError(fmt.Sprintf("复制延迟 %d 字节超过上限", lag))
			return
		}
		if !inRecovery {
			log.Println("ℹ️  本机 PostgreSQL 已不在恢复模式（可能已人工提升），继续切换 center")
		}
	}

	if s.cfg.PromoteCommand == "" {
		log.Printf("🚨 检测到对端故障，但未配置 PROMOTE_COMMAND：请人工提升并激活 center")
		s.setError("检测到对端故障，未配置 PROMOTE_COMMAND")
		return
	}

	s.mu.Lock()
	s.promoting = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.promoting = false
		s.mu.Unlock()
	}()

	log.Println("🔄 对端失联，开始故障切换")

	// 隔离对端（可选）。失败不阻断：对端可能已经彻底宕机，SSH 自然失败。
	if s.cfg.FencingCommand != "" {
		cmdCtx, cancel := context.WithTimeout(ctx, s.cfg.FencingTimeout)
		out, err := s.runCommand(cmdCtx, s.cfg.FencingCommand)
		cancel()
		if err != nil {
			log.Printf("⚠️  隔离对端失败（继续切换）: %v %s", err, strings.TrimSpace(out))
		} else {
			log.Printf("🔒 对端已隔离: %s", strings.TrimSpace(out))
		}
	}

	if err := s.promotePostgres(ctx); err != nil {
		log.Printf("🚨 PostgreSQL 提升失败: %v", err)
		s.setError("PostgreSQL 提升失败: " + err.Error())
		return
	}

	if err := s.notifyCenter(ctx, RoleActive); err != nil {
		log.Printf("🚨 激活本机 center 失败: %v", err)
		s.setError("激活 center 失败: " + err.Error())
		return
	}

	s.mu.Lock()
	s.role = RoleActive
	s.lastFailover = s.now()
	s.failoverCount++
	s.lastError = ""
	s.mu.Unlock()

	log.Printf("✅ 故障切换完成：本机已提升为 ACTIVE（第 %d 次）", s.failoverCount)
}

// promotePostgres 执行升级命令并轮询确认完成。
func (s *Service) promotePostgres(ctx context.Context) error {
	if s.db != nil {
		inRecovery, err := s.inRecovery(ctx)
		if err == nil && !inRecovery {
			log.Println("ℹ️  PostgreSQL 已是 Primary，跳过 pg promote")
			return nil
		}
	}

	log.Printf("⬆️  执行提升命令: %s", s.cfg.PromoteCommand)
	cmdCtx, cancel := context.WithTimeout(ctx, s.cfg.PromoteTimeout)
	out, err := s.runCommand(cmdCtx, s.cfg.PromoteCommand)
	cancel()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(out))
	}
	if s.db == nil {
		return nil
	}

	deadline := s.now().Add(s.cfg.PromoteTimeout)
	for s.now().Before(deadline) {
		inRecovery, err := s.inRecovery(ctx)
		if err == nil && !inRecovery {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return errors.New("等待 PostgreSQL 退出恢复模式超时")
}

// notifyCenter 调用 center 的内部 HA 接口切换读写模式。
func (s *Service) notifyCenter(ctx context.Context, role Role) error {
	path := s.cfg.CenterActivatePath
	if role == RoleStandby {
		path = s.cfg.CenterStandbyPath
	}
	endpoint := strings.TrimRight(s.cfg.CenterURL, "/") + path

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("center 返回 %d", resp.StatusCode)
	}
	return nil
}

func (s *Service) centerHealthy(ctx context.Context) *bool {
	endpoint := strings.TrimRight(s.cfg.CenterURL, "/") + s.cfg.CenterHealthPath
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil
	}
	resp, err := s.http.Do(req)
	if err != nil {
		v := false
		return &v
	}
	defer resp.Body.Close()
	v := resp.StatusCode == http.StatusOK
	return &v
}

func (s *Service) peerCenterHealthy(ctx context.Context) bool {
	endpoint := strings.TrimRight(s.cfg.PeerCenterURL, "/") + s.cfg.CenterHealthPath
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// pgInRecovery 返回本机 PG 是否处于恢复模式；未配置数据库时返回 nil。
func (s *Service) postgresInRecovery(ctx context.Context) *bool {
	if s.db == nil {
		return nil
	}
	inRecovery, err := s.inRecovery(ctx)
	if err != nil {
		return nil
	}
	return &inRecovery
}

func (s *Service) queryInRecovery(ctx context.Context) (bool, error) {
	if s.db == nil {
		return false, errors.New("未配置 POSTGRES_DSN")
	}
	queryCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	var inRecovery bool
	if err := s.db.QueryRowContext(queryCtx, "SELECT pg_is_in_recovery()").Scan(&inRecovery); err != nil {
		return false, err
	}
	return inRecovery, nil
}

// inRecovery 优先使用注入的查询函数（测试），否则查本机数据库。
func (s *Service) inRecovery(ctx context.Context) (bool, error) {
	if s.queryRecovery != nil {
		return s.queryRecovery(ctx)
	}
	return s.queryInRecovery(ctx)
}

// recoverOldPrimary 协调旧主重加入（HA-008）。
//
// 备机启动时若本机 PostgreSQL 仍是 Primary，说明上次故障转移后原主
// 没有回退；直接以备机身份提供服务会形成双主。配置了 REWIND_COMMAND
// （通常是 pg_rewind）就自动执行一次，否则明确要求人工处理。
func (s *Service) recoverOldPrimary(ctx context.Context) {
	if s.cfg.Role != RoleStandby || (s.db == nil && s.queryRecovery == nil) {
		return
	}
	inRec, err := s.inRecovery(ctx)
	if err != nil {
		log.Printf("⚠️  旧主状态检查失败: %v", err)
		return
	}
	if inRec {
		return
	}

	log.Println("🚨 本机配置为 STANDBY，但 PostgreSQL 仍是 Primary（上次切换后未回退）")
	if strings.TrimSpace(s.cfg.RewindCommand) == "" {
		log.Println("🚨 未配置 REWIND_COMMAND：请人工执行 pg_rewind 并重启，否则会形成双主")
		return
	}

	cmdCtx, cancel := context.WithTimeout(ctx, s.cfg.RewindTimeout)
	defer cancel()
	out, err := s.runCommand(cmdCtx, s.cfg.RewindCommand)
	if err != nil {
		log.Printf("🚨 回退命令失败: %v %s", err, strings.TrimSpace(out))
		return
	}
	log.Printf("↩️  回退命令已执行（%s）: %s", s.cfg.NodeID, strings.TrimSpace(out))
}

// replicationLag 执行配置的延迟查询；未配置或查询失败时返回 (0,false)。
func (s *Service) replicationLag(ctx context.Context) (int64, bool) {
	if s.db == nil || strings.TrimSpace(s.cfg.ReplicationLagQuery) == "" {
		return 0, false
	}
	queryCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	var lag int64
	if err := s.db.QueryRowContext(queryCtx, s.cfg.ReplicationLagQuery).Scan(&lag); err != nil {
		log.Printf("⚠️  复制延迟查询失败: %v", err)
		return 0, false
	}
	return lag, true
}

// handleHeartbeat 接收对端心跳。
func (s *Service) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	var hb Heartbeat
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&hb); err != nil {
		http.Error(w, "invalid heartbeat", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	s.seenPeer = true
	s.lastPeerSeen = s.now()
	s.peerRole = Role(strings.ToLower(hb.Role))
	localRole := s.role
	s.mu.Unlock()

	// 双方同时自称 ACTIVE 是最危险的状态：必须显眼记录，交由人工/隔离处理。
	if localRole == RoleActive && hb.Role == string(RoleActive) {
		log.Printf("🚨 脑裂警告：本机与 %s 同时处于 ACTIVE", hb.NodeID)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"received":   true,
		"my_role":    string(localRole),
		"my_node_id": s.cfg.NodeID,
		"timestamp":  s.now(),
	})
}

// handleHealth 供负载均衡与对端确认使用：数据库不可达时返回 503。
func (s *Service) handleHealth(w http.ResponseWriter, r *http.Request) {
	status := s.Snapshot()
	healthy := true
	if s.db != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		_, err := s.inRecovery(ctx)
		cancel()
		if err != nil {
			healthy = false
			status.Postgres = "unavailable"
		} else {
			status.Postgres = "ok"
		}
	} else {
		status.Postgres = "not_configured"
	}

	code := http.StatusOK
	state := "ok"
	if !healthy {
		code = http.StatusServiceUnavailable
		state = "unavailable"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": state,
		"mode":   strings.ToUpper(string(status.Role)),
		"data":   status,
	})
}

func (s *Service) handleStatus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.Snapshot())
}

// trustedControlSource 只接受本机回环或对端主机发起的控制请求。
//
// /switchover 与 /promote 会改变主备角色，不能对任意来源开放；
// SilkGuard 没有独立的认证体系，用来源 IP 作为最小可行约束。
func (s *Service) trustedControlSource(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}

	u, err := url.Parse(strings.TrimSpace(s.cfg.PeerURL))
	if err != nil || u.Hostname() == "" {
		return false
	}
	peerHost := u.Hostname()
	if peerIP := net.ParseIP(peerHost); peerIP != nil {
		return peerIP.Equal(ip)
	}
	// 对端写成主机名时尽力解析；解析失败按不可信处理（fail closed）。
	ips, err := net.LookupIP(peerHost)
	if err != nil {
		return false
	}
	for _, candidate := range ips {
		if candidate.Equal(ip) {
			return true
		}
	}
	return false
}

// handleSwitchover 执行计划内切换（HA-011）：请求对端提升，本机降为备机。
//
// 只在本地 ACTIVE 时可用；对端提升失败则保持 ACTIVE，不做半切换 ——
// 两边都停下来比维持现状更难恢复。
func (s *Service) handleSwitchover(w http.ResponseWriter, r *http.Request) {
	if !s.trustedControlSource(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	s.switchMu.Lock()
	defer s.switchMu.Unlock()

	if s.currentRole() != RoleActive {
		http.Error(w, "本机不是 ACTIVE，无需切换", http.StatusConflict)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.PromoteTimeout+10*time.Second)
	defer cancel()

	if err := s.promotePeer(ctx); err != nil {
		log.Printf("🚨 计划内切换失败，本机保持 ACTIVE: %v", err)
		http.Error(w, "对端提升失败: "+err.Error(), http.StatusBadGateway)
		return
	}

	s.mu.Lock()
	s.role = RoleStandby
	s.mu.Unlock()

	if err := s.notifyCenter(ctx, RoleStandby); err != nil {
		log.Printf("⚠️  计划内切换后本机 center 降为 RO 失败: %v", err)
	}
	log.Printf("🔁 计划内切换完成：对端已提升，本机降为 STANDBY")
	writeJSON(w, http.StatusOK, map[string]any{"role": string(RoleStandby), "peer": "promoted"})
}

// handlePromote 接受对端的提升请求（HA-011）。
func (s *Service) handlePromote(w http.ResponseWriter, r *http.Request) {
	if !s.trustedControlSource(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	s.switchMu.Lock()
	defer s.switchMu.Unlock()

	if s.currentRole() == RoleActive {
		writeJSON(w, http.StatusOK, map[string]any{"role": string(RoleActive), "already": true})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.PromoteTimeout+10*time.Second)
	defer cancel()

	if err := s.promotePostgres(ctx); err != nil {
		log.Printf("🚨 被对端要求提升，但 PostgreSQL 提升失败: %v", err)
		http.Error(w, "PostgreSQL 提升失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := s.notifyCenter(ctx, RoleActive); err != nil {
		log.Printf("🚨 被对端要求提升，但激活本机 center 失败: %v", err)
		http.Error(w, "激活 center 失败: "+err.Error(), http.StatusInternalServerError)
		return
	}

	s.mu.Lock()
	s.role = RoleActive
	s.lastFailover = s.now()
	s.mu.Unlock()

	log.Println("✅ 被对端提升为 ACTIVE（计划内切换）")
	writeJSON(w, http.StatusOK, map[string]any{"role": string(RoleActive)})
}

// promotePeer 请求对端执行提升。
func (s *Service) promotePeer(ctx context.Context) error {
	endpoint := strings.TrimRight(s.cfg.PeerURL, "/") + "/promote"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body := make([]byte, 200)
		n, _ := resp.Body.Read(body)
		return fmt.Errorf("对端返回 %d: %s", resp.StatusCode, strings.TrimSpace(string(body[:n])))
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func (s *Service) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/status", s.handleStatus)
	mux.HandleFunc("/heartbeat", s.handleHeartbeat)
	mux.HandleFunc("/switchover", s.handleSwitchover)
	mux.HandleFunc("/promote", s.handlePromote)
	return mux
}

// Snapshot 返回当前状态。
func (s *Service) Snapshot() Status {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return Status{
		NodeID:        s.cfg.NodeID,
		Role:          string(s.role),
		PeerRole:      string(s.peerRole),
		LastPeerSeen:  s.lastPeerSeen,
		StartedAt:     s.startedAt,
		LastFailover:  s.lastFailover,
		FailoverCount: s.failoverCount,
		LastError:     s.lastError,
	}
}

// CurrentRole 返回当前角色（供测试与调用方）。
func (s *Service) CurrentRole() Role {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.role
}

func (s *Service) currentRole() Role {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.role
}

func (s *Service) setError(msg string) {
	s.mu.Lock()
	s.lastError = msg
	s.mu.Unlock()
}

// runShellCommand 通过 shell 执行配置的命令（支持带参数与管道）。
func runShellCommand(ctx context.Context, cmdline string) (string, error) {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd", "/C", cmdline)
	} else {
		cmd = exec.CommandContext(ctx, "/bin/sh", "-c", cmdline)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}
