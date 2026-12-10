package telemetry

import (
	"context"
	"io"
	"log"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	otellog "go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
)

// setupLogs 建立 OTel LoggerProvider，并把标准库 log 的每一行桥接为日志记录。
//
// 现有代码全部使用标准库 log（带中文前缀与 emoji 级别标记），逐个改成
// OTel Logger 会侵入所有业务代码。桥接 writer 保留原输出（stdout/文件），
// 同时每条日志再上报一份；严重级别按既有 emoji 约定识别，未知行按 INFO。
//
// 返回的 restore 用来在 Shutdown 后把 log 输出还原，保证进程最后几条
// 退出日志仍写到原来的文件/控制台。
func setupLogs(ctx context.Context, res *resource.Resource, serviceName string) (*sdklog.LoggerProvider, func(), error) {
	exporter, err := otlploghttp.New(ctx)
	if err != nil {
		return nil, nil, err
	}
	provider := sdklog.NewLoggerProvider(
		sdklog.WithProcessor(sdklog.NewBatchProcessor(exporter)),
		sdklog.WithResource(res),
	)

	previous := log.Writer()
	log.SetOutput(io.MultiWriter(previous, newLogBridge(provider.Logger(instrumentName), serviceName)))
	return provider, func() { log.SetOutput(previous) }, nil
}

// newLogBridge 返回把日志行转换成 OTel 记录的 writer。
func newLogBridge(logger otellog.Logger, serviceName string) io.Writer {
	return &logBridge{logger: logger, serviceName: serviceName}
}

type logBridge struct {
	logger      otellog.Logger
	serviceName string
	mu          sync.Mutex
}

func (b *logBridge) Write(p []byte) (int, error) {
	line := strings.TrimRight(string(p), "\r\n")
	if line == "" {
		return len(p), nil
	}

	now := time.Now()
	var record otellog.Record
	record.SetTimestamp(now)
	record.SetObservedTimestamp(now)
	severity, text := severityFor(line)
	record.SetSeverity(severity)
	record.SetSeverityText(text)
	record.SetBody(otellog.StringValue(line))
	record.AddAttributes(otellog.String("service.name", b.serviceName))

	b.mu.Lock()
	b.logger.Emit(context.Background(), record)
	b.mu.Unlock()
	return len(p), nil
}

// severityFor 把既有日志前缀映射到 OTel 级别。
//
// 约定来自现有代码：🚨/❌ 表示错误，⚠️ 表示警告，其余为普通信息。
// 不做字符串解析之外的猜测 —— 错误地抬高/降低级别比统一 INFO 更误导排障。
func severityFor(line string) (otellog.Severity, string) {
	switch {
	case strings.Contains(line, "🚨") || strings.Contains(line, "❌"):
		return otellog.SeverityError, "ERROR"
	case strings.Contains(line, "⚠️") || strings.Contains(line, "⚠"):
		return otellog.SeverityWarn, "WARN"
	default:
		return otellog.SeverityInfo, "INFO"
	}
}
