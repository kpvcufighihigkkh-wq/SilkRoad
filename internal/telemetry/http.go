package telemetry

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// instrumentName 是 tracer/meter 的 instrumentation 名称。
const instrumentName = "github.com/yourusername/igh-silkroad/http"

// GinMiddleware 记录每个 HTTP 请求的 span 与指标。
//
// 未调用 Init（或未配置端点）时 otel 返回 no-op 实现，中间件只剩
// time.Now/FullPath 这类常数开销 —— 因此可以默认挂在所有服务上，
// 不需要开关分支。
//
// 指标按「方法 + 路由模式 + 状态码」聚合：route 用 Gin 的 FullPath
// （/v1/lots/:id），而不是真实路径，避免 ID 爆炸导致时序基数失控。
func GinMiddleware(serviceName string) gin.HandlerFunc {
	tracer := otel.Tracer(instrumentName)
	meter := otel.Meter(instrumentName)

	requests, _ := meter.Int64Counter("http.server.requests",
		metric.WithDescription("HTTP 请求数"))
	duration, _ := meter.Float64Histogram("http.server.duration",
		metric.WithDescription("HTTP 请求耗时"),
		metric.WithUnit("s"))
	active, _ := meter.Int64UpDownCounter("http.server.active_requests",
		metric.WithDescription("在途 HTTP 请求数"))

	return func(c *gin.Context) {
		start := time.Now()

		ctx, span := tracer.Start(c.Request.Context(), "HTTP "+c.Request.Method,
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(
				attribute.String("http.request.method", c.Request.Method),
				attribute.String("url.path", c.Request.URL.Path),
				attribute.String("service.name", serviceName),
			))
		c.Request = c.Request.WithContext(ctx)
		active.Add(ctx, 1)
		defer active.Add(ctx, -1)

		c.Next()

		status := c.Writer.Status()
		route := c.FullPath()
		if route == "" {
			route = "unmatched"
		}
		attrs := []attribute.KeyValue{
			attribute.String("http.request.method", c.Request.Method),
			attribute.String("http.route", route),
			attribute.Int("http.response.status_code", status),
		}

		span.SetName(c.Request.Method + " " + route)
		span.SetAttributes(attrs...)
		if status >= http.StatusInternalServerError {
			span.SetStatus(codes.Error, http.StatusText(status))
		}
		span.End()

		// 指标用独立 context：请求结束后原 ctx 可能已被取消，丢指标比丢请求更难察觉。
		metricCtx := context.Background()
		requests.Add(metricCtx, 1, metric.WithAttributes(attrs...))
		duration.Record(metricCtx, time.Since(start).Seconds(), metric.WithAttributes(attrs...))
	}
}
