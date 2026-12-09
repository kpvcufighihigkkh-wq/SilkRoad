import { useEffect, useState } from 'react'
import { BrowserRouter, Navigate, Route, Routes, useLocation, useNavigate } from 'react-router-dom'
import { Button, Result, Spin } from 'antd'
import { UNAUTHORIZED_EVENT } from '@/api/client'
import { getUser, isLoggedIn } from '@/auth/session'
import MainLayout from '@/layouts/MainLayout'
import LoginPage from '@/pages/LoginPage'
import LotsPage from '@/pages/LotsPage'
import LotDetailPage from '@/pages/LotDetailPage'
import ReportsPage from '@/pages/ReportsPage'
import PalletsPage from '@/pages/PalletsPage'
import PalletDetailPage from '@/pages/PalletDetailPage'
import BarrelsPage from '@/pages/BarrelsPage'
import BarrelDetailPage from '@/pages/BarrelDetailPage'
import CartonsPage from '@/pages/CartonsPage'
import CartonDetailPage from '@/pages/CartonDetailPage'
import ModulesPage from '@/pages/ModulesPage'
import SystemUsersPage from '@/pages/SystemUsersPage'
import SystemEdgesPage from '@/pages/SystemEdgesPage'
import SystemOtaPage from '@/pages/SystemOtaPage'

/**
 * AuthGate 负责两件事：
 *   1. 未登录访问受保护路由时重定向到 /login，并记住原本要去的地方；
 *   2. 监听请求层的 401 事件 —— token 过期或账号被停用后，
 *      立即把用户送回登录页，而不是让页面停在报错状态。
 *
 * 不用路由加载器去校验会话：那会让每次导航都多一次请求。
 * 这里只信本地 token 是否存在，真正的有效性由后端每请求判定。
 */
function AuthGate({ children }: { children: React.ReactNode }) {
  const location = useLocation()
  const [, forceRender] = useState(0)

  useEffect(() => {
    const onUnauthorized = () => forceRender((n) => n + 1)
    window.addEventListener(UNAUTHORIZED_EVENT, onUnauthorized)
    return () => window.removeEventListener(UNAUTHORIZED_EVENT, onUnauthorized)
  }, [])

  if (!isLoggedIn()) {
    return <Navigate to="/login" state={{ from: location.pathname }} replace />
  }

  return <>{children}</>
}

function LoginRoute() {
  // 已登录时直接进主界面，避免回退键回到登录页。
  if (isLoggedIn()) {
    return <Navigate to="/lots" replace />
  }
  return <LoginPage />
}

/**
 * RequireAdmin 是 /system/* 的前端守卫。
 *
 * 后端对 /v1/users、/v1/edges 已做 admin-only 校验，这层守卫不替代授权，
 * 只解决两件事：
 *   1. 非管理员从地址栏直访时看到明确的 403，而不是页面先挂载、
 *      再被接口 403 打断成一片报错；
 *   2. 守卫在页面组件挂载前返回，因此不会发出必然失败的管理列表请求。
 *
 * 角色取登录快照。它可以被本地篡改，但后端每请求回查数据库，
 * 前端绕过这层也拿不到数据，所以不为此额外请求 /v1/users/me。
 */
function RequireAdmin({ children }: { children: React.ReactNode }) {
  const navigate = useNavigate()

  if (getUser()?.role !== 'admin') {
    return (
      <Result
        status="403"
        title="403"
        subTitle="当前账号无权访问系统管理，请联系管理员。"
        extra={
          <Button type="primary" onClick={() => navigate('/lots', { replace: true })}>
            返回批次管理
          </Button>
        }
      />
    )
  }

  return <>{children}</>
}

export default function App() {
  return (
    <BrowserRouter>
      <Routes>
        <Route path="/login" element={<LoginRoute />} />

        <Route
          path="/"
          element={
            <AuthGate>
              <MainLayout />
            </AuthGate>
          }
        >
          {/* 默认落在批次管理：它是当前唯一有数据的业务页 */}
          <Route index element={<Navigate to="/lots" replace />} />
          <Route path="lots" element={<LotsPage />} />
          <Route path="lots/:id" element={<LotDetailPage />} />
          <Route path="pallets" element={<PalletsPage />} />
          <Route path="pallets/:id" element={<PalletDetailPage />} />
          <Route path="barrels" element={<BarrelsPage />} />
          <Route path="barrels/:id" element={<BarrelDetailPage />} />
          <Route path="cartons" element={<CartonsPage />} />
          <Route path="cartons/:id" element={<CartonDetailPage />} />
          <Route path="modules" element={<ModulesPage />} />
          <Route path="reports" element={<ReportsPage />} />
          <Route
            path="system/users"
            element={
              <RequireAdmin>
                <SystemUsersPage />
              </RequireAdmin>
            }
          />
          <Route
            path="system/edges"
            element={
              <RequireAdmin>
                <SystemEdgesPage />
              </RequireAdmin>
            }
          />
          <Route
            path="system/ota"
            element={
              <RequireAdmin>
                <SystemOtaPage />
              </RequireAdmin>
            }
          />
        </Route>

        <Route path="*" element={<Navigate to="/lots" replace />} />
      </Routes>
    </BrowserRouter>
  )
}

/** 供页面共用的整页加载态。 */
export function PageLoading() {
  return (
    <div style={{ display: 'grid', placeItems: 'center', minHeight: 320 }}>
      <Spin size="large" />
    </div>
  )
}
