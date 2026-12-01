import { expect, test, type APIRequestContext, type Page } from '@playwright/test'

/**
 * FE-021：系统管理菜单与 /system/* 路由按角色过滤。
 *
 * 对应《系统功能与接口说明》§4.1「系统管理菜单按角色隐藏」与
 * 《验收清单》§十一-1 的差异项。断言的是用户可观察的行为：
 *   1. 非管理员侧边栏没有「系统管理」分组；
 *   2. 非管理员地址栏直访 /system/users、/system/edges 得到 403，
 *      且页面根本不会发出 /v1/users、/v1/edges 请求；
 *   3. 管理员仍能看到「用户」「设备」两项并正常打开。
 *
 * 角色与密码取自开发库种子账号（cmd/seed/main.go），不是 mock 数据。
 */
const TOKEN_KEY = 'silkroad.token'
const USER_KEY = 'silkroad.user'

/** 除 admin 外的三个角色，文档 §4.1 要求菜单完全一致。 */
const NON_ADMIN = [
  { username: 'operator1', label: '操作员' },
  { username: 'inspector1', label: '质检员' },
  { username: 'viewer1', label: '只读用户' },
]

/**
 * 通过登录接口取 token 并写进 localStorage，再进入批次管理。
 *
 * 与 smoke.spec.ts 的 useSession 同一思路：走表单会多花两秒，
 * 且表单故障会把角色用例全带红；登录表单本身已有独立用例覆盖。
 * 先 goto('/login') 是为了拿到同源上下文，evaluate 才能写 localStorage。
 */
async function loginAs(
  page: Page,
  request: APIRequestContext,
  username: string,
  password: string,
): Promise<void> {
  const resp = await request.post('/v1/login', { data: { username, password } })
  expect(resp.status(), `登录 ${username} 失败：${await resp.text()}`).toBe(200)
  const { data } = await resp.json()

  await page.goto('/login')
  await page.evaluate(
    ({ token, user, tokenKey, userKey }) => {
      localStorage.setItem(tokenKey, token)
      localStorage.setItem(userKey, JSON.stringify(user))
    },
    { token: data.token, user: data.user, tokenKey: TOKEN_KEY, userKey: USER_KEY },
  )

  await page.goto('/lots')
  await expect(page.getByRole('columnheader', { name: '批次号' })).toBeVisible()
}

for (const { username, label } of NON_ADMIN) {
  test(`${label}（${username}）侧边栏不出现系统管理`, async ({ page, request }) => {
    await loginAs(page, request, username, 'password')

    const sider = page.locator('.ant-layout-sider')
    await expect(sider.getByText('系统管理')).toHaveCount(0)
    await expect(sider.getByText('用户', { exact: true })).toHaveCount(0)
    await expect(sider.getByText('设备', { exact: true })).toHaveCount(0)
  })
}

test('只读用户直访 /system/* 得到 403 且不发管理接口请求', async ({ page, request }) => {
  // 只统计管理端接口；/v1/lots 等业务首屏请求是正常放行的。
  const adminApiHits: string[] = []
  page.on('request', (r) => {
    const path = new URL(r.url()).pathname
    if (/^\/v1\/(users|edges)(\/|$)/.test(path)) {
      adminApiHits.push(path)
    }
  })

  await loginAs(page, request, 'viewer1', 'password')

  for (const path of ['/system/users', '/system/edges']) {
    await page.goto(path)
    await expect(page.locator('.ant-result-title')).toHaveText('403')
    await expect(page.getByText('当前账号无权访问系统管理')).toBeVisible()
  }

  // 守卫在组件挂载前拦下，正常情况下不会有管理接口请求；
  // 留一个短窗口排除「先请求、后渲染」的时序竞争。
  await page.waitForTimeout(500)
  expect(adminApiHits).toEqual([])
})

test('管理员仍可见系统管理菜单并能打开用户、设备页', async ({ page, request }) => {
  await loginAs(page, request, 'admin', 'admin123')

  const sider = page.locator('.ant-layout-sider')
  await expect(sider.getByText('系统管理')).toBeVisible()
  await expect(sider.getByText('用户', { exact: true })).toBeVisible()
  await expect(sider.getByText('设备', { exact: true })).toBeVisible()

  await page.goto('/system/users')
  await expect(page.getByRole('columnheader', { name: '用户名' })).toBeVisible()

  await page.goto('/system/edges')
  await expect(page.getByRole('columnheader', { name: '设备编码' })).toBeVisible()
})
