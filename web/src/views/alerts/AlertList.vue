<script setup lang="ts">
import { onMounted, ref, computed, watch, h } from 'vue'
import { useRouter } from 'vue-router'
import {
  NCard,
  NButton,
  NSpace,
  NTag,
  NModal,
  NForm,
  NFormItem,
  NInput,
  NSelect,
  NSwitch,
  NInputNumber,
  NPopconfirm,
  NTabs,
  NTabPane,
  NEmpty,
  useMessage,
  NIcon,
  NBadge,
  NRadioGroup,
  NRadioButton,
  NTooltip,
  NDataTable,
  type DataTableColumns,
} from 'naive-ui'
import {
  AddCircleOutline,
  RefreshOutline,
  TrashOutline,
  NotificationsOutline,
  WarningOutline,
  AlertCircleOutline,
  InformationCircleOutline,
  CheckmarkDoneOutline,
  ServerOutline,
  SparklesOutline,
  PaperPlaneOutline,
  CheckmarkCircleOutline,
  CloseCircleOutline,
  AppsOutline,
  ShieldCheckmarkOutline,
  GlobeOutline,
  ArchiveOutline,
  RibbonOutline,
  SettingsOutline,
} from '@vicons/ionicons5'
import type {
  AlertRule,
  RuleType,
  Severity,
  EventCategory,
  WebhookConfig,
  AlertEvent,
  WebhookTestResult,
  ScenarioItem,
  ScenarioPref,
} from '../../api/alerts'
import {
  listRules,
  createRule,
  updateRule,
  deleteRule,
  getWebhook,
  setWebhook,
  testWebhook,
  listScenarios,
  updateScenarios,
} from '../../api/alerts'
import { useWorkspaceStore } from '../../stores/workspace'
import { useNotificationStore } from '../../stores/notifications'
import { fmtDateTime } from '../../utils/time'
import { useTablePagination } from '../../composables/useTablePagination'

// KeepAlive 按组件名缓存页签视图，名字必须与 AppShell 里登记的一致
defineOptions({ name: 'AlertList' })

const router = useRouter()
const message = useMessage()
const workspace = useWorkspaceStore()
const notifStore = useNotificationStore()

const rules = ref<AlertRule[]>([])
const loading = ref(false)
const activeTab = ref('messages')

// Filter state for messages tab
const statusFilter = ref<'all' | 'unread' | 'resolved'>('all')
const categoryFilter = ref<'all' | EventCategory>('all')
const severityFilter = ref<string>('all')
const searchKeyword = ref('')

// Client-side paging for the message list. Events are held in the notification
// store (also used by the header bell), so paging slices that list rather than
// refetching — the store already caps history server-side.
const page = ref(1)
const pageSize = ref(20)

// Rule modal
const showRuleModal = ref(false)
const editingRule = ref<AlertRule | null>(null)
const ruleForm = ref({
  name: '',
  type: 'offline' as RuleType,
  severity: 'warning' as Severity,
  threshold: 90,
  duration: 0,
  metric: 'cpu',
  host_filter: '',
  group_filter: '',
  enabled: true,
})

// Webhook
const webhook = ref<WebhookConfig>({ url: '', secret: '', enabled: false, min_severity: '' })

// Scenarios
const scenarios = ref<ScenarioItem[]>([])
const scenarioPrefs = ref<Record<string, ScenarioPref>>({})
const loadingScenarios = ref(false)
const savingScenarios = ref(false)

const categoryMeta: Record<EventCategory, { label: string; tagType: 'default' | 'info' | 'success' | 'warning' | 'error' }> = {
  host: { label: '主机', tagType: 'info' },
  app: { label: '应用', tagType: 'success' },
  cert: { label: '证书', tagType: 'warning' },
  security: { label: '安全', tagType: 'error' },
  network: { label: '网络', tagType: 'info' },
  backup: { label: '备份', tagType: 'default' },
  system: { label: '系统', tagType: 'default' },
}

const categoryOptions = [
  { label: '全部分类', value: 'all' },
  { label: '主机', value: 'host' },
  { label: '应用', value: 'app' },
  { label: '证书', value: 'cert' },
  { label: '安全', value: 'security' },
  { label: '网络', value: 'network' },
  { label: '备份', value: 'backup' },
  { label: '系统', value: 'system' },
]

const probeCarrierOptions = [
  { label: '全部运营商（任一超阈值触发）', value: '' },
  { label: '电信', value: 'telecom' },
  { label: '联通', value: 'unicom' },
  { label: '移动', value: 'mobile' },
]

const webhookMinSeverityOptions = [
  { label: '全部级别 (Info+)', value: '' },
  { label: '仅警告及以上 (Warning+)', value: 'warning' },
  { label: '仅严重 (Critical)', value: 'critical' },
]

const ruleTypeOptions = [
  { label: '主机上线', value: 'online' },
  { label: '主机离线', value: 'offline' },
  { label: 'CPU 使用率高', value: 'cpu_high' },
  { label: '内存使用率高', value: 'mem_high' },
  { label: '磁盘使用率高', value: 'disk_high' },
  { label: '三网延迟高 (ms)', value: 'probe_latency_high' },
  { label: '三网丢包率高 (%)', value: 'probe_loss_high' },
  { label: 'AI 异常检测', value: 'anomaly' },
]

const anomalyMetricOptions = [
  { label: 'CPU 使用率', value: 'cpu' },
  { label: '内存使用率', value: 'mem' },
  { label: '网络接收速率', value: 'net_rx' },
  { label: '网络发送速率', value: 'net_tx' },
  { label: '磁盘读速率', value: 'disk_read' },
  { label: '磁盘写速率', value: 'disk_write' },
]

const severityOptions = [
  { label: '全部级别', value: 'all' },
  { label: '严重 (Critical)', value: 'critical' },
  { label: '警告 (Warning)', value: 'warning' },
  { label: '信息 (Info)', value: 'info' },
]

// Category and jump target are derived by the server (alert.InferCategory /
// InferTargetRoute) and shipped on every event, so the panel must not re-derive
// them: a second copy of the rules here drifts from the server the moment a new
// category or route is added.
function resolveEventCategory(e: AlertEvent): EventCategory {
  return e.category || 'host'
}

function resolveTargetRoute(e: AlertEvent): string {
  return e.target_route || ''
}

function eventTargetText(e: AlertEvent): string {
  return e.hostname || e.resource_name || e.host_id || '系统全局'
}

const filteredEvents = computed(() => {
  const list = notifStore.events.filter((e) => {
    // Status filter
    if (statusFilter.value === 'unread' && e.resolved) return false
    if (statusFilter.value === 'resolved' && !e.resolved) return false

    // Category filter
    if (categoryFilter.value !== 'all' && resolveEventCategory(e) !== categoryFilter.value) return false

    // Severity filter
    if (severityFilter.value !== 'all' && e.severity !== severityFilter.value) return false

    // Keyword filter
    if (searchKeyword.value.trim()) {
      const q = searchKeyword.value.trim().toLowerCase()
      const hostMatch = (e.hostname || '').toLowerCase().includes(q)
      const resMatch = (e.resource_name || '').toLowerCase().includes(q)
      const msgMatch = (e.message || '').toLowerCase().includes(q)
      const ruleMatch = (e.rule_name || '').toLowerCase().includes(q)
      if (!hostMatch && !resMatch && !msgMatch && !ruleMatch) return false
    }

    return true
  })
  // Newest first.
  const ts = (v?: string) => Date.parse(v || '') || 0
  list.sort((a, b) => ts(b.fired_at) - ts(a.fired_at))
  return list
})

// Changing a filter shrinks the result set; staying on a now-empty page would
// look like "no messages", so snap back to the first page.
watch([statusFilter, categoryFilter, severityFilter, searchKeyword], () => {
  page.value = 1
})

// Acking or deleting can empty the current page (e.g. the last row on page 3).
// Clamp so the table never renders blank while records still exist.
watch(filteredEvents, (list) => {
  const maxPage = Math.max(1, Math.ceil(list.length / pageSize.value))
  if (page.value > maxPage) page.value = maxPage
})

// ---- 批量确认 / 批量删除（范式见 NetworkList.vue） ----
// 勾选按消息 id 存、跨页保留；执行期 3 路并发、逐行显示进度、失败可重试。
const selectedEventIds = ref<Set<string>>(new Set())
const BATCH_CONCURRENCY = 3
type BatchPhase = 'queued' | 'running' | 'done' | 'failed'
const opStatus = ref<Record<string, { phase: BatchPhase; message?: string }>>({})
const batchRunning = ref(false)
const batchKind = ref<'ack' | 'delete' | null>(null)
const batchSummary = ref<{ done: number; failed: number; skipped: number } | null>(null)
const showBatchDeleteModal = ref(false)

const selectedEvents = computed(() => notifStore.events.filter((e) => selectedEventIds.value.has(e.id)))
// 已恢复的消息无需再次确认，单机「解决」按钮同款准入（见 eventColumns 操作列）。
const batchAckable = computed(() => selectedEvents.value.filter((e) => !e.resolved))

// 当前页消息（前端分页切片）：勾选同步以当前页为基准合并，跨页已选保持不变。
const pagedEvents = computed(() => {
  const start = (page.value - 1) * pageSize.value
  return filteredEvents.value.slice(start, start + pageSize.value)
})

function onEventChecked(keys: (string | number)[]) {
  const pageIds = new Set(pagedEvents.value.map((e) => e.id))
  const next = new Set([...selectedEventIds.value].filter((id) => !pageIds.has(id)))
  keys.forEach((k) => {
    if (pageIds.has(String(k))) next.add(String(k))
  })
  selectedEventIds.value = next
}

// 消息在 store 里消失（被删除或被清空）后清理对应的勾选与进度。
watch(() => notifStore.events, (list) => {
  const alive = new Set(list.map((e) => e.id))
  selectedEventIds.value = new Set([...selectedEventIds.value].filter((id) => alive.has(id)))
  Object.keys(opStatus.value).forEach((id) => {
    if (!alive.has(id)) delete opStatus.value[id]
  })
})

function isOpBusy(id: string) {
  const st = opStatus.value[id]
  return !!st && (st.phase === 'queued' || st.phase === 'running')
}

function eventRowClassName(e: AlertEvent) {
  return [e.resolved ? '' : 'unread-row', isOpBusy(e.id) ? 'batch-row-busy' : ''].filter(Boolean).join(' ')
}

// 批量执行行内进度（NetworkList .op-progress 同款文案与色板）：render 函数由
// NDataTable 在子组件渲染上下文里调用，样式须走 :deep 穿透（见文末样式）。
function batchProgressNode(row: { id: string }) {
  const st = opStatus.value[row.id]
  if (!st) return null
  const text =
    st.phase === 'queued' ? '排队中…'
    : st.phase === 'running' ? '执行中…'
    : st.phase === 'done' ? '已完成'
    : `失败：${st.message || '执行出错'}`
  return h('div', { class: ['batch-op-progress', `is-${st.phase}`], title: st.message || '' }, text)
}

async function runBatch(kind: 'ack' | 'delete', targets: AlertEvent[]) {
  const eligible = kind === 'ack'
    ? targets.filter((e) => !e.resolved)
    : targets
  const skipped = targets.length - eligible.length
  if (eligible.length === 0) {
    message.warning(kind === 'ack' ? '所选消息中没有待确认的（均为已恢复）' : '所选消息中没有可删除的')
    return
  }
  batchRunning.value = true
  batchKind.value = kind
  batchSummary.value = null
  opStatus.value = {}
  eligible.forEach((e) => {
    opStatus.value[e.id] = { phase: 'queued' }
  })
  let done = 0
  let failed = 0
  const queue = [...eligible]
  async function worker() {
    while (queue.length > 0) {
      const event = queue.shift()!
      opStatus.value[event.id] = { phase: 'running' }
      try {
        // 复用单机确认/删除接口（notifStore.markAsRead / removeEvent），
        // 审计走既有单机接口的审计，无需新埋点。
        if (kind === 'ack') await notifStore.markAsRead(event.id)
        else await notifStore.removeEvent(event.id)
        opStatus.value[event.id] = { phase: 'done' }
        done += 1
      } catch (e: any) {
        opStatus.value[event.id] = { phase: 'failed', message: e.message || '执行出错' }
        failed += 1
      }
    }
  }
  await Promise.all(
    Array.from({ length: Math.min(BATCH_CONCURRENCY, eligible.length) }, () => worker()),
  )
  batchRunning.value = false
  batchSummary.value = { done, failed, skipped }
  const verb = kind === 'ack' ? '确认' : '删除'
  const skipText = skipped > 0 ? `，跳过 ${skipped} 条` : ''
  if (failed === 0) {
    message.success(`批量${verb}完成：成功 ${done} 条${skipText}`)
  } else {
    message.warning(`批量${verb}完成：成功 ${done} 条，失败 ${failed} 条${skipText}，可点「重试失败」只重跑失败的消息`)
  }
}

function retryBatchFailed() {
  if (!batchKind.value || !batchSummary.value || batchSummary.value.failed === 0) return
  const failedIds = Object.entries(opStatus.value)
    .filter(([, st]) => st.phase === 'failed')
    .map(([id]) => id)
  runBatch(batchKind.value, notifStore.events.filter((e) => failedIds.includes(e.id)))
}

function confirmBatchDelete() {
  showBatchDeleteModal.value = false
  runBatch('delete', selectedEvents.value)
}

function clearBatchSelection() {
  selectedEventIds.value = new Set()
  opStatus.value = {}
  batchSummary.value = null
  batchKind.value = null
}

function handlePageSizeChange(ps: number) {
  pageSize.value = ps
  page.value = 1
}

const eventColumns = computed<DataTableColumns<AlertEvent>>(() => [
  {
    // 批量勾选列：NDataTable 复选框列取 40px（BatchExec.vue 同款口径；
    // DESIGN.md §9.20 的 28px 是 flex 行列表口径，复选框 + 单元格内边距放不下）。
    type: 'selection',
    width: 40,
    disabled: () => batchRunning.value,
  },
  {
    title: '级别',
    key: 'severity',
    width: 80,
    render: (e) =>
      h(NTag, { type: sevTagType(e.severity), size: 'small', round: true }, {
        icon: () =>
          h(NIcon, null, {
            default: () =>
              h(
                e.severity === 'critical'
                  ? AlertCircleOutline
                  : e.severity === 'warning'
                    ? WarningOutline
                    : InformationCircleOutline,
              ),
          }),
        default: () => sevLabel(e.severity),
      }),
  },
  {
    title: '分类',
    key: 'category',
    width: 74,
    render: (e) => {
      const cat = resolveEventCategory(e)
      const meta = categoryMeta[cat] || categoryMeta.host
      return h(NTag, { type: meta.tagType, size: 'small', bordered: false }, { default: () => meta.label })
    },
  },
  {
    title: '触发规则',
    key: 'rule_name',
    width: 125,
    ellipsis: { tooltip: true },
    render: (e) => h('span', { class: 'rule-name-tag' }, cleanRuleName(e.rule_name)),
  },
  {
    title: '关联对象',
    key: 'hostname',
    width: 145,
    ellipsis: { tooltip: true },
    render: (e) => {
      const route = resolveTargetRoute(e)
      const cat = resolveEventCategory(e)
      const iconComp =
        cat === 'app' ? AppsOutline
        : cat === 'cert' ? RibbonOutline
        : cat === 'security' ? ShieldCheckmarkOutline
        : cat === 'network' ? GlobeOutline
        : cat === 'backup' ? ArchiveOutline
        : cat === 'system' ? SettingsOutline
        : ServerOutline
      return h('div', {
        class: ['host-cell', route ? 'clickable' : ''],
        onClick: () => goTarget(e),
      }, [
        h(NIcon, { size: 14 }, { default: () => h(iconComp) }),
        h('span', { class: 'host-name-text' }, eventTargetText(e)),
      ])
    },
  },
  {
    title: '消息详情',
    key: 'message',
    minWidth: 160,
    ellipsis: { tooltip: true },
    render: (e) => e.message,
  },
  {
    title: 'AI 解读',
    key: 'ai_interpretation',
    width: 150,
    render: (e) =>
      e.ai_interpretation
        ? h(NTooltip, { placement: 'top', style: { maxWidth: '400px' } }, {
            trigger: () =>
              h('span', { class: 'ai-interpret-summary' }, [
                h(NIcon, { size: 12, color: '#6366f1' }, { default: () => h(SparklesOutline) }),
                h('span', { class: 'ai-interpret-text' }, e.ai_interpretation),
              ]),
            default: () => e.ai_interpretation,
          })
        : h('span', { class: 'muted-text' }, '-'),
  },
  {
    title: '发生时间',
    key: 'fired_at',
    width: 150,
    render: (e) => h('span', { class: 'time-cell' }, fmtTime(e.fired_at)),
  },
  {
    title: '状态',
    key: 'resolved',
    width: 82,
    render: (e) => {
      const isInfo = e.severity === 'info'
      const label = e.resolved ? (isInfo ? '已读' : '已恢复') : (isInfo ? '未读' : '告警中')
      return h('div', null, [
        h(NTag, { type: e.resolved ? 'default' : (isInfo ? 'info' : 'error'), size: 'small', round: true }, {
          default: () => label,
        }),
        batchProgressNode(e),
      ])
    },
  },
  {
    title: '操作',
    key: 'actions',
    width: 145,
    render: (e) => {
      const route = resolveTargetRoute(e)
      return h(NSpace, { size: 6, wrapItem: false }, {
        default: () => [
          !e.resolved
            ? h(NButton, { size: 'tiny', type: 'success', secondary: true, onClick: () => doAckEvent(e.id) }, { default: () => (e.severity === 'info' ? '已读' : '解决') })
            : null,
          route
            ? h(NButton, { size: 'tiny', quaternary: true, type: 'primary', onClick: () => goTarget(e) }, { default: () => '查看' })
            : null,
          h(NPopconfirm, { onPositiveClick: () => doDeleteEvent(e.id) }, {
            trigger: () => h(NButton, { size: 'tiny', quaternary: true, type: 'error' }, {
              icon: () => h(NIcon, { component: TrashOutline }),
            }),
            default: () => '删除此条消息？',
          }),
        ],
      })
    },
  },
])

// naive-ui 内置分页负责切片，页码状态仍由本组件持有（筛选变化要能重置）。
const eventPagination = computed(() => ({
  page: page.value,
  pageSize: pageSize.value,
  itemCount: filteredEvents.value.length,
  showSizePicker: true,
  pageSizes: [20, 50, 100],
  onChange: (p: number) => {
    page.value = p
  },
  onUpdatePageSize: handlePageSizeChange,
}))

// 告警规则同样分页（与消息列表对齐）：规则全量已在内存，走前端分页。
const ruleCount = computed(() => rules.value.length)
const { pagination: rulePagination } = useTablePagination({ pageSize: 20, rowCount: ruleCount })

const ruleColumns = computed<DataTableColumns<AlertRule>>(() => [
  {
    title: '规则名称',
    key: 'name',
    ellipsis: { tooltip: true },
    render: (r) =>
      h('span', { class: 'rule-title-cell', onClick: () => openEditRule(r) }, r.name),
  },
  {
    title: '监控类型',
    key: 'type',
    width: 120,
    render: (r) => ruleTypeLabel(r.type),
  },
  {
    title: '告警级别',
    key: 'severity',
    width: 90,
    render: (r) =>
      h(NTag, { type: sevTagType(r.severity), size: 'small', round: true }, {
        default: () => sevLabel(r.severity),
      }),
  },
  {
    title: '触发阈值',
    key: 'threshold',
    width: 140,
    render: (r) => {
      if (r.type === 'offline') return '心跳中断'
      if (r.type === 'online') return '恢复在线'
      if (r.type === 'anomaly') return `> ${r.threshold}σ`
      if (r.type === 'probe_latency_high') {
        const carrier = probeCarrierOptions.find((x) => x.value === (r.metric || ''))?.label?.split('（')[0] || '全部'
        return `${carrier} > ${r.threshold} ms`
      }
      if (r.type === 'probe_loss_high') {
        const carrier = probeCarrierOptions.find((x) => x.value === (r.metric || ''))?.label?.split('（')[0] || '全部'
        return `${carrier} > ${r.threshold}%`
      }
      return `> ${r.threshold}%`
    },
  },
  {
    title: '主机过滤',
    key: 'host_filter',
    width: 120,
    ellipsis: { tooltip: true },
    render: (r) => r.host_filter || '全部主机',
  },
  {
    title: '状态',
    key: 'enabled',
    width: 70,
    render: (r) =>
      h(NSwitch, {
        value: r.enabled,
        size: 'small',
        'onUpdate:value': (v: boolean) => toggleRule(r, v),
      }),
  },
  {
    title: '操作',
    key: 'actions',
    width: 110,
    render: (r) =>
      h(NSpace, { size: 4 }, {
        default: () => [
          h(NButton, { size: 'small', quaternary: true, onClick: () => openEditRule(r) }, { default: () => '编辑' }),
          h(NPopconfirm, { onPositiveClick: () => doDeleteRule(r.id) }, {
            trigger: () => h(NButton, { size: 'small', quaternary: true, type: 'error' }, {
              icon: () => h(NIcon, { component: TrashOutline }),
            }),
            default: () => `确认删除规则 ${r.name}？`,
          }),
        ],
      }),
  },
])

function sevTagType(s: Severity) {
  if (s === 'critical') return 'error' as const
  if (s === 'warning') return 'warning' as const
  return 'info' as const
}

function sevLabel(s: Severity) {
  if (s === 'critical') return '严重'
  if (s === 'warning') return '警告'
  return '信息'
}

function ruleTypeLabel(t: RuleType) {
  const o = ruleTypeOptions.find((x) => x.value === t)
  return o?.label || t
}

function fmtTime(s: string): string {
  if (!s) return '-'
  return fmtDateTime(s)
}

function goTarget(e: AlertEvent) {
  const route = resolveTargetRoute(e)
  if (!route) return
  const cat = resolveEventCategory(e)
  const titleMap: Record<EventCategory, string> = {
    host: eventTargetText(e),
    app: e.resource_name || '应用详情',
    cert: '证书中心',
    security: route.startsWith('/hosts/') ? eventTargetText(e) : '操作审计',
    network: eventTargetText(e),
    backup: route === '/snapshots' ? '快照备份' : '系统设置',
    system: '系统设置',
  }
  const pathOnly = route.split('?')[0]
  workspace.openTab({
    key: pathOnly,
    title: pathOnly === '/settings' ? '系统设置' : (titleMap[cat] || eventTargetText(e)),
    path: route,
    closable: true,
  })
  router.push(route)
}

async function loadRules() {
  try {
    rules.value = await listRules()
  } catch (e: any) {
    message.error(e.message)
  }
}

async function loadWebhook() {
  try {
    const loaded = await getWebhook()
    webhook.value = {
      url: loaded.url || '',
      secret: loaded.secret || '',
      enabled: !!loaded.enabled,
      min_severity: loaded.min_severity === 'info' ? '' : (loaded.min_severity || ''),
    }
  } catch (e: any) {
    message.error(e.message)
  }
}

function syncScenarios(list: ScenarioItem[]) {
  scenarios.value = list
  const prefs: Record<string, ScenarioPref> = {}
  for (const item of list) {
    prefs[item.key] = { in_app: item.in_app, webhook: item.webhook }
  }
  scenarioPrefs.value = prefs
}

async function loadScenarios() {
  loadingScenarios.value = true
  try {
    const list = await listScenarios()
    syncScenarios(list)
  } catch (e: any) {
    message.error(e.message)
  } finally {
    loadingScenarios.value = false
  }
}

const groupedScenarios = computed(() => {
  const order: EventCategory[] = ['host', 'network', 'app', 'cert', 'security', 'backup', 'system']
  return order
    .map((cat) => ({
      category: cat,
      label: categoryMeta[cat].label,
      tagType: categoryMeta[cat].tagType,
      items: scenarios.value.filter((s) => s.category === cat),
    }))
    .filter((g) => g.items.length > 0)
})

async function saveScenarios() {
  if (scenarios.value.length === 0) return
  savingScenarios.value = true
  try {
    // 提交全部场景：与默认相同的项由服务端删除覆盖值，只持久化差异项；
    // 此前改过、现在改回默认的场景也因此能被清除。
    const diff: Record<string, ScenarioPref> = {}
    for (const s of scenarios.value) {
      const p = scenarioPrefs.value[s.key]
      if (p) diff[s.key] = { in_app: p.in_app, webhook: p.webhook }
    }
    const res = await updateScenarios(diff, true)
    syncScenarios(res.data || [])
    message.success('消息订阅配置已保存')
  } catch (e: any) {
    message.error(e.message || '保存失败')
  } finally {
    savingScenarios.value = false
  }
}

async function resetScenariosDefault() {
  savingScenarios.value = true
  try {
    const res = await updateScenarios({}, true)
    syncScenarios(res.data || [])
    message.success('已恢复默认消息订阅设置')
  } catch (e: any) {
    message.error(e.message || '恢复默认失败')
  } finally {
    savingScenarios.value = false
  }
}

async function refreshAll() {
  loading.value = true
  // 手动刷新清掉上一批的旧进度；批量执行中不清除（执行完不调 refreshAll，
  // 进度得以保留到汇总展示）。
  if (!batchRunning.value) {
    opStatus.value = {}
    batchSummary.value = null
  }
  await Promise.all([notifStore.fetchEvents(), loadRules(), loadWebhook(), loadScenarios()])
  loading.value = false
}

function onRuleTypeChange(t: RuleType) {
  if (t === 'probe_latency_high') {
    if (!['', 'telecom', 'unicom', 'mobile'].includes(ruleForm.value.metric)) {
      ruleForm.value.metric = ''
    }
    if (ruleForm.value.threshold <= 100) {
      ruleForm.value.threshold = 200
    }
  } else if (t === 'probe_loss_high') {
    if (!['', 'telecom', 'unicom', 'mobile'].includes(ruleForm.value.metric)) {
      ruleForm.value.metric = ''
    }
    if (ruleForm.value.threshold > 100 || ruleForm.value.threshold <= 0) {
      ruleForm.value.threshold = 10
    }
  } else if (t === 'anomaly') {
    if (!['cpu', 'mem', 'net_rx', 'net_tx', 'disk_read', 'disk_write'].includes(ruleForm.value.metric)) {
      ruleForm.value.metric = 'cpu'
    }
    if (ruleForm.value.threshold > 10 || ruleForm.value.threshold <= 0) {
      ruleForm.value.threshold = 3
    }
  } else if (ruleForm.value.threshold > 100 || ruleForm.value.threshold <= 0) {
    ruleForm.value.threshold = 90
  }
}

function openCreateRule() {
  editingRule.value = null
  ruleForm.value = {
    name: '',
    type: 'offline',
    severity: 'warning',
    threshold: 90,
    duration: 0,
    metric: 'cpu',
    host_filter: '',
    group_filter: '',
    enabled: true,
  }
  showRuleModal.value = true
}

function openEditRule(r: AlertRule) {
  editingRule.value = r
  ruleForm.value = {
    name: r.name,
    type: r.type,
    severity: r.severity,
    threshold: r.threshold,
    duration: r.duration,
    metric: r.metric || (r.type === 'probe_latency_high' || r.type === 'probe_loss_high' ? '' : 'cpu'),
    host_filter: r.host_filter,
    group_filter: r.group_filter,
    enabled: r.enabled,
  }
  showRuleModal.value = true
}

async function saveRule() {
  if (!ruleForm.value.name) {
    message.warning('请输入规则名称')
    return
  }
  try {
    if (editingRule.value) {
      await updateRule(editingRule.value.id, ruleForm.value)
      message.success('规则已更新')
    } else {
      await createRule(ruleForm.value)
      message.success('规则已创建')
    }
    showRuleModal.value = false
    loadRules()
  } catch (e: any) {
    message.error(e.message)
  }
}

async function doDeleteRule(id: string) {
  try {
    await deleteRule(id)
    message.success('规则已删除')
    loadRules()
  } catch (e: any) {
    message.error(e.message)
  }
}

async function toggleRule(r: AlertRule, enabled: boolean) {
  try {
    await updateRule(r.id, { ...r, enabled })
    loadRules()
  } catch (e: any) {
    message.error(e.message)
  }
}

async function saveWebhook() {
  try {
    await setWebhook(webhook.value)
    message.success('Webhook 配置已保存')
    await loadWebhook()
  } catch (e: any) {
    message.error(e.message)
  }
}

// Webhook 测试推送状态
const testingWebhook = ref(false)
const webhookTestResult = ref<WebhookTestResult | null>(null)
const showWebhookPreview = ref(false)

const detectedWebhookPlatform = computed(() => {
  const u = (webhook.value.url || '').toLowerCase().trim()
  if (!u) return null
  if (u.includes('dingtalk.com')) {
    return { name: '钉钉自定义机器人', type: 'info' as const, note: '自动按 HmacSHA256 毫秒加签，支持 Markdown 卡片推送' }
  }
  if (u.includes('weixin.qq.com') || u.includes('work.weixin.qq.com')) {
    return { name: '企业微信群机器人', type: 'success' as const, note: '自动封装企业微信标准 Markdown 告警消息' }
  }
  if (u.includes('feishu.cn') || u.includes('larksuite.com')) {
    return { name: '飞书群机器人', type: 'warning' as const, note: '自动适配飞书消息结构体与签名' }
  }
  return { name: '自建系统 / 通用 Webhook', type: 'default' as const, note: '发送原始 JSON 结构，Header 附带 X-Webhook-Secret' }
})

async function doTestWebhook() {
  if (!webhook.value.url?.trim()) {
    message.warning('请先输入 Webhook URL')
    return
  }
  testingWebhook.value = true
  webhookTestResult.value = null
  try {
    const res = await testWebhook(webhook.value)
    webhookTestResult.value = res
    if (res.ok) {
      message.success(`Webhook 推送成功 (耗时 ${res.duration_ms}ms)`)
    } else {
      message.error(res.error || '推送失败')
    }
  } catch (e: any) {
    message.error(e.message || '请求失败')
  } finally {
    testingWebhook.value = false
  }
}

const webhookPreview = computed(() => {
  const platform = detectedWebhookPlatform.value
  const url = webhook.value.url?.trim() || ''
  const secret = webhook.value.secret?.trim() || ''
  const maskedURL = url
    ? url.replace(/(access_token=|key=|token=)[^&]+/gi, '$1••••••••')
    : '等待输入 Webhook URL'
  const headers: Record<string, string> = { 'Content-Type': 'application/json' }
  const payload: Record<string, unknown> = {
    event: {
      id: 'preview-event',
      category: 'system',
      rule_name: 'Webhook 告警通知',
      severity: 'info',
      hostname: 'watchman-console',
      resource_name: 'watchman-console',
      message: '这是一条告警消息预览，真实发送时会替换为实际事件内容。',
      fired_at: '发送时动态生成',
    },
    timestamp: '发送时动态生成',
    version: 'watchman-v1',
  }
  let body: Record<string, unknown> = payload
  let signing = '不使用签名'
  if (platform?.name.includes('钉钉')) {
    signing = secret
      ? '已配置 Secret；发送时生成 timestamp + HmacSHA256 sign，并追加到 URL'
      : '未配置 Secret，不会生成签名'
    body = {
      msgtype: 'markdown',
      markdown: {
        title: '[INFO] Webhook 告警通知: watchman-console',
        text: '### INFO Webhook 告警通知\\n\\n- **消息分类**: 系统\\n- **告警级别**: INFO 信息\\n- **关联对象**: `watchman-console`\\n- **详情说明**: 这是一条告警消息预览。',
      },
    }
  } else if (platform?.name.includes('企业微信')) {
    signing = '按企业微信机器人协议发送 Markdown'
    body = {
      msgtype: 'markdown',
      markdown: { content: '### Watchman 消息通知\\n> 消息分类: 系统\\n> 告警级别: <font color=\\"comment\\">信息 (Info)</font>\\n> 关联对象: <font color=\\"info\\">watchman-console</font>' },
    }
  } else if (platform?.name.includes('飞书')) {
    signing = secret
      ? (secret === '********'
        ? '已配置 Secret；发送时生成 timestamp + HmacSHA256 sign'
        : '发送时生成 timestamp + HmacSHA256 sign')
      : '未配置 Secret，不会生成签名'
    body = {
      msg_type: 'text',
      content: { text: 'Watchman 消息通知\\n【消息分类】系统\\n【规则名称】Webhook 告警通知\\n【关联对象】watchman-console' },
    }
  } else if (secret && secret !== '********') {
    headers['X-Webhook-Secret'] = '••••••••'
  }
  return {
    platform: platform?.name || '未识别平台',
    url: maskedURL,
    method: 'POST',
    headers,
    signing,
    body: JSON.stringify(body, null, 2),
  }
})

async function doAckEvent(id: string) {
  try {
    await notifStore.markAsRead(id)
    message.success('已标记为已读')
  } catch (e: any) {
    message.error(e.message)
  }
}

async function doAckAllEvents() {
  try {
    await notifStore.markAllAsRead()
    message.success('全部消息已标记为已读')
  } catch (e: any) {
    message.error(e.message)
  }
}

function cleanRuleName(name?: string): string {
  if (!name) return '系统监控'
  if (name.includes('\uFFFD') || name.includes('?')) {
    return '流量监控规则'
  }
  return name
}

async function doDeleteEvent(id: string) {
  try {
    await notifStore.removeEvent(id)
    message.success('消息已删除')
  } catch (e: any) {
    message.error(e.message || '删除失败')
  }
}

async function doClearAllEvents() {
  try {
    await notifStore.clearAll(false)
    message.success('已清空全部消息')
  } catch (e: any) {
    message.error(e.message || '清空失败')
  }
}

onMounted(() => {
  workspace.openTab({
    key: '/alerts',
    title: '消息中心',
    path: '/alerts',
    closable: true,
  })
  refreshAll()
})
</script>

<template>
  <div class="message-center-view">
    <!-- Header -->
    <div class="page-header">
      <div class="header-left">
        <h2 class="page-title">消息中心</h2>
      </div>
      <div class="header-right">
        <NSpace :size="10">
          <NButton
            v-if="activeTab === 'messages' && notifStore.unreadCount > 0"
            secondary
            type="primary"
            size="small"
            @click="doAckAllEvents"
          >
            <template #icon><NIcon :component="CheckmarkDoneOutline" /></template>
            全部标记解决
          </NButton>
          <NPopconfirm
            v-if="activeTab === 'messages' && notifStore.events.length > 0"
            @positive-click="doClearAllEvents"
          >
            <template #trigger>
              <NButton quaternary type="error" size="small">
                <template #icon><NIcon :component="TrashOutline" /></template>
                清空消息
              </NButton>
            </template>
            确认清空全部消息通知记录？
          </NPopconfirm>
          <NButton size="small" @click="refreshAll" :loading="loading || notifStore.loading">
            <template #icon><NIcon :component="RefreshOutline" /></template>
            刷新
          </NButton>
        </NSpace>
      </div>
    </div>

    <!-- Tabs Container -->
    <div class="tabs-container">
      <NTabs v-model:value="activeTab" type="line">
        <!-- 消息列表 / 事件通知 Tab -->
        <NTabPane name="messages">
          <template #tab>
            <NSpace align="center" :size="6">
              <span>消息列表</span>
              <NBadge
                v-if="notifStore.unreadCount > 0"
                :value="notifStore.unreadCount"
                :max="99"
                type="error"
                class="msg-badge"
              />
            </NSpace>
          </template>

          <div class="messages-tab-content">
            <!-- Filter Toolbar -->
            <div class="filter-toolbar">
              <div class="filter-left">
                <NRadioGroup v-model:value="statusFilter" size="small">
                  <NRadioButton value="all">全部 ({{ notifStore.events.length }})</NRadioButton>
                  <NRadioButton value="unread">告警中 ({{ notifStore.unreadCount }})</NRadioButton>
                  <NRadioButton value="resolved">已恢复</NRadioButton>
                </NRadioGroup>

                <NSelect
                  v-model:value="categoryFilter"
                  :options="categoryOptions"
                  size="small"
                  style="width: 120px"
                />

                <NSelect
                  v-model:value="severityFilter"
                  :options="severityOptions"
                  size="small"
                  style="width: 140px"
                />

                <NInput
                  v-model:value="searchKeyword"
                  placeholder="搜索主机、消息内容或规则"
                  size="small"
                  clearable
                  style="width: 220px"
                />
              </div>

              <div class="filter-right">
                <span class="result-count">
                  共 {{ filteredEvents.length }} 条记录
                  <template v-if="filteredEvents.length > pageSize">
                    · 第 {{ page }}/{{ Math.ceil(filteredEvents.length / pageSize) }} 页
                  </template>
                </span>
              </div>
            </div>

            <!-- 批量操作栏：有勾选时出现，执行期间按钮禁用、行内逐行显示进度 -->
            <div v-if="selectedEventIds.size > 0" class="batch-bar">
              <span class="batch-info">
                已选 {{ selectedEventIds.size }} 条
                <span class="text-muted">（待确认 {{ batchAckable.length }} 条）</span>
              </span>
              <NButton
                size="small"
                type="primary"
                secondary
                :loading="batchRunning && batchKind === 'ack'"
                :disabled="batchRunning || batchAckable.length === 0"
                @click="runBatch('ack', selectedEvents)"
              >
                批量确认
              </NButton>
              <NButton
                size="small"
                type="error"
                secondary
                :loading="batchRunning && batchKind === 'delete'"
                :disabled="batchRunning"
                @click="showBatchDeleteModal = true"
              >
                批量删除
              </NButton>
              <NButton
                v-if="batchSummary && batchSummary.failed > 0"
                size="small"
                type="warning"
                secondary
                :disabled="batchRunning"
                @click="retryBatchFailed"
              >
                重试失败（{{ batchSummary.failed }}）
              </NButton>
              <span v-if="batchSummary" class="batch-summary">
                成功 {{ batchSummary.done }} · 失败 {{ batchSummary.failed }}<span v-if="batchSummary.skipped > 0"> · 跳过 {{ batchSummary.skipped }}</span>
              </span>
              <NButton size="small" quaternary :disabled="batchRunning" @click="clearBatchSelection">
                取消选择
              </NButton>
            </div>

            <!-- Events List Table：表头与分页固定，仅数据区滚动（AGENTS.md 8.2） -->
            <div class="table-card table-flex-fill">
              <NDataTable
                flex-height
                :columns="eventColumns"
                :data="filteredEvents"
                :pagination="eventPagination"
                :bordered="false"
                size="small"
                :row-key="(e: AlertEvent) => e.id"
                :checked-row-keys="[...selectedEventIds]"
                :row-class-name="eventRowClassName"
                :scroll-x="1180"
                @update:checked-row-keys="onEventChecked"
              >
                <template #empty>
                  <NEmpty description="暂无符合条件的消息通知" />
                </template>
              </NDataTable>
            </div>
          </div>
        </NTabPane>

        <!-- 告警规则 Tab -->
        <NTabPane name="rules" tab="告警规则配置">
          <div class="rules-tab-content">
            <div class="toolbar-bar">
              <NButton type="primary" size="small" @click="openCreateRule">
                <template #icon><NIcon :component="AddCircleOutline" /></template>
                新增规则
              </NButton>
              <span class="result-count">共 {{ rules.length }} 条规则</span>
            </div>

            <div class="table-card">
              <NDataTable
                :columns="ruleColumns"
                :data="rules"
                :pagination="rulePagination"
                :bordered="false"
                size="small"
                :row-key="(r: AlertRule) => r.id"
                :scroll-x="760"
              >
                <template #empty>
                  <NEmpty description="暂无告警规则，点击上方按钮新增" />
                </template>
              </NDataTable>
            </div>
          </div>
        </NTabPane>

        <!-- 通知订阅 Tab -->
        <NTabPane name="scenarios" tab="通知订阅">
          <div class="scenarios-tab-content">
            <div class="toolbar-bar">
              <span class="result-count">按业务场景独立控制「站内消息中心」与「Webhook 外部推送」</span>
              <NSpace :size="8">
                <NButton size="small" quaternary :disabled="savingScenarios" @click="resetScenariosDefault">
                  恢复默认
                </NButton>
                <NButton size="small" type="primary" :loading="savingScenarios" :disabled="scenarios.length === 0 || savingScenarios" @click="saveScenarios">
                  保存订阅
                </NButton>
              </NSpace>
            </div>
            <NSpin v-if="loadingScenarios && scenarios.length === 0" style="padding: 40px 0" />
            <NEmpty v-else-if="scenarios.length === 0" description="通知订阅列表未加载，请刷新重试" style="padding: 40px 0">
              <template #extra>
                <NButton size="small" @click="loadScenarios">重新加载</NButton>
              </template>
            </NEmpty>
            <div v-else class="scenario-groups">
              <NCard
                v-for="grp in groupedScenarios"
                :key="grp.category"
                size="small"
                class="scenario-group-card"
              >
                <template #header>
                  <NSpace align="center" :size="8">
                    <NTag :type="grp.tagType" size="small" round>{{ grp.label }}</NTag>
                    <span class="scenario-group-count">{{ grp.items.length }} 项场景</span>
                  </NSpace>
                </template>
                <div class="scenario-list">
                  <div v-for="item in grp.items" :key="item.key" class="scenario-row">
                    <div class="scenario-info">
                      <div class="scenario-title">
                        <span>{{ item.name }}</span>
                        <NTag :type="sevTagType(item.default_severity)" size="tiny" round>
                          {{ sevLabel(item.default_severity) }}
                        </NTag>
                      </div>
                      <div class="scenario-desc">{{ item.description }}</div>
                    </div>
                    <div class="scenario-toggles">
                      <div class="toggle-item">
                        <span class="toggle-label">站内消息</span>
                        <NSwitch
                          v-if="scenarioPrefs[item.key]"
                          v-model:value="scenarioPrefs[item.key].in_app"
                          size="small"
                        />
                      </div>
                      <div class="toggle-item">
                        <span class="toggle-label">Webhook</span>
                        <NSwitch
                          v-if="scenarioPrefs[item.key]"
                          v-model:value="scenarioPrefs[item.key].webhook"
                          size="small"
                        />
                      </div>
                    </div>
                  </div>
                </div>
              </NCard>
            </div>
          </div>
        </NTabPane>

        <!-- Webhook 通知渠道 Tab -->
        <NTabPane name="webhook" tab="通知渠道 (Webhook)">
          <div class="webhook-tab-content">
            <NCard class="webhook-card">
              <div class="webhook-card-title">Webhook 告警推送</div>
              <p class="webhook-intro">
                配置企业微信、钉钉、飞书或自建系统 Webhook 地址，当告警触发时系统会自动格式化推送消息并发送 HTTP POST 请求。
              </p>
              <NForm label-placement="top" autocomplete="off" style="margin-top: 16px">
                <NFormItem label="Webhook URL" required>
                  <NInput
                    v-model:value="webhook.url"
                    :input-props="{ autocomplete: 'off' }"
                    placeholder="例如：https://oapi.dingtalk.com/robot/send?access_token=..."
                  />
                  <template #feedback v-if="detectedWebhookPlatform">
                    <NSpace align="center" :size="6" style="margin-top: 4px">
                      <NTag size="tiny" :type="detectedWebhookPlatform.type" round>
                        {{ detectedWebhookPlatform.name }}
                      </NTag>
                      <span class="muted-text">{{ detectedWebhookPlatform.note }}</span>
                    </NSpace>
                  </template>
                </NFormItem>
                <NFormItem label="签名密钥 Secret (可选，钉钉自动加签，企微/飞书按需签名，自建系统带入 X-Webhook-Secret 头部)">
                  <NInput
                    v-model:value="webhook.secret"
                    placeholder="请输入密钥，例如钉钉机器人的 SEC 开头加签密钥"
                    type="password"
                    show-password-on="click"
                    :input-props="{ autocomplete: 'new-password' }"
                  />
                </NFormItem>
                <NFormItem label="最低推送级别（低于该级别的事件仅在站内记录，不推 Webhook）">
                  <NSelect
                    v-model:value="webhook.min_severity"
                    :options="webhookMinSeverityOptions"
                  />
                </NFormItem>
                <NFormItem label="启用 Webhook 告警自动推送">
                  <NSwitch v-model:value="webhook.enabled" />
                </NFormItem>
              </NForm>

              <NSpace justify="space-between" align="center" style="margin-top: 16px">
                <NSpace align="center" :size="8">
                  <NButton
                    secondary
                    type="info"
                    :loading="testingWebhook"
                    :disabled="!webhook.url"
                    @click="doTestWebhook"
                  >
                    <template #icon><NIcon :component="PaperPlaneOutline" /></template>
                    发送测试消息
                  </NButton>
                  <NButton
                    quaternary
                    size="small"
                    :disabled="!webhook.url"
                    @click="showWebhookPreview = !showWebhookPreview"
                  >
                    <template #icon><NIcon :component="InformationCircleOutline" /></template>
                    {{ showWebhookPreview ? '收起请求预览' : '查看请求预览' }}
                  </NButton>
                </NSpace>
                <NButton type="primary" @click="saveWebhook">
                  <template #icon><NIcon :component="NotificationsOutline" /></template>
                  保存配置
                </NButton>
              </NSpace>

              <!-- 实际请求预览：仅展示将发送的结构，签名在发送瞬间动态生成，不展示失效静态签名 -->
              <div v-if="showWebhookPreview" class="webhook-preview-box">
                <div class="preview-head">
                  <div class="preview-title">
                    <NIcon size="15" color="#6366f1"><InformationCircleOutline /></NIcon>
                    请求预览
                  </div>
                  <span class="preview-note">预览不发送请求</span>
                </div>
                <div class="preview-grid">
                  <div class="preview-label">目标平台</div>
                  <div class="preview-value"><NTag size="tiny" type="info" round>{{ webhookPreview.platform }}</NTag></div>
                  <div class="preview-label">请求</div>
                  <div class="preview-value mono">{{ webhookPreview.method }} {{ webhookPreview.url }}</div>
                  <div class="preview-label">签名处理</div>
                  <div class="preview-value">{{ webhookPreview.signing }}</div>
                  <div class="preview-label">请求头</div>
                  <pre class="preview-code">{{ JSON.stringify(webhookPreview.headers, null, 2) }}</pre>
                  <div class="preview-label">消息体</div>
                  <pre class="preview-code">{{ webhookPreview.body }}</pre>
                </div>
              </div>

              <!-- 测试推送结果反馈卡片 -->
              <div v-if="webhookTestResult" class="test-result-box" :class="{ success: webhookTestResult.ok, error: !webhookTestResult.ok }">
                <div class="result-header">
                  <div class="result-title">
                    <NIcon size="16" :color="webhookTestResult.ok ? '#18a058' : '#d03050'">
                      <CheckmarkCircleOutline v-if="webhookTestResult.ok" />
                      <CloseCircleOutline v-else />
                    </NIcon>
                    <span>{{ webhookTestResult.ok ? '测试消息已成功推送' : '测试消息推送失败' }}</span>
                  </div>
                  <div class="result-meta">
                    <NTag size="tiny" :bordered="false">{{ webhookTestResult.platform }}</NTag>
                    <span>耗时 {{ webhookTestResult.duration_ms }}ms</span>
                    <span>HTTP {{ webhookTestResult.status_code }}</span>
                  </div>
                </div>
                <div v-if="webhookTestResult.error" class="result-error">
                  {{ webhookTestResult.error }}
                </div>
                <div v-if="webhookTestResult.response" class="result-response">
                  <span class="resp-label">对端响应内容:</span>
                  <code>{{ webhookTestResult.response }}</code>
                </div>
              </div>
            </NCard>
          </div>
        </NTabPane>
      </NTabs>
    </div>

    <!-- 批量删除二次确认（DESIGN.md §9.17：破坏性确认在弹窗内就地展开） -->
    <NModal
      v-model:show="showBatchDeleteModal"
      preset="card"
      :title="`批量删除消息（${selectedEvents.length} 条）`"
      style="width: 520px"
    >
      <div class="batch-confirm-body">
        <div class="batch-target-list">
          <div
            v-for="e in selectedEvents.slice(0, 5)"
            :key="e.id"
            class="batch-target-row"
          >
            {{ e.message || e.rule_name || e.id }}
          </div>
          <div v-if="selectedEvents.length > 5" class="batch-target-row muted">
            等 {{ selectedEvents.length - 5 }} 条…
          </div>
        </div>
        <p class="field-hint">删除后消息记录无法恢复，请确认。</p>
      </div>
      <template #footer>
        <NSpace justify="end">
          <NButton @click="showBatchDeleteModal = false">取消</NButton>
          <NButton type="error" :loading="batchRunning" @click="confirmBatchDelete">
            确认删除
          </NButton>
        </NSpace>
      </template>
    </NModal>

    <!-- Rule modal -->
    <NModal
      v-model:show="showRuleModal"
      preset="card"
      :title="editingRule ? '编辑告警规则' : '新增告警规则'"
      style="width: 520px"
    >
      <NForm label-placement="top">
        <NFormItem label="规则名称" required>
          <NInput v-model:value="ruleForm.name" placeholder="例如：生产服务器 CPU 高负载预警" />
        </NFormItem>
        <NFormItem label="监控类型" required>
          <NSelect v-model:value="ruleForm.type" :options="ruleTypeOptions" @update:value="onRuleTypeChange" />
        </NFormItem>
        <NFormItem label="告警级别" required>
          <NSelect
            v-model:value="ruleForm.severity"
            :options="severityOptions.filter((o) => o.value !== 'all')"
          />
        </NFormItem>
        <NFormItem label="监测运营商" v-if="ruleForm.type === 'probe_latency_high' || ruleForm.type === 'probe_loss_high'">
          <NSelect v-model:value="ruleForm.metric" :options="probeCarrierOptions" />
        </NFormItem>
        <NFormItem
          :label="ruleForm.type === 'probe_latency_high' ? '延迟阈值 (ms)' : '阈值 (%)'"
          v-if="ruleForm.type !== 'offline' && ruleForm.type !== 'online' && ruleForm.type !== 'anomaly'"
        >
          <NInputNumber
            v-model:value="ruleForm.threshold"
            :min="1"
            :max="ruleForm.type === 'probe_latency_high' ? 5000 : 100"
            style="width: 100%"
          />
        </NFormItem>
        <NFormItem label="监控指标" v-if="ruleForm.type === 'anomaly'">
          <NSelect v-model:value="ruleForm.metric" :options="anomalyMetricOptions" />
        </NFormItem>
        <NFormItem label="偏离倍数 (σ)" v-if="ruleForm.type === 'anomaly'">
          <NInputNumber v-model:value="ruleForm.threshold" :min="1" :max="10" :step="0.5" style="width: 100%" />
          <span class="muted-text" style="margin-left: 8px">当前值偏离均值超过 {{ ruleForm.threshold }}σ 时触发</span>
        </NFormItem>
        <NFormItem label="主机过滤 (主机名包含，留空则匹配全部)">
          <NInput v-model:value="ruleForm.host_filter" placeholder="例如：prod 或 web" />
        </NFormItem>
        <NFormItem label="分组过滤 (留空则匹配全部)">
          <NInput v-model:value="ruleForm.group_filter" placeholder="例如：production" />
        </NFormItem>
        <NFormItem label="是否启用">
          <NSwitch v-model:value="ruleForm.enabled" />
        </NFormItem>
      </NForm>
      <template #footer>
        <NSpace justify="end">
          <NButton @click="showRuleModal = false">取消</NButton>
          <NButton type="primary" @click="saveRule">保存</NButton>
        </NSpace>
      </template>
    </NModal>
  </div>
</template>

<style scoped lang="scss">
.message-center-view {
  height: 100%;
  min-height: 0;
  box-sizing: border-box;
  display: flex;
  flex-direction: column;
  gap: 14px;
  // 滚动交给表格数据区（AGENTS.md 8.3）：外层留 auto 会出现双层滚动条，
  // 并把分页条推到首屏之外。
  overflow: hidden;

  .page-header {
    flex-shrink: 0;
    display: flex;
    align-items: center;
    justify-content: space-between;

    .header-left {
      display: flex;
      align-items: center;

      .page-title {
        margin: 0;
        font-size: 18px;
        font-weight: 600;
        color: var(--text-primary);
      }
    }
  }

  // NTabs 与其 pane 都要具备 flex 能力，否则消息表格无法按视口高度收缩，
  // 分页条会被推到首屏之外（AGENTS.md 8.2）。
  .tabs-container {
    flex: 1;
    min-height: 0;
    display: flex;
    flex-direction: column;
    overflow: hidden;

    :deep(.n-tabs) {
      flex: 1;
      min-height: 0;
    }

    :deep(.n-tabs-pane-wrapper) {
      flex: 1;
      min-height: 0;
      display: flex;
      flex-direction: column;
      overflow: hidden;
    }

    :deep(.n-tab-pane) {
      flex: 1;
      min-height: 0;
      display: flex;
      flex-direction: column;
      overflow: hidden;
    }
  }

  // 消息列表页签：筛选栏固定，表格吃掉剩余高度。规则/Webhook 页签内容较短，
  // 允许自身滚动。
  .messages-tab-content {
    flex: 1;
    min-height: 0;
    display: flex;
    flex-direction: column;
    overflow: hidden;
  }

  .rules-tab-content,
  .scenarios-tab-content,
  .webhook-tab-content {
    flex: 1;
    min-height: 0;
    overflow-y: auto;
    overscroll-behavior: contain;
    -webkit-overflow-scrolling: touch;
  }

  .scenario-groups {
    display: flex;
    flex-direction: column;
    gap: 12px;
    padding-bottom: 16px;
  }

  .scenario-group-count {
    font-size: 12px;
    color: var(--text-secondary);
  }

  .scenario-list {
    display: flex;
    flex-direction: column;
    gap: 10px;
  }

  .scenario-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 16px;
    padding: 8px 10px;
    border-radius: 6px;
    background: var(--bg-card-subtle);
  }

  .scenario-info {
    min-width: 0;
    flex: 1;
  }

  .scenario-title {
    display: flex;
    align-items: center;
    gap: 8px;
    font-size: 13px;
    font-weight: 500;
    color: var(--text-primary);
  }

  .scenario-desc {
    margin-top: 2px;
    font-size: 12px;
    color: var(--text-secondary);
  }

  .scenario-toggles {
    display: flex;
    align-items: center;
    gap: 18px;
    flex-shrink: 0;
  }

  .toggle-item {
    display: flex;
    align-items: center;
    gap: 8px;
  }

  .toggle-label {
    font-size: 12px;
    color: var(--text-secondary);
  }

  .filter-toolbar {
    flex-shrink: 0;
    display: flex;
    align-items: center;
    justify-content: space-between;
    margin-bottom: 12px;
    flex-wrap: wrap;
    gap: 10px;

    .filter-left {
      display: flex;
      align-items: center;
      gap: 12px;
      flex-wrap: wrap;
    }

    .filter-right {
      .result-count {
        font-size: 12px;
        color: var(--text-secondary);
      }
    }
  }

  .table-card {
    background-color: var(--bg-card);
    border-radius: 8px;
    padding: 12px 16px;
    box-shadow: var(--shadow-sm);

    &.table-flex-fill {
      padding: 0;
    }

    // 消息表格改用 NDataTable，单元格由 render 函数生成，样式需穿透 scoped。
    :deep(.unread-row td) {
      background-color: rgba(99, 102, 241, 0.04);
    }

    :deep(.rule-name-tag) {
      font-weight: 500;
      color: var(--text-primary);
    }

    :deep(.host-cell) {
      display: flex;
      align-items: center;
      gap: 6px;
      color: var(--text-secondary);

      &.clickable {
        cursor: pointer;
        color: #3b82f6;
        &:hover {
          text-decoration: underline;
        }
      }

      .host-name-text {
        font-weight: 500;
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
      }
    }

    :deep(.ai-interpret-summary) {
      display: inline-flex;
      align-items: center;
      gap: 4px;
      color: #6366f1;
      cursor: help;
      line-height: 1.4;
      font-size: 12px;
      max-width: 100%;

      // AI 解读是长句，列宽有限：单行省略号，完整内容走 tooltip。
      .ai-interpret-text {
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
      }
    }

    :deep(.muted-text) {
      color: var(--text-secondary);
      font-size: 12px;
    }

    :deep(.time-cell) {
      font-size: 12px;
      color: var(--text-secondary);
    }

    // 告警规则页签同样用 NDataTable（render 生成单元格，样式需穿透 scoped）。
    :deep(.rule-title-cell) {
      font-weight: 600;
      cursor: pointer;
      color: #3b82f6;
      &:hover {
        text-decoration: underline;
      }
    }
  }

  .muted-text {
    color: var(--text-secondary);
    font-size: 12px;
  }

  .toolbar-bar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    margin-bottom: 12px;

    .result-count {
      font-size: 12px;
      color: var(--text-secondary);
    }
  }

  .webhook-card {
    max-width: 650px;
    background-color: var(--bg-card);
    border: 1px solid var(--border-color);
    border-radius: 8px;

    .webhook-card-title {
      margin-bottom: 8px;
      font-size: 14px;
      font-weight: 600;
      color: var(--text-primary);
    }

    .webhook-intro {
      margin: 0;
      font-size: 13px;
      color: var(--text-secondary);
      line-height: 1.5;
    }

    .webhook-preview-box {
      margin-top: 14px;
      padding: 12px 14px;
      border-radius: 6px;
      background: rgba(99, 102, 241, 0.045);
      border: 1px solid rgba(99, 102, 241, 0.2);

      .preview-head {
        display: flex;
        align-items: center;
        justify-content: space-between;
        padding-bottom: 8px;
        margin-bottom: 8px;
        border-bottom: 1px solid var(--border-color);

        .preview-title {
          display: flex;
          align-items: center;
          gap: 6px;
          font-size: 13px;
          font-weight: 600;
          color: var(--text-primary);
        }

        .preview-note {
          font-size: 11px;
          color: var(--text-secondary);
        }
      }

      .preview-grid {
        display: grid;
        grid-template-columns: 72px minmax(0, 1fr);
        align-items: start;
        gap: 8px 10px;
        font-size: 12px;

        .preview-label {
          color: var(--text-secondary);
          line-height: 1.5;
        }

        .preview-value {
          min-width: 0;
          color: var(--text-primary);
          line-height: 1.5;

          &.mono {
            font-family: var(--font-mono, monospace);
            color: #10b981;
            word-break: break-all;
          }
        }

        .preview-code {
          min-width: 0;
          max-height: 150px;
          margin: 0;
          padding: 7px 9px;
          border-radius: 4px;
          overflow: auto;
          background: var(--code-box-bg);
          color: var(--text-primary);
          font-family: var(--font-mono, monospace);
          font-size: 11px;
          line-height: 1.45;
          white-space: pre-wrap;
          word-break: break-all;
        }
      }
    }

    .test-result-box {
      margin-top: 16px;
      padding: 12px 14px;
      border-radius: 6px;
      border: 1px solid var(--border-color);
      font-size: 12.5px;
      line-height: 1.5;

      &.success {
        background-color: rgba(24, 160, 88, 0.08);
        border-color: rgba(24, 160, 88, 0.3);
      }

      &.error {
        background-color: rgba(208, 48, 80, 0.08);
        border-color: rgba(208, 48, 80, 0.3);
      }

      .result-header {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 12px;
        margin-bottom: 6px;

        .result-title {
          display: flex;
          align-items: center;
          gap: 6px;
          font-weight: 600;
          color: var(--text-primary);
        }

        .result-meta {
          display: flex;
          align-items: center;
          gap: 8px;
          color: var(--text-secondary);
          font-size: 11.5px;
        }
      }

      .result-error {
        color: #d03050;
        margin-bottom: 6px;
        font-weight: 500;
      }

      .result-response {
        display: flex;
        flex-direction: column;
        gap: 4px;
        margin-top: 6px;

        .resp-label {
          font-size: 11px;
          color: var(--text-secondary);
        }

        code {
          padding: 4px 8px;
          border-radius: 4px;
          background: var(--code-box-bg);
          font-family: var(--font-mono, monospace);
          font-size: 11.5px;
          color: var(--text-primary);
          word-break: break-all;
          max-height: 120px;
          overflow-y: auto;
        }
      }
    }
  }
}

// 数字徽标个位数正圆（DESIGN.md §9.1 / AppShell.vue 同款）
.msg-badge :deep(.n-badge-sup) {
  box-sizing: border-box;
  min-width: 18px;
  padding: 0 5px;
  justify-content: center;
}

// 批量操作栏（NetworkList.vue 同款）
.batch-bar {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
  background: var(--bg-card);
  border: 1px solid var(--border-color);
  border-radius: 8px;
  padding: 8px 12px;
  margin-bottom: 12px;
  flex-shrink: 0;

  .batch-info {
    font-size: 13px;
    font-weight: 600;
    color: var(--text-primary);
  }

  .text-muted {
    color: var(--text-secondary);
    font-weight: 400;
  }

  .batch-summary {
    font-size: 12px;
    color: var(--text-secondary);
  }
}

/* 批量执行中的行：操作列整体置灰禁用，防单行操作与批量并发冲突（DESIGN.md §9.22） */
:deep(.batch-row-busy [data-col-key="actions"]) {
  pointer-events: none;
  opacity: 0.5;
}

// 批量删除确认弹窗：目标清单内部滚动，行数多也不撑出视口
.batch-confirm-body {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.batch-target-list {
  max-height: 180px;
  overflow-y: auto;
  border: 1px solid var(--border-color);
  border-radius: 6px;
  padding: 6px 10px;

  .batch-target-row {
    padding: 3px 0;
    font-size: 13px;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;

    &.muted {
      color: var(--text-secondary);
    }
  }
}

.field-hint {
  font-size: 12px;
  line-height: 1.6;
  color: var(--text-secondary);
  margin: 0;
}

// 批量执行行内进度（NetworkList .op-progress 同款色板；render 函数由
// NDataTable 在子组件渲染上下文里调用，样式须走 :deep 穿透）。
:deep(.batch-op-progress) {
  font-size: 12px;
  max-width: 100%;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;

  &.is-queued,
  &.is-running {
    color: #3b82f6;
  }

  &.is-done {
    color: #059669;
  }

  &.is-failed {
    color: #dc2626;
  }
}
</style>
