import http from './client'
import type { ApiResponse } from '@/types/api'

/** 任务状态。与 schema edgeupdatetask.go 的 Values 一致。 */
export type OTATaskStatus =
  | 'pending'
  | 'downloading'
  | 'downloaded'
  | 'installing'
  | 'installed'
  | 'failed'
  | 'cancelled'

export const OTA_STATUS_LABEL: Record<OTATaskStatus, string> = {
  pending: '待执行',
  downloading: '下载中',
  downloaded: '已下载',
  installing: '安装中',
  installed: '已完成',
  failed: '失败',
  cancelled: '已取消',
}

export const OTA_STATUS_COLOR: Record<OTATaskStatus, string> = {
  pending: 'default',
  downloading: 'processing',
  downloaded: 'cyan',
  installing: 'processing',
  installed: 'success',
  failed: 'error',
  cancelled: 'default',
}

/** 版本包。与 service.OTAReleaseResponse 一一对应。 */
export interface OTARelease {
  id: string
  version: string
  file_name: string
  size: number
  sha256: string
  signature?: string
  notes?: string
  created_by?: string
  created_at: string
  task_count: number
}

/** 下发任务。与 service.OTATaskResponse 一一对应。 */
export interface OTATask {
  id: string
  release_id: string
  version: string
  edge_code: string
  target_version: string
  status: OTATaskStatus
  forced: boolean
  message?: string
  created_by?: string
  created_at: string
  updated_at: string
}

export interface UploadReleaseInput {
  version: string
  notes?: string
  /** 发布方对包 SHA256 的 Ed25519 签名（base64，可选）。 */
  signature?: string
  file: File
}

export interface TaskListQuery {
  release_id?: string
  edge_code?: string
  status?: OTATaskStatus
  limit?: number
}

export async function listReleases(): Promise<OTARelease[]> {
  const { data } = await http.get<ApiResponse<OTARelease[]>>('/v1/ota/releases')
  return data.data
}

/**
 * 上传版本包。由浏览器自动带 multipart 边界，不能手写 Content-Type。
 * 大文件上传单独放宽容错时间（默认 15s 只够小接口）。
 */
export async function uploadRelease(input: UploadReleaseInput): Promise<OTARelease> {
  const form = new FormData()
  form.append('version', input.version)
  if (input.notes) form.append('notes', input.notes)
  if (input.signature) form.append('signature', input.signature)
  form.append('file', input.file)

  const { data } = await http.post<ApiResponse<OTARelease>>('/v1/ota/releases', form, {
    timeout: 10 * 60 * 1000,
    maxBodyLength: 512 * 1024 * 1024 + 1024 * 1024,
    maxContentLength: 1024 * 1024,
  })
  return data.data
}

/**
 * 为版本包创建下发任务。
 * edge_codes 为空表示全部已注册边端；forced 跳过版本比较（回滚场景）。
 */
export async function createUpdateTasks(
  releaseId: string,
  edgeCodes: string[],
  forced: boolean,
): Promise<OTATask[]> {
  const { data } = await http.post<ApiResponse<OTATask[]>>(
    `/v1/ota/releases/${releaseId}/tasks`,
    { edge_codes: edgeCodes, forced },
  )
  return data.data
}

export async function listTasks(query: TaskListQuery = {}): Promise<OTATask[]> {
  const params: Record<string, string | number> = {}
  if (query.release_id) params.release_id = query.release_id
  if (query.edge_code) params.edge_code = query.edge_code
  if (query.status) params.status = query.status
  params.limit = query.limit ?? 100

  const { data } = await http.get<ApiResponse<OTATask[]>>('/v1/ota/tasks', { params })
  return data.data
}

/** 一条状态迁移记录（CTR-086）。 */
export interface OTATaskEvent {
  id: string
  task_id: string
  from_status?: string
  to_status: OTATaskStatus
  message?: string
  created_at: string
}

export async function listTaskEvents(taskId: string): Promise<OTATaskEvent[]> {
  const { data } = await http.get<ApiResponse<OTATaskEvent[]>>(
    `/v1/ota/tasks/${taskId}/events`,
  )
  return data.data
}

/** 人类可读的字节数。 */
export function formatBytes(n: number): string {
  if (!Number.isFinite(n) || n < 0) return '—'
  if (n < 1024) return `${n} B`
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`
  if (n < 1024 * 1024 * 1024) return `${(n / (1024 * 1024)).toFixed(1)} MB`
  return `${(n / (1024 * 1024 * 1024)).toFixed(2)} GB`
}
