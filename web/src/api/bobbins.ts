import http from './client'
import { toPageResult, type PageQuery } from './auth'
import type { PaginatedResponse } from '@/types/api'

/** 丝锭状态枚举。与 schema bobbin.go 的 Values 一致。 */
export type BobbinStatus = 'producing' | 'completed' | 'packed' | 'shipped'

export const BOBBIN_STATUS_LABEL: Record<BobbinStatus, string> = {
  producing: '生产中',
  completed: '已完成',
  packed: '已打包',
  shipped: '已发货',
}

/**
 * 丝锭响应。与 service.BobbinResponse 一一对应。
 *
 * 注意 status 是 string 而非枚举：后端直接透传库值，前端做宽松处理，
 * 遇到未知值时原样展示而不是崩溃。
 */
export interface Bobbin {
  id: string
  bobbin_number: string
  lot_id: string
  spinning_position: number
  gross_weight: number
  net_weight: number
  tare_weight: number
  grade?: string
  /** 所属托盘。null 表示尚未码盘 —— 托盘详情页据此判断盘内丝锭。 */
  pallet_id: string | null
  /** 所属桶。null 表示未装桶。 */
  barrel_id: string | null
  /** 所属纸箱。null 表示未装箱。 */
  carton_id: string | null
  status: string
  label_printed: boolean
  printed_at?: string
  completed_at?: string
  created_at: string
  updated_at: string
}

export interface BobbinListQuery extends PageQuery {
  lot_id?: string
  /** 所属托盘。托盘详情页按它取盘内明细，不再按批次拉回后前端筛选。 */
  pallet_id?: string
  /** 所属落纱桶。 */
  barrel_id?: string
  /** 所属纸箱。 */
  carton_id?: string
  status?: BobbinStatus
}

export async function listBobbins(
  query: BobbinListQuery,
): Promise<{ list: Bobbin[]; total: number }> {
  const params: Record<string, string | number> = {
    page: query.page ?? 1,
    page_size: query.page_size ?? 20,
  }
  if (query.lot_id) params.lot_id = query.lot_id
  if (query.pallet_id) params.pallet_id = query.pallet_id
  if (query.barrel_id) params.barrel_id = query.barrel_id
  if (query.carton_id) params.carton_id = query.carton_id
  if (query.status) params.status = query.status

  const { data } = await http.get<PaginatedResponse<Bobbin>>('/v1/bobbins', { params })
  return toPageResult(data)
}

/**
 * 单页上限。后端 api/pagination.go 把 page_size 硬钳在 200，传更大的值
 * 会被静默截断成 200 —— 想拿全量只能翻页，不能靠调大 page_size。
 */
export const BOBBIN_PAGE_SIZE = 200

/**
 * 按过滤条件取回全部丝锭（循环到 total 为止）。
 *
 * 详情页（托盘 / 落纱桶 / 纸箱）必须用这个：只取第一页在容器超过 200 条时
 * 会静默缺数据，页面却仍显示「实际 N 枚」，用户无从察觉少了东西。
 */
export async function listAllBobbins(
  query: BobbinListQuery,
): Promise<{ list: Bobbin[]; total: number }> {
  const all: Bobbin[] = []
  let total = 0
  for (let page = 1; ; page += 1) {
    const result = await listBobbins({ ...query, page, page_size: BOBBIN_PAGE_SIZE })
    total = result.total
    all.push(...result.list)
    // 空页兜底：翻页期间 total 变化（并发写入）时也不会死循环。
    if (result.list.length === 0 || all.length >= total) break
  }
  return { list: all, total }
}
