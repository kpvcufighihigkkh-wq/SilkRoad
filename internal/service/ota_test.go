package service_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yourusername/igh-silkroad/internal/database/ent/edge"
	"github.com/yourusername/igh-silkroad/internal/service"
)

func uploadRelease(t *testing.T, svc *service.OTAService, version, fileName, content string) *service.OTAReleaseResponse {
	t.Helper()
	resp, err := svc.UploadRelease(context.Background(), service.OTAUploadInput{
		Version:   version,
		FileName:  fileName,
		Notes:     "测试版本",
		CreatedBy: "tester",
		Reader:    strings.NewReader(content),
	})
	if err != nil {
		t.Fatalf("UploadRelease(%s): %v", version, err)
	}
	return resp
}

func createEdge(t *testing.T, svc *service.OTAService, code string) {
	t.Helper()
	// OTAService 不暴露 client，测试直接通过服务调用无法建边端，
	// 因此建边端放在调用方（见 newTestClient 的返回）。
	_ = svc
	_ = code
}

// 上传必须落盘到 版本目录，并返回服务端计算的哈希。
func TestUploadReleaseStoresFileAndHash(t *testing.T) {
	client := newTestClient(t)
	dir := t.TempDir()
	svc := service.NewOTAService(client, dir)

	content := "release-bytes"
	want := sha256.Sum256([]byte(content))
	resp, err := svc.UploadRelease(context.Background(), service.OTAUploadInput{
		Version:  "1.2.3",
		FileName: "igh-edge-1.2.3.zip",
		Reader:   strings.NewReader(content),
	})
	if err != nil {
		t.Fatalf("UploadRelease: %v", err)
	}
	if resp.Version != "1.2.3" || resp.Size != int64(len(content)) {
		t.Errorf("resp = %+v", resp)
	}
	if resp.SHA256 != hex.EncodeToString(want[:]) {
		t.Errorf("SHA256 = %s, want %s", resp.SHA256, hex.EncodeToString(want[:]))
	}

	path := filepath.Join(dir, "1.2.3", "igh-edge-1.2.3.zip")
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("版本包未落盘: %v", err)
	}
	if string(got) != content {
		t.Errorf("文件内容 = %q, want %q", got, content)
	}
}

// 版本号必须唯一且单调递增：重复与小版本都要被拒绝。
func TestUploadReleaseRejectsNonIncreasingVersion(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewOTAService(client, t.TempDir())
	ctx := context.Background()

	if _, err := svc.UploadRelease(ctx, service.OTAUploadInput{
		Version: "2.0.0", FileName: "a.zip", Reader: strings.NewReader("a"),
	}); err != nil {
		t.Fatalf("首次上传失败: %v", err)
	}

	_, err := svc.UploadRelease(ctx, service.OTAUploadInput{
		Version: "2.0.0", FileName: "a.zip", Reader: strings.NewReader("a"),
	})
	var svcErr *service.ServiceError
	if !errors.As(err, &svcErr) || svcErr.Code != 40002 {
		t.Fatalf("重复版本错误 = %v, want 40002", err)
	}

	_, err = svc.UploadRelease(ctx, service.OTAUploadInput{
		Version: "1.9.9", FileName: "b.zip", Reader: strings.NewReader("b"),
	})
	if !errors.As(err, &svcErr) || svcErr.Code != 10001 {
		t.Fatalf("降级版本错误 = %v, want 10001", err)
	}
}

// 非法版本号与路径型文件名必须在写盘前拒绝。
func TestUploadReleaseRejectsInvalidInput(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewOTAService(client, t.TempDir())
	ctx := context.Background()

	cases := []struct {
		name     string
		version  string
		fileName string
	}{
		{"版本不是三段", "1.2", "a.zip"},
		{"版本带前缀", "v1.2.3", "a.zip"},
		{"文件名带路径", "1.2.3", "../evil.zip"},
		{"文件名为空", "1.2.3", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.UploadRelease(ctx, service.OTAUploadInput{
				Version: tc.version, FileName: tc.fileName, Reader: strings.NewReader("x"),
			})
			if err == nil {
				t.Fatal("非法输入必须被拒绝")
			}
		})
	}
}

// 下发任务：空列表表示全部边端；重复创建不产生重复任务；check 返回任务信息。
func TestCreateTasksAndCheckUpdate(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewOTAService(client, t.TempDir())
	ctx := context.Background()

	for _, code := range []string{"edge-001", "edge-002"} {
		if _, err := client.Edge.Create().
			SetEdgeCode(code).
			SetEdgeName(code).
			SetIPAddress("127.0.0.1").
			Save(ctx); err != nil {
			t.Fatalf("创建边端 %s: %v", code, err)
		}
	}

	rel := uploadRelease(t, svc, "1.0.1", "pkg.zip", "payload")

	tasks, err := svc.CreateUpdateTasks(ctx, service.CreateTasksRequest{ReleaseID: rel.ID})
	if err != nil {
		t.Fatalf("CreateUpdateTasks: %v", err)
	}
	if len(tasks) != 2 {
		t.Fatalf("下发任务数 = %d, want 2", len(tasks))
	}

	// 幂等：再次下发不新增。
	again, err := svc.CreateUpdateTasks(ctx, service.CreateTasksRequest{ReleaseID: rel.ID})
	if err != nil {
		t.Fatalf("重复 CreateUpdateTasks: %v", err)
	}
	if len(again) != 0 {
		t.Errorf("重复下发产生了 %d 条新任务", len(again))
	}

	info, err := svc.CheckUpdate(ctx, "edge-001", "1.0.0")
	if err != nil {
		t.Fatalf("CheckUpdate: %v", err)
	}
	if info == nil || info.Version != "1.0.1" || info.SHA256 != rel.SHA256 {
		t.Fatalf("CheckUpdate = %+v", info)
	}
	if info.DownloadPath != "/v1/edges/edge-001/ota/download/1.0.1" {
		t.Errorf("DownloadPath = %q", info.DownloadPath)
	}
}

// 已是最新版本（未强制）时 check 不下发；forced 才放行。
func TestCheckUpdateRespectsVersion(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewOTAService(client, t.TempDir())
	ctx := context.Background()

	if _, err := client.Edge.Create().
		SetEdgeCode("edge-001").SetEdgeName("e1").SetIPAddress("127.0.0.1").Save(ctx); err != nil {
		t.Fatal(err)
	}
	rel := uploadRelease(t, svc, "1.0.1", "pkg.zip", "payload")

	if _, err := svc.CreateUpdateTasks(ctx, service.CreateTasksRequest{ReleaseID: rel.ID}); err != nil {
		t.Fatal(err)
	}

	// 当前已是目标版本：不下发。
	info, err := svc.CheckUpdate(ctx, "edge-001", "1.0.1")
	if err != nil {
		t.Fatalf("CheckUpdate: %v", err)
	}
	if info != nil {
		t.Fatalf("同版本不应下发，得到 %+v", info)
	}

	// 强制下发（回滚场景）不受版本比较限制。
	rel2 := uploadRelease(t, svc, "1.0.2", "pkg2.zip", "payload2")
	tasks, err := svc.CreateUpdateTasks(ctx, service.CreateTasksRequest{
		ReleaseID: rel2.ID, EdgeCodes: []string{"edge-001"}, Forced: true,
	})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("forced CreateUpdateTasks = %v, %v", tasks, err)
	}
	info, err = svc.CheckUpdate(ctx, "edge-001", "9.9.9")
	if err != nil || info == nil || !info.Forced {
		t.Fatalf("forced 任务必须下发，得到 %+v, %v", info, err)
	}
}

// 下载授权：没有任务时拒绝；任务存在时返回文件路径。
func TestOpenReleaseRequiresTask(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewOTAService(client, t.TempDir())
	ctx := context.Background()

	rel := uploadRelease(t, svc, "1.0.1", "pkg.zip", "payload")

	_, _, err := svc.OpenReleaseForEdge(ctx, "edge-001", rel.Version)
	if !errors.Is(err, service.ErrOTAReleaseForbidden) {
		t.Fatalf("无任务下载应被拒绝，得到 %v", err)
	}

	if _, err := client.Edge.Create().
		SetEdgeCode("edge-001").SetEdgeName("e1").SetIPAddress("127.0.0.1").Save(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateUpdateTasks(ctx, service.CreateTasksRequest{ReleaseID: rel.ID}); err != nil {
		t.Fatal(err)
	}

	_, path, err := svc.OpenReleaseForEdge(ctx, "edge-001", rel.Version)
	if err != nil {
		t.Fatalf("OpenReleaseForEdge: %v", err)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Errorf("返回的文件不存在: %v", statErr)
	}
}

// 状态机单向推进；installed 会同步刷新设备版本。
func TestReportTaskStatusTransitions(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewOTAService(client, t.TempDir())
	ctx := context.Background()

	if _, err := client.Edge.Create().
		SetEdgeCode("edge-001").SetEdgeName("e1").SetIPAddress("127.0.0.1").Save(ctx); err != nil {
		t.Fatal(err)
	}
	rel := uploadRelease(t, svc, "1.0.1", "pkg.zip", "payload")
	tasks, err := svc.CreateUpdateTasks(ctx, service.CreateTasksRequest{ReleaseID: rel.ID})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("CreateUpdateTasks: %v, %v", tasks, err)
	}
	id := tasks[0].ID

	for _, status := range []string{"downloading", "downloaded", "installing", "installed"} {
		if _, err := svc.ReportTaskStatus(ctx, id, "edge-001", status, ""); err != nil {
			t.Fatalf("上报 %s: %v", status, err)
		}
	}

	row, err := client.Edge.Query().Where(edge.EdgeCodeEQ("edge-001")).Only(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if row.Version != "1.0.1" {
		t.Errorf("安装完成后设备版本 = %q, want 1.0.1", row.Version)
	}

	// 轨迹必须完整：创建 + 四次迁移，顺序按时间正序。
	events, err := svc.ListTaskEvents(ctx, id)
	if err != nil {
		t.Fatalf("ListTaskEvents: %v", err)
	}
	wantTo := []string{"pending", "downloading", "downloaded", "installing", "installed"}
	if len(events) != len(wantTo) {
		t.Fatalf("轨迹条数 = %d, want %d: %+v", len(events), len(wantTo), events)
	}
	for i, e := range events {
		if e.ToStatus != wantTo[i] {
			t.Errorf("第 %d 条 to_status = %q, want %q", i, e.ToStatus, wantTo[i])
		}
	}
	if events[0].FromStatus != "" || events[0].Message != "任务创建" {
		t.Errorf("首条轨迹 = %+v, want 任务创建", events[0])
	}

	// 终态不可回退。
	_, err = svc.ReportTaskStatus(ctx, id, "edge-001", "downloading", "")
	var svcErr *service.ServiceError
	if !errors.As(err, &svcErr) || svcErr.Code != 40003 {
		t.Fatalf("非法迁移错误 = %v, want 40003", err)
	}

	// 其他设备不能上报本任务。
	if _, err := svc.ReportTaskStatus(ctx, id, "edge-002", "downloaded", ""); !errors.Is(err, service.ErrOTATaskForbidden) {
		t.Fatalf("跨设备上报错误 = %v, want ErrOTATaskForbidden", err)
	}
}

// 发布方对包 SHA256 的 Ed25519 签名必须原样保存，供边端验证。
func TestUploadReleaseStoresSignature(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewOTAService(client, t.TempDir())

	content := []byte("signed release")
	digest := sha256.Sum256(content)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signature := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, digest[:]))

	resp, err := svc.UploadRelease(context.Background(), service.OTAUploadInput{
		Version:   "1.3.0",
		FileName:  "igh-edge-1.3.0.zip",
		Signature: signature,
		Reader:    bytes.NewReader(content),
	})
	if err != nil {
		t.Fatalf("UploadRelease: %v", err)
	}
	if resp.Signature != signature {
		t.Fatalf("Signature = %q, want %q", resp.Signature, signature)
	}
	if resp.SHA256 != hex.EncodeToString(digest[:]) {
		t.Fatalf("SHA256 = %q, want 服务端计算值", resp.SHA256)
	}

	raw, err := base64.StdEncoding.DecodeString(resp.Signature)
	if err != nil {
		t.Fatalf("签名不是合法 base64: %v", err)
	}
	if !ed25519.Verify(pub, digest[:], raw) {
		t.Fatal("保存的签名无法用发布公钥验证")
	}
}

// 签名格式非法必须在写盘前拒绝（避免存下一个永远验不过的包）。
func TestUploadReleaseRejectsMalformedSignature(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewOTAService(client, t.TempDir())

	_, err := svc.UploadRelease(context.Background(), service.OTAUploadInput{
		Version:   "1.3.1",
		FileName:  "a.zip",
		Signature: "not-base64",
		Reader:    strings.NewReader("x"),
	})
	var svcErr *service.ServiceError
	if !errors.As(err, &svcErr) || svcErr.Code != 10001 {
		t.Fatalf("非法签名错误 = %v, want 10001", err)
	}
}
