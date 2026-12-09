package service

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/edge"
	"github.com/yourusername/igh-silkroad/internal/database/ent/edgerelease"
	"github.com/yourusername/igh-silkroad/internal/database/ent/edgeupdateevent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/edgeupdatetask"
)

// MaxReleaseUploadSize 是单个版本包的大小上限（512 MiB）。
//
// 包体是二进制程序，实际在几十 MiB 量级；上限存在的意义是让畸形/恶意
// 上传在写盘前就被拒绝，而不是把磁盘写满。
const MaxReleaseUploadSize = 512 << 20

// semverPattern 只接受严格的 主.次.修订 三段数字（CTR-088）。
//
// 不引入预发布/构建元数据：现场升级只看三段版本号，带后缀的版本会让人
// 无法判断谁更新；需要灰度时用「下发目标边端」而不是版本后缀表达。
var semverPattern = regexp.MustCompile(`^(\d{1,9})\.(\d{1,9})\.(\d{1,9})$`)

// semver 是解析后的三段版本号，用于比较。
type semver [3]int64

func parseSemver(raw string) (semver, error) {
	var v semver
	m := semverPattern.FindStringSubmatch(strings.TrimSpace(raw))
	if m == nil {
		return v, fmt.Errorf("版本号 %q 不是合法的语义化版本（示例 1.2.3）", raw)
	}
	for i := 0; i < 3; i++ {
		n, err := strconv.ParseInt(m[i+1], 10, 64)
		if err != nil {
			return v, fmt.Errorf("版本号 %q 数值越界", raw)
		}
		v[i] = n
	}
	return v, nil
}

func (v semver) less(o semver) bool {
	for i := 0; i < 3; i++ {
		if v[i] != o[i] {
			return v[i] < o[i]
		}
	}
	return false
}

// OTAService 边端更新包与下发任务（ADR-22 / CTR-080 ~ CTR-090）。
//
// 职责边界：
//   - Center 保存版本包元数据与文件本体，按版本隔离目录；
//   - Center 为每台目标边端建一条任务，状态由边端上报推进；
//   - Center **不执行**安装，安装命令只存在于边端的 OTA_HOOK。
type OTAService struct {
	client  *ent.Client
	dir     string
	publish func(eventType string, data any)
}

// NewOTAService 创建 OTA 服务。dir 是版本包根目录。
func NewOTAService(client *ent.Client, dir string) *OTAService {
	return &OTAService{client: client, dir: dir}
}

// SetPublisher 注入实时推送回调（CTR-082）。
func (s *OTAService) SetPublisher(publish func(eventType string, data any)) {
	s.publish = publish
}

// OTAReleaseResponse 是一个版本包的响应体。
type OTAReleaseResponse struct {
	ID        string    `json:"id"`
	Version   string    `json:"version"`
	FileName  string    `json:"file_name"`
	Size      int64     `json:"size"`
	SHA256    string    `json:"sha256"`
	Signature string    `json:"signature,omitempty"`
	Notes     string    `json:"notes,omitempty"`
	CreatedBy string    `json:"created_by,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	TaskCount int       `json:"task_count"`
}

// OTAUploadInput 是上传版本包的输入。
type OTAUploadInput struct {
	Version  string
	FileName string
	// Signature 是发布方对包 SHA256 的 Ed25519 签名（base64，可选）。
	Signature string
	Notes     string
	CreatedBy string
	Reader    io.Reader
}

// UploadRelease 保存版本包：流式落临时文件、服务端计算 SHA256，
// 校验版本唯一且递增后移动到 OTA_DIR/<version>/。
//
// 哈希必须由服务端对收到的字节计算，不采信客户端声明（CTR-087）：
// 客户端声明只会在包损坏时给出错误的「校验通过」。
func (s *OTAService) UploadRelease(ctx context.Context, in OTAUploadInput) (*OTAReleaseResponse, error) {
	version := strings.TrimSpace(in.Version)
	if _, err := parseSemver(version); err != nil {
		return nil, &ServiceError{Code: 10001, Message: err.Error()}
	}
	fileName := strings.TrimSpace(in.FileName)
	if fileName == "" || fileName != filepath.Base(fileName) || fileName == "." || fileName == ".." {
		return nil, &ServiceError{Code: 10001, Message: "文件名非法"}
	}

	// 签名可选：发布方对包 SHA256（原始 32 字节摘要）做 Ed25519 签名。
	// 中心只校验格式并存下发，私钥不进入本服务。
	signature := strings.TrimSpace(in.Signature)
	if signature != "" {
		raw, err := base64.StdEncoding.DecodeString(signature)
		if err != nil || len(raw) != ed25519.SignatureSize {
			return nil, &ServiceError{Code: 10001,
				Message: "签名必须是 base64 编码的 Ed25519 签名（64 字节）"}
		}
		signature = base64.StdEncoding.EncodeToString(raw)
	}

	// 版本号全局唯一且单调递增（CTR-088）：允许回退会让现场无法判断
	// 「新上传的是不是更新」，滚动升级也就失去方向。
	existing, err := s.client.EdgeRelease.Query().All(ctx)
	if err != nil {
		return nil, err
	}
	newVer, _ := parseSemver(version)
	var maxVer semver
	haveMax := false
	for _, r := range existing {
		if r.Version == version {
			return nil, &ServiceError{Code: 40002, Message: "版本号已存在：" + version}
		}
		v, perr := parseSemver(r.Version)
		if perr != nil {
			// 历史脏数据不阻塞新上传，但要让运维看见。
			log.Printf("⚠️  OTA 版本行 %s 的版本号无法解析：%q", r.ID, r.Version)
			continue
		}
		if !haveMax || maxVer.less(v) {
			maxVer, haveMax = v, true
		}
	}
	if haveMax && !maxVer.less(newVer) {
		return nil, &ServiceError{Code: 10001, Message: fmt.Sprintf("版本号必须大于当前最新版本（%d.%d.%d）",
			maxVer[0], maxVer[1], maxVer[2])}
	}

	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建 OTA 目录失败: %w", err)
	}
	tmp, err := os.CreateTemp(s.dir, ".upload-*")
	if err != nil {
		return nil, fmt.Errorf("创建临时文件失败: %w", err)
	}
	tmpPath := tmp.Name()
	// 任一步失败都要清理临时文件；成功 rename 后 remove 无副作用。
	defer os.Remove(tmpPath)

	hasher := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, hasher), io.LimitReader(in.Reader, MaxReleaseUploadSize+1))
	closeErr := tmp.Close()
	if err != nil {
		return nil, fmt.Errorf("写入版本包失败: %w", err)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("关闭版本包失败: %w", closeErr)
	}
	if n > MaxReleaseUploadSize {
		return nil, &ServiceError{Code: 10001, Message: fmt.Sprintf("版本包超过 %d MiB 上限", MaxReleaseUploadSize>>20)}
	}
	if n == 0 {
		return nil, &ServiceError{Code: 10001, Message: "版本包为空"}
	}

	destDir := filepath.Join(s.dir, version)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建版本目录失败: %w", err)
	}
	dest := filepath.Join(destDir, fileName)
	if err := os.Rename(tmpPath, dest); err != nil {
		return nil, fmt.Errorf("保存版本包失败: %w", err)
	}

	row, err := s.client.EdgeRelease.Create().
		SetVersion(version).
		SetFileName(fileName).
		SetSize(n).
		SetSha256(hex.EncodeToString(hasher.Sum(nil))).
		SetNillableSignature(nilIfEmpty(signature)).
		SetNotes(strings.TrimSpace(in.Notes)).
		SetCreatedBy(strings.TrimSpace(in.CreatedBy)).
		Save(ctx)
	if err != nil {
		// 库写失败时把文件删掉：留下一个没有元数据的包只会误导运维。
		if rmErr := os.Remove(dest); rmErr != nil {
			log.Printf("⚠️  清理未登记版本包失败 %s: %v", dest, rmErr)
		}
		return nil, err
	}

	log.Printf("📦 OTA 版本已上传: %s (%d bytes, sha256=%s)", version, n, row.Sha256)
	return toOTAReleaseResponse(row, 0), nil
}

// ListReleases 按创建时间倒序返回版本包，附带下发任务数。
func (s *OTAService) ListReleases(ctx context.Context) ([]*OTAReleaseResponse, error) {
	rows, err := s.client.EdgeRelease.Query().
		Order(ent.Desc(edgerelease.FieldCreatedAt)).
		Limit(200).
		All(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]*OTAReleaseResponse, 0, len(rows))
	for _, r := range rows {
		count, err := s.client.EdgeUpdateTask.Query().
			Where(edgeupdatetask.HasReleaseWith(edgerelease.IDEQ(r.ID))).
			Count(ctx)
		if err != nil {
			return nil, err
		}
		out = append(out, toOTAReleaseResponse(r, count))
	}
	return out, nil
}

// OTATaskResponse 是一条下发任务的响应体。
type OTATaskResponse struct {
	ID            string    `json:"id"`
	ReleaseID     string    `json:"release_id"`
	Version       string    `json:"version"`
	EdgeCode      string    `json:"edge_code"`
	TargetVersion string    `json:"target_version"`
	Status        string    `json:"status"`
	Forced        bool      `json:"forced"`
	Message       string    `json:"message,omitempty"`
	CreatedBy     string    `json:"created_by,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// CreateTasksRequest 是创建下发任务的输入。
type CreateTasksRequest struct {
	ReleaseID string
	// EdgeCodes 为空表示全部已注册边端。
	EdgeCodes []string
	Forced    bool
	CreatedBy string
}

// CreateUpdateTasks 为一个版本包创建下发任务（CTR-081 / CTR-083）。
//
// 幂等：同一 边端+版本包 已有未结束任务时跳过，不重复建行。
// forced=true 允许目标边端在版本比较中降级执行（回滚场景）。
func (s *OTAService) CreateUpdateTasks(ctx context.Context, req CreateTasksRequest) ([]*OTATaskResponse, error) {
	releaseID, err := uuid.Parse(strings.TrimSpace(req.ReleaseID))
	if err != nil {
		return nil, &ServiceError{Code: 10001, Message: "无效的版本包ID"}
	}
	release, err := s.client.EdgeRelease.Get(ctx, releaseID)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, ErrOTAReleaseNotFound
		}
		return nil, err
	}

	codes, err := s.resolveTargetEdges(ctx, req.EdgeCodes)
	if err != nil {
		return nil, err
	}
	if len(codes) == 0 {
		return nil, &ServiceError{Code: 10001, Message: "没有可下发的边端"}
	}

	activeStatuses := []edgeupdatetask.Status{
		edgeupdatetask.StatusPending,
		edgeupdatetask.StatusDownloading,
		edgeupdatetask.StatusDownloaded,
		edgeupdatetask.StatusInstalling,
	}

	out := make([]*OTATaskResponse, 0, len(codes))
	for _, code := range codes {
		exists, err := s.client.EdgeUpdateTask.Query().
			Where(
				edgeupdatetask.EdgeCodeEQ(code),
				edgeupdatetask.ReleaseIDEQ(releaseID),
				edgeupdatetask.StatusIn(activeStatuses...),
			).
			Exist(ctx)
		if err != nil {
			return nil, err
		}
		if exists {
			continue
		}

		row, err := s.client.EdgeUpdateTask.Create().
			SetReleaseID(releaseID).
			SetEdgeCode(code).
			SetTargetVersion(release.Version).
			SetForced(req.Forced).
			SetCreatedBy(strings.TrimSpace(req.CreatedBy)).
			Save(ctx)
		if err != nil {
			return nil, err
		}
		// 历史轨迹从创建开始记录（CTR-086）。
		s.appendEvent(ctx, row, "", string(edgeupdatetask.StatusPending), "任务创建")
		out = append(out, toOTATaskResponse(row))
	}

	if len(out) > 0 {
		s.publishEvent("ota.update", map[string]any{
			"release_id": release.ID.String(),
			"version":    release.Version,
			"forced":     req.Forced,
			"edge_codes": codes,
		})
	}
	return out, nil
}

// resolveTargetEdges 校验显式给出的边端编码；为空时取全部已注册边端。
func (s *OTAService) resolveTargetEdges(ctx context.Context, raw []string) ([]string, error) {
	seen := make(map[string]bool, len(raw))
	codes := make([]string, 0, len(raw))
	for _, item := range raw {
		code := strings.TrimSpace(item)
		if code == "" || seen[code] {
			continue
		}
		seen[code] = true
		codes = append(codes, code)
	}

	if len(codes) == 0 {
		rows, err := s.client.Edge.Query().Order(ent.Asc(edge.FieldEdgeCode)).All(ctx)
		if err != nil {
			return nil, err
		}
		codes = make([]string, 0, len(rows))
		for _, r := range rows {
			codes = append(codes, r.EdgeCode)
		}
		return codes, nil
	}

	for _, code := range codes {
		exists, err := s.client.Edge.Query().Where(edge.EdgeCodeEQ(code)).Exist(ctx)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, &ServiceError{Code: 40001, Message: "边端不存在：" + code}
		}
	}
	return codes, nil
}

// OTAUpdateInfo 是边端 check 接口的下发描述。
type OTAUpdateInfo struct {
	TaskID       string `json:"task_id"`
	Version      string `json:"version"`
	FileName     string `json:"file_name"`
	Size         int64  `json:"size"`
	SHA256       string `json:"sha256"`
	Signature    string `json:"signature,omitempty"`
	Notes        string `json:"notes,omitempty"`
	Forced       bool   `json:"forced"`
	DownloadPath string `json:"download_path"`
}

// CheckUpdate 返回该边端当前应执行的更新；没有待办或版本已不更新时返回 nil。
//
// 版本比较是第二道闸：即使任务还在 pending，目标版本不比当前新且未强制
// 时也不下发 —— 重复创建的任务、已手工升级的边端都不该被「降级重装」。
func (s *OTAService) CheckUpdate(ctx context.Context, edgeCode, currentVersion string) (*OTAUpdateInfo, error) {
	task, err := s.client.EdgeUpdateTask.Query().
		Where(
			edgeupdatetask.EdgeCodeEQ(edgeCode),
			edgeupdatetask.StatusIn(edgeupdatetask.StatusPending, edgeupdatetask.StatusDownloading),
		).
		Order(ent.Desc(edgeupdatetask.FieldCreatedAt)).
		First(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}

	release, err := s.client.EdgeRelease.Get(ctx, task.ReleaseID)
	if err != nil {
		return nil, err
	}

	if !task.Forced && strings.TrimSpace(currentVersion) != "" {
		cur, curErr := parseSemver(currentVersion)
		target, tgtErr := parseSemver(task.TargetVersion)
		if curErr == nil && tgtErr == nil && !cur.less(target) {
			// 已是最新（或更新）：任务保留，不再推送。
			return nil, nil
		}
	}

	return &OTAUpdateInfo{
		TaskID:       task.ID.String(),
		Version:      release.Version,
		FileName:     release.FileName,
		Size:         release.Size,
		SHA256:       release.Sha256,
		Signature:    release.Signature,
		Notes:        release.Notes,
		Forced:       task.Forced,
		DownloadPath: fmt.Sprintf("/v1/edges/%s/ota/download/%s", url.PathEscape(edgeCode), url.PathEscape(release.Version)),
	}, nil
}

// OpenReleaseForEdge 返回该边端被授权下载的版本包路径。
//
// 授权条件是存在一条未取消的下发任务：不能让任何已注册设备随意拉取
// 全部历史版本包。任务即使已 failed 也允许重下，便于现场重试。
func (s *OTAService) OpenReleaseForEdge(ctx context.Context, edgeCode, version string) (*ent.EdgeRelease, string, error) {
	release, err := s.client.EdgeRelease.Query().
		Where(edgerelease.VersionEQ(version)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, "", ErrOTAReleaseNotFound
		}
		return nil, "", err
	}

	authorized, err := s.client.EdgeUpdateTask.Query().
		Where(
			edgeupdatetask.EdgeCodeEQ(edgeCode),
			edgeupdatetask.ReleaseIDEQ(release.ID),
			edgeupdatetask.StatusNotIn(edgeupdatetask.StatusCancelled),
		).
		Exist(ctx)
	if err != nil {
		return nil, "", err
	}
	if !authorized {
		return nil, "", ErrOTAReleaseForbidden
	}

	path := filepath.Join(s.dir, release.Version, release.FileName)
	if _, err := os.Stat(path); err != nil {
		return nil, "", fmt.Errorf("版本包文件不可用: %w", err)
	}
	return release, path, nil
}

// ReportTaskStatus 由边端上报任务状态（CTR-086）。
//
// 状态机单向推进；非法迁移返回冲突而不是静默接受 —— 若把 installed
// 当成任意状态写入，「已升级」就不再是可信事实。
func (s *OTAService) ReportTaskStatus(ctx context.Context, taskID, edgeCode, status, message string) (*OTATaskResponse, error) {
	id, err := uuid.Parse(strings.TrimSpace(taskID))
	if err != nil {
		return nil, &ServiceError{Code: 10001, Message: "无效的任务ID"}
	}
	task, err := s.client.EdgeUpdateTask.Get(ctx, id)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, ErrOTATaskNotFound
		}
		return nil, err
	}
	if task.EdgeCode != edgeCode {
		return nil, ErrOTATaskForbidden
	}

	next := edgeupdatetask.Status(strings.TrimSpace(status))
	if err := edgeupdatetask.StatusValidator(next); err != nil {
		return nil, &ServiceError{Code: 10001, Message: "无效的任务状态：" + status}
	}
	if !otaTaskTransitionAllowed(task.Status, next) {
		return nil, &ServiceError{Code: 40003,
			Message: fmt.Sprintf("任务状态不能从 %s 变为 %s", task.Status, next)}
	}

	builder := s.client.EdgeUpdateTask.UpdateOneID(id).SetStatus(next)
	if msg := strings.TrimSpace(message); msg != "" {
		builder.SetMessage(truncateServiceText(msg, 500))
	}
	row, err := builder.Save(ctx)
	if err != nil {
		return nil, err
	}
	// 迁移轨迹只追加：任务表保留当前状态，本表回答「什么时候变成这样」。
	s.appendEvent(ctx, row, string(task.Status), string(next), truncateServiceText(strings.TrimSpace(message), 500))

	// 安装完成即视为边端已运行目标版本，顺手刷新设备版本，
	// 免得「任务已安装」与「设备列表版本」长期不一致。
	if next == edgeupdatetask.StatusInstalled {
		if _, err := s.client.Edge.Update().
			Where(edge.EdgeCodeEQ(row.EdgeCode)).
			SetVersion(row.TargetVersion).
			Save(ctx); err != nil {
			log.Printf("⚠️  更新设备版本失败 %s: %v", row.EdgeCode, err)
		}
		s.publishEvent("ota.task", map[string]any{
			"task_id":   row.ID.String(),
			"edge_code": row.EdgeCode,
			"status":    string(row.Status),
			"version":   row.TargetVersion,
		})
	}

	return toOTATaskResponse(row), nil
}

// OTATaskEventResponse 是一条状态迁移记录（CTR-086）。
type OTATaskEventResponse struct {
	ID         string    `json:"id"`
	TaskID     string    `json:"task_id"`
	FromStatus string    `json:"from_status,omitempty"`
	ToStatus   string    `json:"to_status"`
	Message    string    `json:"message,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// appendEvent 追加一条迁移记录。写失败只记日志：
// 历史是审计增强，不能因为它让状态上报整体失败（那会让任务卡在原地）。
func (s *OTAService) appendEvent(ctx context.Context, task *ent.EdgeUpdateTask, from, to, message string) {
	if task == nil {
		return
	}
	_, err := s.client.EdgeUpdateEvent.Create().
		SetTaskID(task.ID).
		SetEdgeCode(task.EdgeCode).
		SetNillableFromStatus(nilIfEmpty(from)).
		SetToStatus(to).
		SetMessage(message).
		Save(ctx)
	if err != nil {
		log.Printf("⚠️  写更新任务历史失败 task=%s: %v", task.ID, err)
	}
}

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// ListTaskEvents 返回任务的完整状态轨迹（按时间正序）。
func (s *OTAService) ListTaskEvents(ctx context.Context, taskID string) ([]*OTATaskEventResponse, error) {
	id, err := uuid.Parse(strings.TrimSpace(taskID))
	if err != nil {
		return nil, &ServiceError{Code: 10001, Message: "无效的任务ID"}
	}
	if _, err := s.client.EdgeUpdateTask.Get(ctx, id); err != nil {
		if ent.IsNotFound(err) {
			return nil, ErrOTATaskNotFound
		}
		return nil, err
	}

	rows, err := s.client.EdgeUpdateEvent.Query().
		Where(edgeupdateevent.TaskIDEQ(id)).
		Order(ent.Asc(edgeupdateevent.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]*OTATaskEventResponse, 0, len(rows))
	for _, r := range rows {
		out = append(out, &OTATaskEventResponse{
			ID:         r.ID.String(),
			TaskID:     r.TaskID.String(),
			FromStatus: r.FromStatus,
			ToStatus:   r.ToStatus,
			Message:    r.Message,
			CreatedAt:  r.CreatedAt,
		})
	}
	return out, nil
}

var otaTaskTransitions = map[edgeupdatetask.Status]map[edgeupdatetask.Status]bool{
	edgeupdatetask.StatusPending: {
		edgeupdatetask.StatusDownloading: true,
		edgeupdatetask.StatusFailed:      true,
		edgeupdatetask.StatusCancelled:   true,
	},
	edgeupdatetask.StatusDownloading: {
		edgeupdatetask.StatusDownloaded: true,
		edgeupdatetask.StatusFailed:     true,
		edgeupdatetask.StatusCancelled:  true,
	},
	edgeupdatetask.StatusDownloaded: {
		edgeupdatetask.StatusInstalling: true,
		edgeupdatetask.StatusFailed:     true,
		edgeupdatetask.StatusCancelled:  true,
	},
	edgeupdatetask.StatusInstalling: {
		edgeupdatetask.StatusInstalled: true,
		edgeupdatetask.StatusFailed:    true,
		edgeupdatetask.StatusCancelled: true,
	},
}

func otaTaskTransitionAllowed(from, to edgeupdatetask.Status) bool {
	if from == to {
		// 重复上报（如网络重试）按幂等处理。
		return true
	}
	return otaTaskTransitions[from][to]
}

// OTATaskFilter 是任务查询条件。
type OTATaskFilter struct {
	ReleaseID string
	EdgeCode  string
	Status    string
	Limit     int
}

// ListTasks 按创建时间倒序查询下发任务。
func (s *OTAService) ListTasks(ctx context.Context, f OTATaskFilter) ([]*OTATaskResponse, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}

	query := s.client.EdgeUpdateTask.Query()
	if raw := strings.TrimSpace(f.ReleaseID); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			return nil, &ServiceError{Code: 10001, Message: "无效的版本包ID"}
		}
		query = query.Where(edgeupdatetask.ReleaseIDEQ(id))
	}
	if code := strings.TrimSpace(f.EdgeCode); code != "" {
		query = query.Where(edgeupdatetask.EdgeCodeEQ(code))
	}
	if raw := strings.TrimSpace(f.Status); raw != "" {
		st := edgeupdatetask.Status(raw)
		if err := edgeupdatetask.StatusValidator(st); err != nil {
			return nil, &ServiceError{Code: 10001, Message: "无效的任务状态：" + raw}
		}
		query = query.Where(edgeupdatetask.StatusEQ(st))
	}

	rows, err := query.Order(ent.Desc(edgeupdatetask.FieldCreatedAt)).Limit(limit).All(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]*OTATaskResponse, 0, len(rows))
	for _, r := range rows {
		out = append(out, toOTATaskResponse(r))
	}
	return out, nil
}

func (s *OTAService) publishEvent(eventType string, data any) {
	if s != nil && s.publish != nil {
		s.publish(eventType, data)
	}
}

func toOTAReleaseResponse(r *ent.EdgeRelease, taskCount int) *OTAReleaseResponse {
	return &OTAReleaseResponse{
		ID:        r.ID.String(),
		Version:   r.Version,
		FileName:  r.FileName,
		Size:      r.Size,
		SHA256:    r.Sha256,
		Signature: r.Signature,
		Notes:     r.Notes,
		CreatedBy: r.CreatedBy,
		CreatedAt: r.CreatedAt,
		TaskCount: taskCount,
	}
}

func toOTATaskResponse(t *ent.EdgeUpdateTask) *OTATaskResponse {
	return &OTATaskResponse{
		ID:            t.ID.String(),
		ReleaseID:     t.ReleaseID.String(),
		Version:       t.TargetVersion,
		EdgeCode:      t.EdgeCode,
		TargetVersion: t.TargetVersion,
		Status:        string(t.Status),
		Forced:        t.Forced,
		Message:       t.Message,
		CreatedBy:     t.CreatedBy,
		CreatedAt:     t.CreatedAt,
		UpdatedAt:     t.UpdatedAt,
	}
}

// truncateServiceText 按字节截断自由文本，且不切坏多字节字符。
func truncateServiceText(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func utf8RuneStart(b byte) bool {
	return b&0xC0 != 0x80
}

// ErrOTAReleaseNotFound 版本包不存在（404）。
var ErrOTAReleaseNotFound = &ServiceError{Code: 40001, Message: "版本包不存在"}

// ErrOTAReleaseForbidden 该边端没有下载此版本包的授权（403）。
var ErrOTAReleaseForbidden = &ServiceError{Code: 40004, Message: "该边端未被下发此版本"}

// ErrOTATaskNotFound 更新任务不存在（404）。
var ErrOTATaskNotFound = &ServiceError{Code: 40001, Message: "更新任务不存在"}

// ErrOTATaskForbidden 任务不属于该边端（403）。
var ErrOTATaskForbidden = &ServiceError{Code: 40004, Message: "任务不属于该设备"}
