package logging

import (
	"bytes"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// readFile 读取文件内容；失败即测试失败。
func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 %s 失败: %v", path, err)
	}
	return string(data)
}

// 按天文件的核心行为：当天写两行，内容原样落到 edge-YYYY-MM-DD.log。
func TestDailyFileWriter_WritesTwoLines(t *testing.T) {
	dir := t.TempDir()
	day := time.Date(2026, 12, 2, 9, 30, 0, 0, time.Local)

	w, err := NewDailyFileWriter(dir, "edge", func() time.Time { return day })
	if err != nil {
		t.Fatalf("NewDailyFileWriter: %v", err)
	}
	defer w.Close()

	if _, err := w.Write([]byte("first line\n")); err != nil {
		t.Fatalf("第一次写入失败: %v", err)
	}
	if _, err := w.Write([]byte("second line\n")); err != nil {
		t.Fatalf("第二次写入失败: %v", err)
	}

	path := filepath.Join(dir, "edge-2026-12-02.log")
	const want = "first line\nsecond line\n"
	if got := readFile(t, path); got != want {
		t.Fatalf("文件内容 = %q, want %q", got, want)
	}

	// POSIX 下 0600 可验证；Windows 没有 POSIX 权限位，mode 会被忽略，
	// 不在这里做无意义的断言（详见 docs/edge-server-guide.md 的说明）。
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("文件权限 = %o, want 0600", perm)
		}
	}
}

// 跨日：下一次写入前必须切到新文件，旧文件保持原内容、不被追加。
func TestDailyFileWriter_RotatesOnDayChange(t *testing.T) {
	dir := t.TempDir()

	var mu sync.Mutex
	now := time.Date(2026, 12, 2, 23, 59, 0, 0, time.Local)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	w, err := NewDailyFileWriter(dir, "edge", clock)
	if err != nil {
		t.Fatalf("NewDailyFileWriter: %v", err)
	}
	defer w.Close()

	if _, err := w.Write([]byte("day-one\n")); err != nil {
		t.Fatalf("写入第一天失败: %v", err)
	}

	mu.Lock()
	now = now.Add(2 * time.Minute) // 跨过午夜进入 12-03
	mu.Unlock()

	if _, err := w.Write([]byte("day-two\n")); err != nil {
		t.Fatalf("跨日后写入失败: %v", err)
	}

	if got := readFile(t, filepath.Join(dir, "edge-2026-12-02.log")); got != "day-one\n" {
		t.Errorf("旧文件内容 = %q, want %q（不得被跨日写入污染）", got, "day-one\n")
	}
	if got := readFile(t, filepath.Join(dir, "edge-2026-12-03.log")); got != "day-two\n" {
		t.Errorf("新文件内容 = %q, want %q", got, "day-two\n")
	}
}

// 并发安全：多个 goroutine 同时写，不能丢行、不能交错破坏。
func TestDailyFileWriter_ConcurrentWrites(t *testing.T) {
	dir := t.TempDir()
	day := time.Date(2026, 12, 2, 10, 0, 0, 0, time.Local)

	w, err := NewDailyFileWriter(dir, "edge", func() time.Time { return day })
	if err != nil {
		t.Fatalf("NewDailyFileWriter: %v", err)
	}
	defer w.Close()

	const writers, perWriter = 16, 32
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < perWriter; j++ {
				if _, err := w.Write([]byte("x\n")); err != nil {
					t.Errorf("并发写入失败: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()

	lines := strings.Count(readFile(t, filepath.Join(dir, "edge-2026-12-02.log")), "x\n")
	if lines != writers*perWriter {
		t.Fatalf("行数 = %d, want %d", lines, writers*perWriter)
	}
}

// 空配置（默认）必须完全不动 log 的输出：开发行为不变。
func TestSetup_EmptyKeepsStdoutOnly(t *testing.T) {
	old := log.Writer()
	defer log.SetOutput(old)

	var buf bytes.Buffer
	log.SetOutput(&buf)

	closer, err := Setup("", "edge")
	if err != nil {
		t.Fatalf("Setup(\"\"): %v", err)
	}
	if closer != nil {
		t.Fatalf("空配置必须返回 nil closer，得到 %T", closer)
	}
	if log.Writer() != io.Writer(&buf) {
		t.Fatal("空配置不得替换 log 输出")
	}

	log.Println("only-stdout")
	if !strings.Contains(buf.String(), "only-stdout") {
		t.Fatalf("空配置下日志应仍写 stdout，得到 %q", buf.String())
	}
}

// 配置目录后：日志同时进 stdout 与按天文件。
func TestSetup_WritesStdoutAndFile(t *testing.T) {
	dir := t.TempDir()

	// 临时接管 stdout 以证明 MultiWriter 确实保留控制台输出。
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	oldStdout := os.Stdout
	oldLogOut := log.Writer()
	os.Stdout = w
	t.Cleanup(func() {
		os.Stdout = oldStdout
		log.SetOutput(oldLogOut)
	})

	closer, err := Setup(dir, "edge")
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if closer == nil {
		t.Fatal("非空配置必须返回可关闭的 writer")
	}

	log.Println("hello-both")

	if err := closer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_ = w.Close()
	os.Stdout = oldStdout
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("读取 stdout 管道失败: %v", err)
	}

	if !strings.Contains(string(out), "hello-both") {
		t.Errorf("stdout 未收到日志: %q", string(out))
	}
	path := filepath.Join(dir, "edge-"+time.Now().Format(dayLayout)+".log")
	if got := readFile(t, path); !strings.Contains(got, "hello-both") {
		t.Errorf("日志文件未收到日志: %q", got)
	}
}

// 目录不可用必须在启动阶段报错，而不是等到第一条日志才静默丢失。
func TestSetup_FailsFastOnUnusablePath(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("写占位文件失败: %v", err)
	}

	_, err := Setup(blocker, "edge")
	if err == nil {
		t.Fatal("日志目录不可用必须返回错误")
	}
	if !strings.Contains(err.Error(), blocker) {
		t.Errorf("错误信息必须包含路径 %q，得到 %v", blocker, err)
	}
}

// 构造时即创建文件：启动成功就有一份当天文件，不必等首条日志。
func TestNewDailyFileWriter_CreatesFileImmediately(t *testing.T) {
	dir := t.TempDir()
	day := time.Date(2026, 12, 2, 8, 0, 0, 0, time.Local)

	w, err := NewDailyFileWriter(dir, "center", func() time.Time { return day })
	if err != nil {
		t.Fatalf("NewDailyFileWriter: %v", err)
	}
	defer w.Close()

	if _, err := os.Stat(filepath.Join(dir, "center-2026-12-02.log")); err != nil {
		t.Fatalf("构造后当天文件应立即存在: %v", err)
	}
}

// 同一天重启必须追加而不是截断：O_APPEND 是这条行为的唯一保障，
// 现场按“重启后旧日志还在”排障，截断会让事故现场凭空消失。
func TestDailyFileWriter_AppendsAfterRestartSameDay(t *testing.T) {
	dir := t.TempDir()
	day := time.Date(2026, 12, 2, 9, 0, 0, 0, time.Local)
	now := func() time.Time { return day }

	w1, err := NewDailyFileWriter(dir, "edge", now)
	if err != nil {
		t.Fatalf("第一次打开: %v", err)
	}
	if _, err := w1.Write([]byte("first\n")); err != nil {
		t.Fatalf("第一次写入: %v", err)
	}
	if err := w1.Close(); err != nil {
		t.Fatalf("第一次关闭: %v", err)
	}

	w2, err := NewDailyFileWriter(dir, "edge", now)
	if err != nil {
		t.Fatalf("重启后打开: %v", err)
	}
	if _, err := w2.Write([]byte("second\n")); err != nil {
		t.Fatalf("第二次写入: %v", err)
	}
	if err := w2.Close(); err != nil {
		t.Fatalf("第二次关闭: %v", err)
	}

	got := readFile(t, filepath.Join(dir, "edge-2026-12-02.log"))
	if !strings.Contains(got, "first") || !strings.Contains(got, "second") {
		t.Fatalf("重启后应追加两段内容，实际:\n%s", got)
	}
	if strings.Index(got, "first") > strings.Index(got, "second") {
		t.Fatalf("追加顺序不对:\n%s", got)
	}
}
