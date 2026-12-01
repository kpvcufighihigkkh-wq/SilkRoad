import {
  expect,
  test,
  type APIRequestContext,
  type BrowserContext,
  type Page,
} from '@playwright/test'

/**
 * Center 管理后台的最小冒烟集。
 *
 * 覆盖当前完全没有自动化保护的横切面：登录表单、401 回收登录页、
 * 核心列表页装配、报表三看板与后端契约。断言只依赖稳定的语义
 * （列头、卡片标题、接口状态码），不钉具体数字 —— 数据随开发库变化。
 */
const USERNAME = process.env.E2E_USERNAME ?? 'admin'
const PASSWORD = process.env.E2E_PASSWORD ?? 'admin123'

/** 与 web/src/auth/session.ts 的存储键保持一致。 */
const TOKEN_KEY = 'silkroad.token'
const USER_KEY = 'silkroad.user'

/**
 * 收集页面的未捕获异常与 console.error。
 *
 * 生产构建不应有任何此类输出；失败的 fetch 会以 resource error 出现在
 * console 里，因此 401 用例需要按预期过滤，其余用例要求为零。
 */
function collectErrors(page: Page): string[] {
  const errors: string[] = []
  page.on('pageerror', (e) => errors.push(`pageerror: ${e.message}`))
  page.on('console', (m) => {
    if (m.type() === 'error') errors.push(m.text())
  })
  return errors
}

/** 无效 token 用例里浏览器必然记录一条 401 资源错误，属预期结果。 */
const EXPECTED_401 = /Failed to load resource.*401/

/**
 * 直接调登录接口取 token 再写入 localStorage。
 *
 * 每条用例走一遍表单会多花两秒，且表单故障会放大成四条用例全红；
 * 表单本身由「登录成功」一条覆盖。addInitScript 在每次导航前执行，
 * 因此 SPA 跳转与刷新都不会丢会话。
 */
async function useSession(context: BrowserContext, request: APIRequestContext): Promise<void> {
  const resp = await request.post('/v1/login', {
    data: { username: USERNAME, password: PASSWORD },
  })
  expect(resp.status(), `登录 ${USERNAME} 失败：${await resp.text()}`).toBe(200)
  const body = await resp.json()

  await context.addInitScript(
    ({ token, user, tokenKey, userKey }) => {
      localStorage.setItem(tokenKey, token)
      localStorage.setItem(userKey, JSON.stringify(user))
    },
    { token: body.data.token, user: body.data.user, tokenKey: TOKEN_KEY, userKey: USER_KEY },
  )
}

test('登录成功后进入批次管理', async ({ page }) => {
  const errors = collectErrors(page)

  await page.goto('/login')
  await page.getByLabel('用户名').fill(USERNAME)
  await page.getByLabel('密码').fill(PASSWORD)
  // AntD 会给两个汉字的按钮自动加空格（登 录），故用正则匹配。
  await page.getByRole('button', { name: /登\s*录/ }).click()

  await expect(page).toHaveURL(/\/lots$/)
  await expect(page.getByRole('columnheader', { name: '批次号' })).toBeVisible()
  expect(errors).toEqual([])
})

test('无效 token 收到 401 后回到登录页', async ({ page, context }) => {
  const errors = collectErrors(page)

  // AuthGate 只信本地 token 是否存在，这里正好模拟「有 token 但已失效」。
  await context.addInitScript(
    ({ tokenKey, userKey }) => {
      localStorage.setItem(tokenKey, 'invalid-token')
      localStorage.setItem(
        userKey,
        JSON.stringify({ id: 'x', username: 'x', full_name: 'x', role: 'viewer' }),
      )
    },
    { tokenKey: TOKEN_KEY, userKey: USER_KEY },
  )

  await page.goto('/lots')

  // 首屏请求返回 401 → 请求层清会话并派发事件 → AuthGate 重渲染后跳登录页。
  await expect(page).toHaveURL(/\/login$/)
  await expect(page.getByRole('button', { name: /登\s*录/ })).toBeVisible()
  expect(errors.filter((e) => !EXPECTED_401.test(e))).toEqual([])
})

test('批次/托盘/落纱桶三个核心列表页可打开', async ({ page, context, request }) => {
  const errors = collectErrors(page)
  await useSession(context, request)

  const pages = [
    { path: '/lots', header: '批次号' },
    { path: '/pallets', header: '托盘号' },
    { path: '/barrels', header: '桶号' },
  ]

  for (const p of pages) {
    await page.goto(p.path)
    // 有数据与空态下都会渲染列头，不依赖开发库具体行数。
    await expect(page.getByRole('columnheader', { name: p.header })).toBeVisible()
  }

  expect(errors).toEqual([])
})

test('报表三看板可见、三条接口均为 200', async ({ page, context, request }) => {
  const errors = collectErrors(page)
  await useSession(context, request)

  const statuses = new Map<string, number>()
  page.on('response', (resp) => {
    const m = resp.url().match(/\/v1\/reports\/([a-z-]+)/)
    if (m) statuses.set(m[1], resp.status())
  })

  await page.goto('/reports')

  // 每块看板必须有表格或空态，标题不能停在 loading 骨架。
  for (const title of ['生产概览', '质量分布', '机台与操作员']) {
    const card = page.locator('.ant-card', { has: page.getByText(title, { exact: true }) })
    await expect(card.locator('table, .ant-empty').first()).toBeVisible()
  }
  await expect(page.getByText(/统计口径：合格率按质检记录行计/)).toBeVisible()

  // 三块看板各自一条请求；任一接口失败都会在这里变红。
  await expect.poll(() => statuses.size).toBe(3)
  expect(Object.fromEntries(statuses)).toEqual({
    'production-overview': 200,
    'quality-distribution': 200,
    'machine-operator': 200,
  })

  expect(errors).toEqual([])
})
