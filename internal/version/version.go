// Package version 暴露边端程序的版本号。
//
// 版本号在构建时通过 -ldflags 注入：
//
//	go build -ldflags "-X github.com/yourusername/igh-silkroad/internal/version.Version=1.2.3"
//
// 未注入时为 "dev"：开发构建不参与中心的版本比较（CheckUpdate 对非语义化
// 版本直接放行，避免「dev 比 1.0.0 旧」这类无意义判断）。
package version

// Version 是当前构建的语义化版本号。
var Version = "dev"
