import { useEffect, useRef, useState } from 'react'
import { getToken } from '@/auth/session'

/**
 * 服务端实时推送（ADR-13 / FE-022）。
 *
 * - 连接 `/v1/ws?token=...`：浏览器 WebSocket 无法自定义 Authorization 头，
 *   后端为此路由单独做了 token 搬运，鉴权链路与普通管理接口一致。
 * - 断线自动重连，退避 1s → 30s；页面切走时停止重连，避免幽灵连接。
 * - 只做「服务端 → 页面」：本 hook 不发送业务消息。
 */
export interface RealtimeEvent {
  type: string
  data?: unknown
  at: string
}

export function useRealtime(onEvent?: (ev: RealtimeEvent) => void): { connected: boolean } {
  const [connected, setConnected] = useState(false)
  const handlerRef = useRef(onEvent)
  handlerRef.current = onEvent

  useEffect(() => {
    const token = getToken()
    if (!token) return

    let ws: WebSocket | null = null
    let closed = false
    let retry = 0
    let timer: number | undefined

    const connect = () => {
      const proto = window.location.protocol === 'https:' ? 'wss' : 'ws'
      ws = new WebSocket(`${proto}://${window.location.host}/v1/ws?token=${encodeURIComponent(token)}`)

      ws.onopen = () => {
        retry = 0
        setConnected(true)
      }
      ws.onmessage = (msg) => {
        try {
          handlerRef.current?.(JSON.parse(msg.data) as RealtimeEvent)
        } catch {
          // 忽略无法解析的消息：推送是附加能力，不要影响页面主流程。
        }
      }
      ws.onclose = () => {
        setConnected(false)
        if (closed) return
        const delay = Math.min(30000, 1000 * 2 ** retry)
        retry += 1
        timer = window.setTimeout(connect, delay)
      }
      ws.onerror = () => {
        ws?.close()
      }
    }

    connect()
    return () => {
      closed = true
      if (timer) window.clearTimeout(timer)
      ws?.close()
    }
  }, [])

  return { connected }
}
