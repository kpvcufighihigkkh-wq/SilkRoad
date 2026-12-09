import { useState } from 'react'
import { Button, Card, Form, Input, message, Typography } from 'antd'
import { LockOutlined, UserOutlined } from '@ant-design/icons'
import { useLocation, useNavigate } from 'react-router-dom'
import { login } from '@/api/auth'
import { saveSession } from '@/auth/session'
import { useI18n } from '@/i18n'

const { Title, Text } = Typography

interface LoginForm {
  username: string
  password: string
}

export default function LoginPage() {
  const navigate = useNavigate()
  const location = useLocation()
  const [loading, setLoading] = useState(false)
  const { t } = useI18n()

  const from = (location.state as { from?: string } | null)?.from ?? '/lots'

  const onFinish = async (values: LoginForm) => {
    setLoading(true)
    try {
      const { token, user } = await login(values)
      saveSession(token, user)
      message.success(t('login.welcome', { name: user.full_name }))
      navigate(from, { replace: true })
    } catch (err) {
      // 401 的 message 由后端给出（用户名或密码错误 / 用户已禁用），
      // 直接展示比前端再写一套文案更准确。
      message.error(err instanceof Error ? err.message : '登录失败')
    } finally {
      setLoading(false)
    }
  }

  return (
    <div
      className="login-page"
      style={{
        height: '100%',
        display: 'grid',
        placeItems: 'center',
      }}
    >
      <Card style={{ width: 360 }}>
        <Title level={3} style={{ textAlign: 'center', marginBottom: 4 }}>
          {t('app.name')}
        </Title>
        <Text type="secondary" style={{ display: 'block', textAlign: 'center', marginBottom: 24 }}>
          {t('app.subtitle')}
        </Text>

        <Form<LoginForm> layout="vertical" onFinish={onFinish} autoComplete="off">
          <Form.Item
            name="username"
            label={t('login.username')}
            rules={[{ required: true, message: t('login.username') }]}
          >
            <Input prefix={<UserOutlined />} placeholder={t('login.username')} autoFocus />
          </Form.Item>

          <Form.Item
            name="password"
            label={t('login.password')}
            rules={[{ required: true, message: t('login.password') }]}
          >
            <Input.Password prefix={<LockOutlined />} placeholder={t('login.password')} />
          </Form.Item>

          <Form.Item style={{ marginBottom: 0 }}>
            <Button type="primary" htmlType="submit" block loading={loading}>
              {t('login.submit')}
            </Button>
          </Form.Item>
        </Form>
      </Card>
    </div>
  )
}
