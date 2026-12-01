import {
  expect,
  test,
  type APIRequestContext,
  type BrowserContext,
} from '@playwright/test'

/**
 * 托盘 / 落纱桶 / 纸箱详情页的丝锭明细（V6-P1）。
 *
 * 旧实现是「按 lot_id 拉 200 条再前端筛选」：单批次超过 200 条时详情页
 * 会静默缺数据（后端 api/pagination.go 把 page_size 钳在 200，前端拿不到
 * 更多）。本次改为按 pallet_id / barrel_id / carton_id 服务端过滤并分页取全量。
 *
 * 断言依据全部来自接口真实返回：
 *   1. 详情页发的 /v1/bobbins 请求必须带对应容器参数；
 *   2. 页面表格行数必须等于该过滤条件下接口的 pagination.total。
 *
 * 开发库没有含丝锭的容器时用例跳过并说明原因，不伪造数据。
 */
const USERNAME = process.env.E2E_USERNAME ?? 'admin'
const PASSWORD = process.env.E2E_PASSWORD ?? 'admin123'

/** 与 web/src/auth/session.ts 的存储键保持一致。 */
const TOKEN_KEY = 'silkroad.token'
const USER_KEY = 'silkroad.user'

interface ContainerCase {
  /** 用例里的中文名，用于失败信息。 */
  label: string
  /** 容器列表接口，同时也是详情页路由前缀（/v1/pallets → /pallets/:id）。 */
  listPath: string
  /** /v1/bobbins 的过滤参数名。 */
  param: 'pallet_id' | 'barrel_id' | 'carton_id'
  /** 从列表行里挑候选：只在「记数 > 0」的行里找，减少无谓探测。 */
  hasCount: (row: Record<string, unknown>) => boolean
}

const CASES: ContainerCase[] = [
  {
    label: '托盘',
    listPath: '/v1/pallets',
    param: 'pallet_id',
    // carton 型托盘装纸箱，详情页不查丝锭。
    hasCount: (row) => row.pallet_type !== 'carton' && Number(row.bobbins_count) > 0,
  },
  {
    label: '落纱桶',
    listPath: '/v1/barrels',
    param: 'barrel_id',
    hasCount: (row) => Number(row.current_count) > 0,
  },
  {
    label: '纸箱',
    listPath: '/v1/cartons',
    param: 'carton_id',
    hasCount: (row) => Number(row.bobbin_count) > 0,
  },
]

async function login(request: APIRequestContext): Promise<{ token: string; user: unknown }> {
  const resp = await request.post('/v1/login', {
    data: { username: USERNAME, password: PASSWORD },
  })
  expect(resp.status(), `登录 ${USERNAME} 失败：${await resp.text()}`).toBe(200)
  const body = await resp.json()
  return { token: body.data.token as string, user: body.data.user }
}

async function useSession(
  context: BrowserContext,
  auth: { token: string; user: unknown },
): Promise<void> {
  await context.addInitScript(
    ({ token, user, tokenKey, userKey }) => {
      localStorage.setItem(tokenKey, token)
      localStorage.setItem(userKey, JSON.stringify(user))
    },
    { token: auth.token, user: auth.user, tokenKey: TOKEN_KEY, userKey: USER_KEY },
  )
}

/**
 * 找一个「丝锭接口确认非空」的容器。
 *
 * 容器行上的计数是包装时写入的汇总，可能与丝锭表瞬时不一致（同步延迟），
 * 因此只把它当候选筛选，最终以 /v1/bobbins 过滤后的 pagination.total 为准。
 */
async function findContainer(
  request: APIRequestContext,
  token: string,
  c: ContainerCase,
): Promise<{ id: string; total: number } | null> {
  const listResp = await request.get(c.listPath, {
    params: { page_size: 200 },
    headers: { Authorization: `Bearer ${token}` },
  })
  expect(listResp.status(), `GET ${c.listPath} 失败：${await listResp.text()}`).toBe(200)
  const rows = ((await listResp.json()).data ?? []) as Record<string, unknown>[]

  for (const row of rows.filter(c.hasCount)) {
    const id = String(row.id)
    const resp = await request.get('/v1/bobbins', {
      // page_size=1 只为拿 total，和页面实际取数无关。
      params: { [c.param]: id, page_size: 1 },
      headers: { Authorization: `Bearer ${token}` },
    })
    expect(resp.status(), `GET /v1/bobbins?${c.param}=${id} 失败`).toBe(200)
    const total = (await resp.json()).pagination.total as number
    if (total > 0) return { id, total }
  }
  return null
}

for (const c of CASES) {
  test(`${c.label}详情按 ${c.param} 服务端过滤丝锭，页面条数等于 pagination.total`, async ({
    page,
    context,
    request,
  }) => {
    const auth = await login(request)
    await useSession(context, auth)

    const target = await findContainer(request, auth.token, c)
    test.skip(
      target === null,
      `开发库里没有含丝锭的${c.label}（${c.param} 过滤后 total=0），请先执行 cmd/seed-demo`,
    )

    // 先挂监听再导航，避免请求先于断言发生。
    const responsePromise = page.waitForResponse(
      (r) => r.request().method() === 'GET' && new URL(r.url()).pathname === '/v1/bobbins',
    )

    await page.goto(`${c.listPath.replace('/v1/', '/')}/${target!.id}`)
    const resp = await responsePromise
    const url = new URL(resp.url())

    // 验收点 1：请求必须按容器过滤，而不是按批次拉回后前端筛。
    expect(url.searchParams.get(c.param), `请求未带 ${c.param}`).toBe(target!.id)
    expect(url.searchParams.get('lot_id'), '详情页不应再按批次取丝锭').toBeNull()
    // 验收点 2：分页 helper 每页 200，后端钳制值，传大了会被静默截断。
    expect(url.searchParams.get('page_size')).toBe('200')

    const body = await resp.json()
    expect(body.pagination.total as number).toBe(target!.total)

    // 验收点 2 的另一半：页面确实渲染出全部条数，而不是只有第一页。
    await expect(page.locator('.ant-table-tbody tr.ant-table-row')).toHaveCount(target!.total)
  })
}

/**
 * 分页 helper 的边界用例：单个容器超过 200 条。
 *
 * 开发库的容器都很小，真实数据触及不到 200 条上限，而「超过 200 条会截断」
 * 正是本次要修的缺陷，必须有可执行的证据。这里在**网络层**伪造分页响应，
 * 只验证前端 listAllBobbins 是否会继续翻页、页面是否渲染全量；
 * 产品代码与业务数据都没有被改动，也不依赖任何写死的库内数据。
 */
test('容器丝锭超过 200 条：listAllBobbins 翻页取全量并全部渲染', async ({
  page,
  context,
  request,
}) => {
  const auth = await login(request)
  await useSession(context, auth)

  const target = await findContainer(request, auth.token, CASES[0])
  test.skip(target === null, '开发库里没有含丝锭的托盘，无法打开托盘详情做分页边界验证')

  const total = 250 // 200 + 50，刚好跨两页，能暴露「只取第一页」
  const seenPages = new Set<number>()

  await page.route(/\/v1\/bobbins(\?|$)/, async (route) => {
    const url = new URL(route.request().url())
    // 只接管目标托盘的丝锭请求，其余（例如列表页的请求）原样放行。
    if (url.searchParams.get('pallet_id') !== target!.id) return route.continue()

    const pageNo = Number(url.searchParams.get('page') ?? '1')
    const size = Number(url.searchParams.get('page_size') ?? '20')
    seenPages.add(pageNo)

    const start = (pageNo - 1) * size
    const end = Math.min(start + size, total)
    const rows = Array.from({ length: Math.max(0, end - start) }, (_, i) => {
      const n = start + i
      const id = `00000000-0000-4000-8000-${String(n).padStart(12, '0')}`
      return {
        id,
        bobbin_number: `E2E-PAGE-${n}`,
        lot_id: '00000000-0000-0000-0000-000000000000',
        spinning_position: n,
        gross_weight: 1,
        net_weight: 1,
        tare_weight: 0,
        grade: 'A',
        pallet_id: target!.id,
        barrel_id: null,
        carton_id: null,
        status: 'packed',
        label_printed: false,
        created_at: '2026-01-01T00:00:00Z',
        updated_at: '2026-01-01T00:00:00Z',
      }
    })

    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        code: 0,
        message: 'success',
        data: rows,
        pagination: {
          page: pageNo,
          page_size: size,
          total,
          total_pages: Math.ceil(total / size),
        },
      }),
    })
  })

  await page.goto(`/pallets/${target!.id}`)
  await expect(page.locator('.ant-table-tbody tr.ant-table-row')).toHaveCount(total)
  // 第二页必须真的被请求过，否则说明只取了第一页。
  expect([...seenPages].sort()).toEqual([1, 2])
})
