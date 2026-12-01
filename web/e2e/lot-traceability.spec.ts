import {
  expect,
  test,
  type APIRequestContext,
  type BrowserContext,
} from '@playwright/test'

/**
 * 批次详情追溯链「包装层」实时计数（CTR-014）。
 *
 * 验收依据：《系统功能与接口说明》§4.2 / §七-3 要求追溯链包装层显示
 * 「落纱桶 / 托盘 / 纸箱」实时计数。本套用例直接拿接口分页 total 做基准，
 * 与页面文案逐字比对，避免把写死的数据或四舍五入带进断言。
 *
 * 用例依赖开发库里真实存在的批次：有包装数据的批次和无包装数据的批次
 * 各取一条；库被清空时用例跳过并给出原因，而不是伪造数据。
 */
const USERNAME = process.env.E2E_USERNAME ?? 'admin'
const PASSWORD = process.env.E2E_PASSWORD ?? 'admin123'

/** 与 web/src/auth/session.ts 的存储键保持一致。 */
const TOKEN_KEY = 'silkroad.token'
const USER_KEY = 'silkroad.user'

interface LotRow {
  id: string
  lot_number: string
}

interface PackagingTotals {
  barrels: number
  cartons: number
  pallets: number
}

interface LoginResult {
  token: string
  user: unknown
}

async function login(request: APIRequestContext): Promise<LoginResult> {
  const resp = await request.post('/v1/login', {
    data: { username: USERNAME, password: PASSWORD },
  })
  expect(resp.status(), `登录 ${USERNAME} 失败：${await resp.text()}`).toBe(200)
  const body = await resp.json()
  return { token: body.data.token as string, user: body.data.user }
}

/** 把会话写进 localStorage；页面随后按正常流程发请求，不拦截业务接口。 */
async function useSession(context: BrowserContext, auth: LoginResult): Promise<void> {
  await context.addInitScript(
    ({ token, user, tokenKey, userKey }) => {
      localStorage.setItem(tokenKey, token)
      localStorage.setItem(userKey, JSON.stringify(user))
    },
    { token: auth.token, user: auth.user, tokenKey: TOKEN_KEY, userKey: USER_KEY },
  )
}

async function listLots(request: APIRequestContext, token: string): Promise<LotRow[]> {
  const resp = await request.get('/v1/lots', {
    params: { page_size: 100 },
    headers: { Authorization: `Bearer ${token}` },
  })
  expect(resp.status(), `GET /v1/lots 失败：${await resp.text()}`).toBe(200)
  const body = await resp.json()
  return (body.data ?? []) as LotRow[]
}

async function totalOf(
  request: APIRequestContext,
  token: string,
  kind: 'barrels' | 'cartons' | 'pallets',
  lotId: string,
): Promise<number> {
  const resp = await request.get(`/v1/${kind}`, {
    // page_size=1 只为拿 total，与验收点里的手工核对命令完全一致。
    params: { lot_id: lotId, page_size: 1 },
    headers: { Authorization: `Bearer ${token}` },
  })
  expect(resp.status(), `GET /v1/${kind}?lot_id=${lotId} 失败`).toBe(200)
  return (await resp.json()).pagination.total as number
}

async function packagingTotals(
  request: APIRequestContext,
  token: string,
  lotId: string,
): Promise<PackagingTotals> {
  const [barrels, cartons, pallets] = await Promise.all([
    totalOf(request, token, 'barrels', lotId),
    totalOf(request, token, 'cartons', lotId),
    totalOf(request, token, 'pallets', lotId),
  ])
  return { barrels, cartons, pallets }
}

/** 页面上的计数文案；顺序与产品口径一致：落纱桶 / 托盘 / 纸箱。 */
function countsText(t: PackagingTotals): string {
  return `落纱桶 ${t.barrels} / 托盘 ${t.pallets} / 纸箱 ${t.cartons}`
}

test('有包装数据的批次：追溯链计数与接口 pagination.total 一致', async ({
  page,
  context,
  request,
}) => {
  const auth = await login(request)
  const token = auth.token
  await useSession(context, auth)

  const lots = await listLots(request, token)
  let target: { lot: LotRow; totals: PackagingTotals } | null = null
  for (const lot of lots) {
    const totals = await packagingTotals(request, token, lot.id)
    if (totals.barrels + totals.cartons + totals.pallets > 0) {
      target = { lot, totals }
      break
    }
  }
  test.skip(target === null, '开发库里没有带包装数据的批次，请先执行 cmd/seed-demo')

  await page.goto(`/lots/${target!.lot.id}`)
  await expect(page.getByText(countsText(target!.totals))).toBeVisible()

  // 旧占位文案必须消失（验收点 3）。
  await expect(page.getByText('Center 暂无这些表的数据')).toHaveCount(0)
})

test('无包装数据的批次：显示 0 与单独空态文案', async ({ page, context, request }) => {
  const auth = await login(request)
  const token = auth.token
  await useSession(context, auth)

  const lots = await listLots(request, token)
  let emptyLot: LotRow | null = null
  for (const lot of lots) {
    const totals = await packagingTotals(request, token, lot.id)
    if (totals.barrels + totals.cartons + totals.pallets === 0) {
      emptyLot = lot
      break
    }
  }
  test.skip(emptyLot === null, '开发库里所有批次都有包装数据，无法验证空态')

  await page.goto(`/lots/${emptyLot!.id}`)
  await expect(page.getByText('落纱桶 0 / 托盘 0 / 纸箱 0')).toBeVisible()
  await expect(page.getByText('该批次暂无包装数据')).toBeVisible()
  await expect(page.getByText('Center 暂无这些表的数据')).toHaveCount(0)
})

test('包装计数接口失败：页面明确报错，不静默显示 0', async ({ page, context, request }) => {
  const auth = await login(request)
  const token = auth.token
  await useSession(context, auth)

  const lots = await listLots(request, token)
  test.skip(lots.length === 0, '开发库里没有批次，无法打开批次详情')

  // 只让三个计数接口失败，其余请求照常：验证的是页面对计数失败的处理，
  // 不是整页断网。模拟故障属于用例手段，产品代码里没有任何 mock。
  await page.route(/\/(barrels|cartons|pallets)\?/, (route) =>
    route.fulfill({
      status: 500,
      contentType: 'application/json',
      body: JSON.stringify({ code: 50001, message: '模拟包装接口故障' }),
    }),
  )

  await page.goto(`/lots/${lots[0].id}`)
  await expect(page.getByText(/包装计数加载失败/)).toBeVisible()
  await expect(page.getByText('模拟包装接口故障')).toBeVisible()
  // 计数未取到就不能显示成 0，否则会被误读为「该批次没有包装」。
  await expect(page.getByText('落纱桶 0 / 托盘 0 / 纸箱 0')).toHaveCount(0)
})
