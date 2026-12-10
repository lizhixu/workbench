<script setup lang="ts">
import { computed, h, nextTick, onActivated, onDeactivated, onMounted, onUnmounted, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import {
  NAlert, NButton, NCard, NCheckbox, NCheckboxGroup, NCode, NCollapse, NCollapseItem, NDataTable, NDescriptions, NDescriptionsItem,
  NDynamicInput, NDrawer, NDrawerContent, NEmpty, NForm, NFormItem, NIcon, NInput, NInputNumber, NModal, NPagination, NPopconfirm, NPopover, NRadio, NRadioGroup,
  NSelect, NSpace, NSpin, NSwitch, NTabPane, NTabs, NTooltip, NUpload,
  NTag, useMessage,
} from 'naive-ui'
import type { DataTableColumns, UploadCustomRequestOptions, UploadFileInfo } from 'naive-ui'
import {
  AddOutline,
  ArrowBackOutline, ArrowUpCircleOutline, CloudUploadOutline, CopyOutline,
  DownloadOutline, FolderOpenOutline, FolderOutline,
  GitCommitOutline, MoveOutline, PlayOutline, RefreshOutline, SparklesOutline, StopOutline,
  SwapHorizontalOutline, TerminalOutline, TrashOutline,
} from '@vicons/ionicons5'
import {
  cancelDeployment, deployApp, diagnoseDeployment, getApp, getAppStatus, getDeployment, listDeployments, restartApp,
  rollbackApp, startApp, stopApp, updateApp, upgradeApp, listAppTriggers, setupAppActions,
  type AppEntity, type AppStatus, type Deployment, type TriggerEvent, type AIDiagnosis, type ActionsSetupResponse,
  backupAppVolumes, listVolumeBackups, restoreVolumeArchive, deleteVolumeArchive,
  scanVolumeUploads, commitVolumeUploadRestore,
  volumeArchiveDownloadUrl, type VolumeArchive, type DiscoveredVolume,
  type VolumeScanMatch, type VolumeItemArchive,
  listAppCatalog, type AppTemplate,
  generateHeadscalePreAuthKey, applyHeadscalePreAuthKeyToNetwork, type HeadscalePreAuthKeyResp,
} from '../../api/apps'
import { listCredentials, type Credential } from '../../api/vault'
import {
  listBackupJobs, createBackupJob, updateBackupJob, deleteBackupJob, runBackupJob,
  listS3Targets, type BackupJob, type CreateJobReq, type S3Target,
} from '../../api/snapshots'
import {
  bindProxy, getCertCover, listCerts, unbindProxy,
  type CertCover, type Certificate, type ProxyBindDomain,
} from '../../api/certs'
import { dockerAll, installDocker, listHosts, type DockerInstallSource } from '../../api/hosts'
import { getNetworkConfig, listNetworkNodes } from '../../api/network'
import {
  getGitHubAppStatus,
  listGitHubAppBranches,
  syncGitHubAppInstallations,
  GITHUB_APP_PERM_LABELS,
  hasInstallationPermissionsSnapshot,
  getMissingActionsPermissions,
  githubAppPermissionsUrl,
  githubAppInstallSettingsUrl,
  type GitHubAppStatus,
} from '../../api/git'
import { bothMeshed } from '../../utils/mesh'
import { fmtDateTime } from '../../utils/time'
import { appStateLabel, appStateTagType } from '../../utils/appState'
import { copyToClipboard } from '../../utils/clipboard'
import { useAuthStore } from '../../stores/auth'
import { useWorkspaceStore } from '../../stores/workspace'
import OpsTunnelModal from '../../components/tunnels/OpsTunnelModal.vue'
import AppMigrateModal from '../../components/apps/AppMigrateModal.vue'
import AppRuntimeLogs from '../../components/apps/AppRuntimeLogs.vue'
import TerminalPane from '../../components/host/TerminalPane.vue'
import CodeEditor from '../../components/common/CodeEditor.vue'
import CertLogModal from '../../components/cert/CertLogModal.vue'
import { useCertIssuance } from '../../composables/useCertIssuance'

defineOptions({ name: 'AppDetail' })

const route = useRoute()
const router = useRouter()
const message = useMessage()
const auth = useAuthStore()
const workspace = useWorkspaceStore()

const appId = computed(() => String(route.params.id ?? ''))
const app = ref<AppEntity | null>(null)
const status = ref<AppStatus | null>(null)
// 状态是否已首轮加载完成：加载期 status 为 null 时启动/停止按钮会按
// 错误状态渲染（停止变启动），必须等首轮落定后再按真实状态显示。
const statusLoaded = ref(false)
const deployments = ref<Deployment[]>([])
const total = ref(0)
const page = ref(1)
const pageSize = ref(20)
const loading = ref(false)
const acting = ref(false)
const activeTab = ref('overview')

// Deployment log viewer.
const showLog = ref(false)
const logDeployment = ref<Deployment | null>(null)

// ---- App container terminal (overview "终端" entry) ----
// Reuses the Docker page's TerminalPane-in-modal pattern; the container list
// is discovered the same way as the runtime-logs tab (docker ps filtered by
// watchman.app=<id> / com.docker.compose.project=watchman-<id>).
interface AppTerminalContainer {
  name: string
  status: string
  service: string
}
const showAppTerminal = ref(false)
const termContainers = ref<AppTerminalContainer[]>([])
const termContainerLoading = ref(true)
const termContainerError = ref('')
const selectedTermContainer = ref<string | null>(null)

const termContainerOptions = computed(() =>
  termContainers.value.map((c) => ({
    label: c.service ? `${c.service}（${c.name}）` : c.name,
    value: c.name,
  })),
)
const termButtonTitle = computed(() => {
  if (termContainerLoading.value) return '正在加载容器列表…'
  if (termContainerError.value) return termContainerError.value
  if (!termContainers.value.length) return '暂无运行中的容器'
  return '打开容器终端'
})

// docker ps --format {{json .}} 把 Labels 渲染成逗号分隔的 key=value 字符串，
// 与主机 Docker 页 watchmanAppLabel 同款兼容（对象形态同样接受）。
function parseTermContainerLabels(labels: unknown): Record<string, string> {
  if (!labels) return {}
  if (typeof labels === 'object') return labels as Record<string, string>
  if (typeof labels !== 'string') return {}
  const out: Record<string, string> = {}
  for (const part of labels.split(',')) {
    const eq = part.indexOf('=')
    if (eq > 0) out[part.slice(0, eq)] = part.slice(eq + 1)
  }
  return out
}

async function loadAppTerminalContainers() {
  if (!canWrite.value || !app.value) {
    termContainers.value = []
    selectedTermContainer.value = null
    termContainerLoading.value = false
    return
  }
  termContainerLoading.value = true
  termContainerError.value = ''
  try {
    const res = await dockerAll(app.value.host_id)
    const rows = (res.containers || []) as any[]
    const found: AppTerminalContainer[] = []
    for (const c of rows) {
      const labels = parseTermContainerLabels(c.Labels)
      if (labels['watchman.app'] !== app.value.id && labels['com.docker.compose.project'] !== `watchman-${app.value.id}`) {
        continue
      }
      const rawName = Array.isArray(c.Names) ? c.Names[0] : c.Names
      found.push({
        name: String(rawName || c.ID || c.Id || '').replace(/^\//, ''),
        status: c.Status || '',
        service: labels['com.docker.compose.service'] || '',
      })
    }
    found.sort((a, b) => {
      const aUp = a.status.startsWith('Up') ? 0 : 1
      const bUp = b.status.startsWith('Up') ? 0 : 1
      if (aUp !== bUp) return aUp - bUp
      return (a.service || a.name).localeCompare(b.service || b.name)
    })
    if (!found.length && app.value.container_name) {
      found.push({ name: app.value.container_name, status: '', service: '' })
    }
    termContainers.value = found
    if (!found.some((c) => c.name === selectedTermContainer.value)) {
      selectedTermContainer.value = found.length ? found[0].name : null
    }
  } catch (e: any) {
    const msg = e.message || '加载容器列表失败'
    termContainerError.value = msg.includes('offline') ? '主机 Agent 离线，无法拉取容器列表' : msg
    termContainers.value = []
    selectedTermContainer.value = null
  } finally {
    termContainerLoading.value = false
  }
}

async function openAppTerminal() {
  if (!canWrite.value) return
  // 点开时刷新一次：容器启停后清单可能已变，缓存可能过期。
  await loadAppTerminalContainers()
  if (!termContainers.value.length) {
    message.warning(termContainerError.value || '暂无运行中的容器')
    return
  }
  // 多容器不预连任意一个：先让用户选容器再连接，切换容器即重连新会话。
  selectedTermContainer.value = termContainers.value.length === 1
    ? termContainers.value[0].name
    : null
  showAppTerminal.value = true
}

// Service migration (cross-host move): the modal drives precheck + submit,
// and a successful start switches to the deployment tab to follow progress.
const showMigrate = ref(false)

function onMigrated() {
  activeTab.value = 'deployments'
  page.value = 1
  refreshAll()
}

// Ops tunnel one-click entry (kubectl port-forward style): opened from a
// port mapping row, prefilled with that host port.
const showTunnel = ref(false)
const tunnelPort = ref(0)
const tunnelPrefill = computed(() => ({
  appId: app.value?.id ?? appId.value,
  appName: app.value?.name,
  port: tunnelPort.value,
}))
function openTunnel(port: number) {
  tunnelPort.value = port
  showTunnel.value = true
}

// AI Deployment diagnosis.
const showAIDiagnosis = ref(false)
const diagnosing = ref(false)
const aiResult = ref<AIDiagnosis | null>(null)
const diagnosingDepId = ref('')

async function doDiagnose(dep: Deployment) {
  diagnosingDepId.value = dep.id
  diagnosing.value = true
  aiResult.value = null
  showAIDiagnosis.value = true
  try {
    aiResult.value = await diagnoseDeployment(appId.value, dep.id)
  } catch (e: any) {
    message.error(e.message || 'AI 诊断失败')
  } finally {
    diagnosing.value = false
  }
}

// ---- Reverse proxy binding (domain + cert + nginx distribution) ----
const certs = ref<Certificate[]>([])
const hostsList = ref<{ id: string; hostname: string; status: string; public_ip?: string }[]>([])

// 网关候选按「有公网 IP」优先排序并标注组网/直连路径。应用信息与主机列表是
// 并发加载的（onMounted 同时 refreshAll/loadProxyData），故这里是 computed
// 而非一次性构建——否则 app 晚到时「禁用应用主机自身」和路径标注会基于空 app。
const hostOptions = computed(() => {
  const appMesh = app.value ? meshIPById.value.get(app.value.host_id) || '' : ''
  const list = hostsList.value
    .filter((h) => h.status === 'online')
    .map((h) => {
      const mesh = meshIPById.value.get(h.id)
      // 网关到应用主机：双方都在组网内则走 100.x，否则直连（公网/内网 IP）——组网非必需
      const path = mesh && appMesh ? '组网直达' : '直连'
      const recommended = !!h.public_ip
      const tags = [h.public_ip ? `公网 ${h.public_ip}` : '无公网 IP', mesh ? `组网 ${mesh}` : '未组网', path]
      return {
        label: `${h.hostname}（${tags.join(' · ')}${recommended ? '，推荐' : ''}）`,
        value: h.id,
        // 网关主机不能是应用主机自身（相同场景即 local 模式）
        disabled: h.id === app.value?.host_id,
        rank: recommended ? 0 : 1,
      }
    })
  list.sort((a, b) => a.rank - b.rank)
  return list
})
// 网关主机必须自身已加入组网（网关需经组网访问应用主机），据此标注/禁用选项
const meshIPById = ref<Map<string, string>>(new Map())
interface ProxyDomainRow {
  id: number
  domain: string
  cert_id: string
  // HTTPS 开关：关闭 = 仅 HTTP 访问，不匹配/不签发证书；开启但无可用证书时
  // 保存后先以 HTTP 生效，证书由后端后台签发，成功后自动升级到 443。
  https: boolean
  force_https: boolean
  cover: CertCover | null
  loading: boolean
  error: string
  seq: number
  timer: ReturnType<typeof setTimeout> | null
}

let nextProxyRowId = 1
function newProxyRow(domain = '', certId = '', forceHttps = false, https = true): ProxyDomainRow {
  return {
    id: nextProxyRowId++,
    domain,
    cert_id: certId,
    https,
    force_https: forceHttps,
    cover: null,
    loading: false,
    error: '',
    seq: 0,
    timer: null,
  }
}

const proxyForm = ref({
  domains: [] as ProxyDomainRow[],
  mode: 'local' as 'local' | 'gateway',
  // NSelect 绑定字段空值用 null：空串会被 naive-ui fallbackOption 合成空 label 选项，
  // 让 select 自认为已选中、占位符永不渲染。
  gateway_host_id: null as string | null,
  upstream: '',
  websocket: true,
})
const savingProxy = ref(false)
const proxyActionLabel = ref('')

// 证书自动签发编排（与创建页共用）：ACME 账户、验证方式、任务日志弹窗
const {
  canIssue,
  accounts: issueAccounts,
  accountId: issueAccountId,
  challenge: issueChallenge,
  dnsReady: dnsConfigReady,
  accountOptions,
  loadSupport: loadIssueSupport,
  logShow: certLogShow,
  logTaskId: certLogTaskId,
  logDomains: certLogDomains,
  openTaskLog,
} = useCertIssuance()

function syncProxyForm() {
  if (app.value) {
    let rows: ProxyDomainRow[] = []
    if (app.value.proxy_domains && app.value.proxy_domains.length > 0) {
      // auto=true 的绑定在下次保存时由服务端重新匹配（不把已物化的旧 ID
      // 当成用户显式选择，否则证书过期后会绑回一张旧证）。
      rows = app.value.proxy_domains.map((d) => newProxyRow(
        d.domain,
        d.auto ? '' : d.cert_id,
        d.force_https ?? false,
        // 存量记录没有该字段 = 默认启用 HTTPS（历史绑定都带证书）。
        d.https !== false,
      ))
    } else if (app.value.domain) {
      rows = [newProxyRow(app.value.domain)]
    }
    for (const r of proxyForm.value.domains) {
      if (r.timer) clearTimeout(r.timer)
    }
    proxyForm.value.domains = rows
    // 进页不再自动探测证书覆盖：只查看时探测结果没有意义（查看不是编辑），
    // 探测只在域名输入改动时触发（onProxyDomainInput → probeProxyDomain）。
    // 注意：未探测行的 cover 为 null，提示与自动签发区须按“未知”处理，
    // 绝不能当成“无覆盖证书”误报（见 proxyDomainHint / proxyAutoDomains）。
    proxyForm.value.mode = (app.value.proxy_mode as 'local' | 'gateway') ?? 'local'
    proxyForm.value.gateway_host_id = app.value.proxy_gateway_host_id ?? null
    proxyForm.value.upstream = app.value.proxy_upstream ?? ''
    // WebSocket 开关同样来自服务端存量：存量记录没有该字段时默认 true，
    // 与此前同步恒渲染 Upgrade 头的行为一致，避免老应用被静默关掉。
    proxyForm.value.websocket = app.value.proxy_websocket ?? true
  }
}

function probeProxyDomain(row: ProxyDomainRow) {
  if (row.timer) clearTimeout(row.timer)
  const d = row.domain.trim().toLowerCase()
  // 新探测一排期就作废旧结果与在途请求（seq++ 让迟到的旧响应无法写回）：
  // 旧 cover 若留到新探测返回，防抖 + 请求期间会按旧结论渲染提示与
  // 自动签发区而闪烁一次（如删掉末字又补回时，中间态“无覆盖”的旧结果
  // 会让“部分域名暂无可用证书”提醒短暂闪现）。清掉后该行回到“未知”态，
  // 探测期间不参与 proxyAutoDomains、不渲染提示。
  row.seq++
  row.cover = null
  row.error = ''
  if (!d) {
    row.loading = false
    return
  }
  // 仅 HTTP 的域名不需要证书，探测只会产生“暂无证书”噪音。
  if (!row.https) {
    row.loading = false
    return
  }
  row.loading = true
  row.timer = setTimeout(async () => {
    const seq = row.seq
    try {
      const cover = await getCertCover(d)
      if (seq !== row.seq) return
      row.cover = cover
    } catch {
      if (seq !== row.seq) return
      row.cover = null
      row.error = '证书覆盖探测失败（不影响手动绑定）'
    } finally {
      if (seq === row.seq) row.loading = false
    }
  }, 400)
}

function onProxyDomainInput(row: ProxyDomainRow) {
  probeProxyDomain(row)
}

// 切换 HTTPS：关掉时丢弃覆盖探测结果（该域名不再需要证书）；打开时重新探测。
function onProxyHttpsChange(row: ProxyDomainRow) {
  row.seq++
  row.cover = null
  row.loading = false
  if (!row.https) return
  probeProxyDomain(row)
}

// syncForm=false 时只刷新证书/主机/组网等只读数据，不覆盖反代表单：
// onActivated 走这条路，否则切走再切回会用服务端值抹掉未保存的编辑。
async function loadProxyData(syncForm = true) {
  try {
    certs.value = (await listCerts()) as Certificate[]
  } catch {
    certs.value = []
  }
  void loadIssueSupport()
  try {
    const nodes = (await listNetworkNodes()) ?? []
    meshIPById.value = new Map(nodes.filter((n) => n.ip).map((n) => [n.host_id, n.ip]))
  } catch {
    meshIPById.value = new Map()
  }
  try {
    const res = await listHosts()
    const hosts = ((res as { data: { id: string; hostname: string; status: string; public_ip?: string }[] }).data ?? []) as { id: string; hostname: string; status: string; public_ip?: string }[]
    hostnameById.value = new Map(hosts.map((h) => [h.id, h.hostname]))
    hostsList.value = hosts
  } catch {
    hostsList.value = []
  }
  if (syncForm) syncProxyForm()
}

function certDaysRemaining(notAfter: string): number {
  const diff = new Date(notAfter).getTime() - Date.now()
  return Math.max(0, Math.ceil(diff / (1000 * 60 * 60 * 24)))
}

const certMap = computed(() => new Map(certs.value.map((c) => [c.id, c])))

const certOptions = computed(() => {
  return certs.value.map((c) => {
    const sans = c.domains.join(', ') || c.id
    const issuer = c.issuer || (c.source === 'manual_upload' ? '手动上传' : c.account_name || 'ACME')
    // certDaysRemaining 把过期钳制为 0，会把“已过期”伪装成“今天到期”；
    // 下拉里过期证书必须明示，否则手动指定时无从分辨。
    const expired = new Date(c.not_after).getTime() <= Date.now()
    const days = certDaysRemaining(c.not_after)
    return {
      label: `${sans} · ${issuer} · ${expired ? '已过期' : `剩余 ${days} 天`}`,
      value: c.id,
    }
  })
})

// 高级手动指定：'' 是真实选项（自动匹配），不走 §8.3.1 的 null 空值约定
const certOverrideOptions = computed(() => [
  { label: '自动匹配（推荐）', value: '' },
  ...certOptions.value,
])

function proxyDomainHasUsableCert(row: ProxyDomainRow): boolean {
  return row.cover?.covered === true && row.cover.usable !== false
}

const proxyActiveDomains = computed(() =>
  proxyForm.value.domains.filter((r) => r.domain.trim().length > 0),
)

const proxyAutoDomains = computed(() =>
  // cover 为 null = 尚未探测过（进页不再自动探测）：按“未知”排除，
  // 否则已绑定域名每次进页都会被误算进“暂无可用证书”区。
  proxyActiveDomains.value.filter((r) => r.https && !r.cert_id && r.cover !== null && !proxyDomainHasUsableCert(r)),
)

const isIPDomain = (d: string) => /^(\d{1,3}\.){3}\d{1,3}$/.test(d.trim()) || d.includes(':')

// 本应用可并入扩签的 ACME 证书：来自当前应用已绑定证书 + 表单中已匹配/手动指定的证书。
const mergeableCerts = computed(() => {
  const ids = new Set<string>()
  for (const b of app.value?.proxy_domains || []) {
    if (b.cert_id) ids.add(b.cert_id)
  }
  for (const r of proxyActiveDomains.value) {
    if (!r.https) continue
    if (r.cert_id) ids.add(r.cert_id)
    else if (r.cover?.covered && r.cover.usable !== false && r.cover.cert?.id) {
      ids.add(r.cover.cert.id)
    }
  }
  return certs.value.filter((c) =>
    ids.has(c.id) &&
    c.status !== 'pending' &&
    c.status !== 'failed' &&
    !c.renewing &&
    c.source === 'acme' &&
    c.domains.length > 0 &&
    !c.domains.some(isIPDomain),
  )
})

const issueMode = ref<'separate' | 'bundle' | 'merge'>('separate')
const mergeCertId = ref<string | null>(null)

watch(mergeableCerts, (list) => {
  if (list.length === 0) {
    mergeCertId.value = null
    if (issueMode.value === 'merge') {
      issueMode.value = 'separate'
    }
    return
  }
  if (!list.some((c) => c.id === mergeCertId.value)) {
    mergeCertId.value = list[0]?.id ?? null
  }
}, { immediate: true })

watch(() => proxyAutoDomains.value.length, (n) => {
  if (n <= 1 && issueMode.value === 'bundle') {
    issueMode.value = 'separate'
  }
})

const effectiveMergeCert = computed(() =>
  issueMode.value === 'merge' ? mergeableCerts.value.find((c) => c.id === mergeCertId.value) ?? null : null,
)

const mergeCertOptions = computed(() =>
  mergeableCerts.value.map((c) => ({
    label: `${c.domains.join(', ')}（${c.domains.length} 个域名）`,
    value: c.id,
  })),
)

const mergedPreviewDomains = computed(() => {
  const base = effectiveMergeCert.value?.domains || []
  const extra = proxyAutoDomains.value.map((r) => r.domain.trim().toLowerCase()).filter(Boolean)
  return Array.from(new Set([...base.map((d) => d.trim().toLowerCase()), ...extra]))
})

function proxyDomainHint(row: ProxyDomainRow): { tone: 'ok' | 'warn'; text: string } {
  if (!row.https) {
    return { tone: 'ok', text: '仅 HTTP 访问（不匹配、不签发证书）' }
  }
  if (row.cert_id) {
    const c = certs.value.find((x) => x.id === row.cert_id)
    // 显式指定仍允许保存过期/未生效证书（接管遗留材料），但提示不能再是 ok：
    // 否则用户会以为手动指定即无问题。缺私钥无法从列表数据判断（私钥永不出网），
    // 只按有效期标注；真正不可用的判断仍以服务端绑定校验为准。
    if (c) {
      const now = Date.now()
      const sans = c.domains.join(', ') || c.id
      if (new Date(c.not_after).getTime() <= now) {
        return { tone: 'warn', text: `已手动指定证书：${sans}（证书已过期，保存时仍按显式绑定，浏览器将告警）` }
      }
      if (new Date(c.not_before).getTime() > now) {
        return { tone: 'warn', text: `已手动指定证书：${sans}（证书尚未生效，保存时仍按显式绑定）` }
      }
    }
    return { tone: 'ok', text: `已手动指定证书：${c ? c.domains.join(', ') : row.cert_id}` }
  }
  // 尚未探测过（进页不再自动探测）：不下结论、不显示提示；
  // 否则已绑定域名每次进页都会误报“暂无覆盖证书”。改域名时探测后才出提示。
  if (!row.cover) {
    return { tone: 'ok', text: '' }
  }
  if (row.cover?.covered) {
    if (row.cover.usable !== false && row.cover.cert) {
      return { tone: 'ok', text: `已匹配可用证书：${row.cover.cert.domains.join(', ')}（保存时自动绑定）` }
    }
    return {
      tone: 'warn',
      text: `已有覆盖证书但当前不可用（${row.cover.reason || '不可用'}），保存时先以 HTTP 生效，并在后台重新签发`,
    }
  }
  return { tone: 'warn', text: '暂无覆盖证书：保存时先以 HTTP 生效，证书在后台签发，成功后自动启用 HTTPS' }
}

const boundDomains = computed<string[]>(() => {
  if (app.value?.proxy_domains && app.value.proxy_domains.length > 0) {
    return app.value.proxy_domains.map((b) => b.domain)
  }
  return app.value?.domain ? [app.value.domain] : []
})

function addProxyDomain() {
  proxyForm.value.domains.push(newProxyRow())
}

function removeProxyDomain(index: number) {
  const row = proxyForm.value.domains[index]
  if (row?.timer) clearTimeout(row.timer)
  proxyForm.value.domains.splice(index, 1)
}

// 拓扑展示用：应用所在主机与网关主机的名称
const hostnameById = ref<Map<string, string>>(new Map())

const appHostname = computed(() => {
  if (!app.value) return ''
  return hostnameById.value.get(app.value.host_id) || app.value.host_id
})

const gatewayHostname = computed(() => {
  if (!app.value?.proxy_gateway_host_id) return ''
  return hostnameById.value.get(app.value.proxy_gateway_host_id) || app.value.proxy_gateway_host_id
})

const forwardHostname = computed(() => {
  if (!app.value?.mesh_forward_host_id) return ''
  return hostnameById.value.get(app.value.mesh_forward_host_id) || app.value.mesh_forward_host_id
})

const appHostMeshIP = computed(() => {
  if (!app.value?.host_id) return ''
  return meshIPById.value.get(app.value.host_id) || ''
})

const forwardMeshLink = computed(() => {
  const appHostId = app.value?.host_id
  const fwdHostId = app.value?.mesh_forward_host_id || forwardForm.value.host_id
  if (!appHostId || !fwdHostId) return false
  return bothMeshed(meshIPById.value.get(appHostId), meshIPById.value.get(fwdHostId))
})

// 网关上游落在 Tailscale CGNAT 段（100.64.0.0/10）即视为走了异地组网，否则是直连
const gatewayUpstreamIsMesh = computed(() => {
  const ip = (app.value?.proxy_upstream ?? '').split(':')[0]
  const parts = ip.split('.')
  if (parts.length !== 4 || parts[0] !== '100') return false
  const second = Number(parts[1])
  return Number.isFinite(second) && second >= 64 && second <= 127
})

// ---- 组网端口转发表单与操作 ----
const forwardForm = ref({
  enabled: false,
  host_id: null as string | null, // 同 proxyForm.gateway_host_id：NSelect 空值用 null
  entry_port: null as number | null,
  target_port: null as number | null,
})
const savingForward = ref(false)
// 最近一次保存转发配置时后端返回的中继同步告警，展示在转发表单附近，
// 下一次保存时清空（成功即消失，不靠 toast 一闪而过）。
const forwardSyncWarning = ref('')

function syncForwardForm() {
  if (app.value) {
    forwardForm.value.enabled = !!app.value.mesh_forward_enabled
    forwardForm.value.host_id = app.value.mesh_forward_host_id ?? null
    forwardForm.value.entry_port = app.value.mesh_forward_entry_port || null
    forwardForm.value.target_port = app.value.mesh_forward_target_port || null
    if (!forwardForm.value.target_port && app.value.ports && app.value.ports.length > 0) {
      // 中继拨的是宿主机发布端口：预填 host 端口，未发布时才回退容器端口
      forwardForm.value.target_port = app.value.ports[0].host || app.value.ports[0].container || null
    }
  }
}

watch(
  () => forwardForm.value.enabled,
  (val) => {
    if (val) {
      if (!forwardForm.value.target_port && app.value?.ports && app.value.ports.length > 0) {
        forwardForm.value.target_port = app.value.ports[0].host || app.value.ports[0].container || null
      }
      if (!forwardForm.value.entry_port && forwardForm.value.target_port) {
        forwardForm.value.entry_port = forwardForm.value.target_port
      }
    }
  }
)

async function doSaveForward() {
  if (forwardForm.value.enabled) {
    if (!forwardForm.value.host_id) {
      message.warning('启用组网端口转发时必须选择入口主机')
      return
    }
    if (forwardForm.value.host_id === app.value?.host_id) {
      message.warning('组网转发入口主机不能与应用部署主机相同')
      return
    }
    if (!forwardForm.value.entry_port || forwardForm.value.entry_port < 1 || forwardForm.value.entry_port > 65535) {
      message.warning('请填写合法的入口监听端口（1-65535）')
      return
    }
    if (!forwardForm.value.target_port || forwardForm.value.target_port < 1 || forwardForm.value.target_port > 65535) {
      message.warning('请填写合法的应用目标端口（1-65535）')
      return
    }
  }
  savingForward.value = true
  forwardSyncWarning.value = ''
  try {
    const res = await updateApp(appId.value, {
      mesh_forward_enabled: forwardForm.value.enabled,
      mesh_forward_host_id: forwardForm.value.enabled ? forwardForm.value.host_id || undefined : undefined,
      mesh_forward_entry_port: forwardForm.value.enabled ? forwardForm.value.entry_port ?? undefined : undefined,
      mesh_forward_target_port: forwardForm.value.enabled ? forwardForm.value.target_port ?? undefined : undefined,
    })
    await loadApp()
    if (!forwardForm.value.enabled) {
      message.success('已关闭组网端口转发')
      return
    }
    // 配置已保存 ≠ 中继已生效：后端同步失败时顶层带 mesh_forward_warning，
    // 此时绝不能再报“已保存并同步”；重载后目标仍为空同样说明中继未就绪。
    if (res.meshForwardWarning) {
      forwardSyncWarning.value = res.meshForwardWarning
      message.warning(`组网端口转发已保存，但中继同步告警：${res.meshForwardWarning}`)
    } else if (!app.value?.mesh_forward_target) {
      forwardSyncWarning.value = '中继容器未同步成功（未解析到中继目标），请检查入口主机状态后重试'
      message.warning(`组网端口转发已保存，但${forwardSyncWarning.value}`)
    } else {
      message.success('组网端口转发已保存并同步中继容器')
    }
  } catch (e: any) {
    message.error(e.message || '保存失败')
  } finally {
    savingForward.value = false
  }
}

// 绑定载荷：cert_id 省略 = 由服务端按域名自动匹配当前可用证书并在保存时
// 物化具体 ID，前端不猜测证书覆盖关系（与创建页同一套契约）。https=false 的
// 域名不参与证书匹配/签发，只按 80 明文提供访问。
function proxyBindList(): ProxyBindDomain[] {
  return proxyForm.value.domains
    .filter((r) => r.domain.trim())
    .map((r) => ({
      domain: r.domain.trim().toLowerCase(),
      cert_id: r.https ? (r.cert_id || undefined) : undefined,
      https: r.https,
      force_https: r.https ? (r.force_https || undefined) : undefined,
    }))
}

interface ProxyIssueOverride {
  mergeCertId?: string
  separateCerts?: boolean
}

function sendProxyBind(list: ProxyBindDomain[], override?: ProxyIssueOverride) {
  const effectiveMerge = override !== undefined
    ? (override.mergeCertId || undefined)
    : (proxyAutoDomains.value.length > 0 && issueMode.value === 'merge' ? (mergeCertId.value ?? undefined) : undefined)
  const effectiveSeparate = override !== undefined
    ? (override.separateCerts ? true : undefined)
    : (proxyAutoDomains.value.length > 1 && issueMode.value === 'separate' ? true : undefined)
  return bindProxy(appId.value, {
    domains: list,
    mode: proxyForm.value.mode,
    gateway_host_id: proxyForm.value.gateway_host_id || undefined,
    upstream: proxyForm.value.upstream.trim() || undefined,
    websocket: proxyForm.value.websocket,
    // 管理员：缺证书的域名交给后端后台签发（请求立即返回，不再前端等待）。
    auto_issue: canIssue.value ? true : undefined,
    account_id: canIssue.value ? (issueAccountId.value || undefined) : undefined,
    challenge: canIssue.value ? (issueChallenge.value || undefined) : undefined,
    merge_cert_id: canIssue.value ? effectiveMerge : undefined,
    separate_certs: canIssue.value && !effectiveMerge ? effectiveSeparate : undefined,
  })
}

// 后台待生效绑定：域名已按 HTTP 生效，证书签发成功后自动升级 HTTPS。
const proxyPending = computed(() => app.value?.proxy_pending ?? null)
const proxyPendingDomainNames = computed(() => (app.value?.proxy_pending?.domains ?? []).map((d) => d.domain))

function retryPendingIssue() {
  // 重新提交当前表单即重新受理（服务端会覆盖旧意图并重新签发缺失证书）。
  const pendingMerge = proxyPending.value?.merge_cert_id || ''
  const pendingSeparate = !!proxyPending.value?.separate_certs
  if (pendingMerge) {
    issueMode.value = 'merge'
    mergeCertId.value = pendingMerge
  } else if (pendingSeparate) {
    issueMode.value = 'separate'
  } else if (proxyAutoDomains.value.length > 1) {
    issueMode.value = 'bundle'
  }
  void doBindProxy({ mergeCertId: pendingMerge, separateCerts: pendingSeparate })
}

async function doBindProxy(override?: ProxyIssueOverride) {
  if (proxyForm.value.domains.length === 0) {
    message.warning('请至少添加一个域名绑定')
    return
  }
  for (let i = 0; i < proxyForm.value.domains.length; i++) {
    const r = proxyForm.value.domains[i]
    const d = r.domain.trim()
    if (!d) {
      message.warning(`第 ${i + 1} 行域名不能为空`)
      return
    }
    if (!/^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$/i.test(d)) {
      message.warning(`第 ${i + 1} 行域名格式不正确: ${d}`)
      return
    }
  }
  const domainSet = new Set<string>()
  for (const r of proxyForm.value.domains) {
    const d = r.domain.trim().toLowerCase()
    if (domainSet.has(d)) {
      message.warning(`域名重复: ${d}`)
      return
    }
    domainSet.add(d)
  }

  if (proxyForm.value.mode === 'gateway') {
    if (!proxyForm.value.gateway_host_id) {
      message.warning('网关模式需选择网关主机')
      return
    }
    if (proxyForm.value.gateway_host_id === app.value?.host_id) {
      message.warning('网关主机不能与应用主机相同（相同场景请改用 local 模式）')
      return
    }
  }

  const domains = proxyBindList()
  savingProxy.value = true
  proxyActionLabel.value = '绑定反代中…'
  try {
    // 绑定响应可能带 warnings（旧目标主机离线、旧配置残留等）：绑定本身
    // 已生效，但残留必须让用户看见，不能只报“已下发”。
    const res = await sendProxyBind(domains, override)
    if (res.pending) {
      // 域名已按 HTTP 生效，证书在后台签发；用户无需停留等待。
      message.info(res.message || `域名已绑定（HTTP），${res.pending.domains.map((d) => d.domain).join('、')} 的证书在后台签发，成功后自动启用 HTTPS`)
    } else if (res.missing_domains?.length) {
      message.warning(`以下域名暂无可用证书，已按 HTTP 生效：${res.missing_domains.join('、')}；签发证书后重新保存即可启用 HTTPS`)
    } else {
      message.success('反代配置已下发')
    }
    if (res.warnings && res.warnings.length > 0) {
      message.warning(`反代已生效，但有残留未清理：${res.warnings.join('；')}`)
    }
    await loadApp()
  } catch (e: any) {
    message.error(e.message || '下发失败')
  } finally {
    proxyActionLabel.value = ''
    savingProxy.value = false
  }
}

async function doUnbindProxy() {
  savingProxy.value = true
  try {
    const res = await unbindProxy(appId.value)
    message.success('已解除域名绑定')
    if (res.warnings && res.warnings.length > 0) {
      message.warning(`绑定记录已清除，但以下主机上的旧配置未能清理：${res.warnings.join('；')}`)
    }
    for (const r of proxyForm.value.domains) {
      if (r.timer) clearTimeout(r.timer)
    }
    proxyForm.value.domains = []
    await loadApp()
  } catch (e: any) {
    message.error(e.message || '解绑失败')
  } finally {
    savingProxy.value = false
  }
}

let pollTimer: ReturnType<typeof setInterval> | null = null

const canWrite = computed(() => auth.role === 'admin' || auth.role === 'operator')
const isAdmin = computed(() => auth.role === 'admin')
const deploying = computed(() => status.value?.deploying ?? false)

const webhookURL = computed(() => {
  if (!app.value?.webhook_token) return ''
  const base = window.location.origin
  return `${base}/api/v1/apps/webhook/${app.value.webhook_token}`
})

const bearerWebhookURL = computed(() => `${window.location.origin}/api/v1/apps/webhook/_`)

const sourceTypeLabel = computed(() => {
  switch (app.value?.source_type) {
    case 'git': return 'Git 仓库'
    case 'image': return app.value?.ci_repo ? '容器镜像 (CI)' : '单镜像'
    case 'template': return '应用模板'
    case 'raw_compose': return 'Compose 编排'
    default: return app.value?.source_type ?? '-'
  }
})

const vaults = ref<Credential[]>([])
async function loadVaults() {
  try {
    vaults.value = await listCredentials()
  } catch {
    vaults.value = []
  }
}

const gitVaultOptions = computed(() =>
  [...vaults.value]
    .sort((a, b) => (a.type === 'git_token' ? -1 : 0) - (b.type === 'git_token' ? -1 : 0))
    .map((v) => ({
      label: v.type === 'git_token' ? `${v.name}（Git 令牌）` : `${v.name} (${v.type})`,
      value: v.id,
    })),
)

const registryVaultOptions = computed(() =>
  [...vaults.value]
    .sort((a, b) => (a.type === 'container_registry' ? -1 : 0) - (b.type === 'container_registry' ? -1 : 0))
    .map((v) => ({
      label: v.type === 'container_registry' ? `${v.name}（镜像仓库）` : `${v.name} (${v.type})`,
      value: v.id,
    })),
)

const vaultNameMap = computed(() => {
  const m = new Map<string, string>()
  for (const v of vaults.value) m.set(v.id, v.name)
  return m
})

const triggerEvents = ref<TriggerEvent[]>([])
const showTriggerDrawer = ref(false)
const loadingTriggers = ref(false)
async function loadTriggerEvents() {
  if (!appId.value) return
  loadingTriggers.value = true
  try {
    triggerEvents.value = (await listAppTriggers(appId.value)) ?? []
  } catch {
    triggerEvents.value = []
  } finally {
    loadingTriggers.value = false
  }
}

const composeEditContent = ref('')
const savingCompose = ref(false)

async function loadApp() {
  try {
    app.value = await getApp(appId.value)
    if (app.value.compose_content) {
      composeEditContent.value = app.value.compose_content
    }
    syncForwardForm()
    syncProxyForm()
    syncEnvRows()
    if (isHeadscaleApp.value) void loadHsPresetState()
  } catch (e: any) {
    message.error(e.message || '获取应用信息失败')
  }
  await loadAppTerminalContainers()
}

// ---- Headscale 预授权密钥（应用详情页）----
// pre-auth key 是这台 Headscale 实例的凭据，入口因此放在应用详情，而不是组网设置；
// 组网设置只是它的消费者，生成后可一键写进全局预设。
const isHeadscaleApp = computed(
  () => app.value?.source_type === 'template' && (app.value?.template_id || '').toLowerCase() === 'headscale',
)
const hsKeyModal = ref(false)
const hsKeyForm = ref({ user: 'watchman', reusable: true, expiry: '24h' })
const hsKeyGenerating = ref(false)
const hsKeyResult = ref<HeadscalePreAuthKeyResp | null>(null)
const hsKeyCopied = ref(false)
const hsKeyApplying = ref(false)
const hsPresetSet = ref(false)
const hsPresetLoading = ref(false)
/** 组网当前的控制面地址；与下面的应用地址不一致时给出明确告警。 */
const hsControlPlaneURL = ref('')

/** 应用模板参数里的登录地址（即这台 Headscale 实例对外自报的身份）。 */
const hsAppServerURL = computed(() => {
  const params = (app.value?.template_params || {}) as Record<string, string>
  return (params.SERVER_URL || '').trim()
})

function hostOf(raw: string): string {
  const v = (raw || '').trim()
  if (!v) return ''
  let host = ''
  try {
    host = new URL(v.includes('://') ? v : `http://${v}`).hostname.toLowerCase()
  } catch {
    return ''
  }
  // 与服务端归一规则一致：回环写法不同但是同一台机器，不算不一致。
  if (['localhost', '::1', '0.0.0.0', '[::1]'].includes(host)) return '127.0.0.1'
  return host
}

/**
 * 预设密钥属于某台具体实例：组网指向的地址和应用自己的 SERVER_URL 若是两台机器，
 * 写进预设的密钥会让所有节点入网失败且报错晦涩。任一为空时不告警（还没配置完）。
 */
const hsServerMismatch = computed(() => {
  const a = hostOf(hsControlPlaneURL.value)
  const b = hostOf(hsAppServerURL.value)
  return !!a && !!b && a !== b
})

async function loadHsPresetState() {
  hsPresetLoading.value = true
  try {
    const cfg = await getNetworkConfig()
    hsPresetSet.value = !!cfg.auth_key_set
    hsControlPlaneURL.value = cfg.server_url || ''
  } catch {
    // 读不到组网配置就按「未配置」展示，不打断应用详情主流程
    hsPresetSet.value = false
  } finally {
    hsPresetLoading.value = false
  }
}

function openHsKeyModal() {
  hsKeyResult.value = null
  hsKeyCopied.value = false
  hsKeyModal.value = true
}

async function generateHsKey() {
  hsKeyGenerating.value = true
  hsKeyResult.value = null
  try {
    hsKeyResult.value = await generateHeadscalePreAuthKey(appId.value, {
      user: hsKeyForm.value.user.trim(),
      reusable: hsKeyForm.value.reusable,
      expiry: hsKeyForm.value.expiry.trim(),
    })
    hsKeyCopied.value = false
  } catch (e: any) {
    message.error(e.message || '生成预授权密钥失败')
  } finally {
    hsKeyGenerating.value = false
  }
}

async function copyHsKey() {
  if (!hsKeyResult.value) return
  await copyToClipboard(hsKeyResult.value.key)
  hsKeyCopied.value = true
}

async function applyHsKey() {
  if (!hsKeyResult.value) return
  hsKeyApplying.value = true
  try {
    const res = await applyHeadscalePreAuthKeyToNetwork(appId.value, hsKeyResult.value.key)
    hsPresetSet.value = true
    if (res.control_plane_url !== undefined) hsControlPlaneURL.value = res.control_plane_url
    hsKeyModal.value = false
    if (res.server_url_match === false) {
      message.warning(
        `已写入，但组网控制面地址（${res.control_plane_url || '未配置'}）与本应用（${res.app_server_url || '未配置'}）不是同一实例，节点入网会被拒；请先在「异地组网 → 控制面设置」把地址改成这台 Headscale`,
        { duration: 8000 },
      )
    } else {
      message.success('已写入「异地组网 → 预设 Auth Key」，所有主机加入组网时默认使用')
    }
  } catch (e: any) {
    message.error(e.message || '写入组网预设失败')
  } finally {
    hsKeyApplying.value = false
  }
}


async function saveAndRedeployCompose() {
  if (!composeEditContent.value.trim()) {
    message.warning('Compose 内容不能为空')
    return
  }
  savingCompose.value = true
  try {
    await updateApp(appId.value, {
      compose_content: composeEditContent.value,
    })
    message.success('配置已保存，正在重新部署...')
    await doDeploy()
  } catch (e: any) {
    message.error(e.message || '保存失败')
  } finally {
    savingCompose.value = false
  }
}

// ---- 应用配置编辑（概览页签的「编辑配置」弹窗）----
// PUT /apps/:id 是部分更新：这里只提交用户真正改过的字段。已部署应用改完需
// 重新部署生效，弹窗内提供「保存并重新部署」。
const showEdit = ref(false)
const savingEdit = ref(false)
const editBranches = ref<string[]>([])
const loadingEditBranches = ref(false)
const editForm = ref({
  name: '',
  image: '',
  registry_vault_id: null as string | null,
  ci_repo: '',
  repo_url: '',
  branch: '',
  auth_vault_id: null as string | null,
  build_type: 'dockerfile' as 'dockerfile' | 'compose',
  dockerfile: '',
  build_context: '',
  build_timeout_sec: 900,
  auto_deploy: false,
  healthcheck_url: '',
  ports: [] as { host: number | null; container: number | null; bind_scope: 'public' | 'mesh' }[],
  volumes_text: '',
  watch_paths: [] as string[],
  template_params: {} as Record<string, string>,
})

// 模板参数（仅 source_type=template 的应用）：部署时 ResolveTemplate 会用这些值
// 重新渲染 config.yaml / 环境变量，所以「改参数 + 重新部署」是已部署模板应用
// 更换登录地址、追加 DERP 中继的唯一入口，不需要删应用重建。字段元数据来自
// /apps/catalog，编辑弹窗里按目录顺序（环境变量字段 + 配置参数）渲染。
const catalogTemplates = ref<AppTemplate[]>([])
const loadingCatalog = ref(false)

const editTemplate = computed(() =>
  catalogTemplates.value.find((t) => t.id === app.value?.template_id),
)

const editTemplateFields = computed(() => {
  const tpl = editTemplate.value
  if (!tpl) return []
  return [...(tpl.env_fields ?? []), ...(tpl.config_params ?? [])]
})

async function ensureCatalogLoaded() {
  if (catalogTemplates.value.length > 0 || loadingCatalog.value) return
  loadingCatalog.value = true
  try {
    catalogTemplates.value = (await listAppCatalog()) ?? []
  } catch {
    catalogTemplates.value = []
  } finally {
    loadingCatalog.value = false
  }
}

const editRepoCovered = computed(() => {
  const st = githubAppStatus.value
  if (!st?.configured || !editForm.value.repo_url) return false
  const norm = normalizeRepoUrl(editForm.value.repo_url)
  if (!norm) return false
  return (st.installations || []).some(
    (inst) => !inst.suspended && (inst.repos || []).some((r) => r.full_name.toLowerCase() === norm),
  )
})

const editBranchOptions = computed(() =>
  editBranches.value.map((b) => ({ label: b, value: b })),
)

let editBranchSeq = 0
async function refreshEditBranches(repoUrl: string) {
  const norm = normalizeRepoUrl(repoUrl)
  editBranches.value = []
  if (!norm || !editRepoCovered.value) return
  const [owner, repo] = norm.split('/')
  if (!owner || !repo) return
  const seq = ++editBranchSeq
  loadingEditBranches.value = true
  try {
    const names = await listGitHubAppBranches(owner, repo)
    if (seq === editBranchSeq) editBranches.value = names
  } catch {
    if (seq === editBranchSeq) editBranches.value = []
  } finally {
    if (seq === editBranchSeq) loadingEditBranches.value = false
  }
}

function openEdit() {
  if (!app.value) return
  const cur = app.value
  editForm.value = {
    name: cur.name,
    image: cur.image ?? '',
    registry_vault_id: cur.registry_vault_id || null,
    ci_repo: cur.ci_repo ?? '',
    repo_url: cur.repo_url ?? '',
    branch: cur.branch ?? 'main',
    auth_vault_id: cur.auth_vault_id || null,
    build_type: cur.build_type === 'compose' ? 'compose' : 'dockerfile',
    dockerfile: cur.dockerfile ?? (cur.build_type === 'compose' ? 'compose.yaml' : 'Dockerfile'),
    build_context: cur.build_context ?? '',
    build_timeout_sec: cur.build_timeout_sec || 900,
    auto_deploy: !!cur.auto_deploy,
    healthcheck_url: cur.healthcheck_url ?? '',
    ports: (cur.ports ?? []).map((p) => ({
      host: p.host,
      container: p.container,
      bind_scope: (p.bind_scope === 'mesh' ? 'mesh' : 'public') as 'public' | 'mesh',
    })),
    volumes_text: (cur.volumes ?? []).join('\n'),
    watch_paths: [...(cur.watch_paths ?? [])],
    template_params: { ...(cur.template_params ?? {}) },
  }
  showEdit.value = true
  if (cur.source_type === 'template') {
    void ensureCatalogLoaded()
  }
  if (cur.source_type === 'git' && cur.repo_url) {
    void refreshEditBranches(cur.repo_url)
  }
}

const editIsDeployed = computed(() => {
  if (!app.value) return false
  return !!app.value.current_commit || app.value.source_type === 'raw_compose' || !!status.value?.state && status.value.state !== 'undeployed'
})

// 只发送真正改动过的字段（部分更新语义；null 清空字段发送 ""）。
function buildEditPatch() {
  const cur = app.value
  if (!cur) return {}
  const patch: Record<string, unknown> = {}
  const name = editForm.value.name.trim()
  if (name && name !== cur.name) patch.name = name
  if (cur.source_type === 'image' || cur.source_type === 'raw_compose') {
    if (cur.source_type === 'image') {
      const image = editForm.value.image.trim()
      if (image && image !== (cur.image ?? '')) patch.image = image
    }
    const regVault = editForm.value.registry_vault_id ?? ''
    if (regVault !== (cur.registry_vault_id ?? '')) patch.registry_vault_id = regVault
    const ciRepo = editForm.value.ci_repo.trim()
    if (ciRepo !== (cur.ci_repo ?? '')) patch.ci_repo = ciRepo
    if (editForm.value.auto_deploy !== !!cur.auto_deploy) patch.auto_deploy = editForm.value.auto_deploy
  }
  if (cur.source_type === 'git') {
    const repoUrl = editForm.value.repo_url.trim()
    if (repoUrl !== (cur.repo_url ?? '')) patch.repo_url = repoUrl
    const branch = editForm.value.branch.trim()
    if (branch !== (cur.branch ?? '')) patch.branch = branch
    const authVault = editForm.value.auth_vault_id ?? ''
    if (authVault !== (cur.auth_vault_id ?? '')) patch.auth_vault_id = authVault
    if (editForm.value.build_type !== (cur.build_type || 'dockerfile')) patch.build_type = editForm.value.build_type
    const dockerfile = editForm.value.dockerfile.trim()
    if (dockerfile !== (cur.dockerfile ?? '')) patch.dockerfile = dockerfile
    const buildContext = editForm.value.build_context.trim()
    if (buildContext !== (cur.build_context ?? '')) patch.build_context = buildContext
    const timeout = Number(editForm.value.build_timeout_sec) || 900
    if (timeout !== (cur.build_timeout_sec || 900)) patch.build_timeout_sec = timeout
    if (editForm.value.auto_deploy !== !!cur.auto_deploy) patch.auto_deploy = editForm.value.auto_deploy
    const watchPaths = editForm.value.watch_paths.map((p) => p.trim()).filter((p) => p.length > 0)
    if (JSON.stringify(watchPaths) !== JSON.stringify(cur.watch_paths ?? [])) patch.watch_paths = watchPaths
  }
  if (cur.source_type === 'template') {
    const fields = editTemplateFields.value
    if (fields.length > 0) {
      // 目录字段全量提交（服务端整体替换），只有真改过才提交，避免每次保存
      // 都写一遍相同参数。目录外的旧键会随整体替换一起消失——模板渲染只读
      // 目录字段（缺失的回落 catalog 默认值），不影响 config.yaml 生成。
      const next: Record<string, string> = {}
      for (const f of fields) next[f.key] = (editForm.value.template_params[f.key] ?? '').trim()
      const prev = cur.template_params ?? {}
      if (fields.some((f) => next[f.key] !== (prev[f.key] ?? '').trim())) {
        patch.template_params = next
      }
    } else {
      // 目录还没拉回来时退化为按现有键比较，保证改了值也能保存生效。
      const prev = cur.template_params ?? {}
      const next: Record<string, string> = {}
      for (const [k, v] of Object.entries(editForm.value.template_params)) next[k] = (v ?? '').trim()
      if (Object.keys(next).some((k) => next[k] !== (prev[k] ?? '').trim())) {
        patch.template_params = next
      }
    }
  }
  const isComposeEdit =
    cur.source_type === 'raw_compose' || (cur.source_type === 'git' && editForm.value.build_type === 'compose')
  if (!isComposeEdit) {
    const health = editForm.value.healthcheck_url.trim()
    if (health !== (cur.healthcheck_url ?? '')) patch.healthcheck_url = health
    const ports = editForm.value.ports
      .filter((p) => (p.host ?? 0) > 0 && (p.container ?? 0) > 0)
      .map((p) => ({ host: Number(p.host), container: Number(p.container), bind_scope: p.bind_scope }))
    const curPorts = (cur.ports ?? []).map((p) => ({
      host: p.host,
      container: p.container,
      bind_scope: p.bind_scope === 'mesh' ? 'mesh' : 'public',
    }))
    if (JSON.stringify(ports) !== JSON.stringify(curPorts)) patch.ports = ports
    const volumes = editForm.value.volumes_text
      .split('\n')
      .map((l) => l.trim())
      .filter((l) => l.length > 0)
    if (JSON.stringify(volumes) !== JSON.stringify(cur.volumes ?? [])) patch.volumes = volumes
  }
  return patch
}

async function saveEdit(redeploy: boolean) {
  if (app.value?.source_type === 'git' && !editForm.value.repo_url.trim()) {
    message.warning('Git 仓库地址不能为空')
    return
  }
  if (app.value?.source_type === 'image' && !editForm.value.image.trim()) {
    message.warning('镜像地址不能为空')
    return
  }
  const isComposeEdit =
    app.value?.source_type === 'raw_compose' || (app.value?.source_type === 'git' && editForm.value.build_type === 'compose')
  if (!isComposeEdit) {
    // 端口行填写不完整（只填了 host 或 container）时提示，避免静默丢弃或被无改动短路。
    const incomplete = editForm.value.ports.some((p) => ((p.host ?? 0) > 0) !== ((p.container ?? 0) > 0))
    if (incomplete) {
      message.warning('端口映射需同时填写宿主机端口与容器端口')
      return
    }
  }
  const patch = buildEditPatch()
  if (Object.keys(patch).length === 0) {
    if (redeploy) await doDeploy()
    else message.info('没有改动需要保存')
    showEdit.value = false
    return
  }
  savingEdit.value = true
  try {
    await updateApp(appId.value, patch)
    message.success(redeploy ? '配置已保存，正在重新部署…' : '配置已保存')
    showEdit.value = false
    await loadApp()
    if (redeploy) await doDeploy()
  } catch (e: any) {
    message.error(e.message || '保存失败')
  } finally {
    savingEdit.value = false
  }
}

// ---- 环境变量编辑 ----
// 行式编辑器，保留插入顺序；key 为空的行忽略。Vault 引用
// （{{ vault:<id>:<key> }}）按原文编辑，部署时由服务端解析。
const envRows = ref<{ key: string; value: string }[]>([])
const savingEnv = ref(false)

// 值首尾成对的引号来自 .env 风格粘贴（KEY="value"），并不属于值本身；
// 服务端探测 .env.example / Dockerfile ENV 时同样会剥掉，这里保持同一口径。
// 无引号时原样返回，避免顺带改动值两侧的空格。
function stripEnvQuotes(value: string): string {
  const raw = value ?? ''
  const v = raw.trim()
  if (v.length < 2) return raw
  const q = v[0]
  return (q === '"' || q === "'") && v[v.length - 1] === q ? v.slice(1, -1) : raw
}

function syncEnvRows() {
  envRows.value = Object.entries(app.value?.env_vars ?? {}).map(([key, value]) => ({
    key,
    value: stripEnvQuotes(value),
  }))
}

function addEnvRow() {
  envRows.value.push({ key: '', value: '' })
}

function removeEnvRow(idx: number) {
  envRows.value.splice(idx, 1)
}

function collectEnvVars(): Record<string, string> {
  const out: Record<string, string> = {}
  for (const row of envRows.value) {
    const k = row.key.trim()
    if (!k) continue
    out[k] = row.value
  }
  return out
}

async function saveEnv(redeploy: boolean) {
  const vars = collectEnvVars()
  for (const [k, v] of Object.entries(vars)) {
    if (!v.trim()) {
      message.warning(`环境变量「${k}」的值不能为空`)
      return
    }
  }
  savingEnv.value = true
  try {
    await updateApp(appId.value, { env_vars: vars })
    message.success(redeploy ? '环境变量已保存，正在重新部署…' : '环境变量已保存')
    await loadApp()
    if (redeploy) await doDeploy()
  } catch (e: any) {
    message.error(e.message || '保存失败')
  } finally {
    savingEnv.value = false
  }
}

async function loadStatus() {
  try {
    status.value = await getAppStatus(appId.value)
  } catch {
    status.value = null
  } finally {
    statusLoaded.value = true
  }
}

// 部署历史有轮询、页面切换、点击部署后刷新等多个并发来源，响应乱序时
// 以最后发起的请求为准——否则切回页签的旧请求晚到，会把刚触发部署的
// 新记录整列表覆盖回去，表现为“点了重新部署却没有新记录”。
let deploymentsReqSeq = 0

async function loadDeployments(silent = false) {
  const seq = ++deploymentsReqSeq
  // 后台轮询用 silent：2 秒一次的自动刷新若每次都点亮表格 loading，
  // 遮罩会不停闪，正在看日志/找记录时非常干扰。
  if (!silent) loading.value = true
  try {
    const res = await listDeployments(appId.value, (page.value - 1) * pageSize.value, pageSize.value)
    if (seq !== deploymentsReqSeq) return
    deployments.value = res.data
    total.value = res.total
  } catch (e: any) {
    if (seq !== deploymentsReqSeq) return
    // 静默轮询失败不弹提示：否则后端短暂不可用时每 2 秒刷一个错误弹窗。
    if (!silent) message.error(e.message || '获取部署历史失败')
  } finally {
    if (seq === deploymentsReqSeq) loading.value = false
  }
}

async function refreshAll() {
  await Promise.all([
    loadApp(), loadStatus(), loadDeployments(), loadTriggerEvents(), loadVaults(),
    loadVolumeBackups(), loadS3Targets(), loadAppBackupJobs(), refreshNewestDeployment(),
  ])
}

// 换页与改每页条数都显式重新请求：改条数会把页码重置为 1，若只靠
// watch(page) 兜底，用户本来就在第 1 页时不会触发任何请求，表格会
// 停留在旧页大小的那一页数据上。
function changeDeployPage(p: number) {
  if (p === page.value) return
  page.value = p
  loadDeployments()
}

function changeDeployPageSize(size: number) {
  if (size === pageSize.value) return
  pageSize.value = size
  page.value = 1
  loadDeployments()
}

function reloadDeployments() {
  loadDeployments()
  refreshNewestDeployment()
  // 手动刷新的同时给已停表（超过有界窗口）的轮询续一次期。
  if (hasActiveDeployments.value) startDeployPolling()
}

const cancellingDeploy = ref(false)

async function doDeploy(force = false) {
  acting.value = true
  try {
    const dep = await deployApp(appId.value, force)
    // 记下本页会话内发起的任务：它随后若失败为“未安装 Docker”，
    // 下面 watch(newestDeployment) 会自动弹出安装提醒。
    if (dep?.id) seenActiveDepIds.add(dep.id)
    message.success(force ? '已终止当前任务并重新启动部署' : '已开始部署')
    // 从受理那一刻起就盯着这批记录，直到列表里没有非终态行为止。
    // 不能等 status.deploying：前置检查类失败 1 秒内就落终态，
    // 5 秒的状态轮询很可能一次都没看到“部署中”。
    if (dep?.id) startDeployPolling()
    if (page.value !== 1) {
      // 新记录永远落在第 1 页顶部，翻着旧页时先切回第 1 页再拉取
      page.value = 1
      await Promise.all([loadStatus(), loadDeployments(), refreshNewestDeployment()])
    } else {
      // 接口返回的 queued 记录就是事实：先插到列表顶部立即可见，
      // 后续刷新再以服务端结果对齐（即使刷新失败也不至于“看不到记录”）。
      if (dep?.id && !deployments.value.some((d) => d.id === dep.id)) {
        deployments.value = [dep, ...deployments.value]
        total.value += 1
      }
      await Promise.all([loadStatus(), loadDeployments(), refreshNewestDeployment()])
    }
  } catch (e: any) {
    const alreadyRunning = e?.status === 409 && /already running/i.test(String(e?.message ?? ''))
    message.error(
      alreadyRunning
        ? '当前已有部署任务正在执行，请稍候刷新状态，或再次点击「重新部署」强制替换'
        : e.message || '触发部署失败',
    )
    if (alreadyRunning) loadStatus()
  } finally {
    acting.value = false
  }
}

// 升级：与 doDeploy 同一套受理/轮询/插队流程，区别是后端先拉取最新镜像
// 再走正常部署。部署进行中时按钮禁用（无 force 语义），在途冲突只报 409。
async function doUpgrade() {
  acting.value = true
  try {
    const dep = await upgradeApp(appId.value)
    if (dep?.id) seenActiveDepIds.add(dep.id)
    message.success('已开始升级：先拉取最新镜像，再重新部署')
    if (dep?.id) startDeployPolling()
    if (page.value !== 1) {
      page.value = 1
      await Promise.all([loadStatus(), loadDeployments(), refreshNewestDeployment()])
    } else {
      if (dep?.id && !deployments.value.some((d) => d.id === dep.id)) {
        deployments.value = [dep, ...deployments.value]
        total.value += 1
      }
      await Promise.all([loadStatus(), loadDeployments(), refreshNewestDeployment()])
    }
  } catch (e: any) {
    const alreadyRunning = e?.status === 409 && /already running/i.test(String(e?.message ?? ''))
    message.error(
      alreadyRunning
        ? '当前已有部署任务正在执行，请稍候再试'
        : e.message || '触发升级失败',
    )
    if (alreadyRunning) loadStatus()
  } finally {
    acting.value = false
  }
}

async function doCancelDeploy() {
  cancellingDeploy.value = true
  try {
    const res = await cancelDeployment(appId.value)
    message.success(res.message || '部署任务已终止')
    await Promise.all([loadStatus(), loadDeployments()])
  } catch (e: any) {
    message.error(e.message || '终止部署失败')
  } finally {
    cancellingDeploy.value = false
  }
}

// ---- 未安装 Docker 时的安装提醒 ----
// 后端部署前置检查的失败文案是固定字符串（见 deploy.go
// classifyDockerPreflight），部署记录本身没有 error_code 字段，
// 前端只能以该文案识别“未安装 Docker”类失败；改动后端文案时
// 必须同步 DOCKER_MISSING_MARK。
const DOCKER_MISSING_MARK = '未安装 Docker'

// 最新一条部署记录：单独拉取第 1 页第 1 条，不依赖部署历史页签
// 的当前页码——否则用户翻到第 2 页时横幅与自动提醒都会失效。
const newestDeployment = ref<Deployment | null>(null)
async function refreshNewestDeployment() {
  try {
    const res = await listDeployments(appId.value, 0, 1)
    newestDeployment.value = res.data[0] ?? null
  } catch {
    // 提醒只是 best-effort：拉取失败时横幅/弹窗不出现，
    // 部署历史页签本身仍是事实来源。
  }
}
const dockerMissingFailed = computed(() =>
  newestDeployment.value?.status === 'failed' &&
  (newestDeployment.value.error ?? '').includes(DOCKER_MISSING_MARK),
)

// 首部署失败（无容器 + current_commit 为空 + 最新记录 failed）在服务端口径里
// 与「从未部署」完全相同。这里把它升格成独立展示态，否则用户看到的是
// 「未部署」配一个「部署」按钮，完全看不出上一次已经跑过并失败了。
const displayState = computed(() => {
  const st = status.value
  if (!st) return undefined
  if (st.state !== 'undeployed') return st.state
  return newestDeployment.value?.status === 'failed' ? 'deploy_failed' : st.state
})

// ---- 部署进行中的自动刷新 ----
// 部署历史过去只在 status.deploying 为真时刷新，而前置检查类失败
// （未安装 Docker、Agent 离线）在 1 秒内就落终态：5 秒一次的状态轮询
// 很可能一次都没看到“部署中”，列表里的新记录就永远停在“排队”，
// 用户只能手动切页签才能看到结果。这里改为以列表/最新记录里是否存在
// 非终态行为依据，2 秒一次小步刷新，全部落终态后自动停表。
const ACTIVE_DEPLOY_STATUSES = new Set(['queued', 'building', 'deploying'])
const isActiveDep = (d: Deployment) => ACTIVE_DEPLOY_STATUSES.has(d.status)

const activeDeploymentCount = computed(() => deployments.value.filter(isActiveDep).length)
const hasActiveDeployments = computed(
  () => deployments.value.some(isActiveDep) || (!!newestDeployment.value && isActiveDep(newestDeployment.value)),
)

let deployPollTimer: ReturnType<typeof setInterval> | null = null
// 有界窗口：留下一条永远停在 building 的脏记录时，不能 2 秒一次轮询到天荒地老。
// 单次部署超时是 15 分钟，30 分钟足够覆盖排队 + 构建 + 发布。
const DEPLOY_POLL_MAX_MS = 30 * 60_000
let deployPollDeadline = 0

function stopDeployPolling() {
  if (deployPollTimer) {
    clearInterval(deployPollTimer)
    deployPollTimer = null
  }
}

function startDeployPolling() {
  // 每次触发部署都给窗口续期（可能已有一个因旧记录在跑的表）。
  deployPollDeadline = Date.now() + DEPLOY_POLL_MAX_MS
  if (deployPollTimer) return
  deployPollTimer = setInterval(async () => {
    if (route.name !== 'app-detail') return
    if (Date.now() > deployPollDeadline) {
      stopDeployPolling()
      return
    }
    await Promise.all([loadDeployments(true), refreshNewestDeployment(), refreshLogDeployment()])
    if (!hasActiveDeployments.value) stopDeployPolling()
  }, 2000)
}

watch(hasActiveDeployments, (active) => {
  if (active) startDeployPolling()
  else stopDeployPolling()
})

// 本页会话内发起、随后失败为未安装 Docker 的任务才自动弹窗：
// 直接打开详情页时历史里已有的旧失败只由横幅提示，不自动打扰。
const seenActiveDepIds = new Set<string>()
const promptedDepIds = new Set<string>()
const showDockerInstallPrompt = ref(false)
const installingDocker = ref(false)
const dockerInstallOutput = ref('')
const dockerInstallDone = ref<'success' | 'failed' | null>(null)
const dockerLogRef = ref<HTMLPreElement | null>(null)
// 安装源可选：境外主机走国内镜像只会连续超时，境内主机又常连不上官方脚本。
// 默认 auto 按主机登记的地理位置选路（国内走镜像、国外走官方），失败后用户
// 可直接换源重试。
const dockerInstallSource = ref<DockerInstallSource>('auto')
const dockerInstallSourceOptions = [
  { label: '自动（国内走镜像，国外走官方）', value: 'auto' },
  { label: '官方源 get.docker.com（境外主机推荐）', value: 'official' },
  { label: '国内镜像源（阿里云 / 华为云 / 清华）', value: 'mirror' },
]
const dockerInstallSourceLabel = computed(
  () => dockerInstallSourceOptions.find((o) => o.value === dockerInstallSource.value)?.label ?? '自动',
)
// 安装输出是一次性整段追加的，追加后跟到日志底部，否则用户看到的是
// 几分钟前的开头几行，还得自己往下滚。
watch(dockerInstallOutput, async () => {
  await nextTick()
  const el = dockerLogRef.value
  if (el) el.scrollTop = el.scrollHeight
})
watch(newestDeployment, (dep) => {
  if (
    !dep || dep.status !== 'failed' ||
    !(dep.error ?? '').includes(DOCKER_MISSING_MARK) ||
    !seenActiveDepIds.has(dep.id) || promptedDepIds.has(dep.id) ||
    !canWrite.value || showDockerInstallPrompt.value ||
    // 页签缓存实例在切走后仍会收到数据刷新：只给当前正在看的
    // 应用弹窗，别给后台页签的应用弹。
    !app.value || String(route.params.id ?? '') !== app.value.id
  ) return
  promptedDepIds.add(dep.id)
  openDockerInstallPrompt()
})
function openDockerInstallPrompt() {
  if (installingDocker.value) return
  dockerInstallDone.value = null
  dockerInstallOutput.value = ''
  showDockerInstallPrompt.value = true
}
function closeDockerInstallPrompt() {
  showDockerInstallPrompt.value = false
}
async function startInstallDockerFromPrompt() {
  // 同一台主机并发跑两个安装脚本会互相覆盖 apt/yum 源文件：连点、或
  // 「安装」与「重新安装」两个按钮同时可点时都必须被挡掉。
  if (!app.value || installingDocker.value) return
  installingDocker.value = true
  dockerInstallDone.value = null
  dockerInstallOutput.value = `>>> 正在下发服务端内置的 Docker 一键安装脚本（安装源：${dockerInstallSourceLabel.value}）...\n`
  try {
    const res = await installDocker(app.value.host_id, dockerInstallSource.value)
    if (res.ok) {
      dockerInstallDone.value = 'success'
      dockerInstallOutput.value += '\n>>> 安装执行完成！\n' + (res.stdout || '')
      message.success('Docker 安装完成')
    } else {
      dockerInstallDone.value = 'failed'
      dockerInstallOutput.value += '\n>>> 执行异常 (Exit code ' + res.exit_code + '):\n' + (res.stderr || res.stdout || '')
      message.error('Docker 安装未成功，请检查输出日志')
    }
  } catch (e: any) {
    dockerInstallDone.value = 'failed'
    dockerInstallOutput.value += '\n>>> 安装请求失败: ' + (e.message || e)
    message.error('安装请求失败: ' + e.message)
  } finally {
    installingDocker.value = false
  }
}
function redeployAfterDockerInstall() {
  showDockerInstallPrompt.value = false
  doDeploy(false)
}

async function doRollback(dep?: Deployment) {
  acting.value = true
  try {
    await rollbackApp(appId.value, dep?.id)
    const verLabel = dep?.commit_hash || dep?.image_ref || ''
    message.success(dep ? (verLabel ? `正在回滚到 ${verLabel}` : '正在恢复历史版本') : '正在回滚到上一版本')
    await Promise.all([loadStatus(), loadDeployments()])
  } catch (e: any) {
    message.error(e.message || '回滚失败')
  } finally {
    acting.value = false
  }
}

// ---- 数据卷备份与恢复 ----
// 备份把卷数据目录打成 tar.gz 后直传页内选定的 S3 存储目标（Dokploy 式：
// 目标先在「快照备份 → S3 存储」配好，备份时在本页选一个；目标列表走
// 快照模块的 s3-targets 接口，密钥已由服务端脱敏）。元数据在服务端；
// 下载由服务端 302 到短期 S3 预签名 URL。恢复语义：下载并校验
// SHA256 → 自动停机 → 安全副本 → 解压覆盖 → 重启容器（stop 失败则中止，绝不在线
// 覆盖运行中的数据）。
const volumeBackups = ref<VolumeArchive[]>([])
const volumeBackupTotal = ref(0)
const volumePage = ref(1)
const volumePageSize = ref(10)
const discoveredVolumes = ref<DiscoveredVolume[]>([])
// 归档列表接口附带：运行时挂载卷发现失败的原因（不影响归档列表本身）
const volumeDiscoveryError = ref('')
// 备份位置选项（NSelect 空值约定 §8.3.1：未选 = null，不用 ''）。
const s3Targets = ref<S3Target[]>([])
const selectedBackupTargetId = ref<string | null>('local')
const backupConsistencyMode = ref<'online' | 'pause' | 'stop'>('online')
const volBackupNote = ref('')
const selectedVolumeSpecs = ref<string[]>([])
const backingVolumes = ref(false)
const uploadingRestore = ref(false)
const restoringArchive = ref('')
const volumeListLoading = ref(false)
// 备份/恢复都是 202 受理的异步 agent 任务，没有推送通道，只能轮询归档列表。
// 备份的 running 记录可能晚于 202 几百毫秒才落库、恢复只在终态回写归档，因此
// 用一个有界轮询窗口覆盖「已受理但记录尚未反映」的空窗，而不是只看 running。
const volumePollUntil = ref(0)
// 等待终态的归档集合（上传恢复一次会产生 N 条记录；归档恢复恒为 1 条），
// restoreBaselines 记录受理时各归档的 last_restore_at，变化即该条已落终态。
const restoringArchiveIDs = ref<string[]>([])
const restoreBaselines = ref<Record<string, string>>({})

// 恢复弹窗控制（支持整应用快照选择性恢复与纯净回滚选项）
const showRestoreModal = ref(false)
const restoreTargetArchive = ref<VolumeArchive | null>(null)
const restoreCleanOption = ref(true)
const restoreSelectedVolumes = ref<string[]>([])

// 手动备份弹窗控制
const showSnapshotModal = ref(false)
const snapshotAllVolumes = ref(true)

function openSnapshotModal() {
  snapshotAllVolumes.value = true
  selectedVolumeSpecs.value = []
  volBackupNote.value = ''
  backupConsistencyMode.value = 'online'
  if (selectedBackupTargetId.value == null) {
    const def = s3Targets.value.find((t) => t.is_default)
    selectedBackupTargetId.value = def ? def.id : 'local'
  }
  showSnapshotModal.value = true
}

// 离线上传恢复弹窗控制
const showUploadRestoreModal = ref(false)

function openUploadRestoreModal() {
  scanFileList.value = []
  scanRows.value = []
  restoreConfirming.value = false
  showUploadRestoreModal.value = true
}

interface ParsedVolume {
  spec: string
  src: string
  dst: string
  mode: string
  bind: boolean
  // 宿主路径形态：目录 / 单文件（如 clewdr.toml 这类配置挂载）/ 未探测
  kind: 'dir' | 'file' | ''
  service?: string
}

const isCompose = computed(() => {
  const a = app.value
  if (!a) return false
  if (a.source_type === 'raw_compose') return true
  if (a.source_type === 'git' && (a.build_type ?? '').toLowerCase() === 'compose') return true
  return false
})

// 与后端 parseVolumeSpec 同规则解析展示：Windows 盘符（C:\data:/data）不切开。
// 优先使用后端动态发现的卷清单（Compose 服务卷与单容器卷），未探测到时回落静态 volumes 声明。
const parsedVolumes = computed<ParsedVolume[]>(() => {
  if (discoveredVolumes.value.length > 0) {
    return discoveredVolumes.value.map((v) => ({
      spec: v.volume_spec,
      src: v.host_path,
      dst: v.container_path,
      mode: v.read_only ? 'ro' : '',
      bind: v.volume_type === 'bind',
      kind: v.source_kind === 'dir' || v.source_kind === 'file' ? v.source_kind : '',
      service: v.service,
    }))
  }
  const out: ParsedVolume[] = []
  for (const spec of app.value?.volumes ?? []) {
    const parts = spec.split(':')
    const hasMode = parts.length >= 3 && (parts[parts.length - 1] === 'ro' || parts[parts.length - 1] === 'rw')
    const mode = hasMode ? parts[parts.length - 1] : ''
    // 先摘掉 ro/rw 再取容器路径，否则 "/opt/data:/data:ro" 的 dst 会渲染成 "ro"。
    const body = hasMode ? parts.slice(0, -1) : parts
    const dst = body.length >= 2 ? body[body.length - 1] : ''
    const src = body.slice(0, Math.max(body.length - 1, 1)).join(':')
    if (!src || !dst.startsWith('/')) continue
    out.push({ spec, src, dst, mode, kind: '', bind: src.startsWith('/') || /^[A-Za-z]:[\\/]/.test(src) })
  }
  return out
})

const backupTargetOptions = computed(() => {
  const opts: { label: string; value: string }[] = [
    { label: '受管主机本地存储 (/var/backups)', value: 'local' },
  ]
  const def = s3Targets.value.find((t) => t.is_default)
  if (def) {
    opts.push({ label: `默认 S3 目标: ${def.name} (${def.bucket})`, value: def.id })
  }
  for (const t of s3Targets.value) {
    if (def && t.id === def.id) continue
    opts.push({ label: `S3 目标: ${t.name} (${t.bucket})`, value: t.id })
  }
  return opts
})

const consistencyOptions = [
  { label: '在线快照（无业务停顿）', value: 'online' },
  { label: '写暂停（秒级挂起，完成后恢复）', value: 'pause' },
  { label: '停机冷备（停机打包后启动，强一致）', value: 'stop' },
]

// 备份位置选项只在首屏与页签切回时拉一次，不跟归档 5 秒轮询走。
async function loadS3Targets() {
  try {
    const list = await listS3Targets()
    s3Targets.value = list
    if (selectedBackupTargetId.value && selectedBackupTargetId.value !== 'local' && !list.some((t) => t.id === selectedBackupTargetId.value)) {
      selectedBackupTargetId.value = 'local'
    }
    if (selectedBackupTargetId.value == null) {
      const def = list.find((t) => t.is_default)
      selectedBackupTargetId.value = def ? def.id : 'local'
    }
  } catch {
    if (selectedBackupTargetId.value == null) {
      selectedBackupTargetId.value = 'local'
    }
  }
}

// ---- 本应用的备份任务（快照 app_volume 任务，详情页直接管理）----
// 任务定义与调度归快照模块，详情页只做本应用任务的 CRUD 与触发；
// 执行与归档仍走应用引擎，运行记录见下方「备份归档」与任务行的
// 最近执行/上次错误——两者合起来就是本页的备份日志（逐行 tar/上传
// 输出服务端不落盘，不在日志范围内）。
const appBackupJobs = ref<BackupJob[]>([])
const backupJobsLoading = ref(false)
const showJobModal = ref(false)
const editingJobId = ref<string | null>(null)
const savingJob = ref(false)
const runningJobId = ref('')
const deletingJobId = ref('')
let refreshJobsTimer: ReturnType<typeof setTimeout> | null = null
const togglingJobId = ref('')
let appBackupJobsReqSeq = 0
const jobForm = reactive({
  name: '',
  // 挂载卷多选（'ALL' 哨兵 = 整应用全部卷，与后端 snapshots.AppVolumeTargetAll 对应）。
  targets: [] as string[],
  allVolumes: true,
  storage_target: 'default',
  cron: '0 3 * * *',
  retention: 7,
  enabled: true,
})

// 解析任务的挂载卷选择：ALL = 全部；否则逗号清单（兼容历史单卷任务）。
function jobTargetToSelection(target: string): { all: boolean; specs: string[] } {
  if (target === 'ALL') return { all: true, specs: [] }
  return { all: false, specs: target ? target.split(',').filter(Boolean) : [] }
}

// 任务「目标卷」的提交值：勾选「全部」或选中了全部选项时归一为 ALL（整应用
// 任务会跟随后续新增的挂载卷），否则提交逗号拼接的多选清单（与后端契约一致）。
function jobFormTarget(): string {
  if (jobForm.allVolumes ||
      (jobForm.targets.length > 0 && jobForm.targets.length === parsedVolumes.value.length)) {
    return 'ALL'
  }
  return jobForm.targets.join(',')
}

// 任务表「目标卷」文案：ALL → 全部；多选 → N 个卷（悬停看原始清单）。
function appVolumeTargetLabel(target: string): string {
  if (target === 'ALL') return '全部挂载卷'
  if (target.includes(',')) return `${target.split(',').length} 个挂载卷`
  return target
}

const appBackupJobsSorted = computed(() =>
  [...appBackupJobs.value].sort((a, b) => (b.created_at || '').localeCompare(a.created_at || '')),
)

// 备份位置选项与详情页手动备份共用同一套 S3 目标（app_volume 仅支持 S3，
// 不提供「本地主机」；默认目标不存在时只列具体目标）。
const jobStorageOptions = computed(() => {
  const opts: { label: string; value: string }[] = []
  const def = s3Targets.value.find((t) => t.is_default)
  if (def) opts.push({ label: `默认 S3 目标 (${def.name} - ${def.bucket})`, value: 'default' })
  for (const t of s3Targets.value) opts.push({ label: `S3: ${t.name} (${t.bucket})`, value: t.id })
  return opts
})

function jobStorageLabel(job: BackupJob): string {
  const st = job.storage_target
  if (!st || st === 'default') {
    const def = s3Targets.value.find((t) => t.is_default)
    return def ? `S3: ${def.name}` : '未配置默认 S3'
  }
  const target = s3Targets.value.find((t) => t.id === st)
  return target ? `S3: ${target.name}` : 'S3 (未知)'
}

function clearRefreshJobsTimer() {
  if (refreshJobsTimer) {
    clearTimeout(refreshJobsTimer)
    refreshJobsTimer = null
  }
}

async function loadAppBackupJobs(silent = true) {
  const seq = ++appBackupJobsReqSeq
  try {
    const all = await listBackupJobs()
    if (seq !== appBackupJobsReqSeq) return
    appBackupJobs.value = all.filter((j) => j.kind === 'app_volume' && j.app_id === appId.value)
  } catch (e: any) {
    // 任务列表失败不弹错：归档与手动备份不受影响；手动刷新仍给出反馈。
    if (!silent && seq === appBackupJobsReqSeq) message.error(e.message || '获取备份任务失败')
  }
}

async function refreshBackupJobs() {
  backupJobsLoading.value = true
  try {
    await loadAppBackupJobs(false)
  } finally {
    backupJobsLoading.value = false
  }
}

function openJobModal(job?: BackupJob) {
  if (job) {
    editingJobId.value = job.id
    jobForm.name = job.name
    const sel = jobTargetToSelection(job.target)
    jobForm.targets = sel.specs
    jobForm.allVolumes = sel.all
    jobForm.storage_target = job.storage_target || 'default'
    jobForm.cron = job.schedule?.cron ?? ''
    jobForm.retention = job.retention || 7
    jobForm.enabled = job.enabled
  } else {
    editingJobId.value = null
    jobForm.name = app.value ? `${app.value.name} 数据卷备份` : ''
    // 新建计划默认整应用全部卷：定时计划的常规口径，后续新增卷自动纳入。
    jobForm.targets = []
    jobForm.allVolumes = true
    const def = s3Targets.value.find((t) => t.is_default)
    jobForm.storage_target = def ? 'default' : (s3Targets.value[0]?.id ?? 'default')
    jobForm.cron = '0 3 * * *'
    jobForm.retention = 7
    jobForm.enabled = true
  }
  showJobModal.value = true
}

async function submitJob() {
  if (!canWrite.value || volumeBusy.value || deploying.value) return
  if (!jobForm.name.trim()) {
    message.warning('请填写任务名称')
    return
  }
  if (!jobForm.allVolumes && jobForm.targets.length === 0) {
    message.warning('请选择要备份的挂载卷，或勾选全部挂载卷')
    return
  }
  if (!jobStorageOptions.value.some((o) => o.value === jobForm.storage_target)) {
    message.warning('请先在「快照备份 → S3 存储」中添加存储目标')
    return
  }
  const target = jobFormTarget()
  savingJob.value = true
  try {
    if (editingJobId.value) {
      await updateBackupJob(editingJobId.value, {
        name: jobForm.name.trim(),
        target,
        storage_target: jobForm.storage_target,
        retention: jobForm.retention,
        cron: jobForm.cron.trim(),
        enabled: jobForm.enabled,
      })
      message.success('备份任务已更新')
    } else {
      const req: CreateJobReq = {
        name: jobForm.name.trim(),
        host_id: '',
        kind: 'app_volume',
        app_id: appId.value,
        target,
        storage_target: jobForm.storage_target,
        retention: jobForm.retention,
        cron: jobForm.cron.trim(),
        enabled: jobForm.enabled,
      }
      await createBackupJob(req)
      message.success('备份任务已创建')
    }
    showJobModal.value = false
    await loadAppBackupJobs()
  } catch (e: any) {
    message.error(e.message || '保存备份任务失败')
  } finally {
    savingJob.value = false
  }
}

async function doRunTask(job: BackupJob) {
  if (!canWrite.value || volumeBusy.value || deploying.value) return
  runningJobId.value = job.id
  try {
    await runBackupJob(job.id)
    message.success('备份任务已开始，完成后归档会出现在下方列表')
    // 复用归档轮询的有界窗口：任务运行同样产生 running 归档，窗口内
    // 轮询会同时刷新归档与任务的最近执行。
    volumePollUntil.value = Date.now() + 30 * 60_000
    clearRefreshJobsTimer()
    refreshJobsTimer = setTimeout(() => {
      refreshJobsTimer = null
      if (route.name === 'app-detail') loadAppBackupJobs()
    }, 3000)
  } catch (e: any) {
    message.error(e.message || '触发失败')
  } finally {
    runningJobId.value = ''
  }
}

async function doToggleTask(job: BackupJob) {
  if (!canWrite.value || volumeBusy.value || deploying.value) return
  togglingJobId.value = job.id
  try {
    await updateBackupJob(job.id, { enabled: !job.enabled })
    await loadAppBackupJobs()
  } catch (e: any) {
    message.error(e.message || '切换失败')
  } finally {
    togglingJobId.value = ''
  }
}

async function doDeleteTask(job: BackupJob) {
  if (!canWrite.value || volumeBusy.value || deploying.value) return
  deletingJobId.value = job.id
  try {
    await deleteBackupJob(job.id)
    message.success('备份任务已删除')
    await loadAppBackupJobs()
  } catch (e: any) {
    message.error(e.message || '删除失败')
  } finally {
    deletingJobId.value = ''
  }
}

const backupJobColumns = computed<DataTableColumns<BackupJob>>(() => [
  { title: '任务名称', key: 'name', width: 150, render: (r) => h('span', { style: 'font-weight: 600' }, r.name) },
  {
    title: '目标卷', key: 'target', ellipsis: { tooltip: true },
    render: (r) => h('span', { class: 'mono-font', style: 'font-size: 12px', title: r.target }, appVolumeTargetLabel(r.target)),
  },
  {
    title: '备份位置', key: 'storage_target', width: 160,
    render: (r) => {
      const label = jobStorageLabel(r)
      const warn = label === '未配置默认 S3' || label === 'S3 (未知)'
      return h(NTag, { size: 'small', type: warn ? 'warning' : 'success', bordered: false }, { default: () => label })
    },
  },
  {
    title: '调度', key: 'schedule', width: 120,
    render: (r) => r.schedule?.cron ? h('code', { style: 'font-size: 12px' }, r.schedule.cron) : '仅手动',
  },
  { title: '保留', key: 'retention', width: 70, render: (r) => `${r.retention} 份` },
  {
    title: '启用', key: 'enabled', width: 70,
    render: (r) => canWrite.value
      ? h(NSwitch, { size: 'small', value: r.enabled, loading: togglingJobId.value === r.id, onUpdateValue: () => doToggleTask(r) })
      : h(NTag, { size: 'small', bordered: false, type: r.enabled ? 'success' : 'default' }, { default: () => r.enabled ? '启用' : '停用' }),
  },
  {
    title: '最近执行', key: 'last_run', width: 170,
    render: (r) => {
      if (!r.last_run) return renderVolDash()
      return h(NSpace, { size: 4, align: 'center' }, {
        default: () => [
          h('span', { class: 'mono-font', style: 'font-size: 12px' }, formatTime(r.last_run)),
          r.last_error ? h(NTag, { size: 'tiny', type: 'error', bordered: false }, { default: () => '失败' }) : null,
        ],
      })
    },
  },
  {
    title: '上次错误', key: 'last_error', ellipsis: { tooltip: true },
    render: (r) => r.last_error ? h('span', { style: 'font-size: 12px' }, r.last_error) : renderVolDash(),
  },
  {
    title: '操作', key: 'actions', width: 210, fixed: 'right',
    render: (r) => canWrite.value
      ? h(NSpace, { size: 6 }, {
        default: () => [
          h(NButton, {
            size: 'tiny', secondary: true, type: 'primary', loading: runningJobId.value === r.id,
            disabled: volumeBusy.value && runningJobId.value !== r.id,
            onClick: () => doRunTask(r),
          }, { default: () => '立即备份' }),
          h(NButton, {
            size: 'tiny',
            disabled: volumeBusy.value || deploying.value,
            onClick: () => openJobModal(r),
          }, { default: () => '编辑' }),
          h(NPopconfirm, { onPositiveClick: () => doDeleteTask(r) }, {
            trigger: () => h(NButton, {
              size: 'tiny', secondary: true, type: 'error',
              loading: deletingJobId.value === r.id,
              disabled: volumeBusy.value || deploying.value,
            }, { default: () => '删除' }),
            default: () => `确定删除备份任务「${r.name}」？`,
          }),
        ],
      })
      : renderVolDash(),
  },
])

let volumeBackupsReqSeq = 0

function clearVolumeRestoreState() {
  restoringArchiveIDs.value = []
  restoreBaselines.value = {}
}

function expireVolumePollWindow() {
  if (volumeBackupRunning.value) return
  if (Date.now() >= volumePollUntil.value) {
    clearVolumeRestoreState()
    volumePollUntil.value = 0
  }
}

async function loadVolumeBackups(silent = false) {
  const seq = ++volumeBackupsReqSeq
  if (!silent) volumeListLoading.value = true
  // 不依赖 app.value：首屏 refreshAll 与 loadApp 并行，应用详情尚未返回时
  // 归档列表同样可以加载（只需路由里的 appId）。
  try {
    const res = await listVolumeBackups(appId.value, {
      offset: (volumePage.value - 1) * volumePageSize.value,
      page_size: volumePageSize.value,
    })
    if (seq !== volumeBackupsReqSeq) return
    if (res.volumes) {
      discoveredVolumes.value = res.volumes
    }
    // 发现失败不能静默退化成「无挂载卷」：就地展示原因，避免用户误以为
    // 候选卷为空或卷不在白名单（AGENTS.md §3.7 离线导入）。
    volumeDiscoveryError.value = res.volumes_error || ''
    if (res.total > 0 && res.data.length === 0 && volumePage.value > 1) {
      volumePage.value = Math.max(1, Math.ceil(res.total / volumePageSize.value))
      return loadVolumeBackups(silent)
    }
    volumeBackups.value = res.data
    volumeBackupTotal.value = res.total
    if (volumeBackupRunning.value) {
      // 备份仍在进行：保持轮询。
      volumePollUntil.value = Math.max(volumePollUntil.value, Date.now() + 60_000)
    } else if (restoringArchiveIDs.value.length) {
      // 恢复结束会回写各归档的 last_restore_at；全部变化即停止窗口与按钮 loading。
      // done = 每条都变化；missing = 部分记录不在当前列表（翻页或批量新记录），
      // 全量查一次再判（应用归档上限 100 条，一个请求即可覆盖）。
      const waitState = (list: VolumeArchive[]): 'done' | 'waiting' | 'missing' => {
        let missing = false
        for (const id of restoringArchiveIDs.value) {
          const t = list.find((a) => a.id === id)
          if (!t) {
            missing = true
            continue
          }
          if ((t.last_restore_at || '') === (restoreBaselines.value[id] || '')) return 'waiting'
        }
        return missing ? 'missing' : 'done'
      }
      const state = waitState(volumeBackups.value)
      if (state === 'done') {
        clearVolumeRestoreState()
        volumePollUntil.value = 0
      } else if (state === 'missing') {
        try {
          const all = await listVolumeBackups(appId.value, { offset: 0, page_size: 100 })
          if (seq !== volumeBackupsReqSeq) return
          // 全量列表里也没有 = 归档已被删除（例如他人操作），没有可等待的记录。
          const fullState = waitState(all.data)
          if (fullState === 'done' || fullState === 'missing') {
            clearVolumeRestoreState()
            volumePollUntil.value = 0
          } else {
            expireVolumePollWindow()
          }
        } catch {
          // 查询失败不改变现状，下次轮询再试。
          expireVolumePollWindow()
        }
      } else {
        expireVolumePollWindow()
      }
    } else {
      expireVolumePollWindow()
    }
  } catch (e: any) {
    if (seq === volumeBackupsReqSeq && !silent) message.error(e.message || '获取备份归档失败')
  } finally {
    if (seq === volumeBackupsReqSeq) volumeListLoading.value = false
  }
}

const volumeBackupRunning = computed(() => volumeBackups.value.some((a) => a.status === 'running'))
const volumeBusy = computed(() =>
  volumeBackupRunning.value
  || restoringArchiveIDs.value.length > 0
  || backingVolumes.value
  || uploadingRestore.value
  || !!runningJobId.value,
)

function changeVolumePage(p: number) {
  if (p === volumePage.value) return
  volumePage.value = p
  loadVolumeBackups()
}

function changeVolumePageSize(size: number) {
  if (size === volumePageSize.value) return
  volumePageSize.value = size
  volumePage.value = 1
  loadVolumeBackups()
}

async function refreshVolumeBackups() {
  await loadVolumeBackups()
}

// 时间统一走面板时区（AGENTS.md §8.14 与 DESIGN.md §9.15）；零值时间（0001-01-01）是“还没发生”。
function formatTime(v?: string) {
  if (!v) return '-'
  const d = new Date(v)
  if (Number.isNaN(d.getTime()) || d.getUTCFullYear() < 1970) return '-'
  return fmtDateTime(d)
}

const renderVolDash = () => h('span', { style: 'color: var(--n-text-color-3)' }, '—')

async function copyArchiveSHA(sha: string) {
  const ok = await copyToClipboard(sha)
  ok ? message.success('SHA256 已复制') : message.warning('复制失败，请手动复制')
}

async function doBackupVolumes() {
  if (!canWrite.value || volumeBusy.value || deploying.value) return
  const targetId = selectedBackupTargetId.value || 'local'
  backingVolumes.value = true
  try {
    const note = volBackupNote.value.trim()
    // 手动备份不传 retention：一次性安全副本不做滚动裁剪，保留策略归定时计划。
    const payload: {
      volumes?: string[]
      note?: string
      target_id?: string
      consistency_mode?: 'online' | 'pause' | 'stop'
    } = {
      note,
      target_id: targetId,
      consistency_mode: backupConsistencyMode.value,
    }
    if (!snapshotAllVolumes.value && selectedVolumeSpecs.value.length > 0) {
      payload.volumes = selectedVolumeSpecs.value
    }
    await backupAppVolumes(appId.value, payload)
    volumePollUntil.value = Date.now() + 30 * 60_000
    message.success('快照备份任务已开始，完成后归档会出现在下方列表')
    showSnapshotModal.value = false
    await loadVolumeBackups()
  } catch (e: any) {
    message.error(e.message || '启动备份失败')
  } finally {
    backingVolumes.value = false
  }
}

function openRestoreModal(a: VolumeArchive) {
  restoreTargetArchive.value = a
  restoreCleanOption.value = true
  restoreSelectedVolumes.value = a.volumes && a.volumes.length > 0
    ? a.volumes.map((v) => v.volume_spec)
    : (a.volume_spec && a.volume_spec !== 'ALL' ? [a.volume_spec] : [])
  showRestoreModal.value = true
}

async function doRestoreArchive() {
  const a = restoreTargetArchive.value
  if (!a || !canWrite.value || a.status !== 'success' || volumeBusy.value || deploying.value) return
  restoringArchive.value = a.id
  restoringArchiveIDs.value = [a.id]
  restoreBaselines.value = { [a.id]: a.last_restore_at || '' }
  showRestoreModal.value = false
  try {
    const req: { clean_restore: boolean; volumes?: string[] } = {
      clean_restore: restoreCleanOption.value,
    }
    if (a.volumes && a.volumes.length > 0 && restoreSelectedVolumes.value.length > 0 && restoreSelectedVolumes.value.length < a.volumes.length) {
      req.volumes = restoreSelectedVolumes.value
    }
    const res = await restoreVolumeArchive(appId.value, a.id, req)
    volumePollUntil.value = Date.now() + 30 * 60_000
    message.success(res.message || '恢复任务已开始')
    await loadVolumeBackups()
  } catch (e: any) {
    clearVolumeRestoreState()
    message.error(e.message || '恢复失败')
  } finally {
    restoringArchive.value = ''
  }
}

async function doDeleteArchive(a: VolumeArchive) {
  if (!canWrite.value || volumeBusy.value || a.status === 'running') return
  try {
    await deleteVolumeArchive(appId.value, a.id)
    message.success('归档已删除')
    await loadVolumeBackups()
  } catch (e: any) {
    message.error(e.message || '删除归档失败')
  }
}

function downloadArchive(a: VolumeArchive) {
  // 服务端校验后 302 到短期 S3 预签名 URL，字节从 S3 直达浏览器
  // （JWT 走 ?token=，由 volumeArchiveDownloadUrl 拼好）。
  window.open(volumeArchiveDownloadUrl(appId.value, a.id), '_blank')
}

// ---- 离线备份上传与恢复（两步：上传识别 → 确认恢复）----
// 浏览器到不了被管主机，文件先经面板暂存、再由 Agent 一次性回拉。
// 第一步把文件整批上传，服务端解开 tar 读内容自动识别每份文件该进哪个
// 挂载卷（本系统快照读内嵌 manifest.json，docker cp 裸 tar 按顶层目录与
// 容器路径匹配），识别结果在此过目/改选；第二步确认后服务端一次批量恢
// 复——全部文件校验通过后一次停机、逐卷解包、一次重启，任何一份失败整
// 批取消（不产生部分导入）。SHA256 由服务端在暂存时计算并作为 Agent
// 回拉的硬校验，无需手工填写。NUpload 只做文件选择，真正的上传在点
// 「上传并识别」时整批发起。
const VOLUME_UPLOAD_PAIR_CAP = 10

interface ScanRow {
  key: number
  archiveID: string
  filename: string
  size: number
  sha256: string
  snapshot: boolean
  /** manifest（快照清单命中）| unique（唯一命中）| ambiguous（多候选）| none（未识别） */
  match: 'manifest' | 'unique' | 'ambiguous' | 'none'
  matched: VolumeScanMatch[]
  manifestVolumes: VolumeItemArchive[]
  topDirs: string[]
  /** 已选目标卷（快照行可多选子集，普通行单选）；值为当前应用的挂载卷规格 */
  specs: string[]
}

let scanRowKeySeq = 0

const scanFileList = ref<UploadFileInfo[]>([])
const scanning = ref(false)
const scanRows = ref<ScanRow[]>([])
// 二次确认就地展开在弹窗页脚：破坏性恢复不使用浮层气泡，避免遮挡待核对的文件列表
const restoreConfirming = ref(false)

function closeUploadRestoreModal() {
  restoreConfirming.value = false
  showUploadRestoreModal.value = false
}

// 弹窗被关闭（右上角 ×、遮罩点击）时确认态回退；重新打开由 openUploadRestoreModal 显式复位
watch(showUploadRestoreModal, (open) => {
  if (!open) restoreConfirming.value = false
})

// 确认态期间任何配对数据变化（勾选、改选目标卷、移除文件、重新识别）都必须
// 退回核对步骤：否则「确认的对象」与实际提交给后端的 specs 会不一致，
// 而恢复是清空式覆盖，不能让用户确认 A 却执行 B（DESIGN.md §9.17）。
watch(scanRows, () => {
  restoreConfirming.value = false
}, { deep: true })

function handleScanFileSelect({ onFinish }: UploadCustomRequestOptions) {
  // 只暂存选择，不上传：文件在「上传并识别」时整批发给面板。
  onFinish()
}

function volumeOptions() {
  return parsedVolumes.value
    .filter((v) => v.mode !== 'ro')
    .map((v) => {
      const prefix = v.service ? `[${v.service}] ` : ''
      return {
        label: `${prefix}${v.spec}`,
        value: v.spec,
      }
    })
}

async function doScanUpload() {
  if (!canWrite.value) return
  const files = scanFileList.value.map((f) => f.file).filter(Boolean) as File[]
  if (!files.length) {
    message.warning('请先选择要上传的备份文件（可一次多选）')
    return
  }
  if (files.length > VOLUME_UPLOAD_PAIR_CAP) {
    message.warning(`一次最多上传 ${VOLUME_UPLOAD_PAIR_CAP} 个文件`)
    return
  }
  scanning.value = true
  restoreConfirming.value = false
  try {
    const form = new FormData()
    files.forEach((f) => form.append('file', f))
    const res = await scanVolumeUploads(appId.value, form)
    scanRows.value = res.items.map((it) => ({
      key: ++scanRowKeySeq,
      archiveID: it.archive_id,
      filename: it.filename,
      size: it.size,
      sha256: it.sha256,
      snapshot: it.snapshot,
      match: it.match,
      matched: it.matched || [],
      manifestVolumes: it.manifest_volumes || [],
      topDirs: it.top_dirs || [],
      // 快照/唯一命中的行预选识别结果；多候选与未识别的行留给操作员改选。
      specs: it.match === 'manifest' || it.match === 'unique' ? (it.matched || []).map((m) => m.volume_spec) : [],
    }))
    scanFileList.value = []
    const auto = scanRows.value.filter((r) => r.specs.length > 0).length
    message.success(`已上传 ${res.items.length} 份文件，${auto} 份自动匹配到目标卷；请核对配对后确认恢复`)
  } catch (e: any) {
    message.error(e.message || '上传识别失败')
  } finally {
    scanning.value = false
  }
}

function removeScanRow(idx: number) {
  scanRows.value.splice(idx, 1)
  // 无论是否删空，配对结果都已变化，确认态一律回退（DESIGN.md §9.17）
  restoreConfirming.value = false
}

const scanRowsTotalSize = computed(() => scanRows.value.reduce((sum, r) => sum + (r.size || 0), 0))

// 每份文件至少选了一个有效目标卷，且同一卷未被两份文件同时占用。
// 未配对与卷冲突是两种不同的问题，分别给出可读提示，避免只有一句「未就绪」；
// 卷冲突优先级更高，不能因前面有未配对行就被掩盖。
const scanRowsIssue = computed<'none' | 'unpaired' | 'conflict'>(() => {
  if (!scanRows.value.length) return 'none'
  const seen = new Set<string>()
  let unpaired = false
  for (const r of scanRows.value) {
    if (!r.specs.length || r.specs.some((s) => !s)) {
      unpaired = true
      continue
    }
    for (const s of r.specs) {
      if (seen.has(s)) return 'conflict'
      seen.add(s)
    }
  }
  return unpaired ? 'unpaired' : 'none'
})

const scanRowsReady = computed(() => scanRows.value.length > 0 && scanRowsIssue.value === 'none')

const scanRowsIssueText = computed(() => {
  if (scanRowsIssue.value === 'conflict') return '同一挂载卷被多份文件同时占用，请调整配对后再恢复'
  if (scanRowsIssue.value === 'unpaired') return '仍有文件未选择目标挂载卷，配对完整后才能开始恢复'
  return ''
})

// 置灰原因必须就地可见（DESIGN.md §9.17）：配对问题优先，其次是部署/卷任务占用。
const restoreBlockedReason = computed(() => {
  if (scanRowsIssueText.value) return scanRowsIssueText.value
  if (deploying.value) return '应用正在部署中，请等待部署完成后再恢复'
  if (volumeBusy.value) return '有备份/恢复任务正在进行，请等待完成后再恢复'
  return ''
})

function scanRowMatchTagType(r: ScanRow): 'success' | 'warning' | 'error' | 'info' {
  if (r.match === 'manifest' || r.match === 'unique') return 'success'
  if (r.match === 'ambiguous') return 'warning'
  return 'error'
}

function scanRowMatchText(r: ScanRow): string {
  if (r.match === 'manifest') return `快照 · 内含 ${r.manifestVolumes.length} 个卷`
  if (r.match === 'unique') {
    const reason = r.matched[0]?.reason
    if (reason === 'filename') return '已识别（文件名匹配）'
    if (reason === 'single_candidate') return '已识别（唯一可用卷）'
    return '已识别'
  }
  if (r.match === 'ambiguous') {
    // A lone weak hit (below the unique bar) lands here too: there is only
    // one candidate, but it is unconfirmed, so the copy must not claim
    // "multiple candidates".
    if (r.matched.length === 1) return '识别到 1 个弱匹配候选，请确认选择'
    return '识别到多个候选，请选择'
  }
  return '未能识别，请选择目标卷'
}

async function doCommitRestore() {
  // 守卫不能静默 return：按钮看似可点却毫无反应会让用户误以为恢复已发起。
  if (!canWrite.value) {
    message.warning('当前账号无权执行恢复操作')
    return
  }
  if (volumeBusy.value || deploying.value) {
    message.warning('有备份/恢复或部署任务正在进行，请等待完成后再恢复')
    return
  }
  if (!scanRowsReady.value) {
    message.warning(scanRowsIssueText.value || '请先完成文件与目标挂载卷的配对')
    return
  }
  uploadingRestore.value = true
  try {
    const res = await commitVolumeUploadRestore(
      appId.value,
      scanRows.value.map((r) => ({ archive_id: r.archiveID, specs: r.specs })),
    )
    // 复用恢复轮询：批量记录逐条回写 last_restore_at，全部变化即判定结束。
    restoringArchiveIDs.value = res.archive_ids?.length ? res.archive_ids : [res.archive_id]
    restoreBaselines.value = {}
    volumePollUntil.value = Date.now() + 30 * 60_000
    message.success(res.message || '恢复任务已开始')
    scanRows.value = []
    scanFileList.value = []
    showUploadRestoreModal.value = false
    await loadVolumeBackups()
  } catch (e: any) {
    message.error(e.message || '恢复任务发起失败')
    restoreConfirming.value = false
  } finally {
    uploadingRestore.value = false
  }
}

const volArchiveStatusTag = (s: string) => {
  if (s === 'success') return h(NTag, { size: 'small', type: 'success', bordered: false }, { default: () => '成功' })
  if (s === 'running') return h(NTag, { size: 'small', type: 'info', bordered: false }, { default: () => '备份中' })
  if (s === 'failed') return h(NTag, { size: 'small', type: 'error', bordered: false }, { default: () => '失败' })
  if (s === 'uploaded') return h(NTag, { size: 'small', type: 'info', bordered: false }, { default: () => '已上传' })
  return h(NTag, { size: 'small', type: 'warning', bordered: false }, { default: () => '未知状态' })
}

function formatBytes(b: number) {
  if (b <= 0) return '0 B'
  const k = 1024
  const sizes = ['B', 'KB', 'MB', 'GB', 'TB']
  const i = Math.min(Math.floor(Math.log(b) / Math.log(k)), sizes.length - 1)
  return `${(b / Math.pow(k, i)).toFixed(1)} ${sizes[i]}`
}

const volumeColumns = computed<DataTableColumns<ParsedVolume>>(() => {
  const cols: DataTableColumns<ParsedVolume> = []
  if (parsedVolumes.value.some((v) => !!v.service)) {
    cols.push({
      title: '所属服务', key: 'service', width: 130,
      render: (r) => r.service ? h(NTag, { size: 'small', bordered: false, type: 'info' }, { default: () => r.service }) : renderVolDash(),
    })
  }
  cols.push(
    {
      title: '挂载规格', key: 'spec', ellipsis: { tooltip: true },
      render: (r) => h('span', { class: 'mono-font' }, r.spec),
    },
    {
      title: '类型', key: 'bind', width: 120,
      render: (r) => h(
        NTag,
        { size: 'small', bordered: false, type: r.bind ? 'info' : 'success' },
        {
          default: () => {
            if (!r.bind) return 'Docker 具名卷'
            // bind 源可能是单文件（配置/证书挂载），一律写「宿主机目录」
            // 会让人以为平台把文件当成目录处理；未探测到时只报路径。
            if (r.kind === 'file') return '宿主机文件'
            if (r.kind === 'dir') return '宿主机目录'
            return '宿主机路径'
          },
        },
      ),
    },
    {
      title: '宿主机路径 / 卷名', key: 'src', ellipsis: { tooltip: true },
      render: (r) => h('span', { class: 'mono-font' }, r.src),
    },
    {
      title: '容器内路径', key: 'dst', ellipsis: { tooltip: true },
      render: (r) => h('span', { class: 'mono-font' }, r.dst),
    },
    {
      title: '模式', key: 'mode', width: 80,
      render: (r) => h(
        'span',
        { style: r.mode === 'ro' ? 'color: var(--n-text-color-3)' : '' },
        r.mode === 'ro' ? '只读' : '读写',
      ),
    },
    {
      title: '操作', key: 'actions', width: 132,
      render: (r) => {
        // 能打开：宿主路径是绝对路径（bind 挂载与已发现的具名卷挂载点）；
        // 仅卷名（具名卷未发现时）没有可打开的宿主路径，置灰并说明原因。
        const openable = r.src.startsWith('/') || /^[A-Za-z]:[\\/]/.test(r.src)
        const btn = h(
          NButton,
          { size: 'small', disabled: !openable, onClick: () => openVolumeInFiles(r) },
          {
            icon: () => h(NIcon, { component: FolderOpenOutline }),
            // 单文件挂载没有「文件夹」可开，进它所在的目录（文件管理页
            // 收到文件路径时本来就会落到父目录，这里只把按钮文案说准）。
            default: () => (r.kind === 'file' ? '打开所在目录' : '打开文件夹'),
          },
        )
        if (openable) return btn
        return h(NTooltip, { trigger: 'hover' }, {
          trigger: () => h('span', { style: 'display: inline-block' }, btn),
          default: () => '该卷尚未发现宿主挂载点，容器启动后自动发现',
        })
      },
    },
  )
  return cols
})

// 挂载卷表格「打开文件夹」：跳独立文件管理页并直达该卷的宿主目录。
// 页签 path 不带 query（query 只作进入指令，面板内手动导航不回写）。
function openVolumeInFiles(volume: ParsedVolume) {
  const hostId = app.value?.host_id
  if (!hostId) return
  workspace.openTab({
    key: `/files/${hostId}`,
    title: appHostname.value || hostId,
    path: `/files/${hostId}`,
    closable: true,
    viewName: 'FileManager',
  })
  router.push({ name: 'file-manager', params: { id: hostId }, query: { path: volume.src } })
}

const volArchiveColumns = computed<DataTableColumns<VolumeArchive>>(() => [
  { title: '创建时间', key: 'created_at', width: 180, render: (r) => h('span', { class: 'mono-font' }, formatTime(r.created_at)) },
  {
    title: '快照内容 / 挂载卷', key: 'volume_spec', minWidth: 210, ellipsis: { tooltip: true },
    render: (r) => {
      if (r.volumes && r.volumes.length > 1) {
        return h(NSpace, { size: 6, align: 'center' }, () => [
          h(NTag, { size: 'small', type: 'info', bordered: false }, { default: () => `整应用快照 (${r.volumes?.length} 卷)` }),
          h(NPopover, { trigger: 'hover' }, {
            trigger: () => h(NButton, { text: true, size: 'tiny', type: 'primary' }, { default: () => '查看包含卷' }),
            default: () => h('div', { style: 'max-width: 380px; padding: 4px;' }, [
              h('div', { style: 'font-weight: 600; margin-bottom: 6px; font-size: 13px;' }, '包含的挂载卷清单'),
              h('div', { style: 'display: flex; flex-direction: column; gap: 4px;' },
                r.volumes?.map((v) => h('div', { class: 'mono-font', style: 'font-size: 12px; display: flex; align-items: center; gap: 4px;' }, [
                  v.service ? h(NTag, { size: 'tiny', bordered: false, type: 'info' }, { default: () => v.service }) : null,
                  h('span', null, v.volume_spec),
                ]))
              ),
            ]),
          }),
        ])
      }
      if (r.volumes && r.volumes.length === 1) {
        const v = r.volumes[0]
        return h('span', { class: 'mono-font' }, [
          v.service ? h(NTag, { size: 'tiny', bordered: false, type: 'info', style: 'margin-right: 4px' }, { default: () => v.service }) : null,
          v.volume_spec,
        ])
      }
      return h('span', { class: 'mono-font' }, r.volume_spec || 'ALL')
    },
  },
  {
    title: '模式', key: 'consistency_mode', width: 80,
    render: (r) => {
      const mode = r.consistency_mode || 'online'
      if (mode === 'stop') return h(NTag, { size: 'small', type: 'warning', bordered: false }, { default: () => '停机冷备' })
      if (mode === 'pause') return h(NTag, { size: 'small', type: 'info', bordered: false }, { default: () => '写暂停' })
      return h(NTag, { size: 'small', type: 'default', bordered: false }, { default: () => '在线快照' })
    },
  },
  {
    title: '存储位置', key: 'storage_path', minWidth: 200, ellipsis: { tooltip: true },
    render: (r) => {
      if (r.storage_target === 'local' || (!r.storage_target && r.storage_path?.startsWith('/var/backups'))) {
        return h('span', { class: 'mono-font' }, [
          h(NTag, { size: 'small', type: 'default', bordered: false, style: 'margin-right: 4px' }, { default: () => '本地存储' }),
          r.storage_path,
        ])
      }
      return r.storage_path
        ? h('span', { class: 'mono-font' }, [
          h(NTag, { size: 'small', type: 'success', bordered: false, style: 'margin-right: 4px' }, { default: () => r.storage_target_name || 'S3' }),
          r.storage_path,
        ])
        : renderVolDash()
    },
  },
  {
    title: '大小', key: 'size', width: 84,
    render: (r) => h('span', { class: 'mono-font', style: 'font-size: 12px' }, r.size > 0 ? formatBytes(r.size) : '—'),
  },
  {
    title: '状态', key: 'status', width: 80,
    // 上传记录是用户上传的恢复文件（来源），不是一次备份的结果：
    // 状态列显示灰色「上传文件」来源标签，不与成功/失败的备份状态混用。
    render: (r) => r.source === 'upload'
      ? h(NTag, { size: 'small', type: 'default', bordered: false }, { default: () => '上传文件' })
      : volArchiveStatusTag(r.status),
  },
  {
    title: '最近恢复', key: 'last_restore', width: 200,
    render: (r) => {
      if (!r.last_restore_at) return renderVolDash()
      const failed = r.last_restore_status === 'failed'
      const cell = [
        h('div', { style: 'display:flex;align-items:center;gap:6px;white-space:nowrap' }, [
          h(
            NTag,
            { size: 'tiny', bordered: false, type: failed ? 'error' : 'success' },
            { default: () => (failed ? '失败' : '成功') },
          ),
          h('span', { class: 'mono-font', style: 'font-size: 12px' }, formatTime(r.last_restore_at)),
        ]),
      ]
      // 失败原因只在失败时出现，成功行保持单行高度、列表可扫读。
      if (failed && r.last_restore_error) {
        cell.push(h(
          'div',
          {
            style: 'margin-top:2px;font-size:11px;line-height:1.35;color:var(--n-error-color);'
              + 'overflow:hidden;text-overflow:ellipsis;white-space:nowrap',
            title: r.last_restore_error,
          },
          r.last_restore_error,
        ))
      }
      return h('div', { style: 'min-width:0' }, cell)
    },
  },
  {
    title: '备注 / 错误', key: 'note', minWidth: 130, ellipsis: { tooltip: true },
    render: (r) => {
      if (r.status === 'failed' && r.error) {
        return h('span', { style: 'color: var(--n-error-color)' }, r.error)
      }
      return r.note || renderVolDash()
    },
  },
  {
    title: 'SHA256', key: 'sha256', width: 132,
    render: (r) => {
      const sha = r.sha256
      if (!sha) return renderVolDash()
      return h('div', { style: 'display:flex;align-items:center;gap:4px' }, [
        h('span', { class: 'mono-font', style: 'font-size: 12px; color: var(--n-text-color-3)' }, sha.slice(0, 12)),
        h(
          NButton,
          { text: true, size: 'tiny', title: '复制完整 SHA256', onClick: () => copyArchiveSHA(sha) },
          { icon: () => h(NIcon, null, { default: () => h(CopyOutline) }) },
        ),
      ])
    },
  },
  {
    title: '操作', key: 'actions', width: 200, fixed: 'right',
    render: (r) => h(NSpace, { size: 6, wrap: false }, () => [
      canWrite.value && r.status === 'success'
        ? h(
          NButton,
          {
            size: 'tiny', secondary: true, type: 'warning',
            loading: restoringArchive.value === r.id || restoringArchiveIDs.value.includes(r.id),
            disabled: deploying.value || (volumeBusy.value && !restoringArchiveIDs.value.includes(r.id)),
            onClick: () => openRestoreModal(r),
          },
          {
            default: () => '恢复',
            icon: () => h(NIcon, null, { default: () => h(SwapHorizontalOutline) }),
          },
        )
        : null,
      r.status === 'success'
        ? h(
          NButton,
          { size: 'tiny', onClick: () => downloadArchive(r) },
          {
            default: () => '下载',
            icon: () => h(NIcon, null, { default: () => h(DownloadOutline) }),
          },
        )
        : null,
      canWrite.value
        ? h(
          NPopconfirm,
          { onPositiveClick: () => doDeleteArchive(r) },
          {
            trigger: () => h(
              NButton,
              {
                size: 'tiny', secondary: true, type: 'error',
                disabled: r.status === 'running' || volumeBusy.value,
              },
              {
                default: () => '删除',
                icon: () => h(NIcon, null, { default: () => h(TrashOutline) }),
              },
            ),
            default: () => r.source === 'upload'
              ? '删除该上传恢复记录？此操作不可恢复。'
              : '删除归档（含 S3 上的归档对象）？此操作不可恢复。',
          },
        )
        : null,
    ].filter(Boolean) as any),
  },
])

async function doAction(op: 'stop' | 'start' | 'restart') {
  acting.value = true
  try {
    const fn = op === 'stop' ? stopApp : op === 'start' ? startApp : restartApp
    const res = await fn(appId.value)
    message.success(op === 'stop' ? '已停止' : op === 'start' ? '已启动' : '已重启')
    // 组网转发入口主机离线/中继操作失败只影响中继容器，主操作已成功：如实提示。
    if (res?.relay_warning) message.warning(res.relay_warning)
    await loadStatus()
  } catch (e: any) {
    message.error(e.message || '操作失败')
  } finally {
    acting.value = false
  }
}

async function copyWebhook() {
  if (!webhookURL.value) return
  const ok = await copyToClipboard(webhookURL.value)
  ok ? message.success('已复制 Webhook 地址') : message.warning('复制失败，请手动复制')
}

async function copyBearerWebhook() {
  const ok = await copyToClipboard(bearerWebhookURL.value)
  ok ? message.success('已复制 CI Webhook 地址') : message.warning('复制失败，请手动复制')
}

async function copyWebhookToken() {
  if (!app.value?.webhook_token) return
  const ok = await copyToClipboard(app.value.webhook_token)
  ok ? message.success('已复制 Webhook Token') : message.warning('复制失败，请手动复制')
}

const dismissingLegacy = ref(false)
async function dismissLegacyNotice() {
  if (!app.value?.id) return
  dismissingLegacy.value = true
  try {
    await updateApp(app.value.id, { legacy_webhook_notice: false })
    if (app.value) app.value.legacy_webhook_notice = false
  } catch (e: any) {
    message.error(e?.message || '关闭提示失败')
  } finally {
    dismissingLegacy.value = false
  }
}

const showWorkflowModal = ref(false)
const actionsPushRepo = ref<string | null>(null)
const actionsPushBranch = ref<string | null>('main')
const actionsDockerfile = ref('')
const actionsBuildContext = ref('.')
const actionsWorkflowPath = ref('.github/workflows/watchman-deploy.yml')
const actionsSecretPrefix = ref('WATCHMAN_')
const actionsBuildArgs = ref('')
const actionsWriteSecrets = ref(true)
const actionsWriteWorkflow = ref(true)
const actionsOverwriteWorkflow = ref(false)
const actionsIncludeRegistrySecrets = ref(false)
const actionsBranchList = ref<string[]>([])
const actionsBranchesLoading = ref(false)
const pushingActions = ref(false)
const syncingActionsApp = ref(false)
const actionsPushResult = ref<ActionsSetupResponse | null>(null)
const actionsPushError = ref<{
  message: string
  needsPermissionUpgrade?: boolean
  missingPermissions?: string[]
  settingsUrl?: string
  installSettingsUrl?: string
} | null>(null)

const ghAppRepoOptions = computed(() => {
  const seen = new Set<string>()
  const opts: Array<{ label: string; value: string; default_branch?: string }> = []
  for (const inst of githubAppStatus.value?.installations || []) {
    if (inst.suspended) continue
    for (const r of inst.repos || []) {
      const key = r.full_name.toLowerCase()
      if (seen.has(key)) continue
      seen.add(key)
      opts.push({
        label: r.private ? `${r.full_name} (私有)` : r.full_name,
        value: r.full_name,
        default_branch: r.default_branch || 'main',
      })
    }
  }
  return opts
})

const actionsBranchOptions = computed(() => {
  const list = actionsBranchList.value.length > 0
    ? actionsBranchList.value
    : [actionsPushBranch.value || 'main']
  return Array.from(new Set(list)).map((b) => ({ label: b, value: b }))
})

const matchedActionsInstallation = computed(() => {
  const norm = normalizeRepoUrl(actionsPushRepo.value || '')
  if (!norm || !githubAppStatus.value?.configured) return null
  return (githubAppStatus.value.installations || []).find(
    (inst) => !inst.suspended && (inst.repos || []).some((r) => r.full_name.toLowerCase() === norm),
  ) || null
})

const actionsKnownMissingPerms = computed(() => {
  const inst = matchedActionsInstallation.value
  if (!inst || !hasInstallationPermissionsSnapshot(inst)) return []
  return getMissingActionsPermissions(
    inst.permissions,
    githubAppStatus.value?.actions_permissions_required || ['contents', 'workflows', 'secrets'],
  )
})

let actionsBranchReqSeq = 0
async function refreshActionsBranches(repoInput: string | null) {
  const norm = normalizeRepoUrl(repoInput || '')
  actionsBranchList.value = []
  if (!norm || !githubAppStatus.value?.configured) return
  const inst = matchedActionsInstallation.value
  if (!inst) return
  const matchedRepo = (inst.repos || []).find((r) => r.full_name.toLowerCase() === norm)
  if (matchedRepo?.default_branch) {
    actionsPushBranch.value = matchedRepo.default_branch
  }
  const [owner, repo] = norm.split('/')
  if (!owner || !repo) return
  const seq = ++actionsBranchReqSeq
  actionsBranchesLoading.value = true
  try {
    const list = await listGitHubAppBranches(owner, repo)
    if (seq !== actionsBranchReqSeq) return
    actionsBranchList.value = list
    if (matchedRepo?.default_branch && list.includes(matchedRepo.default_branch)) {
      actionsPushBranch.value = matchedRepo.default_branch
    } else if (list.length > 0 && (!actionsPushBranch.value || !list.includes(actionsPushBranch.value))) {
      actionsPushBranch.value = list[0]
    }
  } catch {
    // 分支加载失败不阻断手工输入
  } finally {
    if (seq === actionsBranchReqSeq) actionsBranchesLoading.value = false
  }
}

function openWorkflowModal() {
  actionsPushResult.value = null
  actionsPushError.value = null
  const curRepo = (app.value?.ci_repo || '').trim()
  actionsPushRepo.value = normalizeRepoUrl(curRepo) || curRepo || null
  actionsPushBranch.value = 'main'
  actionsDockerfile.value = ''
  // 预填应用自身的构建上下文：面板部署与 CI 必须指向同一目录，否则子目录
  // Dockerfile 里的 COPY 会在 runner 上解析到仓库根而报 `"/scripts": not found`。
  const df = (app.value?.dockerfile || '').trim()
  if (df && df !== 'Dockerfile') actionsDockerfile.value = df
  actionsBuildContext.value = (app.value?.build_context || '').trim() || '.'
  actionsWorkflowPath.value = '.github/workflows/watchman-deploy.yml'
  actionsSecretPrefix.value = 'WATCHMAN_'
  actionsBuildArgs.value = ''
  actionsWriteSecrets.value = true
  actionsWriteWorkflow.value = true
  actionsOverwriteWorkflow.value = false
  actionsIncludeRegistrySecrets.value = isAdmin.value && !actionsImageInfo.value.isGHCR && !!app.value?.registry_vault_id
  showWorkflowModal.value = true
  if (!githubAppStatus.value) {
    loadGitHubAppStatus().then(() => {
      if (showWorkflowModal.value) refreshActionsBranches(actionsPushRepo.value)
    })
  } else {
    refreshActionsBranches(actionsPushRepo.value)
  }
}

function handleActionsRepoChange(next: string | null) {
  actionsPushError.value = null
  actionsPushResult.value = null
  refreshActionsBranches(next)
}

async function pushActionsToRepo() {
  if (!app.value?.id || !canWrite.value) return
  const repoVal = (actionsPushRepo.value || '').trim()
  if (!repoVal) {
    message.warning('请填写或选择目标 GitHub 仓库')
    return
  }
  pushingActions.value = true
  actionsPushResult.value = null
  actionsPushError.value = null
  try {
    const res = await setupAppActions(app.value.id, {
      repo: repoVal,
      branch: (actionsPushBranch.value || '').trim() || undefined,
      dockerfile: (actionsDockerfile.value || '').trim() || undefined,
      build_context: (actionsBuildContext.value || '').trim() || '.',
      workflow_path: (actionsWorkflowPath.value || '').trim() || undefined,
      secret_prefix: (actionsSecretPrefix.value || '').trim() || undefined,
      build_args: (actionsBuildArgs.value || '').trim() || undefined,
      write_secrets: actionsWriteSecrets.value,
      write_workflow: actionsWriteWorkflow.value,
      overwrite_workflow: actionsOverwriteWorkflow.value,
      include_registry_secrets: actionsIncludeRegistrySecrets.value,
    })
    actionsPushResult.value = res
    if (res.data?.branch) {
      actionsPushBranch.value = res.data.branch
    }
    // 推送过程中服务端可能刚刚用最新 token 刷新了该安装的权限缓存，同步刷一次状态让标签即时对齐。
    await loadGitHubAppStatus()
    message.success('已成功推送到 GitHub 仓库')
  } catch (e: any) {
    actionsPushError.value = {
      message: e?.message || '推送失败',
      needsPermissionUpgrade: e?.needsPermissionUpgrade,
      missingPermissions: e?.missingPermissions,
      settingsUrl: e?.settingsUrl,
      installSettingsUrl: e?.installSettingsUrl,
    }
    message.error(e?.message || '推送失败')
  } finally {
    pushingActions.value = false
  }
}

async function syncAndRetryActionsPush() {
  syncingActionsApp.value = true
  try {
    const installations = await syncGitHubAppInstallations()
    if (githubAppStatus.value) {
      githubAppStatus.value.installations = installations
    } else {
      await loadGitHubAppStatus()
    }
    await pushActionsToRepo()
  } catch (e: any) {
    message.error(e?.message || '同步安装失败')
  } finally {
    syncingActionsApp.value = false
  }
}

function openExternalUrl(url?: string) {
  if (!url) return
  window.open(url, '_blank')
}
const actionsImageInfo = computed(() => {
  let rawImg = (app.value?.image || '').trim()
  if (!rawImg && app.value?.compose_content) {
    const m = app.value.compose_content.match(/^\s*image:\s*['"]?([^\s'"#]+)/m)
    if (m) rawImg = m[1]
  }
  if (!rawImg) rawImg = 'ghcr.io/owner/app:latest'
  const lastSlash = rawImg.lastIndexOf('/')
  const lastColon = rawImg.lastIndexOf(':')
  const imgRepo = lastColon > lastSlash ? rawImg.slice(0, lastColon) : rawImg
  const firstSlash = imgRepo.indexOf('/')
  const firstSeg = firstSlash >= 0 ? imgRepo.slice(0, firstSlash) : ''
  const registry = (firstSeg.includes('.') || firstSeg.includes(':') || firstSeg === 'localhost')
    ? firstSeg
    : 'docker.io'
  return { imgRepo, registry, isGHCR: registry === 'ghcr.io' }
})
const actionsSecretPrefixNormalized = computed(() => {
  const raw = (actionsSecretPrefix.value || '').trim().toUpperCase()
  if (!raw) return 'WATCHMAN_'
  return raw.endsWith('_') ? raw : `${raw}_`
})
const actionsWorkflowFileName = computed(() => {
  const p = (actionsWorkflowPath.value || '').trim() || '.github/workflows/watchman-deploy.yml'
  return p.split('/').pop() || p
})
const actionsParsedBuildArgs = computed(() =>
  (actionsBuildArgs.value || '')
    .split('\n')
    .map((l) => l.trim())
    .filter((l) => l !== '' && !l.startsWith('#')),
)
const actionsDockerfileDir = computed(() => {
  const df = (actionsDockerfile.value || '').trim().replace(/^\.\/+/, '')
  const i = df.lastIndexOf('/')
  return i > 0 ? df.slice(0, i) : ''
})
const actionsContextMismatch = computed(() => {
  const ctx = (actionsBuildContext.value || '').trim()
  return !!actionsDockerfileDir.value && (ctx === '' || ctx === '.' || ctx === './')
})
const actionsCacheScope = computed(() => {
  const s = actionsImageInfo.value.imgRepo.toLowerCase()
  const cleaned = s.replace(/[^a-z0-9_-]+/g, '-').replace(/^-+|-+$/g, '')
  return cleaned || 'watchman-app'
})
const actionsWorkflowYAML = computed(() => {
  const { imgRepo, registry, isGHCR } = actionsImageInfo.value
  const permissionsBlock = isGHCR
    ? `permissions:
  contents: read
  packages: write`
    : `permissions:
  contents: read`
  const loginBlock = isGHCR
    ? `      - uses: docker/login-action@v3
        with:
          registry: ${registry}
          username: \${{ github.actor }}
          password: \${{ secrets.GITHUB_TOKEN }}`
    : `      - uses: docker/login-action@v3
        with:
          registry: ${registry}
          username: \${{ secrets.REGISTRY_USERNAME }}
          password: \${{ secrets.REGISTRY_PASSWORD }}`
  const triggerBranch = (actionsPushBranch.value || '').trim() || 'main'
  const dockerfile = (actionsDockerfile.value || '').trim()
  const buildContext = (actionsBuildContext.value || '').trim() || '.'
  const fileLine = dockerfile ? `\n          file: ${dockerfile}` : ''
  const prefix = actionsSecretPrefixNormalized.value
  const buildArgs = actionsParsedBuildArgs.value
  const buildArgsBlock = buildArgs.length > 0
    ? `\n          build-args: |\n${buildArgs.map((a) => `            ${a}`).join('\n')}`
    : ''
  const scope = actionsCacheScope.value
  const webhookBody = app.value?.source_type === 'raw_compose'
    ? `"{\\"actor\\":\\"\${{ github.actor }}\\"}"`
    : `"{\\"tag\\":\\"sha-\${{ github.sha }}\\",\\"actor\\":\\"\${{ github.actor }}\\"}"`
  return `name: Build & Deploy to Watchman
on:
  push:
    branches: [${triggerBranch}]

${permissionsBlock}

jobs:
  deploy:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4

${loginBlock}

      - uses: docker/build-push-action@v6
        with:
          context: ${buildContext}${fileLine}
          push: true
          tags: |
            ${imgRepo}:sha-\${{ github.sha }}
            ${imgRepo}:latest
          cache-from: type=gha,scope=${scope}
          cache-to: type=gha,mode=max,scope=${scope}${buildArgsBlock}

      - name: Trigger Watchman Deploy
        run: |
          curl -fsS -X POST "\${{ secrets.${prefix}WEBHOOK_URL }}" \\
            -H "Authorization: Bearer \${{ secrets.${prefix}WEBHOOK_TOKEN }}" \\
            -H "Content-Type: application/json" \\
            -d ${webhookBody}`
})

// GitHub App 托管判定：App 已配置，且该应用仓库落在某个未暂停安装的
// 仓库清单里。仓库地址归一化与后端 NormalizeRepoURL 同款。
const githubAppStatus = ref<GitHubAppStatus | null>(null)
function normalizeRepoUrl(raw: string): string {
  let s = (raw || '').trim().replace(/\/$/, '').replace(/\.git$/, '')
  const idx = s.indexOf('github.com')
  if (idx >= 0) return s.slice(idx + 'github.com'.length).replace(/^[/:]+/, '').toLowerCase()
  if ((s.match(/\//g) || []).length === 1 && !/[:@ ]/.test(s)) return s.toLowerCase()
  return ''
}
const appManagedByGitHubApp = computed(() => {
  const st = githubAppStatus.value
  if (!st?.configured || !app.value?.auto_deploy || !app.value?.repo_url) return false
  const norm = normalizeRepoUrl(app.value.repo_url)
  if (!norm) return false
  return (st.installations || []).some(
    (inst) => !inst.suspended && (inst.repos || []).some((r) => r.full_name.toLowerCase() === norm),
  )
})
// GitHub App 授权降级判定：Git 来源、未配置自带 Vault 凭据，且仓库在卸载 /
// 移出授权的 webhook 里被记为失去覆盖。此时私有仓库无法再匿名拉取、推送
// 自动部署也已停止，详情页给出重新安装或改配凭据的入口。
const degradedGitHubRepo = computed(() => {
  const cur = app.value
  if (!cur || cur.source_type !== 'git' || cur.auth_vault_id) return null
  const st = githubAppStatus.value
  if (!st?.configured) return null
  const norm = normalizeRepoUrl(cur.repo_url || '')
  if (!norm) return null
  return (st.degraded_repos || []).find((r) => (r.full_name || '').toLowerCase() === norm) || null
})
const degradedGitHubReason = computed(() =>
  degradedGitHubRepo.value?.reason === 'repository_removed'
    ? '该仓库已从 GitHub App 的安装授权中移除'
    : 'GitHub App 安装已被卸载',
)
async function loadGitHubAppStatus() {
  try {
    githubAppStatus.value = await getGitHubAppStatus()
  } catch {
    // GitHub App 未配置时详情页其余内容不受影响
  }
}

function openLog(dep: Deployment) {
  logDeployment.value = dep
  followLog.value = true
  showLog.value = true
  nextTick(scrollLogToEnd)
  // 列表接口不返回日志正文（避免轮询时传输兆级 payload），
  // 打开弹窗时按 depID 单独取全文；运行中的记录随后由轮询继续刷新。
  reloadLog()
}

// 日志弹窗与部署轮询共用同一条 2 秒节奏：运行中的记录由
// refreshLogDeployment 拉到最新状态与日志，落终态后自然停止。
const followLog = ref(true)
const logRefreshing = ref(false)
const logPreRef = ref<HTMLElement | null>(null)

async function refreshLogDeployment() {
  const cur = logDeployment.value
  if (!cur || !showLog.value) return
  if (!isActiveDep(cur)) return
  try {
    logDeployment.value = await getDeployment(appId.value, cur.id)
  } catch {
    // 日志刷新是 best-effort：失败保留现有内容，不打断正在看的日志。
  }
}

async function reloadLog() {
  const cur = logDeployment.value
  if (!cur) return
  logRefreshing.value = true
  try {
    logDeployment.value = await getDeployment(appId.value, cur.id)
  } catch (e: any) {
    message.error(e.message || '刷新日志失败')
  } finally {
    logRefreshing.value = false
  }
}

function scrollLogToEnd() {
  const el = logPreRef.value
  if (!el || !followLog.value) return
  el.scrollTop = el.scrollHeight
}

// 新内容到达后贴底；用户关掉「自动跟随」时保持当前位置不动。
watch(
  () => logDeployment.value?.build_log,
  async () => {
    await nextTick()
    scrollLogToEnd()
  },
)

async function copyLog() {
  const text = logDeployment.value?.build_log ?? ''
  if (!text) {
    message.warning('当前没有可复制的日志')
    return
  }
  const ok = await copyToClipboard(text)
  if (ok) message.success('日志已复制')
  else message.error('复制失败，请手动选择文本复制')
}

const logEmptyText = computed(() => {
  if (logRefreshing.value) return '正在加载日志…'
  const d = logDeployment.value
  if (d && isActiveDep(d)) return '等待构建输出…'
  return '（此部署记录没有日志）'
})

const depStatusType = (s: string) =>
  s === 'success' ? 'success' : s === 'failed' ? 'error' : s === 'cancelled' ? 'warning' : 'info'

const depStatusLabel = (s: string) =>
  s === 'success' ? '成功'
    : s === 'failed' ? '失败'
      : s === 'cancelled' ? '已取消'
        : s === 'queued' ? '排队'
          : s === 'building' ? '构建中'
            : s === 'deploying' ? '发布中'
              : s

const depStatusTag = (s: string) => {
  const tag = h(NTag, { size: 'small', type: depStatusType(s), bordered: false }, { default: () => depStatusLabel(s) })
  // 进行中的记录带一个转圈，静态 Tag 与“卡住了”难以区分。
  if (!ACTIVE_DEPLOY_STATUSES.has(s)) return tag
  return h(NSpace, { size: 4, align: 'center', wrap: false }, {
    default: () => [h(NSpin, { size: 12, strokeWidth: 2 }), tag],
  })
}

const triggerLabel = (t: string) =>
  t === 'create' ? '创建'
    : t === 'github-app' ? 'GitHub App'
      : t === 'ci' ? 'CI 触发'
        : t === 'webhook' ? 'Webhook'
          : t === 'rollback' ? '回滚'
            : t === 'migrate' ? '迁移'
              : t === 'upgrade' ? '升级'
                : '手动'

function shortImageTag(ref?: string): string {
  if (!ref) return ''
  const slash = ref.lastIndexOf('/')
  const colon = ref.lastIndexOf(':')
  if (colon > slash) return ref.slice(colon + 1)
  return ref
}

const columns = computed<DataTableColumns<Deployment>>(() => [
  { title: '状态', key: 'status', width: 100, render: (r) => depStatusTag(r.status) },
  {
    title: '触发',
    key: 'trigger',
    width: 112,
    render: (r) => h('div', { style: 'line-height: 1.35' }, [
      h('div', null, triggerLabel(r.trigger)),
      r.started_by
        ? h('div', { style: 'font-size: 11px; color: var(--text-muted)' }, r.started_by)
        : null,
    ]),
  },
  {
    title: '版本 / Commit',
    key: 'commit_hash',
    width: 132,
    render: (r) => {
      // NTag 是 inline-flex + nowrap，td 默认 overflow: visible：CI/镜像
      // 部署的 tag 可能很长（GitHub Actions 的 sha-<40 位> 不可变标签），
      // 132px 定宽列里不截断会画出单元格、压住右侧「提交信息」列。
      // 标签外层限宽、内部省略（DESIGN.md §9.4，同 AuditList 操作列），
      // 完整引用由 title 悬停承载。
      if (r.commit_hash) {
        return h(NTag, { size: 'small', bordered: false, type: 'info', class: 'mono-font dep-version-tag', title: r.commit_hash }, { default: () => r.commit_hash })
      }
      if (r.image_ref) {
        return h(NTag, { size: 'small', bordered: false, type: 'info', class: 'mono-font dep-version-tag', title: r.image_ref }, { default: () => shortImageTag(r.image_ref) })
      }
      return '—'
    },
  },
  {
    title: '提交信息',
    key: 'commit_message',
    ellipsis: { tooltip: true },
    render: (r) => {
      if (r.status === 'cancelled') {
        const who = r.cancelled_by ? ` (由 ${r.cancelled_by} 取消)` : ''
        return (r.commit_message ? `${r.commit_message} · ` : '') + (r.error || '部署已取消') + who
      }
      return r.commit_message || r.error || '—'
    },
  },
  {
    title: '耗时',
    key: 'duration_ms',
    width: 96,
    render: (r) => depDuration(r),
  },
  {
    title: '开始时间',
    key: 'started_at',
    width: 166,
    render: (r) => h('span', { class: 'mono-font' }, formatTime(r.started_at)),
  },
  {
    title: '操作',
    key: 'actions',
    width: 236,
    fixed: 'right',
    render: (r) =>
      h(NSpace, { size: 6, wrap: false }, {
        default: () => {
          const btns = [
            h(NButton, { size: 'tiny', onClick: () => openLog(r) }, { default: () => '日志' }),
          ]
          if (canWrite.value && isActiveDep(r)) {
            btns.push(
              h(
                NPopconfirm,
                { onPositiveClick: () => doCancelDeploy() },
                {
                  trigger: () =>
                    h(
                      NButton,
                      {
                        size: 'tiny',
                        secondary: true,
                        type: 'error',
                        loading: cancellingDeploy.value,
                      },
                      { default: () => '停止' },
                    ),
                  default: () => '确定终止当前正在进行的部署任务？已拉起的临时资源将被安全清理。',
                },
              ),
            )
          }
          if (r.status === 'failed') {
            btns.push(
              h(
                NButton,
                {
                  size: 'tiny',
                  secondary: true,
                  type: 'info',
                  loading: diagnosing.value && diagnosingDepId.value === r.id,
                  onClick: () => doDiagnose(r),
                },
                {
                  icon: () => h(NIcon, null, { default: () => h(SparklesOutline) }),
                  default: () => 'AI 排障',
                },
              ),
            )
          }
          if (canWrite.value && r.status === 'success' && (r.commit_hash || r.image_ref || r.compose_content)) {
            const label = r.commit_hash
              ? `将应用回滚到 Commit ${r.commit_hash}？`
              : r.image_ref
                ? `将应用回滚到镜像版本 ${r.image_ref}？`
                : '将应用恢复到该历史版本的 Compose 编排？'
            btns.push(
              h(
                NPopconfirm,
                { onPositiveClick: () => doRollback(r) },
                {
                  trigger: () => h(NButton, { size: 'tiny', secondary: true, type: 'warning' }, { default: () => '回滚' }),
                  default: () => label,
                },
              ),
            )
          }
          return btns
        },
      }),
  },
])

function fmtDuration(ms?: number) {
  if (!ms || ms < 0) return '-'
  const total = Math.round(ms / 1000)
  if (total < 60) return `${total}s`
  const m = Math.floor(total / 60)
  const s = total % 60
  if (m < 60) return s ? `${m}m ${s}s` : `${m}m`
  const h = Math.floor(m / 60)
  const rm = m % 60
  return rm ? `${h}h ${rm}m` : `${h}h`
}

// 进行中的记录没有 duration_ms，用当前时间减开始时间算个活的耗时；
// 列表由 2 秒轮询驱动重渲染，所以这个值会自己往前走。
function depDuration(d: Deployment) {
  if (d.duration_ms) return fmtDuration(d.duration_ms)
  if (!isActiveDep(d)) return '-'
  const start = new Date(d.started_at).getTime()
  if (Number.isNaN(start) || new Date(d.started_at).getUTCFullYear() < 1970) return '-'
  return fmtDuration(Date.now() - start)
}

// 仅当仍是当前路由时才响应 tab 变化（组件被 KeepAlive 缓存，route 可能
// 已指向别的页面，见 AGENTS.md 8.4-6）。
watch(activeTab, (tab) => {
  if (route.name !== 'app-detail') return
  // 切到部署历史时补拉一次：页签缓存期间可能有 webhook 或他人触发的部署。
  if (tab === 'deployments') {
    loadDeployments()
    loadTriggerEvents()
    refreshNewestDeployment()
    if (hasActiveDeployments.value) startDeployPolling()
  } else if (tab === 'volumes') {
    loadVolumeBackups()
    loadS3Targets()
    loadAppBackupJobs()
    if (volumeBusy.value) volumePollUntil.value = Date.now() + 60_000
  }
})

// 部署结束（部署中 → 非部署中）时刷新一次部署历史与最新记录：
// 快速失败的任务（如 Docker 前置检查，1 秒内落终态）会在两次
// 轮询之间结束，只靠“部署中才刷历史”的轮询永远刷不出来，
// 失败原因和安装提醒也就跟着出不来。
watch(deploying, (now, prev) => {
  if (prev && !now && route.name === 'app-detail') {
    loadDeployments()
    refreshNewestDeployment()
  }
})

function startPolling() {
  if (pollTimer) return
  pollTimer = setInterval(() => {
    if (route.name === 'app-detail') {
      loadStatus()
      if (deploying.value) loadDeployments()
      // 备份归档里的 running 记录由异步 agent tar 推进，轮询直到落终态；
      // 恢复只在终态回写归档，故用受理后开启的有界窗口兜底。
      if (volumeBackupRunning.value || Date.now() < volumePollUntil.value) {
        loadVolumeBackups(true)
        loadAppBackupJobs()
      } else if (restoringArchiveIDs.value.length) {
        expireVolumePollWindow()
      }
    }
  }, 5000)
}

onMounted(() => {
  refreshAll()
  loadProxyData()
  loadGitHubAppStatus()
  startPolling()
})

onActivated(() => {
  // 切回页签时只刷新只读状态（状态/部署历史/归档/证书与主机列表），不重载
  // 应用详情：loadApp() 会经 sync* 用服务端值覆盖环境变量/反代/转发表单，
  // 用户切走前未保存的编辑会被无声抹掉（违反 AGENTS.md §8.4 页签保状态）。
  // 首屏仍由 onMounted 的 refreshAll() 全量加载。
  loadStatus()
  loadDeployments()
  refreshNewestDeployment()
  loadVolumeBackups()
  loadS3Targets()
  loadAppBackupJobs()
  loadProxyData(false)
  // 页签切走期间轮询窗口可能已过期，仍在执行的任务需要重新开启观察。
  if (volumeBusy.value) volumePollUntil.value = Date.now() + 60_000
  startPolling()
  if (hasActiveDeployments.value) startDeployPolling()
})

onDeactivated(() => {
  clearRefreshJobsTimer()
  if (pollTimer) {
    clearInterval(pollTimer)
    pollTimer = null
  }
  stopDeployPolling()
})

onUnmounted(() => {
  clearRefreshJobsTimer()
  if (pollTimer) {
    clearInterval(pollTimer)
    pollTimer = null
  }
  stopDeployPolling()
  for (const r of proxyForm.value.domains) {
    if (r.timer) clearTimeout(r.timer)
  }
})
</script>

<template>
  <div v-if="app" class="app-detail-view page-flex-column">
    <div class="page-header">
      <NSpace align="center" :size="12">
        <NButton quaternary @click="$router.push('/apps')">
          <template #icon>
            <NIcon><ArrowBackOutline /></NIcon>
          </template>
          应用列表
        </NButton>
        <h2 class="page-title">{{ app.name }}</h2>
        <NTag v-if="deploying" type="info" size="small">部署中</NTag>
        <NTag v-else-if="status" :type="status.agent_online ? appStateTagType(displayState) : 'error'" size="small">
          {{ status.agent_online ? appStateLabel(displayState) : '主机离线' }}
        </NTag>
      </NSpace>
      <NSpace v-if="canWrite">
        <NPopconfirm v-if="deploying" @positive-click="doDeploy(true)">
          <template #trigger>
            <NButton size="small" type="primary" :loading="acting" :disabled="!statusLoaded">
              <template #icon>
                <NIcon><CloudUploadOutline /></NIcon>
              </template>
              重新部署
            </NButton>
          </template>
          当前已有部署任务正在进行中，继续将终止当前任务并启动全新部署。是否继续？
        </NPopconfirm>
        <NButton v-else size="small" type="primary" :loading="acting" :disabled="!statusLoaded" @click="doDeploy(false)">
          <template #icon>
            <NIcon><CloudUploadOutline /></NIcon>
          </template>
          {{ statusLoaded && displayState !== 'undeployed' ? '重新部署' : '部署' }}
        </NButton>
        <NButton v-if="app.source_type !== 'git'" size="small" :loading="acting" :disabled="!statusLoaded || deploying" @click="doUpgrade">
          <template #icon>
            <NIcon><ArrowUpCircleOutline /></NIcon>
          </template>
          升级
        </NButton>
        <NPopconfirm v-if="deploying" @positive-click="doCancelDeploy">
          <template #trigger>
            <NButton size="small" type="error" :loading="cancellingDeploy">
              <template #icon>
                <NIcon><StopOutline /></NIcon>
              </template>
              终止部署
            </NButton>
          </template>
          确定终止当前部署任务？半拉起的临时容器将被清理，不影响在线服务。
        </NPopconfirm>
        <NPopconfirm @positive-click="doRollback()">
          <template #trigger>
            <NButton size="small" :loading="acting || deploying" :disabled="!statusLoaded || deploying">
              <template #icon>
                <NIcon><SwapHorizontalOutline /></NIcon>
              </template>
              回滚上一版
            </NButton>
          </template>
          回滚到上一个成功版本？
        </NPopconfirm>
        <NButton
          size="small"
          :loading="acting"
          :disabled="!statusLoaded || deploying || status?.state === 'undeployed'"
          @click="showMigrate = true"
        >
          <template #icon>
            <NIcon><MoveOutline /></NIcon>
          </template>
          迁移服务
        </NButton>
        <NButton size="small" :loading="acting" :disabled="!statusLoaded" @click="doAction('restart')">
          <template #icon>
            <NIcon><RefreshOutline /></NIcon>
          </template>
          重启
        </NButton>
        <NButton v-if="statusLoaded && status?.state === 'running'" size="small" :loading="acting" @click="doAction('stop')">
          <template #icon>
            <NIcon><StopOutline /></NIcon>
          </template>
          停止
        </NButton>
        <NButton v-else size="small" :loading="acting" :disabled="!statusLoaded || status?.state === 'undeployed'" @click="doAction('start')">
          <template #icon>
            <NIcon><PlayOutline /></NIcon>
          </template>
          启动
        </NButton>
      </NSpace>
    </div>

    <!-- 最新一次部署死于“未安装 Docker”：常驻提醒，直到一次非此类
      失败/成功的部署把它顶掉。安装入口与部署失败自动弹窗共用
      同一个安装流程。 -->
    <NAlert
      v-if="dockerMissingFailed"
      type="warning"
      style="flex-shrink: 0"
      title="目标主机未安装 Docker，本应用无法部署"
    >
      最近一次部署在前置检查失败：目标主机没有 Docker，任何部署都会直接失败。
      <div v-if="canWrite" style="margin-top: 8px">
        <NButton size="small" type="warning" @click="openDockerInstallPrompt">一键安装 Docker</NButton>
      </div>
    </NAlert>

    <div class="tabs-container">
      <NTabs v-model:value="activeTab" type="line" style="height: 100%; display: flex; flex-direction: column">
        <NTabPane name="overview" tab="概览">
          <div class="overview-scroll">
            <NSpace justify="end" style="margin-bottom: 10px">
              <NButton v-if="canWrite" size="small" @click="openEdit">
                编辑配置
              </NButton>
              <NButton
                v-if="canWrite"
                size="small"
                :loading="termContainerLoading"
                :disabled="!termContainerLoading && termContainers.length === 0"
                :title="termButtonTitle"
                @click="openAppTerminal"
              >
                <template #icon>
                  <NIcon><TerminalOutline /></NIcon>
                </template>
                终端
              </NButton>
            </NSpace>
            <NDescriptions :column="2" bordered size="small" label-placement="left">
              <NDescriptionsItem label="部署来源">
                <NTag size="small" :bordered="false">
                  {{ sourceTypeLabel }}
                </NTag>
              </NDescriptionsItem>
              <NDescriptionsItem label="目标服务器">
                <span class="mono">{{ appHostname || app.host_id }}</span>
              </NDescriptionsItem>
              <NDescriptionsItem label="创建时间">
                <span class="mono">{{ formatTime(app.created_at) }}</span>
              </NDescriptionsItem>
              <NDescriptionsItem v-if="app.source_type === 'template'" label="应用模板">
                <span class="mono">{{ app.template_id }}</span>
              </NDescriptionsItem>
              <NDescriptionsItem v-if="app.source_type === 'git'" label="Git 仓库">
                <span class="mono">{{ app.repo_url }}</span>
              </NDescriptionsItem>
              <NDescriptionsItem v-if="app.source_type === 'git'" label="监听分支">
                <NTag size="small" :bordered="false">{{ app.branch || 'main' }}</NTag>
              </NDescriptionsItem>
              <NDescriptionsItem v-if="app.source_type === 'git'" label="构建根目录">
                <span class="mono">{{ app.build_context || '.' }}</span>
              </NDescriptionsItem>
              <NDescriptionsItem v-if="app.source_type === 'git'" label="当前 Commit">
                <NTag v-if="app.current_commit" size="small" type="info">
                  <template #icon>
                    <NIcon><GitCommitOutline /></NIcon>
                  </template>
                  {{ app.current_commit }}
                </NTag>
                <span v-else>-</span>
              </NDescriptionsItem>
              <NDescriptionsItem label="镜像">
                <span class="mono">{{ app.image || '-' }}</span>
              </NDescriptionsItem>
              <NDescriptionsItem v-if="app.source_type === 'image' && app.ci_repo" label="关联 Git 仓库">
                <span class="mono">{{ app.ci_repo }}</span>
              </NDescriptionsItem>
              <NDescriptionsItem v-if="app.source_type === 'image' && app.registry_vault_id" label="镜像仓库凭据">
                <span>{{ vaultNameMap.get(app.registry_vault_id) || app.registry_vault_id }}</span>
              </NDescriptionsItem>
              <NDescriptionsItem label="组网端口转发">
                <template v-if="app.mesh_forward_enabled">
                  <NTag size="small" type="success" :bordered="false">已启用</NTag>
                  <span class="mono" style="margin-left: 8px">
                    {{ forwardHostname || app.mesh_forward_host_id }}:{{ app.mesh_forward_entry_port }} → {{ app.mesh_forward_target || (app.mesh_forward_target_port ? `${appHostMeshIP || appHostname}:${app.mesh_forward_target_port}` : '-') }}
                  </span>
                </template>
                <span v-else style="color: var(--n-text-color-3)">未启用</span>
              </NDescriptionsItem>
              <NDescriptionsItem label="容器名">
                <span class="mono">{{ app.container_name || '-' }}</span>
              </NDescriptionsItem>
              <NDescriptionsItem label="健康检查">
                <span class="mono">{{ app.healthcheck_url || '未配置' }}</span>
              </NDescriptionsItem>
              <NDescriptionsItem label="端口映射">
                <div v-if="(app.ports ?? []).length" class="port-rows">
                  <div v-for="p in app.ports" :key="`${p.host}:${p.container}`" class="port-row">
                    <span class="mono">
                      {{ p.host }}:{{ p.container }}<template v-if="p.bind_scope === 'mesh'">（仅组网）</template>
                    </span>
                    <NButton size="tiny" @click="openTunnel(p.host)">
                      <template #icon><NIcon :component="SwapHorizontalOutline" /></template>
                      隧道
                    </NButton>
                  </div>
                </div>
                <span v-else>-</span>
              </NDescriptionsItem>
              <NDescriptionsItem label="挂载卷">
                <span class="mono">{{ (app.volumes ?? []).join(', ') || '-' }}</span>
              </NDescriptionsItem>
              <NDescriptionsItem v-if="boundDomains.length" label="域名">
                <NSpace :size="6" :wrap="true">
                  <NTag v-for="d in boundDomains" :key="d" size="small" type="success" :bordered="false">{{ d }}</NTag>
                </NSpace>
              </NDescriptionsItem>
            </NDescriptions>

            <div v-if="isHeadscaleApp" class="hs-key-card">
              <div class="hs-key-head">
                <div class="hs-key-head-text">
                  <div class="hs-key-title">
                    预授权密钥（pre-auth key）
                    <NTag v-if="hsPresetLoading" size="tiny" :bordered="false">读取中…</NTag>
                    <NTag v-else-if="hsPresetSet" size="tiny" type="success" :bordered="false">已写入组网预设</NTag>
                    <NTag v-else size="tiny" :bordered="false">组网预设未配置</NTag>
                  </div>
                  <div class="hs-key-desc">
                    节点用 <code>tailscale up --authkey=&lt;key&gt; --login-server=&lt;本应用地址&gt;</code> 自动入网。
                    密钥在应用容器内现场生成、只回显一次，服务端不保存。
                  </div>
                </div>
                <NButton size="small" type="primary" secondary :disabled="!canWrite" @click="openHsKeyModal">
                  生成密钥
                </NButton>
              </div>
              <NAlert v-if="hsServerMismatch" type="warning" :show-icon="true" class="hs-key-mismatch">
                <template #header>组网控制面地址与本应用不是同一实例</template>
                <div>
                  组网指向 <code class="mono">{{ hsControlPlaneURL }}</code>，本应用是
                  <code class="mono">{{ hsAppServerURL }}</code>。写进去的密钥由本应用签发，节点按组网地址入网会被拒；
                  请先把「异地组网 → 控制面设置」的地址改成 <code class="mono">{{ hsAppServerURL }}</code>。
                </div>
              </NAlert>
              <div class="hs-key-foot">
                其它主机要一键入网时，生成后点「写入组网预设」即可；组网设置弹窗的预设密钥会显示为已配置。
              </div>
            </div>

            <NAlert
              v-if="app.legacy_webhook_notice"
              type="warning"
              style="margin-top: 14px"
              :show-icon="true"
            >
              <template #header>自动部署接入模式已升级</template>
              <div>
                系统已统一采用 <b>GitHub App</b> 与 <b>CI 推镜像（Actions）</b> 模式，移除了旧版经典 PAT 与逐仓自动 Webhook 托管。
                如需继续使用推送自动部署，请在「系统设置 → 代码源集成」安装 GitHub App 覆盖该仓库，或使用下方手工 Webhook 地址。
              </div>
              <div v-if="canWrite" style="margin-top: 8px">
                <NButton size="tiny" secondary :loading="dismissingLegacy" @click="dismissLegacyNotice">
                  已知晓，不再提醒
                </NButton>
              </div>
            </NAlert>

            <template v-if="app.source_type === 'git'">
              <NAlert v-if="degradedGitHubRepo" type="warning" style="margin-top: 14px" :show-icon="true">
                <template #header>GitHub App 授权已失效</template>
                <div>
                  {{ degradedGitHubReason }}，<code>{{ degradedGitHubRepo.full_name }}</code> 不再被 App 覆盖：
                  私有仓库的代码拉取与推送自动部署均已失效。请重新安装 App 并勾选该仓库，或为该应用配置 Git 访问凭据。
                </div>
                <NSpace style="margin-top: 8px" :size="8">
                  <NButton size="tiny" type="primary" @click="router.push('/settings?s=git')">
                    前往代码源集成
                  </NButton>
                  <NButton v-if="canWrite" size="tiny" secondary @click="showEdit = true">
                    编辑应用配置
                  </NButton>
                </NSpace>
              </NAlert>
              <NAlert v-if="app.auto_deploy && appManagedByGitHubApp" type="success" style="margin-top: 14px" :show-icon="true">
                <template #header>自动部署已生效（GitHub App 托管）</template>
                <div>
                  该仓库在 GitHub App 的安装范围内。向 <code>{{ app.branch || 'main' }}</code> 分支推送代码时将自动触发构建与滚动部署，无需额外配置 Webhook。
                </div>
              </NAlert>
              <NAlert v-else-if="app.auto_deploy && webhookURL" type="info" style="margin-top: 14px" :show-icon="true">
                <template #header>自动部署 Webhook（手动配置）</template>
                <div>
                  该仓库未覆盖在当前 GitHub App 安装范围内（如自建 Gitea/GitLab 或其他账号）。请将下方地址配置到仓库的 Push Webhook：
                </div>
                <div class="webhook-row">
                  <NCode :code="webhookURL" />
                  <NButton size="tiny" @click="copyWebhook">
                    <template #icon>
                      <NIcon><CopyOutline /></NIcon>
                    </template>
                    复制
                  </NButton>
                </div>
              </NAlert>
              <NAlert v-else type="default" style="margin-top: 14px" :show-icon="false">
                代码推送自动部署未开启，可在右上角「编辑配置」中随时开启。
              </NAlert>
              <div v-if="app.auto_deploy && (app.watch_paths ?? []).length" style="margin-top: 10px; font-size: 13px">
                仅监听目录变更：<span class="mono">{{ (app.watch_paths ?? []).join('、') }}</span>
              </div>
            </template>

            <template v-else-if="app.source_type === 'image' || app.source_type === 'raw_compose'">
              <NAlert v-if="app.auto_deploy && webhookURL" type="info" style="margin-top: 14px" :show-icon="true">
                <template #header>CI / GitHub Actions 自动触发</template>
                <div>
                  支持由 GitHub Actions 在构建并推送新镜像后自动触发主机拉取与滚动替换（可选附带同仓库新 <code>tag</code>）。推荐通过 Bearer Token 请求无密钥路径：
                </div>
                <div class="webhook-row" style="margin-top: 8px">
                  <NCode :code="bearerWebhookURL" />
                  <NButton size="tiny" @click="copyBearerWebhook">复制地址</NButton>
                  <NButton size="tiny" @click="copyWebhookToken">复制 Token</NButton>
                  <NButton size="tiny" type="primary" secondary @click="openWorkflowModal">
                    查看 Actions 工作流模板
                  </NButton>
                </div>
              </NAlert>
              <NAlert v-else type="default" style="margin-top: 14px" :show-icon="false">
                CI 自动更新未开启，可在右上角「编辑配置」中开启并获取 GitHub Actions 工作流模板。
              </NAlert>
            </template>
          </div>
        </NTabPane>

        <NTabPane name="volumes" tab="数据卷备份">
          <div class="overview-scroll vol-tab-pane">
            <NAlert v-if="volumeDiscoveryError" type="warning" :show-icon="true" style="margin-bottom: 8px">
              运行时挂载卷发现失败：{{ volumeDiscoveryError }}。当前展示的是应用声明/静态解析结果，离线导入恢复可能因此无法识别目标卷。
            </NAlert>
            <NAlert v-if="parsedVolumes.length === 0" type="default" :show-icon="false" style="margin-bottom: 4px">
              <template v-if="isCompose">
                尚未发现挂载卷，服务启动后自动发现。
              </template>
              <template v-else>
                未配置挂载卷，可在「编辑配置」中添加（宿主路径:容器路径）。
              </template>
            </NAlert>
            <template v-else>
              <!-- 卡片 1：应用挂载卷 -->
              <NCard size="small" :bordered="false" class="vol-block-card">
                <template #header>
                  <div class="vol-card-title">
                    <span>应用挂载卷</span>
                    <NTag size="small" :bordered="false" round type="info">
                      已发现 {{ parsedVolumes.length }} 个挂载卷
                    </NTag>
                    <NTag v-if="isCompose" size="small" :bordered="false" type="warning">
                      Compose 复合服务
                    </NTag>
                  </div>
                </template>
                <template #header-extra>
                  <NSpace align="center" :size="8">
                    <span v-if="volumeBusy" class="vol-busy-hint">
                      <NIcon class="spinning"><RefreshOutline /></NIcon>
                      快照任务执行中
                    </span>
                    <NButton
                      v-if="canWrite"
                      type="primary"
                      size="small"
                      :disabled="volumeBusy || deploying"
                      @click="openSnapshotModal"
                    >
                      <template #icon>
                        <NIcon><CloudUploadOutline /></NIcon>
                      </template>
                      手动备份
                    </NButton>
                  </NSpace>
                </template>

                <!-- 挂载卷列表（应用声明/探测卷数天然有限，属 §8.2 例外：不分页） -->
                <NDataTable
                  :columns="volumeColumns"
                  :data="parsedVolumes"
                  size="small"
                  :bordered="false"
                />
              </NCard>

              <!-- 卡片 2：备份归档记录 -->
              <NCard size="small" :bordered="false" class="vol-block-card">
                <template #header>
                  <div class="vol-card-title">
                    <span>备份归档记录</span>
                    <NTag v-if="volumeBackupTotal > 0" size="small" :bordered="false" round type="default">
                      共 {{ volumeBackupTotal }} 份
                    </NTag>
                  </div>
                </template>
                <template #header-extra>
                  <NSpace align="center" :size="8">
                    <span v-if="volumeBusy" class="vol-busy-hint">
                      <NIcon class="spinning"><RefreshOutline /></NIcon>
                      每 5 秒自动刷新
                    </span>
                    <NButton
                      v-if="canWrite"
                      size="small"
                      :disabled="volumeBusy || deploying"
                      @click="openUploadRestoreModal"
                    >
                      <template #icon>
                        <NIcon><FolderOutline /></NIcon>
                      </template>
                      离线导入恢复
                    </NButton>
                    <NButton size="small" :loading="volumeListLoading" @click="refreshVolumeBackups">
                      <template #icon>
                        <NIcon><RefreshOutline /></NIcon>
                      </template>
                      刷新归档
                    </NButton>
                  </NSpace>
                </template>

                <div class="vol-archive-table-wrap">
                  <NDataTable
                    :columns="volArchiveColumns"
                    :data="volumeBackups"
                    size="small"
                    :bordered="false"
                    :loading="volumeListLoading"
                    :scroll-x="1496"
                    :row-key="(r: VolumeArchive) => r.id"
                  >
                    <template #empty>
                      <NEmpty description="暂无备份归档" size="small" />
                    </template>
                  </NDataTable>
                  <div class="table-pagination-bar">
                    <NPagination
                      :page="volumePage"
                      :page-size="volumePageSize"
                      :item-count="volumeBackupTotal"
                      :page-sizes="[10, 20, 50]"
                      show-size-picker
                      @update:page="changeVolumePage"
                      @update:page-size="changeVolumePageSize"
                    />
                  </div>
                </div>
              </NCard>

              <!-- 卡片 3：定时备份计划 -->
              <NCard size="small" :bordered="false" class="vol-block-card">
                <template #header>
                  <div class="vol-card-title">
                    <span>定时备份计划</span>
                    <NTag v-if="appBackupJobs.length > 0" size="small" :bordered="false" round type="default">
                      {{ appBackupJobs.length }} 个计划
                    </NTag>
                  </div>
                </template>
                <template #header-extra>
                  <NSpace :size="8" align="center">
                    <NButton v-if="canWrite" size="small" @click="openJobModal()">
                      <template #icon>
                        <NIcon><AddOutline /></NIcon>
                      </template>
                      新建备份计划
                    </NButton>
                    <NButton size="small" :loading="backupJobsLoading" @click="refreshBackupJobs">
                      <template #icon>
                        <NIcon><RefreshOutline /></NIcon>
                      </template>
                      刷新
                    </NButton>
                    <NButton size="small" quaternary @click="$router.push('/snapshots')">备份中心</NButton>
                  </NSpace>
                </template>

                <NDataTable
                  :columns="backupJobColumns"
                  :data="appBackupJobsSorted"
                  size="small"
                  :bordered="false"
                  :loading="backupJobsLoading"
                  :scroll-x="1140"
                  :row-key="(r: BackupJob) => r.id"
                >
                  <template #empty>
                    <NEmpty description="暂无备份计划" size="small" />
                  </template>
                </NDataTable>
              </NCard>

              <!-- 模态框：编辑/新建任务 -->
              <NModal
                v-model:show="showJobModal"
                preset="card"
                :title="editingJobId ? '编辑备份计划' : '新建备份计划'"
                style="width: 560px; max-width: 94vw"
                :closable="true"
                :mask-closable="true"
              >
                <NForm label-placement="top">
                  <NFormItem label="任务名称" required>
                    <NInput v-model:value="jobForm.name" placeholder="如 每日凌晨备份数据卷" />
                  </NFormItem>
                  <NFormItem label="目标卷" required>
                    <div class="appvol-select-col">
                      <NSelect
                        v-model:value="jobForm.targets"
                        multiple
                        clearable
                        :options="parsedVolumes.map((v) => ({ label: v.service ? `[${v.service}] ${v.spec}` : v.spec, value: v.spec }))"
                        :disabled="jobForm.allVolumes"
                        :placeholder="jobForm.allVolumes ? '全部挂载卷' : '选择要备份的卷（可多选）'"
                      />
                      <NCheckbox v-model:checked="jobForm.allVolumes">
                        全部挂载卷（新增卷自动纳入备份）
                      </NCheckbox>
                    </div>
                  </NFormItem>
                  <NFormItem label="备份位置" required>
                    <NSelect
                      v-model:value="jobForm.storage_target"
                      :options="jobStorageOptions"
                      placeholder="请选择备份位置"
                      :disabled="jobStorageOptions.length === 0"
                    />
                  </NFormItem>
                  <NAlert v-if="jobStorageOptions.length === 0" type="warning" style="margin-bottom: 12px">
                    还没有 S3 存储目标，应用数据卷归档仅支持 S3。请先到「快照备份 → S3 存储」添加。
                  </NAlert>
                  <div class="vol-modal-row">
                    <NFormItem label="定时计划（Cron 5 段）" style="flex: 1; min-width: 0">
                      <NInput v-model:value="jobForm.cron" placeholder="0 3 * * *（留空仅手动）" class="mono-font" />
                    </NFormItem>
                    <NFormItem label="保留份数" style="flex-shrink: 0; width: 140px">
                      <NInputNumber v-model:value="jobForm.retention" :min="1" :max="100" style="width: 100%" />
                    </NFormItem>
                  </div>
                  <NFormItem label="启用定时调度">
                    <NSwitch v-model:value="jobForm.enabled" />
                  </NFormItem>
                </NForm>
                <template #footer>
                  <NSpace justify="end">
                    <NButton @click="showJobModal = false">取消</NButton>
                    <NButton type="primary" :loading="savingJob" :disabled="jobStorageOptions.length === 0" @click="submitJob">保存</NButton>
                  </NSpace>
                </template>
              </NModal>

              <!-- 模态框：恢复快照 -->
              <NModal
                v-model:show="showRestoreModal"
                preset="card"
                title="恢复挂载卷快照"
                style="width: 580px; max-width: 94vw"
                :closable="true"
                :mask-closable="true"
              >
                <NAlert type="warning" :bordered="false" style="margin-bottom: 14px">
                  将<strong>自动停止应用容器</strong>，用归档数据覆盖挂载卷（覆盖前保留当前状态安全副本），完成后自动重启。
                </NAlert>
                <NForm label-placement="top">
                  <NFormItem label="归档信息">
                    <div class="mono-font" style="font-size: 13px">
                      ID: {{ restoreTargetArchive?.id }}
                      <span v-if="restoreTargetArchive?.size" style="margin-left: 8px">大小: {{ formatBytes(restoreTargetArchive.size) }}</span>
                    </div>
                  </NFormItem>
                  <NFormItem v-if="restoreTargetArchive && restoreTargetArchive.volumes && restoreTargetArchive.volumes.length > 1" label="恢复范围（多卷快照）">
                    <NCheckboxGroup v-model:value="restoreSelectedVolumes">
                      <NSpace vertical :size="6">
                        <NCheckbox
                          v-for="v in restoreTargetArchive.volumes"
                          :key="v.volume_spec"
                          :value="v.volume_spec"
                        >
                          <span class="mono-font">
                            <NTag v-if="v.service" size="tiny" :bordered="false" type="info" style="margin-right: 4px">{{ v.service }}</NTag>
                            {{ v.volume_spec }}
                          </span>
                        </NCheckbox>
                      </NSpace>
                    </NCheckboxGroup>
                    <p class="muted tip-hint" style="margin-top: 4px">
                      留空或全选恢复全部挂载卷。
                    </p>
                  </NFormItem>
                  <NFormItem label="纯净回滚选项">
                    <NCheckbox v-model:checked="restoreCleanOption">
                      清空现有卷目录残留文件（推荐，纯净快照回滚）
                    </NCheckbox>
                    <p class="muted tip-hint" style="margin-top: 4px">
                      解压前清空卷目录残留文件，彻底回滚到快照时刻。
                    </p>
                  </NFormItem>
                </NForm>
                <template #footer>
                  <NSpace justify="end">
                    <NButton @click="showRestoreModal = false">取消</NButton>
                    <NButton
                      type="warning"
                      :loading="restoringArchive === restoreTargetArchive?.id"
                      @click="doRestoreArchive"
                    >
                      确认开始恢复
                    </NButton>
                  </NSpace>
                </template>
              </NModal>

              <!-- 模态框：手动数据卷备份 -->
              <NModal
                v-model:show="showSnapshotModal"
                preset="card"
                title="手动数据卷备份"
                style="width: 540px; max-width: 94vw"
                :closable="true"
                :mask-closable="true"
              >
                <NAlert type="info" :show-icon="false" style="margin-bottom: 14px">
                  即时创建数据卷快照（安全副本），用于升级、维护或日常备份，不影响定时备份计划。
                </NAlert>
                <NForm label-placement="top">
                  <NFormItem label="备份范围（目标挂载卷）" required>
                    <div class="appvol-select-col">
                      <NSelect
                        v-model:value="selectedVolumeSpecs"
                        multiple
                        clearable
                        :options="parsedVolumes.map((v) => ({ label: v.service ? `[${v.service}] ${v.spec}` : v.spec, value: v.spec }))"
                        :disabled="snapshotAllVolumes"
                        :placeholder="snapshotAllVolumes ? '全部挂载卷（整应用快照）' : '选择要快照的卷（可多选）'"
                      />
                      <NCheckbox v-model:checked="snapshotAllVolumes">
                        全部挂载卷（整应用快照，推荐）
                      </NCheckbox>
                    </div>
                  </NFormItem>
                  <NFormItem label="备份存储位置" required>
                    <NSelect
                      v-model:value="selectedBackupTargetId"
                      :options="backupTargetOptions"
                      placeholder="请选择备份位置"
                    />
                  </NFormItem>
                  <NFormItem label="写入一致性模式" required>
                    <NSelect
                      v-model:value="backupConsistencyMode"
                      :options="consistencyOptions"
                    />
                    <template #feedback>
                      <span class="tip-hint">
                        在线快照不中断服务；写暂停短暂挂起写入；停机冷备安全停止容器打包后自动恢复。
                      </span>
                    </template>
                  </NFormItem>
                  <NFormItem label="备注说明">
                    <NInput
                      v-model:value="volBackupNote"
                      placeholder="可选，如 升级前数据冷备"
                      :maxlength="200"
                      show-count
                    />
                  </NFormItem>
                </NForm>
                <template #footer>
                  <NSpace justify="end">
                    <NButton @click="showSnapshotModal = false">取消</NButton>
                    <NButton
                      type="primary"
                      :loading="backingVolumes"
                      :disabled="!selectedBackupTargetId || volumeBusy || deploying || (!snapshotAllVolumes && selectedVolumeSpecs.length === 0)"
                      @click="doBackupVolumes"
                    >
                      开始快照备份
                    </NButton>
                  </NSpace>
                </template>
              </NModal>

              <!-- 模态框：离线备份上传与恢复 -->
              <NModal
                v-model:show="showUploadRestoreModal"
                preset="card"
                title="离线备份上传与恢复"
                style="width: 760px; max-width: 94vw"
                :closable="true"
                :mask-closable="true"
              >
                <NAlert type="info" :bordered="false" style="margin-bottom: 14px">
                  应急灾备流程：单份文件 ≤ 2GB，支持上传整应用快照或单卷归档（.tar/.tar.gz/.tgz）。控制端将自动解析文件结构并匹配挂载卷，恢复时将<strong>停止容器并覆盖现有数据</strong>。
                </NAlert>
                <NSpace vertical :size="12">
                  <div class="vol-upload-action-row">
                    <NUpload
                      v-model:file-list="scanFileList"
                      :multiple="true"
                      :max="VOLUME_UPLOAD_PAIR_CAP"
                      accept=".tar,.tar.gz,.tgz,application/x-tar,application/gzip"
                      :custom-request="handleScanFileSelect"
                      :show-upload-button="false"
                      :disabled="restoreConfirming"
                    >
                      <NButton size="small" :disabled="restoreConfirming">
                        <template #icon><NIcon><FolderOutline /></NIcon></template>
                        选择备份文件
                      </NButton>
                    </NUpload>
                    <NButton
                      type="primary"
                      size="small"
                      :loading="scanning"
                      :disabled="scanFileList.length === 0 || restoreConfirming"
                      @click="doScanUpload"
                    >
                      <template #icon><NIcon><CloudUploadOutline /></NIcon></template>
                      上传并识别（{{ scanFileList.length }} 份）
                    </NButton>
                  </div>

                  <div v-if="scanRows.length === 0 && scanFileList.length === 0" class="vol-upload-empty-hint">
                    暂未选择离线备份文件，支持上传整应用快照或单卷归档（.tar / .tar.gz / .tgz）
                  </div>

                  <div v-if="scanRows.length > 0" class="vol-restore-summary">
                    <span class="vol-restore-summary-text">
                      已识别 <strong>{{ scanRows.length }}</strong> 份文件，合计 {{ formatBytes(scanRowsTotalSize) }}；请核对每份文件的目标挂载卷
                    </span>
                    <NTag size="small" :bordered="false" :type="scanRowsReady ? 'success' : 'warning'">
                      {{ scanRowsReady ? '配对完成' : scanRowsIssue === 'conflict' ? '目标卷重复' : '存在未配对文件' }}
                    </NTag>
                  </div>
                  <div v-if="scanRows.length > 0 && restoreBlockedReason" class="vol-restore-issue-hint">
                    {{ restoreBlockedReason }}
                  </div>

                  <!-- DESIGN.md §9.4 例外：弹窗内辅助性小列表，行数硬上限 10 份
                       （VOLUME_UPLOAD_PAIR_CAP），允许固定 max-height 限高且不分页。 -->
                  <div v-if="scanRows.length > 0" class="vol-restore-list">
                    <div
                      v-for="(row, idx) in scanRows"
                      :key="row.key"
                      class="vol-pair-row"
                    >
                      <div class="vol-scan-file">
                        <span class="vol-scan-name mono-font" :title="row.filename">{{ row.filename }}</span>
                        <span class="vol-scan-size">{{ formatBytes(row.size) }}</span>
                        <NTag size="small" :bordered="false" :type="scanRowMatchTagType(row)">
                          {{ scanRowMatchText(row) }}
                        </NTag>
                      </div>
                      <div v-if="row.snapshot" class="vol-scan-targets">
                        <span class="vol-scan-targets-label">恢复到</span>
                        <NCheckboxGroup v-model:value="row.specs" :disabled="restoreConfirming">
                          <NCheckbox
                            v-for="m in row.matched"
                            :key="m.volume_spec"
                            :value="m.volume_spec"
                            :label="m.volume_spec"
                          />
                        </NCheckboxGroup>
                        <span v-if="row.matched.length === 0" class="vol-scan-hint">
                          快照内没有匹配的挂载卷
                        </span>
                      </div>
                      <div v-else class="vol-scan-targets">
                        <span class="vol-scan-targets-label">恢复到</span>
                        <NSelect
                          v-model:value="row.specs[0]"
                          class="vol-pair-spec"
                          size="small"
                          :disabled="restoreConfirming"
                          :options="volumeOptions()"
                          :placeholder="row.match === 'none' ? '未能自动识别，请选择目标挂载卷' : '选择要恢复到的目标挂载卷'"
                        />
                      </div>
                      <NButton quaternary size="small" :disabled="restoreConfirming" @click="removeScanRow(idx)">
                        移除
                      </NButton>
                    </div>
                  </div>
                </NSpace>
                <template #footer>
                  <div class="vol-restore-footer">
                    <!-- 破坏性操作的二次确认就地展开在页脚，不再用浮层气泡遮挡待核对的文件列表 -->
                    <NAlert
                      v-if="restoreConfirming"
                      type="warning"
                      :bordered="false"
                      class="vol-restore-confirm"
                    >
                      <template #header>
                        确认恢复这 {{ scanRows.length }} 份文件？
                      </template>
                      将停止容器，用备份内容覆盖目标挂载卷的现有数据，完成后自动重启；任一文件校验或解包失败则整批取消，不产生部分导入。
                      <div v-if="restoreBlockedReason" class="vol-restore-confirm-issue">
                        {{ restoreBlockedReason }}
                      </div>
                    </NAlert>
                    <NSpace justify="end" :size="10">
                      <template v-if="!restoreConfirming">
                        <NButton @click="closeUploadRestoreModal">
                          {{ scanRows.length > 0 ? '取消' : '关闭' }}
                        </NButton>
                        <NButton
                          v-if="scanRows.length > 0"
                          type="warning"
                          :disabled="!scanRowsReady || volumeBusy || deploying"
                          @click="restoreConfirming = true"
                        >
                          确认并开始恢复（{{ scanRows.length }} 份文件）
                        </NButton>
                      </template>
                      <template v-else>
                        <NButton :disabled="uploadingRestore" @click="restoreConfirming = false">
                          返回核对
                        </NButton>
                        <NButton
                          type="error"
                          :loading="uploadingRestore"
                          :disabled="!scanRowsReady || volumeBusy || deploying"
                          @click="doCommitRestore"
                        >
                          确认恢复
                        </NButton>
                      </template>
                    </NSpace>
                  </div>
                </template>
              </NModal>
            </template>
          </div>
        </NTabPane>

        <NTabPane name="deployments" tab="部署历史">
          <div class="deployments-pane">
            <div class="deploy-toolbar">
              <div class="deploy-summary">
                <span class="deploy-total">共 {{ total }} 次部署</span>
                <template v-if="activeDeploymentCount > 0">
                  <NTag type="info" size="small" :bordered="false">
                    {{ activeDeploymentCount }} 个进行中
                  </NTag>
                  <span class="deploy-hint">状态与日志每 2 秒自动刷新</span>
                </template>
                <span v-else-if="newestDeployment" class="deploy-hint">
                  最近一次 {{ formatTime(newestDeployment.started_at) }}
                </span>
              </div>
              <NSpace :size="8" align="center">
                <NButton
                  v-if="triggerEvents.length > 0 || app?.auto_deploy"
                  size="small"
                  @click="showTriggerDrawer = true"
                >
                  触发诊断<template v-if="triggerEvents.length">（{{ triggerEvents.length }}）</template>
                </NButton>
                <NButton size="small" :loading="loading" @click="reloadDeployments">
                  <template #icon>
                    <NIcon><RefreshOutline /></NIcon>
                  </template>
                  刷新
                </NButton>
              </NSpace>
            </div>

            <!-- 表头与分页固定、仅数据区滚动（AGENTS.md 8.2）。
              早前这里把 NDataTable 直接塞进 flex 列，表格没有 flex: 1，
              flex-height 拿到的可用高度是 0：只剩表头和分页条，所有
              记录都渲染在 0 高的滚动区里，整块看起来完全是空的。 -->
            <NCard size="small" :bordered="false" class="deploy-card table-flex-fill">
              <NDataTable
                flex-height
                size="small"
                :bordered="false"
                :columns="columns"
                :data="deployments"
                :loading="loading"
                :row-key="(r: Deployment) => r.id"
                :scroll-x="1120"
              >
                <template #empty>
                  <NEmpty :description="loading ? '正在加载部署记录…' : '还没有部署记录'">
                    <template #extra>
                      <NButton
                        v-if="canWrite && !loading"
                        size="small"
                        type="primary"
                        :loading="acting"
                        @click="doDeploy(false)"
                      >
                        立即部署
                      </NButton>
                    </template>
                  </NEmpty>
                </template>
              </NDataTable>
              <div class="table-pagination-bar">
                <NPagination
                  :page="page"
                  :page-size="pageSize"
                  :item-count="total"
                  :page-sizes="[10, 20, 50]"
                  show-size-picker
                  @update:page="changeDeployPage"
                  @update:page-size="changeDeployPageSize"
                />
              </div>
            </NCard>

            <NDrawer v-model:show="showTriggerDrawer" :width="560" placement="right">
              <NDrawerContent closable>
                <template #header>
                  <NSpace align="center" justify="space-between" :size="8" style="width: 100%">
                    <NSpace align="center" :size="8">
                      <span>自动触发与跳过诊断日志</span>
                      <NTag size="tiny" :bordered="false">{{ triggerEvents.length }}</NTag>
                    </NSpace>
                    <NButton size="tiny" secondary :loading="loadingTriggers" @click="loadTriggerEvents">
                      刷新
                    </NButton>
                  </NSpace>
                </template>
                <div v-if="triggerEvents.length === 0" class="deploy-hint">
                  暂无推送或 CI Webhook 触发记录（收到 GitHub Push 或 Webhook 请求后自动记录触发 / 跳过原因）
                </div>
                <div v-else class="trigger-list">
                  <div v-for="ev in triggerEvents" :key="ev.id" class="trigger-row">
                    <NSpace align="center" :size="8" style="min-width: 0; flex: 1">
                      <NTag
                        size="tiny"
                        :type="ev.outcome === 'triggered' ? 'success' : ev.outcome === 'rejected' ? 'error' : 'warning'"
                        :bordered="false"
                      >
                        {{ ev.outcome === 'triggered' ? '已触发' : ev.outcome === 'rejected' ? '已拒绝' : '已跳过' }}
                      </NTag>
                      <NTag size="tiny" :bordered="false">{{ ev.source }}</NTag>
                      <span v-if="ev.ref" class="mono">{{ ev.ref }}</span>
                      <span v-if="ev.commit" class="mono">{{ ev.commit }}</span>
                      <span class="trigger-reason">{{ ev.reason || '-' }}</span>
                    </NSpace>
                    <NSpace align="center" :size="8" style="flex-shrink: 0">
                      <span v-if="ev.actor" class="deploy-hint">{{ ev.actor }}</span>
                      <span class="deploy-hint mono">{{ fmtDateTime(ev.created_at) }}</span>
                    </NSpace>
                  </div>
                </div>
              </NDrawerContent>
            </NDrawer>
          </div>
        </NTabPane>

        <!-- show:lazy：页签切走后组件常驻，保住选中容器 / 筛选 / 滚动位置（AGENTS.md §8.4）；
             外层只负责撑高，滚动交给组件内唯一的 .log-box（DESIGN.md §9.7 单一滚动源）。 -->
        <NTabPane name="logs" tab="运行日志" display-directive="show:lazy">
          <div class="overview-scroll logs-pane-scroll">
            <AppRuntimeLogs :app="app" :active="activeTab === 'logs'" :can-write="canWrite" />
          </div>
        </NTabPane>

        <NTabPane name="proxy" tab="域名与反代">
          <div class="overview-scroll">
            <NAlert
              v-if="boundDomains.length"
              type="success"
              :show-icon="true"
              style="margin-bottom: 14px"
            >
              <template #header>已绑定 {{ boundDomains.length }} 个域名</template>
              <div style="margin-bottom: 6px">
                <NSpace :size="6" :wrap="true">
                  <NTag
                    v-for="b in (app.proxy_domains || [{ domain: app.domain || '', cert_id: '', auto: false }])"
                    :key="b.domain"
                    size="small"
                    type="success"
                    :bordered="false"
                  >
                    {{ b.domain }}
                    <span v-if="b.cert_id && certMap.get(b.cert_id)" style="opacity: 0.8; margin-left: 4px">
                      ({{ b.auto ? '自动匹配：' : '' }}{{ certMap.get(b.cert_id)?.domains.join(', ') || b.cert_id }})
                    </span>
                  </NTag>
                </NSpace>
              </div>
              反代模式：{{ app.proxy_mode === 'gateway' ? '网关统一入口' : '节点本地' }}，上游：{{ app.proxy_upstream }}
            </NAlert>
            <NAlert
              v-else
              type="default"
              :show-icon="false"
              style="margin-bottom: 14px"
            >
              尚未绑定域名。绑定后 Watchman 会自动把证书与 Nginx 反代配置下发到目标主机并热加载。
            </NAlert>

            <!-- 流量拓扑：让用户直观看到公网流量如何到达内网应用 -->
            <div v-if="boundDomains.length" class="topology-box">
              <div class="topology-line">
                <div class="topology-node">
                  <div class="topology-label">公网用户</div>
                  <div class="topology-value">{{ boundDomains.join(', ') }}</div>
                </div>
                <div class="topology-arrow">-&gt;</div>
                <div class="topology-node">
                  <div class="topology-label">
                    {{ app.proxy_mode === 'gateway' ? '网关节点（Nginx / SSL 终止）' : '应用主机（Nginx / SSL 终止）' }}
                  </div>
                  <div class="topology-value">
                    {{ gatewayHostname || appHostname }}
                  </div>
                </div>
                <div v-if="app.proxy_mode === 'gateway'" class="topology-arrow">
                  {{ gatewayUpstreamIsMesh ? 'Tailscale 组网' : '直连' }}
                </div>
                <div class="topology-node">
                  <div class="topology-label">应用容器</div>
                  <div class="topology-value">{{ app.container_name || app.name }}（{{ app.proxy_upstream }}）</div>
                </div>
              </div>
              <div v-if="app.proxy_mode === 'gateway'" class="topology-hint">
                <template v-if="gatewayUpstreamIsMesh">
                  应用主机无需公网 IP：公网流量在网关主机卸载 TLS 后，经 Tailscale 组网转发到应用容器的上游端口。
                </template>
                <template v-else>
                  公网流量在网关主机卸载 TLS 后，经公网/内网 IP 直连转发到应用容器（未走异地组网）。
                </template>
              </div>
            </div>

            <NForm label-placement="top" style="max-width: 680px">
              <NFormItem label="域名（证书默认自动匹配）" required>
                <div style="width: 100%">
                  <NSpace vertical style="width: 100%">
                    <div
                      v-for="(row, idx) in proxyForm.domains"
                      :key="row.id"
                      style="display: flex; gap: 8px; align-items: flex-start; margin-bottom: 6px"
                    >
                      <div style="flex: 1; min-width: 0">
                        <NInput
                          v-model:value="row.domain"
                          placeholder="api.example.com"
                          @input="onProxyDomainInput(row)"
                        />
                        <div v-if="row.loading" class="proxy-domain-status">探测证书覆盖中…</div>
                        <div v-else-if="row.error" class="proxy-domain-status is-error">{{ row.error }}</div>
                        <div
                          v-else-if="row.domain.trim() && proxyDomainHint(row).text"
                          class="proxy-domain-status"
                          :class="`is-${proxyDomainHint(row).tone}`"
                        >
                          {{ proxyDomainHint(row).text }}
                        </div>
                        <div style="display: flex; align-items: center; gap: 8px; margin-top: 6px">
                          <NSwitch
                            :value="row.https"
                            size="small"
                            @update:value="(v: boolean) => { row.https = v; onProxyHttpsChange(row) }"
                          />
                          <span style="font-size: 13px">HTTPS</span>
                          <span v-if="row.https" class="field-hint tip-hint">无可用证书时先按 HTTP 绑定，证书后台签发成功后自动升级</span>
                          <span v-else class="field-hint tip-hint">仅 HTTP 访问，不匹配也不签发证书</span>
                        </div>
                        <div v-if="row.https" style="display: flex; align-items: center; gap: 8px; margin-top: 4px">
                          <NSwitch v-model:value="row.force_https" size="small" />
                          <span style="font-size: 13px">强制 HTTPS</span>
                          <span v-if="!row.force_https" class="field-hint tip-hint">关闭后 http:// 直接访问，不跳转 https</span>
                        </div>
                      </div>
                      <NButton quaternary type="error" @click="removeProxyDomain(idx)">
                        删除
                      </NButton>
                    </div>
                    <div style="display: flex; align-items: center; gap: 8px">
                      <NButton dashed size="small" @click="addProxyDomain">添加域名</NButton>
                      <span class="field-hint tip-hint">证书默认自动匹配覆盖该域名的可用证书，无需逐个选择</span>
                    </div>

                    <!-- 高级：手动指定证书（默认自动匹配，仅特殊场景需要逐个覆盖） -->
                    <NCollapse v-if="proxyActiveDomains.length > 0">
                      <NCollapseItem title="高级：手动指定证书" name="cert-override">
                        <NSpace vertical style="width: 100%">
                          <span class="field-hint tip-hint">默认按域名自动匹配当前可用的覆盖证书；这里可逐域名改用其他证书（如专用多 SAN 证书）。</span>
                          <div
                            v-for="row in proxyActiveDomains"
                            :key="row.id"
                            style="display: flex; gap: 8px; align-items: center"
                          >
                            <span style="min-width: 180px; font-size: 13px">{{ row.domain.trim() }}</span>
                            <NSelect
                              v-model:value="row.cert_id"
                              :options="certOverrideOptions"
                              filterable
                              style="flex: 1"
                            />
                          </div>
                        </NSpace>
                      </NCollapseItem>
                    </NCollapse>

                    <!-- 后台待生效绑定：域名已按 HTTP 生效，证书签发成功后自动升级 HTTPS -->
                    <NAlert
                      v-if="proxyPending"
                      :type="proxyPending.status === 'failed' ? 'warning' : 'info'"
                      size="small"
                      :show-icon="true"
                    >
                      <template #header>
                        {{
                          proxyPending.status === 'failed'
                            ? '证书签发失败，域名仍以 HTTP 提供服务'
                            : proxyPending.merge_cert_id
                              ? '正在并入已有证书（扩签），原域名 HTTPS 正常服务'
                              : '证书后台签发中，域名已按 HTTP 生效'
                        }}
                      </template>
                      {{ proxyPendingDomainNames.join('、') }}：
                      <template v-if="proxyPending.status === 'failed'">
                        {{ proxyPending.error || '证书签发未完成' }}。站点当前仅 HTTP 可访问，可稍后重新签发，成功后自动启用 HTTPS。
                      </template>
                      <template v-else-if="proxyPending.merge_cert_id">
                        正在将新域名并入已有证书（扩签），原证书在签发期间继续服务，成功后自动启用 HTTPS，无需停留等待。
                      </template>
                      <template v-else-if="proxyPending.separate_certs && (proxyPending.task_ids?.length ?? 0) > 1">
                        正在按域名各自独立签发证书（共 {{ proxyPending.task_ids!.length }} 个任务），全部完成后自动启用 HTTPS，无需停留等待。
                      </template>
                      <template v-else>
                        证书正在后台签发，成功后自动启用 HTTPS，无需停留等待。
                      </template>
                      <div style="margin-top: 8px">
                        <NSpace>
                          <template v-if="(proxyPending.task_ids?.length ?? 0) > 1">
                            <NButton
                              v-for="(tid, idx) in proxyPending.task_ids"
                              :key="tid"
                              size="small"
                              secondary
                              type="primary"
                              @click="openTaskLog(tid, proxyPendingDomainNames)"
                            >
                              查看签发日志 #{{ idx + 1 }}
                            </NButton>
                          </template>
                          <NButton
                            v-else
                            size="small"
                            secondary
                            type="primary"
                            :disabled="!proxyPending.task_id"
                            @click="openTaskLog(proxyPending.task_id || '', proxyPendingDomainNames)"
                          >
                            查看签发日志
                          </NButton>
                          <NButton
                            v-if="proxyPending.status === 'failed'"
                            size="small"
                            type="primary"
                            secondary
                            :loading="savingProxy"
                            @click="retryPendingIssue"
                          >
                            重新签发
                          </NButton>
                          <NButton size="small" @click="router.push('/certs')">
                            前往证书中心
                          </NButton>
                        </NSpace>
                      </div>
                    </NAlert>

                    <!-- 保存时自动签发配置（与创建页同一套编排） -->
                    <template v-if="proxyAutoDomains.length > 0">
                      <NAlert type="info" size="small" :show-icon="true">
                        <template #header>部分域名暂无可用证书</template>
                        <template v-if="issueMode === 'merge' && effectiveMergeCert">
                          保存后这些域名（{{ proxyAutoDomains.map((r) => r.domain.trim()).join('、') }}）会先以 HTTP 生效，后台并入已有证书扩签（原域名 HTTPS 不断服），成功后自动升级为 HTTPS，无需停留等待。
                        </template>
                        <template v-else-if="issueMode === 'bundle' && proxyAutoDomains.length > 1">
                          保存后这些域名（{{ proxyAutoDomains.map((r) => r.domain.trim()).join('、') }}）会先以 HTTP 生效，证书在后台合并签发为一张多 SAN 证书，成功后自动升级为 HTTPS，无需停留等待。
                        </template>
                        <template v-else-if="proxyAutoDomains.length > 1">
                          保存后这些域名（{{ proxyAutoDomains.map((r) => r.domain.trim()).join('、') }}）会先以 HTTP 生效，后台按域名各自独立签发证书（共 {{ proxyAutoDomains.length }} 张），全部完成后自动升级为 HTTPS，无需停留等待。
                        </template>
                        <template v-else>
                          保存后该域名（{{ proxyAutoDomains.map((r) => r.domain.trim()).join('、') }}）会先以 HTTP 生效，证书在后台自动签发，成功后自动升级为 HTTPS，无需停留等待。
                        </template>
                      </NAlert>
                      <NAlert v-if="!canIssue" type="warning" size="small" :show-icon="true">
                        <template #header>当前账号无证书签发权限</template>
                        保存时会先以 HTTP 绑定；缺失域名请联系管理员签发，或在高级中手动指定已有证书。
                      </NAlert>
                      <NAlert v-else-if="issueAccounts.length === 0" type="warning" size="small" :show-icon="true">
                        <template #header>尚未配置 ACME 账户</template>
                        请先到证书中心创建 ACME 账户，再回到本页保存（或在高级中为域名手动指定已有证书）。
                        <NButton
                          size="tiny"
                          secondary
                          type="primary"
                          style="margin-left: 8px"
                          @click="router.push('/certs')"
                        >
                          前往证书中心
                        </NButton>
                      </NAlert>
                      <template v-else>
                        <div v-if="mergeableCerts.length > 0 || proxyAutoDomains.length > 1" style="display: flex; flex-direction: column; gap: 6px">
                          <NRadioGroup v-model:value="issueMode" size="small">
                            <NSpace>
                              <NRadio value="separate">
                                {{ proxyAutoDomains.length > 1 ? `不合并，各域名独立签发（共 ${proxyAutoDomains.length} 张）` : '新建独立证书（不合并）' }}
                              </NRadio>
                              <NRadio v-if="proxyAutoDomains.length > 1" value="bundle">合并签发为一张新多 SAN 证书</NRadio>
                              <NRadio v-if="mergeableCerts.length > 0" value="merge">并入本应用已有证书（扩签）</NRadio>
                            </NSpace>
                          </NRadioGroup>
                          <NSelect
                            v-if="issueMode === 'merge' && mergeableCerts.length > 1"
                            v-model:value="mergeCertId"
                            :options="mergeCertOptions"
                            size="small"
                            placeholder="选择要并入的证书"
                          />
                          <span v-if="issueMode === 'merge' && effectiveMergeCert" class="field-hint tip-hint">
                            合并后共 {{ mergedPreviewDomains.length }} 个域名（{{ mergedPreviewDomains.join('、') }}），扩签期间原域名 HTTPS 不断服。
                          </span>
                        </div>
                        <NSelect
                          v-model:value="issueAccountId"
                          :options="accountOptions"
                          size="small"
                          placeholder="选择 ACME 账户"
                        />
                        <NRadioGroup v-model:value="issueChallenge" size="small">
                          <NSpace>
                            <NRadio value="">自动推荐</NRadio>
                            <NRadio value="http-01">HTTP-01</NRadio>
                            <NRadio value="dns-01">DNS-01</NRadio>
                          </NSpace>
                        </NRadioGroup>
                        <NAlert
                          v-if="issueChallenge === 'dns-01' && !dnsConfigReady"
                          type="warning"
                          size="small"
                          :show-icon="true"
                        >
                          <template #header>DNS-01 需要 dns-mng 集成</template>
                          自动 DNS 验证依赖证书中心的 dns-mng 集成（自动添加/清理 TXT 解析），尚未配置。
                          <NButton
                            size="tiny"
                            secondary
                            type="primary"
                            style="margin-left: 8px"
                            @click="router.push('/certs')"
                          >
                            前往配置
                          </NButton>
                        </NAlert>
                        <span class="field-hint tip-hint">
                          HTTP-01 验证经域名服务主机（本页反代所在主机）临时转发到控制端应答，要求该主机 80 端口可达且能访问控制端地址；通配符域名仍只能选 DNS-01（需 dns-mng 自动解析）。
                        </span>
                      </template>
                      <span class="field-hint tip-hint">
                        通配符域名（如 *.example.com）不支持在线自动签发：请先到
                        <a @click.prevent="router.push('/certs')">证书中心</a>
                        手动 DNS-01 签发后，回到本页保存（或在上方高级中直接指定）。
                      </span>
                    </template>
                  </NSpace>
                </div>
              </NFormItem>
              <NFormItem label="反代模式">
                <NSpace vertical style="width: 100%">
                  <NRadioGroup v-model:value="proxyForm.mode">
                    <NRadio value="local">节点本地（应用所在主机运行反代）</NRadio>
                    <NRadio value="gateway">统一网关（公网网关主机反代穿透到应用）</NRadio>
                  </NRadioGroup>
                  <NSelect
                    v-if="proxyForm.mode === 'gateway'"
                    v-model:value="proxyForm.gateway_host_id"
                    :options="hostOptions"
                    placeholder="选择作为反代网关的主机（可走组网或直连，将自动初始化反代容器）"
                    filterable
                  />
                  <span v-if="proxyForm.mode === 'gateway'" class="field-hint tip-hint">
                    网关主机不能是应用主机自身；到应用主机可走异地组网（双方均在组网内）或直连（公网/内网 IP），组网非必需
                  </span>
                </NSpace>
              </NFormItem>
              <NFormItem label="上游地址（可选，默认自动计算）">
                <NInput v-model:value="proxyForm.upstream" placeholder="127.0.0.1:8080" />
              </NFormItem>
              <NFormItem label="WebSocket 支持">
                <NSwitch v-model:value="proxyForm.websocket" />
              </NFormItem>
              <NSpace>
                <NButton type="primary" :loading="savingProxy" @click="() => doBindProxy()">
                  {{ proxyActionLabel || '下发并绑定' }}
                </NButton>
                <NPopconfirm v-if="boundDomains.length" @positive-click="doUnbindProxy">
                  <template #trigger>
                    <NButton secondary type="error" :loading="savingProxy">解除绑定</NButton>
                  </template>
                  确定解除 {{ boundDomains.join(', ') }} 的反代绑定？
                </NPopconfirm>
              </NSpace>
            </NForm>
          </div>
        </NTabPane>

        <NTabPane name="forward" tab="组网端口转发">
          <div class="overview-scroll">
            <NAlert
              v-if="app.mesh_forward_enabled"
              type="success"
              :show-icon="true"
              style="margin-bottom: 14px"
            >
              <template #header>组网端口转发已启用</template>
              入口：{{ forwardHostname || app.mesh_forward_host_id }}:{{ app.mesh_forward_entry_port }}，
              转发目标：{{ app.mesh_forward_target || (app.mesh_forward_target_port ? `${appHostMeshIP || appHostname}:${app.mesh_forward_target_port}` : '-') }}
            </NAlert>
            <NAlert
              v-else
              type="default"
              :show-icon="false"
              style="margin-bottom: 14px"
            >
              未启用组网端口转发。启用后，系统将在选定的入口主机（如具有公网 IP 的中继节点）上运行 socat 容器，通过异地组网或直连将 4 层 TCP 端口流量转发至本应用。
            </NAlert>

            <!-- 流量拓扑：4层 TCP 端口转发链路 -->
            <div v-if="app.mesh_forward_enabled" class="topology-box" style="margin-bottom: 16px;">
              <div class="topology-line">
                <div class="topology-node">
                  <div class="topology-label">外部访问 / 客户端</div>
                  <div class="topology-value">
                    {{ forwardHostname || '入口主机' }}:{{ app.mesh_forward_entry_port }}
                  </div>
                </div>
                <div class="topology-arrow">-&gt;</div>
                <div class="topology-node">
                  <div class="topology-label">入口主机（socat 中继容器）</div>
                  <div class="topology-value">{{ forwardHostname }}</div>
                </div>
                <div class="topology-arrow">
                  {{ forwardMeshLink ? 'Tailscale 组网' : '直连' }}
                </div>
                <div class="topology-node">
                  <div class="topology-label">应用主机</div>
                  <div class="topology-value">{{ appHostMeshIP || appHostname }}:{{ app.mesh_forward_target_port }}</div>
                </div>
                <div class="topology-arrow">-&gt;</div>
                <div class="topology-node">
                  <div class="topology-label">应用容器</div>
                  <div class="topology-value">{{ app.container_name || app.name }}</div>
                </div>
              </div>
              <div class="topology-hint">
                <template v-if="forwardMeshLink">
                  应用主机无需公网 IP：外部客户端连接入口主机的 {{ app.mesh_forward_entry_port }} 端口，流量经 Tailscale 组网直接送达应用主机的 {{ app.mesh_forward_target_port }} 端口。
                </template>
                <template v-else>
                  外部客户端连接入口主机的 {{ app.mesh_forward_entry_port }} 端口，流量经公网/内网 IP 直连转发至应用主机（未走异地组网）。
                </template>
              </div>
            </div>

            <NForm label-placement="top" style="max-width: 640px">
              <NFormItem label="启用组网端口转发 (TCP 4层中继)">
                <NSwitch v-model:value="forwardForm.enabled" />
              </NFormItem>

              <template v-if="forwardForm.enabled">
                <NFormItem label="入口主机（流量进入的主机）" required>
                  <NSelect
                    v-model:value="forwardForm.host_id"
                    :options="hostOptions"
                    placeholder="选择运行 socat 中继容器的主机"
                    filterable
                  />
                  <template #feedback>
                    <span class="field-hint tip-hint">
                      入口主机不能是应用主机自身；优先选择有公网 IP 的主机以对外暴露服务
                    </span>
                  </template>
                </NFormItem>

                <NFormItem label="入口监听端口" required>
                  <NInputNumber
                    v-model:value="forwardForm.entry_port"
                    placeholder="如 16379"
                    :min="1"
                    :max="65535"
                    style="width: 100%"
                  />
                  <template #feedback>
                    <span class="field-hint tip-hint">
                      入口主机上对外监听并接收客户端连接的 TCP 端口
                    </span>
                  </template>
                </NFormItem>

                <NFormItem label="应用目标端口" required>
                  <NInputNumber
                    v-model:value="forwardForm.target_port"
                    placeholder="如 6379"
                    :min="1"
                    :max="65535"
                    style="width: 100%"
                  />
                  <template #feedback>
                    <span class="field-hint tip-hint">
                      本应用主机上实际接收流量的服务端口
                    </span>
                  </template>
                </NFormItem>
              </template>

              <NAlert
                v-if="forwardSyncWarning"
                type="warning"
                :show-icon="true"
                style="margin-bottom: 12px"
              >
                <template #header>中继同步告警</template>
                {{ forwardSyncWarning }}
              </NAlert>

              <NSpace>
                <NButton type="primary" :loading="savingForward" @click="doSaveForward">
                  保存并同步中继
                </NButton>
              </NSpace>
            </NForm>
          </div>
        </NTabPane>

        <NTabPane v-if="app.source_type === 'raw_compose' || app.compose_content" name="compose" tab="Compose 编排">
          <div class="overview-scroll">
            <NAlert type="info" :show-icon="true" style="margin-bottom: 12px">
              当前应用为 Docker Compose 复合微服务栈。您可直接在此修改 YAML 编排内容，保存后系统会自动在目标主机更新配置并重新发布。
            </NAlert>
            <div class="compose-editor-wrap">
              <CodeEditor
                v-model="composeEditContent"
                filename="compose.yaml"
                :readonly="!canWrite"
                @save="saveAndRedeployCompose"
              />
            </div>
            <NSpace style="margin-top: 12px" justify="end">
              <NButton type="primary" :loading="savingCompose || deploying" @click="saveAndRedeployCompose">
                保存并重新部署
              </NButton>
            </NSpace>
          </div>
        </NTabPane>

        <NTabPane name="env" tab="环境变量">
          <div class="overview-scroll">
            <NAlert v-if="app.source_type === 'template'" type="info" :show-icon="false" style="margin-bottom: 12px">
              该应用来自内置模板：部署时模板参数会重新渲染对应变量，此处的手动修改可能被覆盖。
            </NAlert>
            <template v-if="envRows.length > 0">
              <div v-for="(row, idx) in envRows" :key="idx" class="env-edit-row">
                <NInput v-model:value="row.key" placeholder="变量名" style="width: 220px" :disabled="!canWrite" />
                <NInput v-model:value="row.value" placeholder="变量值（支持 {{ vault:<id>:<key> }} 引用）" :disabled="!canWrite" />
                <NButton v-if="canWrite" size="small" quaternary type="error" @click="removeEnvRow(idx)">
                  删除
                </NButton>
              </div>
            </template>
            <NAlert v-else type="default" :show-icon="false">未配置环境变量</NAlert>
            <NSpace v-if="canWrite" justify="end" style="margin-top: 12px">
              <NButton size="small" @click="addEnvRow">添加变量</NButton>
              <NButton size="small" :loading="savingEnv" @click="saveEnv(false)">保存</NButton>
              <NButton size="small" type="primary" :loading="savingEnv || deploying" @click="saveEnv(true)">
                保存并重新部署
              </NButton>
            </NSpace>
          </div>
        </NTabPane>
      </NTabs>
    </div>

    <NModal
      v-model:show="showLog"
      preset="card"
      :title="`部署日志${logDeployment?.commit_hash ? ' · ' + logDeployment.commit_hash : ''}`"
      style="width: 920px; max-width: 94vw"
    >
      <template #header-extra>
        <NSpace :size="10" align="center">
          <NSpace :size="5" align="center">
            <NSwitch v-model:value="followLog" size="small" />
            <span class="log-follow-label">自动跟随</span>
          </NSpace>
          <NButton size="tiny" :loading="logRefreshing" @click="reloadLog">
            <template #icon>
              <NIcon><RefreshOutline /></NIcon>
            </template>
            刷新
          </NButton>
          <NButton size="tiny" @click="copyLog">
            <template #icon>
              <NIcon><CopyOutline /></NIcon>
            </template>
            复制
          </NButton>
        </NSpace>
      </template>

      <div v-if="logDeployment" class="log-meta">
        <NSpace :size="8" align="center" :wrap="true">
          <NTag size="small" :type="depStatusType(logDeployment.status)" :bordered="false">
            {{ depStatusLabel(logDeployment.status) }}
          </NTag>
          <span class="log-meta-item">
            {{ triggerLabel(logDeployment.trigger) }}<template v-if="logDeployment.started_by"> · {{ logDeployment.started_by }}</template>
          </span>
          <span class="log-meta-item">耗时 {{ depDuration(logDeployment) }}</span>
          <span class="log-meta-item">{{ formatTime(logDeployment.started_at) }}</span>
        </NSpace>
      </div>

      <div class="log-body">
        <div v-if="logDeployment && isActiveDep(logDeployment)" class="log-live-hint">
          <NSpin :size="12" />
          <span>部署进行中，构建输出每 2 秒自动刷新</span>
        </div>
        <pre ref="logPreRef" class="log-pre">{{ logDeployment?.build_log || logEmptyText }}</pre>
        <NAlert v-if="logDeployment?.error" type="error" style="margin-top: 10px">
          {{ logDeployment.error }}
        </NAlert>
      </div>
    </NModal>

    <!-- 应用容器终端：复用 Docker 页的 TerminalPane 弹窗模式。多容器时
      先在弹窗内选容器再连接，不预连任意一个；切换容器即重连新会话。 -->
    <NModal
      v-model:show="showAppTerminal"
      preset="card"
      :title="selectedTermContainer ? `容器终端直连: ${selectedTermContainer}` : '容器终端'"
      style="width: 80vw; max-width: 1000px; height: 600px"
    >
      <div v-if="termContainers.length > 1" style="display: flex; align-items: center; gap: 8px; margin-bottom: 10px">
        <span>容器</span>
        <NSelect
          v-model:value="selectedTermContainer"
          :options="termContainerOptions"
          size="small"
          placeholder="请选择容器"
          style="width: 260px"
        />
        <NButton size="small" :loading="termContainerLoading" @click="loadAppTerminalContainers">
          <template #icon>
            <NIcon><RefreshOutline /></NIcon>
          </template>
          刷新
        </NButton>
      </div>
      <div :style="{ height: termContainers.length > 1 ? '460px' : '500px' }">
        <TerminalPane
          v-if="showAppTerminal && selectedTermContainer"
          :key="selectedTermContainer"
          :host-id="app?.host_id || ''"
          :shell="`docker exec -it ${selectedTermContainer} /bin/sh`"
        />
        <NEmpty
          v-else-if="showAppTerminal"
          description="请先选择容器"
          style="height: 100%; display: flex; flex-direction: column; align-items: center; justify-content: center"
        />
      </div>
    </NModal>

    <!-- 未安装 Docker：安装提醒。部署失败由 watch(newestDeployment)
      自动弹出；横幅上的一键安装也进同一个弹窗。安装中禁止关闭，
      否则请求在后台继续跑、结果没人接。 -->
    <NModal
      v-model:show="showDockerInstallPrompt"
      preset="card"
      title="目标主机未安装 Docker"
      style="width: 760px; max-width: 94vw"
      :mask-closable="!installingDocker"
      :closable="!installingDocker"
      :close-on-esc="!installingDocker"
    >
      <div class="docker-install-body">
        <template v-if="dockerInstallDone === null && !installingDocker">
          <p class="docker-install-lead">
            本次部署在前置检查就失败了：目标主机上没有 Docker，无法拉起任何容器。是否立即为该主机安装 Docker？
          </p>
          <div class="docker-install-source">
            <span class="docker-install-source-label">安装源</span>
            <NSelect
              v-model:value="dockerInstallSource"
              :options="dockerInstallSourceOptions"
              size="small"
              style="width: 320px"
            />
          </div>
          <p class="docker-install-hint">
            将执行服务端内置的一键安装脚本，走所选安装源。境外主机选官方源可直接跳过国内镜像的三次必然超时；依赖网络下载，通常需要 1~3 分钟。
          </p>
        </template>
        <template v-else>
          <div class="docker-install-status">
            <template v-if="installingDocker">
              <NSpin :size="14" />
              <span>正在安装 Docker，依赖网络下载，通常需要 1~3 分钟，请耐心等待…</span>
            </template>
            <template v-else-if="dockerInstallDone === 'success'">
              <NTag type="success" size="small" :bordered="false">安装完成</NTag>
              <span>Docker 已就绪，可以立即重新部署该应用。</span>
            </template>
            <template v-else>
              <NTag type="error" size="small" :bordered="false">安装失败</NTag>
              <span>请检查下方输出，或换一个安装源重试（下方可选）。</span>
            </template>
          </div>
          <div v-if="dockerInstallDone === 'failed' && !installingDocker" class="docker-install-source">
            <span class="docker-install-source-label">安装源</span>
            <NSelect
              v-model:value="dockerInstallSource"
              :options="dockerInstallSourceOptions"
              size="small"
              style="width: 320px"
            />
          </div>
          <pre ref="dockerLogRef" class="docker-install-log">{{ dockerInstallOutput }}</pre>
        </template>
      </div>
      <template #footer>
        <NSpace justify="end">
          <NButton v-if="dockerInstallDone === null && !installingDocker" @click="closeDockerInstallPrompt">暂不安装</NButton>
          <NButton
            v-if="dockerInstallDone === null"
            type="primary"
            :loading="installingDocker"
            @click="startInstallDockerFromPrompt"
          >
            安装 Docker
          </NButton>
          <NButton v-if="dockerInstallDone === 'failed' && !installingDocker" @click="startInstallDockerFromPrompt">重新安装</NButton>
          <NButton v-if="dockerInstallDone === 'success'" type="primary" @click="redeployAfterDockerInstall">立即重新部署</NButton>
          <NButton v-if="dockerInstallDone !== null && !installingDocker" @click="closeDockerInstallPrompt">关闭</NButton>
        </NSpace>
      </template>
    </NModal>

    <!-- 运维隧道一键入口（kubectl port-forward 式） -->
    <OpsTunnelModal v-model:show="showTunnel" :prefill="tunnelPrefill" />

    <!-- 服务迁移：跨主机搬迁（可选经 S3 携带挂载卷数据） -->
    <AppMigrateModal v-model:show="showMigrate" :app="app" @migrated="onMigrated" />

    <CertLogModal
      v-model:show="certLogShow"
      :task-id="certLogTaskId"
      :domains="certLogDomains"
      title="证书签发日志"
    />

    <!-- 应用配置编辑（部分更新：只提交改动字段） -->
    <NModal
      v-model:show="showEdit"
      preset="card"
      title="编辑应用配置"
      style="width: 680px; max-width: 94vw"
    >
      <div style="max-height: 70vh; overflow-y: auto; padding-right: 4px">
        <NForm label-placement="top" size="small">
          <NFormItem label="应用名称">
            <NInput v-model:value="editForm.name" placeholder="应用名称" />
          </NFormItem>

          <template v-if="app?.source_type === 'template'">
            <div style="font-size: 13px; font-weight: 600; margin: 2px 0 8px">模板参数</div>
            <NAlert type="info" :show-icon="false" style="margin-bottom: 10px">
              这些值在部署时用于生成配置（config.yaml / 环境变量），改完点「保存并重新部署」生效。
            </NAlert>
            <NFormItem
              v-for="f in editTemplateFields"
              :key="f.key"
              :label="f.label || f.key"
              :required="f.required"
            >
              <NInput
                v-model:value="editForm.template_params[f.key]"
                :placeholder="f.default || ''"
                :type="f.is_secret ? 'password' : 'text'"
                :show-password-on="f.is_secret ? 'click' : undefined"
              />
              <template v-if="f.description" #feedback>
                <span class="field-hint tip-hint">{{ f.description }}</span>
              </template>
            </NFormItem>
            <div v-if="loadingCatalog" class="field-hint">正在加载模板参数…</div>
            <NAlert v-else-if="app?.template_id && !editTemplate" type="warning" :show-icon="false">
              未找到模板 {{ app.template_id }} 的参数定义，暂不支持在此编辑。
            </NAlert>
          </template>

          <template v-if="app?.source_type === 'image' || app?.source_type === 'raw_compose'">
            <NFormItem v-if="app?.source_type === 'image'" label="镜像地址">
              <NInput v-model:value="editForm.image" placeholder="nginx:alpine / ghcr.io/owner/app:latest" />
            </NFormItem>
            <NFormItem label="镜像仓库凭据">
              <NSelect
                v-model:value="editForm.registry_vault_id"
                :options="registryVaultOptions"
                clearable
                filterable
                placeholder="不使用凭据（公开镜像）"
              />
            </NFormItem>
            <NFormItem label="关联 Git 仓库 (ci_repo，可选)">
              <NInput v-model:value="editForm.ci_repo" placeholder="例如 owner/repo" />
            </NFormItem>
            <NFormItem label="开启 CI Webhook 自动触发">
              <NSpace align="center">
                <NSwitch v-model:value="editForm.auto_deploy" />
                <span class="deploy-hint">开启后生成/启用 Webhook Token 供 GitHub Actions 触发滚动替换</span>
              </NSpace>
            </NFormItem>
          </template>

          <template v-if="app?.source_type === 'git'">
            <NFormItem label="Git 仓库地址">
              <NInput
                v-model:value="editForm.repo_url"
                placeholder="https://github.com/owner/repo.git"
                @blur="refreshEditBranches(editForm.repo_url)"
              />
            </NFormItem>
            <NSpace>
              <NFormItem label="监听分支" style="flex: 1">
                <NSelect
                  v-if="editRepoCovered && editBranchOptions.length > 0"
                  v-model:value="editForm.branch"
                  :options="editBranchOptions"
                  :loading="loadingEditBranches"
                  filterable
                  tag
                  placeholder="选择或输入分支"
                />
                <NInput v-else v-model:value="editForm.branch" placeholder="main" />
              </NFormItem>
              <NFormItem label="Git 访问凭据" style="flex: 1">
                <NSelect
                  v-model:value="editForm.auth_vault_id"
                  :options="gitVaultOptions"
                  clearable
                  filterable
                  placeholder="不使用凭据（公开或 GitHub App 覆盖）"
                />
              </NFormItem>
            </NSpace>
            <NFormItem label="构建部署模式">
              <NRadioGroup v-model:value="editForm.build_type">
                <NSpace>
                  <NRadio value="dockerfile">Dockerfile 单容器</NRadio>
                  <NRadio value="compose">Docker Compose 编排</NRadio>
                </NSpace>
              </NRadioGroup>
            </NFormItem>
            <NFormItem label="项目根目录 (Build Context)">
              <NInput v-model:value="editForm.build_context" placeholder=". 或 apps/web" />
              <template #feedback>
                <span class="field-hint tip-hint">留空等同仓库根目录 .；Compose 模式下会在该目录内执行编排</span>
              </template>
            </NFormItem>
            <NSpace>
              <NFormItem :label="editForm.build_type === 'compose' ? 'Compose 文件路径' : 'Dockerfile 路径'" style="flex: 1">
                <NInput
                  v-model:value="editForm.dockerfile"
                  :placeholder="editForm.build_type === 'compose' ? 'compose.yaml' : 'Dockerfile'"
                />
              </NFormItem>
              <NFormItem label="构建超时（秒）" style="flex: 1">
                <NInputNumber v-model:value="editForm.build_timeout_sec" :min="60" style="width: 100%" />
              </NFormItem>
            </NSpace>
            <NFormItem label="代码推送自动部署">
              <NSpace align="center">
                <NSwitch v-model:value="editForm.auto_deploy" />
                <span class="deploy-hint">推送目标分支时自动重新构建部署</span>
              </NSpace>
            </NFormItem>
            <NFormItem v-if="editForm.auto_deploy" label="监听目录">
              <NDynamicInput v-model:value="editForm.watch_paths" placeholder="仓库相对目录或文件，如 apps/web" :min="0" />
              <template #feedback>
                <span class="field-hint tip-hint">只监听所填目录或文件下的变更；留空时任意推送都触发部署</span>
              </template>
            </NFormItem>
          </template>

          <template v-if="app?.source_type !== 'raw_compose' && !(app?.source_type === 'git' && editForm.build_type === 'compose')">
            <NFormItem label="健康检查 URL">
              <NInput v-model:value="editForm.healthcheck_url" placeholder="http://127.0.0.1:8080/healthz（留空则不检查）" />
            </NFormItem>
            <NFormItem label="端口映射">
              <div style="width: 100%">
                <div v-for="(p, idx) in editForm.ports" :key="idx" class="port-edit-row">
                  <NInputNumber v-model:value="p.host" placeholder="宿主端口" :min="1" :max="65535" style="width: 130px" />
                  <span class="mono">:</span>
                  <NInputNumber v-model:value="p.container" placeholder="容器端口" :min="1" :max="65535" style="width: 130px" />
                  <NSelect
                    v-model:value="p.bind_scope"
                    :options="[{ label: '公网开放', value: 'public' }, { label: '仅异地组网', value: 'mesh' }]"
                    style="width: 140px"
                  />
                  <NButton size="tiny" quaternary type="error" @click="editForm.ports.splice(idx, 1)">删除</NButton>
                </div>
                <NButton size="tiny" @click="editForm.ports.push({ host: null, container: null, bind_scope: 'public' })">
                  添加端口
                </NButton>
              </div>
            </NFormItem>
            <NFormItem label="挂载卷（每行 host:container）">
              <NInput
                v-model:value="editForm.volumes_text"
                type="textarea"
                :autosize="{ minRows: 2, maxRows: 5 }"
                placeholder="/opt/data:/data"
              />
            </NFormItem>
          </template>
        </NForm>
      </div>
      <NAlert v-if="editIsDeployed" type="warning" :show-icon="false" style="margin: 10px 0 12px">
        配置改动需重新部署后生效；可点「保存并重新部署」一次完成。
      </NAlert>
      <NSpace justify="end">
        <NButton @click="showEdit = false">取消</NButton>
        <NButton :loading="savingEdit" @click="saveEdit(false)">保存</NButton>
        <NButton type="primary" :loading="savingEdit || deploying" @click="saveEdit(true)">
          保存并重新部署
        </NButton>
      </NSpace>
    </NModal>

    <!-- GitHub Actions 工作流模板弹窗 -->
    <NModal
      v-model:show="showWorkflowModal"
      preset="card"
      title="GitHub Actions 自动构建与部署工作流"
      style="width: 740px; max-width: 94vw"
    >
      <NSpace vertical :size="12">
        <div
          v-if="canWrite"
          style="padding:12px 14px;border-radius:8px;border:1px solid var(--border-color);background:var(--bg-card-subtle)"
        >
          <div style="display:flex;align-items:center;justify-content:space-between;margin-bottom:10px">
            <span style="font-size:13px;font-weight:600">一键自动配置到 GitHub 仓库（通过 GitHub App）</span>
            <NTag v-if="!githubAppStatus?.configured" size="tiny" type="default">未配置 GitHub App</NTag>
            <NTag v-else-if="matchedActionsInstallation && actionsKnownMissingPerms.length === 0" size="tiny" type="success">
              已授权仓库
            </NTag>
            <NTag v-else-if="matchedActionsInstallation && actionsKnownMissingPerms.length > 0" size="tiny" type="warning">
              App 权限待升级
            </NTag>
            <NTag v-else size="tiny" type="default">请确认仓库授权范围</NTag>
          </div>

          <NSpace vertical :size="10">
            <div style="display:grid;grid-template-columns:1fr 200px;gap:10px">
              <div>
                <div style="font-size:12px;color:var(--text-secondary);margin-bottom:4px">目标 GitHub 仓库</div>
                <NSelect
                  v-model:value="actionsPushRepo"
                  size="small"
                  :options="ghAppRepoOptions"
                  filterable
                  tag
                  clearable
                  placeholder="选择已授权仓库或输入 owner/repo"
                  @update:value="handleActionsRepoChange"
                />
              </div>
              <div>
                <div style="font-size:12px;color:var(--text-secondary);margin-bottom:4px">触发分支</div>
                <NSelect
                  v-model:value="actionsPushBranch"
                  size="small"
                  :options="actionsBranchOptions"
                  :loading="actionsBranchesLoading"
                  filterable
                  tag
                  clearable
                  placeholder="默认主分支"
                />
              </div>
            </div>

            <div style="display:grid;grid-template-columns:1fr 220px;gap:10px">
              <div v-if="actionsWriteWorkflow">
                <div style="font-size:12px;color:var(--text-secondary);margin-bottom:4px">工作流文件路径</div>
                <NInput
                  v-model:value="actionsWorkflowPath"
                  size="small"
                  clearable
                  placeholder=".github/workflows/watchman-deploy.yml"
                />
                <div style="font-size:11px;color:var(--text-muted);margin-top:4px">
                  同一仓库部署多个应用时各自取不同文件名，避免互相覆盖
                </div>
              </div>
              <div>
                <div style="font-size:12px;color:var(--text-secondary);margin-bottom:4px">Secrets 前缀</div>
                <NInput
                  v-model:value="actionsSecretPrefix"
                  size="small"
                  clearable
                  placeholder="WATCHMAN_"
                />
                <div style="font-size:11px;color:var(--text-muted);margin-top:4px">
                  多应用共用一个仓库时改成 <code>WATCHMAN_BACKEND_</code> 这类前缀，否则会互相覆盖
                </div>
              </div>
            </div>

            <div v-if="actionsWriteWorkflow" style="display:grid;grid-template-columns:1fr 200px;gap:10px">
              <div>
                <div style="font-size:12px;color:var(--text-secondary);margin-bottom:4px">Dockerfile 路径</div>
                <NInput
                  v-model:value="actionsDockerfile"
                  size="small"
                  clearable
                  placeholder="默认仓库根目录 Dockerfile，如 edge/Dockerfile"
                />
              </div>
              <div>
                <div style="font-size:12px;color:var(--text-secondary);margin-bottom:4px">构建上下文</div>
                <NInput
                  v-model:value="actionsBuildContext"
                  size="small"
                  clearable
                  placeholder=". 或 edge"
                />
              </div>
              <div style="grid-column:1 / -1;font-size:11px;color:var(--text-muted)">
                Dockerfile 在子目录（如 <code>edge/Dockerfile</code>）时，构建上下文要填该目录（<code>edge</code>）；停在 <code>.</code> 会让 Dockerfile 里相对自身目录的 COPY 解析到仓库根，报 <code>"/scripts": not found</code>
              </div>
              <div v-if="actionsContextMismatch" style="grid-column:1 / -1">
                <NAlert type="warning" :show-icon="true" :bordered="false">
                  Dockerfile 位于子目录，但构建上下文仍是仓库根（<code>.</code>）：若该 Dockerfile 的 <code>COPY</code> 是相对自身目录写的，构建会失败。确实需要从仓库根取文件（如 <code>COPY frontend/</code>）时才保留 <code>.</code>，否则请把构建上下文改成 <code>{{ actionsDockerfileDir }}</code>
                </NAlert>
              </div>
            </div>

            <div v-if="actionsWriteWorkflow">
              <div style="font-size:12px;color:var(--text-secondary);margin-bottom:4px">构建参数（每行 KEY=VALUE，可选）</div>
              <NInput
                v-model:value="actionsBuildArgs"
                size="small"
                type="textarea"
                :autosize="{ minRows: 2, maxRows: 5 }"
                placeholder="NPM_REGISTRY=https://registry.npmjs.org/"
              />
              <div style="font-size:11px;color:var(--text-muted);margin-top:4px">
                写入工作流的 <code>build-args</code>；Dockerfile 默认国内源时，境外 runner 需要在这里换成官方源
              </div>
            </div>

            <NSpace wrap :size="14">
              <NCheckbox v-model:checked="actionsWriteSecrets">
                写入 Actions Secrets（{{ actionsSecretPrefixNormalized }}WEBHOOK_URL / TOKEN）
              </NCheckbox>
              <NCheckbox v-model:checked="actionsWriteWorkflow">
                提交工作流文件（{{ actionsWorkflowFileName }}）
              </NCheckbox>
              <NCheckbox v-if="actionsWriteWorkflow" v-model:checked="actionsOverwriteWorkflow">
                覆盖已有工作流文件
              </NCheckbox>
              <NCheckbox
                v-if="actionsWriteSecrets && !actionsImageInfo.isGHCR && app?.registry_vault_id && isAdmin"
                v-model:checked="actionsIncludeRegistrySecrets"
              >
                同步私有镜像仓库凭据（REGISTRY_USERNAME / PASSWORD）
              </NCheckbox>
            </NSpace>

            <NAlert v-if="!githubAppStatus?.configured" type="info" :show-icon="true">
              尚未配置 GitHub App，可先在「<a href="/settings?s=git" @click.prevent="router.push('/settings?s=git'); showWorkflowModal = false">系统设置 → Git 集成</a>」一键创建并安装 GitHub App，或复制下方配置手动添加到 GitHub。
            </NAlert>
            <NAlert v-else-if="actionsKnownMissingPerms.length > 0 && !actionsPushError?.needsPermissionUpgrade" type="warning" :show-icon="true">
              <div>
                当前 GitHub App 安装缺少所需写权限：<b>{{ actionsKnownMissingPerms.map((k) => GITHUB_APP_PERM_LABELS[k] || k).join('、') }}</b>。
              </div>
              <NSpace style="margin-top:6px" :size="8">
                <NButton size="tiny" type="primary" @click="openExternalUrl(githubAppPermissionsUrl(githubAppStatus?.slug))">
                  前往 GitHub 升级 App 权限
                </NButton>
                <NButton
                  v-if="matchedActionsInstallation"
                  size="tiny"
                  secondary
                  @click="openExternalUrl(githubAppInstallSettingsUrl(matchedActionsInstallation))"
                >
                  去安装页确认授权
                </NButton>
                <NButton size="tiny" :loading="syncingActionsApp" @click="syncAndRetryActionsPush">
                  同步安装并重试
                </NButton>
              </NSpace>
            </NAlert>

            <NAlert v-if="actionsPushError" :type="actionsPushError.needsPermissionUpgrade ? 'warning' : 'error'" :show-icon="true">
              <div>{{ actionsPushError.message }}</div>
              <NSpace v-if="actionsPushError.needsPermissionUpgrade || actionsPushError.installSettingsUrl" style="margin-top:6px" :size="8">
                <NButton
                  v-if="actionsPushError.settingsUrl"
                  size="tiny"
                  type="primary"
                  @click="openExternalUrl(actionsPushError.settingsUrl)"
                >
                  前往 GitHub App 权限设置
                </NButton>
                <NButton
                  v-if="actionsPushError.installSettingsUrl"
                  size="tiny"
                  secondary
                  @click="openExternalUrl(actionsPushError.installSettingsUrl)"
                >
                  去安装页确认授权
                </NButton>
                <NButton
                  v-if="actionsPushError.needsPermissionUpgrade"
                  size="tiny"
                  :loading="syncingActionsApp"
                  @click="syncAndRetryActionsPush"
                >
                  同步安装并重试
                </NButton>
              </NSpace>
            </NAlert>

            <NAlert v-if="actionsPushResult" type="success" :show-icon="true">
              <div>
                已推送至 <b>{{ actionsPushResult.data.repo }}</b>（分支 <code>{{ actionsPushResult.data.branch }}</code>）：
                <template v-if="actionsPushResult.data.secrets?.length">
                  Secrets：{{ actionsPushResult.data.secrets.map((s) => `${s.name}(${s.status === 'created' ? '新建' : '已更新'})`).join('、') }}；
                </template>
                <template v-if="actionsPushResult.data.workflow_path">
                  工作流文件{{ actionsPushResult.data.workflow_action === 'updated' ? '已更新' : '已创建' }}。
                </template>
                <span v-if="!actionsPushResult.public_url_configured" style="color:var(--n-warning-color)">
                  （提醒：面板尚未绑定公网域名，请确认 GitHub Actions 可访问 {{ actionsPushResult.webhook_url }}）
                </span>
              </div>
              <NSpace v-if="actionsPushResult.data.commit_url || actionsPushResult.data.workflow_url" style="margin-top:6px" :size="8">
                <NButton v-if="actionsPushResult.data.commit_url" size="tiny" secondary @click="openExternalUrl(actionsPushResult.data.commit_url)">
                  查看 Commit
                </NButton>
                <NButton v-if="actionsPushResult.data.workflow_url" size="tiny" secondary @click="openExternalUrl(actionsPushResult.data.workflow_url)">
                  查看工作流文件
                </NButton>
              </NSpace>
            </NAlert>

            <div style="display:flex;justify-content:flex-end">
              <NButton
                size="small"
                type="primary"
                :loading="pushingActions"
                :disabled="!githubAppStatus?.configured || !actionsPushRepo || (!actionsWriteSecrets && !actionsWriteWorkflow)"
                @click="pushActionsToRepo"
              >
                一键推送到 GitHub 仓库
              </NButton>
            </div>
          </NSpace>
        </div>

        <NAlert type="info" :show-icon="true">
          如需手动配置，请在 GitHub 仓库的 <b>Settings → Secrets and variables → Actions</b> 添加以下 Repository secrets<span v-if="!actionsImageInfo.isGHCR">（非 GHCR 镜像源需额外配置 <code>REGISTRY_USERNAME</code> 与 <code>REGISTRY_PASSWORD</code>）</span>，然后将下方 YAML 保存到仓库的 <code>{{ actionsWorkflowPath || '.github/workflows/watchman-deploy.yml' }}</code>。
        </NAlert>
        <NDescriptions :column="1" bordered size="small" label-placement="left">
          <NDescriptionsItem :label="`${actionsSecretPrefixNormalized}WEBHOOK_URL`">
            <NSpace align="center" :size="8">
              <NCode :code="bearerWebhookURL" />
              <NButton size="tiny" @click="copyBearerWebhook">复制</NButton>
            </NSpace>
          </NDescriptionsItem>
          <NDescriptionsItem :label="`${actionsSecretPrefixNormalized}WEBHOOK_TOKEN`">
            <NSpace align="center" :size="8">
              <NCode :code="app?.webhook_token || ''" />
              <NButton size="tiny" @click="copyWebhookToken">复制</NButton>
            </NSpace>
          </NDescriptionsItem>
        </NDescriptions>
        <div style="display:flex;align-items:center;justify-content:space-between">
          <span style="font-size:13px;font-weight:600">{{ actionsWorkflowPath || '.github/workflows/watchman-deploy.yml' }}</span>
          <NButton
            size="tiny"
            type="primary"
            @click="copyToClipboard(actionsWorkflowYAML).then(() => message.success('已复制工作流 YAML'))"
          >
            复制完整 YAML
          </NButton>
        </div>
        <pre style="margin:0;padding:12px;border-radius:8px;background:var(--cmd-box-bg);color:#dbe4f0;font-family:'JetBrains Mono',Consolas,monospace;font-size:12px;overflow:auto;max-height:360px">{{ actionsWorkflowYAML }}</pre>
      </NSpace>
    </NModal>

    <!-- AI 部署排障诊断弹窗 -->
    <NModal
      v-model:show="showAIDiagnosis"
      preset="card"
      title="AI 智能部署排障诊断"
      style="width: 720px; max-width: 94vw"
    >
      <div v-if="diagnosing" style="text-align: center; padding: 30px">
        <NSpace vertical align="center">
          <NIcon size="36" color="#18a058"><SparklesOutline /></NIcon>
          <span>AI 正在深入分析构建报错、退出码与系统上下文...</span>
        </NSpace>
      </div>
      <div v-else-if="aiResult" class="ai-diag-body">
        <NAlert type="info" :show-icon="true" style="margin-bottom: 12px">
          <template #header>根因总结</template>
          {{ aiResult.summary }}
        </NAlert>

        <div v-if="aiResult.suggestions && aiResult.suggestions.length > 0" style="margin-bottom: 14px">
          <div style="font-weight: 600; margin-bottom: 6px">修复与排查建议：</div>
          <ul style="padding-left: 20px; margin: 0">
            <li v-for="(s, idx) in aiResult.suggestions" :key="idx" style="margin-bottom: 4px">{{ s }}</li>
          </ul>
        </div>

        <div v-if="aiResult.commands && aiResult.commands.length > 0">
          <div style="font-weight: 600; margin-bottom: 6px">推荐执行命令：</div>
          <div v-for="(cmd, idx) in aiResult.commands" :key="idx" class="cmd-box">
            <NCode :code="cmd" />
            <NButton size="tiny" @click="copyToClipboard(cmd).then(() => message.success('已复制命令'))">复制</NButton>
          </div>
        </div>
      </div>
      <div v-else style="padding: 20px; text-align: center; color: #999">
        暂无诊断分析结果
      </div>
    </NModal>

    <!-- Headscale 预授权密钥弹窗 -->
    <NModal
      v-model:show="hsKeyModal"
      preset="card"
      title="生成 Headscale 预授权密钥"
      style="width: 560px; max-width: 94vw"
    >
      <NForm label-placement="top" autocomplete="off">
        <NFormItem label="Headscale 用户名">
          <NInput v-model:value="hsKeyForm.user" placeholder="watchman" />
        </NFormItem>
        <NFormItem label="可复用 (--reusable)">
          <NSwitch v-model:value="hsKeyForm.reusable" />
        </NFormItem>
        <NFormItem label="有效期 (--expiration，如 24h / 720h；7d 会按 168h 换算)">
          <NInput v-model:value="hsKeyForm.expiry" placeholder="24h" />
        </NFormItem>
      </NForm>

      <div v-if="hsKeyResult" class="hs-key-result">
        <NAlert type="success" :bordered="false">
          已生成：用户 {{ hsKeyResult.user }} · {{ hsKeyResult.reusable ? '可复用' : '一次性' }} ·
          有效期 {{ hsKeyResult.expiry }}
        </NAlert>
        <div class="hs-key-result-row">
          <NInput :value="hsKeyResult.key" readonly />
          <NButton secondary @click="copyHsKey">{{ hsKeyCopied ? '已复制' : '复制' }}</NButton>
        </div>
        <div class="hs-key-result-note">
          密钥只在生成时回显一次，服务端不保存；写入组网预设后需在节点加入时使用同一控制面地址。
        </div>
      </div>

      <template #footer>
        <NSpace justify="end">
          <NButton @click="hsKeyModal = false">关闭</NButton>
          <NButton
            v-if="hsKeyResult"
            secondary
            :loading="hsKeyGenerating"
            :disabled="hsKeyApplying"
            @click="generateHsKey"
          >
            重新生成
          </NButton>
          <NButton
            v-if="hsKeyResult"
            type="primary"
            :loading="hsKeyApplying"
            @click="applyHsKey"
          >
            写入组网预设
          </NButton>
          <NButton v-else type="primary" :loading="hsKeyGenerating" @click="generateHsKey">
            生成
          </NButton>
        </NSpace>
      </template>
    </NModal>

  </div>
</template>

<style scoped lang="scss">
.port-rows {
  display: flex;
  flex-direction: column;
  gap: 5px;
}
.port-row {
  display: flex;
  align-items: center;
  gap: 10px;
}
.app-detail-view {
  gap: 12px;
}

/* 页眉：DESIGN.md §9.3——标题行不包卡片，标题左对齐、操作按钮在右。 */
.page-header {
  flex-shrink: 0;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
}

.page-title {
  font-size: 18px;
  font-weight: 600;
  line-height: 1.4;
  margin: 0;
}

/* 页签容器：DESIGN.md §9.5——页签移出卡片，容器只做纵向 flex 高度链，
   卡片样式由各页签内部自己承担。 */
.tabs-container {
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
  overflow: hidden;
}

/* 必须显式撑满页签高度：父级 .n-tab-pane 是固定高、.tabs-container 又是
   overflow: hidden，子容器高度按内容自长时滚动条永不出现、底部内容被裁掉。 */
.overview-scroll {
  height: 100%;
  min-height: 0;
  overflow-y: auto;
  overscroll-behavior: contain;
  padding: 10px 2px 0 0;
}

.compose-editor-wrap {
  height: min(60vh, 520px);
  min-height: 300px;
}

/* 运行日志页签：滚动只由 AppRuntimeLogs 内部的 .log-box 承担，
   外层不产生第二条滚动条（DESIGN.md §9.7 单一滚动源）。 */
.logs-pane-scroll {
  overflow: hidden;
}

.proxy-domain-status {
  font-size: 11px;
  line-height: 1.5;
  margin-top: 2px;
  color: var(--text-tertiary, #999);

  &.is-ok {
    color: #10b981;
  }

  &.is-warn {
    color: #f59e0b;
  }

  &.is-error {
    color: #e06c75;
  }
}

.deployments-pane {
  height: 100%;
  display: flex;
  flex-direction: column;
  min-height: 0;
  gap: 10px;
  padding-top: 10px;
}

.deploy-toolbar {
  flex-shrink: 0;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  min-height: 32px;
  flex-wrap: wrap;
}

.deploy-summary {
  display: flex;
  align-items: center;
  gap: 10px;
  min-width: 0;
  font-size: 13px;
}

.deploy-total {
  font-weight: 600;
}

.deploy-hint {
  color: var(--text-muted);
  font-size: 12px;
}

/* 触发诊断抽屉（部署历史工具栏入口）：行式列表，单行内左诊断右上下文。 */
.trigger-list {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.trigger-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  padding: 6px 10px;
  border: 1px solid var(--border-color);
  border-radius: 6px;
  font-size: 12px;
}

.trigger-reason {
  color: var(--text-secondary);
  min-width: 0;
  overflow-wrap: anywhere;
}

.mono {
  font-family: 'JetBrains Mono', Consolas, monospace;
  font-size: 12px;
}

/* 数据卷备份页签：卡片分块布局规范（DESIGN.md §9） */
.vol-tab-pane {
  display: flex;
  flex-direction: column;
  gap: 16px;
  padding: 4px 2px 24px 0;
}

.vol-block-card {
  flex-shrink: 0;
  width: 100%;
  min-width: 0;
  box-sizing: border-box;
  border-radius: 8px;
  /* DESIGN.md §9.6：卡片不画外层实线边框，靠底色与阴影分隔。 */
  border: none;
  background: var(--bg-card);
  box-shadow: var(--shadow-sm);
  overflow: hidden;
  transition: box-shadow 0.2s ease;

  &:hover {
    box-shadow: var(--shadow-md);
  }

  :deep(.n-card-header) {
    padding: 12px 16px;
    border-bottom: 1px solid var(--border-subtle);
  }

  :deep(.n-card__content),
  :deep(.n-card-content) {
    padding: 0 !important;
    min-width: 0;

    &:first-child {
      padding-top: 0 !important;
    }

    &:last-child {
      padding-bottom: 0 !important;
    }
  }

  .table-pagination-bar {
    padding: 10px 16px;
    box-sizing: border-box;
  }
}

.vol-card-title {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 14px;
  font-weight: 600;
  color: var(--text-primary);
}

.vol-card-desc {
  margin: 0 0 12px 0;
  font-size: 12px;
  color: var(--text-muted);
  line-height: 1.5;
}

/* 备份目标卷：多选下拉 + 「全部」勾选的纵向排布 */
.appvol-select-col {
  display: flex;
  flex-direction: column;
  gap: 6px;
  width: 100%;
}

.vol-upload-action-row {
  display: flex;
  align-items: center;
  gap: 12px;
  flex-wrap: wrap;
}

.vol-upload-empty-hint {
  padding: 24px 16px;
  text-align: center;
  color: var(--text-muted);
  font-size: 13px;
  border: 1px dashed var(--border-dashed);
  border-radius: 8px;
  background: var(--bg-card-subtle);
}

/* 识别结果汇总条：左说明右状态标签，与下方文件行保持同一视觉节奏 */
.vol-restore-summary {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;

  > .vol-restore-summary-text {
    font-size: 13px;
    color: var(--text-secondary);

    strong {
      color: var(--text-primary);
      font-weight: 600;
    }
  }
}

/* 配对问题提示：仅在不满足恢复条件时出现，说明为什么按钮不可点；
   颜色走主题变量，避免亮/暗主题下固定色造成对比度断层（DESIGN.md §9.1） */
.vol-restore-issue-hint {
  font-size: 12px;
  color: var(--text-warning);
}

/* DESIGN.md §9.4 例外：辅助性小列表、行数硬上限 10 份，
   显式声明本例外后允许固定 max-height 限高且不分页。 */
.vol-restore-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
  max-height: 268px;
  overflow-y: auto;
  overscroll-behavior: contain;
  padding-right: 4px;
}

/* 上传识别行：三列网格（文件信息 / 目标卷 / 移除），多行之间列宽严格对齐 */
.vol-pair-row {
  display: grid;
  grid-template-columns: minmax(0, 1.05fr) minmax(0, 1fr) auto;
  align-items: center;
  gap: 8px 12px;
  padding: 10px 12px;
  border-radius: 8px;
  background: var(--bg-card-subtle);
  border: 1px solid var(--border-subtle);
  transition: border-color 0.2s ease, background-color 0.2s ease;

  &:hover {
    border-color: var(--border-color);
  }

  > .vol-scan-file {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 4px 8px;
    min-width: 0;

    > .vol-scan-name {
      flex: 1 1 140px;
      min-width: 0;
      font-size: 13px;
      font-weight: 500;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
      color: var(--text-primary);
    }

    > .vol-scan-size {
      flex-shrink: 0;
      font-size: 12px;
      color: var(--text-muted);
    }
  }

  > .vol-scan-targets {
    min-width: 0;
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;

    > .vol-scan-targets-label {
      flex-shrink: 0;
      font-size: 12px;
      color: var(--text-muted);
    }

    > .n-checkbox-group {
      flex: 1;
      min-width: 0;
    }

    /* 单选行：下拉吃掉标签右侧的剩余宽度，不与标签换行 */
    > .vol-pair-spec {
      flex: 1 1 180px;
      min-width: 0;
    }
  }
}

/* 窄屏：目标卷退到第二行，避免三列被压成碎片 */
@media (max-width: 720px) {
  .vol-pair-row {
    grid-template-columns: minmax(0, 1fr) auto;

    > .vol-scan-targets {
      grid-column: 1 / -1;
    }
  }
}

.vol-scan-hint {
  font-size: 12px;
  color: var(--text-muted);
}

/* 页脚：确认提示与按钮纵向排列，提示不遮挡上方待核对的文件列表 */
.vol-restore-footer {
  display: flex;
  flex-direction: column;
  gap: 12px;
  width: 100%;

  > .vol-restore-confirm {
    text-align: left;

    .vol-restore-confirm-issue {
      margin-top: 6px;
      font-size: 12px;
      color: var(--text-warning);
    }
  }
}

.vol-archive-table-wrap {
  display: flex;
  flex-direction: column;
  width: 100%;
  min-width: 0;
}

.vol-modal-row {
  display: flex;
  gap: 12px;
  flex-wrap: wrap;
  align-items: flex-start;

  > .n-form-item {
    margin-bottom: 18px;
  }
}

.vol-busy-hint {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 12px;
  color: #f59e0b;
}

.spinning {
  animation: vol-spin 1.2s linear infinite;
}

// Headscale 预授权密钥卡片（仅 Headscale 模板应用，概览描述下方）
.hs-key-card {
  display: flex;
  flex-direction: column;
  gap: 8px;
  margin-top: 14px;
  padding: 12px 14px;
  border: 1px solid var(--border-color);
  border-radius: 8px;

  .hs-key-head {
    display: flex;
    align-items: flex-start;
    gap: 12px;
  }

  .hs-key-head-text {
    flex: 1 1 auto;
    min-width: 0;
  }

  .hs-key-title {
    display: flex;
    align-items: center;
    gap: 8px;
    font-size: 13px;
    font-weight: 600;
    color: var(--text-primary);
  }

  .hs-key-desc {
    margin-top: 4px;
    font-size: 12px;
    line-height: 1.5;
    color: var(--text-secondary);

    code {
      padding: 0 4px;
      border-radius: 4px;
      background: var(--code-bg, rgba(128, 128, 128, 0.12));
      font-family: var(--font-family-mono, monospace);
      font-size: 11px;
    }
  }

  .hs-key-mismatch {
    margin: 10px 0 0;

    :deep(.n-alert-body__content) {
      font-size: 12px;
      line-height: 1.6;
    }

    code {
      padding: 0 4px;
      border-radius: 4px;
      background: var(--code-bg, rgba(128, 128, 128, 0.12));
      font-family: var(--font-family-mono, monospace);
      font-size: 11px;
    }
  }

  .hs-key-foot {
    font-size: 12px;
    color: var(--text-secondary);
  }
}

// Headscale 预授权密钥弹窗的结果区
.hs-key-result {
  display: flex;
  flex-direction: column;
  gap: 12px;
  margin-top: 16px;

  .hs-key-result-row {
    display: flex;
    align-items: center;
    gap: 8px;

    :deep(.n-input) {
      flex: 1 1 auto;
      min-width: 0;
    }

    :deep(input) {
      font-family: var(--font-family-mono, monospace);
    }
  }

  .hs-key-result-note {
    font-size: 12px;
    line-height: 1.5;
    color: var(--text-secondary);
  }
}

@keyframes vol-spin {
  from {
    transform: rotate(0deg);
  }
  to {
    transform: rotate(360deg);
  }
}

.topology-box {
  background: rgba(99, 102, 241, 0.06);
  border: 1px solid rgba(99, 102, 241, 0.2);
  border-radius: 8px;
  padding: 14px;
  margin-bottom: 14px;
}

.topology-line {
  display: flex;
  align-items: center;
  gap: 12px;
  flex-wrap: wrap;
}

.topology-node {
  flex: 1;
  min-width: 140px;
  background: var(--bg-card);
  border: 1px solid var(--border-color);
  border-radius: 6px;
  padding: 8px 12px;

  .topology-label {
    font-size: 11px;
    color: var(--text-secondary);
    margin-bottom: 2px;
  }

  .topology-value {
    font-size: 13px;
    font-weight: 600;
    word-break: break-all;
  }
}

.topology-arrow {
  color: #6366f1;
  font-weight: 600;
  font-size: 13px;
  flex-shrink: 0;
}

.topology-hint {
  margin-top: 10px;
  font-size: 12px;
  color: var(--text-secondary);
}

/* 表单字段说明文字（DESIGN.md §9.16）：统一 12px / 1.6 行高 / 次级文字色。
   在 NFormItem 内必须放进 #feedback 槽，写默认插槽会被 .n-form-item-blank 的
   flex 横向行挤到控件右侧并压窄控件。 */
.field-hint {
  display: block;
  font-size: 12px;
  line-height: 1.6;
  color: var(--text-secondary);
}

.cmd-box {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  background: rgba(128, 128, 128, 0.08);
  padding: 6px 10px;
  border-radius: 6px;
  margin-bottom: 6px;
}

.webhook-row {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-top: 6px;
}

.env-row {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 6px 0;

  .env-value {
    color: var(--n-text-color);
  }
}

/* 环境变量行式编辑器：变量名固定宽，值占满剩余，删除按钮贴右 */
.env-edit-row {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 4px 0;
}

/* 端口映射行编辑：宿主:容器 + 绑定范围 + 删除 */
.port-edit-row {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 6px;
}

.log-body {
  max-height: 60vh;
  display: flex;
  flex-direction: column;
}

.log-meta {
  margin-bottom: 10px;
}

.log-meta-item {
  font-size: 12px;
  color: var(--text-secondary);
}

.log-follow-label {
  font-size: 12px;
  color: var(--text-secondary);
  white-space: nowrap;
}

.log-live-hint {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 8px;
  font-size: 12px;
  color: var(--text-secondary);
}

.log-pre {
  flex: 1;
  min-height: 0;
  overflow: auto;
  overscroll-behavior: contain;
  background: rgba(128, 128, 128, 0.08);
  border-radius: 6px;
  padding: 12px;
  font-family: 'JetBrains Mono', Consolas, monospace;
  font-size: 12px;
  line-height: 1.5;
  white-space: pre-wrap;
  word-break: break-all;
  margin: 0;
}

/* 未安装 Docker 弹窗：介绍态与安装日志。日志面板限高滚动，
   弹窗高度可控、底部操作按钮始终可见；面板固定深色终端底，
   与浅色/暗色主题下的命令块保持同一视觉。 */
.docker-install-lead {
  margin: 0 0 12px;
  line-height: 1.7;
}

.docker-install-cmd {
  margin: 0 0 12px;
  padding: 10px 14px;
  border-radius: 8px;
  background: var(--cmd-box-bg);
  border: 1px solid rgba(255, 255, 255, 0.08);
  overflow-x: auto;

  code {
    font-family: 'JetBrains Mono', Consolas, monospace;
    font-size: 12px;
    color: #e2e8f0;
    white-space: nowrap;
  }
}

/* 安装源选择行：与上方说明、下方提示保持同一节奏 */
.docker-install-source {
  display: flex;
  align-items: center;
  gap: 10px;
  margin: 0 0 10px;
}

.docker-install-source-label {
  font-size: 12px;
  color: var(--text-secondary);
  white-space: nowrap;
}

.docker-install-hint {
  margin: 0;
  font-size: 12px;
  color: var(--text-secondary);
}

.docker-install-status {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  margin-bottom: 12px;
  font-size: 13px;
  color: var(--text-secondary);
}

.docker-install-log {
  margin: 0;
  height: min(46vh, 420px);
  min-height: 200px;
  overflow: auto;
  overscroll-behavior: contain;
  background: var(--cmd-box-bg);
  border: 1px solid rgba(255, 255, 255, 0.08);
  border-radius: 8px;
  padding: 14px 16px;
  font-family: 'JetBrains Mono', Consolas, monospace;
  font-size: 12px;
  line-height: 1.65;
  color: #dbe4f0;
  white-space: pre-wrap;
  word-break: break-all;

  &::-webkit-scrollbar {
    width: 10px;
    height: 10px;
  }

  &::-webkit-scrollbar-thumb {
    background: rgba(255, 255, 255, 0.16);
    border-radius: 6px;
    border: 2px solid transparent;
    background-clip: content-box;
  }

  &::-webkit-scrollbar-track {
    background: transparent;
  }
}

:deep(.n-tabs .n-tab-pane) {
  height: 100%;
  min-height: 0;
}

/* 部署历史「版本 / Commit」列标签：外层限制在列宽内、内部文本省略，
   长 tag（CI 的 sha-<40 位> 不可变标签）绝不溢出压到「提交信息」列
   （NDataTable 的 td 默认 overflow: visible，不做约束就会画出单元格；
   同 AuditList.vue 的 .audit-action-tag 口径，DESIGN.md §9.4）。 */
:deep(.dep-version-tag) {
  max-width: 100%;
  vertical-align: middle;

  .n-tag__content {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
}

:deep(.n-tabs-pane-wrapper) {
  flex: 1;
  min-height: 0;
}
</style>