import { useCallback, useEffect, useRef, useState } from 'react'
import {
  Button,
  Card,
  Col,
  DatePicker,
  Empty,
  Input,
  Progress,
  Row,
  Space,
  Statistic,
  Table,
  Tag,
  Typography,
  message,
} from 'antd'
import { ReloadOutlined } from '@ant-design/icons'
import type { ColumnsType } from 'antd/es/table'
import dayjs, { type Dayjs } from 'dayjs'
import {
  fetchMachineOperator,
  fetchPOYToDTY,
  fetchProductionOverview,
  fetchQualityDistribution,
  fetchSPC,
  type DefectCount,
  type DimensionStat,
  type EdgeLotStat,
  type GradeCount,
  type InspectorStat,
  type LotStatusStat,
  type LotTraceSummary,
  type MachineOperator,
  type OperatorStat,
  type POYToDTYTrace,
  type ProductTypeStat,
  type ProductionOverview,
  type QualityDistribution,
  type SPC,
  type SPCPoint,
  type SpinningLineStat,
} from '@/api/reports'
import { useRealtime } from '@/api/realtime'

const { Title } = Typography
const { RangePicker } = DatePicker

/** 后端缺省窗口是最近 7 天，这里与之保持一致，避免前后端口径不一致。 */
const DEFAULT_DAYS = 7

const gradeColumns: ColumnsType<GradeCount> = [
  { title: '等级', dataIndex: 'grade', render: (v: string) => <Tag>{v}</Tag> },
  {
    title: '数量',
    dataIndex: 'count',
    align: 'right',
    render: (v: number) => v.toLocaleString(),
  },
]

const defectColumns: ColumnsType<DefectCount> = [
  { title: '缺陷原因', dataIndex: 'defect_reason' },
  {
    title: '次数',
    dataIndex: 'count',
    align: 'right',
    render: (v: number) => v.toLocaleString(),
  },
]

const dimensionColumns: ColumnsType<DimensionStat> = [
  { title: '质检项', dataIndex: 'dimension' },
  {
    title: '合格',
    dataIndex: 'pass_count',
    align: 'right',
    render: (v: number) => v.toLocaleString(),
  },
  {
    title: '不合格',
    dataIndex: 'fail_count',
    align: 'right',
    render: (v: number) => v.toLocaleString(),
  },
  {
    title: '未检',
    dataIndex: 'na_count',
    align: 'right',
    // 「未检」是中性事实，不是缺陷 —— 用弱化色，避免被读成一条不合格记录。
    render: (v: number) => <span style={{ color: '#8c8c8c' }}>{v.toLocaleString()}</span>,
  },
  {
    title: '合格率',
    dataIndex: 'qualified_rate',
    align: 'right',
    // 分母不含「未检」；这里直接展示后端算好的值，不用三个计数重算。
    render: (v: number) => `${(Math.round(v * 1000) / 10).toFixed(1)}%`,
  },
]

const lineColumns: ColumnsType<SpinningLineStat> = [
  {
    title: '机台',
    dataIndex: 'spinning_line_id',
    // 名称由报表在 Center 本地关联线体表得出；查不到时回退显示 ID 前 8 位，
    // 而不是留空 —— 运维仍需要一个能拿去排查的句柄。
    render: (_id: string, row) =>
      row.spinning_line_name ? (
        <span>{row.spinning_line_name}</span>
      ) : (
        <Space size={4}>
          <span className="mono">{row.spinning_line_id.slice(0, 8)}</span>
          <Tag color="default">未匹配</Tag>
        </Space>
      ),
  },
  {
    title: '落纱数',
    dataIndex: 'doffing_count',
    align: 'right',
    render: (v: number) => v.toLocaleString(),
  },
  {
    title: '实际重量 (kg)',
    dataIndex: 'actual_weight',
    align: 'right',
    render: (v: number) => v.toLocaleString(undefined, { maximumFractionDigits: 1 }),
  },
]

const operatorColumns: ColumnsType<OperatorStat> = [
  {
    title: '操作员',
    dataIndex: 'operator_id',
    // null 组是「未记录操作员」的落纱，必须显式展示，不能丢。
    render: (v: string | null) =>
      v ? <span className="mono">{v.slice(0, 8)}</span> : <Tag color="default">未记录</Tag>,
  },
  {
    title: '落纱数',
    dataIndex: 'doffing_count',
    align: 'right',
    render: (v: number) => v.toLocaleString(),
  },
]

/** 批次状态的中文标签与颜色，与后端 lot.status 枚举一一对应。 */
const STATUS_LABELS: Record<string, { label: string; color: string }> = {
  in_progress: { label: '生产中', color: 'processing' },
  paused: { label: '已暂停', color: 'warning' },
  completed: { label: '已完工', color: 'success' },
  cancelled: { label: '已取消', color: 'default' },
}

const statusColumns: ColumnsType<LotStatusStat> = [
  {
    title: '状态',
    dataIndex: 'status',
    render: (v: string) => {
      const s = STATUS_LABELS[v] ?? { label: v, color: 'default' }
      return <Tag color={s.color}>{s.label}</Tag>
    },
  },
  {
    title: '批次数',
    dataIndex: 'lot_count',
    align: 'right',
    render: (v: number) => v.toLocaleString(),
  },
  {
    title: '计划量',
    dataIndex: 'planned_quantity',
    align: 'right',
    render: (v: number) => v.toLocaleString(),
  },
  {
    title: '实际量',
    dataIndex: 'actual_quantity',
    align: 'right',
    render: (v: number) => v.toLocaleString(),
  },
]

const productColumns: ColumnsType<ProductTypeStat> = [
  { title: '产品类型', dataIndex: 'product_type', render: (v: string) => <Tag>{v}</Tag> },
  {
    title: '批次数',
    dataIndex: 'lot_count',
    align: 'right',
    render: (v: number) => v.toLocaleString(),
  },
  {
    title: '计划量',
    dataIndex: 'planned_quantity',
    align: 'right',
    render: (v: number) => v.toLocaleString(),
  },
  {
    title: '实际量',
    dataIndex: 'actual_quantity',
    align: 'right',
    render: (v: number) => v.toLocaleString(),
  },
]

const edgeColumns: ColumnsType<EdgeLotStat> = [
  {
    title: '来源设备',
    dataIndex: 'edge_id',
    // null 组是「未记录来源」的批次，必须显式展示，不能丢。
    render: (v: string | null) =>
      v ? <span className="mono">{v.slice(0, 8)}</span> : <Tag color="default">未记录</Tag>,
  },
  {
    title: '批次数',
    dataIndex: 'lot_count',
    align: 'right',
    render: (v: number) => v.toLocaleString(),
  },
  {
    title: '计划量',
    dataIndex: 'planned_quantity',
    align: 'right',
    render: (v: number) => v.toLocaleString(),
  },
  {
    title: '实际量',
    dataIndex: 'actual_quantity',
    align: 'right',
    render: (v: number) => v.toLocaleString(),
  },
]

const inspectorColumns: ColumnsType<InspectorStat> = [
  {
    title: '检测员',
    dataIndex: 'inspector_id',
    render: (v: string | null) =>
      v ? <span className="mono">{v.slice(0, 8)}</span> : <Tag color="default">未记录</Tag>,
  },
  {
    title: '工检数',
    dataIndex: 'inspection_count',
    align: 'right',
    render: (v: number) => v.toLocaleString(),
  },
]

/** POY→DTY 追溯结果表（CTR-015）。 */
const traceColumns: ColumnsType<LotTraceSummary> = [
  { title: 'DTY 批次', dataIndex: 'lot_number' },
  {
    title: '状态',
    dataIndex: 'status',
    render: (v: string) => <Tag>{v}</Tag>,
  },
  {
    title: '计划 / 实际',
    align: 'right',
    render: (_, r) => `${r.planned_quantity} / ${r.actual_quantity}`,
  },
  {
    title: '丝锭数',
    dataIndex: 'bobbin_count',
    align: 'right',
  },
  {
    title: '等级分布',
    render: (_, r) =>
      r.grade_counts.length > 0 ? (
        r.grade_counts.map((g) => (
          <Tag key={g.grade} color="blue">
            {g.grade}×{g.count}
          </Tag>
        ))
      ) : (
        <Tag color="default">无质检</Tag>
      ),
  },
  {
    title: '开工时间',
    dataIndex: 'start_time',
    render: (v?: string) => (v ? dayjs(v).format('MM-DD HH:mm') : '-'),
  },
]

/**
 * 轻量 SVG 控制图（CTR-012）。
 *
 * 不引入图表库：本页只需要折线 + 三条参考线，一个 viewBox 就够，
 * 避免为一个报表端点增加几百 KB 的前端依赖。越限点画红并放大。
 */
function SPCChart({ points, mean, ucl, lcl }: { points: SPCPoint[]; mean: number; ucl: number; lcl: number }) {
  const width = 760
  const height = 220
  const pad = 40
  if (points.length === 0) return null

  const values = points.map((p) => p.value)
  const min = Math.min(...values, lcl)
  const max = Math.max(...values, ucl)
  const span = max - min || 1
  const x = (i: number) =>
    points.length === 1
      ? width / 2
      : pad + (i * (width - pad * 2)) / (points.length - 1)
  const y = (v: number) => pad + ((max - v) / span) * (height - pad * 2)
  const line = points.map((p, i) => `${x(i)},${y(p.value)}`).join(' ')

  const refs = [
    { v: ucl, label: 'UCL', color: '#cf1322' },
    { v: mean, label: '均值', color: '#1677ff' },
    { v: lcl, label: 'LCL', color: '#cf1322' },
  ]

  return (
    <svg
      viewBox={`0 0 ${width} ${height}`}
      style={{ width: '100%', height: 'auto' }}
      role="img"
      aria-label="SPC 控制图"
    >
      {refs.map((ref) => (
        <g key={ref.label}>
          <line
            x1={pad}
            x2={width - pad}
            y1={y(ref.v)}
            y2={y(ref.v)}
            stroke={ref.color}
            strokeWidth={1}
            strokeDasharray="4 4"
          />
          <text x={pad - 6} y={y(ref.v)} textAnchor="end" fontSize={11} fill={ref.color}>
            {ref.label}
          </text>
        </g>
      ))}
      <polyline points={line} fill="none" stroke="#595959" strokeWidth={1.5} />
      {points.map((p, i) => (
        <circle
          key={`${p.inspected_at}-${i}`}
          cx={x(i)}
          cy={y(p.value)}
          r={p.violation ? 4 : 2.5}
          fill={p.violation ? '#cf1322' : '#595959'}
        >
          <title>
            {`${dayjs(p.inspected_at).format('MM-DD HH:mm')} ${p.lot_number || '-'} #${p.bobbin_number || '-'}：${p.value}${p.violation ? '（越限）' : ''}`}
          </title>
        </circle>
      ))}
    </svg>
  )
}

export default function ReportsPage() {
  // 区间状态用 Dayjs 保存，提交时再转 RFC3339。
  const [range, setRange] = useState<[Dayjs, Dayjs]>(() => [
    dayjs().subtract(DEFAULT_DAYS, 'day'),
    dayjs(),
  ])
  const [quality, setQuality] = useState<QualityDistribution | null>(null)
  const [machine, setMachine] = useState<MachineOperator | null>(null)
  const [production, setProduction] = useState<ProductionOverview | null>(null)
  const [spc, setSpc] = useState<SPC | null>(null)
  const [traceNo, setTraceNo] = useState('')
  const [trace, setTrace] = useState<POYToDTYTrace | null>(null)
  const [traceLoading, setTraceLoading] = useState(false)
  const [loading, setLoading] = useState(false)

  const load = useCallback(async (r: [Dayjs, Dayjs]) => {
    setLoading(true)
    try {
      // 四个看板可以并行拉取：它们互不依赖。
      const query = { start: r[0].toISOString(), end: r[1].toISOString() }
      const [p, q, m, s] = await Promise.all([
        fetchProductionOverview(query),
        fetchQualityDistribution(query),
        fetchMachineOperator(query),
        fetchSPC(query),
      ])
      setProduction(p)
      setQuality(q)
      setMachine(m)
      setSpc(s)
    } catch (err) {
      message.error(err instanceof Error ? err.message : '加载报表失败')
    } finally {
      setLoading(false)
    }
  }, [])

  // 进入页面拉取一次。按 spec §5.3 不做定时刷新；数据上传落地后由
  // WebSocket 推送触发一次重载（见下方 useRealtime）。
  useEffect(() => {
    void load(range)
    // 仅在挂载时拉取；后续区间变化由用户点「查询」触发。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  // 数据上传落地后自动刷新（ADR-13 / FE-005）。
  //
  // 上报通常成批到达，500ms 内合并为一次重载：每次事件都拉三张某
  // 百万行聚合报表，会让看板自己把数据库压满。
  const rangeRef = useRef(range)
  rangeRef.current = range
  const reloadTimer = useRef<number | undefined>(undefined)
  const { connected: realtimeConnected } = useRealtime((ev) => {
    if (ev.type !== 'data.applied') return
    if (reloadTimer.current) window.clearTimeout(reloadTimer.current)
    reloadTimer.current = window.setTimeout(() => {
      void load(rangeRef.current)
    }, 500)
  })
  useEffect(
    () => () => {
      if (reloadTimer.current) window.clearTimeout(reloadTimer.current)
    },
    [],
  )

  const onSearch = () => {
    if (!range?.[0] || !range?.[1]) {
      message.warning('请选择时间范围')
      return
    }
    // 后端上限 366 天，超限会返回 400；提前拦下给出更明确提示。
    if (range[1].diff(range[0], 'day') > 366) {
      message.warning('时间跨度不得超过 366 天')
      return
    }
    void load(range)
  }

  const resetRange = () => {
    const next: [Dayjs, Dayjs] = [dayjs().subtract(DEFAULT_DAYS, 'day'), dayjs()]
    setRange(next)
    void load(next)
  }

  // POY→DTY 追溯与统计区间无关：它按批次编号查单条链路（CTR-015）。
  const loadTrace = async () => {
    const number = traceNo.trim()
    if (!number) {
      message.warning('请输入 POY 批次编号')
      return
    }
    setTraceLoading(true)
    try {
      setTrace(await fetchPOYToDTY(number))
    } catch (err) {
      setTrace(null)
      message.error(err instanceof Error ? err.message : '追溯失败')
    } finally {
      setTraceLoading(false)
    }
  }

  const qualified = quality?.qualified
  const ratePercent = qualified ? Math.round(qualified.qualified_rate * 1000) / 10 : 0

  return (
    <Space direction="vertical" size={16} style={{ width: '100%' }}>
      <Card size="small">
        <Space wrap>
          <span>统计区间</span>
          <RangePicker
            showTime={{ format: 'HH:mm' }}
            format="YYYY-MM-DD HH:mm"
            value={range}
            onChange={(v) => {
              if (v?.[0] && v?.[1]) setRange([v[0], v[1]])
            }}
            allowClear={false}
          />
          <Button type="primary" onClick={onSearch} loading={loading}>
            查询
          </Button>
          <Button icon={<ReloadOutlined />} onClick={resetRange} loading={loading}>
            最近 7 天
          </Button>
          <Tag color={realtimeConnected ? 'green' : 'default'}>
            {realtimeConnected ? '实时' : '实时未连接'}
          </Tag>
        </Space>
      </Card>

      <Card title="生产概览" size="small" loading={loading}>
        {production && production.totals.lot_count > 0 ? (
          <>
            <Row gutter={16}>
              <Col xs={12} md={6}>
                <Statistic title="批次数" value={production.totals.lot_count} />
              </Col>
              <Col xs={12} md={6}>
                <Statistic
                  title="计划产量"
                  value={production.totals.planned_quantity}
                  valueStyle={{ color: '#595959' }}
                />
              </Col>
              <Col xs={12} md={6}>
                <Statistic title="实际产量" value={production.totals.actual_quantity} />
              </Col>
              <Col xs={12} md={6}>
                <Statistic
                  title="完成率"
                  value={Math.round(production.totals.completion_rate * 1000) / 10}
                  suffix="%"
                  valueStyle={{
                    color:
                      production.totals.completion_rate >= 0.95
                        ? '#3f8600'
                        : production.totals.completion_rate >= 0.7
                          ? '#d48806'
                          : '#cf1322',
                  }}
                />
              </Col>
            </Row>

            <Row gutter={16} style={{ marginTop: 16 }}>
              <Col xs={24} lg={8}>
                <Title level={5}>按状态</Title>
                <Table<LotStatusStat>
                  rowKey="status"
                  columns={statusColumns}
                  dataSource={production.by_status}
                  size="small"
                  pagination={false}
                />
              </Col>
              <Col xs={24} lg={8}>
                <Title level={5}>按产品类型</Title>
                <Table<ProductTypeStat>
                  rowKey="product_type"
                  columns={productColumns}
                  dataSource={production.by_product}
                  size="small"
                  pagination={false}
                />
              </Col>
              <Col xs={24} lg={8}>
                <Title level={5}>按来源设备</Title>
                <Table<EdgeLotStat>
                  // 分组键可空，rowKey 必须能唯一标识 null 组。
                  rowKey={(r) => r.edge_id ?? '__null__'}
                  columns={edgeColumns}
                  dataSource={production.by_edge}
                  size="small"
                  pagination={false}
                />
              </Col>
            </Row>
          </>
        ) : (
          <Empty
            image={Empty.PRESENTED_IMAGE_SIMPLE}
            description="区间内无批次。批次由 Edge 投产时创建，若长期为空请检查 Edge 是否已上报。"
          />
        )}
      </Card>

      <Card title="质量趋势（SPC 控制图）" size="small" loading={loading}>
        {spc && spc.sample_size > 0 ? (
          <>
            <Row gutter={16}>
              <Col xs={12} md={4}>
                <Statistic title="样本数" value={spc.sample_size} />
              </Col>
              <Col xs={12} md={4}>
                <Statistic title="均值" value={spc.mean} precision={3} />
              </Col>
              <Col xs={12} md={4}>
                <Statistic title="标准差" value={spc.stddev} precision={3} />
              </Col>
              <Col xs={12} md={4}>
                <Statistic title="UCL" value={spc.ucl} precision={3} />
              </Col>
              <Col xs={12} md={4}>
                <Statistic title="LCL" value={spc.lcl} precision={3} />
              </Col>
              <Col xs={12} md={4}>
                <Statistic
                  title="越限点"
                  value={spc.out_of_control}
                  valueStyle={{ color: spc.out_of_control > 0 ? '#cf1322' : '#3f8600' }}
                />
              </Col>
            </Row>
            <div style={{ marginTop: 12 }}>
              <SPCChart points={spc.points} mean={spc.mean} ucl={spc.ucl} lcl={spc.lcl} />
            </div>
            {spc.truncated ? (
              <Typography.Text type="secondary">
                图表仅显示最近 {spc.points.length} 个点；统计量基于区间内全部样本。
              </Typography.Text>
            ) : null}
          </>
        ) : (
          <Empty
            image={Empty.PRESENTED_IMAGE_SIMPLE}
            description="区间内无已评分质检记录（综合得分 final_score）"
          />
        )}
      </Card>

      <Card title="POY → DTY 追溯" size="small" loading={traceLoading}>
        <Space wrap>
          <Input
            placeholder="POY 批次编号，例如 POY-2026-001"
            value={traceNo}
            onChange={(e) => setTraceNo(e.target.value)}
            onPressEnter={() => void loadTrace()}
            style={{ width: 280 }}
            allowClear
          />
          <Button type="primary" onClick={() => void loadTrace()}>
            追溯
          </Button>
        </Space>

        {trace ? (
          <>
            <Row gutter={16} style={{ marginTop: 16 }}>
              <Col xs={12} md={6}>
                <Statistic title="POY 丝锭" value={trace.poy.bobbin_count} />
              </Col>
              <Col xs={12} md={6}>
                <Statistic title="下游 DTY 批次" value={trace.total_dty_lots} />
              </Col>
              <Col xs={12} md={6}>
                <Statistic title="DTY 丝锭合计" value={trace.total_dty_bobbins} />
              </Col>
              <Col xs={12} md={6}>
                <Statistic
                  title="POY 产品类型"
                  value={trace.poy.product_type}
                  valueStyle={{ fontSize: 20 }}
                />
              </Col>
            </Row>
            <Table<LotTraceSummary>
              style={{ marginTop: 16 }}
              rowKey="lot_number"
              columns={traceColumns}
              dataSource={trace.dty}
              size="small"
              pagination={false}
              locale={{ emptyText: '该 POY 批次暂无下游 DTY 批次（或在投产时未填写 source_lot_number）' }}
            />
          </>
        ) : (
          <Typography.Text type="secondary" style={{ display: 'block', marginTop: 12 }}>
            输入 POY 批次编号，查询其下游 DTY 批次与质量摘要。
          </Typography.Text>
        )}
      </Card>

      <Row gutter={16}>
        <Col xs={24} xl={12}>
          <Card title="质量分布" size="small" loading={loading}>
            {qualified ? (
              <>
                <Row gutter={16}>
                  <Col span={8}>
                    <Statistic
                      title="合格率"
                      value={ratePercent}
                      suffix="%"
                      // 口径提示：分母排除「未判定」，避免用户误以为不合格偏多。
                      valueStyle={{
                        color: ratePercent >= 90 ? '#3f8600' : ratePercent >= 70 ? '#d48806' : '#cf1322',
                      }}
                    />
                  </Col>
                  <Col span={8}>
                    <Statistic title="已判定" value={qualified.qualified_count + qualified.unqualified_count} />
                  </Col>
                  <Col span={8}>
                    <Statistic
                      title="未判定"
                      value={qualified.unspecified_count}
                      valueStyle={{ color: qualified.unspecified_count > 0 ? '#d48806' : undefined }}
                    />
                  </Col>
                </Row>

                <div style={{ margin: '12px 0' }}>
                  <Progress
                    percent={ratePercent}
                    success={{ percent: ratePercent }}
                    format={() => `${qualified.qualified_count} 合格 / ${qualified.unqualified_count} 不合格`}
                  />
                </div>

                <Row gutter={16} style={{ marginBottom: 8 }}>
                  <Col span={12}>
                    {/* null 表示「区间内没有任何已录入评分的记录」。
                        显示成 0 分会和「全员 0 分」混淆，故用「—」占位。 */}
                    {quality?.average_score == null ? (
                      <Statistic title="平均分" value="—" />
                    ) : (
                      <Statistic title="平均分" value={quality.average_score} precision={2} suffix="分" />
                    )}
                  </Col>
                  <Col span={12}>
                    <Statistic title="评分样本" value={quality?.scored_count ?? 0} suffix="条" />
                  </Col>
                </Row>

                <Title level={5} style={{ marginTop: 16 }}>
                  等级分布
                </Title>
                {quality && quality.by_grade.length > 0 ? (
                  <Table<GradeCount>
                    rowKey="grade"
                    columns={gradeColumns}
                    dataSource={quality.by_grade}
                    size="small"
                    pagination={false}
                  />
                ) : (
                  <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description="区间内无质检记录" />
                )}

                <Title level={5} style={{ marginTop: 16 }}>
                  缺陷原因 Top {quality?.top_defects.length || 10}
                </Title>
                {quality && quality.top_defects.length > 0 ? (
                  <Table<DefectCount>
                    rowKey="defect_reason"
                    columns={defectColumns}
                    dataSource={quality.top_defects}
                    size="small"
                    pagination={false}
                  />
                ) : (
                  <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description="区间内无缺陷原因记录" />
                )}

                <Title level={5} style={{ marginTop: 16 }}>
                  质检项合格率
                </Title>
                {quality && quality.by_dimension.length > 0 ? (
                  <Table<DimensionStat>
                    rowKey="dimension"
                    columns={dimensionColumns}
                    dataSource={quality.by_dimension}
                    size="small"
                    pagination={false}
                  />
                ) : (
                  <Empty
                    image={Empty.PRESENTED_IMAGE_SIMPLE}
                    description="区间内无质检项记录（Edge 未录入质检项明细）"
                  />
                )}
              </>
            ) : (
              <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description="暂无数据" />
            )}
          </Card>
        </Col>

        <Col xs={24} xl={12}>
          <Card title="机台与操作员" size="small" loading={loading}>
            <Title level={5}>按机台产量</Title>
            {machine && machine.by_spinning_line.length > 0 ? (
              <Table<SpinningLineStat>
                rowKey="spinning_line_id"
                columns={lineColumns}
                dataSource={machine.by_spinning_line}
                size="small"
                pagination={false}
              />
            ) : (
              <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description="区间内无落纱记录" />
            )}

            <Title level={5} style={{ marginTop: 16 }}>
              按操作员落纱数
            </Title>
            {machine && machine.by_operator.length > 0 ? (
              <Table<OperatorStat>
                // 分组键可空，rowKey 必须能唯一标识 null 组。
                rowKey={(r) => r.operator_id ?? '__null__'}
                columns={operatorColumns}
                dataSource={machine.by_operator}
                size="small"
                pagination={false}
              />
            ) : (
              <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description="区间内无落纱记录" />
            )}

            <Title level={5} style={{ marginTop: 16 }}>
              按检测员工检数
            </Title>
            {machine && machine.by_inspector.length > 0 ? (
              <Table<InspectorStat>
                rowKey={(r) => r.inspector_id ?? '__null__'}
                columns={inspectorColumns}
                dataSource={machine.by_inspector}
                size="small"
                pagination={false}
              />
            ) : (
              <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description="区间内无质检记录" />
            )}
          </Card>
        </Col>
      </Row>

      <Card size="small">
        <Typography.Text type="secondary">
          统计口径：合格率按质检记录行计（复检各计一次），分母不含「未判定」；落纱统计已排除作废记录。
          {quality ? ` 当前区间 ${dayjs(quality.range.start).format('YYYY-MM-DD HH:mm')} ~ ${dayjs(quality.range.end).format('YYYY-MM-DD HH:mm')}。` : ''}
        </Typography.Text>
      </Card>
    </Space>
  )
}
