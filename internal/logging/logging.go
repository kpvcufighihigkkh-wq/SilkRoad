// Package logging 为服务模式补上日志落盘。
//
// 背景：全部日志默认走标准库 log 写 stdout。以 Windows 服务（SCM）运行时
// stdout 不可见，现场排障没有任何可留存的日志。这里提供一个按天命名的
// 文件 writer：配置了目录时让 log 同时写 stdout 与当天文件；未配置时
// 完全不动 log 的输出，开发与既有部署行为不变。
package logging

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// dayLayout 是文件名中的日期格式，与日志行的日期格式无关。
const dayLayout = "2006-01-02"

// DailyFileWriter 是按本地日期切换文件的 io.Writer。
//
// 文件名固定为 <prefix>-<YYYY-MM-DD>.log。跨日不在定时器里切换，而是在
// 下一次写入前比较日期：服务夜间空闲、跨日后的首条日志仍会落到新文件，
// 不需要后台 goroutine，也不会因为进程休眠/时钟跳变而丢失切换时机。
type DailyFileWriter struct {
	mu     sync.Mutex
	dir    string
	prefix string
	now    func() time.Time

	day  string
	file *os.File
}

// NewDailyFileWriter 打开当天文件。启动即打开而不是等首条日志：
// 目录不可写必须按启动失败处理，不能让服务跑起来后日志静默丢失。
// now 可注入，测试用它模拟跨日；生产传 time.Now。
func NewDailyFileWriter(dir, prefix string, now func() time.Time) (*DailyFileWriter, error) {
	if now == nil {
		now = time.Now
	}
	w := &DailyFileWriter{dir: dir, prefix: prefix, now: now}

	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.rotateLocked(); err != nil {
		return nil, err
	}
	return w, nil
}

// Write 在需要时先切换文件，再写入。
//
// 互斥锁同时保护「比较日期 → 换文件 → 写」：两个 goroutine 恰好在午夜
// 同时写入时，只有一个会执行切换，另一个拿到的是已打开的新文件。
func (w *DailyFileWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.file == nil {
		return 0, errors.New("日志文件已关闭")
	}
	if w.day != w.now().Format(dayLayout) {
		if err := w.rotateLocked(); err != nil {
			return 0, err
		}
	}
	return w.file.Write(p)
}

// rotateLocked 打开当前日期文件并替换旧文件；调用方必须持有 w.mu。
//
// 先打开新文件再关闭旧文件：打开失败时旧文件仍然有效，后续写入还能
// 保留在旧文件里，而不是把日志彻底丢到无处可去。
func (w *DailyFileWriter) rotateLocked() error {
	day := w.now().Format(dayLayout)
	path := filepath.Join(w.dir, fmt.Sprintf("%s-%s.log", w.prefix, day))

	// 追加 + 0600：同一天重启不得截断既有日志；日志可能含运行细节，
	// 只给服务账户读写（Windows 下 mode 被忽略，见运维文档的 ACL 说明）。
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("打开日志文件 %s 失败: %w", path, err)
	}

	old := w.file
	w.file, w.day = f, day
	if old != nil {
		_ = old.Close()
	}
	return nil
}

// Close 关闭当前文件。重复调用是安全的。
func (w *DailyFileWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

// current 记录当前由 Setup 安装的 writer。
//
// 进程退出前的最终日志（启动失败原因、"Server stopped"）由 main 在执行完
// 这些日志之后调用 Close 关闭文件；run 内不 defer Close，否则 main 里
// 最后几条日志会写进已关闭的文件而丢失——服务模式下 stdout 又不可见。
var (
	currentMu sync.Mutex
	current   io.Closer
)

// Setup 根据配置的日志目录决定是否启用文件日志。
//
// logFile 为空（默认）= 仅 stdout，不做任何改动；非空时必须成功打开
// 当天文件，失败返回错误由调用方按启动失败处理。prefix 是角色前缀
// （edge / center），决定文件名。
func Setup(logFile, prefix string) (io.Closer, error) {
	dir := strings.TrimSpace(logFile)
	if dir == "" {
		return nil, nil
	}

	w, err := NewDailyFileWriter(dir, prefix, time.Now)
	if err != nil {
		return nil, err
	}

	currentMu.Lock()
	prev := current
	current = w
	currentMu.Unlock()
	if prev != nil {
		_ = prev.Close()
	}

	log.SetOutput(io.MultiWriter(os.Stdout, w))
	return w, nil
}

// Close 关闭当前文件日志并恢复标准输出。
//
// 只在进程即将退出时调用（main 的最后一步）：调用之后写入的日志不再落盘。
// 重复调用安全；未启用文件日志时不做任何改动，避免覆盖测试里捕获的输出。
func Close() {
	currentMu.Lock()
	w := current
	current = nil
	currentMu.Unlock()
	if w == nil {
		return
	}
	_ = w.Close()
	log.SetOutput(os.Stderr)
}
