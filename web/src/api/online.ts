import { useEffect, useState } from 'react'

/**
 * 浏览器在线状态（FE-023）。
 *
 * 只反映本机网络连通性，不代表中心端可达：现场断网时浏览器会触发
 * offline，恢复后触发 online。真正的服务端可达性由各请求的错误提示
 * 与「实时未连接」标签承担，二者互补而不是互相替代。
 */
export function useOnlineStatus(): boolean {
  const [online, setOnline] = useState(() =>
    typeof navigator === 'undefined' ? true : navigator.onLine,
  )

  useEffect(() => {
    const up = () => setOnline(true)
    const down = () => setOnline(false)
    window.addEventListener('online', up)
    window.addEventListener('offline', down)
    return () => {
      window.removeEventListener('online', up)
      window.removeEventListener('offline', down)
    }
  }, [])

  return online
}
