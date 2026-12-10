// Package telemetry 接入 OpenTelemetry（NFR-036）：traces + metrics 走 OTLP/HTTP。
//
// 开关完全由标准环境变量决定：未设置任何 OTLP 端点时 Init 立即返回 no-op，
// 不创建 exporter、不启动后台协程，行为与引入本包之前一致。
// 使用的是 OpenTelemetry 官方环境变量（OTEL_EXPORTER_OTLP_ENDPOINT 等），
// 现场不需要为本项目另学一套配置键。
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// Config 描述本服务的遥测身份。
type Config struct {
	// ServiceName 是服务名（igh-center / igh-edge）。
	ServiceName string
	// ServiceVersion 为空时取构建信息中的模块版本。
	ServiceVersion string
	// Environment 是部署环境（development / production）。
	Environment string
}

// Shutdown 刷出缓冲中的遥测数据。返回的函数总可用（no-op 模式也不例外）。
type Shutdown func(context.Context) error

// Init 建立全局 TracerProvider 与 MeterProvider。
//
// 未配置 OTLP 端点时返回 no-op：调用方无需判断是否启用，可以无条件 defer。
func Init(ctx context.Context, cfg Config) (Shutdown, error) {
	if !otlpEndpointConfigured() {
		return func(context.Context) error { return nil }, nil
	}

	version := cfg.ServiceVersion
	if version == "" {
		version = buildVersion()
	}

	res, err := resource.New(ctx,
		resource.WithAttributes(
			attribute.String("service.name", cfg.ServiceName),
			attribute.String("service.version", version),
			attribute.String("deployment.environment.name", cfg.Environment),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("构建 OTel resource 失败: %w", err)
	}

	traceExporter, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, fmt.Errorf("创建 trace exporter 失败: %w", err)
	}
	tracerProvider := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(traceExporter),
		sdktrace.WithResource(res),
	)
	otel.SetTracerProvider(tracerProvider)

	metricExporter, err := otlpmetrichttp.New(ctx)
	if err != nil {
		_ = tracerProvider.Shutdown(ctx)
		return nil, fmt.Errorf("创建 metric exporter 失败: %w", err)
	}
	meterProvider := metric.NewMeterProvider(
		metric.WithReader(metric.NewPeriodicReader(metricExporter)),
		metric.WithResource(res),
	)
	otel.SetMeterProvider(meterProvider)

	// 日志桥接：保留现有 stdout/文件输出，同时把每行上报一份 OTel Logs。
	logProvider, restoreLogs, err := setupLogs(ctx, res, cfg.ServiceName)
	if err != nil {
		_ = tracerProvider.Shutdown(ctx)
		_ = meterProvider.Shutdown(ctx)
		return nil, fmt.Errorf("创建日志 exporter 失败: %w", err)
	}

	return func(shutdownCtx context.Context) error {
		err := errors.Join(
			tracerProvider.Shutdown(shutdownCtx),
			meterProvider.Shutdown(shutdownCtx),
			logProvider.Shutdown(shutdownCtx),
		)
		// 还原 log 输出：run 返回后 main 还要打印最后几条日志。
		restoreLogs()
		return err
	}, nil
}

// otlpEndpointConfigured 判断是否显式配置了 OTLP 端点。
//
// 三个变量任一存在即认为需要上报：分别对应统一端点、仅 traces、仅 metrics。
// 只看统一端点会让「只配了 metrics 端点」的部署被静默降级成 no-op。
func otlpEndpointConfigured() bool {
	for _, key := range []string{
		"OTEL_EXPORTER_OTLP_ENDPOINT",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
		"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT",
	} {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			return true
		}
	}
	return false
}

func buildVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "unknown"
}
