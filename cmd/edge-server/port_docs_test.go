package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 文档与部署示例里的端口必须与代码默认值一致。
//
// 端口写错的后果不是「显示不好看」，而是现场照文档操作时直接连不上：
// CENTER_URL 指到没人监听的端口，Edge 上传会在重试里把记录耗成 failed，
// 而 /health 仍然返回 ok。这类漂移（交付说明曾写 8099、compose 默认 8080）
// 靠人眼复查必然复发，因此在测试里钉住：部署示例、Edge 使用指南、交付说明首页
// 必须与 cmd/center-server 的 8201、cmd/edge-server 的 8081 对齐。
//
// 现场最终端口仍属 CONF-13，另行确认；本用例只保证「文档默认值 == 代码默认值」。
func TestV6PortDocsAndDeployExamplesAlign(t *testing.T) {
	read := func(t *testing.T, rel string) string {
		t.Helper()
		// go test 以包目录（cmd/edge-server）为工作目录，仓库根在上两级
		data, err := os.ReadFile(filepath.Join("..", "..", rel))
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", rel, err)
		}
		return string(data)
	}

	t.Run("edge 部署 compose 的 CENTER_URL 默认值", func(t *testing.T) {
		content := read(t, "deployments/edge/docker-compose.yml")
		mustContain(t, "deployments/edge/docker-compose.yml", content,
			"${CENTER_URL:-http://center:8201}")
		mustNotContain(t, "deployments/edge/docker-compose.yml", content, "center:8080")
		// 边端自身监听端口也必须是代码默认的 8081
		mustContain(t, "deployments/edge/docker-compose.yml", content, "8081:8081")
		mustContain(t, "deployments/edge/docker-compose.yml", content, "PORT=8081")
	})

	t.Run("edge 环境变量示例的 CENTER_URL 默认值", func(t *testing.T) {
		content := read(t, "deployments/edge/.env.example")
		mustContain(t, "deployments/edge/.env.example", content,
			"CENTER_URL=http://localhost:8201")
		mustNotContain(t, "deployments/edge/.env.example", content, "8080")
	})

	t.Run("Edge 使用指南的默认值与覆盖说明", func(t *testing.T) {
		content := read(t, "docs/edge-server-guide.md")
		mustContain(t, "docs/edge-server-guide.md", content,
			"| `CENTER_URL` | 中心端服务地址 | `http://localhost:8201` | 否 |")
		mustContain(t, "docs/edge-server-guide.md", content,
			"| `PORT` | HTTP服务端口 | `8081` | 否 |")
		mustNotContain(t, "docs/edge-server-guide.md", content, ":8080")
		// 现场端口可被 PORT / CENTER_URL 覆盖，最终值待 CONF-13 确认
		mustContain(t, "docs/edge-server-guide.md", content, "`PORT`")
		mustContain(t, "docs/edge-server-guide.md", content, "`CENTER_URL`")
		mustContain(t, "docs/edge-server-guide.md", content, "CONF-13")
	})

	t.Run("交付说明首页的端口", func(t *testing.T) {
		content := read(t, "docs/delivery/系统功能与接口说明.md")
		mustNotContain(t, "docs/delivery/系统功能与接口说明.md", content, "8099")
		mustContain(t, "docs/delivery/系统功能与接口说明.md", content, "Center `:8201`")
		mustContain(t, "docs/delivery/系统功能与接口说明.md", content, "Web `:5173`")
		// 首页必须说明端口可被 PORT 覆盖，避免读者把默认值当成硬编码
		mustContain(t, "docs/delivery/系统功能与接口说明.md", content, "PORT")
	})

	t.Run("edge 部署 README 的示例地址", func(t *testing.T) {
		content := read(t, "deployments/edge/README.md")
		mustContain(t, "deployments/edge/README.md", content, "http://center.example.com:8201")
		mustNotContain(t, "deployments/edge/README.md", content, ":8080")
	})

	t.Run("Web README 的代理与启动示例", func(t *testing.T) {
		content := read(t, "web/README.md")
		mustNotContain(t, "web/README.md", content, "8099")
		mustContain(t, "web/README.md", content, "http://127.0.0.1:8201")
		mustContain(t, "web/README.md", content, "PORT=8201")
	})

	t.Run("中心 API 冒烟脚本的口径", func(t *testing.T) {
		const name = "scripts/test-center-api.sh"
		content := read(t, name)

		// 冒烟脚本曾被旧口径带偏：写 8080（边端端口）、/v1/auth/login、
		// 不存在的 /v1/projects，还向只读的 Center POST 造数。
		// 照着它跑得到的结论与真实服务无关，因此把口径钉进测试。
		mustContain(t, name, content, "8201")
		mustContain(t, name, content, "/v1/login")

		mustNotContain(t, name, content, "8080")
		mustNotContain(t, name, content, "/v1/auth/login")
		mustNotContain(t, name, content, "/v1/projects")

		// Center 是数据汇聚端，lot/bobbin 的写接口只在 Edge 侧：
		// 脚本里不得出现这两个 POST。
		mustNotContain(t, name, content, `POST "$BASE_URL/v1/lots"`)
		mustNotContain(t, name, content, `POST "$BASE_URL/v1/bobbins"`)
	})

	t.Run("代码默认端口未被文档调整顺带修改", func(t *testing.T) {
		// 默认值已集中到 internal/config（NFR-042 配置外部化），
		// 这里钉住「文档 == 配置包里的唯一来源」，不再分别检查两个 main。
		cfg := read(t, "internal/config/config.go")
		mustContain(t, "internal/config/config.go", cfg, "defaultCenterPort        = 8201")
		mustContain(t, "internal/config/config.go", cfg, "defaultEdgePort          = 8081")
		mustContain(t, "internal/config/config.go", cfg, `defaultEdgeCenterURL     = "http://localhost:8201"`)
	})
}

func mustContain(t *testing.T, name, content, want string) {
	t.Helper()
	if !strings.Contains(content, want) {
		t.Errorf("%s 缺少 %q", name, want)
	}
}

func mustNotContain(t *testing.T, name, content, unwanted string) {
	t.Helper()
	if strings.Contains(content, unwanted) {
		t.Errorf("%s 仍包含 %q", name, unwanted)
	}
}
