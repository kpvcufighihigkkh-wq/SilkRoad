import { useCallback, useEffect, useState } from 'react'
import {
  Alert,
  Button,
  Card,
  Descriptions,
  Form,
  Input,
  Modal,
  Select,
  Space,
  Switch,
  Table,
  Tag,
  Timeline,
  Typography,
  Upload,
  message,
} from 'antd'
import type { UploadFile } from 'antd/es/upload/interface'
import type { ColumnsType } from 'antd/es/table'
import { CloudUploadOutlined, ReloadOutlined, SendOutlined } from '@ant-design/icons'
import dayjs from 'dayjs'
import {
  formatBytes,
  createUpdateTasks,
  listReleases,
  listTaskEvents,
  listTasks,
  uploadRelease,
  OTA_STATUS_COLOR,
  OTA_STATUS_LABEL,
  type OTARelease,
  type OTATask,
  type OTATaskEvent,
  type OTATaskStatus,
} from '@/api/ota'
import { listEdges, type Edge } from '@/api/edges'
import { useRealtime } from '@/api/realtime'

const { Text } = Typography

/** 与服务端 MaxReleaseUploadSize 一致（512 MiB）。 */
const MAX_UPLOAD_BYTES = 512 * 1024 * 1024

interface UploadFormValues {
  version: string
  notes?: string
  signature?: string
}

interface DispatchFormValues {
  edge_codes?: string[]
  forced?: boolean
}

/**
 * 系统更新（ADR-22 / CTR-080 ~ CTR-085）。
 *
 * 页面只做三件事：上传版本包、选择目标边端下发、查看任务状态。
 * 安装动作由边端的 OTA_HOOK 执行，这里不提供「远程执行命令」入口 ——
 * 中心不应具备让边端运行任意程序的能力。
 */
export default function SystemOtaPage() {
  const [releases, setReleases] = useState<OTARelease[]>([])
  const [tasks, setTasks] = useState<OTATask[]>([])
  const [loadingReleases, setLoadingReleases] = useState(false)
  const [loadingTasks, setLoadingTasks] = useState(false)

  const [uploadOpen, setUploadOpen] = useState(false)
  const [uploading, setUploading] = useState(false)
  const [uploadFile, setUploadFile] = useState<File | null>(null)
  const [fileList, setFileList] = useState<UploadFile[]>([])
  const [uploadForm] = Form.useForm<UploadFormValues>()

  const [dispatchRelease, setDispatchRelease] = useState<OTARelease | null>(null)
  const [dispatching, setDispatching] = useState(false)
  const [edges, setEdges] = useState<Edge[]>([])
  const [dispatchForm] = Form.useForm<DispatchFormValues>()

  const [statusFilter, setStatusFilter] = useState<OTATaskStatus | undefined>()
  const [edgeFilter, setEdgeFilter] = useState('')
  const [releaseFilter, setReleaseFilter] = useState<string | undefined>()

  const [detailTask, setDetailTask] = useState<OTATask | null>(null)
  const [events, setEvents] = useState<OTATaskEvent[]>([])
  const [loadingEvents, setLoadingEvents] = useState(false)

  const loadReleases = useCallback(async () => {
    setLoadingReleases(true)
    try {
      setReleases(await listReleases())
    } catch (err) {
      message.error(err instanceof Error ? err.message : '加载版本包失败')
    } finally {
      setLoadingReleases(false)
    }
  }, [])

  const loadTasks = useCallback(async () => {
    setLoadingTasks(true)
    try {
      setTasks(
        await listTasks({
          release_id: releaseFilter,
          edge_code: edgeFilter.trim() || undefined,
          status: statusFilter,
        }),
      )
    } catch (err) {
      message.error(err instanceof Error ? err.message : '加载更新任务失败')
    } finally {
      setLoadingTasks(false)
    }
  }, [releaseFilter, edgeFilter, statusFilter])

  useEffect(() => {
    void loadReleases()
  }, [loadReleases])

  useEffect(() => {
    void loadTasks()
  }, [loadTasks])

  // 推送只用来触发重载：任务状态由边端上报，页面不做本地推测。
  const { connected } = useRealtime((ev) => {
    if (ev.type === 'ota.update' || ev.type === 'ota.task') {
      void loadReleases()
      void loadTasks()
    }
  })

  const openUpload = () => {
    uploadForm.resetFields()
    setUploadFile(null)
    setFileList([])
    setUploadOpen(true)
  }

  const submitUpload = async () => {
    const values = await uploadForm.validateFields()
    if (!uploadFile) {
      message.error('请选择版本包文件')
      return
    }
    if (uploadFile.size > MAX_UPLOAD_BYTES) {
      message.error(`版本包不能超过 ${formatBytes(MAX_UPLOAD_BYTES)}`)
      return
    }

    setUploading(true)
    try {
      await uploadRelease({
        version: values.version.trim(),
        notes: values.notes,
        signature: values.signature?.trim() || undefined,
        file: uploadFile,
      })
      message.success('版本包已上传')
      setUploadOpen(false)
      void loadReleases()
    } catch (err) {
      message.error(err instanceof Error ? err.message : '上传失败')
    } finally {
      setUploading(false)
    }
  }

  const openDispatch = async (release: OTARelease) => {
    setDispatchRelease(release)
    dispatchForm.setFieldsValue({ edge_codes: [], forced: false })
    try {
      const res = await listEdges({ page: 1, page_size: 100 })
      setEdges(res.list)
    } catch (err) {
      message.error(err instanceof Error ? err.message : '加载设备列表失败')
    }
  }

  const submitDispatch = async () => {
    if (!dispatchRelease) return
    const values = await dispatchForm.validateFields()
    const target = values.edge_codes?.length ? values.edge_codes : '全部已注册边端'

    Modal.confirm({
      title: `下发版本 ${dispatchRelease.version}？`,
      content: (
        <Space direction="vertical" size={4}>
          <Text>目标：{Array.isArray(target) ? target.join('、') : target}</Text>
          {values.forced ? (
            <Text type="warning">已勾选强制：边端将跳过版本比较，可用于回滚。</Text>
          ) : (
            <Text type="secondary">边端会自行比较版本，仅在目标版本更新时下载。</Text>
          )}
        </Space>
      ),
      okText: '确认下发',
      cancelText: '取消',
      onOk: async () => {
        setDispatching(true)
        try {
          const created = await createUpdateTasks(
            dispatchRelease.id,
            values.edge_codes ?? [],
            !!values.forced,
          )
          if (created.length === 0) {
            message.info('目标边端已有未结束的同类任务，未重复创建')
          } else {
            message.success(`已创建 ${created.length} 条更新任务`)
          }
          setDispatchRelease(null)
          void loadTasks()
          void loadReleases()
        } catch (err) {
          message.error(err instanceof Error ? err.message : '下发失败')
        } finally {
          setDispatching(false)
        }
      },
    })
  }

  const openTaskDetail = async (task: OTATask) => {
    setDetailTask(task)
    setEvents([])
    setLoadingEvents(true)
    try {
      setEvents(await listTaskEvents(task.id))
    } catch (err) {
      message.error(err instanceof Error ? err.message : '加载任务轨迹失败')
    } finally {
      setLoadingEvents(false)
    }
  }

  const releaseColumns: ColumnsType<OTARelease> = [
    { title: '版本', dataIndex: 'version', render: (v: string) => <span className="mono">{v}</span> },
    { title: '文件', dataIndex: 'file_name', ellipsis: true },
    { title: '大小', dataIndex: 'size', width: 100, render: (v: number) => formatBytes(v) },
    {
      title: 'SHA256',
      dataIndex: 'sha256',
      width: 150,
      render: (v: string) => (
        <Text className="mono" title={v} copyable={{ text: v }}>
          {v.slice(0, 12)}…
        </Text>
      ),
    },
    { title: '说明', dataIndex: 'notes', ellipsis: true, render: (v?: string) => v || '—' },
    {
      title: '签名',
      dataIndex: 'signature',
      width: 80,
      render: (v?: string) =>
        v ? <Tag color="green">已签名</Tag> : <Tag>未签名</Tag>,
    },
    {
      title: '任务数',
      dataIndex: 'task_count',
      width: 80,
    },
    {
      title: '上传时间',
      dataIndex: 'created_at',
      width: 160,
      render: (v: string) => dayjs(v).format('YYYY-MM-DD HH:mm'),
    },
    {
      title: '操作',
      key: 'actions',
      width: 100,
      render: (_, r) => (
        <Button size="small" type="link" icon={<SendOutlined />} onClick={() => void openDispatch(r)}>
          下发
        </Button>
      ),
    },
  ]

  const taskColumns: ColumnsType<OTATask> = [
    { title: '版本', dataIndex: 'version', render: (v: string) => <span className="mono">{v}</span> },
    { title: '边端', dataIndex: 'edge_code', render: (v: string) => <span className="mono">{v}</span> },
    {
      title: '状态',
      dataIndex: 'status',
      render: (v: OTATaskStatus) => <Tag color={OTA_STATUS_COLOR[v]}>{OTA_STATUS_LABEL[v]}</Tag>,
    },
    {
      title: '强制',
      dataIndex: 'forced',
      width: 80,
      render: (v: boolean) => (v ? <Tag color="warning">是</Tag> : '—'),
    },
    {
      title: '说明',
      dataIndex: 'message',
      ellipsis: true,
      render: (v?: string) => v || '—',
    },
    {
      title: '更新时间',
      dataIndex: 'updated_at',
      width: 160,
      render: (v: string) => dayjs(v).format('YYYY-MM-DD HH:mm'),
    },
    {
      title: '操作',
      key: 'actions',
      width: 80,
      render: (_, t) => (
        <Button size="small" type="link" onClick={() => void openTaskDetail(t)}>
          轨迹
        </Button>
      ),
    },
  ]

  return (
    <Space direction="vertical" size={16} style={{ width: '100%' }}>
      <Card
        title="版本包"
        extra={
          <Space>
            <Button icon={<ReloadOutlined />} onClick={() => void loadReleases()}>
              刷新
            </Button>
            <Button type="primary" icon={<CloudUploadOutlined />} onClick={openUpload}>
              上传版本包
            </Button>
          </Space>
        }
      >
        <Table<OTARelease>
          rowKey="id"
          columns={releaseColumns}
          dataSource={releases}
          loading={loadingReleases}
          size="middle"
          pagination={false}
          scroll={{ x: 900 }}
        />
      </Card>

      <Card
        title={
          <Space>
            更新任务
            <Tag color={connected ? 'success' : 'default'}>
              {connected ? '实时' : '实时未连接'}
            </Tag>
          </Space>
        }
        extra={
          <Space wrap>
            <Select<OTATaskStatus | 'all'>
              value={statusFilter ?? 'all'}
              style={{ width: 120 }}
              onChange={(v) => setStatusFilter(v === 'all' ? undefined : v)}
              options={[
                { label: '全部状态', value: 'all' },
                ...(Object.keys(OTA_STATUS_LABEL) as OTATaskStatus[]).map((s) => ({
                  label: OTA_STATUS_LABEL[s],
                  value: s,
                })),
              ]}
            />
            <Select<string>
              value={releaseFilter ?? ''}
              style={{ width: 150 }}
              onChange={(v) => setReleaseFilter(v || undefined)}
              options={[
                { label: '全部版本', value: '' },
                ...releases.map((r) => ({ label: r.version, value: r.id })),
              ]}
            />
            <Input
              allowClear
              placeholder="边端编码"
              style={{ width: 140 }}
              value={edgeFilter}
              onChange={(e) => setEdgeFilter(e.target.value)}
              onPressEnter={() => void loadTasks()}
            />
            <Button icon={<ReloadOutlined />} onClick={() => void loadTasks()}>
              刷新
            </Button>
          </Space>
        }
      >
        <Table<OTATask>
          rowKey="id"
          columns={taskColumns}
          dataSource={tasks}
          loading={loadingTasks}
          size="middle"
          pagination={false}
          scroll={{ x: 900 }}
        />
      </Card>

      <Modal
        title="上传版本包"
        open={uploadOpen}
        onOk={submitUpload}
        onCancel={() => setUploadOpen(false)}
        okText="上传"
        cancelText="取消"
        confirmLoading={uploading}
        destroyOnHidden
      >
        <Alert
          type="info"
          showIcon
          style={{ marginBottom: 16 }}
          message="版本号必须严格递增（如 1.2.3），上传后不可修改或覆盖。"
        />
        <Form<UploadFormValues> form={uploadForm} layout="vertical" autoComplete="off">
          <Form.Item
            name="version"
            label="版本号"
            rules={[
              { required: true, message: '请输入版本号' },
              { pattern: /^\d{1,9}\.\d{1,9}\.\d{1,9}$/, message: '格式必须是 主.次.修订，如 1.2.3' },
            ]}
          >
            <Input placeholder="例如 1.2.3" />
          </Form.Item>
          <Form.Item
            label="版本包文件"
            required
            extra={`大小上限 ${formatBytes(MAX_UPLOAD_BYTES)}；SHA256 由服务端计算。`}
          >
            <Upload
              beforeUpload={(f) => {
                setUploadFile(f)
                return false
              }}
              onRemove={() => setUploadFile(null)}
              fileList={fileList}
              onChange={({ fileList: list }) => setFileList(list.slice(-1))}
              maxCount={1}
            >
              <Button icon={<CloudUploadOutlined />}>选择文件</Button>
            </Upload>
          </Form.Item>
          <Form.Item
            name="signature"
            label="Ed25519 签名"
            extra="可选。发布方对包 SHA256 的 64 字节摘要签名后以 base64 填写；边端配置 OTA_PUBLIC_KEY 后强制校验。"
          >
            <Input.TextArea rows={2} className="mono" placeholder="base64 签名，可留空" />
          </Form.Item>
          <Form.Item name="notes" label="发布说明">
            <Input.TextArea rows={2} placeholder="可选，例如变更点与回滚方式" />
          </Form.Item>
        </Form>
      </Modal>

      <Modal
        title={`下发版本 ${dispatchRelease?.version ?? ''}`}
        open={!!dispatchRelease}
        onOk={submitDispatch}
        onCancel={() => setDispatchRelease(null)}
        okText="下发"
        cancelText="取消"
        confirmLoading={dispatching}
        destroyOnHidden
      >
        <Form<DispatchFormValues> form={dispatchForm} layout="vertical" autoComplete="off">
          <Form.Item
            name="edge_codes"
            label="目标边端"
            extra="不选择表示全部已注册边端。"
          >
            <Select
              mode="multiple"
              allowClear
              placeholder="留空 = 全部边端"
              optionFilterProp="label"
              options={edges.map((e) => ({
                label: `${e.edge_code}（${e.edge_name}）`,
                value: e.edge_code,
              }))}
            />
          </Form.Item>
          <Form.Item
            name="forced"
            label="强制下发"
            valuePropName="checked"
            extra="勾选后边端跳过版本比较，可用于回滚到旧版本。"
          >
            <Switch />
          </Form.Item>
        </Form>
      </Modal>

      <Modal
        title={`任务轨迹：${detailTask?.edge_code ?? ''}`}
        open={!!detailTask}
        onCancel={() => setDetailTask(null)}
        footer={
          <Button type="primary" onClick={() => setDetailTask(null)}>
            关闭
          </Button>
        }
        width={640}
        destroyOnHidden
      >
        {detailTask && (
          <Space direction="vertical" size={16} style={{ width: '100%' }}>
            <Descriptions column={2} size="small" bordered>
              <Descriptions.Item label="版本">{detailTask.version}</Descriptions.Item>
              <Descriptions.Item label="边端">
                <span className="mono">{detailTask.edge_code}</span>
              </Descriptions.Item>
              <Descriptions.Item label="当前状态">
                <Tag color={OTA_STATUS_COLOR[detailTask.status]}>
                  {OTA_STATUS_LABEL[detailTask.status]}
                </Tag>
              </Descriptions.Item>
              <Descriptions.Item label="强制">
                {detailTask.forced ? <Tag color="warning">是</Tag> : '否'}
              </Descriptions.Item>
              <Descriptions.Item label="创建时间" span={2}>
                {dayjs(detailTask.created_at).format('YYYY-MM-DD HH:mm:ss')}
              </Descriptions.Item>
            </Descriptions>
            <Timeline
              pending={loadingEvents ? '加载中…' : undefined}
              items={events.map((e) => ({
                color:
                  e.to_status === 'failed'
                    ? 'red'
                    : e.to_status === 'installed'
                      ? 'green'
                      : 'blue',
                children: (
                  <Space direction="vertical" size={2}>
                    <Text>
                      {e.from_status
                        ? `${OTA_STATUS_LABEL[e.from_status as OTATaskStatus] ?? e.from_status} → ${
                            OTA_STATUS_LABEL[e.to_status] ?? e.to_status
                          }`
                        : OTA_STATUS_LABEL[e.to_status] ?? e.to_status}
                    </Text>
                    {e.message && <Text type="secondary">{e.message}</Text>}
                    <Text type="secondary">
                      {dayjs(e.created_at).format('YYYY-MM-DD HH:mm:ss')}
                    </Text>
                  </Space>
                ),
              }))}
            />
          </Space>
        )}
      </Modal>
    </Space>
  )
}
