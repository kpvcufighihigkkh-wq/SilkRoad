import { createContext, useContext, useEffect, useMemo, useState } from 'react'

/**
 * 轻量国际化（FE-020）。
 *
 * 只做本应用实际需要的事：中英两套文案、可持久化的语言选择、参数插值。
 * 不引入 i18next：当前只有少量界面文案，多一个运行时依赖不值得；
 * 业务页面尚未迁移，缺失的键回退为键名本身，便于发现漏翻。
 */
export type Lang = 'zh' | 'en'

const STORAGE_KEY = 'silkroad.lang'

const dict: Record<Lang, Record<string, string>> = {
  zh: {
    'app.name': 'SilkRoad',
    'app.subtitle': 'Center 管理后台',
    'menu.lots': '批次管理',
    'menu.pallets': '托盘管理',
    'menu.barrels': '落纱桶',
    'menu.cartons': '纸箱',
    'menu.modules': '吊车',
    'menu.reports': '报表',
    'system.title': '系统管理',
    'system.users': '用户',
    'system.edges': '设备',
    'system.ota': '系统更新',
    'header.online': '在线',
    'header.offline': '离线',
    'header.onlineTip': '本机网络正常',
    'header.offlineTip': '本机网络已断开，数据可能无法同步',
    'header.toDark': '切换为深色主题',
    'header.toLight': '切换为浅色主题',
    'header.logout': '退出登录',
    'header.lang': '语言',
    'login.username': '用户名',
    'login.password': '密码',
    'login.submit': '登录',
    'login.welcome': '欢迎，{name}',
    'role.admin': '管理员',
    'role.operator': '操作员',
    'role.inspector': '质检员',
    'role.viewer': '只读用户',
  },
  en: {
    'app.name': 'SilkRoad',
    'app.subtitle': 'Center Console',
    'menu.lots': 'Lots',
    'menu.pallets': 'Pallets',
    'menu.barrels': 'Barrels',
    'menu.cartons': 'Cartons',
    'menu.modules': 'Modules',
    'menu.reports': 'Reports',
    'system.title': 'System',
    'system.users': 'Users',
    'system.edges': 'Devices',
    'system.ota': 'Updates',
    'header.online': 'Online',
    'header.offline': 'Offline',
    'header.onlineTip': 'Local network is reachable',
    'header.offlineTip': 'Local network is down; data may not sync',
    'header.toDark': 'Switch to dark theme',
    'header.toLight': 'Switch to light theme',
    'header.logout': 'Sign out',
    'header.lang': 'Language',
    'login.username': 'Username',
    'login.password': 'Password',
    'login.submit': 'Sign in',
    'login.welcome': 'Welcome, {name}',
    'role.admin': 'Administrator',
    'role.operator': 'Operator',
    'role.inspector': 'Inspector',
    'role.viewer': 'Viewer',
  },
}

interface I18nContextValue {
  lang: Lang
  setLang: (lang: Lang) => void
  t: (key: string, params?: Record<string, string | number>) => string
}

const I18nContext = createContext<I18nContextValue>({
  lang: 'zh',
  setLang: () => undefined,
  t: (key) => key,
})

export function I18nProvider({ children }: { children: React.ReactNode }) {
  const [lang, setLang] = useState<Lang>(() =>
    localStorage.getItem(STORAGE_KEY) === 'en' ? 'en' : 'zh',
  )

  useEffect(() => {
    localStorage.setItem(STORAGE_KEY, lang)
    document.documentElement.lang = lang === 'zh' ? 'zh-CN' : 'en'
  }, [lang])

  const value = useMemo<I18nContextValue>(() => {
    const t = (key: string, params?: Record<string, string | number>) => {
      // 缺失键回退中文，再回退键名：英文未覆盖时界面仍可读。
      const template = dict[lang][key] ?? dict.zh[key] ?? key
      if (!params) return template
      return template.replace(/\{(\w+)\}/g, (_, name: string) =>
        params[name] === undefined ? `{${name}}` : String(params[name]),
      )
    }
    return { lang, setLang, t }
  }, [lang])

  return <I18nContext.Provider value={value}>{children}</I18nContext.Provider>
}

export function useI18n(): I18nContextValue {
  return useContext(I18nContext)
}
