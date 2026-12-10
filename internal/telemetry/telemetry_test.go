package telemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// 未配置任何 OTLP 端点时必须零副作用：Init 不报错，Shutdown 可直接调用。
func TestInitNoEndpointIsNoop(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "")

	shutdown, err := Init(context.Background(), Config{ServiceName: "igh-test"})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	if shutdown == nil {
		t.Fatal("Shutdown 不应为 nil，调用方需要无条件 defer")
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

// 中间件必须为命中路由记录带路由模式与状态码的 span。
func TestGinMiddlewareRecordsSpan(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	defer func() {
		_ = provider.Shutdown(context.Background())
		otel.SetTracerProvider(previous)
	}()

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(GinMiddleware("igh-test"))
	router.GET("/v1/lots/:id", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/lots/abc", nil))

	spans := recorder.Ended()
	if len(spans) != 1 {
		t.Fatalf("span 数 = %d, want 1", len(spans))
	}
	span := spans[0]
	if span.Name() != "GET /v1/lots/:id" {
		t.Errorf("span 名 = %q, want 路由模式（不是真实路径）", span.Name())
	}
	attrs := map[string]any{}
	for _, kv := range span.Attributes() {
		attrs[string(kv.Key)] = kv.Value.AsInterface()
	}
	if attrs["http.route"] != "/v1/lots/:id" {
		t.Errorf("http.route = %v", attrs["http.route"])
	}
	if got := attrs["url.path"]; got != "/v1/lots/abc" {
		t.Errorf("url.path = %v", got)
	}
	if got := attrs["service.name"]; got != "igh-test" {
		t.Errorf("service.name = %v", got)
	}
}

// 指标按路由模式聚合，计数与耗时都应有数据点。
func TestGinMiddlewareRecordsMetrics(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	defer otel.SetMeterProvider(previous)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(GinMiddleware("igh-test"))
	router.GET("/v1/ping", func(c *gin.Context) { c.Status(http.StatusNoContent) })

	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/ping", nil))

	var metrics metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &metrics); err != nil {
		t.Fatalf("Collect: %v", err)
	}

	found := false
	for _, scope := range metrics.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != "http.server.requests" {
				continue
			}
			found = true
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok || len(sum.DataPoints) != 1 || sum.DataPoints[0].Value != 1 {
				t.Fatalf("请求计数异常: %+v", m.Data)
			}
			if got, ok := sum.DataPoints[0].Attributes.Value("http.route"); !ok || got.AsString() != "/v1/ping" {
				t.Errorf("指标路由标签 = %v", got.AsString())
			}
		}
	}
	if !found {
		t.Fatal("未找到 http.server.requests 指标")
	}
}
