package server

import (
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/yourusername/igh-silkroad/api"
)

// uiDirFromEnv 返回前端产物的目录。
//
// 默认 web/dist：从仓库根执行 `go run ./cmd/center-server` 或直接跑编译好的
// 二进制时，相对路径都指向同一处，不需要额外配置。
// 部署到现场时用 UI_DIR 指到实际目录（例如 C:\IGH\ui），避免依赖工作目录。
func uiDirFromEnv() string {
	if dir := strings.TrimSpace(os.Getenv("UI_DIR")); dir != "" {
		return dir
	}
	return "web/dist"
}

// serveUI 托管管理后台前端（web/dist 的构建产物）。
//
// 中心原本只提供 API，界面要靠另起 Vite。现场不可能每台机器装 Node，
// 所以中心自身要能把前端一起发出去：一个地址、一个端口就是完整系统。
//
// 几条约束（与 V5 的托管逻辑保持一致）：
//  1. 目录不存在时只告警、不退出。纯 API 部署仍然能启动，只是根路径 404。
//  2. /v1 与 /health 绝不回落到 index.html。否则前端拿到一坨 HTML 去
//     JSON.parse，报错信息和真实原因完全对不上。
//  3. 其他路径一律回落到 index.html：/lots 这类是前端路由，服务端没有
//     对应文件，直接 404 会让用户刷新页面就白屏。
func serveUI(r *gin.Engine, dir string) {
	indexPath := filepath.Join(dir, "index.html")
	if _, err := os.Stat(indexPath); err != nil {
		log.Printf("⚠️  前端产物不存在，中心只提供 API（根路径将返回 404）：dir=%s hint=cd web && npm run build", dir)
		return
	}

	checkUIAssets(dir, indexPath)

	fileServer := http.FileServer(http.Dir(dir))

	r.NoRoute(func(c *gin.Context) {
		path := c.Request.URL.Path

		// 接口不能被 SPA 兜底吞掉，否则前端会把 404 的 HTML 当 JSON 解析
		if path == "/v1" || strings.HasPrefix(path, "/v1/") || path == "/health" {
			c.JSON(http.StatusNotFound, api.Error(api.CodeNotFound, "not found"))
			return
		}

		if path != "/" {
			// 真实存在的静态资源（js/css/图片）直接返回
			if info, err := os.Stat(filepath.Join(dir, filepath.Clean("/"+path))); err == nil && !info.IsDir() {
				fileServer.ServeHTTP(c.Writer, c.Request)
				return
			}
		}

		// 其余全部交给前端路由
		c.Request.URL.Path = "/"
		fileServer.ServeHTTP(c.Writer, c.Request)
	})
}

// checkUIAssets 校验 index.html 引用的入口资源是否真实存在。
//
// 产物与源码不是同一次构建时，index.html 会引用已被清理的分片名：
// 浏览器按 404 静默失败，页面白屏而控制台没有指向构建的线索。
// 在启动阶段打出来，比现场报「某个页面打不开」好排查。
//
// 只查入口（<script src> / <link href>），不递归查动态 import 的分片：
// 分片名是构建期哈希，从源码反查不可靠；入口缺失已足以说明产物不完整。
func checkUIAssets(dir, indexPath string) {
	raw, err := os.ReadFile(indexPath)
	if err != nil {
		log.Printf("⚠️  读取前端入口失败：path=%s error=%v", indexPath, err)
		return
	}

	re := regexp.MustCompile(`(?:src|href)="(/[^"]+\.(?:js|css))"`)
	var missing []string
	for _, m := range re.FindAllStringSubmatch(string(raw), -1) {
		ref := m[1]
		if _, err := os.Stat(filepath.Join(dir, filepath.Clean(ref))); err != nil {
			missing = append(missing, ref)
		}
	}
	if len(missing) > 0 {
		log.Printf("❌ 前端产物不完整，页面会白屏：dir=%s missing=%v hint=cd web && npm run build", dir, missing)
		return
	}
	log.Printf("✅ 前端产物自检通过：dir=%s", dir)
}
