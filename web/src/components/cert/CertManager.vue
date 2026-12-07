<script setup lang="ts">
import { computed, h, onActivated, onDeactivated, onMounted, onUnmounted, reactive, ref, watch } from 'vue'
import {
  NAlert, NButton, NCard, NCollapse, NCollapseItem, NDataTable,
  NDescriptions, NDescriptionsItem, NDivider, NForm, NFormItem, NIcon, NInput,
  NModal, NPopconfirm, NPopover, NRadio, NRadioGroup, NSelect, NSpace, NSpin,
  NSwitch, NTabPane, NTabs, NTag, NTooltip, useDialog, useMessage,
} from 'naive-ui'
import type { DataTableColumns } from 'naive-ui'
import {
  AddCircleOutline, CloseCircleOutline, CloudUploadOutline,
  CopyOutline, CreateOutline, DocumentTextOutline, DownloadOutline,
  EyeOffOutline, EyeOutline,
  LockClosedOutline, RefreshOutline, ShieldCheckmarkOutline, SyncOutline,
  TimeOutline, TrashOutline,
} from '@vicons/ionicons5'
import {
  certDownloadUrl, createACMEAccount, deleteACMEAccount, deleteCert, getACMEAccountKey,
  getCertConfig,
  getCertDetail, getCertKey, importCert, issueCert, listACMEAccounts, listCerts, listPresets,
  mergeCerts, renewCert, reissueCert, updateACMEAccount, updateCertConfig, updateCertRemark,
  startManualDNSIssue, getManualDNSOrder, confirmManualDNSOrder, cancelManualDNSOrder,
  type ACMEAccount, type ACMEPreset, type Certificate, type CertDetail,
  type CertHubConfig, type ChallengeMode, type ManualDNSOrder,
} from '../../api/certs'
import { useRouter } from 'vue-router'
import { useTablePagination } from '../../composables/useTablePagination'
import { fmtDate } from '../../utils/time'
import { useAuthStore } from '../../stores/auth'
import CertTimeSettingsModal from './CertTimeSettingsModal.vue'
import CertLogModal from './CertLogModal.vue'

defineOptions({ name: 'CertManager' })

const message = useMessage()
const dialog = useDialog()
const auth = useAuthStore()
// 证书时间设置写的是系统级配置（/settings 仅管理员可读写），入口随之只给管理员。
const isAdmin = computed(() => auth.role === 'admin')
const showTimeSettings = ref(false)

const activeMainTab = ref<'certs' | 'accounts'>('certs')

// ---- 证书列表相关 ----
const certs = ref<Certificate[]>([])
const loadingCerts = ref(false)
const showIssue = ref(false)
const issuing = ref(false)
const issueDomains = ref('')
const selectedIssueAccountID = ref<string>('')
const issueChallenge = ref<ChallengeMode>('')

// ---- 批量删除 / 批量续期（范式见 NetworkList.vue） ----
// 勾选按证书 id 存、跨页保留；执行期 3 路并发、逐行显示进度、失败可重试。
const selectedCertIds = ref<Set<string>>(new Set())
const BATCH_CONCURRENCY = 3
type BatchPhase = 'queued' | 'running' | 'done' | 'failed'
const opStatus = ref<Record<string, { phase: BatchPhase; message?: string }>>({})
const batchRunning = ref(false)
const batchKind = ref<'delete' | 'renew' | null>(null)
const batchSummary = ref<{ done: number; failed: number; skipped: number } | null>(null)
const showBatchDeleteModal = ref(false)
const batchDeleteForce = ref(false)

// ---- 手动 DNS-01（管理员手动添加 TXT 解析） ----
const showManual = ref(false)
const manualOrder = ref<ManualDNSOrder | null>(null)
const confirming = ref(false)
const cancelling = ref(false)
let manualPollTimer: ReturnType<typeof setInterval> | null = null

// ---- 上传已有证书 ----
const showImport = ref(false)
const importing = ref(false)
const importCertPEM = ref('')
const importKeyPEM = ref('')

// ---- ACME 账户相关 ----
const accounts = ref<ACMEAccount[]>([])
const presets = ref<ACMEPreset[]>([])
const loadingAccounts = ref(false)
const showAccountModal = ref(false)
const editingAccountID = ref<string | null>(null)
const savingAccount = ref(false)
// 服务端只回传掩码（••••••••），绝不把掩码当明文回填输入框：既避免泄露形态
// 被误读成真实密钥，也避免用户点「显示密码」看到一串点号。这里只记住「已有密钥」
// 这一事实，输入框留空表示保持不变。
const hasEABHMAC = ref(false)
// 眼睛预览：仅在点击时经 admin-only 接口按需拉取明文（每次落一条高危审计），
// 拉回后填入输入框并以明文显示；再次点击收起为密码点。
const hmacRevealed = ref(false)
const revealingHMAC = ref(false)

const accountForm = reactive({
  name: '',
  provider_id: 'letsencrypt',
  directory_url: 'https://acme-v02.api.letsencrypt.org/directory',
  email: '',
  eab_key_id: '',
  eab_hmac_key: '',
  is_default: false,
})

// ---- dns-mng 集成配置 ----
const showConfig = ref(false)
const savingConfig = ref(false)
const config = reactive<CertHubConfig>({
  enabled: false,
  base_url: '',
  username: '',
  password: '',
})

let pollTimer: ReturnType<typeof setInterval> | null = null
// 签发观察窗口的局部轮询提升为组件级，组件切走/卸载时必须清掉，
// 否则签发后立刻离开页面会留下一个最多跑 10 分钟的孤儿 timer。
let issuePollTimer: ReturnType<typeof setInterval> | null = null

function clearIssuePoll() {
  if (issuePollTimer) {
    clearInterval(issuePollTimer)
    issuePollTimer = null
  }
}

let reissuePollTimer: ReturnType<typeof setInterval> | null = null

function clearReissuePoll() {
  if (reissuePollTimer) {
    clearInterval(reissuePollTimer)
    reissuePollTimer = null
  }
}

const configReady = computed(() => config.enabled && config.base_url !== '')

// ---- 证书与任务日志弹窗 ----
const showLogModal = ref(false)
const logModalCertId = ref('')
const logModalTaskId = ref('')
const logModalTitle = ref('')
const logModalDomains = ref<string[]>([])

function openCertLog(cert: Certificate) {
  logModalCertId.value = cert.id
  logModalTaskId.value = ''
  logModalTitle.value = `证书执行日志 · ${cert.domains[0] || cert.id}`
  logModalDomains.value = cert.domains
  showLogModal.value = true
}

function openTaskLog(taskId: string, domains: string[]) {
  logModalCertId.value = ''
  logModalTaskId.value = taskId
  logModalTitle.value = `证书签发任务日志 · ${domains[0] || taskId}`
  logModalDomains.value = domains
  showLogModal.value = true
}

function openManualOrderLog() {
  if (!manualOrder.value) return
  logModalCertId.value = manualOrder.value.id
  logModalTaskId.value = ''
  logModalTitle.value = `手动 DNS-01 验证日志 · ${manualOrder.value.identifiers[0] || manualOrder.value.id}`
  logModalDomains.value = manualOrder.value.identifiers
  showLogModal.value = true
}

function onLogModalCompleted(_certId?: string) {
  loadCerts()
}

const daysLeft = (cert: Certificate) =>
  Math.max(0, Math.floor((new Date(cert.not_after).getTime() - Date.now()) / 86400000))

// 证书列表列（宝塔式 12 列）：勾选 / 域名 / 其他域名 / 申请方式 / ACME 账号 /
// 状态 / 日志 / 颁发组织 / 备注 / 自动续签 / 过期时间 / 操作。
// 列宽按内容贴合：ACME 账号与颁发组织放得下「Google Trust Services」
// （21 字符）、申请方式放得下「手动 DNS-01 签发」标签、过期时间单行
// 放得下天数标签 + 日期、操作列放得下 5 个按钮；12 列宽合计 1720，
// 与模板 :scroll-x 一致，改任一列宽时同步改 scroll-x。
const certColumns = computed<DataTableColumns<Certificate>>(() => [
  ...(isAdmin.value
    ? [{
        // 批量勾选列：NDataTable 复选框列取 40px（BatchExec.vue 同款口径；
        // DESIGN.md §9.20 的 28px 是 flex 行列表口径，复选框 + 单元格内边距放不下）。
        type: 'selection' as const,
        width: 40,
        fixed: 'left' as const,
        disabled: () => batchRunning.value,
      }]
    : []),
  {
    title: '域名',
    key: 'domains',
    width: 160,
    fixed: 'left',
    ellipsis: { tooltip: true },
    render: (row) => h('span', { style: 'font-weight: 500' }, row.domains[0] || '-'),
  },
  {
    title: '其他域名',
    key: 'other_domains',
    width: 120,
    ellipsis: { tooltip: true },
    render: (row) => {
      const rest = row.domains.slice(1)
      return rest.length
        ? h('span', null, rest.join('、'))
        : h('span', { style: 'color: #999' }, '-')
    },
  },
  {
    title: '申请方式',
    key: 'source',
    width: 130,
    render: (r) => {
      if (!r.source) return h('span', { style: 'color: #999' }, '-')
      const m = certSourceMeta(r.source)
      return h(NTag, { size: 'small', type: m.type, bordered: false }, { default: () => m.text })
    },
  },
  {
    title: 'ACME 账号',
    key: 'account_name',
    width: 170,
    ellipsis: { tooltip: true },
    render: (r) => r.account_name || h('span', { style: 'color: #999' }, '-'),
  },
  {
    title: '状态',
    key: 'status',
    width: 90,
    render: (r) => {
      const s = certStatus(r)
      return h('div', null, [
        h(NTag, { size: 'small', type: s.type, bordered: false }, { default: () => s.text }),
        batchProgressNode(r),
      ])
    },
  },
  {
    title: '日志',
    key: 'last_error',
    width: 150,
    render: (r) => {
      if (r.status === 'pending' || r.renewing) {
        return h(
          NButton,
          {
            size: 'tiny',
            type: 'info',
            secondary: true,
            onClick: () => openCertLog(r),
          },
          {
            icon: () => h(NIcon, { class: 'rotating' }, { default: () => h(SyncOutline) }),
            default: () => (r.status === 'pending' ? '签发中 · 日志' : '续期中 · 日志'),
          },
        )
      }
      if (r.last_error || r.status === 'failed') {
        const errText = r.last_error || '签发失败'
        return h(
          NPopover,
          { trigger: 'hover', placement: 'top', showArrow: false },
          {
            trigger: () =>
              h(
                NButton,
                {
                  size: 'tiny',
                  type: 'error',
                  secondary: true,
                  style: 'max-width: 100%',
                  onClick: () => openCertLog(r),
                },
                {
                  icon: () => h(NIcon, null, { default: () => h(CloseCircleOutline) }),
                  default: () => '异常 · 查看日志',
                },
              ),
            default: () => [
              h('div', { style: 'font-size: 11px; color: #999; margin-bottom: 4px' }, '最近一次失败原因（点击查看完整日志）'),
              h('div', { style: 'font-size: 12px; line-height: 1.6; word-break: break-all; max-width: 340px; max-height: 200px; overflow: auto;' }, errText),
            ],
          },
        )
      }
      return h(
        NButton,
        {
          size: 'tiny',
          quaternary: true,
          onClick: () => openCertLog(r),
        },
        {
          icon: () => h(NIcon, null, { default: () => h(DocumentTextOutline) }),
          default: () => '查看日志',
        },
      )
    },
  },
  {
    title: '颁发组织',
    key: 'issuer',
    width: 170,
    ellipsis: { tooltip: true },
    render: (r) => r.issuer || h('span', { style: 'color: #999' }, '-'),
  },
  {
    title: '备注',
    key: 'remark',
    width: 150,
    render: (r) => renderRemarkCell(r),
  },
  {
    title: '自动续签',
    key: 'auto_renew',
    width: 90,
    render: (r) => {
      if (r.status === 'pending') {
        return h('span', { style: 'color: #999' }, '-')
      }
      return r.auto_renew
        ? h(NTag, { size: 'small', type: 'success', bordered: false }, { default: () => '自动续签' })
        : h(NTag, { size: 'small', type: 'warning', bordered: false, title: '该证书不会自动续期，到期前将经告警中心提醒，请手动重新签发或上传' }, { default: () => '手动维护' })
    },
  },
  {
    title: '过期时间',
    key: 'not_after',
    width: 200,
    render: (row) => {
      if (row.status === 'pending') {
        return h('span', { style: 'color: #999' }, '签发中')
      }
      if (row.status === 'failed' || !row.not_after || new Date(row.not_after).getTime() === 0) {
        return h('span', { style: 'color: #999' }, '-')
      }
      const days = daysLeft(row)
      const type = days > 30 ? 'success' : days > 7 ? 'warning' : 'error'
      // 单行展示：天数标签 + 日期并排不换行（此前 NTag + div 两行结构占两行高）。
      return h('div', { style: 'display: flex; align-items: center; gap: 6px; white-space: nowrap' }, [
        h(NTag, { size: 'small', type, bordered: false }, { default: () => (days > 0 ? `${days} 天后到期` : '已过期') }),
        h('span', { style: 'font-size: 11px; color: #999' }, formatDate(row.not_after)),
      ])
    },
  },
  {
    title: '操作',
    key: 'actions',
    width: 250,
    fixed: 'right',
    render: (r) =>
      h(NSpace, { size: 6, wrap: false }, {
        default: () => [
          // 文字按钮放前面（详情、编辑、申请），图标按钮放后面（下载、删除），视觉统一规整
          h(NButton, { size: 'tiny', secondary: true, onClick: () => openDetail(r) }, { default: () => '详情' }),
          h(NButton, { size: 'tiny', secondary: true, onClick: () => openEditRemark(r) }, { default: () => '编辑' }),
          // 手动上传的证书没有 ACME 账户：申请会被服务端回落到默认账户重新签发并
          // 覆盖上传的材料，语义上应为「重新上传」而非申请，故不展示申请按钮。
          ...(r.source === 'manual_upload'
            ? []
            : [
                h(
                  NButton,
                  {
                    size: 'tiny',
                    secondary: true,
                    disabled: r.status === 'pending' || r.renewing,
                    title: r.status === 'pending' ? '签发中，暂不可重复申请' : '重新申请签发证书',
                    onClick: () => doRenew(r),
                  },
                  { default: () => '申请' },
                ),
              ]),
          // 未签发完成或签发失败的占位记录无证书材料，隐藏下载按钮
          ...(r.status === 'pending' || r.status === 'failed'
            ? []
            : [
                h(
                  NButton,
                  { size: 'tiny', secondary: true, title: '下载证书（.crt 公钥链，不含私钥）', onClick: () => window.open(certDownloadUrl(r.id), '_blank') },
                  { icon: () => h(NIcon, null, { default: () => h(DownloadOutline) }) },
                ),
              ]),
          h(
            NPopconfirm,
            { onPositiveClick: () => doDelete(r) },
            {
              trigger: () => h(NButton, { size: 'tiny', secondary: true, type: 'error' }, { default: () => h(NIcon, null, { default: () => h(TrashOutline) }) }),
              default: () => `确定删除证书（${r.domains[0] || r.id} 等）？`,
            },
          ),
        ],
      }),
  },
])

// ---- 编辑证书（PUT /certs/:id/remark 改备注 + POST /certs/:id/reissue
// 按新配置重新签发；配置改动触发签发、备注单独改只保存备注） ----
const showRemarkModal = ref(false)
const editingRemarkCert = ref<Certificate | null>(null)
const remarkDraft = ref('')
const editAccountID = ref('')
const editDomains = ref('')
const editChallenge = ref<ChallengeMode>('')
const remarkSaving = ref(false)

function parseDomainList(text: string): string[] {
  return text
    .split(/[\n,]/)
    .map((d) => d.trim().toLowerCase())
    .filter((d) => d.length > 0)
}

const editConfigChanged = computed(() => {
  const cert = editingRemarkCert.value
  if (!cert) return false
  return (
    editAccountID.value !== (cert.account_id || '') ||
    parseDomainList(editDomains.value).join('\n') !== (cert.domains || []).map((d) => d.toLowerCase()).join('\n') ||
    editChallenge.value !== (cert.challenge || '')
  )
})

const editRemarkChanged = computed(() => {
  const cert = editingRemarkCert.value
  if (!cert) return false
  return remarkDraft.value.trim() !== (cert.remark || '')
})

// 泛域名只能 DNS 验证：与申请弹窗同一条判据。
const editWildcardDetected = computed(() =>
  parseDomainList(editDomains.value).some((d) => d.startsWith('*.')),
)

watch(editWildcardDetected, (has) => {
  if (has && editChallenge.value === 'http-01') {
    editChallenge.value = ''
    message.info('检测到泛域名，已切换为自动（泛域名强制 DNS-01）')
  }
})

function openEditRemark(r: Certificate) {
  editingRemarkCert.value = r
  remarkDraft.value = r.remark || ''
  editAccountID.value = r.account_id || ''
  editDomains.value = (r.domains || []).join('\n')
  editChallenge.value = (r.challenge || '') as ChallengeMode
  showRemarkModal.value = true
}

function startReissuePoll(certId: string) {
  // 重签是异步的：轮询证书 renewing 标志看终态（签发成功后
  // storeResult 重建记录、Renewing 清零；失败则 markError 置 LastError）。
  let tries = 0
  clearReissuePoll()
  reissuePollTimer = setInterval(async () => {
    tries++
    try {
      await loadCerts()
    } catch {
      /* 忽略单次刷新失败 */
    }
    const found = certs.value.find((c) => c.id === certId)
    if (found && !found.renewing) {
      clearReissuePoll()
      if (found.last_error) {
        message.error(found.last_error)
      } else {
        message.success('证书已按新配置重新签发')
      }
      return
    }
    if (tries >= 120) {
      clearReissuePoll()
      if (found && found.renewing) {
        message.info('证书仍在签发中（已等待 10 分钟，后台继续执行），列表每 30 秒刷新，完成后状态会自动更新')
      }
    }
  }, 5000)
}

async function saveRemarkModal() {
  if (!editingRemarkCert.value || remarkSaving.value) return
  const cert = editingRemarkCert.value
  const configChanged = editConfigChanged.value
  const remarkChanged = editRemarkChanged.value
  if (!configChanged && !remarkChanged) {
    message.info('没有需要保存的改动')
    showRemarkModal.value = false
    return
  }
  if (configChanged) {
    const domains = parseDomainList(editDomains.value)
    if (domains.length === 0) {
      message.warning('请填写至少一个域名')
      return
    }
    if (editWildcardDetected.value && editChallenge.value === 'http-01') {
      message.warning('检测到泛域名（*.），只能使用 DNS-01 验证')
      return
    }
    if (editChallenge.value === 'dns-01' && !configReady.value) {
      message.warning('已选择 DNS-01 验证，请先配置并启用 dns-mng 集成')
      showConfig.value = true
      return
    }
  }
  remarkSaving.value = true
  try {
    // 备注先保存：重签失败也不丢备注改动。
    if (remarkChanged) {
      const updated = await updateCertRemark(cert.id, remarkDraft.value.trim())
      const found = certs.value.find((c) => c.id === cert.id)
      if (found) found.remark = updated.remark
      if (!configChanged) message.success('备注已保存')
    }
    if (configChanged) {
      const domains = parseDomainList(editDomains.value)
      const res = await reissueCert(cert.id, domains, editAccountID.value || undefined, editChallenge.value || undefined)
      showRemarkModal.value = false
      if (res.order) {
        // 手动 DNS-01：打开解析指引弹窗，确认后落到同一条记录。
        openManualModal(res.order)
        return
      }
      message.success(res.message || '重新签发请求已受理')
      if (res.task_id) {
        openTaskLog(res.task_id, domains)
      }
      await loadCerts()
      startReissuePoll(cert.id)
      return
    }
    showRemarkModal.value = false
  } catch (e: any) {
    message.error(e?.message || '保存失败')
  } finally {
    remarkSaving.value = false
  }
}

// 备注单元格：内容省略展示 + 铅笔按钮打开备注编辑弹窗。
function renderRemarkCell(r: Certificate) {
  return h(NSpace, { size: 2, align: 'center', wrap: false }, {
    default: () => [
      h(
        'span',
        {
          style:
            'display: inline-block; max-width: 96px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; vertical-align: middle;' +
            (r.remark ? '' : ' color: #999'),
          title: r.remark || '',
        },
        r.remark || '-',
      ),
      h(
        NButton,
        { size: 'tiny', quaternary: true, title: '编辑备注', onClick: () => openEditRemark(r) },
        { icon: () => h(NIcon, null, { default: () => h(CreateOutline) }) },
      ),
    ],
  })
}

// ACME 账户列表列
const accountColumns = computed<DataTableColumns<ACMEAccount>>(() => [
  {
    title: '机构名称',
    key: 'name',
    width: 220,
    render: (row) =>
      h(NSpace, { size: 6, align: 'center' }, {
        default: () => [
          h('span', { style: 'font-weight: 600' }, row.name),
          row.is_default ? h(NTag, { size: 'tiny', type: 'success', bordered: false }, { default: () => '默认' }) : null,
        ],
      }),
  },
  {
    title: 'ACME Directory URL',
    key: 'directory_url',
    width: 310,
    // URL 常是长无空格单行文本：内置 ellipsis tooltip 默认一行铺开且无
    // 宽度上限，弹层会宽到被视口裁掉。限宽 + 任意断行 + 限高滚动（§9.4），
    // 保证整条 URL 在弹层内完整可读（tooltip 选项原样透传给 NTooltip）。
    ellipsis: {
      tooltip: {
        scrollable: true,
        style: { maxWidth: '480px' },
        contentStyle: { maxHeight: '320px', wordBreak: 'break-all' as const },
      },
    },
    render: (r) => h('code', { style: 'font-size: 11px' }, r.directory_url),
  },
  {
    title: '账户邮箱',
    key: 'email',
    width: 180,
    ellipsis: { tooltip: true },
    // 无 render 时空邮箱渲染为空白：加空值回落，与同表其他列一致。
    render: (r) => r.email || h('span', { style: 'color: #999' }, '-'),
  },
  {
    title: 'EAB 外部绑定',
    key: 'eab_key_id',
    width: 140,
    render: (r) => r.eab_key_id ? h(NTag, { size: 'tiny', type: 'info', bordered: false }, { default: () => '已配置 EAB' }) : h('span', { style: 'color: #999' }, '无需 EAB'),
  },
  {
    title: '操作',
    key: 'actions',
    width: 160,
    render: (r) =>
      h(NSpace, { size: 6 }, {
        default: () => [
          h(NButton, { size: 'tiny', secondary: true, onClick: () => openEditAccount(r) }, { default: () => '编辑' }),
          h(
            NPopconfirm,
            { onPositiveClick: () => doDeleteAccount(r) },
            {
              trigger: () => h(NButton, { size: 'tiny', secondary: true, type: 'error' }, { default: () => h(NIcon, null, { default: () => h(TrashOutline) }) }),
              default: () => `确定删除机构账户「${rowName(r)}」？`,
            },
          ),
        ],
      }),
  },
])

function rowName(r: ACMEAccount) { return r.name }

// 默认标记与机构表「机构名称」列的绿色 NTag 统一，不再用「(默认)」括号文字。
const accountSelectOptions = computed(() =>
  accounts.value.map((a) => ({
    label: () =>
      h(NSpace, { size: 6, align: 'center', wrap: false }, {
        default: () => [
          h('span', null, `${a.name} [${a.directory_url}]`),
          a.is_default
            ? h(NTag, { size: 'tiny', type: 'success', bordered: false }, { default: () => '默认' })
            : null,
        ],
      }),
    value: a.id,
  })),
)

function formatDate(v: string) {
  return fmtDate(v)
}

type TagType = 'default' | 'success' | 'warning' | 'error' | 'info'

// 列表与详情弹窗共用的状态标签判定（签发中/失败/续期中/异常优先，随后按有效期判定）
function certStatus(c: Certificate): { type: TagType; text: string } {
  if (c.status === 'pending') return { type: 'info', text: '签发中' }
  if (c.status === 'failed') return { type: 'error', text: '签发失败' }
  if (c.renewing) return { type: 'info', text: '续期中' }
  if (c.last_error) return { type: 'error', text: '异常' }
  const now = Date.now()
  if (c.not_after && new Date(c.not_after).getTime() <= now) return { type: 'error', text: '已过期' }
  if (c.not_before && new Date(c.not_before).getTime() > now) return { type: 'warning', text: '未生效' }
  return { type: 'success', text: '正常' }
}

function certSourceMeta(s: NonNullable<Certificate['source']>): { type: TagType; text: string } {
  switch (s) {
    case 'acme':
      return { type: 'info', text: 'ACME 自动签发' }
    case 'manual_dns01':
      return { type: 'warning', text: '手动 DNS-01 签发' }
    default:
      return { type: 'default', text: '手动上传' }
  }
}

// 两表分页走统一 composable（AGENTS.md §8.2）：页码随行数收敛
const { pagination: certPagination } = useTablePagination({ rowCount: computed(() => certs.value.length) })
const { pagination: accountPagination } = useTablePagination({ rowCount: computed(() => accounts.value.length) })

// ---- 证书详情弹窗 ----
const router = useRouter()
const showDetail = ref(false)
const detail = ref<CertDetail | null>(null)
const detailLoading = ref(false)
const detailError = ref('')
// 私钥明文：与证书链并列展示，打开详情时经显式查看端点拉取（adminOnly + 高危审计）
const keyPEM = ref('')
const keyError = ref('')

// 有效期进度：证书生命周期内已消耗的百分比，供有效期进度条展示
const validityPct = computed(() => {
  const d = detail.value
  if (!d?.not_before || !d?.not_after) return null
  const start = new Date(d.not_before).getTime()
  const end = new Date(d.not_after).getTime()
  if (!isFinite(start) || !isFinite(end) || end <= start) return null
  const pct = ((Date.now() - start) / (end - start)) * 100
  return Math.min(100, Math.max(0, Math.round(pct)))
})

// 进度条颜色随剩余天数分档：>30 天绿、>7 天琥珀、其余红
const validityColor = computed(() => {
  const days = detail.value ? daysLeft(detail.value) : 0
  if (days > 30) return '#10b981'
  if (days > 7) return '#f59e0b'
  return '#ef4444'
})

async function openDetail(cert: Certificate) {
  showDetail.value = true
  detail.value = null
  detailError.value = ''
  keyPEM.value = ''
  keyError.value = ''
  detailLoading.value = true
  try {
    detail.value = await getCertDetail(cert.id)
  } catch (e: any) {
    detailError.value = e?.message || '加载证书详情失败'
  } finally {
    detailLoading.value = false
  }
  // 私钥经显式查看端点按需拉取；失败仅提示，不影响其余详情展示。
  if (detail.value) {
    try {
      keyPEM.value = await getCertKey(cert.id)
    } catch (e: any) {
      keyError.value = e?.message || '加载私钥失败'
    }
  }
}

// 通用复制：DNS TXT 记录 / 序列号 / 指纹 / 证书链共用，复制结果经全局 message 反馈
async function copyText(text: string | undefined, label: string) {
  if (!text) return
  try {
    await navigator.clipboard.writeText(text)
    message.success(`${label}已复制到剪贴板`)
  } catch {
    message.error('复制失败，请手动选择文本复制')
  }
}

async function copyChain() {
  await copyText(detail.value?.chain_pem, '证书链')
}

async function copyKey() {
  await copyText(keyPEM.value, '私钥')
}

async function loadConfig() {
  try {
    const cfg = await getCertConfig()
    Object.assign(config, cfg)
  } catch {
    /* keep defaults */
  }
}

async function loadPresets() {
  try {
    presets.value = await listPresets()
  } catch {
    presets.value = []
  }
}

async function loadAccounts() {
  loadingAccounts.value = true
  try {
    accounts.value = await listACMEAccounts()
    const def = accounts.value.find((a) => a.is_default) || accounts.value[0]
    if (def && !selectedIssueAccountID.value) {
      selectedIssueAccountID.value = def.id
    }
  } catch (e: any) {
    message.error(e.message || '获取 ACME 机构列表失败')
  } finally {
    loadingAccounts.value = false
  }
}

async function loadCerts(clearBatch = false) {
  loadingCerts.value = true
  try {
    certs.value = (await listCerts()) as Certificate[]
    // 手动刷新时清除上一批的旧进度（30s 自动轮询与签发轮询保留失败进度供重试/强删）
    if (clearBatch && !batchRunning.value) {
      opStatus.value = {}
      batchSummary.value = null
      batchKind.value = null
    }
  } catch (e: any) {
    message.error(e.message || '获取证书列表失败')
  } finally {
    loadingCerts.value = false
  }
}

async function saveConfig() {
  if (config.enabled) {
    if (!config.base_url.trim()) {
      message.warning('请填写 dns-mng 服务地址')
      return
    }
    if (!config.username || !config.password) {
      message.warning('请填写 dns-mng Basic Auth 账号密码')
      return
    }
  }
  savingConfig.value = true
  try {
    const saved = await updateCertConfig({ ...config })
    Object.assign(config, saved)
    message.success('证书中心 dns-mng 配置已保存')
    showConfig.value = false
  } catch (e: any) {
    message.error(e.message || '保存失败')
  } finally {
    savingConfig.value = false
  }
}

function openCreateAccount() {
  editingAccountID.value = null
  accountForm.name = "Google Trust Services"
  accountForm.provider_id = "google"
  accountForm.directory_url = "https://dv.acme-v02.api.pki.goog/directory"
  accountForm.email = ""
  accountForm.eab_key_id = ""
  accountForm.eab_hmac_key = ""
  hasEABHMAC.value = false
  hmacRevealed.value = false
  accountForm.is_default = false
  showAccountModal.value = true
}

function applyPreset(preset: ACMEPreset) {
  accountForm.name = preset.name
  accountForm.provider_id = preset.id
  accountForm.directory_url = preset.directory_url
}

function openEditAccount(acc: ACMEAccount) {
  editingAccountID.value = acc.id
  accountForm.name = acc.name
  accountForm.provider_id = acc.provider_id
  accountForm.directory_url = acc.directory_url
  accountForm.email = acc.email
  accountForm.eab_key_id = acc.eab_key_id || ''
  // 列表接口返回的是掩码，不能当作密钥回填。
  hasEABHMAC.value = !!(acc.eab_hmac_key && acc.eab_hmac_key.trim())
  accountForm.eab_hmac_key = ''
  hmacRevealed.value = false
  accountForm.is_default = acc.is_default
  showAccountModal.value = true
}

// 眼睛预览：输入框有内容时只切换明/密文显示；编辑已有账户且输入框为空时，
// 才经管理员专属接口按需拉取服务端保存的真实 Key（每次查看各落一条高危审计，
// 与证书私钥 / AI API Key 明文查看同惯例）。
async function toggleHMACPreview() {
  if (hmacRevealed.value) {
    hmacRevealed.value = false
    return
  }
  if (accountForm.eab_hmac_key) {
    hmacRevealed.value = true
    return
  }
  const id = editingAccountID.value
  if (!id || !hasEABHMAC.value) return
  revealingHMAC.value = true
  try {
    const real = await getACMEAccountKey(id)
    // 拉取期间用户可能已输入新值，这种情况不覆盖用户输入
    if (!accountForm.eab_hmac_key) accountForm.eab_hmac_key = real
    hmacRevealed.value = true
  } catch (e: any) {
    message.error(e.message || '读取已保存的 EAB HMAC Key 失败')
  } finally {
    revealingHMAC.value = false
  }
}

// 眼睛可用条件：输入框里有自己输入的新值（纯前端明/密文切换），或管理员要拉取
// 服务端保存的真实值——非管理员既不写账户也看不到明文。
const canPreviewHMAC = computed(
  () => !!accountForm.eab_hmac_key || (!!editingAccountID.value && hasEABHMAC.value && isAdmin.value),
)

// 是否当前填写的是 Google Trust Services（含测试环境与手工填写的 pki.goog 地址）。
// GTS 独有的约束（必须填 contact、EAB Key 仅 7 天有效）不能挂到其他机构上，
// 提示文案一律按这个判据显隐，否则选中 ZeroSSL/SSL.com/Let's Encrypt 时会误导。
const isGTS = computed(() => {
  const raw = accountForm.directory_url.trim().replace(/\/+$/, '')
  if (!raw) return false
  const preset = presets.value.find((p) => (p.directory_url || '').replace(/\/+$/, '') === raw)
  if (preset) return preset.id === 'google' || preset.id === 'google_staging'
  try {
    const host = new URL(raw).hostname.toLowerCase()
    return host === 'pki.goog' || host.endsWith('.pki.goog')
  } catch {
    return false
  }
})

// 与后端 cert.RequiresContact 同一条判据：预设声明的 requires_contact 优先，
// 主机名兜底（覆盖手工填写的 GTS 地址）。GTS 拒绝不带 contact 的 newAccount，
// 这里提前拦下并给出可操作的提示。
const contactRequired = computed(() => {
  const raw = accountForm.directory_url.trim().replace(/\/+$/, '')
  if (!raw) return false
  const preset = presets.value.find((p) => (p.directory_url || '').replace(/\/+$/, '') === raw)
  if (preset?.requires_contact) return true
  try {
    const host = new URL(raw).hostname.toLowerCase()
    return host === 'pki.goog' || host.endsWith('.pki.goog')
  } catch {
    return false
  }
})

async function submitAccount() {
  if (!accountForm.name.trim()) {
    message.warning('请填写机构名称')
    return
  }
  if (!accountForm.directory_url.trim()) {
    message.warning('请填写 ACME Directory URL')
    return
  }
  if (contactRequired.value && !accountForm.email.trim()) {
    message.warning('该机构要求填写联系邮箱，否则账户注册会被 CA 拒绝')
    return
  }
  savingAccount.value = true
  try {
    // 编辑时留空 = 保留服务端已有的 HMAC Key（服务端对空值与掩码都不会覆盖）。
    const payload = { ...accountForm, eab_hmac_key: accountForm.eab_hmac_key.trim() }
    if (editingAccountID.value) {
      await updateACMEAccount(editingAccountID.value, payload)
      message.success('机构账户已更新')
    } else {
      await createACMEAccount(payload)
      message.success('机构账户已添加')
    }
    showAccountModal.value = false
    await loadAccounts()
  } catch (e: any) {
    message.error(e.message || '保存机构账户失败')
  } finally {
    savingAccount.value = false
  }
}

async function doDeleteAccount(acc: ACMEAccount) {
  try {
    await deleteACMEAccount(acc.id)
    message.success('机构账户已删除')
    await loadAccounts()
  } catch (e: any) {
    message.error(e.message || '删除失败')
  }
}

function openIssue() {
  issueDomains.value = ''
  issueChallenge.value = ''
  if (!selectedIssueAccountID.value && accounts.value.length > 0) {
    const def = accounts.value.find((a) => a.is_default) || accounts.value[0]
    if (def) selectedIssueAccountID.value = def.id
  }
  showIssue.value = true
}

function openImport() {
  importCertPEM.value = ''
  importKeyPEM.value = ''
  showImport.value = true
}

async function doImport() {
  if (!importCertPEM.value.trim() || !importKeyPEM.value.trim()) {
    message.warning('请填写完整的证书内容与私钥内容')
    return
  }
  importing.value = true
  try {
    const crt = await importCert(importCertPEM.value.trim(), importKeyPEM.value.trim())
    message.success(`证书已导入（${crt.domains.join('、') || crt.id}）`)
    showImport.value = false
    await loadCerts()
  } catch (e: any) {
    message.error(e.message || '导入失败')
  } finally {
    importing.value = false
  }
}

// 泛域名（*.example.com）在 ACME 里只会拿到 dns-01 挑战，选 HTTP-01 必然失败。
// 这里提前识别并锁死选项，与后端 issueACME 的前置校验同一条判据。
const wildcardDetected = computed(() =>
  issueDomains.value
    .split(/[\n,]/)
    .map((d) => d.trim().toLowerCase())
    .some((d) => d.startsWith('*.')),
)

// 已选 HTTP-01 后又输入了泛域名：自动退回「自动」，由后端按 DNS-01 执行。
watch(wildcardDetected, (has) => {
  if (has && issueChallenge.value === 'http-01') {
    issueChallenge.value = ''
    message.info('检测到泛域名，已切换为自动（泛域名强制 DNS-01）')
  }
})

async function doIssue() {
  const domains = issueDomains.value
    .split(/[\n,]/)
    .map((d) => d.trim())
    .filter((d) => d.length > 0)
  if (domains.length === 0) {
    message.warning('请填写至少一个域名')
    return
  }
  if (wildcardDetected.value && issueChallenge.value === 'http-01') {
    message.warning('检测到泛域名（*.），只能使用 DNS-01 验证')
    return
  }
  if (issueChallenge.value === 'dns-01' && !configReady.value) {
    message.warning('已选择 DNS-01 验证，请先配置并启用 dns-mng 集成')
    showConfig.value = true
    return
  }
  issuing.value = true
  try {
    // 手动 DNS-01：同步返回待添加的 TXT 记录，打开解析指引弹窗。
    if (issueChallenge.value === 'dns-01-manual') {
      const order = await startManualDNSIssue(domains, selectedIssueAccountID.value || undefined)
      showIssue.value = false
      openManualModal(order)
      return
    }
    const res = await issueCert(domains, selectedIssueAccountID.value || undefined, issueChallenge.value || undefined)
    message.success(res.message || '签发请求已受理')
    showIssue.value = false
    if (res.task_id) {
      openTaskLog(res.task_id, domains)
    }
    // 点击立刻产生证书记录：立即重新拉取证书列表展示「签发中」占位记录
    await loadCerts()

    // 签发是异步的（DNS-01 需等待 TXT 生效，最长 10 分钟），签发后每 5 秒刷新一次、
    // 最多轮询 120 次（共 10 分钟），直到新证书完成签发（issued 或 failed）。
    const targetCertId = res.cert_id
    let tries = 0
    clearIssuePoll()
    issuePollTimer = setInterval(async () => {
      tries++
      try {
        await loadCerts()
      } catch {
        /* 忽略单次刷新失败 */
      }
      if (targetCertId) {
        const found = certs.value.find((c) => c.id === targetCertId)
        if (found && found.status !== 'pending') {
          clearIssuePoll()
          if (found.status === 'issued') {
            message.success('证书签发成功')
          } else if (found.status === 'failed') {
            message.error(found.last_error || '证书签发失败')
          }
          return
        }
      }
      if (tries >= 120) {
        clearIssuePoll()
        // 10 分钟观察窗口只覆盖传播等待：多域名订单的 CA 逐授权轮询还
        // 可能更久。窗口结束不是失败——后台仍在执行，列表 30 秒刷新会
        // 自动带回终态；静默停表会让用户误以为签发卡死了。
        if (targetCertId) {
          const found = certs.value.find((c) => c.id === targetCertId)
          if (found && found.status === 'pending') {
            message.info('证书仍在签发中（已等待 10 分钟，后台继续执行），列表每 30 秒刷新，完成后状态会自动更新')
          }
        }
      }
    }, 5000)
  } catch (e: any) {
    message.error(e.message || '签发请求失败')
  } finally {
    issuing.value = false
  }
}

// ---- 手动 DNS-01：管理员按指引添加 TXT 解析后确认验证 ----
function openManualModal(order: ManualDNSOrder) {
  manualOrder.value = order
  showManual.value = true
}

function stopManualPolling() {
  if (manualPollTimer) {
    clearInterval(manualPollTimer)
    manualPollTimer = null
  }
}

function closeManualModal() {
  stopManualPolling()
  showManual.value = false
}

// 弹窗被遮罩/ESC 关闭时也要停止轮询
watch(showManual, (v) => {
  if (!v) stopManualPolling()
})

// 管理员确认已完成 DNS 解析：通知 CA 开始验证，随后轮询任务状态。
async function confirmDNS() {
  if (!manualOrder.value) return
  confirming.value = true
  try {
    await confirmManualDNSOrder(manualOrder.value.id)
    manualOrder.value.status = 'verifying'
    manualOrder.value.error = ''
    message.success('已通知 CA 开始验证，请稍候')
    pollManualOrder()
  } catch (e: any) {
    message.error(e.message || '确认验证失败')
  } finally {
    confirming.value = false
  }
}

// 取消待处理的手动签发任务：服务端删除订单，CA 侧订单自然过期。
async function cancelManual() {
  if (!manualOrder.value) return
  cancelling.value = true
  try {
    const res = await cancelManualDNSOrder(manualOrder.value.id)
    message.success(res.message || '已取消签发任务')
    closeManualModal()
    manualOrder.value = null
  } catch (e: any) {
    message.error(e.message || '取消任务失败')
  } finally {
    cancelling.value = false
  }
}

function pollManualOrder() {
  stopManualPolling()
  manualPollTimer = setInterval(async () => {
    if (!manualOrder.value) {
      stopManualPolling()
      return
    }
    try {
      manualOrder.value = await getManualDNSOrder(manualOrder.value.id)
    } catch {
      return // 忽略单次刷新失败
    }
    if (manualOrder.value.status === 'done') {
      stopManualPolling()
      message.success('证书签发成功，已入库')
      await loadCerts()
    } else if (manualOrder.value.status === 'error') {
      stopManualPolling()
      message.error(manualOrder.value.error || 'CA 验证失败，请检查 DNS 解析后重试')
    }
  }, 5000)
}

async function doRenew(cert: Certificate) {
  try {
    const res = await renewCert(cert.id)
    message.success(res.message || '申请请求已受理')
    cert.renewing = true
    openCertLog(cert)
  } catch (e: any) {
    message.error(e.message || '申请失败')
  }
}

async function doDelete(cert: Certificate) {
  try {
    await deleteCert(cert.id)
    message.success('证书已删除')
    await loadCerts()
  } catch (e: any) {
    const msg = e.message || ''
    if (msg.includes('force=true') || msg.includes('已被以下应用绑定') || msg.includes('已被应用绑定') || msg.includes('仍被应用')) {
      dialog.warning({
        title: '证书正在使用中',
        content: `${msg}。是否强制删除？（强制删除将解除相关应用的显式证书绑定）`,
        positiveText: '强制删除',
        negativeText: '取消',
        onPositiveClick: async () => {
          try {
            await deleteCert(cert.id, true)
            message.success('证书已强制删除并解除相关应用绑定')
            await loadCerts()
          } catch (err: any) {
            message.error(err.message || '强制删除失败')
          }
        },
      })
    } else {
      message.error(msg || '删除失败')
    }
  }
}

// ---- 批量删除 / 批量续期（NetworkList.vue 范式：前端并发编排、复用单机接口） ----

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

const selectedCerts = computed(() => certs.value.filter((c) => selectedCertIds.value.has(c.id)))
// 手动上传的证书没有 ACME 账户、签发中的证书不可重复申请，单机「申请」按钮
// 同款准入（见 certColumns 操作列），批量续期沿用同一条判据。
const batchRenewable = computed(() =>
  selectedCerts.value.filter((c) => c.source !== 'manual_upload' && c.status !== 'pending' && !c.renewing),
)

const isIPDomain = (d: string) => /^(\d{1,3}\.){3}\d{1,3}$/.test(d.trim()) || d.includes(':')
const batchMergeable = computed(() =>
  selectedCerts.value.filter(
    (c) =>
      c.status !== 'pending' &&
      c.status !== 'failed' &&
      !c.renewing &&
      c.domains.length > 0 &&
      !c.domains.some(isIPDomain),
  ),
)
const canOpenMergeModal = computed(
  () => !batchRunning.value && selectedCerts.value.length >= 2 && batchMergeable.value.length === selectedCerts.value.length,
)

// ---- 合并签发多张已有证书 ----
const showMergeModal = ref(false)
const mergingCerts = ref(false)
const mergeAccountId = ref<string | null>(null)
const mergeChallenge = ref<ChallengeMode>('')
const mergeRemark = ref('')

const mergedDomains = computed(() => {
  const seen = new Set<string>()
  const out: string[] = []
  for (const c of batchMergeable.value) {
    for (const raw of c.domains) {
      const d = raw.trim().toLowerCase()
      if (!d || seen.has(d)) continue
      seen.add(d)
      out.push(d)
    }
  }
  return out
})

const mergeHasWildcard = computed(() => mergedDomains.value.some((d) => d.startsWith('*.')))
const mergeExceedsLimit = computed(() => mergedDomains.value.length > 100)

watch(mergeHasWildcard, (wc) => {
  if (wc && mergeChallenge.value === 'http-01') {
    mergeChallenge.value = ''
  }
})

function openMergeModal() {
  if (!canOpenMergeModal.value) return
  const accountSet = new Set(batchMergeable.value.map((c) => c.account_id).filter(Boolean))
  if (accountSet.size === 1) {
    mergeAccountId.value = [...accountSet][0]!
  } else {
    const def = accounts.value.find((a) => a.is_default) || accounts.value[0]
    mergeAccountId.value = def?.id ?? null
  }
  mergeChallenge.value = ''
  mergeRemark.value = ''
  showMergeModal.value = true
}

async function submitMerge() {
  if (batchMergeable.value.length < 2) {
    message.warning('请至少选择 2 张可合并的已签发域名证书')
    return
  }
  if (mergedDomains.value.length < 2) {
    message.warning('所选证书去重后不足 2 个不同域名，无需合并')
    return
  }
  if (mergeExceedsLimit.value) {
    message.warning('合并后域名数超过单张证书 100 个上限，请减少勾选')
    return
  }
  mergingCerts.value = true
  try {
    const res = await mergeCerts({
      source_cert_ids: batchMergeable.value.map((c) => c.id),
      account_id: mergeAccountId.value ?? undefined,
      challenge: mergeChallenge.value || undefined,
      remark: mergeRemark.value.trim() || undefined,
    })
    showMergeModal.value = false
    selectedCertIds.value = new Set()
    message.success(res.message || '合并签发任务已受理')
    if (res.warnings?.length) {
      message.warning(res.warnings.join('；'), { duration: 8000 })
    }
    if (res.task_id) {
      openTaskLog(res.task_id, res.domains || mergedDomains.value)
    }
    await loadCerts()

    const targetCertId = res.cert_id
    let tries = 0
    clearIssuePoll()
    issuePollTimer = setInterval(async () => {
      tries++
      try {
        await loadCerts()
      } catch {
        /* 忽略单次刷新失败 */
      }
      if (targetCertId) {
        const found = certs.value.find((c) => c.id === targetCertId)
        if (found && found.status !== 'pending') {
          clearIssuePoll()
          if (found.status === 'issued') {
            message.success('合并签发完成，关联应用已切换至新证书（旧证书已保留）')
          } else if (found.status === 'failed') {
            message.error(found.last_error || '合并签发失败')
          }
          return
        }
      }
      if (tries >= 120) {
        clearIssuePoll()
      }
    }, 5000)
  } catch (e: any) {
    message.error(e.message || '合并签发失败')
  } finally {
    mergingCerts.value = false
  }
}

// 当前页证书（前端分页切片）：勾选同步以当前页为基准合并，跨页已选保持不变。
const pagedCerts = computed(() => {
  const start = (certPagination.page - 1) * certPagination.pageSize
  return certs.value.slice(start, start + certPagination.pageSize)
})

function onCertChecked(keys: (string | number)[]) {
  const pageIds = new Set(pagedCerts.value.map((c) => c.id))
  const next = new Set([...selectedCertIds.value].filter((id) => !pageIds.has(id)))
  keys.forEach((k) => {
    if (pageIds.has(String(k))) next.add(String(k))
  })
  selectedCertIds.value = next
}

// 筛选/刷新后清理已不存在的勾选与进度（翻页/筛选变化时清理无效勾选）。
watch(certs, (list) => {
  const alive = new Set(list.map((c) => c.id))
  selectedCertIds.value = new Set([...selectedCertIds.value].filter((id) => alive.has(id)))
  Object.keys(opStatus.value).forEach((id) => {
    if (!alive.has(id)) delete opStatus.value[id]
  })
})

// 批量删除中因「已被应用绑定」失败的证书：单机删除同款强制删除路径
// （doDelete 的 dialog 兜底），只对失败项二次确认后强制删除；
// 面板证书绑定不受 force 参数影响，不得纳入可强删列表。
function isBindConflict(msg: string) {
  if (msg.includes('面板证书绑定') || msg.includes('force 参数不适用于面板绑定证书')) return false
  return msg.includes('已被') || msg.includes('绑定') || msg.includes('force=true') || msg.includes('仍被应用')
}
const batchBindFailed = computed(() =>
  batchKind.value === 'delete'
    ? Object.entries(opStatus.value)
        .filter(([, st]) => st.phase === 'failed' && isBindConflict(st.message || ''))
        .map(([id]) => id)
    : [],
)

function isOpBusy(id: string) {
  const st = opStatus.value[id]
  return !!st && (st.phase === 'queued' || st.phase === 'running')
}

function batchRowClassName(row: Certificate) {
  return isOpBusy(row.id) ? 'batch-row-busy' : ''
}

async function runBatch(kind: 'delete' | 'renew', targets: Certificate[], force = false) {
  const eligible = kind === 'delete'
    ? targets
    : targets.filter((c) => c.source !== 'manual_upload' && c.status !== 'pending' && !c.renewing)
  const skipped = targets.length - eligible.length
  if (eligible.length === 0) {
    message.warning(kind === 'delete'
      ? '所选证书中没有可删除的'
      : '所选证书中没有可续期的（手动上传的证书与签发中的证书不可续期）')
    return
  }
  batchRunning.value = true
  batchKind.value = kind
  batchSummary.value = null
  opStatus.value = {}
  eligible.forEach((c) => {
    opStatus.value[c.id] = { phase: 'queued' }
  })
  let done = 0
  let failed = 0
  const queue = [...eligible]
  async function worker() {
    while (queue.length > 0) {
      const cert = queue.shift()!
      opStatus.value[cert.id] = { phase: 'running' }
      try {
        if (kind === 'delete') {
          // 删除守卫：被应用反代引用的证书服务端回 409，逐条记失败原因、
          // 不得让一条失败静默吞掉整批（见 runBatch 末尾的汇总与重试）。
          await deleteCert(cert.id, force)
        } else {
          await renewCert(cert.id)
          const local = certs.value.find((c) => c.id === cert.id)
          if (local) local.renewing = true
        }
        opStatus.value[cert.id] = { phase: 'done' }
        done += 1
      } catch (e: any) {
        opStatus.value[cert.id] = { phase: 'failed', message: e.message || '执行出错' }
        failed += 1
      }
    }
  }
  await Promise.all(
    Array.from({ length: Math.min(BATCH_CONCURRENCY, eligible.length) }, () => worker()),
  )
  // 批量执行完再刷新列表（batchRunning 仍为 true，loadCerts 的清进度守卫
  // 不触发）：成功删除的行随之消失，失败行保留进度供重试。
  await loadCerts()
  batchRunning.value = false
  batchSummary.value = { done, failed, skipped }
  const verb = kind === 'delete' ? '删除' : '续期'
  const skipText = skipped > 0 ? `，跳过 ${skipped} 个` : ''
  if (failed === 0) {
    message.success(`批量${verb}完成：成功 ${done} 个${skipText}`)
  } else {
    message.warning(`批量${verb}完成：成功 ${done} 个，失败 ${failed} 个${skipText}，可点「重试失败」只重跑失败的证书`)
  }
}

function retryBatchFailed() {
  if (!batchKind.value || !batchSummary.value || batchSummary.value.failed === 0) return
  const failedIds = Object.entries(opStatus.value)
    .filter(([, st]) => st.phase === 'failed')
    .map(([id]) => id)
  runBatch(batchKind.value, certs.value.filter((c) => failedIds.includes(c.id)))
}

function openBatchDelete(force: boolean) {
  batchDeleteForce.value = force
  showBatchDeleteModal.value = true
}

function confirmBatchDelete() {
  showBatchDeleteModal.value = false
  const targets = batchDeleteForce.value
    ? certs.value.filter((c) => batchBindFailed.value.includes(c.id))
    : selectedCerts.value
  runBatch('delete', targets, batchDeleteForce.value)
}

function clearBatchSelection() {
  selectedCertIds.value = new Set()
  opStatus.value = {}
  batchSummary.value = null
  batchKind.value = null
}

function startPolling() {
  if (pollTimer) return
  pollTimer = setInterval(() => loadCerts(), 30000)
}

function stopPolling() {
  if (pollTimer) {
    clearInterval(pollTimer)
    pollTimer = null
  }
}

onMounted(() => {
  loadConfig()
  loadPresets()
  loadAccounts()
  loadCerts()
  startPolling()
})

onActivated(() => {
  loadConfig()
  loadAccounts()
  loadCerts()
  startPolling()
})

onDeactivated(() => {
  stopPolling()
  stopManualPolling()
  clearIssuePoll()
  clearReissuePoll()
})

onUnmounted(() => {
  stopPolling()
  stopManualPolling()
  clearIssuePoll()
  clearReissuePoll()
})
</script>

<template>
  <div class="cert-manager">
    <!-- 标题与全局操作同一行：此前按钮单独占一行、左侧整片空白，标题下方显得很空 -->
    <div class="page-header">
      <h2 class="page-title">证书中心</h2>
      <div class="cert-toolbar">
        <NSpace align="center" :size="10">
          <NButton secondary @click="showConfig = true">
            <template #icon>
              <NIcon><LockClosedOutline /></NIcon>
            </template>
            dns-mng 集成{{ configReady ? ' (已配置)' : ' (未配置)' }}
          </NButton>
          <NButton v-if="isAdmin" secondary @click="showTimeSettings = true">
            <template #icon>
              <NIcon><TimeOutline /></NIcon>
            </template>
            证书时间设置
          </NButton>
          <NButton :loading="loadingCerts || loadingAccounts" @click="() => { loadAccounts(); loadCerts(true) }">
            <template #icon>
              <NIcon><RefreshOutline /></NIcon>
            </template>
            刷新
          </NButton>
          <NButton v-if="activeMainTab === 'certs'" @click="openImport">
            <template #icon>
              <NIcon><CloudUploadOutline /></NIcon>
            </template>
            上传证书
          </NButton>
          <NButton v-if="activeMainTab === 'accounts'" type="primary" @click="openCreateAccount">
            <template #icon>
              <NIcon><AddCircleOutline /></NIcon>
            </template>
            添加 ACME 机构
          </NButton>
          <NButton v-else type="primary" @click="openIssue">
            <template #icon>
              <NIcon><ShieldCheckmarkOutline /></NIcon>
            </template>
            申请 SSL 证书
          </NButton>
        </NSpace>
      </div>
    </div>

    <NAlert v-if="!configReady" type="warning" :show-icon="true" style="flex-shrink: 0">
      未配置 dns-mng 时，普通域名仍可通过 HTTP-01（签发时临时监听 80 端口）签发，无需 DNS 解析托管；通配符域名或 80 端口不可用时才需要配置 dns-mng（DNS-01 自动添加与清理 TXT 解析，支持 11 家主流云厂商）。
    </NAlert>

    <!-- Tabs Container：Tab 与表格分层，完全对齐 AlertList 规范 -->
    <div class="tabs-container">
      <NTabs v-model:value="activeMainTab" type="line">
        <NTabPane name="certs" tab="已签发证书">
          <div class="tab-pane-content">
            <!-- 批量操作栏：仅 admin 可见，有勾选时出现，执行期间按钮禁用、行内逐行显示进度 -->
            <div v-if="isAdmin && selectedCertIds.size > 0" class="batch-bar">
              <span class="batch-info">
                已选 {{ selectedCertIds.size }} 个证书
                <span class="text-muted">（可续期 {{ batchRenewable.length }} 个）</span>
              </span>
              <NButton
                size="small"
                type="primary"
                secondary
                :loading="batchRunning && batchKind === 'renew'"
                :disabled="batchRunning || batchRenewable.length === 0"
                @click="runBatch('renew', selectedCerts)"
              >
                批量续期
              </NButton>
              <NTooltip :disabled="canOpenMergeModal">
                <template #trigger>
                  <NButton
                    size="small"
                    type="primary"
                    secondary
                    :disabled="!canOpenMergeModal"
                    @click="openMergeModal"
                  >
                    合并签发
                  </NButton>
                </template>
                {{
                  selectedCerts.length < 2
                    ? '至少选择 2 张已签发域名证书方可合并签发'
                    : '所选证书中包含签发中、失败或 IP 证书，无法合并签发'
                }}
              </NTooltip>
              <NButton
                size="small"
                type="error"
                secondary
                :loading="batchRunning && batchKind === 'delete'"
                :disabled="batchRunning"
                @click="openBatchDelete(false)"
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
              <NButton
                v-if="batchBindFailed.length > 0"
                size="small"
                type="error"
                secondary
                :disabled="batchRunning"
                @click="openBatchDelete(true)"
              >
                强制删除失败项（{{ batchBindFailed.length }}）
              </NButton>
              <span v-if="batchSummary" class="batch-summary">
                成功 {{ batchSummary.done }} · 失败 {{ batchSummary.failed }}<span v-if="batchSummary.skipped > 0"> · 跳过 {{ batchSummary.skipped }}</span>
              </span>
              <NButton size="small" quaternary :disabled="batchRunning" @click="clearBatchSelection">
                取消选择
              </NButton>
            </div>
            <NCard :bordered="false" class="table-flex-fill">
              <NDataTable
                flex-height
                :columns="certColumns"
                :data="certs"
                :row-key="(r: Certificate) => r.id"
                :checked-row-keys="[...selectedCertIds]"
                :row-class-name="batchRowClassName"
                :pagination="certPagination"
                :bordered="false"
                :scroll-x="isAdmin ? 1720 : 1680"
                size="small"
                @update:checked-row-keys="onCertChecked"
              />
            </NCard>
          </div>
        </NTabPane>

        <NTabPane name="accounts" tab="ACME 机构账户">
          <div class="tab-pane-content">
            <NAlert type="info" :show-icon="true" class="tip-hint" style="margin-bottom: 10px; flex-shrink: 0">
              系统支持多 CA 机构并存。配置 Google Trust Services、ZeroSSL、SSL.com 等机构时需填入官方颁发的 EAB (External Account Binding) 凭据；GTS 的 EAB Key 仅 7 天有效，仅首次注册校验，已注册账户的续期与再次签发无需 EAB。
            </NAlert>
            <NCard :bordered="false" class="table-flex-fill">
              <NDataTable
                flex-height
                :columns="accountColumns"
                :data="accounts"
                :row-key="(r: ACMEAccount) => r.id"
                :pagination="accountPagination"
                :bordered="false"
                size="small"
              />
            </NCard>
          </div>
        </NTabPane>
      </NTabs>
    </div>

    <!-- dns-mng 集成配置弹窗 -->
    <NModal
      v-model:show="showConfig"
      preset="card"
      title="dns-mng 集成配置 (DNS-01 验证后端)"
      style="width: 560px; max-width: 94vw"
    >
      <!-- 用户名 + 密码组合同样会被浏览器判定为登录表单而自动填充；按 DESIGN.md
           §9.8「浏览器自动填充抑制」逐字段关闭，密码型字段用 new-password。 -->
      <NForm label-placement="top" autocomplete="off">
        <NFormItem label="启用证书中心">
          <NSwitch v-model:value="config.enabled" />
        </NFormItem>
        <NFormItem label="dns-mng 服务地址" required>
          <NInput
            v-model:value="config.base_url"
            placeholder="http://127.0.0.1:8080"
            :input-props="{ autocomplete: 'off', name: 'dnsmng-base-url' }"
            :disabled="!config.enabled"
          />
        </NFormItem>
        <NFormItem label="Basic Auth 用户名" required>
          <NInput
            v-model:value="config.username"
            placeholder="admin"
            :input-props="{ autocomplete: 'off', name: 'dnsmng-account' }"
            :disabled="!config.enabled"
          />
        </NFormItem>
        <NFormItem label="Basic Auth 密码" required>
          <NInput
            v-model:value="config.password"
            type="password"
            show-password-on="click"
            :input-props="{ autocomplete: 'new-password', name: 'dnsmng-secret' }"
            :disabled="!config.enabled"
          />
        </NFormItem>
      </NForm>
      <template #footer>
        <NSpace justify="end">
          <NButton @click="showConfig = false">取消</NButton>
          <NButton type="primary" :loading="savingConfig" @click="saveConfig">保存</NButton>
        </NSpace>
      </template>
    </NModal>

    <!-- 证书时间设置：自动续期 / 到期提醒的提前天数（系统级配置，管理员） -->
    <CertTimeSettingsModal v-if="isAdmin" v-model:show="showTimeSettings" />

    <!-- 添加/编辑 ACME 机构账户弹窗 -->
    <NModal
      v-model:show="showAccountModal"
      preset="card"
      :title="editingAccountID ? '编辑 ACME 机构账户' : '添加 ACME 机构账户'"
      style="width: 640px; max-width: 94vw"
    >
      <div v-if="!editingAccountID" style="margin-bottom: 14px">
        <div style="font-size: 12px; color: #999; margin-bottom: 6px">快速载入已知机构预设：</div>
        <NSpace :size="6" wrap>
          <NButton
            v-for="p in presets"
            :key="p.id"
            size="tiny"
            secondary
            @click="applyPreset(p)"
          >
            {{ p.name }}
          </NButton>
        </NSpace>
      </div>

      <!-- 本弹窗同时含「邮箱 + 密码型输入」（EAB HMAC Key），浏览器会把它误判成
           登录/注册表单而自动填充账号密码；逐个字段关闭自动填充，密码型字段用
           new-password 让 Chrome 放弃回填已保存的凭据。 -->
      <NForm label-placement="top" autocomplete="off">
        <NFormItem label="账户/机构别名" required>
          <NInput
            v-model:value="accountForm.name"
            :input-props="{ autocomplete: 'off', name: 'acme-account-name' }"
            placeholder="如 Google Trust Services"
          />
        </NFormItem>

        <NFormItem label="ACME Directory URL" required>
          <NInput
            v-model:value="accountForm.directory_url"
            :input-props="{ autocomplete: 'off', name: 'acme-directory-url' }"
            placeholder="https://..."
          />
        </NFormItem>

        <NFormItem label="联系邮箱" :required="contactRequired">
          <NInput
            v-model:value="accountForm.email"
            :input-props="{ autocomplete: 'off', name: 'acme-contact' }"
            :placeholder="contactRequired ? '必填；该机构要求账户至少有一个联系邮箱' : '可选；留空则不向 CA 提交联系邮箱'"
          />
          <template v-if="contactRequired" #feedback>
            <span class="tip-hint">
              Google Trust Services 会拒绝没有 contact 的账户注册（400 malformed：Accounts must have at least one contact），请填写可公开解析的真实邮箱。
            </span>
          </template>
        </NFormItem>

        <NFormItem label="EAB Key ID (KID)（ZeroSSL/Google/SSL.com 需填写）">
          <NInput
            v-model:value="accountForm.eab_key_id"
            :input-props="{ autocomplete: 'off', name: 'acme-eab-kid' }"
            placeholder="由 CA 机构控制台生成的 Key ID"
          />
          <template #feedback>
            <span class="tip-hint">可直接粘贴控制台整行，keyId: 前缀与空白会自动清理。</span>
          </template>
        </NFormItem>

        <NFormItem>
          <template #label>
            <span class="eab-label">
              EAB HMAC Key（仅保存在本地服务器，查看需管理员权限并留痕）
              <NTag v-if="editingAccountID && hasEABHMAC" size="tiny" type="success" :bordered="false">已配置</NTag>
            </span>
          </template>
          <NInput
            v-model:value="accountForm.eab_hmac_key"
            :type="hmacRevealed ? 'text' : 'password'"
            :input-props="{ autocomplete: 'new-password', name: 'acme-eab-hmac' }"
            :placeholder="editingAccountID && hasEABHMAC ? '已配置，留空则保持不变' : '由 CA 机构控制台生成的 HMAC Key'"
          >
            <template #suffix>
              <NTooltip trigger="hover" :disabled="canPreviewHMAC">
                <template #trigger>
                  <span class="eab-eye">
                    <NButton
                      quaternary
                      circle
                      size="tiny"
                      tabindex="-1"
                      :disabled="!canPreviewHMAC"
                      :loading="revealingHMAC"
                      :title="hmacRevealed ? '隐藏 EAB HMAC Key' : '预览 EAB HMAC Key'"
                      @click="toggleHMACPreview"
                    >
                      <template #icon>
                        <NIcon :component="hmacRevealed ? EyeOffOutline : EyeOutline" />
                      </template>
                    </NButton>
                  </span>
                </template>
                <span>仅管理员可预览已保存的 EAB HMAC Key</span>
              </NTooltip>
            </template>
          </NInput>
          <template #feedback>
            <span v-if="isGTS" class="tip-hint">
              GTS 的 EAB Key 创建后仅 7 天有效，过期会报 Unknown EAB key；续期不需要 EAB，重新签发失败时请先生成新 Key。支持粘贴整段（b64MacKey: 前缀与换行会自动清理）。
            </span>
            <span v-else class="tip-hint">可直接粘贴控制台整行，b64MacKey: 前缀与换行会自动清理。</span>
          </template>
        </NFormItem>

        <NFormItem label="设为默认签发机构">
          <NSwitch v-model:value="accountForm.is_default" />
        </NFormItem>
      </NForm>
      <template #footer>
        <NSpace justify="end">
          <NButton @click="showAccountModal = false">取消</NButton>
          <NButton type="primary" :loading="savingAccount" @click="submitAccount">保存账户</NButton>
        </NSpace>
      </template>
    </NModal>

    <!-- 申请证书弹窗（支持选择 CA 机构） -->
    <NModal
      v-model:show="showIssue"
      preset="card"
      title="申请 SSL 证书"
      style="width: 520px; max-width: 94vw"
    >
      <NForm label-placement="top">
        <NFormItem label="CA 机构账户">
          <NSelect
            v-model:value="selectedIssueAccountID"
            :options="accountSelectOptions"
            placeholder="选择 ACME 机构账户"
          />
        </NFormItem>

        <NFormItem label="域名列表" required>
          <NInput
            v-model:value="issueDomains"
            type="textarea"
            :rows="3"
            placeholder="*.example.com&#10;example.com（每行一个）"
          />
        </NFormItem>

        <NFormItem label="验证方式">
          <NRadioGroup v-model:value="issueChallenge">
            <NSpace>
              <NRadio value="">自动（推荐）</NRadio>
              <NRadio value="http-01" :disabled="wildcardDetected">HTTP-01</NRadio>
              <NRadio value="dns-01">DNS-01（自动）</NRadio>
              <NRadio value="dns-01-manual">DNS-01（手动解析）</NRadio>
            </NSpace>
          </NRadioGroup>
          <template #feedback>
            <span v-if="wildcardDetected" class="field-hint text-amber tip-hint">
              包含泛域名，仅支持 DNS 验证
            </span>
            <span v-else-if="issueChallenge === 'http-01'" class="field-hint tip-hint">
              需服务器 80 端口可被 CA 访问（不支持泛域名）
            </span>
            <span v-else-if="issueChallenge === 'dns-01'" class="field-hint tip-hint">
              依赖证书中心 dns-mng 自动添加/清理 TXT 解析
            </span>
            <span v-else-if="issueChallenge === 'dns-01-manual'" class="field-hint tip-hint">
              提交后需手动前往 DNS 服务商添加 TXT 解析记录
            </span>
            <span v-else class="field-hint tip-hint">
              普通域名优先 HTTP-01，不可用时自动回退 DNS 验证
            </span>
          </template>
        </NFormItem>
      </NForm>

      <template #footer>
        <NSpace justify="end">
          <NButton @click="showIssue = false">取消</NButton>
          <NButton type="primary" :loading="issuing" @click="doIssue">
            <template #icon>
              <NIcon><ShieldCheckmarkOutline /></NIcon>
            </template>
            申请签发
          </NButton>
        </NSpace>
      </template>
    </NModal>

    <!-- 手动 DNS-01 解析指引弹窗 -->
    <NModal
      v-model:show="showManual"
      preset="card"
      title="手动添加 DNS 解析（DNS-01）"
      style="width: 640px; max-width: 94vw"
    >
      <NAlert type="info" :show-icon="true" class="tip-hint" style="margin-bottom: 12px">
        请到您的 DNS 服务商为以下每个域名添加一条 TXT 解析记录；添加后等待解析生效
        （一般几分钟，视 DNS 厂商而定），再点击「我已完成解析，开始验证」。
        CA 验证通过后证书自动签发并入库。任务保留 2 小时，超时需重新发起。
      </NAlert>

      <div v-if="manualOrder" style="display: flex; flex-direction: column; gap: 12px">
        <NCard
          v-for="rec in manualOrder.records"
          :key="`${rec.host}:${rec.value}`"
          size="small"
          :title="rec.domain"
          embedded
        >
          <div class="dns-rec-row">
            <span class="dns-rec-label">记录类型</span>
            <NTag size="small" type="info" bordered>TXT</NTag>
          </div>
          <div class="dns-rec-row">
            <span class="dns-rec-label">主机记录</span>
            <code class="dns-rec-value">{{ rec.host }}</code>
            <NButton size="small" @click="copyText(rec.host, '主机记录')">复制</NButton>
          </div>
          <div class="dns-rec-row">
            <span class="dns-rec-label">记录值</span>
            <code class="dns-rec-value">{{ rec.value }}</code>
            <NButton size="small" @click="copyText(rec.value, '记录值')">复制</NButton>
          </div>
        </NCard>

        <NAlert v-if="manualOrder.status === 'verifying'" type="warning" :show-icon="true">
          CA 正在验证 DNS 解析，请稍候，页面会自动刷新状态……
        </NAlert>
        <NAlert v-if="manualOrder.status === 'done'" type="success" :show-icon="true">
          证书签发成功，已入库，可在证书列表中查看。
        </NAlert>
        <NAlert v-if="manualOrder.status === 'error'" type="error" :show-icon="true">
          {{ manualOrder.error || 'CA 验证失败' }}。
          <template v-if="manualOrder.terminal">该订单已终态失败，不可重试，请关闭后重新发起签发。</template>
          <template v-else>请检查 TXT 记录是否已正确添加并生效，然后重新验证。</template>
        </NAlert>

        <div
          v-if="manualOrder && (manualOrder.status === 'verifying' || manualOrder.status === 'error' || manualOrder.status === 'done')"
          style="display: flex; justify-content: flex-end; margin-top: 4px"
        >
          <NButton size="small" secondary @click="openManualOrderLog">
            <template #icon><NIcon><DocumentTextOutline /></NIcon></template>
            查看验证日志
          </NButton>
        </div>
      </div>

      <template #footer>
        <NSpace justify="end">
          <NButton @click="closeManualModal">关闭</NButton>
          <NPopconfirm
            v-if="manualOrder && (manualOrder.status === 'awaiting_dns' || manualOrder.status === 'error')"
            @positive-click="cancelManual"
          >
            <template #trigger>
              <NButton :disabled="cancelling">取消任务</NButton>
            </template>
            确定取消该手动签发任务？CA 侧订单将自然过期，已添加的 TXT 记录需自行到 DNS 服务商删除。
          </NPopconfirm>
          <NButton
            v-if="manualOrder && (manualOrder.status === 'awaiting_dns' || (manualOrder.status === 'error' && !manualOrder.terminal))"
            type="primary"
            :loading="confirming"
            @click="confirmDNS"
          >
            <template #icon>
              <NIcon><ShieldCheckmarkOutline /></NIcon>
            </template>
            我已完成解析，开始验证
          </NButton>
        </NSpace>
      </template>
    </NModal>

    <!-- 上传已有证书弹窗 -->
    <NModal
      v-model:show="showImport"
      preset="card"
      title="上传已有证书"
      style="width: 560px; max-width: 94vw"
    >
      <NAlert type="info" :show-icon="true" class="tip-hint" style="margin-bottom: 12px">
        上传其他渠道申请的证书（PEM 格式），导入后进入已签发证书列表，可用于应用代理绑定或面板 HTTPS。私钥仅保存在服务器本地，不向外回显。
      </NAlert>

      <NForm label-placement="top">
        <NFormItem label="证书内容（PEM，可含证书链）" required>
          <NInput
            v-model:value="importCertPEM"
            type="textarea"
            :rows="5"
            placeholder="-----BEGIN CERTIFICATE-----"
            spellcheck="false"
          />
        </NFormItem>

        <NFormItem label="私钥内容（PEM）" required>
          <NInput
            v-model:value="importKeyPEM"
            type="textarea"
            :rows="5"
            placeholder="-----BEGIN PRIVATE KEY-----"
            spellcheck="false"
          />
        </NFormItem>
      </NForm>

      <template #footer>
        <NSpace justify="end">
          <NButton @click="showImport = false">取消</NButton>
          <NButton type="primary" :loading="importing" @click="doImport">
            导入证书
          </NButton>
        </NSpace>
      </template>
    </NModal>

    <!-- 证书详情弹窗：服务端现场解析 leaf 与链 + 用途反查，链 PEM 仅为公钥材料 -->
    <NModal
      v-model:show="showDetail"
      preset="card"
      class="cert-detail-modal"
      :content-style="{ maxHeight: 'calc(100vh - 120px)', overflow: 'auto' }"
      style="width: 680px; max-width: 94vw"
    >
      <template #header>
        <div class="cert-detail-header">
          <span class="cert-detail-domain">{{ detail?.domains?.[0] || '证书详情' }}</span>
          <NTag v-if="detail" size="small" :type="certStatus(detail).type" :bordered="false">
            {{ certStatus(detail).text }}
          </NTag>
        </div>
      </template>
      <NSpin :show="detailLoading">
        <div class="cert-detail-body">
          <NAlert v-if="detailError" type="error" :show-icon="true">{{ detailError }}</NAlert>
        <template v-if="detail">
          <NAlert v-if="detail.parse_error" type="warning" :show-icon="true" style="margin-bottom: 12px">
            证书链解析失败：{{ detail.parse_error }}（指纹与算法区暂不可展示）
          </NAlert>
          <NDescriptions v-else title="指纹与算法" :column="2" bordered size="small" label-placement="left">
            <NDescriptionsItem label="主题 (Subject)">{{ detail.subject_cn || '-' }}</NDescriptionsItem>
            <NDescriptionsItem label="证书链">{{ detail.chain_length }} 张</NDescriptionsItem>
            <NDescriptionsItem label="序列号" :span="2">
              <div class="mono-row">
                <span class="mono-val">{{ detail.serial_number || '-' }}</span>
                <NButton
                  v-if="detail.serial_number"
                  size="tiny"
                  quaternary
                  title="复制序列号"
                  @click="copyText(detail.serial_number, '序列号')"
                >
                  <template #icon><NIcon><CopyOutline /></NIcon></template>
                </NButton>
              </div>
            </NDescriptionsItem>
            <NDescriptionsItem label="SHA-256 指纹" :span="2">
              <div class="mono-row">
                <span class="mono-val">{{ detail.sha256_fingerprint || '-' }}</span>
                <NButton
                  v-if="detail.sha256_fingerprint"
                  size="tiny"
                  quaternary
                  title="复制 SHA-256 指纹"
                  @click="copyText(detail.sha256_fingerprint, 'SHA-256 指纹')"
                >
                  <template #icon><NIcon><CopyOutline /></NIcon></template>
                </NButton>
              </div>
            </NDescriptionsItem>
            <NDescriptionsItem label="密钥算法">{{ detail.public_key_algorithm || '-' }}</NDescriptionsItem>
            <NDescriptionsItem label="签名算法">{{ detail.signature_algorithm || '-' }}</NDescriptionsItem>
          </NDescriptions>

          <NDescriptions title="有效期与续期" :column="2" bordered size="small" label-placement="left">
            <NDescriptionsItem label="生效时间">
              {{ formatDate(detail.not_before) }}
              <NTag v-if="detail.not_yet_valid" size="small" type="warning" :bordered="false" style="margin-left: 6px">尚未生效</NTag>
            </NDescriptionsItem>
            <NDescriptionsItem label="到期时间">{{ formatDate(detail.not_after) }}</NDescriptionsItem>
            <NDescriptionsItem label="剩余天数">
              <NTag size="small" :type="daysLeft(detail) > 30 ? 'success' : daysLeft(detail) > 7 ? 'warning' : 'error'" :bordered="false">
                {{ daysLeft(detail) > 0 ? `${daysLeft(detail)} 天后到期` : '已过期' }}
              </NTag>
            </NDescriptionsItem>
            <NDescriptionsItem label="自动续期">
              <template v-if="detail.auto_renew">
                到期前自动续期（提前 {{ detail.auto_renew_days }} 天内触发，短期证书按有效期 1/3 收紧）
              </template>
              <template v-else>不自动续期，到期前经告警中心提醒一次，请手动重新签发或上传</template>
            </NDescriptionsItem>
            <NDescriptionsItem v-if="validityPct !== null" label="有效期进度" :span="2">
              <div class="validity-track">
                <div class="validity-bar">
                  <div class="validity-fill" :style="{ width: `${validityPct}%`, background: validityColor }"></div>
                </div>
                <span class="validity-hint">证书生命周期已消耗 {{ validityPct }}%</span>
              </div>
            </NDescriptionsItem>
          </NDescriptions>

          <NDescriptions title="使用情况" :column="2" bordered size="small" label-placement="left">
            <NDescriptionsItem label="面板 HTTPS">
              <NTag v-if="detail.panel_bound" size="small" type="success" :bordered="false">绑定为面板证书</NTag>
              <NTag v-else-if="detail.panel_fallback" size="small" type="info" :bordered="false">面板兜底匹配（未显式绑定）</NTag>
              <NTag v-else size="small" :bordered="false">未使用</NTag>
            </NDescriptionsItem>
            <NDescriptionsItem label="使用中的应用">
              <NSpace v-if="detail.used_by_apps?.length" :size="4">
                <NButton
                  v-for="app in detail.used_by_apps"
                  :key="app.id"
                  size="tiny"
                  secondary
                  @click="showDetail = false; router.push(`/apps/${app.id}`)"
                >
                  {{ app.name }}（{{ app.domain }}）
                </NButton>
              </NSpace>
              <span v-else class="detail-muted">暂无应用使用</span>
            </NDescriptionsItem>
          </NDescriptions>

          <template v-if="detail.chain_pem || keyPEM">
            <div class="detail-section-title">证书材料</div>
            <NCollapse :default-expanded-names="['chain', 'key']">
              <NCollapseItem v-if="detail.chain_pem" title="证书链（公钥 PEM）" name="chain">
                <pre class="cert-chain-pre">{{ detail.chain_pem }}</pre>
                <NButton size="tiny" secondary @click="copyChain">复制证书链</NButton>
              </NCollapseItem>
              <NCollapseItem title="私钥（KEY PEM，敏感）" name="key">
                <pre v-if="keyPEM" class="cert-chain-pre">{{ keyPEM }}</pre>
                <NButton v-if="keyPEM" size="tiny" secondary @click="copyKey">复制私钥</NButton>
                <span v-else-if="keyError" class="key-load-error">{{ keyError }}</span>
                <NSpin v-else size="small" />
                <p v-if="keyPEM" class="key-warning">私钥即站点控制权：仅复制到安全位置，切勿提交到代码仓库或发送给他人。</p>
              </NCollapseItem>
            </NCollapse>
          </template>
          </template>
        </div>
	      </NSpin>
	    </NModal>

	    <!-- 编辑证书弹窗：备注 + 签发配置（账户/域名/验证方式） -->
	    <NModal
	      v-model:show="showRemarkModal"
	      preset="card"
	      title="编辑证书"
	      style="width: 560px; max-width: 94vw"
	    >
	      <NForm label-placement="top">
	        <NFormItem :label="`备注 · ${editingRemarkCert?.domains?.[0] || editingRemarkCert?.id || ''}`">
	          <NInput
	            v-model:value="remarkDraft"
	            type="textarea"
	            :rows="3"
	            maxlength="200"
	            show-count
	            placeholder="记录证书用途、申请人等（最多 200 字）"
	          />
	        </NFormItem>
	        <template v-if="editingRemarkCert?.status === 'pending' || editingRemarkCert?.renewing">
	          <NAlert type="info" :show-icon="true" class="tip-hint" style="margin-bottom: 12px">
	            该证书{{ editingRemarkCert?.status === 'pending' ? '正在签发中' : '正在续期中' }}，完成后可编辑签发配置；现在只能改备注。
	          </NAlert>
	        </template>
	        <template v-else>
	          <NDivider title-placement="left" style="margin: 4px 0 12px">签发配置</NDivider>
	          <NAlert type="info" :show-icon="true" class="tip-hint" style="margin-bottom: 12px">
	            保存后按新配置重新签发，老证书继续服务，成功后原地覆盖到同一条记录；签发失败老证书不动。验证方式会记下来，以后续期也按它走。
	          </NAlert>
	          <NFormItem label="CA 机构账户">
	            <NSelect
	              v-model:value="editAccountID"
	              :options="accountSelectOptions"
	              placeholder="选择 ACME 机构账户（留空用默认账户）"
	            />
	          </NFormItem>
	          <NFormItem label="域名列表" required>
	            <NInput
	              v-model:value="editDomains"
	              type="textarea"
	              :rows="3"
	              placeholder="*.example.com&#10;example.com（每行一个）"
	            />
	          </NFormItem>
	          <NFormItem label="验证方式">
	            <NRadioGroup v-model:value="editChallenge">
	              <NSpace>
	                <NRadio value="">自动（推荐）</NRadio>
	                <NRadio value="http-01" :disabled="editWildcardDetected">HTTP-01</NRadio>
	                <NRadio value="dns-01">DNS-01（自动）</NRadio>
	                <NRadio value="dns-01-manual">DNS-01（手动解析）</NRadio>
	              </NSpace>
	            </NRadioGroup>
	            <template #feedback>
	              <span v-if="editWildcardDetected" class="field-hint text-amber tip-hint">
	                包含泛域名，仅支持 DNS 验证
	              </span>
	              <span v-else-if="editChallenge === 'http-01'" class="field-hint tip-hint">
	                需服务器 80 端口可被 CA 访问（不支持泛域名）
	              </span>
	              <span v-else-if="editChallenge === 'dns-01'" class="field-hint tip-hint">
	                依赖证书中心 dns-mng 自动添加/清理 TXT 解析
	              </span>
	              <span v-else-if="editChallenge === 'dns-01-manual'" class="field-hint tip-hint">
	                提交后需手动前往 DNS 服务商添加 TXT 解析记录
	              </span>
	              <span v-else class="field-hint tip-hint">
	                普通域名优先 HTTP-01，不可用时自动回退 DNS 验证
	              </span>
	            </template>
	          </NFormItem>
	        </template>
	      </NForm>
	      <template #footer>
	        <NSpace justify="end">
	          <NButton @click="showRemarkModal = false">取消</NButton>
	          <NButton type="primary" :loading="remarkSaving" @click="saveRemarkModal">
	            {{ editConfigChanged ? '保存并重新签发' : '保存' }}
	          </NButton>
	        </NSpace>
	      </template>
	    </NModal>

	    <!-- 证书执行日志 / 签发任务日志弹窗 -->
    <CertLogModal
      v-model:show="showLogModal"
      :cert-id="logModalCertId"
      :task-id="logModalTaskId"
      :title="logModalTitle"
      :domains="logModalDomains"
      @completed="onLogModalCompleted"
    />

    <!-- 批量删除二次确认（DESIGN.md §9.17：破坏性确认在弹窗内就地展开） -->
    <NModal
      v-model:show="showBatchDeleteModal"
      preset="card"
      :title="batchDeleteForce ? '强制删除失败的证书' : `批量删除证书（${selectedCerts.length} 个）`"
      style="width: 520px"
    >
      <div class="batch-confirm-body">
        <div class="batch-target-list">
          <div
            v-for="c in (batchDeleteForce ? certs.filter((x) => batchBindFailed.includes(x.id)) : selectedCerts).slice(0, 5)"
            :key="c.id"
            class="batch-target-row"
          >
            {{ c.domains[0] || c.id }}
          </div>
          <div
            v-if="(batchDeleteForce ? batchBindFailed.length : selectedCerts.length) > 5"
            class="batch-target-row muted"
          >
            等 {{ (batchDeleteForce ? batchBindFailed.length : selectedCerts.length) - 5 }} 个…
          </div>
        </div>
        <p v-if="!batchDeleteForce" class="field-hint">
          已被应用反代绑定的证书将删除失败（服务端 409），完成后可对失败项选择强制删除；强制删除将解除相关应用的显式证书绑定。
        </p>
        <p v-else class="field-hint">
          强制删除将解除相关应用的显式证书绑定，被解绑的域名将回落为待重新绑定；面板绑定的证书不受 force 影响，仍会被守卫拦截。
        </p>
      </div>
      <template #footer>
        <NSpace justify="end">
          <NButton @click="showBatchDeleteModal = false">取消</NButton>
          <NButton type="error" :loading="batchRunning" @click="confirmBatchDelete">
            {{ batchDeleteForce ? '确认强制删除' : '确认删除' }}
          </NButton>
        </NSpace>
      </template>
    </NModal>

    <!-- 合并签发多张证书弹窗 -->
    <NModal
      v-model:show="showMergeModal"
      preset="card"
      title="合并签发多 SAN 证书"
      style="width: 560px; max-width: 94vw"
    >
      <NSpace vertical :size="12">
        <NAlert type="info" :show-icon="true" :bordered="false">
          将把以下 {{ batchMergeable.length }} 张证书合并签发为一张新证书，成功后自动将关联应用绑定切换至新证书并热重载 Nginx；<strong>旧证书会继续保留</strong>，请在确认生效后手动清理。
        </NAlert>
        <div>
          <div style="font-size: 12px; color: var(--text-secondary); margin-bottom: 4px">
            源证书（{{ batchMergeable.length }} 张）
          </div>
          <div class="batch-target-list">
            <div v-for="c in batchMergeable" :key="c.id" class="batch-target-row">
              <span>{{ c.domains[0] || c.id }}</span>
              <span class="muted" style="margin-left: 8px; font-size: 12px">共 {{ c.domains.length }} 个域名</span>
            </div>
          </div>
        </div>
        <div>
          <div style="font-size: 12px; color: var(--text-secondary); margin-bottom: 4px">
            合并后的 SAN 域名（<span :style="mergeExceedsLimit ? 'color: #d03050; font-weight: 600' : ''">{{ mergedDomains.length }} / 100</span>）
          </div>
          <div style="max-height: 120px; overflow-y: auto; padding: 8px 10px; border: 1px solid var(--border-color); border-radius: 6px; font-size: 12px; line-height: 1.6">
            {{ mergedDomains.join('、') }}
          </div>
          <div v-if="mergeExceedsLimit" style="margin-top: 4px; font-size: 12px; color: #d03050">
            合并后超过单张证书 100 个域名上限，请减少勾选的证书。
          </div>
        </div>
        <NForm label-placement="top" :show-feedback="false">
          <NFormItem label="ACME 机构账户">
            <NSelect
              v-model:value="mergeAccountId"
              :options="accounts.map((a) => ({ label: a.name + (a.is_default ? ' (默认)' : ''), value: a.id }))"
              placeholder="选择 ACME 账户"
            />
          </NFormItem>
          <NFormItem label="验证方式" style="margin-top: 10px">
            <NRadioGroup v-model:value="mergeChallenge" size="small">
              <NSpace>
                <NRadio value="">自动推荐</NRadio>
                <NRadio value="http-01" :disabled="mergeHasWildcard">HTTP-01</NRadio>
                <NRadio value="dns-01">DNS-01</NRadio>
              </NSpace>
            </NRadioGroup>
          </NFormItem>
          <NFormItem label="备注（可选）" style="margin-top: 10px">
            <NInput v-model:value="mergeRemark" maxlength="200" placeholder="例如：合并站点多域名证书" />
          </NFormItem>
        </NForm>
        <NAlert
          v-if="mergeChallenge === 'dns-01' && !configReady"
          type="warning"
          size="small"
          :show-icon="true"
        >
          自动 DNS-01 验证依赖证书中心的 dns-mng 集成，当前尚未配置或未启用。
        </NAlert>
      </NSpace>
      <template #footer>
        <NSpace justify="end">
          <NButton @click="showMergeModal = false">取消</NButton>
          <NButton
            type="primary"
            :loading="mergingCerts"
            :disabled="mergeExceedsLimit || mergedDomains.length < 2 || accounts.length === 0"
            @click="submitMerge"
          >
            确认合并签发
          </NButton>
        </NSpace>
      </template>
    </NModal>
  </div>
</template>

<style scoped lang="scss">
.cert-manager {
  display: flex;
  flex-direction: column;
  flex: 1;
  min-height: 0;
  gap: 14px;
  overflow: hidden;

  // 手动 DNS-01 解析记录展示行（弹窗内）
  :deep(.dns-rec-row) {
    display: flex;
    align-items: center;
    gap: 10px;
    margin-bottom: 8px;

    &:last-child {
      margin-bottom: 0;
    }
  }

  :deep(.dns-rec-label) {
    flex-shrink: 0;
    width: 64px;
    font-size: 12px;
    color: #999;
  }

  :deep(.dns-rec-value) {
    flex: 1;
    min-width: 0;
    font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
    font-size: 12px;
    word-break: break-all;
    background: rgba(0, 0, 0, 0.04);
    border-radius: 4px;
    padding: 4px 8px;
  }

  .page-header {
    flex-shrink: 0;
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
  }

  .page-title {
    margin: 0;
    font-size: 18px;
    font-weight: 600;
    color: var(--text-primary);
  }

  .cert-toolbar {
    flex-shrink: 0;
    display: flex;
    align-items: center;
  }

  .tabs-container {
    flex: 1;
    min-height: 0;
    display: flex;
    flex-direction: column;

    :deep(.n-tabs) {
      flex: 1;
      min-height: 0;
      display: flex;
      flex-direction: column;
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

  .tab-pane-content {
    flex: 1;
    min-height: 0;
    display: flex;
    flex-direction: column;
    overflow: hidden;
  }
}

.mono-val {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 12px;
  word-break: break-all;
}

// 证书详情弹窗内容区：NModal teleport 到 body 后卡片根节点不带本组件 data-v 作用域，
// 深选择器必须锚定在模板内自己渲染的 .cert-detail-body 上才能命中 Naive 内部节点。
.cert-detail-body {
  // 分区标题：紧凑视觉层级（Naive 默认 18px 偏大），左侧品牌色竖条作视觉锚点
  :deep(.n-descriptions-header) {
    display: flex;
    align-items: center;
    gap: 7px;
    font-size: 13px;
    font-weight: 600;
    color: var(--text-primary);
    margin-bottom: 10px;

    &::before {
      content: '';
      flex-shrink: 0;
      width: 3px;
      height: 13px;
      border-radius: 2px;
      background: #6366f1;
    }
  }

  // 分区间距统一收口（取代逐个内联 margin-bottom）
  :deep(.n-descriptions) {
    margin-bottom: 12px;
  }

  // 「证书材料」区为自渲染标题（非 NDescriptions header），复刻同一视觉语言
  .detail-section-title {
    display: flex;
    align-items: center;
    gap: 7px;
    font-size: 13px;
    font-weight: 600;
    color: var(--text-primary);
    margin-bottom: 10px;

    &::before {
      content: '';
      flex-shrink: 0;
      width: 3px;
      height: 13px;
      border-radius: 2px;
      background: #6366f1;
    }
  }
}

// 弹窗头部：域名 + 状态标签平铺，一眼可读
.cert-detail-header {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
  flex-wrap: wrap;

  .cert-detail-domain {
    font-size: 15px;
    font-weight: 600;
    word-break: break-all;
  }
}

// 长等宽值（序列号 / 指纹）+ 行内复制按钮
.mono-row {
  display: flex;
  align-items: center;
  gap: 4px;
  min-width: 0;

  .mono-val {
    flex: 1;
    min-width: 0;
  }
}

// 有效期进度条：填充色随剩余天数分档（绿 >30 天 / 琥珀 >7 天 / 红）
.validity-track {
  width: 100%;

  .validity-bar {
    height: 6px;
    border-radius: 999px;
    background: rgba(128, 128, 128, 0.16);
    overflow: hidden;
    margin: 3px 0 5px;
  }

  .validity-fill {
    height: 100%;
    border-radius: 999px;
    transition: width 0.3s ease;
  }

  .validity-hint {
    font-size: 11px;
    color: var(--text-muted);
  }
}

.cert-chain-pre {
  margin: 0 0 10px;
  padding: 10px 12px;
  max-height: 240px;
  overflow: auto;
  font-family: 'JetBrains Mono', Consolas, ui-monospace, Menlo, monospace;
  font-size: 11.5px;
  line-height: 1.6;
  white-space: pre-wrap;
  word-break: break-all;
  background: var(--code-box-bg);
  border: 1px solid var(--code-border);
  border-radius: 6px;
}

.detail-muted {
  color: #999;
  font-size: 12px;
}

// 私钥区：拉取失败提示与安全告诫
.key-load-error {
  color: #d03050;
  font-size: 12px;
}

// EAB HMAC Key 表单项：标签内「已配置」标签与后缀眼睛按钮对齐
.eab-label {
  display: inline-flex;
  align-items: center;
  gap: 6px;
}

.eab-eye {
  display: inline-flex;
  align-items: center;
}

.key-warning {
  margin: 8px 0 0;
  font-size: 12px;
  color: #d03050;
}

.field-hint {
  font-size: 12px;
  line-height: 1.6;
  color: var(--text-secondary);

  &.text-amber {
    color: #f59e0b;
  }
}

:deep(.rotating) {
  animation: spin 1.2s linear infinite;
}

@keyframes spin {
  from { transform: rotate(0deg); }
  to { transform: rotate(360deg); }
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
