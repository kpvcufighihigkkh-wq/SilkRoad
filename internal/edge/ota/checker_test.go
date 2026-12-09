package ota

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeCenter 模拟中心的 check / download / status 三个端点。
type fakeCenter struct {
	t        *testing.T
	info     *UpdateInfo
	content  []byte
	sha      string
	mu       sync.Mutex
	statuses []string
	messages []string
	// downloadFailures 是前 N 次下载返回 500；-1 表示始终返回 403。
	downloadFailures int
	// ignoreRange 为 true 时忽略 Range，总是整包 200（模拟不支持续传的服务端）。
	ignoreRange   bool
	downloadCalls int
	rangeHeaders  []string
}

func newFakeCenter(t *testing.T, info *UpdateInfo, content []byte) *fakeCenter {
	t.Helper()
	sum := sha256.Sum256(content)
	return &fakeCenter{
		t:       t,
		info:    info,
		content: content,
		sha:     hex.EncodeToString(sum[:]),
	}
}

func (f *fakeCenter) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/edges/edge-001/ota/check", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": f.info})
	})
	mux.HandleFunc("/v1/edges/edge-001/ota/download/1.0.1", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.downloadCalls++
		f.rangeHeaders = append(f.rangeHeaders, r.Header.Get("Range"))
		fail := f.downloadFailures
		if fail > 0 {
			f.downloadFailures--
		}
		ignoreRange := f.ignoreRange
		f.mu.Unlock()

		switch {
		case fail == -1:
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		case fail > 0:
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}

		// 模拟 http.ServeContent 的 Range 语义；ignoreRange 时退回整包。
		rangeHeader := r.Header.Get("Range")
		if !ignoreRange && strings.HasPrefix(rangeHeader, "bytes=") {
			var start int64
			if _, err := fmt.Sscanf(rangeHeader, "bytes=%d-", &start); err == nil {
				if start >= int64(len(f.content)) {
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				w.Header().Set("Content-Range",
					fmt.Sprintf("bytes %d-%d/%d", start, len(f.content)-1, len(f.content)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(f.content[start:])
				return
			}
		}
		_, _ = w.Write(f.content)
	})
	mux.HandleFunc("/v1/edges/edge-001/ota/tasks/t1/status", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Status  string `json:"status"`
			Message string `json:"message"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.statuses = append(f.statuses, body.Status)
		f.messages = append(f.messages, body.Message)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
	})
	return mux
}

func (f *fakeCenter) statusList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.statuses))
	copy(out, f.statuses)
	return out
}

func (f *fakeCenter) messageList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.messages))
	copy(out, f.messages)
	return out
}

func newTestChecker(t *testing.T, url, hook string) *Checker {
	t.Helper()
	c, err := New(Config{
		CenterURL:      url,
		EdgeCode:       "edge-001",
		Token:          "tok",
		Dir:            t.TempDir(),
		Hook:           hook,
		CurrentVersion: "1.0.0",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// 测试里不等待真实退避。
	c.retryDelay = time.Millisecond
	return c
}

// newSignedChecker 创建启用了签名校验的检查器。
func newSignedChecker(t *testing.T, url, publicKey string) *Checker {
	t.Helper()
	c, err := New(Config{
		CenterURL:      url,
		EdgeCode:       "edge-001",
		Token:          "tok",
		Dir:            t.TempDir(),
		PublicKey:      publicKey,
		CurrentVersion: "1.0.0",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	c.retryDelay = time.Millisecond
	return c
}

func updateInfo(sha string, size int64) *UpdateInfo {
	return &UpdateInfo{
		TaskID:       "t1",
		Version:      "1.0.1",
		FileName:     "igh-edge-1.0.1.zip",
		Size:         size,
		SHA256:       sha,
		DownloadPath: "/v1/edges/edge-001/ota/download/1.0.1",
	}
}

// 没有待执行任务时必须返回 nil，且不产生任何状态上报。
func TestCheckNoUpdate(t *testing.T) {
	fc := newFakeCenter(t, nil, nil)
	srv := httptest.NewServer(fc.handler())
	defer srv.Close()

	c := newTestChecker(t, srv.URL, "")
	res, err := c.Check(context.Background())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if res != nil {
		t.Fatalf("无任务时 result = %+v, want nil", res)
	}
	if got := fc.statusList(); len(got) != 0 {
		t.Errorf("无任务时不应上报状态，得到 %v", got)
	}
}

// 正常下载：文件落盘且内容一致，状态按 downloading → downloaded 推进。
func TestCheckDownloadsAndVerifies(t *testing.T) {
	content := []byte("edge package bytes")
	fc := newFakeCenter(t, nil, content)
	fc.info = updateInfo(fc.sha, int64(len(content)))
	srv := httptest.NewServer(fc.handler())
	defer srv.Close()

	c := newTestChecker(t, srv.URL, "")
	res, err := c.Check(context.Background())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if res == nil || res.Version != "1.0.1" || res.Installed {
		t.Fatalf("result = %+v, want 未安装的 1.0.1", res)
	}

	got, err := os.ReadFile(res.FilePath)
	if err != nil {
		t.Fatalf("读取下载文件: %v", err)
	}
	if string(got) != string(content) {
		t.Errorf("下载内容 = %q, want %q", got, content)
	}
	if gotStatuses := fc.statusList(); strings.Join(gotStatuses, ",") != "downloading,downloaded" {
		t.Errorf("状态序列 = %v, want downloading,downloaded", gotStatuses)
	}
}

// SHA256 不符必须拒绝落盘并上报 failed；三次尝试后放弃。
func TestCheckRejectsBadHash(t *testing.T) {
	content := []byte("tampered")
	fc := newFakeCenter(t, nil, content)
	fc.info = updateInfo(strings.Repeat("0", 64), int64(len(content)))
	srv := httptest.NewServer(fc.handler())
	defer srv.Close()

	c := newTestChecker(t, srv.URL, "")
	res, err := c.Check(context.Background())
	if err == nil {
		t.Fatal("哈希不符必须返回错误")
	}
	if res != nil {
		t.Errorf("失败时不应返回 result，得到 %+v", res)
	}

	statuses := fc.statusList()
	if len(statuses) == 0 || statuses[len(statuses)-1] != "failed" {
		t.Errorf("最后一次状态必须是 failed，得到 %v", statuses)
	}
	dest := filepath.Join(c.cfg.Dir, "1.0.1", "igh-edge-1.0.1.zip")
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Errorf("校验失败的文件不得落盘：%s", dest)
	}
	if fc.downloadCalls != 3 {
		t.Errorf("应重试到 3 次，实际 %d 次", fc.downloadCalls)
	}
}

// 配置了 OTA_HOOK 且命令成功时，状态推进到 installed。
func TestCheckRunsHookOnSuccess(t *testing.T) {
	content := []byte("edge package bytes")
	fc := newFakeCenter(t, nil, content)
	fc.info = updateInfo(fc.sha, int64(len(content)))
	srv := httptest.NewServer(fc.handler())
	defer srv.Close()

	c := newTestChecker(t, srv.URL, "exit 0")
	res, err := c.Check(context.Background())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if res == nil || !res.Installed {
		t.Fatalf("result = %+v, want Installed=true", res)
	}
	want := "downloading,downloaded,installing,installed"
	if got := strings.Join(fc.statusList(), ","); got != want {
		t.Errorf("状态序列 = %s, want %s", got, want)
	}
}

// 安装命令失败时上报 failed，且不谎报 installed。
func TestCheckReportsHookFailure(t *testing.T) {
	content := []byte("edge package bytes")
	fc := newFakeCenter(t, nil, content)
	fc.info = updateInfo(fc.sha, int64(len(content)))
	srv := httptest.NewServer(fc.handler())
	defer srv.Close()

	c := newTestChecker(t, srv.URL, "exit 1")
	if _, err := c.Check(context.Background()); err == nil {
		t.Fatal("安装命令失败必须返回错误")
	}
	statuses := fc.statusList()
	if len(statuses) == 0 || statuses[len(statuses)-1] != "failed" {
		t.Fatalf("最后一次状态必须是 failed，得到 %v", statuses)
	}
	for _, s := range statuses {
		if s == "installed" {
			t.Fatalf("安装失败不得上报 installed，得到 %v", statuses)
		}
	}
}

// 5xx 属于暂时性故障：重试后成功。
func TestCheckRetriesTransientDownloadError(t *testing.T) {
	content := []byte("edge package bytes")
	fc := newFakeCenter(t, nil, content)
	fc.info = updateInfo(fc.sha, int64(len(content)))
	fc.downloadFailures = 1
	srv := httptest.NewServer(fc.handler())
	defer srv.Close()

	c := newTestChecker(t, srv.URL, "")
	if _, err := c.Check(context.Background()); err != nil {
		t.Fatalf("暂时性失败后应重试成功: %v", err)
	}
	if fc.downloadCalls != 2 {
		t.Errorf("downloadCalls = %d, want 2", fc.downloadCalls)
	}
}

// 403 是授权问题：不重试，直接失败。
func TestCheckDoesNotRetryForbidden(t *testing.T) {
	content := []byte("edge package bytes")
	fc := newFakeCenter(t, nil, content)
	fc.info = updateInfo(fc.sha, int64(len(content)))
	fc.downloadFailures = -1
	srv := httptest.NewServer(fc.handler())
	defer srv.Close()

	c := newTestChecker(t, srv.URL, "")
	if _, err := c.Check(context.Background()); err == nil {
		t.Fatal("403 必须返回错误")
	}
	if fc.downloadCalls != 1 {
		t.Errorf("403 不应重试，downloadCalls = %d", fc.downloadCalls)
	}
}

// 配置公钥后，签名正确的包可以通过。
func TestCheckVerifiesSignature(t *testing.T) {
	content := []byte("signed package")
	digest := sha256.Sum256(content)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	fc := newFakeCenter(t, nil, content)
	fc.info = updateInfo(fc.sha, int64(len(content)))
	fc.info.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, digest[:]))
	srv := httptest.NewServer(fc.handler())
	defer srv.Close()

	c := newSignedChecker(t, srv.URL, base64.StdEncoding.EncodeToString(pub))
	if _, err := c.Check(context.Background()); err != nil {
		t.Fatalf("签名正确却失败: %v", err)
	}
}

// 签名与包不匹配必须拒绝落盘并上报 failed。
func TestCheckRejectsBadSignature(t *testing.T) {
	content := []byte("signed package")
	digest := sha256.Sum256(content)
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, otherPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	fc := newFakeCenter(t, nil, content)
	fc.info = updateInfo(fc.sha, int64(len(content)))
	fc.info.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(otherPriv, digest[:]))
	srv := httptest.NewServer(fc.handler())
	defer srv.Close()

	c := newSignedChecker(t, srv.URL, base64.StdEncoding.EncodeToString(pub))
	if _, err := c.Check(context.Background()); err == nil {
		t.Fatal("签名不符必须拒绝")
	}
	statuses := fc.statusList()
	if len(statuses) == 0 || statuses[len(statuses)-1] != "failed" {
		t.Fatalf("最后一次状态必须是 failed，得到 %v", statuses)
	}
}

// 配置了公钥但包没有签名，同样拒绝。
func TestCheckRejectsMissingSignature(t *testing.T) {
	content := []byte("unsigned package")
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	fc := newFakeCenter(t, nil, content)
	fc.info = updateInfo(fc.sha, int64(len(content)))
	srv := httptest.NewServer(fc.handler())
	defer srv.Close()

	c := newSignedChecker(t, srv.URL, base64.StdEncoding.EncodeToString(pub))
	if _, err := c.Check(context.Background()); err == nil {
		t.Fatal("缺少签名必须拒绝")
	}
}

// 公钥格式写错应启动即失败。
func TestNewRejectsInvalidPublicKey(t *testing.T) {
	_, err := New(Config{
		CenterURL: "http://127.0.0.1:1",
		EdgeCode:  "edge-001",
		Token:     "tok",
		PublicKey: "not-base64",
	})
	if err == nil {
		t.Fatal("非法公钥必须被拒绝")
	}
}

// 断点续传：已有 .part 时带 Range 从偏移继续，不重下整包（EDGE-093）。
func TestCheckResumesPartialDownload(t *testing.T) {
	content := []byte(strings.Repeat("abcdefghij", 100)) // 1000 字节
	fc := newFakeCenter(t, nil, content)
	fc.info = updateInfo(fc.sha, int64(len(content)))
	srv := httptest.NewServer(fc.handler())
	defer srv.Close()

	c := newTestChecker(t, srv.URL, "")

	// 预置前半段残文件。
	dir := filepath.Join(c.cfg.Dir, "1.0.1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	part := filepath.Join(dir, "igh-edge-1.0.1.zip.part")
	if err := os.WriteFile(part, content[:400], 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := c.Check(context.Background())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	got, err := os.ReadFile(res.FilePath)
	if err != nil {
		t.Fatalf("读取下载文件: %v", err)
	}
	if string(got) != string(content) {
		t.Errorf("续传后内容长度 %d, want %d", len(got), len(content))
	}
	if fc.downloadCalls != 1 {
		t.Errorf("downloadCalls = %d, want 1", fc.downloadCalls)
	}
	fc.mu.Lock()
	rangeHeader := fc.rangeHeaders[0]
	fc.mu.Unlock()
	if rangeHeader != "bytes=400-" {
		t.Errorf("Range = %q, want bytes=400-", rangeHeader)
	}
}

// 服务端不支持 Range（回 200）时必须从头覆盖，不能拼接出双倍内容。
func TestCheckRestartsWhenServerIgnoresRange(t *testing.T) {
	content := []byte(strings.Repeat("x", 500))
	fc := newFakeCenter(t, nil, content)
	fc.info = updateInfo(fc.sha, int64(len(content)))
	fc.ignoreRange = true
	srv := httptest.NewServer(fc.handler())
	defer srv.Close()

	c := newTestChecker(t, srv.URL, "")
	dir := filepath.Join(c.cfg.Dir, "1.0.1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	part := filepath.Join(dir, "igh-edge-1.0.1.zip.part")
	if err := os.WriteFile(part, content[:200], 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := c.Check(context.Background())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	got, err := os.ReadFile(res.FilePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(content) {
		t.Errorf("内容长度 %d, want %d（不得拼接残文件）", len(got), len(content))
	}
}

// 安装失败且配置了回滚命令时执行回滚，并把结果写进失败原因（EDGE-086）。
func TestCheckRunsRollbackOnHookFailure(t *testing.T) {
	content := []byte("edge package bytes")
	fc := newFakeCenter(t, nil, content)
	fc.info = updateInfo(fc.sha, int64(len(content)))
	srv := httptest.NewServer(fc.handler())
	defer srv.Close()

	c, err := New(Config{
		CenterURL:      srv.URL,
		EdgeCode:       "edge-001",
		Token:          "tok",
		Dir:            t.TempDir(),
		Hook:           "exit 1",
		RollbackHook:   "exit 0",
		CurrentVersion: "1.0.0",
	})
	if err != nil {
		t.Fatal(err)
	}
	c.retryDelay = time.Millisecond

	if _, err := c.Check(context.Background()); err == nil {
		t.Fatal("安装失败必须返回错误")
	}
	messages := fc.messageList()
	if len(messages) == 0 {
		t.Fatal("没有任何状态上报")
	}
	last := messages[len(messages)-1]
	if !strings.Contains(last, "回滚") {
		t.Errorf("失败原因应包含回滚结果，得到 %q", last)
	}
}

// 安装前调用 Drain、失败后调用 Resume（EDGE-085）。
func TestCheckDrainsAndResumes(t *testing.T) {
	content := []byte("edge package bytes")
	fc := newFakeCenter(t, nil, content)
	fc.info = updateInfo(fc.sha, int64(len(content)))
	srv := httptest.NewServer(fc.handler())
	defer srv.Close()

	var drained, resumed int
	c, err := New(Config{
		CenterURL:      srv.URL,
		EdgeCode:       "edge-001",
		Token:          "tok",
		Dir:            t.TempDir(),
		Hook:           "exit 1",
		CurrentVersion: "1.0.0",
		Drain:          func(context.Context) { drained++ },
		Resume:         func() { resumed++ },
	})
	if err != nil {
		t.Fatal(err)
	}
	c.retryDelay = time.Millisecond

	_, _ = c.Check(context.Background())
	if drained != 1 {
		t.Errorf("Drain 调用 %d 次, want 1", drained)
	}
	if resumed != 1 {
		t.Errorf("安装失败后应 Resume 一次，实际 %d", resumed)
	}
}

// 进度按 10% 台阶上报，且不会越过 100% 提前报完成。
func TestProgressWriterSteps(t *testing.T) {
	var steps []int
	p := &progressWriter{
		size:     1000,
		lastStep: -10,
		report:   func(pct int) { steps = append(steps, pct) },
	}
	for i := 0; i < 10; i++ {
		_, _ = p.Write(make([]byte, 100))
	}
	want := []int{10, 20, 30, 40, 50, 60, 70, 80, 90}
	if fmt.Sprint(steps) != fmt.Sprint(want) {
		t.Errorf("进度台阶 = %v, want %v", steps, want)
	}
}
