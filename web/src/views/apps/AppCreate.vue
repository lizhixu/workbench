<script setup lang="ts">
import { computed, h, onActivated, onDeactivated, onMounted, onUnmounted, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import {
  NAlert, NButton, NCard, NCollapse, NCollapseItem, NDynamicInput, NForm, NFormItem, NGi, NGrid, NIcon, NInput, NInputNumber,
  NRadio, NRadioButton, NRadioGroup, NSelect, NSpace, NSwitch, NTag, useMessage,
} from 'naive-ui'
import {
  ArrowBackOutline, LogoGithub, RefreshOutline,
} from '@vicons/ionicons5'
import {
  createApp, listAppCatalog, inspectContainer, inspectImage, inspectRepo,
  type AppEntity, type AppTemplate, type ContainerAdoptPlan, type ImageMetadata, type PortMapping, type RepoMetadata,
} from '../../api/apps'
import {
  bindProxy, getCertCover, listCerts,
  type CertCover, type Certificate,
} from '../../api/certs'
import { listHosts } from '../../api/hosts'
import { getNetworkConfig, listNetworkNodes, probeMeshIP, type NetworkConfig } from '../../api/network'
import { bothMeshed } from '../../utils/mesh'
import { listCredentials } from '../../api/vault'
import {
  getGitHubAppStatus, syncGitHubAppInstallations, listGitHubAppRepos, listGitHubAppBranches,
  type GitHubAppInstalledRepo, type GitHubAppStatus,
} from '../../api/git'
import { useWorkspaceStore } from '../../stores/workspace'
import AppAiAssistant from '../../components/apps/AppAiAssistant.vue'
import AppTopologyPreview from '../../components/apps/AppTopologyPreview.vue'
import CertLogModal from '../../components/cert/CertLogModal.vue'
import { useCertIssuance } from '../../composables/useCertIssuance'
import type { AppFormDraft, AppFormSnapshot } from '../../api/ai'

defineOptions({ name: 'AppCreate' })

const route = useRoute()
const router = useRouter()
const message = useMessage()
const workspace = useWorkspaceStore()

interface HostOption {
  id: string
  hostname: string
  status: string
  os: string
  public_ip?: string
}

interface VaultOption {
  id: string
  name: string
  type: string
}

interface MeshNode {
  host_id: string
  ip: string
  online: boolean
}

const hosts = ref<HostOption[]>([])
const vaults = ref<VaultOption[]>([])
const templates = ref<AppTemplate[]>([])
const meshNodes = ref<MeshNode[]>([])
const creating = ref(false)

// ---- 异地组网：全局配置、选中主机实时组网 IP ----
const networkConfig = ref<NetworkConfig | null>(null)
const networkConfigLoaded = ref(false)
const meshConfigDismissed = ref(false)
// 配置拉取失败（null）时不误报；确实未配置 Auth Key 时才提示
const meshConfigured = computed(() =>
  networkConfig.value === null ? true : !!networkConfig.value.auth_key_set,
)
const meshProbeLoading = ref(false)
// 实时探测结果只对「当前选中主机」有效，换主机即失效
const meshProbeResult = ref<{ hostId: string; ip: string; source: '' | 'live' | 'cache' } | null>(null)

// 部署来源（模板 / 容器镜像 / Compose 编排 / Git 仓库）。
type SourceMode = 'template' | 'image' | 'compose' | 'git'
const sourceMode = ref<SourceMode>('template')

const defaultComposeTemplate = `services:
  web:
    image: nginx:alpine
    ports:
      - "8080:80"
    restart: unless-stopped
    environment:
      - NODE_ENV=production
  redis:
    image: redis:alpine
    restart: unless-stopped
`

const wordpressTemplate = `services:
  wordpress:
    image: wordpress:latest
    ports:
      - "8080:80"
    restart: unless-stopped
    environment:
      - WORDPRESS_DB_HOST=db
      - WORDPRESS_DB_USER=wordpress
      - WORDPRESS_DB_PASSWORD=wordpress
      - WORDPRESS_DB_NAME=wordpress
  db:
    image: mysql:5.7
    restart: unless-stopped
    environment:
      - MYSQL_DATABASE=wordpress
      - MYSQL_USER=wordpress
      - MYSQL_PASSWORD=wordpress
      - MYSQL_RANDOM_ROOT_PASSWORD='1'
`

// Git 接入模式（GitHub App 授权仓库 vs 手动仓库 URL）与交付方式（本地构建 vs GitHub Actions 远程推镜像）。
type GitInputMode = 'app' | 'manual'
type GitDeliveryMode = 'local' | 'ci'
const gitInputMode = ref<GitInputMode>('app')
let gitInputModeTouched = false
const gitDeliveryMode = ref<GitDeliveryMode>('local')
let lastAutoCIImage = ''
let lastAutoCIRepo = ''

const appStatus = ref<GitHubAppStatus | null>(null)
const appInstalledRepos = ref<GitHubAppInstalledRepo[]>([])
const loadingRepos = ref(false)
const syncingRepos = ref(false)
const selectedAccountFilter = ref<string | null>(null)
const selectedRepoFullName = ref<string | null>(null)
const appBranches = ref<string[]>([])
const loadingBranches = ref(false)
const appConfigured = computed(() => !!appStatus.value?.configured)

async function fetchAppInstalledRepos() {
  loadingRepos.value = true
  try {
    const st = await getGitHubAppStatus()
    appStatus.value = st
    appInstalledRepos.value = st.configured ? await listGitHubAppRepos() : []
    if (!gitInputModeTouched) {
      gitInputMode.value = st.configured && appInstalledRepos.value.length > 0 ? 'app' : 'manual'
    }
  } catch {
    appStatus.value = null
    appInstalledRepos.value = []
    if (!gitInputModeTouched) gitInputMode.value = 'manual'
  } finally {
    loadingRepos.value = false
  }
}

async function syncAndRefreshAppRepos() {
  syncingRepos.value = true
  try {
    await syncGitHubAppInstallations()
    await fetchAppInstalledRepos()
    message.success(`已同步 ${appInstalledRepos.value.length} 个授权仓库`)
  } catch (e: any) {
    message.error(e?.message || '同步 GitHub App 安装失败')
  } finally {
    syncingRepos.value = false
  }
}

function setGitInputMode(mode: GitInputMode) {
  gitInputModeTouched = true
  gitInputMode.value = mode
}

const form = reactive({
  name: '',
  // NSelect 绑定的字段必须用 null 做空值：空串会被 naive-ui 的 fallbackOption
  // 合成为一个 label 为空的真实选项，select 自认为"已选中"，占位符永不渲染。
  host_id: null as string | null,
  template_id: '',
  image: '',
  registry_vault_id: null as string | null,
  ci_repo: '',
  image_auto_deploy: false,
  repo_url: '',
  branch: 'main',
  auth_vault_id: null as string | null,
  auto_deploy: true,
  // 监听目录：只监听所填目录/文件下的变更；留空监听全部目录
  watch_paths: [] as string[],
  build_type: 'dockerfile' as 'dockerfile' | 'compose',
  dockerfile: 'Dockerfile',
  build_context: '.',
  build_timeout_sec: 900,
  // 默认留空，由用户自行编写或点上方按钮载入「Web + Redis / WordPress + MySQL」模板
  compose_content: '',
  // 组网端口转发（TCP 流量中继）：由入口主机运行 socat 中继容器
  mesh_forward_enabled: false,
  mesh_forward_host_id: null as string | null,
  mesh_forward_entry_port: null as number | null,
  mesh_forward_target_port: null as number | null,
  env_vars_text: '',
  // 端口映射默认给一行初始空行（宿主/容器端口均为 0，仅占位展示）：
  // 用户一眼可见填法，提交与校验时把“双 0 空行”当未填忽略。
  ports: [{ host: 0, container: 0, bind_scope: 'public' }] as (PortMapping & { bind_scope: 'public' | 'mesh' })[],
  volumes_text: '',
  healthcheck_url: '',
  container_name: '',
  template_params: {} as Record<string, string>,
  // 域名与反代（可选，创建后立即绑定）
  domain: '',
  proxy_mode: 'local' as 'local' | 'gateway',
  gateway_host_id: null as string | null,
})

// ---- 域名与证书覆盖探测/签发配置 ----
export interface CreateDomainItem {
  id: number
  domain: string
  cert_id: string
  // HTTPS 开关（默认开）：开启但暂无可用证书时，绑定仍会立即以 HTTP 生效，
  // 证书由后端在后台签发，成功后自动升级到 443；关闭则仅 HTTP 访问且不签发证书。
  https: boolean
  force_https: boolean
  certCover: CertCover | null
  loading: boolean
  error: string
  seq: number
  timer: ReturnType<typeof setTimeout> | null
}

let nextRowId = 1
const domainRows = ref<CreateDomainItem[]>([
  {
    id: nextRowId++,
    domain: '',
    cert_id: '',
    https: true,
    force_https: false,
    certCover: null,
    loading: false,
    error: '',
    seq: 0,
    timer: null,
  },
])

const availableCerts = ref<Certificate[]>([])
const certOptions = ref<{ label: string; value: string }[]>([])
// 提交按钮文案（创建后绑定反代时短暂显示，不等待证书签发）
const creatingLabel = ref('')

// 证书配置（与详情页共用）：ACME 账户、验证方式、任务日志弹窗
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
} = useCertIssuance()

function certDaysRemaining(notAfter: string): number {
  const diff = new Date(notAfter).getTime() - Date.now()
  return Math.max(0, Math.ceil(diff / (1000 * 60 * 60 * 24)))
}

function updateCertOptions() {
  certOptions.value = availableCerts.value.map((c) => {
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
}

// 证书支撑数据：可选证书清单（高级手动指定用）+ 自动签发配置（ACME 账户 / dns-mng）
async function loadCertSupport() {
  const certs = await listCerts().catch(() => [] as Certificate[])
  availableCerts.value = certs
  updateCertOptions()
  void loadIssueSupport()
}

function addDomainRow() {
  domainRows.value.push({
    id: nextRowId++,
    domain: '',
    cert_id: '',
    https: true,
    force_https: false,
    certCover: null,
    loading: false,
    error: '',
    seq: 0,
    timer: null,
  })
}

function removeDomainRow(idx: number) {
  const row = domainRows.value[idx]
  if (row.timer) clearTimeout(row.timer)
  domainRows.value.splice(idx, 1)
  if (domainRows.value.length === 0) {
    addDomainRow()
  }
}

function onDomainRowChange(row: CreateDomainItem) {
  if (row.timer) clearTimeout(row.timer)
  const d = row.domain.trim().toLowerCase()
  if (domainRows.value[0]?.id === row.id) {
    form.domain = row.domain
  }
  // 新探测一排期就作废旧结果与在途请求（seq++ 让迟到的旧响应无法写回）：
  // 旧 certCover 若留到新探测返回，防抖 + 请求期间会按旧结论渲染自动签发区
  // 而闪烁一次。清掉后该行回到“未知”态，探测期间不参与 autoIssueDomains。
  row.seq++
  row.certCover = null
  row.error = ''
  if (!d) {
    row.cert_id = ''
    row.loading = false
    return
  }
  // 仅 HTTP 的域名不需要证书，探测没有意义（也不该用“暂无证书”吓唬用户）。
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
      row.certCover = cover
    } catch {
      if (seq !== row.seq) return
      row.certCover = null
      row.error = '覆盖探测失败（可手动选择证书）'
    } finally {
      if (seq === row.seq) row.loading = false
    }
  }, 500)
}

watch(() => form.domain, (newVal) => {
  if (domainRows.value[0] && domainRows.value[0].domain !== newVal) {
    domainRows.value[0].domain = newVal
    onDomainRowChange(domainRows.value[0])
  }
})

// 切换 HTTPS：关掉时丢弃覆盖探测结果（该域名不再需要证书）；打开时重新探测。
function onDomainHttpsChange(row: CreateDomainItem) {
  row.seq++
  row.certCover = null
  row.loading = false
  if (!row.https) return
  onDomainRowChange(row)
}

onUnmounted(() => {
  for (const r of domainRows.value) {
    if (r.timer) clearTimeout(r.timer)
  }
})

const activeDomains = computed(() => {
  return domainRows.value.filter((r) => r.domain.trim().length > 0)
})

function domainHasUsableCert(row: CreateDomainItem): boolean {
  return row.certCover?.covered === true && row.certCover.usable !== false
}

// 未显式指定证书、且当前也没有可用证书覆盖的域名：保存时由服务端自动匹配，
// 匹配不到再对这些域名批量签发一张多 SAN 证书后重试绑定。
// 探测进行中的行按“未知”排除，否则新探测在防抖 + 请求期间会按旧结论
// 让“部分域名暂无可用证书”提醒闪烁一次；探测失败落回 cover=null 的行
// 仍算未覆盖（提交时服务端说了算）。
const autoIssueDomains = computed(() => {
  return activeDomains.value.filter((r) => r.https && !r.cert_id && !r.loading && !domainHasUsableCert(r))
})

const hasUncoveredDomains = computed(() => autoIssueDomains.value.length > 0)

const isIPDomain = (d: string) => /^(\d{1,3}\.){3}\d{1,3}$/.test(d.trim()) || d.includes(':')

const mergeableCerts = computed(() => {
  const ids = new Set<string>()
  for (const r of activeDomains.value) {
    if (!r.https) continue
    if (r.cert_id) ids.add(r.cert_id)
    else if (r.certCover?.covered && r.certCover.usable !== false && r.certCover.cert?.id) {
      ids.add(r.certCover.cert.id)
    }
  }
  return availableCerts.value.filter((c) =>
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

watch(() => autoIssueDomains.value.length, (n) => {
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
  const extra = autoIssueDomains.value.map((r) => r.domain.trim().toLowerCase()).filter(Boolean)
  return Array.from(new Set([...base.map((d) => d.trim().toLowerCase()), ...extra]))
})

const overallCertStatus = computed<'' | 'covered' | 'issue' | 'selected'>(() => {
  const tlsRows = activeDomains.value.filter((r) => r.https)
  if (tlsRows.length === 0) return ''
  if (tlsRows.some((r) => r.loading)) return ''
  if (tlsRows.every((r) => !!r.cert_id)) return 'selected'
  if (!tlsRows.some((r) => !r.cert_id && !domainHasUsableCert(r))) return 'covered'
  return 'issue'
})

// 高级手动指定证书：'' 是真实选项（自动匹配），不走 §8.3.1 的 null 空值约定
const certOverrideOptions = computed(() => [
  { label: '自动匹配（推荐）', value: '' },
  ...certOptions.value,
])

function domainCertHint(row: CreateDomainItem): { tone: 'ok' | 'warn'; text: string } {
  if (!row.https) {
    return { tone: 'ok', text: '仅 HTTP 访问（不匹配、不签发证书）' }
  }
  if (row.cert_id) {
    const c = availableCerts.value.find((x) => x.id === row.cert_id)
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
    return { tone: 'ok', text: `已手动指定证书：${c ? c.domains.join(', ') : row.cert_id}（保存时直接绑定）` }
  }
  if (row.certCover?.covered) {
    if (row.certCover.usable !== false && row.certCover.cert) {
      return {
        tone: 'ok',
        text: `已匹配可用证书：${row.certCover.cert.domains.join(', ')}（保存时自动绑定）`,
      }
    }
    return {
      tone: 'warn',
      text: `已有覆盖证书但当前不可用（${row.certCover.reason || '不可用'}），保存时先以 HTTP 绑定，并在后台重新签发，成功后自动启用 HTTPS`,
    }
  }
  return { tone: 'warn', text: '暂无覆盖证书：保存时先以 HTTP 绑定，证书在后台签发，成功后自动启用 HTTPS' }
}

// 选模板后预填端口与卷，参数控件读模板 EnvFields + ConfigParams
const selectedTemplate = computed(() =>
  templates.value.find((t) => t.id === form.template_id),
)

// 模板参数表单同时渲染两类参数：环境变量（进容器 env）与配置参数
//（不进 env，只用于渲染模板配置文件，如 Headscale 的 server_url）。
const templateParamFields = computed(() => [
  ...(selectedTemplate.value?.env_fields ?? []),
  ...(selectedTemplate.value?.config_params ?? []),
])

// Headscale 的 server_url 就是客户端拨得到的入口，按优先级取：
// 已绑域名 → 域名（HTTPS 开关决定 scheme，反代到容器 8080，不必再暴露 18090）；
// 否则 → 部署主机公网 IP + 面板里映射出去的宿主端口。
// 记下「上一次自动填进参数框的值」——只有仍等于它的字段才继续跟随主机/端口/域名变化，
// 用户手改成别的地址后一律保持不动。
const headscaleAutoURL = ref('')

function headscaleServerURL(): string {
  const bound = domainRows.value.find((r) => r.domain.trim())
  if (bound) {
    const domain = bound.domain.trim()
    return `${bound.https ? 'https' : 'http'}://${domain}`
  }
  const host = selectedHost.value
  if (!host?.public_ip) return ''
  const port = Number(form.ports[0]?.host) || 18090
  return `http://${host.public_ip}:${port}`
}

function syncHeadscaleServerURL() {
  if (form.template_id !== 'headscale') return
  const next = headscaleServerURL()
  if (!next) return
  const current = form.template_params['SERVER_URL'] ?? ''
  if (current && current !== headscaleAutoURL.value) return
  form.template_params['SERVER_URL'] = next
  headscaleAutoURL.value = next
}

function selectTemplate(id: string) {
  form.template_id = id
  const tpl = templates.value.find((t) => t.id === id)
  if (!tpl) return
  if (!form.name) form.name = tpl.id
  form.ports = [{
    host: tpl.default_port,
    container: tpl.container_port,
    bind_scope: tpl.id === 'redis' || tpl.id === 'mysql' || tpl.id === 'postgres' ? 'mesh' : 'public',
  }]
  form.volumes_text = (tpl.default_volumes ?? []).join('\n') || tpl.default_volume || ''
  form.template_params = {}
  headscaleAutoURL.value = ''
  // 模板与主机谁先选都行：这里先按已有主机填一次，主机/端口之后变化由 watch 补齐。
  syncHeadscaleServerURL()
}

// 主机列表、所选主机的公网 IP、宿主端口或已绑域名变了就重算预填值（手改过的值不受影响）。
// 主机列表异步到达也要重算一次，避免先带 host_id 再加载主机时永远填不上。
watch(
  () => [
    form.host_id,
    hosts.value.find((h) => h.id === form.host_id)?.public_ip || '',
    form.ports.map((p) => p.host).join(','),
    domainRows.value.map((r) => (r.domain.trim() ? `${r.domain.trim()}:${r.https}` : '')).join(','),
  ],
  () => syncHeadscaleServerURL(),
)

function isEmptyPortRow(p: { host: number; container: number }): boolean {
  return p.host === 0 && p.container === 0
}

// 端口列表是否“实际为空”：无行，或仅剩初始/用户清空后的双 0 空行。
function isPortsEffectivelyEmpty(): boolean {
  return form.ports.length === 0 || form.ports.every(isEmptyPortRow)
}

const effectiveIsImage = computed(
  () => sourceMode.value === 'image' || (sourceMode.value === 'git' && gitDeliveryMode.value === 'ci'),
)
const isGitLocal = computed(
  () => sourceMode.value === 'git' && gitDeliveryMode.value === 'local',
)

watch(sourceMode, (mode) => {
  // 切来源时清空模板残留，避免把模板端口误提交成镜像应用的配置
  if (mode !== 'template') {
    form.template_id = ''
    form.template_params = {}
  }
  if ((mode === 'image' || (mode === 'git' && gitDeliveryMode.value === 'ci')) && isPortsEffectivelyEmpty()) {
    form.ports = [{ host: 8080, container: 8080, bind_scope: 'public' }]
  }
})

watch(gitDeliveryMode, (mode) => {
  if (sourceMode.value !== 'git') return
  if (mode === 'ci') {
    form.image_auto_deploy = true
    const ghSlug = extractGitHubFullName(form.repo_url)
    if (ghSlug) {
      form.ci_repo = ghSlug
      if (!form.image.trim() || form.image === lastAutoCIImage) {
        lastAutoCIImage = `ghcr.io/${ghSlug.toLowerCase()}:latest`
        form.image = lastAutoCIImage
      }
    }
    if (isPortsEffectivelyEmpty()) {
      form.ports = [{ host: 8080, container: 8080, bind_scope: 'public' }]
    }
  }
})

// ---- 镜像 / 仓库真实元数据探测（只读辅助，失败静默不打扰手动填写）----
// 探测结果用于提示与一键预填端口/环境变量/构建方式，绝不自动提交表单。

let probeSeq = 0
const imageProbe = ref<{ loading: boolean; data: ImageMetadata | null; error: string }>({
  loading: false, data: null, error: '',
})
let lastProbedImage = ''
let lastProbedRegistryVault = ''

function plausibleImageRef(v: string): boolean {
  const s = v.trim()
  if (!s || /\s/.test(s) || s.includes('://') || s.includes('@')) return false
  return /^[a-zA-Z0-9][\w./:-]*$/.test(s)
}

async function probeImage() {
  const v = form.image.trim()
  const vaultId = form.registry_vault_id || ''
  if (imageProbe.value.data || imageProbe.value.error) {
    imageProbe.value = { loading: false, data: null, error: '' }
  }
  if (!plausibleImageRef(v)) return
  lastProbedImage = v
  lastProbedRegistryVault = vaultId
  const seq = ++probeSeq
  imageProbe.value.loading = true
  try {
    const meta = await inspectImage(v, { registry_vault_id: vaultId || undefined })
    if (
      seq !== probeSeq ||
      lastProbedImage !== form.image.trim() ||
      lastProbedRegistryVault !== (form.registry_vault_id || '')
    ) {
      return
    }
    imageProbe.value = { loading: false, data: meta, error: '' }
  } catch (e: any) {
    if (seq !== probeSeq) return
    imageProbe.value = { loading: false, data: null, error: e?.message || '镜像元数据读取失败' }
  }
}

watch(() => form.image, () => {
  if (form.image.trim() !== lastProbedImage) {
    lastProbedImage = ''
    imageProbe.value = { loading: false, data: null, error: '' }
  }
})

watch(() => form.registry_vault_id, (val) => {
  const nextVault = val || ''
  if (nextVault !== lastProbedRegistryVault) {
    lastProbedRegistryVault = ''
    if (effectiveIsImage.value && plausibleImageRef(form.image)) {
      void probeImage()
    }
  }
})

const imageProbeSummary = computed(() => {
  const m = imageProbe.value.data
  if (!m) return ''
  const parts: string[] = []
  parts.push(m.exposed_ports?.length ? `端口 ${m.exposed_ports.join(' / ')}` : '未声明暴露端口')
  const envCount = Object.keys(m.env_vars || {}).length
  if (envCount > 0) parts.push(`预置变量 ${envCount} 项`)
  if (m.volumes?.length) parts.push(`数据卷 ${m.volumes.length} 项`)
  return parts.join(' · ')
})

// 探测值进表单前的过滤与挂载卷生成（与 AI 事实补齐同口径）：
// 通用运行时变量（PATH/HOSTNAME 等）只是容器底噪，不进表单；但无值声明
// 不是底噪——Dockerfile / .env.example 里声明了键就是必要的变量，空值以
// KEY= 形式保留进表单，是提醒用户填，不是编造值；提交前用户看得见。
const genericProbeEnvKeys = new Set(['PATH', 'LANG', 'LC_ALL', 'LC_CTYPE', 'LANGUAGE', 'HOSTNAME', 'TERM'])

function probeEnvText(vars: Record<string, string>): string {
  return Object.entries(vars || {})
    .filter(([k]) => !genericProbeEnvKeys.has(k))
    .map(([k, v]) => `${k}=${v ?? ''}`)
    .join('\n')
}

// 仓库 Dockerfile 模式的环境变量合并：Dockerfile ENV 优先，.env.example
// 补其余声明键（示例值原样带入、空值留 KEY=，提交前用户核对）；按 key
// 排序，方便逐项核对。
function mergeProbeEnvText(primary: Record<string, string>, extra: Record<string, string>): string {
  const merged = new Map<string, string>()
  for (const [k, v] of Object.entries(primary || {})) {
    if (!genericProbeEnvKeys.has(k)) merged.set(k, v ?? '')
  }
  for (const [k, v] of Object.entries(extra || {})) {
    if (!genericProbeEnvKeys.has(k) && !merged.has(k)) merged.set(k, v ?? '')
  }
  return [...merged.entries()]
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([k, v]) => `${k}=${v}`)
    .join('\n')
}

function slugifyAppName(s: string): string {
  const slug = s.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '')
  return slug || 'app'
}

function probeVolumeSpecs(containerPaths: string[], appName: string): string[] {
  const slug = slugifyAppName(appName)
  const used = new Set<string>()
  const specs: string[] = []
  for (const c of containerPaths || []) {
    if (!c) continue
    const seg = c.split('/').filter(Boolean).pop() || 'data'
    let hostDir = `/opt/apps/${slug}/${seg}`
    let n = 2
    while (used.has(hostDir)) hostDir = `/opt/apps/${slug}/${seg}-${n++}`
    used.add(hostDir)
    specs.push(`${hostDir}:${c}`)
  }
  return specs
}

function applyImageProbe() {
  const m = imageProbe.value.data
  if (!m) return
  // 先补名字，挂载卷的宿主路径要用它生成 slug。
  if (!form.name.trim()) {
    const seg = (m.repository || '').split('/').pop() || ''
    if (seg) form.name = seg
  }
  const real = (m.exposed_ports || []).filter((p) => p > 0 && p <= 65535)
  if (real.length > 0) {
    const isPlaceholder = (form.ports.length === 1
      && form.ports[0].host === 8080 && form.ports[0].container === 8080)
      || (form.ports.length === 1 && isEmptyPortRow(form.ports[0]))
    if (form.ports.length === 0 || isPlaceholder) {
      form.ports = real.map((p) => ({ host: p, container: p, bind_scope: 'public' as const }))
    } else {
      const realSet = new Set(real)
      const kept = form.ports.filter((p) => realSet.has(p.container))
      form.ports = kept.length > 0
        ? kept
        : real.map((p) => ({ host: p, container: p, bind_scope: 'public' as const }))
    }
  }
  if (!form.env_vars_text.trim()) {
    const text = probeEnvText(m.env_vars || {})
    if (text) form.env_vars_text = text
  }
  if (!form.volumes_text.trim() && (m.volumes || []).length > 0) {
    form.volumes_text = probeVolumeSpecs(m.volumes, form.name).join('\n')
  }
  if (!form.healthcheck_url.trim() && real.length > 0) {
    form.healthcheck_url = `http://127.0.0.1:${real[0]}/`
  }
  message.success('已按镜像真实配置带入端口、环境变量与挂载卷，请核对后提交')
}

const repoProbe = ref<{ loading: boolean; data: RepoMetadata | null; error: string }>({
  loading: false, data: null, error: '',
})
let lastProbedRepo = ''
// 构建方式的单选框一旦被用户手点过就不再自动替用户切换
let buildTypeTouched = false
function markBuildTypeTouched() {
  buildTypeTouched = true
}

function extractGitHubFullName(v: string): string {
  const s = v.trim().replace(/\/+$/, '').replace(/\.git$/i, '')
  const m = s.match(/github\.com[:/]([\w.-]+\/[\w.-]+)/i)
  return m ? m[1] : ''
}

function normalizeRepoURL(v: string): string {
  return v.trim().toLowerCase().replace(/\.git$/, '').replace(/\/+$/, '')
}

function isGitHubRepoURL(v: string): boolean {
  return /^https?:\/\/(www\.)?github\.com\/[\w.-]+\/[\w.-]+/i.test(v.trim())
}

async function probeRepo(url: string) {
  const v = url.trim()
  if (repoProbe.value.data || repoProbe.value.error) {
    repoProbe.value = { loading: false, data: null, error: '' }
  }
  if (!isGitHubRepoURL(v)) return
  lastProbedRepo = normalizeRepoURL(v)
  const seq = ++probeSeq
  repoProbe.value.loading = true
  try {
    const meta = await inspectRepo(v, {
      branch: form.branch.trim() || undefined,
      build_context: form.build_context.trim() || undefined,
      auth_vault_id: form.auth_vault_id || undefined,
    })
    if (seq !== probeSeq || lastProbedRepo !== normalizeRepoURL(form.repo_url)) return
    repoProbe.value = { loading: false, data: meta, error: '' }
    applyRepoProbeAuto(meta)
  } catch (e: any) {
    if (seq !== probeSeq) return
    repoProbe.value = { loading: false, data: null, error: e?.message || '仓库配置读取失败' }
  }
}

watch(() => form.repo_url, () => {
  if (normalizeRepoURL(form.repo_url) !== lastProbedRepo) {
    lastProbedRepo = ''
    repoProbe.value = { loading: false, data: null, error: '' }
  }
  const slug = extractGitHubFullName(form.repo_url)
  if (!form.ci_repo.trim() || form.ci_repo === lastAutoCIRepo) {
    lastAutoCIRepo = slug
    form.ci_repo = slug
  }
  if (sourceMode.value === 'git' && (!form.image.trim() || form.image === lastAutoCIImage)) {
    lastAutoCIImage = slug ? `ghcr.io/${slug.toLowerCase()}:latest` : ''
    form.image = lastAutoCIImage
  }
})

// 生效的 Compose 模式：raw_compose 来源，或 Git 本地构建且构建方式为 compose。
const isGitCompose = computed(
  () => isGitLocal.value && form.build_type === 'compose',
)
const isComposeMode = computed(() => sourceMode.value === 'compose' || isGitCompose.value)

// Dockerfile/Compose 路径是否被用户手填过：手填的路径永不被探测或切模式覆盖。
let dockerfilePathTouched = false
function markDockerfilePathTouched() {
  dockerfilePathTouched = true
}

// 探测结果带入表单（仅 Dockerfile 模式）：端口（仅端口列表为空时）、
// 环境变量与数据卷（仅对应字段为空时）。探测时与切回 Dockerfile 模式时
// 共用同一套规则，行为一致。
function fillFormFromProbe(meta: RepoMetadata) {
  if (form.build_type !== 'dockerfile') return
  if (meta.exposed_ports?.length && isPortsEffectivelyEmpty()) {
    form.ports = meta.exposed_ports
      .filter((p) => p > 0 && p <= 65535)
      .map((p) => ({ host: p, container: p, bind_scope: 'public' as const }))
  }
  if (!form.env_vars_text.trim()) {
    const text = mergeProbeEnvText(meta.dockerfile_env || {}, meta.env_example || {})
    if (text) form.env_vars_text = text
  }
  if (!form.volumes_text.trim() && (meta.volumes || []).length > 0) {
    form.volumes_text = probeVolumeSpecs(meta.volumes, form.name).join('\n')
  }
}

// 切构建方式时路径与带入值跟随：未手填过路径时，按新模式填探测到的文件
// 或模式默认值；手填过的路径不动。切回 Dockerfile 时把探测到的端口/env/卷
// 按同一套规则补填（探测发生在 Compose 模式时当时不会填）。
watch(
  () => form.build_type,
  (t) => {
    if (!dockerfilePathTouched) {
      const m = repoProbe.value.data
      if (t === 'compose') {
        form.dockerfile = m?.compose_file || 'compose.yaml'
      } else {
        form.dockerfile = m?.dockerfile_path || 'Dockerfile'
      }
    }
    if (t === 'dockerfile') {
      const m = repoProbe.value.data
      if (m) fillFormFromProbe(m)
    }
  },
)

// 探测到事实后自动对齐：构建方式（仅用户未手改时）、编排/Dockerfile 路径
//（仅路径未被用户手填过时）、Dockerfile 模式下端口映射（仅端口列表为空时）。
function applyRepoProbeAuto(meta: RepoMetadata) {
  if (!buildTypeTouched) {
    if (meta.has_compose && !meta.has_dockerfile) {
      form.build_type = 'compose'
    } else if (meta.has_dockerfile && !meta.has_compose) {
      form.build_type = 'dockerfile'
    }
  }
  // 路径未被用户手填过时才按探测结果填；手填的路径永不覆盖。
  if (!dockerfilePathTouched) {
    if (form.build_type === 'compose') {
      if (meta.has_compose) {
        form.dockerfile = meta.compose_file || 'compose.yaml'
      }
    } else if (meta.has_dockerfile) {
      form.dockerfile = meta.dockerfile_path || 'Dockerfile'
    }
  }
  if (meta.branch && (!form.branch.trim() || form.branch.trim() === 'main') && meta.branch !== 'main') {
    form.branch = meta.branch
  }
  if (!form.name.trim() && meta.name) {
    form.name = meta.name
  }
  // Dockerfile 模式才补表单级 env/卷：Compose 模式下编排文件本身就是权威，
  // 表单 env/卷不会被部署使用，填了反而误导。健康检查不自动补：探测只能
  // 给出端口、给不出该服务是不是 HTTP，静默填 http 探针会让 TCP 服务
  // （如 Redis）在部署后 60 秒探针失败；留给用户或镜像按钮显式确认。
  // env 合并 Dockerfile ENV 与 .env.example：示例声明的键都是必要的变量，
  // 有值原样带入、无值留 KEY= 提醒填写，不因无值就丢掉整项。
  fillFormFromProbe(meta)
}

// 探测标签：普通项是单个 NTag；.env 键列表拆成「短标签 + 可换行文本」——
// NTag 内部 white-space: nowrap，整行拼成一个标签时窄屏会溢出卡片，
// .probe-bar 的 flex-wrap 只能在标签之间换行、拆不开它。
type RepoProbeTag = { label: string; text?: string }

const repoProbeTags = computed((): RepoProbeTag[] => {
  const m = repoProbe.value.data
  if (!m) return []
  const tags: RepoProbeTag[] = []
  if (m.has_compose) tags.push({ label: `编排文件 ${m.compose_file}` })
  if (m.has_dockerfile) {
    tags.push({
      label: m.exposed_ports?.length
        ? `${m.dockerfile_path}（EXPOSE ${m.exposed_ports.join(' / ')}）`
        : m.dockerfile_path,
    })
  }
  if (!m.has_compose && !m.has_dockerfile) {
    tags.push({ label: m.language ? `未检出 Dockerfile/Compose（${m.language} 项目）` : '未检出 Dockerfile/Compose' })
  }
  const envKeys = Object.keys(m.env_example || {} || {})
  if (envKeys.length > 0) {
    tags.push({
      label: '.env 示例键',
      text: `${envKeys.slice(0, 6).join('、')}${envKeys.length > 6 ? '…' : ''}${form.build_type === 'dockerfile' ? '（已带入环境变量）' : ''}`,
    })
  }
  if ((m.volumes || []).length > 0) {
    tags.push({ label: `数据卷 ${m.volumes.length} 项${form.build_type === 'dockerfile' ? '（已自动带入表单）' : ''}` })
  }
  return tags
})

const bindScopeOptions = [
  { label: '公网开放 (0.0.0.0)', value: 'public' },
  { label: '仅异地组网 (Tailscale IP)', value: 'mesh' },
]

const hostOptions = computed(() =>
  hosts.value.map((h) => {
    const mesh = meshIPMap.value.get(h.id)
    const parts = [h.hostname]
    if (h.public_ip) parts.push(h.public_ip)
    parts.push(mesh ? `组网 ${mesh}` : '未组网')
    if (h.status !== 'online') parts.push('离线')
    return {
      label: parts.join(' · '),
      value: h.id,
      disabled: h.status !== 'online',
    }
  }),
)

// 网关主机不能是应用主机自身（相同场景即 local）；到应用主机的链路有两种：
// 双方都在组网内走 100.x（组网直达），否则直连应用主机的公网/内网 IP——
// 异地组网不是网关模式的必需条件。
const gatewayOptions = computed(() => {
  const appMesh = form.host_id ? meshIPMap.value.get(form.host_id) || '' : ''
  const list = hosts.value
    .filter((h) => h.status === 'online')
    .map((h) => {
      const mesh = meshIPMap.value.get(h.id) || ''
      const path = mesh && appMesh ? '组网直达' : '直连'
      const recommended = !!h.public_ip
      const tags = [h.public_ip ? `公网 ${h.public_ip}` : '无公网 IP', mesh ? `组网 ${mesh}` : '未组网', path]
      return {
        label: `${h.hostname}（${tags.join(' · ')}${recommended ? '，推荐' : ''}）`,
        value: h.id,
        disabled: h.id === form.host_id,
        rank: recommended ? 0 : 1,
      }
    })
  list.sort((a, b) => a.rank - b.rank)
  return list
})

const meshIPMap = computed(() => {
  const m = new Map<string, string>()
  for (const n of meshNodes.value) {
    if (n.ip) m.set(n.host_id, n.ip)
  }
  return m
})

// 选中主机的组网 IP：实时探测值优先、缓存兜底（与部署侧 resolveMeshIP 同序）
const selectedHostMeshIP = computed(() => {
  if (meshProbeResult.value?.hostId === form.host_id && meshProbeResult.value.ip) {
    return meshProbeResult.value.ip
  }
  return form.host_id ? meshIPMap.value.get(form.host_id) || '' : ''
})

const selectedHostMeshSource = computed<'' | 'live' | 'cache'>(() => {
  if (meshProbeResult.value?.hostId === form.host_id && meshProbeResult.value.ip) {
    return meshProbeResult.value.source
  }
  return form.host_id && meshIPMap.value.get(form.host_id) ? 'cache' : ''
})

const selectedHost = computed(() => hosts.value.find((h) => h.id === form.host_id) || null)
const selectedGateway = computed(() => hosts.value.find((h) => h.id === form.gateway_host_id) || null)
const hasMeshPort = computed(() => form.ports.some((p) => p.bind_scope === 'mesh'))
// 网关与应用主机都已在组网内才走 100.x；否则网关直连应用主机（公网/内网 IP）
const gatewayMeshLink = computed(() =>
  bothMeshed(selectedHostMeshIP.value, meshIPMap.value.get(form.gateway_host_id || '')),
)

// ---- 组网端口转发：入口主机下拉与直连/组网状态判定 ----
const forwardHostOptions = computed(() => {
  return hosts.value
    .filter((h) => h.status === 'online')
    .map((h) => {
      const isSelf = h.id === form.host_id
      const meshIP = meshIPMap.value.get(h.id) || ''
      const tags: string[] = []
      if (h.public_ip) tags.push(`公网 ${h.public_ip}`)
      if (meshIP) tags.push(`组网 ${meshIP}`)
      else tags.push('未组网')
      if (isSelf) tags.push('应用所在主机，不可选')
      const tagStr = tags.length ? ` (${tags.join(' · ')})` : ''
      return {
        label: `${h.hostname}${tagStr}`,
        value: h.id,
        disabled: isSelf,
        hasPublicIp: !!h.public_ip,
        hasMeshIp: !!meshIP,
      }
    })
    .sort((a, b) => {
      if (a.disabled !== b.disabled) return a.disabled ? 1 : -1
      if (a.hasPublicIp !== b.hasPublicIp) return a.hasPublicIp ? -1 : 1
      return 0
    })
})

const selectedForwardHost = computed(() =>
  hosts.value.find((h) => h.id === form.mesh_forward_host_id) || null,
)

const forwardMeshLink = computed(() =>
  bothMeshed(selectedHostMeshIP.value, meshIPMap.value.get(form.mesh_forward_host_id || '')),
)

// 开启组网转发时，自动从已有端口映射中推荐预填目标端口和入口端口
watch(() => form.mesh_forward_enabled, (enabled) => {
  if (enabled) {
    if (!form.mesh_forward_target_port && form.ports.length > 0 && form.ports[0].host > 0) {
      form.mesh_forward_target_port = form.ports[0].host
    }
    if (!form.mesh_forward_entry_port && form.mesh_forward_target_port) {
      form.mesh_forward_entry_port = form.mesh_forward_target_port
    }
  }
})

// 端口是后填进来的（模板/镜像/仓库探测都可能晚于开启转发），目标端口
// 仍为空时跟随首个端口补齐；已填的值永不覆盖。
watch(() => form.ports.map((p) => p.host).join(','), () => {
  if (form.mesh_forward_enabled && !form.mesh_forward_target_port
    && form.ports.length > 0 && form.ports[0].host > 0) {
    form.mesh_forward_target_port = form.ports[0].host
  }
})

// 切到网关模式时，若只剩一个可选网关（在线且非应用主机），直接选中它。
watch(() => form.proxy_mode, (mode) => {
  if (mode === 'gateway' && !form.gateway_host_id) {
    const candidates = gatewayOptions.value.filter((o) => !o.disabled)
    if (candidates.length === 1) form.gateway_host_id = candidates[0].value
  }
})

// 选中主机后实时探测其组网 IP（只读端点，不记审计）：--reset 重加入会更换
// 100.x 地址，纯缓存值可能误导用户。
let meshProbeSeq = 0
watch(() => form.host_id, async (id) => {
  meshProbeResult.value = null
  // 应用主机变更后，原网关与原转发入口若恰好等于新主机则失去意义，清掉避免提交时报错
  if (form.gateway_host_id && form.gateway_host_id === id) form.gateway_host_id = null
  if (form.mesh_forward_host_id && form.mesh_forward_host_id === id) form.mesh_forward_host_id = null
  if (!id) return
  const seq = ++meshProbeSeq
  meshProbeLoading.value = true
  try {
    const r = await probeMeshIP(id)
    if (seq !== meshProbeSeq) return
    meshProbeResult.value = { hostId: id, ip: r.ip, source: (r.source || '') as '' | 'live' | 'cache' }
  } catch {
    if (seq !== meshProbeSeq) return
    meshProbeResult.value = null
  } finally {
    if (seq === meshProbeSeq) meshProbeLoading.value = false
  }
})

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

const repoAccountOptions = computed(() => {
  const accounts = new Set<string>()
  for (const r of appInstalledRepos.value) {
    if (r.account) accounts.add(r.account)
  }
  return Array.from(accounts).map((a) => ({ label: `@${a}`, value: a }))
})

const filteredAppRepos = computed(() => {
  if (!selectedAccountFilter.value) return appInstalledRepos.value
  return appInstalledRepos.value.filter((r) => r.account === selectedAccountFilter.value)
})

const repoOptions = computed(() =>
  filteredAppRepos.value.map((r) => ({
    label: [r.full_name, r.description || '', r.language || ''].filter(Boolean).join(' '),
    value: r.full_name,
    raw: r,
  })),
)

function renderRepoLabel(option: { value?: string | number; raw?: GitHubAppInstalledRepo }) {
  const r = option.raw
  if (!r) return String(option.value ?? '')
  return h('div', { style: 'display:flex;align-items:center;gap:8px;min-width:0;width:100%' }, [
    h('span', { style: 'font-weight:600;white-space:nowrap' }, r.full_name),
    r.private
      ? h(NTag, { size: 'tiny', type: 'warning', bordered: false }, { default: () => '私有' })
      : null,
    r.language
      ? h(NTag, { size: 'tiny', type: 'info', bordered: false }, { default: () => r.language })
      : null,
    r.description
      ? h('span', { style: 'color:var(--text-secondary);font-size:12px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;flex:1' }, r.description)
      : null,
  ])
}

const branchOptions = computed(() =>
  appBranches.value.map((b) => ({
    label: b,
    value: b,
  })),
)

// ---- 代码推送自动部署 ----
// 无论来自「GitHub App 授权仓库」还是「手动仓库 URL」，只要指向已被 GitHub App
// 覆盖的 GitHub 仓库（且安装未暂停），推送即走 App 级事件，不需手动复制 Webhook。
const selectedRepoAppCovered = computed(() => {
  const slug =
    gitInputMode.value === 'app' && selectedRepoFullName.value
      ? selectedRepoFullName.value
      : extractGitHubFullName(form.repo_url)
  if (!slug) return false
  const lower = slug.toLowerCase()
  return appInstalledRepos.value.some((r) => r.full_name.toLowerCase() === lower)
})

const autoDeployRepoReady = computed(() =>
  gitInputMode.value === 'app' ? !!selectedRepoFullName.value : form.repo_url.trim() !== '',
)

const autoDeployMechanism = computed<'app' | 'manual'>(() =>
  selectedRepoAppCovered.value ? 'app' : 'manual',
)

const autoDeployMechanismLabel = computed(() =>
  autoDeployMechanism.value === 'app' ? 'GitHub App 托管' : '手动 Webhook',
)

const autoDeployHint = computed(() => {
  if (!form.auto_deploy) {
    return '已关闭：推送代码不会触发部署；创建后仍可在应用详情页开启。'
  }
  if (!autoDeployRepoReady.value) {
    return '选定或填写仓库后自动识别触发方式。'
  }
  const branch = form.branch.trim() || 'main'
  if (autoDeployMechanism.value === 'app') {
    return `该仓库在 GitHub App 安装范围内：推送 ${branch} 分支时由 App 级事件自动触发部署，无需手动配置 Webhook。`
  }
  return '该仓库未命中当前 GitHub App 安装范围（如自建 Git / 其他 GitHub 账号）：创建后可在应用详情页复制 Webhook 地址到仓库 Push 事件。'
})

const parsedEnvVars = computed<Record<string, string> | undefined>(() => {
  // 模板来源的 env 由 TemplateParams 渲染，不读文本框
  if (sourceMode.value === 'template') return undefined
  const text = form.env_vars_text.trim()
  if (!text) return undefined
  const vars: Record<string, string> = {}
  for (const line of text.split('\n')) {
    const trimmed = line.trim()
    if (!trimmed || trimmed.startsWith('#')) continue
    const eq = trimmed.indexOf('=')
    if (eq <= 0) continue
    vars[trimmed.slice(0, eq).trim()] = trimmed.slice(eq + 1).trim()
  }
  return Object.keys(vars).length > 0 ? vars : undefined
})

const parsedVolumes = computed<string[] | undefined>(() => {
  const text = form.volumes_text.trim()
  if (!text) return undefined
  const list = text
    .split('\n')
    .map((l) => l.trim())
    .filter((l) => l.length > 0)
  return list.length > 0 ? list : undefined
})

// 当前表单快照，随每次 AI 请求带给后端作上下文（密钥值由后端脱敏）。
const formSnapshot = computed<AppFormSnapshot>(() => ({
  source_mode: sourceMode.value,
  name: form.name,
  container_name: form.container_name,
  host_id: form.host_id || '',
  template_id: form.template_id,
  template_params: { ...form.template_params },
  image: form.image,
  compose_content: form.compose_content,
  mesh_forward_enabled: form.mesh_forward_enabled,
  mesh_forward_host_id: form.mesh_forward_host_id || '',
  mesh_forward_entry_port: form.mesh_forward_entry_port ?? 0,
  mesh_forward_target_port: form.mesh_forward_target_port ?? 0,
  repo_url: form.repo_url,
  branch: form.branch,
  auth_vault_id: form.auth_vault_id || '',
  auto_deploy: form.auto_deploy,
  build_type: form.build_type,
  dockerfile: form.dockerfile,
  build_context: form.build_context,
  build_timeout_sec: form.build_timeout_sec,
  ports: form.ports.map((p) => ({ host: p.host, container: p.container, bind_scope: p.bind_scope })),
  env_vars: parsedEnvVars.value ?? {},
  volumes: parsedVolumes.value ?? [],
  healthcheck_url: form.healthcheck_url,
  domain: form.domain,
  proxy_mode: form.proxy_mode,
  gateway_host_id: form.gateway_host_id || '',
}))

// AI 助手填充：把后端消毒过的草稿合并进表单。只覆盖草稿里出现的字段，
// 绝不触发提交——最终仍由用户检查后点「创建应用」。
function applyDraft(draft: AppFormDraft) {
  const modeMap: Record<string, SourceMode> = {
    template: 'template', image: 'image', raw_compose: 'compose', git: 'git',
  }
  if (draft.source_type && modeMap[draft.source_type]) {
    sourceMode.value = modeMap[draft.source_type]
    if (draft.source_type === 'git') gitDeliveryMode.value = 'local'
  }
  if (sourceMode.value === 'template' && draft.template_id) {
    if (templates.value.some((t) => t.id === draft.template_id)) {
      // 先走选模板的常规预填（端口/卷/参数基线），再叠加草稿覆盖值。
      selectTemplate(draft.template_id)
    } else {
      form.template_id = draft.template_id
    }
  }
  if (draft.host_id && hosts.value.some((h) => h.id === draft.host_id)) {
    form.host_id = draft.host_id
  }
  if (draft.name !== undefined) form.name = draft.name
  if (draft.container_name !== undefined) form.container_name = draft.container_name
  if (draft.template_params && sourceMode.value === 'template') {
    form.template_params = { ...form.template_params, ...draft.template_params }
  }
  if (draft.image !== undefined) form.image = draft.image
  if (draft.compose_content !== undefined) form.compose_content = draft.compose_content
  if (draft.mesh_forward_enabled !== undefined) form.mesh_forward_enabled = draft.mesh_forward_enabled
  if (draft.mesh_forward_host_id && hosts.value.some((h) => h.id === draft.mesh_forward_host_id)) {
    form.mesh_forward_host_id = draft.mesh_forward_host_id
  }
  if (draft.mesh_forward_entry_port !== undefined) form.mesh_forward_entry_port = draft.mesh_forward_entry_port
  if (draft.mesh_forward_target_port !== undefined) form.mesh_forward_target_port = draft.mesh_forward_target_port
  if (draft.repo_url !== undefined) {
    form.repo_url = draft.repo_url
    const slug = extractGitHubFullName(draft.repo_url)
    const matched = slug ? appInstalledRepos.value.find((r) => r.full_name.toLowerCase() === slug.toLowerCase()) : undefined
    if (matched) {
      gitInputMode.value = 'app'
      selectedRepoFullName.value = matched.full_name
    } else if (draft.repo_url) {
      gitInputMode.value = 'manual'
    }
  }
  if (draft.branch !== undefined) form.branch = draft.branch
  if (draft.auto_deploy !== undefined) form.auto_deploy = draft.auto_deploy
  if (draft.build_type !== undefined) form.build_type = draft.build_type
  if (draft.dockerfile !== undefined) form.dockerfile = draft.dockerfile
  if (draft.build_context !== undefined) form.build_context = draft.build_context
  if (draft.build_timeout_sec !== undefined) form.build_timeout_sec = draft.build_timeout_sec
  if (draft.ports && draft.ports.length > 0) {
    form.ports = draft.ports.map((p) => ({
      host: p.host,
      container: p.container,
      bind_scope: p.bind_scope === 'mesh' ? 'mesh' as const : 'public' as const,
    }))
  }
  if (draft.env_vars && sourceMode.value !== 'template') {
    form.env_vars_text = Object.entries(draft.env_vars)
      .map(([k, v]) => `${k}=${v}`)
      .join('\n')
  }
  if (draft.volumes && draft.volumes.length > 0) {
    form.volumes_text = draft.volumes.join('\n')
  }
  if (draft.healthcheck_url !== undefined) form.healthcheck_url = draft.healthcheck_url
  if (draft.domain !== undefined) form.domain = draft.domain
  if (draft.proxy_mode !== undefined) form.proxy_mode = draft.proxy_mode
  if (draft.gateway_host_id !== undefined) form.gateway_host_id = draft.gateway_host_id
}

async function loadData() {
  try {
    const res = await listHosts()
    hosts.value = ((res as { data: HostOption[] }).data ?? res) as HostOption[]
  } catch {
    hosts.value = []
  }
  try {
    vaults.value = (await listCredentials()) as VaultOption[]
  } catch {
    vaults.value = []
  }
  try {
    templates.value = (await listAppCatalog()) ?? []
  } catch {
    templates.value = []
  }
  try {
    meshNodes.value = (await listNetworkNodes()) ?? []
  } catch {
    meshNodes.value = []
  }
  try {
    networkConfig.value = await getNetworkConfig()
  } catch {
    networkConfig.value = null
  } finally {
    networkConfigLoaded.value = true
  }
  // 证书支撑数据（账户/dns-mng 就绪/可选证书）独立加载，失败不影响主流程
  void loadCertSupport()
  // Docker 面板「部署新应用」跳转时带 host_id，直接预选目标主机
  const presetHost = typeof route.query.host_id === 'string' ? route.query.host_id : ''
  if (presetHost && hosts.value.some((h) => h.id === presetHost && h.status === 'online')) {
    form.host_id = presetHost
  }
  // 无预选且在线主机只剩一台时直接选中：唯一选项不需要用户再点一次，
  // 多台时留空让用户自己选，不猜。
  if (!form.host_id) {
    const online = hosts.value.filter((h) => h.status === 'online')
    if (online.length === 1) form.host_id = online[0].id
  }
  await syncAdoptFromRoute()
  await checkGitHubStatus()
}

// ---- 接管既有 Docker 容器 / 外部 Compose 栈 ----
const adoptPlan = ref<ContainerAdoptPlan | null>(null)
const adoptLoading = ref(false)
const adoptError = ref('')
const adoptLastQueryKey = ref('')
let adoptSeq = 0

function applyAdoptPlan(plan: ContainerAdoptPlan) {
  if (hosts.value.some((h) => h.id === plan.host_id && h.status === 'online')) {
    form.host_id = plan.host_id
  }
  form.name = plan.name || ''
  form.image = plan.image || ''
  form.ports = plan.ports && plan.ports.length > 0
    ? plan.ports.map((p) => ({
        host: p.host,
        container: p.container,
        bind_scope: p.bind_scope === 'mesh' ? 'mesh' : 'public',
      }))
    : [{ host: 0, container: 0, bind_scope: 'public' }]
  form.env_vars_text = plan.env_vars && Object.keys(plan.env_vars).length > 0
    ? Object.entries(plan.env_vars).map(([k, v]) => `${k}=${v}`).join('\n')
    : ''
  form.volumes_text = plan.volumes && plan.volumes.length > 0
    ? plan.volumes.join('\n')
    : ''
  if (plan.recommended_source_type === 'raw_compose' && plan.compose_content) {
    sourceMode.value = 'compose'
    form.compose_content = plan.compose_content
    // Multi-container Compose stacks generate service container names; single-container
    // promoted stacks preserve the original container name for status & purge parity.
    form.container_name = plan.adopt_compose_project ? '' : (plan.container_name || '')
  } else {
    sourceMode.value = 'image'
    form.container_name = plan.container_name || ''
  }
}

async function runAdoptInspect(hostId: string, container: string) {
  const seq = ++adoptSeq
  adoptLoading.value = true
  adoptError.value = ''
  adoptPlan.value = null
  try {
    const plan = await inspectContainer(hostId, container)
    if (seq !== adoptSeq) return
    adoptPlan.value = plan
    if (!plan.already_managed_app_id) {
      applyAdoptPlan(plan)
    }
  } catch (e: any) {
    if (seq !== adoptSeq) return
    adoptError.value = e?.message || '读取主机容器配置失败'
  } finally {
    if (seq === adoptSeq) adoptLoading.value = false
  }
}

async function syncAdoptFromRoute() {
  if (route.name !== 'app-create') return
  const qHost = typeof route.query.host_id === 'string' ? route.query.host_id.trim() : ''
  const qAdopt = typeof route.query.adopt_container === 'string' ? route.query.adopt_container.trim() : ''
  if (!qHost || !qAdopt) return
  const key = `${qHost}::${qAdopt}`
  if (key === adoptLastQueryKey.value) return
  adoptLastQueryKey.value = key
  await runAdoptInspect(qHost, qAdopt)
}

function exitAdoptMode() {
  adoptSeq++
  adoptPlan.value = null
  adoptError.value = ''
  adoptLoading.value = false
  adoptLastQueryKey.value = ''
  if (route.query.adopt_container) {
    const nextQuery = { ...route.query }
    delete nextQuery.adopt_container
    router.replace({ name: 'app-create', query: nextQuery })
  }
}

function openExistingManagedApp(appID: string, appName?: string) {
  workspace.openTab({
    key: `/apps/${appID}`,
    title: `应用 ${appName || appID}`,
    path: `/apps/${appID}`,
    closable: true,
    viewName: 'AppDetail',
  })
  router.push(`/apps/${appID}`)
}

watch(
  () => [route.name, route.query.host_id, route.query.adopt_container],
  () => {
    if (route.name !== 'app-create') return
    const qHost = typeof route.query.host_id === 'string' ? route.query.host_id.trim() : ''
    if (qHost && hosts.value.some((h) => h.id === qHost && h.status === 'online') && !adoptPlan.value) {
      form.host_id = qHost
    }
    void syncAdoptFromRoute()
  },
)

async function checkGitHubStatus() {
  await fetchAppInstalledRepos()
}

// 当用户在 GitHub App 下拉框选中某个仓库时：自动填充真实 default_branch、克隆地址与建议镜像地址，并实时探测与拉取分支。
let repoPickSeq = 0
watch(selectedRepoFullName, async (fullName) => {
  if (!fullName) return
  const seq = ++repoPickSeq
  const repoMeta = appInstalledRepos.value.find((r) => r.full_name === fullName)
  const [owner, name] = fullName.split('/')
  if (!owner || !name) return

  form.repo_url = `https://github.com/${fullName}.git`
  if (!form.ci_repo.trim() || form.ci_repo === lastAutoCIRepo) {
    lastAutoCIRepo = fullName
    form.ci_repo = fullName
  }
  if (!form.name.trim()) form.name = name
  if (!form.image.trim() || form.image === lastAutoCIImage) {
    lastAutoCIImage = `ghcr.io/${fullName.toLowerCase()}:latest`
    form.image = lastAutoCIImage
  }
  // 立即用安装元数据里的真实 default_branch，避免盲猜 main。
  const preferredBranch = repoMeta?.default_branch || ''
  form.branch = preferredBranch
  appBranches.value = preferredBranch ? [preferredBranch] : []

  void probeRepo(form.repo_url)
  loadingBranches.value = true
  try {
    const names = await listGitHubAppBranches(owner, name)
    if (seq !== repoPickSeq) return
    appBranches.value = names
    if (preferredBranch && names.includes(preferredBranch)) {
      form.branch = preferredBranch
    } else if (names.includes('main')) {
      form.branch = 'main'
    } else if (names.length > 0) {
      form.branch = names[0]
    } else if (!form.branch) {
      form.branch = 'main'
    }
  } catch (e: any) {
    if (seq === repoPickSeq) {
      if (!form.branch) form.branch = 'main'
      message.error(e.message || '获取仓库分支失败')
    }
  } finally {
    if (seq === repoPickSeq) loadingBranches.value = false
  }
})

function openGitHubSettings() {
  router.push('/settings?s=git')
}

function openGitHubAppInstallPage() {
  if (appStatus.value?.slug) {
    window.open(`https://github.com/apps/${appStatus.value.slug}/installations/new`, '_blank')
  } else {
    openGitHubSettings()
  }
}

// 从系统设置连好/断开 GitHub App 后切回本页时刷新仓库列表；同时同步路由携带的接管参数。
let githubActivatedOnce = false
onActivated(() => {
  if (!githubActivatedOnce) {
    githubActivatedOnce = true
    return
  }
  void syncAdoptFromRoute()
  void checkGitHubStatus()
})

onDeactivated(() => {
  // Leaving the cached create view resets query dedup so clicking "纳管" again
  // on the same container from Docker view always re-inspects live container state.
  adoptLastQueryKey.value = ''
})

function validate(): string | null {
  if (!form.name.trim()) return '请填写应用名称'
  if (!form.host_id) return '请选择目标主机'
  // 下拉已把离线主机置灰，但主机可能在选定后才离线：提交前再拦一次。
  const targetHost = hosts.value.find((h) => h.id === form.host_id)
  if (targetHost && targetHost.status !== 'online') return '所选目标主机已离线，请选择在线主机'
  switch (sourceMode.value) {
    case 'template':
      if (!form.template_id) return '请选择应用模板'
      for (const f of templateParamFields.value) {
        const v = (form.template_params[f.key] ?? '').trim()
        if (f.required && !v) return `模板参数「${f.label}」为必填项`
      }
      break
    case 'image':
      if (!form.image.trim()) return '请填写镜像地址'
      break
    case 'compose':
      if (!form.compose_content.trim()) return '请填写 Docker Compose 内容'
      break
    case 'git':
      if (gitDeliveryMode.value === 'ci') {
        if (!form.image.trim()) return '请填写目标镜像地址（如 ghcr.io/owner/repo:latest）'
        break
      }
      if (gitInputMode.value === 'app' && !selectedRepoFullName.value) return '请选择 GitHub 仓库或切换到「手动仓库 URL」'
      if (!form.repo_url.trim()) return '请选择或填写 Git 仓库地址'
      if (!/^https?:\/\//.test(form.repo_url.trim())) return '仓库地址必须是 http(s):// 开头的 URL'
      break
  }
  // Compose 模式下端口在 YAML 中声明，表单端口不参与部署也不校验
  //（隐藏的输入框里可能还留着切模式前的旧值）。
  for (const p of isComposeMode.value ? [] : form.ports) {
    // 双 0 空行是初始占位，未填即忽略，不当非法端口报错
    if (isEmptyPortRow(p)) continue
    if (p.host <= 0 || p.host > 65535 || p.container <= 0 || p.container > 65535) {
      return `端口映射非法: ${p.host}:${p.container}`
    }
    if (p.bind_scope === 'mesh' && !selectedHostMeshIP.value) {
      return '所选主机未加入异地组网，无法使用「仅异地组网」端口范围（可在主机详情-异地组网中加入）'
    }
  }
  if (form.mesh_forward_enabled) {
    if (!form.mesh_forward_host_id) return '开启组网端口转发时必须选择入口主机'
    if (form.mesh_forward_host_id === form.host_id) return '组网转发入口主机不能与应用部署主机相同'
    if (!form.mesh_forward_entry_port || form.mesh_forward_entry_port < 1 || form.mesh_forward_entry_port > 65535) {
      return '请填写合法的组网转发入口端口（1-65535）'
    }
    if (!form.mesh_forward_target_port || form.mesh_forward_target_port < 1 || form.mesh_forward_target_port > 65535) {
      return '请填写合法的组网转发目标端口（1-65535）'
    }
  }
  if (activeDomains.value.length > 0) {
    const domainSet = new Set<string>()
    for (const r of activeDomains.value) {
      const d = r.domain.trim()
      if (!/^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$/i.test(d)) {
        return `域名格式不正确: ${d}`
      }
      if (domainSet.has(d.toLowerCase())) {
        return `域名重复: ${d}`
      }
      domainSet.add(d.toLowerCase())
    }
    if (form.proxy_mode === 'gateway') {
      if (!form.gateway_host_id) return '网关模式需选择网关主机'
      if (form.gateway_host_id === form.host_id) return '网关主机不能与应用主机相同（相同场景请改用 local 模式）'
    }
  }
  return null
}

// 创建后的域名绑定：一次请求完成，绝不在前端等待证书签发。
// 服务端对无证书的域名直接按 HTTP 绑定，并把缺失证书列入 proxy_pending，
// 由后端后台签发；成功后自动把该域名升级到 443。HTTPS 关闭的域名不参与匹配
// 与签发。绑定失败不回滚应用创建，也不阻断跳转。
async function bindDomainsWithCert(appId: string) {
  const rows = activeDomains.value
  if (rows.length === 0) return
  const domains = rows.map((r) => ({
    domain: r.domain.trim().toLowerCase(),
    cert_id: r.https ? (r.cert_id || undefined) : undefined,
    https: r.https,
    force_https: r.https ? (r.force_https || undefined) : undefined,
  }))
  creatingLabel.value = '绑定反代中…'
  try {
    const res = await bindProxy(appId, {
      domains,
      mode: form.proxy_mode,
      gateway_host_id: form.proxy_mode === 'gateway' ? form.gateway_host_id || undefined : undefined,
      // 管理员可让后端直接后台签发缺失的证书；非管理员则先以 HTTP 生效。
      auto_issue: canIssue.value ? true : undefined,
      account_id: canIssue.value ? (issueAccountId.value || undefined) : undefined,
      challenge: canIssue.value ? (issueChallenge.value || undefined) : undefined,
      merge_cert_id: canIssue.value && hasUncoveredDomains.value && issueMode.value === 'merge' ? (mergeCertId.value ?? undefined) : undefined,
      separate_certs: canIssue.value && autoIssueDomains.value.length > 1 && issueMode.value === 'separate' ? true : undefined,
    })
    if (res?.warnings?.length) message.warning(res.warnings.join('；'))
    if (res?.pending) {
      message.info(res.message || '域名已绑定（HTTP），证书正在后台签发，成功后自动启用 HTTPS')
    } else {
      message.success(`已绑定 ${domains.length} 个域名并下发反代`)
    }
  } catch (e: any) {
    message.warning(`应用已创建，但域名反代绑定失败：${e?.message || e}；可稍后在应用详情-域名与反代中重试`)
  } finally {
    creatingLabel.value = ''
  }
}

async function submit() {
  const err = validate()
  if (err) {
    message.warning(err)
    return
  }
  creating.value = true
  try {
    const mode = sourceMode.value
    const isCompose = mode === 'compose'
    const isImagePayload = effectiveIsImage.value
    const isGit = isGitLocal.value
    const resolvedCIRepo = isImagePayload
      ? (form.ci_repo.trim() || extractGitHubFullName(form.repo_url) || undefined)
      : undefined
    const app = (await createApp({
      name: form.name.trim(),
      host_id: form.host_id as string, // validate() 已拦截空值
      source_type: mode === 'template' ? 'template' : isCompose ? 'raw_compose' : isGit ? 'git' : 'image',
      template_id: mode === 'template' ? form.template_id : undefined,
      template_params: mode === 'template' && Object.keys(form.template_params).length > 0
        ? form.template_params
        : undefined,
      repo_url: isGit ? form.repo_url.trim() : isCompose ? 'compose://local' : undefined,
      branch: isGit ? form.branch.trim() || 'main' : undefined,
      auth_vault_id: isGit ? form.auth_vault_id || undefined : undefined,
      registry_vault_id: isImagePayload ? form.registry_vault_id || undefined : undefined,
      ci_repo: resolvedCIRepo,
      auto_deploy: isGit ? form.auto_deploy : isImagePayload ? form.image_auto_deploy : false,
      watch_paths: isGit ? form.watch_paths : undefined,
      build_type: isCompose ? 'compose' : isGit ? form.build_type : undefined,
      compose_content: isCompose ? form.compose_content : undefined,
      dockerfile: isGit ? form.dockerfile.trim() || (form.build_type === 'compose' ? 'compose.yaml' : 'Dockerfile') : undefined,
      build_context: isGit ? form.build_context.trim() || '.' : undefined,
      build_timeout_sec: isGit ? Number(form.build_timeout_sec) || 900 : undefined,
      image: isImagePayload ? form.image.trim() : undefined,
      mesh_forward_enabled: form.mesh_forward_enabled,
      mesh_forward_host_id: form.mesh_forward_enabled ? form.mesh_forward_host_id || undefined : undefined,
      mesh_forward_entry_port: form.mesh_forward_enabled ? form.mesh_forward_entry_port ?? undefined : undefined,
      mesh_forward_target_port: form.mesh_forward_enabled ? form.mesh_forward_target_port ?? undefined : undefined,
      // Compose 模式下表单端口/env/卷/健康检查不参与部署（编排文件本身就是权威），提交时清空。
      env_vars: isComposeMode.value ? {} : parsedEnvVars.value,
      ports: isComposeMode.value ? [] : form.ports.filter((p) => p.host > 0 && p.container > 0),
      volumes: isComposeMode.value ? [] : parsedVolumes.value,
      healthcheck_url: isComposeMode.value ? '' : form.healthcheck_url.trim(),
      container_name: form.container_name.trim() || undefined,
      adopt_container:
        adoptPlan.value && !adoptPlan.value.already_managed_app_id && (mode === 'image' || mode === 'compose')
          ? adoptPlan.value.adopt_container || undefined
          : undefined,
      adopt_compose_project:
        adoptPlan.value && !adoptPlan.value.already_managed_app_id && mode === 'compose'
          ? adoptPlan.value.adopt_compose_project || undefined
          : undefined,
    })) as AppEntity

    // 可选的创建时域名绑定：多域名显式证书编排见 bindDomainsWithCert
    if (activeDomains.value.length > 0) {
      await bindDomainsWithCert(app.id)
    }

    message.success(`应用「${app.name}」已创建，正在部署…`)
    workspace.openTab({
      key: `/apps/${app.id}`,
      title: `应用 ${app.name}`,
      path: `/apps/${app.id}`,
      viewName: 'AppDetail',
    })
    router.replace(`/apps/${app.id}`)
  } catch (e: any) {
    message.error(e.message || '创建失败')
  } finally {
    creating.value = false
  }
}

function addPort() {
  form.ports.push({ host: 0, container: 0, bind_scope: 'public' })
}

function removePort(idx: number) {
  form.ports.splice(idx, 1)
}

onMounted(loadData)
</script>

<template>
  <div class="app-create-view">
    <div class="page-header create-header">
      <NButton quaternary @click="router.push('/apps')">
        <template #icon>
          <NIcon><ArrowBackOutline /></NIcon>
        </template>
        返回应用列表
      </NButton>
      <h2 class="page-title">创建应用</h2>
    </div>

    <div class="create-layout">
    <NCard :bordered="false" class="create-card">
      <NAlert
        v-if="networkConfigLoaded && !meshConfigured && !meshConfigDismissed"
        type="warning"
        :show-icon="true"
        closable
        style="margin-bottom: 12px"
        @close="meshConfigDismissed = true"
      >
        <template #header>异地组网尚未配置</template>
        尚未配置组网控制面与 Auth Key，主机无法加入组网，「仅异地组网」端口与网关反代暂不可用。
        <NButton
          size="tiny"
          secondary
          type="primary"
          style="margin-left: 8px"
          @click="router.push('/network')"
        >
          前往配置
        </NButton>
      </NAlert>
      <NAlert
        v-if="adoptLoading"
        type="info"
        :show-icon="true"
        style="margin-bottom: 12px"
      >
        <template #header>正在读取主机既有容器配置…</template>
        正在从目标主机解析容器镜像、端口映射、挂载卷、环境变量与 Compose 编排信息，请稍候。
      </NAlert>
      <NAlert
        v-else-if="adoptError"
        type="error"
        :show-icon="true"
        closable
        style="margin-bottom: 12px"
        @close="exitAdoptMode"
      >
        <template #header>读取既有容器配置失败</template>
        <div>{{ adoptError }}</div>
        <NSpace style="margin-top: 8px">
          <NButton
            size="tiny"
            secondary
            type="error"
            @click="() => runAdoptInspect(String(route.query.host_id || ''), String(route.query.adopt_container || ''))"
          >
            重试读取
          </NButton>
          <NButton size="tiny" quaternary @click="exitAdoptMode">退出接管，改用常规创建</NButton>
        </NSpace>
      </NAlert>
      <NAlert
        v-else-if="adoptPlan?.already_managed_app_id"
        type="warning"
        :show-icon="true"
        style="margin-bottom: 12px"
      >
        <template #header>该容器已在应用中心纳管</template>
        <div>
          容器「{{ adoptPlan.container_name }}」当前已归属应用「{{ adoptPlan.already_managed_app_name || adoptPlan.already_managed_app_id }}」，无需重复接管。
        </div>
        <NSpace style="margin-top: 8px">
          <NButton
            size="tiny"
            type="primary"
            secondary
            @click="openExistingManagedApp(adoptPlan.already_managed_app_id!, adoptPlan.already_managed_app_name)"
          >
            前往应用详情
          </NButton>
          <NButton size="tiny" quaternary @click="exitAdoptMode">改为创建新应用</NButton>
        </NSpace>
      </NAlert>
      <NAlert
        v-else-if="adoptPlan"
        type="info"
        :show-icon="true"
        closable
        style="margin-bottom: 12px"
        @close="exitAdoptMode"
      >
        <template #header>
          容器接管模式：{{ adoptPlan.container_name }}
          （{{ adoptPlan.recommended_source_type === 'raw_compose' ? '已自动切换 Compose 编排' : '容器镜像模式' }}）
        </template>
        <div class="adopt-summary">
          <div>
            原容器状态：<strong>{{ adoptPlan.container_state }}</strong>
            <span v-if="adoptPlan.adopt_compose_project"> · Compose 项目 <strong>{{ adoptPlan.adopt_compose_project }}</strong>（共 {{ adoptPlan.compose_services_count || 1 }} 个容器）</span>
            <span v-else> · 镜像 <strong>{{ adoptPlan.image }}</strong></span>
          </div>
          <ul v-if="adoptPlan.promotion_reasons?.length" class="adopt-list">
            <li v-for="(r, idx) in adoptPlan.promotion_reasons" :key="`pr-${idx}`">{{ r }}</li>
          </ul>
          <ul v-if="adoptPlan.warnings?.length" class="adopt-list adopt-warns">
            <li v-for="(w, idx) in adoptPlan.warnings" :key="`w-${idx}`">{{ w }}</li>
          </ul>
          <div class="adopt-tip">
            提交后将在首轮部署时短暂停机停止原容器、拉起纳管实例并保留原容器为 -prev 冷备快照；若拉起或探活失败将自动恢复原容器。
          </div>
        </div>
      </NAlert>

      <NSpace vertical size="large">
        <!-- 部署来源 -->
        <NFormItem label="部署来源" required>
          <NRadioGroup v-model:value="sourceMode">
            <NSpace>
              <NRadio value="template">应用模板</NRadio>
              <NRadio value="image">容器镜像</NRadio>
              <NRadio value="compose">Compose 编排</NRadio>
              <NRadio value="git">Git 仓库</NRadio>
            </NSpace>
          </NRadioGroup>
        </NFormItem>

        <NForm label-placement="top">
          <!-- 模板来源 -->
          <template v-if="sourceMode === 'template'">
            <NFormItem label="选择模板" required>
              <div class="template-grid">
                <div
                  v-for="tpl in templates"
                  :key="tpl.id"
                  class="template-card"
                  :class="{ active: form.template_id === tpl.id }"
                  @click="selectTemplate(tpl.id)"
                >
                  <div class="tpl-head">
                    <span class="tpl-name" :title="tpl.name">{{ tpl.name }}</span>
                    <NTag size="tiny" :bordered="false">{{ tpl.category }}</NTag>
                  </div>
                  <div class="tpl-desc">{{ tpl.description }}</div>
                  <div class="tpl-meta">镜像 {{ tpl.image }} · 端口 {{ tpl.default_port }}</div>
                </div>
              </div>
            </NFormItem>

            <NFormItem v-if="selectedTemplate" :label="`模板参数（${selectedTemplate.name}）`">
              <div class="param-list">
                <div v-for="f in templateParamFields" :key="f.key" class="param-row">
                  <div class="param-label">
                    {{ f.label }}
                    <NTag v-if="f.required" size="tiny" type="error" :bordered="false">必填</NTag>
                  </div>
                  <NInput
                    v-model:value="form.template_params[f.key]"
                    :type="f.is_secret ? 'password' : 'text'"
                    :show-password-on="f.is_secret ? 'click' : undefined"
                    :placeholder="f.default ? `默认: ${f.default}` : ''"
                  />
                  <div v-if="f.description" class="field-hint tip-hint">{{ f.description }}</div>
                </div>
                <NAlert v-if="!templateParamFields.length" type="default" :show-icon="false">
                  该模板无必填参数，直接部署即可
                </NAlert>
              </div>
            </NFormItem>

            <NSpace>
              <NFormItem label="应用名称" required style="flex: 1">
                <NInput v-model:value="form.name" placeholder="如 my-app" />
                <template #feedback>
                  <span class="field-hint tip-hint">留空默认使用模板名</span>
                </template>
              </NFormItem>
              <NFormItem label="容器名" style="flex: 1">
                <NInput v-model:value="form.container_name" />
                <template #feedback>
                  <span class="field-hint tip-hint">可选，留空自动生成</span>
                </template>
              </NFormItem>
            </NSpace>
          </template>

          <!-- 单镜像来源 -->
          <template v-else-if="sourceMode === 'image'">
            <NSpace>
              <NFormItem label="应用名称" required style="flex: 1">
                <NInput v-model:value="form.name" placeholder="如 my-nginx" />
              </NFormItem>
              <NFormItem label="容器名" style="flex: 1">
                <NInput v-model:value="form.container_name" />
                <template #feedback>
                  <span class="field-hint tip-hint">可选，留空自动生成</span>
                </template>
              </NFormItem>
            </NSpace>

            <NFormItem label="镜像地址" required>
              <NSpace vertical style="width: 100%" :size="6">
                <NInput
                  v-model:value="form.image"
                  placeholder="nginx:alpine / ghcr.io/owner/app:latest / registry.example.com/app:1.0"
                  @blur="probeImage"
                  @keyup.enter="probeImage"
                />
                <div v-if="imageProbe.loading" class="probe-bar loading">正在读取镜像仓库的真实配置…</div>
                <div v-else-if="imageProbe.data" class="probe-bar ok">
                  <span class="probe-text">已客观读取：{{ imageProbeSummary }}</span>
                  <NButton size="tiny" secondary type="primary" @click="applyImageProbe">按真实配置填入</NButton>
                </div>
                <div v-else-if="imageProbe.error" class="probe-bar warn">
                  {{ imageProbe.error }}（不影响手动填写）
                </div>
              </NSpace>
            </NFormItem>

            <NFormItem label="镜像仓库凭据">
              <NSelect
                v-model:value="form.registry_vault_id"
                :options="registryVaultOptions"
                clearable
                filterable
                placeholder="不使用凭据（公开镜像）；私有 GHCR/ACR 请在凭据保险库添加「镜像仓库凭据」"
              />
              <template #feedback>
                <span class="field-hint tip-hint">仅在拉取镜像时通过临时隔离 DOCKER_CONFIG 登录目标仓库，不在宿主机落盘保留凭据</span>
              </template>
            </NFormItem>

            <div class="auto-deploy-box">
              <div class="auto-deploy-head">
                <div class="auto-deploy-title">GitHub Actions / CI 推镜像自动部署</div>
                <NSwitch v-model:value="form.image_auto_deploy" size="small" />
              </div>
              <div class="hint">
                开启后自动生成 CI Webhook（支持 Bearer Token 与镜像 Tag 更新）。适合由 GitHub Actions 在云端构建镜像推送到 GHCR 后通知低配置主机零编译更新；创建后可在应用详情直接复制工作流 YAML。
              </div>
              <NFormItem v-if="form.image_auto_deploy" label="关联源代码仓库 (可选)" style="margin-top: 10px; margin-bottom: 0">
                <NInput v-model:value="form.ci_repo" placeholder="例如 owner/repo（仅用于回溯与生成工作流模板）" />
              </NFormItem>
            </div>
          </template>

          <!-- Compose 来源 -->
          <template v-else-if="sourceMode === 'compose'">
            <NFormItem label="应用/微服务栈名称" required>
              <NInput v-model:value="form.name" placeholder="如 my-compose-stack" />
            </NFormItem>

            <NFormItem label="Docker Compose YAML 编排内容" required>
              <NSpace vertical style="width: 100%">
                <NSpace align="center" :size="8">
                  <span style="font-size: 12px; color: #999">快速载入模板：</span>
                  <NButton size="tiny" secondary @click="form.compose_content = defaultComposeTemplate">Web + Redis</NButton>
                  <NButton size="tiny" secondary @click="form.compose_content = wordpressTemplate">WordPress + MySQL</NButton>
                </NSpace>
                <NInput
                  v-model:value="form.compose_content"
                  type="textarea"
                  :rows="12"
                  placeholder="services:&#10;  app:&#10;    image: ...&#10;    ports:&#10;      - '8080:80'"
                  style="font-family: 'JetBrains Mono', Consolas, monospace; font-size: 12px"
                />
              </NSpace>
            </NFormItem>
          </template>

          <!-- Git 仓库（GitHub App 授权选仓 + 手动仓库 URL） -->
          <template v-if="sourceMode === 'git'">
            <div class="git-mode-bar" style="display:flex;align-items:center;justify-content:space-between;flex-wrap:wrap;gap:10px;margin-bottom:14px">
              <NRadioGroup :value="gitInputMode" size="small" @update:value="(v: GitInputMode) => setGitInputMode(v)">
                <NRadioButton value="app">GitHub App 授权仓库</NRadioButton>
                <NRadioButton value="manual">手动仓库 URL</NRadioButton>
              </NRadioGroup>
              <NSpace align="center" :size="6">
                <NButton v-if="appConfigured" size="tiny" secondary :loading="syncingRepos" @click="syncAndRefreshAppRepos">
                  <template #icon><NIcon><RefreshOutline /></NIcon></template>
                  同步安装
                </NButton>
                <NButton v-if="appConfigured" size="tiny" quaternary @click="openGitHubAppInstallPage">
                  管理授权仓库
                </NButton>
                <NButton size="tiny" quaternary @click="openGitHubSettings">代码源设置</NButton>
              </NSpace>
            </div>

            <!-- GitHub App 授权选仓 -->
            <template v-if="gitInputMode === 'app'">
              <div v-if="!appConfigured || (!loadingRepos && appInstalledRepos.length === 0)" class="github-connect-box">
                <NSpace align="center" justify="space-between" style="width: 100%">
                  <NSpace align="center">
                    <NIcon size="28"><LogoGithub /></NIcon>
                    <div>
                      <div style="font-weight: 600">
                        {{ appConfigured ? 'GitHub App 尚未授权任何仓库' : '未配置 GitHub App 接入' }}
                      </div>
                      <div class="hint">
                        {{
                          appConfigured
                            ? '请前往 GitHub 安装页面授权目标仓库，完成后点上方「同步安装」；或切换到「手动仓库 URL」。'
                            : '在「系统设置 → 代码源集成」配置 GitHub App 后，可直接选取私有/公开仓库并启用零配置自动部署；当前也可切换到「手动仓库 URL」。'
                        }}
                      </div>
                    </div>
                  </NSpace>
                  <NSpace>
                    <NButton size="small" secondary @click="setGitInputMode('manual')">改用手动 URL</NButton>
                    <NButton type="primary" size="small" @click="appConfigured ? openGitHubAppInstallPage() : openGitHubSettings()">
                      <template #icon><NIcon><LogoGithub /></NIcon></template>
                      {{ appConfigured ? '前往授权仓库' : '配置 GitHub App' }}
                    </NButton>
                  </NSpace>
                </NSpace>
              </div>

              <template v-else>
                <NFormItem v-if="repoAccountOptions.length > 1" label="筛选账号 / 组织">
                  <NSelect
                    v-model:value="selectedAccountFilter"
                    :options="repoAccountOptions"
                    clearable
                    placeholder="全部账号与组织"
                  />
                </NFormItem>

                <NFormItem label="选择 GitHub 仓库" required>
                  <NSelect
                    v-model:value="selectedRepoFullName"
                    :options="repoOptions"
                    :render-label="renderRepoLabel"
                    :loading="loadingRepos"
                    placeholder="搜索仓库名或简介（私有库与组织仓库均可读取）"
                    filterable
                  />
                  <template #feedback>
                    <span class="field-hint tip-hint">由 GitHub App 短期安装令牌读取目录与分支，自动填入仓库真实默认分支</span>
                  </template>
                </NFormItem>

                <NSpace v-if="selectedRepoFullName">
                  <NFormItem label="应用名称" required style="flex: 1">
                    <NInput v-model:value="form.name" placeholder="如 my-web-api" />
                  </NFormItem>
                  <NFormItem label="部署分支" required style="flex: 1">
                    <NSelect
                      v-model:value="form.branch"
                      :options="branchOptions"
                      :loading="loadingBranches"
                      placeholder="选择或输入分支名"
                      filterable
                      tag
                      @update:value="() => form.repo_url && probeRepo(form.repo_url)"
                    />
                  </NFormItem>
                </NSpace>
              </template>
            </template>

            <!-- 手动仓库 URL -->
            <template v-else>
              <NFormItem label="应用名称" required>
                <NInput v-model:value="form.name" placeholder="如 my-web-api" />
              </NFormItem>

              <NFormItem label="Git 仓库地址" required>
                <NInput
                  v-model:value="form.repo_url"
                  placeholder="https://github.com/yourname/your-repo.git 或 Gitee / GitLab / Gitea HTTPS URL"
                  @blur="probeRepo(form.repo_url)"
                  @keyup.enter="probeRepo(form.repo_url)"
                />
              </NFormItem>

              <NSpace>
                <NFormItem label="监听分支" required style="flex: 1">
                  <NInput v-model:value="form.branch" placeholder="main" @blur="() => form.repo_url && probeRepo(form.repo_url)" />
                </NFormItem>
                <NFormItem label="Git 访问凭据" style="flex: 1">
                  <NSelect
                    v-model:value="form.auth_vault_id"
                    :options="gitVaultOptions"
                    clearable
                    filterable
                    placeholder="不使用凭据（公开仓库）"
                    @update:value="() => form.repo_url && probeRepo(form.repo_url)"
                  />
                  <template #feedback>
                    <span class="field-hint tip-hint">私有库请从凭据保险库选择「Git 访问令牌」</span>
                  </template>
                </NFormItem>
              </NSpace>
            </template>

            <!-- 构建交付方式：本地构建 vs GitHub Actions 远程推镜像 -->
            <NFormItem label="构建交付方式" style="margin-top: 4px">
              <NRadioGroup v-model:value="gitDeliveryMode">
                <NSpace vertical :size="6">
                  <NRadio value="local">当前主机本地构建（拉取代码后在本机 docker build / compose）</NRadio>
                  <NRadio value="ci">GitHub Actions 远程构建推镜像（推荐小内存主机：云端编译推 GHCR，主机只 pull 运行）</NRadio>
                </NSpace>
              </NRadioGroup>
            </NFormItem>

            <!-- GitHub Actions 远程构建交付字段 -->
            <template v-if="gitDeliveryMode === 'ci'">
              <NFormItem label="产物镜像地址" required>
                <NSpace vertical style="width: 100%" :size="6">
                  <NInput
                    v-model:value="form.image"
                    placeholder="ghcr.io/owner/repo:latest"
                    @blur="probeImage"
                    @keyup.enter="probeImage"
                  />
                  <div v-if="imageProbe.loading" class="probe-bar loading">正在检查目标镜像是否已存在配置…</div>
                  <div v-else-if="imageProbe.data" class="probe-bar ok">
                    <span class="probe-text">已识别镜像配置：{{ imageProbeSummary }}</span>
                    <NButton size="tiny" secondary type="primary" @click="applyImageProbe">按镜像配置填入</NButton>
                  </div>
                  <div v-else-if="imageProbe.error" class="probe-bar warn">
                    {{ imageProbe.error }}（尚未首次推送时属正常，不影响创建与手动填写）
                  </div>
                </NSpace>
                <template #feedback>
                  <span class="field-hint tip-hint">应用将以镜像方式创建；部署与 CI Webhook 只更新同仓库下的 Tag，并在创建完成后提供一键复制的 GitHub Actions 工作流 YAML</span>
                </template>
              </NFormItem>

              <NFormItem label="镜像仓库凭据（私有 GHCR / 私有镜像必填）">
                <NSelect
                  v-model:value="form.registry_vault_id"
                  :options="registryVaultOptions"
                  clearable
                  filterable
                  placeholder="不使用凭据（公开镜像 Package）"
                />
              </NFormItem>

              <div class="auto-deploy-box">
                <div class="auto-deploy-head">
                  <div class="auto-deploy-title">开启 CI Webhook 自动滚更</div>
                  <NSwitch v-model:value="form.image_auto_deploy" size="small" />
                </div>
                <div class="hint">
                  开启后创建时自动生成 CI Webhook Token；Actions 推送完新镜像后调用 Webhook 即可零编译完成滚动替换。
                </div>
              </div>
            </template>

            <!-- 本地构建：仓库客观探测结果 + 自动部署 -->
            <template v-else>
              <div v-if="repoProbe.loading" class="probe-bar loading" style="margin-bottom: 14px">正在读取仓库的部署配置（Dockerfile / Compose / .env）…</div>
              <div v-else-if="repoProbe.data" class="probe-bar ok" style="margin-bottom: 14px">
                <NTag size="tiny" type="success" :bordered="false">已客观读取</NTag>
                <span class="probe-text">分支 {{ repoProbe.data.branch }}</span>
                <template v-for="t in repoProbeTags" :key="t.label">
                  <NTag size="tiny" type="info" :bordered="false">{{ t.label }}</NTag>
                  <span v-if="t.text" class="probe-text">{{ t.text }}</span>
                </template>
                <span v-if="!buildTypeTouched && (repoProbe.data.has_compose !== repoProbe.data.has_dockerfile)" class="probe-text">
                  构建方式已按仓库事实自动对齐
                </span>
                <NButton size="tiny" secondary @click="form.repo_url && probeRepo(form.repo_url)">重新探测</NButton>
              </div>
              <div v-else-if="repoProbe.error" class="probe-bar warn" style="margin-bottom: 14px">
                <span>{{ repoProbe.error }}（不影响手动填写）</span>
                <NButton size="tiny" secondary @click="form.repo_url && probeRepo(form.repo_url)">重试</NButton>
              </div>

              <div class="auto-deploy-box">
                <div class="auto-deploy-head">
                  <div class="auto-deploy-title">代码推送自动部署</div>
                  <NSpace align="center" :size="8">
                    <NTag v-if="form.auto_deploy && autoDeployRepoReady" size="tiny" type="info" :bordered="false">
                      {{ autoDeployMechanismLabel }}
                    </NTag>
                    <NSwitch v-model:value="form.auto_deploy" size="small" />
                  </NSpace>
                </div>
                <div class="hint">{{ autoDeployHint }}</div>
                <div v-if="form.auto_deploy" class="watch-paths">
                  <div class="watch-paths-label">监听目录</div>
                  <NDynamicInput v-model:value="form.watch_paths" placeholder="仓库相对目录或文件，如 apps/web" :min="0" />
                  <div class="hint">只监听所填目录或文件下的变更；留空时任意推送都触发部署。</div>
                </div>
              </div>
            </template>
          </template>

          <NFormItem label="目标主机" required>
            <NSelect
              v-model:value="form.host_id"
              :options="hostOptions"
              placeholder="选择部署到的受管主机"
              filterable
            />
            <template #feedback>
              <span class="field-hint tip-hint">仅在线主机可选；离线主机在下拉中置灰并注明“离线”，上线后即可选择</span>
            </template>
          </NFormItem>

          <!-- Git 本地构建配置 -->
          <template v-if="isGitLocal">
            <NFormItem label="构建部署模式">
              <NRadioGroup v-model:value="form.build_type" @update:value="markBuildTypeTouched">
                <NSpace>
                  <NRadio value="dockerfile">Dockerfile 单容器镜像构建</NRadio>
                  <NRadio value="compose">Docker Compose 复合微服务栈</NRadio>
                </NSpace>
              </NRadioGroup>
            </NFormItem>

            <NFormItem label="项目根目录 (Build Context)">
              <NInput
                v-model:value="form.build_context"
                placeholder=". 或 Monorepo 子目录（如 apps/web）"
                @blur="() => form.repo_url && probeRepo(form.repo_url)"
              />
              <template #feedback>
                <span class="field-hint tip-hint">
                  {{
                    form.build_type === 'compose'
                      ? 'Monorepo 子目录（如 apps/web）；Compose 命令会在该目录内执行，路径可填相对该目录的 compose.yaml'
                      : 'docker build 的构建上下文目录；填 . 表示仓库根目录，填写子目录会自动重新探测该目录的 Dockerfile'
                  }}
                </span>
              </template>
            </NFormItem>

            <NSpace>
              <NFormItem :label="form.build_type === 'compose' ? 'Compose 文件路径' : 'Dockerfile 路径'" style="flex: 1">
                <NInput
                  v-model:value="form.dockerfile"
                  :placeholder="form.build_type === 'compose' ? 'compose.yaml' : 'Dockerfile'"
                  @update:value="markDockerfilePathTouched"
                />
              </NFormItem>
              <NFormItem label="构建超时" style="flex: 1">
                <NInputNumber v-model:value="form.build_timeout_sec" :min="60" style="width: 100%" />
                <template #feedback>
                  <span class="field-hint tip-hint">单位：秒，最少 60 秒</span>
                </template>
              </NFormItem>
            </NSpace>
          </template>

          <!-- 端口与网络（Compose 在 YAML 中声明） -->
          <template v-if="!isComposeMode">
            <NFormItem label="端口映射与网络范围">
              <NSpace vertical style="width: 100%">
                <NSpace v-for="(p, idx) in form.ports" :key="idx" align="center">
                  <NInputNumber v-model:value="p.host" placeholder="宿主端口" style="width: 120px" />
                  <span>-&gt;</span>
                  <NInputNumber v-model:value="p.container" placeholder="容器端口" style="width: 120px" />
                  <NSelect
                    v-model:value="p.bind_scope"
                    :options="bindScopeOptions"
                    style="width: 200px"
                  />
                  <NButton quaternary type="error" size="small" @click="removePort(idx)">移除</NButton>
                </NSpace>
                <NButton dashed size="small" @click="addPort">添加端口映射</NButton>
                <NAlert
                  v-if="form.host_id && hasMeshPort && !selectedHostMeshIP"
                  type="warning"
                  size="small"
                  :show-icon="true"
                  style="margin-top: 8px"
                >
                  <template #header>所选主机尚未加入异地组网</template>
                  「仅异地组网」端口需要主机先在组网内取得 100.x 地址。
                  <NButton
                    size="tiny"
                    secondary
                    type="primary"
                    style="margin-left: 8px"
                    @click="router.push(`/hosts/${form.host_id}?tab=network`)"
                  >
                    前往加入组网
                  </NButton>
                </NAlert>
              </NSpace>
              <template #feedback>
                <span class="field-hint tip-hint">每行一条：宿主端口 → 容器端口，再选公网开放或仅异地组网；未填写的空行提交时自动忽略。</span>
                <span v-if="meshProbeLoading" class="field-hint tip-hint">正在探测目标主机的组网 IP…</span>
                <span v-else-if="selectedHostMeshIP" class="field-hint tip-hint">
                  目标主机组网 IP：{{ selectedHostMeshIP }}（{{ selectedHostMeshSource === 'live' ? '实时探测' : '缓存' }}），「仅异地组网」端口将只绑定该 IP，公网无法访问
                </span>
              </template>
            </NFormItem>

            <NFormItem label="健康检查 URL">
              <NInput
                v-model:value="form.healthcheck_url"
                placeholder="http://127.0.0.1:8080/healthz"
              />
              <template #feedback>
                <span class="field-hint tip-hint">可选，推荐填写；探活失败将自动保留旧版本</span>
              </template>
            </NFormItem>
          </template>

          <!-- 组网端口转发 (TCP 流量中继) -->
          <div class="network-forward-box" style="margin-bottom: 16px; padding: 14px; background: rgba(99, 102, 241, 0.04); border: 1px solid rgba(99, 102, 241, 0.15); border-radius: 8px;">
            <div style="display: flex; align-items: center; justify-content: space-between;">
              <div>
                <span style="font-weight: 600; font-size: 14px;">组网端口转发 (TCP 流量中继)</span>
                <span class="hint" style="margin-left: 8px;">由选定的入口主机运行 socat 容器，通过异地组网或直连将 4 层 TCP 端口转发给本应用</span>
              </div>
              <NSwitch v-model:value="form.mesh_forward_enabled" />
            </div>

            <template v-if="form.mesh_forward_enabled">
              <NGrid :cols="24" :x-gap="12" style="margin-top: 12px;">
                <NGi :span="12">
                  <NFormItem label="入口主机" required>
                    <NSelect
                      v-model:value="form.mesh_forward_host_id"
                      :options="forwardHostOptions"
                      placeholder="选择入口主机"
                      filterable
                    />
                    <template #feedback>
                      <span class="field-hint tip-hint">流量进入的主机；优先推荐带公网 IP 的节点</span>
                    </template>
                  </NFormItem>
                </NGi>
                <NGi :span="6">
                  <NFormItem label="入口监听端口" required>
                    <NInputNumber
                      v-model:value="form.mesh_forward_entry_port"
                      placeholder="如 16379"
                      :min="1"
                      :max="65535"
                      style="width: 100%"
                    />
                  </NFormItem>
                </NGi>
                <NGi :span="6">
                  <NFormItem label="应用目标端口" required>
                    <NInputNumber
                      v-model:value="form.mesh_forward_target_port"
                      placeholder="如 6379"
                      :min="1"
                      :max="65535"
                      style="width: 100%"
                    />
                  </NFormItem>
                </NGi>
              </NGrid>

              <div class="hint" style="margin-top: 4px;">
                <template v-if="form.mesh_forward_host_id && selectedForwardHost">
                  <span v-if="forwardMeshLink">
                    链路：外部客户端 → {{ selectedForwardHost.hostname }} (:{{ form.mesh_forward_entry_port || '入口端口' }}) → 异地组网 ({{ selectedHostMeshIP }}:{{ form.mesh_forward_target_port || '目标端口' }}) → 应用容器，应用主机无需公网 IP
                  </span>
                  <span v-else>
                    链路：外部客户端 → {{ selectedForwardHost.hostname }} (:{{ form.mesh_forward_entry_port || '入口端口' }}) → 直连 ({{ selectedHost?.public_ip || '内网 IP' }}:{{ form.mesh_forward_target_port || '目标端口' }}) → 应用容器；请确认入口主机能访问该目标
                  </span>
                </template>
                <template v-else>
                  请选择入口主机并指定入口与目标端口。
                </template>
              </div>
            </template>
          </div>

          <!-- 流量拓扑预览：随表单实时反映主机/端口范围/反代模式/组网转发的最终链路 -->
          <AppTopologyPreview
            v-if="form.host_id"
            :domains="activeDomains.map((r) => r.domain.trim())"
            :proxy-mode="form.proxy_mode"
            :cert-status="overallCertStatus"
            :app-name="form.name.trim()"
            :host-name="selectedHost?.hostname || ''"
            :host-online="selectedHost?.status === 'online'"
            :host-public-ip="selectedHost?.public_ip || ''"
            :host-mesh-ip="selectedHostMeshIP"
            :host-mesh-source="selectedHostMeshSource"
            :gateway-name="selectedGateway?.hostname || ''"
            :gateway-online="selectedGateway?.status === 'online'"
            :gateway-public-ip="selectedGateway?.public_ip || ''"
            :gateway-mesh-ip="meshIPMap.get(selectedGateway?.id || '') || ''"
            :ports="form.ports"
            :compose-mode="isComposeMode"
            :mesh-forward-enabled="form.mesh_forward_enabled"
            :mesh-forward-host-name="selectedForwardHost?.hostname || ''"
            :mesh-forward-host-online="selectedForwardHost?.status === 'online'"
            :mesh-forward-host-public-ip="selectedForwardHost?.public_ip || ''"
            :mesh-forward-host-mesh-ip="meshIPMap.get(selectedForwardHost?.id || '') || ''"
            :mesh-forward-entry-port="form.mesh_forward_entry_port"
            :mesh-forward-target-port="form.mesh_forward_target_port"
          />

          <NFormItem v-if="!isComposeMode" label="挂载卷">
            <NInput
              v-model:value="form.volumes_text"
              type="textarea"
              :rows="2"
              placeholder="/opt/apps/demo/data:/app/data"
            />
            <template #feedback>
              <span class="field-hint tip-hint">每行一条，格式为“宿主路径:容器路径”</span>
            </template>
          </NFormItem>

          <NFormItem v-if="sourceMode !== 'template' && !isGitCompose" label="环境变量">
            <NInput
              v-model:value="form.env_vars_text"
              type="textarea"
              :rows="4"
              placeholder="DATABASE_URL=postgres://...&#10;API_KEY={{ vault:cred123:secret }}"
            />
            <template #feedback>
              <span class="field-hint tip-hint">每行一条 KEY=VALUE；值支持 &#123;&#123; vault:id:secret &#125;&#125; 引用</span>
            </template>
          </NFormItem>

          <!-- 域名与网关（创建时可选，创建后立即绑定反代） -->
          <NFormItem label="域名与反代">
            <NSpace vertical style="width: 100%">
              <div
                v-for="(item, idx) in domainRows"
                :key="item.id"
                class="create-domain-row"
                style="display: flex; gap: 8px; align-items: flex-start; margin-bottom: 6px;"
              >
                <div style="flex: 1; min-width: 0;">
                  <NInput
                    v-model:value="item.domain"
                    placeholder="如 app.example.com"
                    @input="onDomainRowChange(item)"
                  />
                  <div v-if="item.loading" class="create-domain-status">探测证书覆盖中…</div>
                  <div v-else-if="item.error" class="create-domain-status is-error">{{ item.error }}</div>
                  <div
                    v-else-if="item.domain.trim()"
                    class="create-domain-status"
                    :class="`is-${domainCertHint(item).tone}`"
                  >
                    {{ domainCertHint(item).text }}
                  </div>
                  <div style="display: flex; align-items: center; gap: 8px; margin-top: 6px">
                    <NSwitch
                      :value="item.https"
                      size="small"
                      @update:value="(v: boolean) => { item.https = v; onDomainHttpsChange(item) }"
                    />
                    <span style="font-size: 13px">HTTPS</span>
                    <span v-if="item.https" class="hint">无可用证书时先按 HTTP 绑定，证书后台签发成功后自动升级</span>
                    <span v-else class="hint">仅 HTTP 访问，不匹配也不签发证书</span>
                  </div>
                  <div v-if="item.https" style="display: flex; align-items: center; gap: 8px; margin-top: 4px">
                    <NSwitch v-model:value="item.force_https" size="small" />
                    <span style="font-size: 13px">强制 HTTPS</span>
                    <span v-if="!item.force_https" class="hint">关闭后 http:// 直接访问，不跳转 https</span>
                  </div>
                </div>
                <NButton quaternary type="error" @click="removeDomainRow(idx)" :disabled="domainRows.length <= 1">
                  删除
                </NButton>
              </div>
              <div style="display: flex; align-items: center; gap: 8px;">
                <!-- secondary 而非 dashed：dashed 在暗色下呈低对比灰态，看着像被禁用；
                     本按钮始终可用，禁用原因见下方 #feedback。 -->
                <NButton secondary size="small" @click="addDomainRow">添加域名</NButton>
              </div>

              <template v-if="activeDomains.length > 0">
                <NRadioGroup v-model:value="form.proxy_mode">
                  <NSpace>
                    <NRadio value="local">节点本地（应用所在主机运行反代）</NRadio>
                    <NRadio value="gateway">统一网关（公网网关主机反代穿透到应用）</NRadio>
                  </NSpace>
                </NRadioGroup>
                <NSelect
                  v-if="form.proxy_mode === 'gateway'"
                  v-model:value="form.gateway_host_id"
                  :options="gatewayOptions"
                  placeholder="选择网关主机"
                  filterable
                />
                <NAlert
                  v-if="form.proxy_mode === 'local' && selectedHost && !selectedHost.public_ip"
                  type="warning"
                  size="small"
                  :show-icon="true"
                  style="margin-top: 4px"
                >
                  <template #header>应用主机没有公网 IP</template>
                  local 模式下域名无法从公网访问该应用；如主机位于 NAT 内网，建议改用「统一网关」模式。
                  <NButton
                    size="tiny"
                    secondary
                    type="primary"
                    style="margin-left: 8px"
                    @click="form.proxy_mode = 'gateway'"
                  >
                    切换到网关模式
                  </NButton>
                </NAlert>

                <!-- 高级：手动指定证书（默认自动匹配，仅特殊场景需要逐个覆盖） -->
                <NCollapse>
                  <NCollapseItem title="高级：手动指定证书" name="cert-override">
                    <NSpace vertical style="width: 100%">
                      <span class="hint">默认按域名自动匹配当前可用的覆盖证书；这里可逐域名改用其他证书（如专用多 SAN 证书）。</span>
                      <div
                        v-for="item in activeDomains"
                        :key="item.id"
                        style="display: flex; gap: 8px; align-items: center;"
                      >
                        <span style="min-width: 180px; font-size: 13px;">{{ item.domain.trim() }}</span>
                        <NSelect
                          v-model:value="item.cert_id"
                          :options="certOverrideOptions"
                          filterable
                          style="flex: 1"
                        />
                      </div>
                    </NSpace>
                  </NCollapseItem>
                </NCollapse>

                <!-- 自动签发配置区：无证书的域名先以 HTTP 绑定，后端在后台签发并自动升级 -->
                <template v-if="hasUncoveredDomains">
                  <NAlert type="info" size="small" :show-icon="true">
                    <template #header>部分域名暂无可用证书</template>
                    <template v-if="issueMode === 'merge' && effectiveMergeCert">
                      提交后这些域名（{{ autoIssueDomains.map((r) => r.domain.trim()).join('、') }}）会先以 HTTP 绑定生效，后台并入已有证书扩签（原域名 HTTPS 不断服），成功后自动升级为 HTTPS，无需停留等待。
                    </template>
                    <template v-else-if="issueMode === 'bundle' && autoIssueDomains.length > 1">
                      提交后这些域名（{{ autoIssueDomains.map((r) => r.domain.trim()).join('、') }}）会先以 HTTP 绑定生效，证书在后台合并签发为一张多 SAN 证书，成功后自动升级为 HTTPS，无需停留等待。
                    </template>
                    <template v-else-if="autoIssueDomains.length > 1">
                      提交后这些域名（{{ autoIssueDomains.map((r) => r.domain.trim()).join('、') }}）会先以 HTTP 绑定生效，后台按域名各自独立签发证书（共 {{ autoIssueDomains.length }} 张），全部完成后自动升级为 HTTPS，无需停留等待。
                    </template>
                    <template v-else>
                      提交后该域名（{{ autoIssueDomains.map((r) => r.domain.trim()).join('、') }}）会先以 HTTP 绑定生效，证书在后台自动签发，成功后自动升级为 HTTPS，无需停留等待。
                    </template>
                  </NAlert>
                  <NAlert v-if="!canIssue" type="warning" size="small" :show-icon="true">
                    <template #header>当前账号无证书签发权限</template>
                    证书签发仅管理员可用。可先提交创建应用，之后由管理员在应用详情-域名与反代中签发并绑定；或提前在证书中心准备好覆盖证书。
                  </NAlert>
                  <NAlert v-else-if="issueAccounts.length === 0" type="warning" size="small" :show-icon="true">
                    <template #header>尚未配置 ACME 账户</template>
                    请先到证书中心创建 ACME 账户，再回到本页提交（或在高级中为域名手动指定已有证书）。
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
                    <div v-if="mergeableCerts.length > 0 || autoIssueDomains.length > 1" style="display: flex; flex-direction: column; gap: 6px">
                      <NRadioGroup v-model:value="issueMode" size="small">
                        <NSpace>
                          <NRadio value="separate">
                            {{ autoIssueDomains.length > 1 ? `不合并，各域名独立签发（共 ${autoIssueDomains.length} 张）` : '新建独立证书（不合并）' }}
                          </NRadio>
                          <NRadio v-if="autoIssueDomains.length > 1" value="bundle">合并签发为一张新多 SAN 证书</NRadio>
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
                  </template>
                </template>
              </template>
            </NSpace>
            <template #feedback>
              <span class="field-hint tip-hint">可选，支持多域名，创建后自动绑定；“添加域名”始终可用，每点一次多一行，每行填一个域名。</span>
              <span class="field-hint tip-hint">证书默认自动匹配覆盖该域名的可用证书，无需逐个选择。</span>
              <span class="field-hint tip-hint">仅剩一行时“删除”不可用：至少保留一行域名输入框。</span>
              <span v-if="activeDomains.length > 0" class="field-hint tip-hint">绑定后将在目标主机自动初始化系统托管的反代 Nginx 容器（占用 80/443，仅 Linux 主机）。</span>
              <span v-if="form.proxy_mode === 'gateway' && activeDomains.length > 0" class="field-hint tip-hint">
                可走组网或直连：
                <template v-if="gatewayMeshLink">
                  公网用户 -&gt; 网关主机 (Nginx/SSL) -&gt; 异地组网 ({{ selectedHostMeshIP }}) -&gt; 应用主机，应用主机无需公网 IP
                </template>
                <template v-else>
                  公网用户 -&gt; 网关主机 (Nginx/SSL) -&gt; 直连 应用主机 {{ selectedHost?.public_ip || '内网 IP' }}，无需异地组网；请确认网关能访问该地址
                </template>
              </span>
              <span v-if="hasUncoveredDomains && canIssue && issueAccounts.length > 0" class="field-hint tip-hint">
                HTTP-01 验证经域名服务主机（反代所在主机）临时转发到控制端应答，要求该主机 80 端口可达且能访问控制端地址；通配符域名仍只能选 DNS-01（需 dns-mng 自动解析）。
              </span>
              <span v-if="hasUncoveredDomains" class="field-hint tip-hint">
                通配符域名（如 *.example.com）不支持在线自动签发：请先到
                <a @click.prevent="router.push('/certs')">证书中心</a>
                手动 DNS-01 签发后，回到本页提交（或在上方高级中直接指定）。
              </span>
            </template>
          </NFormItem>
        </NForm>

        <NSpace justify="end">
          <NButton @click="router.push('/apps')">取消</NButton>
          <NButton type="primary" :loading="creating" @click="submit">
            {{ creatingLabel || '创建应用' }}
          </NButton>
        </NSpace>
      </NSpace>
    </NCard>

    <AppAiAssistant
      class="ai-side"
      :snapshot="formSnapshot"
      @apply-draft="applyDraft"
    />
    </div>

    <CertLogModal
      v-model:show="certLogShow"
      :task-id="certLogTaskId"
      :domains="certLogDomains"
      title="证书签发日志"
    />
  </div>
</template>

<style scoped lang="scss">
.app-create-view {
  height: 100%;
  min-height: 0;
  overflow-y: auto;
  overscroll-behavior: contain;
}

.create-header {
  display: flex;
  align-items: center;
  gap: 12px;
  margin-bottom: 12px;

  .page-title {
    margin: 0;
    font-size: 18px;
    font-weight: 600;
    color: var(--text-primary);
  }
  flex-shrink: 0;
}

.create-layout {
  display: flex;
  gap: 16px;
  align-items: flex-start;
}

/* 左侧表单保持原有 860px 上限（空间不足时按比例收缩），右侧 AI 区域
   以 0% 基准纯靠 grow 吃掉全部剩余宽度（其根卡片 width:100% 不可作
   为 flex 基准），大屏不再留白。 */
.create-card {
  width: 100%;
  max-width: 860px;
  flex-shrink: 1;
  flex-grow: 0;
  min-width: 0;
}

.create-domain-status {
  font-size: 11px;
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

.ai-side {
  flex: 1 1 0%;
  min-width: 420px;
  position: sticky;
  top: 0;
  /* 高度跟随内容、不强制撑满视口：内容短时卡片贴合内容（旧的固定
     calc(100vh…) 高度会在内容不足时在卡片底部留出约 400px 空白）；
     内容长时以视口高度为上限，卡片内部自行滚动。 */
  height: auto;
  max-height: calc(100vh - 50px - var(--page-padding) * 2 - 46px);
}

@media (max-width: 1240px) {
  .create-layout {
    flex-direction: column;
  }

  .create-card {
    width: 100%;
    max-width: none;
  }

  .ai-side {
    width: 100%;
    position: static;
    height: auto;
  }
}

.template-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(230px, 1fr));
  gap: 10px;
  width: 100%;
}

.template-card {
  border: 1px solid var(--border-color);
  border-radius: 8px;
  padding: 12px;
  cursor: pointer;
  transition: all 0.15s ease;
  background: var(--bg-card);

  &:hover {
    border-color: #6366f1;
  }

  &.active {
    border-color: #6366f1;
    box-shadow: 0 0 0 1px #6366f1 inset;
  }

  .tpl-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    margin-bottom: 6px;

    /* 模板名过长（如 MySQL Relational Database）时单行省略、悬停看全名，
       不再折到第二行把卡片撑高；分类标签不参与压缩。 */
    .tpl-name {
      font-weight: 600;
      font-size: 13px;
      min-width: 0;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .n-tag {
      flex-shrink: 0;
    }
  }

  .tpl-desc {
    font-size: 12px;
    color: var(--text-secondary);
    line-height: 1.5;
    margin-bottom: 6px;
    min-height: 36px;
  }

  .tpl-meta {
    font-size: 11px;
    color: var(--text-tertiary, #999);
    font-family: 'JetBrains Mono', Consolas, monospace;
  }
}

.param-list {
  display: flex;
  flex-direction: column;
  gap: 10px;
  width: 100%;
}

.param-row {
  .param-label {
    display: flex;
    align-items: center;
    gap: 6px;
    font-size: 13px;
    margin-bottom: 4px;
  }
}

.github-connect-box {
  background: rgba(128, 128, 128, 0.08);
  border: 1px dashed rgba(128, 128, 128, 0.25);
  border-radius: 8px;
  padding: 16px;
  margin-bottom: 20px;
}

.github-connected-bar {
  background: rgba(24, 160, 88, 0.08);
  border: 1px solid rgba(24, 160, 88, 0.2);
  border-radius: 8px;
  padding: 10px 14px;
  margin-bottom: 20px;
}

.hint {
  font-size: 12px;
  color: var(--n-text-color-disabled, #999);
}

/* 表单字段说明文字（DESIGN.md §9.16）：统一 12px / 行高 1.6 / 次要文字色，
   一律放在 NFormItem #feedback 插槽内，不写默认插槽、不写内联样式。 */
.field-hint {
  display: block;
  font-size: 12px;
  line-height: 1.6;
  color: var(--text-secondary);
}

.github-method-hint {
  margin: -6px 0 14px;
}

/* 代码推送自动部署：独立小节边界，避免与「代码来源」字段混读 */
.auto-deploy-box {
  border: 1px solid var(--border-color);
  border-radius: 8px;
  padding: 12px 14px;
  margin-bottom: 20px;
  background: rgba(128, 128, 128, 0.04);

  .auto-deploy-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    margin-bottom: 6px;
  }

  .auto-deploy-title {
    font-size: 13px;
    font-weight: 600;
  }

  .hint {
    display: block;
    line-height: 1.6;
  }

  .watch-paths {
    margin-top: 10px;

    .watch-paths-label {
      font-size: 13px;
      font-weight: 600;
      margin-bottom: 6px;
    }

    .hint {
      margin-top: 6px;
    }
  }
}

/* 镜像/仓库真实配置的探测提示条 */
.probe-bar {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  width: 100%;
  font-size: 12px;
  line-height: 1.5;
  padding: 5px 10px;
  border-radius: 6px;

  &.ok {
    background: rgba(24, 160, 88, 0.08);
    border: 1px solid rgba(24, 160, 88, 0.22);
  }

  &.loading {
    color: var(--text-secondary);
    background: rgba(128, 128, 128, 0.08);
  }

  &.warn {
    color: #d48806;
    background: rgba(250, 173, 20, 0.08);
    border: 1px solid rgba(250, 173, 20, 0.22);
  }

  .probe-text {
    color: var(--text-secondary);
  }
}

.adopt-summary {
  font-size: 12px;
  line-height: 1.6;
}

.adopt-list {
  margin: 4px 0 0 16px;
  padding: 0;
}

.adopt-warns {
  color: var(--text-warning, #d48806);
}

.adopt-tip {
  margin-top: 4px;
  color: var(--text-secondary);
}
</style>
