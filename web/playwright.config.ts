import { defineConfig, devices } from '@playwright/test'

/**
 * 冒烟 E2E：打的是 Center 托管的前端产物，与现场部署形态一致
 * （同一个端口同时提供 /v1 与页面，SPA 回落也一起验证）。
 *
 * 干净环境的前置步骤：
 *   cd web && npm ci && npx playwright install chromium && npm run build
 *   启动 8201 的 center-server（连 silkroad-dev-pg:5433，账号 admin/admin123）
 * 运行：npm run test:e2e
 *
 * E2E_BASE_URL 可改为 vite 开发服务器；但代理会掩盖静态资源与 SPA 回落的
 * 差异，默认仍指向 8201 的构建产物。忘记 npm run build 时跑的是旧产物，
 * 所以上面的前置步骤把 build 放在安装之后、运行之前。
 */
export default defineConfig({
  testDir: './e2e',
  // 四条用例共用同一个开发库，串行执行时日志与失败定位都更直接。
  fullyParallel: false,
  workers: 1,
  retries: 0,
  forbidOnly: !!process.env.CI,
  reporter: [['list']],
  timeout: 30_000,
  use: {
    baseURL: process.env.E2E_BASE_URL ?? 'http://127.0.0.1:8201',
    trace: 'retain-on-failure',
    screenshot: 'only-on-failure',
    ...devices['Desktop Chrome'],
  },
})
