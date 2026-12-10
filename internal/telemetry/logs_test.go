package telemetry

import (
	"context"
	"testing"

	otellog "go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
)

// captureExporter 把导出记录留在内存里供断言。
type captureExporter struct {
	records []sdklog.Record
}

func (e *captureExporter) Export(_ context.Context, records []sdklog.Record) error {
	for _, r := range records {
		e.records = append(e.records, r.Clone())
	}
	return nil
}

func (e *captureExporter) Shutdown(context.Context) error   { return nil }
func (e *captureExporter) ForceFlush(context.Context) error { return nil }

// 既有 emoji 前缀必须映射到对应的 OTel 级别，正文保持原样。
func TestLogBridgeMapsSeverity(t *testing.T) {
	exporter := &captureExporter{}
	provider := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewSimpleProcessor(exporter)))
	defer provider.Shutdown(context.Background())

	writer := newLogBridge(provider.Logger("test"), "igh-test")
	cases := []struct {
		line string
		want otellog.Severity
	}{
		{"⚠️  心跳发送失败: timeout", otellog.SeverityWarn},
		{"🚨 脑裂警告：本机与 peer 同时处于 ACTIVE", otellog.SeverityError},
		{"❌ 服务启动失败", otellog.SeverityError},
		{"✅ 故障切换完成", otellog.SeverityInfo},
	}
	for _, tc := range cases {
		if _, err := writer.Write([]byte(tc.line + "\n")); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}

	if len(exporter.records) != len(cases) {
		t.Fatalf("记录数 = %d, want %d", len(exporter.records), len(cases))
	}
	for i, tc := range cases {
		record := exporter.records[i]
		if record.Severity() != tc.want {
			t.Errorf("第 %d 条级别 = %v, want %v", i, record.Severity(), tc.want)
		}
		if got := record.Body().AsString(); got != tc.line {
			t.Errorf("第 %d 条正文 = %q, want %q（必须去掉行尾换行）", i, got, tc.line)
		}
		found := false
		record.WalkAttributes(func(kv otellog.KeyValue) bool {
			if string(kv.Key) == "service.name" && kv.Value.AsString() == "igh-test" {
				found = true
				return false
			}
			return true
		})
		if !found {
			t.Errorf("第 %d 条缺少 service.name 属性", i)
		}
	}
}
