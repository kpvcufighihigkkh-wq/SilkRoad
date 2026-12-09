import { useState } from 'react'
import { useNavigate, useOutlet, useLocation } from 'react-router-dom'
import { Avatar, Button, Dropdown, Layout, Menu, Tag, Tooltip, Typography, theme, type MenuProps } from 'antd'
import {
  AppstoreOutlined,
  BarChartOutlined,
  CarOutlined,
  CloudUploadOutlined,
  ContainerOutlined,
  InboxOutlined,
  LogoutOutlined,
  MoonOutlined,
  SettingOutlined,
  SunOutlined,
  TeamOutlined,
  ClusterOutlined,
  UserOutlined,
} from '@ant-design/icons'
import { clearSession, getUser, type Role } from '@/auth/session'
import { useOnlineStatus } from '@/api/online'
import { useTheme } from '@/theme'

const { Header, Sider, Content } = Layout
const { Text } = Typography

/** 角色中文名，用于顶栏展示。 */
const ROLE_LABEL: Record<Role, string> = {
  admin: '管理员',
  operator: '操作员',
  inspector: '质检员',
  viewer: '只读用户',
}

/**
 * 主布局：左侧导航 + 顶栏用户区。
 *
 * 导航项按 spec §7.1 的结构。每个菜单项都已有对应路由与后端端点：
 * 报表、系统管理与仓储页均已落地，包装四表在 Center 可能为空，
 * 页面显示空态而不是死链。
 */
export default function MainLayout() {
  const outlet = useOutlet()
  const navigate = useNavigate()
  const location = useLocation()
  const [collapsed, setCollapsed] = useState(false)
  const { token } = theme.useToken()
  const { mode, toggle: toggleTheme } = useTheme()
  const online = useOnlineStatus()

  const user = getUser()

  // 系统管理只对管理员展示：后端 /v1/users、/v1/edges 都是 admin-only，
  // 对所有角色渲染只会让非管理员点进一个必然无权的分组。
  // 角色取自登录快照，这里只控制可见性；真正的授权仍由后端每请求判定，
  // 因此即便有人篡改 localStorage，也拿不到管理接口的数据。
  const isAdmin = user?.role === 'admin'
  const menuItems: MenuProps['items'] = [
    { key: '/lots', icon: <InboxOutlined />, label: '批次管理' },
    { key: '/pallets', icon: <AppstoreOutlined />, label: '托盘管理' },
    { key: '/barrels', icon: <ContainerOutlined />, label: '落纱桶' },
    { key: '/cartons', icon: <InboxOutlined />, label: '纸箱' },
    { key: '/modules', icon: <CarOutlined />, label: '吊车' },
    { key: '/reports', icon: <BarChartOutlined />, label: '报表' },
  ]
  if (isAdmin) {
    menuItems.push({
      key: 'system',
      icon: <SettingOutlined />,
      label: '系统管理',
      children: [
        { key: '/system/users', icon: <TeamOutlined />, label: '用户' },
        { key: '/system/edges', icon: <ClusterOutlined />, label: '设备' },
        { key: '/system/ota', icon: <CloudUploadOutlined />, label: '系统更新' },
      ],
    })
  }

  // 选中态：优先匹配完整路径（如 /system/users），否则退回首段。
  const pathname = location.pathname
  const selectedKey = pathname.startsWith('/system/')
    ? pathname
    : '/' + (pathname.split('/')[1] ?? '')

  return (
    <Layout style={{ minHeight: '100vh' }}>
      <Sider collapsible collapsed={collapsed} onCollapse={setCollapsed}>
        <div
          style={{
            height: 48,
            margin: 8,
            color: '#fff',
            display: 'grid',
            placeItems: 'center',
            fontWeight: 600,
            letterSpacing: 1,
          }}
        >
          {collapsed ? 'SR' : 'SilkRoad'}
        </div>

        <Menu
          theme="dark"
          mode="inline"
          selectedKeys={[selectedKey]}
          // 管理员默认展开系统管理，进页面就能看到「用户」「设备」两个入口；
          // 非管理员没有这个分组，不需要也不应该设置展开态。
          defaultOpenKeys={isAdmin ? ['system'] : []}
          onClick={({ key }) => navigate(key)}
          items={menuItems}
        />
      </Sider>

      <Layout>
        <Header
          style={{
            background: token.colorBgContainer,
            padding: '0 24px',
            display: 'flex',
            justifyContent: 'flex-end',
            alignItems: 'center',
            gap: 12,
          }}
        >
          {/* 离线指示（FE-023）：只反映本机网络，服务端可达性由请求报错与实时标签呈现 */}
          <Tooltip title={online ? '本机网络正常' : '本机网络已断开，数据可能无法同步'}>
            <Tag color={online ? 'success' : 'error'} style={{ marginInlineEnd: 0 }}>
              {online ? '在线' : '离线'}
            </Tag>
          </Tooltip>

          <Tooltip title={mode === 'dark' ? '切换为浅色主题' : '切换为深色主题'}>
            <Button
              type="text"
              aria-label="切换主题"
              icon={mode === 'dark' ? <SunOutlined /> : <MoonOutlined />}
              onClick={toggleTheme}
            />
          </Tooltip>

          <Text type="secondary">{user ? ROLE_LABEL[user.role] : ''}</Text>

          <Dropdown
            menu={{
              items: [
                {
                  key: 'logout',
                  icon: <LogoutOutlined />,
                  label: '退出登录',
                  onClick: () => {
                    clearSession()
                    navigate('/login', { replace: true })
                  },
                },
              ],
            }}
          >
            <span style={{ cursor: 'pointer', display: 'inline-flex', alignItems: 'center', gap: 8 }}>
              <Avatar size="small" icon={<UserOutlined />} />
              {user?.full_name ?? user?.username}
            </span>
          </Dropdown>
        </Header>

        <Content style={{ margin: 16 }}>{outlet}</Content>
      </Layout>
    </Layout>
  )
}
