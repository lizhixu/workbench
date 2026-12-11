<script setup lang="ts">
import { computed, h, onActivated, onDeactivated, onMounted, onUnmounted, reactive, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import {
  NAlert,
  NButton,
  NCard,
  NCollapse,
  NCollapseItem,
  NDivider,
  NForm,
  NFormItem,
  NIcon,
  NInput,
  NPopconfirm,
  NRadio,
  NRadioGroup,
  NSelect,
  NSpace,
  NSpin,
  NSwitch,
  NTag,
  NTooltip,
  useDialog,
  useMessage,
} from 'naive-ui'
import {
  CheckmarkCircleOutline,
  GlobeOutline,
  LockClosedOutline,
  RefreshOutline,
  ServerOutline,
  ShieldCheckmarkOutline,
} from '@vicons/ionicons5'
import {
  detectPublicIP,
  getCertCover,
  getPanelCertJob,
  importCert,
  issuePanelCert,
  listACMEAccounts,
  confirmPanelCertIssue,
  cancelPanelCertIssue,
  type ACMEAccount,
  type CertCover,
  type ChallengeMode,
  type PanelCertJob,
} from '../../api/certs'
import {
  SETTING_KEYS,
  getPanelCertStatus,
  getSystemSettings,
  saveSystemSettings,
  type PanelCertStatus,
} from '../../api/settings'

// 系统设置 → 面板域名与证书（仅管理员可见）。
// 宝塔式简化模型：
//  1. 绑定域名 → 面板只能通过该域名访问（自动严格，无独立开关）；不绑定 → 通过 IP 访问。
//  2. 证书：已绑定域名 → 一键签发域名证书；未绑定 → 为公网 IP 签发免费证书；
//     也支持手动上传已有证书。签发成功后自动绑定并启用 HTTPS。
defineOptions({ name: 'CertDomain' })

const dialog = useDialog()
const message = useMessage()
const router = useRouter()
const loading = ref(false)
const certStatus = ref<PanelCertStatus | null>(null)

const domainInput = ref('')
const ipInput = ref('')
const ipDetecting = ref(false)
const customCert = reactive({ cert_pem: '', key_pem: '' })
const uploading = ref(false)

// 绑定域名时可同时上传证书（如 Cloudflare 源站证书），避免 8443 等仅 HTTPS 端口死锁。
const bindCert = reactive({ cert_pem: '', key_pem: '' })
const bindingDomain = ref(false)

// 附加域名（CF 优选 / 别名）
const extraDomainInput = ref('')
const bindExtraDomainsInput = ref('')
const savingExtraDomains = ref(false)

function parseExtraDomainInput(raw: string, primary: string): { items: string[]; error?: string } {
  const trimmed = raw.trim()
  if (!trimmed) return { items: [] }
  const items = trimmed
    .split(/[,;\s]+/)
    .map((s) => s.trim().toLowerCase())
    .filter(Boolean)
  for (const d of items) {
    if (!isValidExtraHostname(d)) {
      return { items: [], error: `附加域名格式无效（需纯域名且不可为 IP/端口）：${d}` }
    }
    if (primary && d === primary) {
      return { items: [], error: `${d} 已是主域名，无需重复添加` }
    }
  }
  const deduped = Array.from(new Set(items))
  if (deduped.length > 20) {
    return { items: [], error: '附加域名最多支持 20 个' }
  }
  return { items: deduped }
}

function coverageOf(domain: string) {
  return certStatus.value?.domain_certs?.find((c) => c.domain.toLowerCase() === domain.toLowerCase())
}

function isValidExtraHostname(d: string): boolean {
  if (!d || d.includes('://') || d.includes(':') || /\s/.test(d) || !d.includes('.')) return false
  if (/^\d{1,3}(\.\d{1,3}){3}$/.test(d)) return false
  return /^[a-z0-9-]+(\.[a-z0-9-]+)+$/i.test(d)
}

async function saveExtraDomainList(nextList: string[], okMsg: string) {
  savingExtraDomains.value = true
  try {
    await saveSystemSettings({
      [SETTING_KEYS.panelExtraDomains]: nextList.join(','),
    })
    await refreshStatus()
    message.success(okMsg)
  } catch (e: any) {
    message.error(e?.message || '保存附加域名失败')
  } finally {
    savingExtraDomains.value = false
  }
}

async function addExtraDomains() {
  const raw = extraDomainInput.value.trim()
  if (!raw) {
    message.warning('请输入至少一个附加域名')
    return
  }
  const primary = (certStatus.value?.panel_domain || '').trim().toLowerCase()
  const items = raw
    .split(/[,;\s]+/)
    .map((s) => s.trim().toLowerCase())
    .filter(Boolean)
  for (const d of items) {
    if (!isValidExtraHostname(d)) {
      message.warning(`附加域名格式无效（需纯域名且不可为 IP/端口）：${d}`)
      return
    }
    if (d === primary) {
      message.warning(`${d} 已是主域名，无需重复添加`)
      return
    }
  }
  const cur = certStatus.value?.panel_extra_domains || []
  const merged = Array.from(new Set([...cur, ...items]))
  if (merged.length > 20) {
    message.warning('附加域名最多支持 20 个')
    return
  }
  await saveExtraDomainList(merged, '附加域名已保存，立即生效')
  extraDomainInput.value = ''
}

async function removeExtraDomain(domain: string) {
  const cur = certStatus.value?.panel_extra_domains || []
  await saveExtraDomainList(
    cur.filter((d) => d !== domain),
    `已移除附加域名 ${domain}`,
  )
}
const certCover = ref<CertCover | null>(null)
let coverTimer: number | null = null
let coverSeq = 0

const CF_HTTPS_ONLY_PORTS = new Set([2053, 2083, 2087, 2096, 8443])
function isCFHTTPSOnlyPort(port?: string | number): boolean {
  const n = Number(String(port ?? '').trim())
  return Number.isInteger(n) && CF_HTTPS_ONLY_PORTS.has(n)
}

function isIPLiteral(host: string): boolean {
  const h = host.trim().replace(/^\[|\]$/g, '')
  return /^(\d{1,3}\.){3}\d{1,3}$/.test(h) || h.includes(':')
}

function stopCoverProbe() {
  if (coverTimer !== null) {
    window.clearTimeout(coverTimer)
    coverTimer = null
  }
}

watch(domainInput, (val) => {
  stopCoverProbe()
  const seq = ++coverSeq
  const v = val.trim()
  if (certStatus.value?.panel_domain || !v || v.includes('://') || v.includes(':') || /\s/.test(v) || !v.includes('.')) {
    certCover.value = null
    return
  }
  coverTimer = window.setTimeout(async () => {
    try {
      const res = await getCertCover(v)
      if (seq === coverSeq && domainInput.value.trim() === v) {
        certCover.value = res
      }
    } catch {
      if (seq === coverSeq) {
        certCover.value = null
      }
    }
  }, 350)
})

// 面板监听端口：保存即热切换（服务端先绑定新端口、写入成功后原子换 listener），
// 当前页面的连接会失效，所以必须把新地址明确交给管理员。0 = 跟随 -http 启动参数。
const portInput = ref('')
const savingPort = ref(false)

// 签发任务轮询
const job = ref<PanelCertJob | null>(null)
const jobTimer = ref<number | null>(null)

function stopJobPoll() {
  if (jobTimer.value !== null) {
    window.clearInterval(jobTimer.value)
    jobTimer.value = null
  }
}

async function refreshStatus(showError = false) {
  try {
    certStatus.value = await getPanelCertStatus()
    domainInput.value = certStatus.value.panel_domain || ''
  } catch (e: any) {
    if (showError) message.error(e?.message || '刷新面板状态失败，请刷新页面重试')
  }
}

async function loadData() {
  void loadAccounts()
  loading.value = true
  stopJobPoll()
  job.value = null
  try {
    const [settingsRes, statusRes] = await Promise.allSettled([
      getSystemSettings(),
      getPanelCertStatus(),
    ])
    if (settingsRes.status === 'fulfilled') {
      const data = settingsRes.value.data
      domainInput.value = (data[SETTING_KEYS.panelDomain] as string) || ''
    }
    if (statusRes.status === 'fulfilled') {
      certStatus.value = statusRes.value
      domainInput.value = statusRes.value.panel_domain || domainInput.value
      portInput.value = (statusRes.value.panel_http_port || '').trim()
    }
    // 未绑定域名时，自动检测公网 IP 供 IP 证书使用
    if (!certStatus.value?.panel_domain) {
      void detectIP()
    }
  } catch (e: any) {
    message.error(e?.message || '加载配置数据失败')
  } finally {
    loading.value = false
  }
}

async function detectIP(force = false) {
  if ((!force && ipInput.value) || ipDetecting.value) return
  ipDetecting.value = true
  try {
    ipInput.value = await detectPublicIP()
  } catch {
    // 检测失败则留空，由用户手动填写
  } finally {
    ipDetecting.value = false
  }
}

// 面板只监听主端口：面板地址恒为 scheme://host:主端口（主端口恰好是 80/443
// 时省略端口，面板默认跑 18789，一般都会带端口）。
function panelURL(host: string, scheme: 'http' | 'https' = 'http'): string {
  const port = (certStatus.value?.panel_http_port || '').trim()
  if (!port || (scheme === 'http' && port === '80') || (scheme === 'https' && port === '443')) {
    return `${scheme}://${host}`
  }
  return `${scheme}://${host}:${port}`
}

// 当前面板地址：域名 + 主端口（scheme 跟面板 SSL）。
const panelEntryURL = computed(() => {
  const domain = (certStatus.value?.panel_domain || '').trim()
  if (!domain) return ''
  return panelURL(domain, certStatus.value?.ssl_enabled ? 'https' : 'http')
})

// 关闭 HTTPS 后要引导到的地址：域名仍绑定时用「域名 + 主端口」，
// 否则用当前主机名 + 主端口。
function preferredPanelURL(): string {
  const domain = (certStatus.value?.panel_domain || '').trim()
  if (domain) return panelURL(domain)
  return panelURL(window.location.hostname)
}

// 端口切换成功弹窗：当前页面的连接已经失效，只给出新地址与前往入口，
// 不自动跳转——新端口若没在安全组/防火墙放行，自动跳转只会留下一个白屏。
function showPortMovedDialog(port: string, url: string, follow: boolean, extraHint?: string) {
  dialog.success({
    title: follow ? '已恢复跟随启动参数' : '面板端口已切换',
    content: () =>
      h('div', { style: 'line-height:1.8' }, [
        h('p', `面板现在监听 ${port || '未知'} 端口，当前页面的连接已失效。`),
        h(
          'p',
          { style: 'margin-top:8px;font-family:monospace;font-size:13px;word-break:break-all' },
          url,
        ),
        ...(extraHint
          ? [
              h(
                'p',
                { style: 'margin-top:6px;font-size:12px;color:#d03050' },
                extraHint,
              ),
            ]
          : []),
        h(
          'p',
          { style: 'margin-top:6px;font-size:12px;color:var(--text-secondary)' },
          '打不开时先检查云安全组与本机防火墙是否放行该端口；仍不行可在服务器执行 watchman-server -reset-panel-port -data /opt/watchman/data 后重启。',
        ),
      ]),
    positiveText: '前往新地址',
    negativeText: '稍后手动打开',
    onPositiveClick: () => {
      window.location.href = url
    },
  })
}

async function switchPanelPort(follow: boolean) {
  let next = 0
  if (!follow) {
    next = Number(portInput.value.trim())
    if (!Number.isInteger(next) || next < 1 || next > 65535) {
      message.warning('端口需为 1-65535 的整数')
      return
    }
    if (next === 80 || next === 443) {
      message.warning('80/443 归应用反代容器独占，请改用其他端口')
      return
    }
    if (next === Number(certStatus.value?.panel_http_port || 0)) {
      message.info('面板已经在该端口上，无需修改')
      return
    }
  }
  const boundDomain = (certStatus.value?.panel_domain || '').trim()
  const cfHTTPSPort = !follow && isCFHTTPSOnlyPort(next)
  const noFormalCert = !certStatus.value?.active
  const apply = async () => {
    savingPort.value = true
    try {
      const res = await saveSystemSettings({ [SETTING_KEYS.panelHTTPPort]: next })
      const live = String(
        res.panel_http_port || (next > 0 ? next : certStatus.value?.panel_http_port || ''),
      ).trim()
      if (live && certStatus.value) {
        certStatus.value = { ...certStatus.value, panel_http_port: live }
      }
      const scheme: 'http' | 'https' =
        certStatus.value?.active || window.location.protocol === 'https:' || (cfHTTPSPort && boundDomain !== '')
          ? 'https'
          : 'http'
      const targetHost = cfHTTPSPort && boundDomain ? boundDomain : window.location.hostname
      const targetURL = `${scheme}://${targetHost}${live && !((scheme === 'http' && live === '80') || (scheme === 'https' && live === '443')) ? ':' + live : ''}`
      const ipHintHost = isIPLiteral(window.location.hostname) ? window.location.hostname : '<服务器IP>'
      const extraHint =
        cfHTTPSPort && noFormalCert
          ? `提示：${next} 为 Cloudflare 仅 HTTPS 端口。若域名已启用 CF 代理且处于 Full (Strict) 模式，需先用服务器 IP（http://${ipHintHost}:${live}）访问并配置正式证书，或将 CF SSL 暂设为 Full（面板已提供临时自签 TLS 兜底）。`
          : undefined
      showPortMovedDialog(live, targetURL, follow, extraHint)
    } catch (e: any) {
      message.error(e?.message || '切换端口失败')
    } finally {
      savingPort.value = false
    }
  }
  if (follow) {
    dialog.warning({
      title: '恢复跟随启动参数？',
      content:
        '将清除保存的端口，面板改回 -http 启动参数（安装脚本默认 18789）监听，立即生效。',
      positiveText: '恢复',
      negativeText: '取消',
      onPositiveClick: apply,
    })
    return
  }
  const portWarning =
    cfHTTPSPort && noFormalCert
      ? `保存后面板立即改用 ${next} 端口监听，当前页面会断开。注意：${next} 属于 Cloudflare 仅 HTTPS 端口，当前尚未配置正式证书（CF Full 模式可通过面板临时自签 TLS 访问，Full Strict 需先配置正式证书或临时通过服务器 IP 访问完成配置）。请先确认云安全组与本机防火墙已放行该端口。`
      : `保存后面板立即改用 ${next} 端口监听，当前页面会断开。请先确认云安全组与本机防火墙已放行该端口；否则面板会暂时无法访问（可用 watchman-server -reset-panel-port -data /opt/watchman/data 救援）。`
  dialog.warning({
    title: `切换面板端口到 ${next}？`,
    content: portWarning,
    positiveText: '确认切换',
    negativeText: '取消',
    onPositiveClick: apply,
  })
}

// 绑定/解绑后当前地址立即失效（严格域名限制，旧地址的接口请求会被 403，
// 无法再回读状态）或 TLS 已关闭，必须直接引导管理员到新地址，而不是留在
// 旧页面里对着 403 / 连接失败发呆。
function showMoveDialog(
  domain: string,
  opts: { title: string; scheme?: 'http' | 'https'; sslReset?: boolean; ipCertPaused?: boolean },
) {
  const scheme = opts.scheme || (certStatus.value?.ssl_enabled ? 'https' : 'http')
  const primary = panelURL(domain, scheme)
  const children = [
    h('p', `请使用以下地址重新打开面板：`),
    h('p', { style: 'margin-top:8px;font-family:monospace;font-size:13px' }, primary),
    h(
      'p',
      { style: 'margin-top:6px;font-size:12px;color:var(--text-secondary)' },
      `打不开时可在服务器本机用 ${panelURL('127.0.0.1', scheme)} 访问，或用解绑命令恢复 IP 访问。`,
    ),
  ]
  if (opts.sslReset) {
    children.push(
      h(
        'p',
        { style: 'margin-top:8px;color:#d03050;font-size:12px' },
        '原证书绑定、面板 SSL 与强制 HTTPS 已自动清除，请在新地址下重新签发或绑定证书。',
      ),
    )
  }
  if (opts.ipCertPaused) {
    children.push(
      h(
        'p',
        { style: 'margin-top:8px;font-size:12px;color:var(--text-secondary)' },
        '此前为 IP 签发的证书已停止自动续期、无用途，建议到证书中心删除。',
      ),
    )
  }
  dialog.warning({
    title: opts.title,
    content: () => h('div', { style: 'line-height:1.8' }, children),
    positiveText: '立即前往新地址',
    negativeText: '稍后手动切换',
    onPositiveClick: () => {
      window.location.href = primary
    },
  })
}

async function doBind(v: string, sslWasReset: boolean, extraDomains: string[] = []) {
  const hasCertPEM = bindCert.cert_pem.trim() !== ''
  const hasKeyPEM = bindCert.key_pem.trim() !== ''
  bindingDomain.value = true
  try {
    let payload: Record<string, any> = {
      [SETTING_KEYS.panelDomain]: v,
      ...(extraDomains.length > 0 ? { [SETTING_KEYS.panelExtraDomains]: extraDomains.join(',') } : {}),
    }
    if (hasCertPEM && hasKeyPEM) {
      const crt = await importCert(bindCert.cert_pem.trim(), bindCert.key_pem.trim())
      payload = {
        ...payload,
        [SETTING_KEYS.panelSSLMode]: 'cert_center',
        [SETTING_KEYS.panelSSLCertID]: crt.id,
        [SETTING_KEYS.panelSSLEnabled]: true,
      }
    }
    const res = await saveSystemSettings(payload)
    bindCert.cert_pem = ''
    bindCert.key_pem = ''
    bindExtraDomainsInput.value = ''
    const savedSSLEnabled = Boolean(res.data?.[SETTING_KEYS.panelSSLEnabled])
    const current = window.location.hostname.toLowerCase()
    if (savedSSLEnabled) {
      if (current !== v.toLowerCase()) {
        showMoveDialog(v, { title: '面板域名与证书已绑定', scheme: 'https', ipCertPaused: true })
        return
      }
      await refreshStatus()
      message.success(`已绑定域名 ${v} 并启用 HTTPS`)
      return
    }
    // 无正式证书时处于防锁死宽限态（IP 仍可访问），直接原地刷新状态并提示继续配证书。
    await refreshStatus()
    message.success(`已绑定域名 ${v}，请在下方继续签发或上传正式证书（完成前保留 IP 访问）`)
    if (sslWasReset) {
      message.info('原域名证书绑定已清除，请为新域名签发或上传证书')
    }
  } catch (e: any) {
    message.error(e?.message || '绑定域名失败')
    await refreshStatus(true)
  } finally {
    bindingDomain.value = false
  }
}

function bindDomain() {
  const v = domainInput.value.trim()
  if (!v) {
    message.warning('请先填写要绑定的主域名')
    return
  }
  const extraParsed = parseExtraDomainInput(bindExtraDomainsInput.value, v.toLowerCase())
  if (extraParsed.error) {
    message.warning(extraParsed.error)
    return
  }
  const extraDomains = extraParsed.items
  const hasCertPEM = bindCert.cert_pem.trim() !== ''
  const hasKeyPEM = bindCert.key_pem.trim() !== ''
  if (hasCertPEM !== hasKeyPEM) {
    message.warning('若在绑定时上传证书，请同时填写证书内容与私钥内容')
    return
  }
  const current = (certStatus.value?.panel_domain || '').trim()
  const changing = current !== '' && current.toLowerCase() !== v.toLowerCase()
  const sslActive = !!(certStatus.value?.ssl_enabled || certStatus.value?.force_https)
  const willHaveCert = Boolean((hasCertPEM && hasKeyPEM) || (certCover.value?.covered && certCover.value?.usable))
  const allDomainLabel = extraDomains.length > 0 ? `${v}（及附加域名 ${extraDomains.join('、')}）` : v
  const children = [
    h(
      'p',
      willHaveCert
        ? `绑定后将自动关联可用证书并启用 HTTPS，面板只能通过 ${allDomainLabel} 访问（IP / 其他域名返回 403）。`
        : `绑定后将禁止未授权域名访问（允许 ${allDomainLabel}）；在正式证书签发/上传完成前，系统会保留直连 IP 访问并提供临时自签 TLS 兜底（防止 8443 等仅 HTTPS 端口锁死），正式证书生效后自动封锁直连 IP。`,
    ),
    // IP 证书在绑定后失去唯一入口，恒提示建议删除（不挂在 SSL 分支下）。
    h('p', { style: 'margin-top:8px' }, [
      '此前为 IP 签发的证书将停止自动续期、无用途，建议到',
      h(
        'a',
        {
          style: 'color:var(--primary-color);cursor:pointer',
          onClick: () => {
            // 先关闭确认弹窗再跳转，避免弹窗滞留在证书中心页面上。
            dialog.destroyAll()
            router.push('/certs')
          },
        },
        '证书中心',
      ),
      '删除（解绑后可重新申请）。',
    ]),
  ]
  if (changing) {
    children.push(h('p', { style: 'margin-top:8px' }, `当前绑定域名为 ${current}，将切换为 ${v}。`))
  }
  if (sslActive && !willHaveCert) {
    children.push(
      h(
        'p',
        { style: 'margin-top:8px;color:#d03050' },
        '当前已开启面板 SSL / 强制 HTTPS：更换域名会清除原证书绑定、面板 SSL 与强制 HTTPS，请在新域名下重新签发或绑定证书。',
      ),
    )
  }
  dialog.warning({
    title: changing ? '更换面板域名' : '绑定面板域名',
    content: () => h('div', { style: 'line-height:1.8' }, children),
    positiveText: changing ? '确认更换' : '确认绑定',
    negativeText: '取消',
    onPositiveClick: () => doBind(v, sslActive, extraDomains),
  })
}

function unbindDomain() {
  const sslActive = !!(certStatus.value?.ssl_enabled || certStatus.value?.force_https)
  const children = [
    h('p', '解绑后恢复 IP 访问，不再拦截直接 IP 访问。'),
  ]
  if (sslActive) {
    children.push(
      h(
        'p',
        { style: 'margin-top:8px;color:#d03050' },
        '解绑会同步关闭面板 SSL、清除证书绑定与强制 HTTPS。',
      ),
    )
  }
  dialog.warning({
    title: '解绑面板域名',
    content: () => h('div', { style: 'line-height:1.8' }, children),
    positiveText: '确定解绑',
    negativeText: '取消',
    onPositiveClick: async () => {
      try {
        await saveSystemSettings({ [SETTING_KEYS.panelDomain]: '' })
        domainInput.value = ''
        await refreshStatus()
        message.success('已解绑，面板恢复 IP 访问')
        void detectIP()
        if (window.location.protocol === 'https:') {
          const target = panelURL(window.location.hostname)
          dialog.info({
            title: 'HTTPS 已关闭，请切换访问地址',
            content: () =>
              h('div', { style: 'line-height:1.8' }, [
                h('p', '面板 SSL 已随解绑关闭，请使用以下地址访问：'),
                h('p', { style: 'margin-top:8px;font-family:monospace;font-size:13px' }, target),
              ]),
            positiveText: '立即前往',
            negativeText: '稍后手动切换',
            onPositiveClick: () => {
              window.location.href = target
            },
          })
        }
      } catch (e: any) {
        message.error(e?.message || '解绑失败')
      }
    },
  })
}

async function setSSLEnabled(v: boolean) {
  if (!v && window.location.protocol === 'https:') {
    dialog.warning({
      title: '关闭面板 HTTPS',
      content:
        '当前页面通过 HTTPS 访问，关闭后本页面将无法继续使用。确定关闭？',
      positiveText: '确定关闭',
      negativeText: '取消',
      onPositiveClick: async () => {
        try {
          await saveSystemSettings({ [SETTING_KEYS.panelSSLEnabled]: v })
          message.success('已关闭面板 HTTPS')
          const target = preferredPanelURL()
          dialog.info({
            title: 'HTTPS 已关闭，请切换访问地址',
            content: () =>
              h('div', { style: 'line-height:1.8' }, [
                h('p', '请使用以下地址继续访问面板：'),
                h('p', { style: 'margin-top:8px;font-family:monospace;font-size:13px' }, target),
              ]),
            positiveText: '立即前往',
            negativeText: '稍后手动切换',
            onPositiveClick: () => {
              window.location.href = target
            },
          })
        } catch (e: any) {
          message.error(e?.message || '保存失败')
          await refreshStatus(true)
        }
      },
    })
    return
  }
  try {
    await saveSystemSettings({ [SETTING_KEYS.panelSSLEnabled]: v })
    message.success(v ? '已启用面板 HTTPS' : '已关闭面板 HTTPS')
    await refreshStatus()
    const bound = (certStatus.value?.panel_domain || '').trim()
    if (v && certStatus.value?.active && bound && window.location.hostname.toLowerCase() !== bound.toLowerCase()) {
      showMoveDialog(bound, { title: 'HTTPS 已启用，请通过绑定域名访问', scheme: 'https' })
    }
  } catch (e: any) {
    message.error(e?.message || '保存失败')
    await refreshStatus()
  }
}

async function setForceHTTPS(v: boolean) {
  if (v && !certStatus.value?.ssl_enabled) {
    message.warning('请先启用面板 HTTPS，再开启强制跳转')
    await refreshStatus()
    return
  }
  if (v && !certStatus.value?.active) {
    message.warning('当前没有生效的 HTTPS 证书，开启后 HTTP 将被重定向到不可用的 HTTPS；请先签发或绑定证书')
    await refreshStatus()
    return
  }
  try {
    await saveSystemSettings({ [SETTING_KEYS.panelForceHTTPS]: v })
    message.success(v ? '已开启强制 HTTPS 跳转' : '已关闭强制 HTTPS 跳转')
    await refreshStatus()
  } catch (e: any) {
    message.error(e?.message || '保存失败')
    await refreshStatus()
  }
}

function pollJob(jobId: string) {
  stopJobPoll()
  let rounds = 0
  jobTimer.value = window.setInterval(async () => {
    rounds += 1
    try {
      const j = await getPanelCertJob(jobId)
      job.value = j
      if (j.status === 'awaiting_dns') {
        // 手动 DNS-01：停止轮询，等待管理员添加 TXT 解析后手动确认
        stopJobPoll()
        message.info('签发任务已创建，请添加 TXT 解析记录后再确认验证')
        return
      }
      if (j.status !== 'running') {
        stopJobPoll()
        if (j.status === 'done') {
          message.success('证书签发成功，已自动绑定并启用 HTTPS')
          const bound = (certStatus.value?.panel_domain || '').trim()
          if (bound && window.location.hostname.toLowerCase() !== bound.toLowerCase()) {
            showMoveDialog(bound, { title: '证书已启用，请通过绑定域名访问', scheme: 'https' })
            return
          }
        } else {
          message.error(j.error || '证书签发失败')
        }
        await refreshStatus()
      } else if (rounds >= 240) {
        // 约 12 分钟仍未完成则停止轮询（覆盖 DNS-01 传播等待），任务在后台继续，可稍后刷新查看
        stopJobPoll()
        message.warning('签发仍在进行中，请稍后点击刷新查看结果')
        await refreshStatus()
      }
    } catch (e: any) {
      stopJobPoll()
      message.error(e?.message || '查询签发进度失败')
    }
  }, 3000)
}

const panelChallenge = ref<ChallengeMode>('')

// ACME 账户选择（空 = 自动：默认账户，IP 申请遇 GTS 时自动切换至 Let's Encrypt 等）
const acmeAccounts = ref<ACMEAccount[]>([])
const selectedAccountId = ref<string | null>(null)

function isGTSAccount(a: ACMEAccount): boolean {
  return /(^|\.)pki\.goog(:|\/|$)/i.test(a.directory_url.replace(/^https?:\/\//i, ''))
}

async function loadAccounts() {
  try {
    acmeAccounts.value = await listACMEAccounts()
    if (selectedAccountId.value && !acmeAccounts.value.some((a) => a.id === selectedAccountId.value)) {
      selectedAccountId.value = null
    }
  } catch {
    acmeAccounts.value = []
  }
}

const accountOptions = computed(() => {
  const ipMode = !certStatus.value?.panel_domain
  return acmeAccounts.value.map((a) => {
    let label = a.name
    if (a.is_default) label += '（默认）'
    if (ipMode && isGTSAccount(a)) label += '（不支持普通 IP）'
    return { label, value: a.id }
  })
})

const accountHint = computed(() => {
  const def = acmeAccounts.value.find((a) => a.is_default) || acmeAccounts.value[0]
  const picked = acmeAccounts.value.find((a) => a.id === selectedAccountId.value)
  if (picked) return `将使用 ACME 账户「${picked.name}」签发。`
  if (!def) return '尚未配置 ACME 账户。'
  if (!certStatus.value?.panel_domain && isGTSAccount(def)) {
    const alt = acmeAccounts.value.find((a) => !isGTSAccount(a))
    return alt
      ? `默认账户「${def.name}」为 Google Trust Services，不支持普通公网 IP 证书，IP 申请将自动改用「${alt.name}」。`
      : `默认账户「${def.name}」为 Google Trust Services，不支持普通公网 IP 证书，请先在证书中心添加 Let's Encrypt 账户。`
  }
  return `将使用默认 ACME 账户「${def.name}」签发。`
})

const confirming = ref(false)
const cancelling = ref(false)

// 手动 DNS-01：管理员已添加 TXT 解析，确认后通知 CA 开始验证
async function confirmJob() {
  if (!job.value) return
  confirming.value = true
  try {
    const r = await confirmPanelCertIssue(job.value.id)
    job.value = r.data
    message.info(r.message || '已通知 CA 开始验证')
    pollJob(r.data.id)
  } catch (e: any) {
    message.error(e?.message || '确认验证失败')
  } finally {
    confirming.value = false
  }
}

// 取消待处理的手动 DNS-01 面板签发任务（同时取消证书中心订单）
async function cancelJob() {
  if (!job.value) return
  cancelling.value = true
  try {
    const r = await cancelPanelCertIssue(job.value.id)
    message.success(r.message || '已取消签发任务')
    stopJobPoll()
    job.value = null
  } catch (e: any) {
    message.error(e?.message || '取消任务失败')
  } finally {
    cancelling.value = false
  }
}

async function copyText(text: string, label: string) {
  try {
    await navigator.clipboard.writeText(text)
    message.success(`${label}已复制`)
  } catch {
    message.warning('自动复制失败，请手动选中复制')
  }
}

async function startIssue(mode: 'domain' | 'ip') {
  if (job.value?.status === 'running') {
    message.warning('已有签发任务在进行中，请稍候')
    return
  }
  const ip = mode === 'ip' ? ipInput.value.trim() : undefined
  if (mode === 'ip' && !ip) {
    message.warning('请先填写或等待检测公网 IP')
    return
  }
  try {
    const r = await issuePanelCert(
      mode,
      ip,
      mode === 'domain' ? panelChallenge.value || undefined : undefined,
      selectedAccountId.value || undefined,
    )
    job.value = r.data
    if (r.data.status === 'awaiting_dns') {
      message.info('签发任务已创建，请添加 TXT 解析记录后再确认验证')
      return
    }
    message.info(r.message || '签发任务已启动')
    pollJob(r.data.id)
  } catch (e: any) {
    message.error(e?.message || '启动签发任务失败')
  }
}

function challengeLabel(j: PanelCertJob | null): string {
  if (!j) return ''
  if (j.challenge === 'dns-01') return 'DNS-01 验证'
  if (j.challenge === 'dns-01-manual') return 'DNS-01 手动解析验证'
  if (j.challenge === 'http-01') return 'HTTP-01 验证'
  return j.mode === 'ip' ? 'HTTP-01 验证' : '自动选择（HTTP-01 优先）'
}

async function uploadCustomCert() {
  if (!customCert.cert_pem.trim() || !customCert.key_pem.trim()) {
    message.warning('请填写完整的证书内容与私钥内容')
    return
  }
  uploading.value = true
  try {
    // 先导入证书中心（服务端校验 PEM、入库），证书进入已签发证书列表；
    // 再把面板绑定到该证书（cert_center 模式），私钥不再重复存入 settings。
    const crt = await importCert(customCert.cert_pem.trim(), customCert.key_pem.trim())
    await saveSystemSettings({
      [SETTING_KEYS.panelSSLMode]: 'cert_center',
      [SETTING_KEYS.panelSSLCertID]: crt.id,
      [SETTING_KEYS.panelSSLEnabled]: true,
    })
    message.success(`自定义证书已导入证书中心并启用 HTTPS（${crt.domains.join('、') || crt.id}）`)
    customCert.cert_pem = ''
    customCert.key_pem = ''
    const bound = (certStatus.value?.panel_domain || '').trim()
    if (bound && window.location.hostname.toLowerCase() !== bound.toLowerCase()) {
      showMoveDialog(bound, { title: '证书已启用，请通过绑定域名访问', scheme: 'https' })
      return
    }
    await refreshStatus()
  } catch (e: any) {
    message.error(e?.message || '上传证书失败')
  } finally {
    uploading.value = false
  }
}

onMounted(loadData)
onActivated(loadData)
onDeactivated(() => {
  stopJobPoll()
  stopCoverProbe()
})
onUnmounted(() => {
  stopJobPoll()
  stopCoverProbe()
})
</script>

<template>
  <NCard :bordered="false" size="small">
    <template #header>
      <span style="font-size: 16px; font-weight: 700">
        <NIcon style="vertical-align: middle; margin-right: 6px"><LockClosedOutline /></NIcon>
        面板域名与证书
      </span>
    </template>
    <template #header-extra>
      <NButton size="small" quaternary :loading="loading" @click="loadData">
        <template #icon><NIcon><RefreshOutline /></NIcon></template>
        刷新
      </NButton>
    </template>

    <NSpin :show="loading">
      <NSpace vertical size="large">
        <!-- 0. 面板访问端口：保存即热切换，无需改 systemd unit / 重启 -->
        <div>
          <div class="section-title">
            <NIcon style="vertical-align: middle; margin-right: 6px"><ServerOutline /></NIcon>
            面板访问端口
          </div>

          <NSpace align="center" :size="8">
            <NInput
              v-model:value="portInput"
              style="width: 140px"
              placeholder="18789"
              :disabled="savingPort"
            />
            <NButton type="primary" :loading="savingPort" @click="switchPanelPort(false)">
              保存端口
            </NButton>
            <NButton quaternary :disabled="savingPort" @click="switchPanelPort(true)">
              跟随启动参数
            </NButton>
          </NSpace>
          <p class="muted tip-hint" style="margin: 8px 0 0">
            当前生效端口：<code>{{ certStatus?.panel_http_port || '未知' }}</code>。
            保存立即生效、无需重启；新端口需先在云安全组与本机防火墙放行，否则面板将无法访问。
            80/443 归应用反代容器独占，面板不能使用。
          </p>
        </div>

        <NDivider style="margin: 4px 0" />

        <!-- 1. 域名绑定：绑定即严格，只能通过域名访问 -->
        <div>
          <div class="section-title">
            <NIcon style="vertical-align: middle; margin-right: 6px"><GlobeOutline /></NIcon>
            1. 面板域名绑定
          </div>

          <div v-if="certStatus?.panel_domain" class="bound-row">
            <NTag type="success" size="medium">
              <template #icon><NIcon><CheckmarkCircleOutline /></NIcon></template>
              已绑定：{{ certStatus.panel_domain }}
            </NTag>
            <NButton size="small" type="error" ghost @click="unbindDomain">解绑</NButton>
          </div>
          <p v-if="certStatus?.panel_domain" class="muted tip-hint bound-tip">
            <template v-if="certStatus?.ip_access_grace">
              当前处于防锁死宽限态：尚未配置正式证书，保留字面 IP 访问；正式证书生效后将自动封锁直连 IP（未授权域名仍返回 403）。
            </template>
            <template v-else>
              仅可通过该域名访问（IP / 其他域名返回 403）。
            </template>
            <template v-if="panelEntryURL">面板地址：<code>{{ panelEntryURL }}</code>。</template>
            Agent 安装包地址使用该域名，内网请确保能解析。
          </p>
          <NAlert
            v-if="certStatus?.panel_domain && certStatus?.ip_access_grace"
            type="warning"
            :show-icon="true"
            size="small"
            style="margin-top: 10px"
          >
            已绑定域名但尚未启用正式证书：在下方完成证书签发或上传（如 Cloudflare 源站证书）前，直连 IP 仍可访问，且面板已开启临时自签 TLS 兜底以兼容 Cloudflare Full 模式。
          </NAlert>
          <div v-if="certStatus?.panel_domain" class="extra-domains-box">
            <div class="extra-domains-title">附加域名（CF 优选 / 别名）</div>
            <div v-if="(certStatus.panel_extra_domains?.length || 0) > 0" class="extra-domains-tags">
              <NTooltip
                v-for="ed in certStatus.panel_extra_domains"
                :key="ed"
                trigger="hover"
              >
                <template #trigger>
                  <NTag
                    size="small"
                    :type="coverageOf(ed)?.covered ? 'success' : 'warning'"
                    closable
                    :disabled="savingExtraDomains"
                    @close="removeExtraDomain(ed)"
                  >
                    {{ ed }} · {{ coverageOf(ed)?.covered ? '已覆盖' : '未覆盖（自签兜底）' }}
                  </NTag>
                </template>
                <template v-if="coverageOf(ed)?.covered">
                  证书已覆盖（{{ coverageOf(ed)?.issuer || '正式证书' }}，剩余 {{ coverageOf(ed)?.days_left }} 天）
                </template>
                <template v-else>
                  当前无正式证书覆盖该域名；访问时会使用临时自签证书兜底，可重新一键签发多域名证书或在证书中心为其签发独立证书（按 SNI 自动匹配）。
                </template>
              </NTooltip>
            </div>
            <NSpace style="width: 100%; margin-top: 6px" align="center">
              <NInput
                v-model:value="extraDomainInput"
                size="small"
                placeholder="附加域名，如 cf.example.com（多个用逗号分隔）"
                clearable
                style="width: 320px"
                @keyup.enter="addExtraDomains"
              />
              <NButton size="small" :loading="savingExtraDomains" @click="addExtraDomains">添加</NButton>
            </NSpace>
            <p class="muted tip-hint" style="margin: 6px 0 0">
              用于 Cloudflare 优选等备用域名访问面板；Agent 安装命令、Webhook 等对外回调仍以主域名为准。多域名 TLS 证书按 SNI 自动匹配。
            </p>
          </div>
          <NForm v-else-if="!certStatus?.panel_domain" class="bind-domain-form" label-placement="top" :show-feedback="false">
            <NFormItem label="主域名（绑定后正式证书生效即只允许通过已绑定域名访问）">
              <NSpace style="width: 100%">
                <NInput
                  v-model:value="domainInput"
                  placeholder="例如：panel.example.com"
                  clearable
                  style="flex: 1"
                />
                <NButton type="primary" :loading="bindingDomain" @click="bindDomain">绑定域名</NButton>
              </NSpace>
            </NFormItem>
            <NFormItem label="附加域名（可选，CF 优选 / 别名，多个用逗号分隔）">
              <NInput
                v-model:value="bindExtraDomainsInput"
                placeholder="例如：cf.example.com, backup.example.com"
                clearable
                @keyup.enter="bindDomain"
              />
            </NFormItem>
          </NForm>
          <NAlert
            v-if="!certStatus?.panel_domain && certCover?.covered && certCover?.usable"
            type="success"
            :show-icon="true"
            size="small"
            style="margin-top: 10px"
          >
            证书中心已有覆盖该域名的可用证书（{{ certCover.cert?.domains?.join('、') || domainInput.trim() }}），绑定时将自动关联并启用 HTTPS。
          </NAlert>
          <NAlert
            v-else-if="!certStatus?.panel_domain && isCFHTTPSOnlyPort(certStatus?.panel_http_port)"
            type="warning"
            :show-icon="true"
            size="small"
            style="margin-top: 10px"
          >
            当前面板端口（{{ certStatus?.panel_http_port }}）属于 Cloudflare 仅 HTTPS 端口。若域名已开启 CF 代理，建议在下方直接粘贴 Cloudflare 源站证书随域名原子绑定；留空绑定则会先以临时自签 TLS 兜底并保留 IP 访问以便后续配证书。
          </NAlert>
          <NCollapse v-if="!certStatus?.panel_domain" class="upload-cert-collapse" style="margin-top: 8px">
            <NCollapseItem title="绑定时同时上传证书（可选，如 Cloudflare 源站证书）" name="bind-cert">
              <NForm class="upload-cert-form" label-placement="top" autocomplete="off" :show-feedback="false">
                <NFormItem label="证书内容 (PEM)">
                  <NInput
                    v-model:value="bindCert.cert_pem"
                    type="textarea"
                    :rows="5"
                    :input-props="{ autocomplete: 'off' }"
                    placeholder="-----BEGIN CERTIFICATE-----&#10;...&#10;-----END CERTIFICATE-----"
                  />
                </NFormItem>
                <NFormItem label="私钥内容 (PEM)">
                  <NInput
                    v-model:value="bindCert.key_pem"
                    type="textarea"
                    :rows="4"
                    :input-props="{ autocomplete: 'off' }"
                    placeholder="-----BEGIN PRIVATE KEY-----&#10;...&#10;-----END PRIVATE KEY-----"
                  />
                </NFormItem>
              </NForm>
            </NCollapseItem>
          </NCollapse>
          <p class="muted tip-hint" style="margin: 8px 0 0">
            绑定后请用「域名:主端口」访问面板；更换域名会清除原证书绑定并关闭 HTTPS。
          </p>

          <NAlert type="warning" :show-icon="true" class="emergency-alert">
            <template #header>无法访问面板？</template>
            在服务器终端执行
            <code>watchman-server -reset-panel-domain -data /opt/watchman/data</code>
            解绑域名恢复 IP 访问，重启后生效。
          </NAlert>
        </div>

        <NDivider style="margin: 4px 0" />

        <!-- 2. 证书 -->
        <div>
          <div class="section-title">
            <NIcon style="vertical-align: middle; margin-right: 6px"><LockClosedOutline /></NIcon>
            2. 面板证书
          </div>

          <!-- 当前证书状态 -->
          <div v-if="certStatus?.active" class="cert-info-grid">
            <div class="info-row">
              <span class="label">生效状态：</span>
              <NTag type="success" size="small">
                <template #icon><NIcon><CheckmarkCircleOutline /></NIcon></template>
                HTTPS 正常运行中
              </NTag>
            </div>
            <div class="info-row">
              <span class="label">证书来源：</span>
              <span>{{ certStatus.source || '-' }}</span>
            </div>
            <div class="info-row">
              <span class="label">证书主题：</span>
              <span class="monospace-text">{{ certStatus.subject || '-' }}</span>
            </div>
            <div class="info-row">
              <span class="label">颁发者：</span>
              <span class="monospace-text">{{ certStatus.issuer || '-' }}</span>
            </div>
            <div class="info-row">
              <span class="label">关联域名 / IP：</span>
              <span>{{ certStatus.dns_names?.length ? certStatus.dns_names.join(', ') : '-' }}</span>
            </div>
            <div class="info-row">
              <span class="label">有效截止：</span>
              <span>
                {{ certStatus.not_after ? certStatus.not_after.slice(0, 10) : '-' }}
                <NTag
                  :type="certStatus.days_left > 15 ? 'info' : (certStatus.days_left > 0 ? 'warning' : 'error')"
                  size="small"
                  style="margin-left: 8px;"
                >
                  剩余 {{ certStatus.days_left }} 天
                </NTag>
              </span>
            </div>
          </div>
          <NAlert v-else type="warning" :show-icon="true" size="small" style="margin-bottom: 12px">
            {{
              certStatus?.error ||
              (certStatus?.fallback_tls
                ? '当前未配置正式 HTTPS 证书（面板支持 HTTP 明文访问，同时对 HTTPS 连接提供临时自签证书兜底；建议尽快签发或上传正式证书）。'
                : '当前未启用 HTTPS，面板以 HTTP 明文运行。')
            }}
          </NAlert>

          <!-- 一键签发 -->
          <div class="issue-block">
            <NAlert type="info" :show-icon="true" size="small" style="margin-bottom: 12px">
              {{ accountHint }} invalidContact 报错请检查账户邮箱是否为有效公网域名邮箱。
            </NAlert>
            <NSelect
              v-model:value="selectedAccountId"
              :options="accountOptions"
              clearable
              size="small"
              placeholder="ACME 账户：自动选择"
              style="width: 260px; margin-bottom: 12px"
            />
            <template v-if="certStatus?.panel_domain">
              <NSpace align="center" style="width: 100%">
                <NButton
                  type="primary"
                  :loading="job?.status === 'running'"
                  @click="startIssue('domain')"
                >
                  <template #icon><NIcon><ShieldCheckmarkOutline /></NIcon></template>
                  为绑定域名申请免费证书
                </NButton>
                <NRadioGroup v-model:value="panelChallenge" size="small">
                  <NSpace :size="8">
                    <NRadio value="">自动</NRadio>
                    <NRadio value="http-01">HTTP-01</NRadio>
                    <NRadio value="dns-01">DNS-01</NRadio>
                    <NRadio value="dns-01-manual">手动解析</NRadio>
                  </NSpace>
                </NRadioGroup>
              </NSpace>
              <p class="muted tip-hint" style="margin: 8px 0 0">
                签发成功后自动绑定并启用 HTTPS。
                <template v-if="(certStatus?.panel_extra_domains?.length || 0) > 0">
                  当前配置了附加域名，将合并签发覆盖全部 {{ certStatus?.panel_domains?.length || 1 }} 个域名的多 SAN 证书（也可在证书中心为各域名单独签发，访问时按 SNI 自动匹配）。
                </template>
                自动模式优先 HTTP-01（需 :80 可被 CA 访问），失败回退 DNS-01（需启用 dns-mng）；「手动解析」需自行添加 TXT 记录。
              </p>
            </template>
            <template v-else>
              <NSpace align="center" style="width: 100%">
                <NInput
                  v-model:value="ipInput"
                  placeholder="公网 IP，留空自动检测"
                  clearable
                  style="max-width: 280px"
                  :loading="ipDetecting"
                />
                <NButton
                  type="primary"
                  :loading="job?.status === 'running'"
                  @click="startIssue('ip')"
                >
                  <template #icon><NIcon><ShieldCheckmarkOutline /></NIcon></template>
                  为 IP 申请免费证书
                </NButton>
                <NButton text size="small" @click="detectIP(true)" :loading="ipDetecting">重新检测 IP</NButton>
              </NSpace>
              <p class="muted tip-hint" style="margin: 8px 0 0">
                HTTP-01 验证，签发期间需临时开放 :80；成功后自动绑定并启用 HTTPS，证书有效期较短、自动续期。
              </p>
            </template>

            <NAlert
              v-if="job?.status === 'awaiting_dns'"
              type="warning"
              :show-icon="true"
              size="small"
              style="margin-top: 12px"
            >
              <template #header>请手动添加以下 TXT 解析记录</template>
              <div
                v-for="rec in job.dns_records || []"
                :key="`${rec.host}:${rec.value}`"
                class="dns-rec-block"
              >
                <div class="dns-rec-line">
                  <span class="label">标识符</span>
                  <NTag size="small" bordered>{{ rec.domain }}</NTag>
                </div>
                <div class="dns-rec-line">
                  <span class="label">记录类型</span>
                  <NTag size="small" type="info" bordered>TXT</NTag>
                </div>
                <div class="dns-rec-line">
                  <span class="label">主机记录</span>
                  <code class="mono">{{ rec.host }}</code>
                  <NButton size="tiny" @click="copyText(rec.host, '主机记录')">复制</NButton>
                </div>
                <div class="dns-rec-line">
                  <span class="label">记录值</span>
                  <code class="mono">{{ rec.value }}</code>
                  <NButton size="tiny" @click="copyText(rec.value, '记录值')">复制</NButton>
                </div>
              </div>
              <p class="muted tip-hint" style="margin: 8px 0">
                到 DNS 服务商添加以上记录，解析生效后点击下方按钮通知 CA 验证；任务保留 2 小时，超时需重新发起。
              </p>
              <NButton type="primary" size="small" :loading="confirming" @click="confirmJob">
                <template #icon><NIcon><ShieldCheckmarkOutline /></NIcon></template>
                我已完成解析，开始验证
              </NButton>
              <NPopconfirm @positive-click="cancelJob">
                <template #trigger>
                  <NButton size="small" :disabled="cancelling" style="margin-left: 8px">取消任务</NButton>
                </template>
                取消后 CA 侧订单将过期，已添加的 TXT 记录需自行删除。
              </NPopconfirm>
            </NAlert>

            <NAlert
              v-if="job?.status === 'running'"
              type="info"
              :show-icon="true"
              size="small"
              style="margin-top: 12px"
            >
              正在为 {{ job.target }} 签发证书（{{ challengeLabel(job) }}），请稍候……
            </NAlert>

            <NAlert
              v-if="job?.status === 'error'"
              type="error"
              :show-icon="true"
              size="small"
              style="margin-top: 12px"
            >
              {{ job.error }}
              <template v-if="job.terminal">该订单已失败，不可重试，请重新发起。</template>
              <NButton
                v-if="job.challenge === 'dns-01-manual' && !job.terminal"
                size="small"
                type="primary"
                ghost
                :loading="confirming"
                style="margin-left: 8px"
                @click="confirmJob"
              >
                检查解析后重新验证
              </NButton>
            </NAlert>
          </div>

          <NDivider dashed style="margin: 16px 0" />

          <!-- 开关 -->
          <NForm label-placement="top" :show-feedback="false">
            <NFormItem label="启用面板 HTTPS" class="switch-item">
              <NSpace align="center" size="small">
                <NSwitch
                  :value="!!certStatus?.ssl_enabled"
                  @update:value="setSSLEnabled"
                />
                <span class="switch-label">
                  {{ certStatus?.ssl_enabled ? '已启用' : '未启用（仅 HTTP）' }}
                </span>
              </NSpace>
            </NFormItem>
            <NFormItem label="强制 HTTPS 访问" class="switch-item">
              <NSpace align="center" size="small">
                <NSwitch
                  :value="!!certStatus?.force_https"
                  :disabled="!certStatus?.ssl_enabled"
                  @update:value="setForceHTTPS"
                />
                <span class="switch-label">
                  {{ certStatus?.force_https ? '已开启（HTTP 自动跳转到 HTTPS）' : '未开启' }}
                </span>
              </NSpace>
            </NFormItem>
          </NForm>
          <p class="muted tip-hint" style="margin: 8px 0 0; font-size: 12px">
            启用后主端口提供 HTTPS（需已绑定域名并签发证书）。
          </p>

          <!-- 上传已有证书 -->
          <NCollapse class="upload-cert-collapse" style="margin-top: 8px">
            <NCollapseItem title="上传已有证书（自动进入证书中心）" name="upload">
              <NForm class="upload-cert-form" label-placement="top" autocomplete="off" :show-feedback="false">
                <NFormItem label="证书内容 (PEM)">
                  <NInput
                    v-model:value="customCert.cert_pem"
                    type="textarea"
                    :rows="6"
                    :input-props="{ autocomplete: 'off' }"
                    placeholder="-----BEGIN CERTIFICATE-----&#10;...&#10;-----END CERTIFICATE-----"
                  />
                </NFormItem>
                <NFormItem label="私钥内容 (PEM)">
                  <NInput
                    v-model:value="customCert.key_pem"
                    type="textarea"
                    :rows="5"
                    :input-props="{ autocomplete: 'off' }"
                    placeholder="-----BEGIN PRIVATE KEY-----&#10;...&#10;-----END PRIVATE KEY-----"
                  />
                </NFormItem>
                <NFormItem :show-label="false">
                  <NButton type="primary" :loading="uploading" @click="uploadCustomCert">
                    保存并启用 HTTPS
                  </NButton>
                </NFormItem>
              </NForm>
            </NCollapseItem>
          </NCollapse>

          <NAlert type="warning" :show-icon="true" class="emergency-alert">
            <template #header>HTTPS 无法访问？</template>
            在服务器终端执行
            <code>watchman-server -reset-panel-ssl -data /opt/watchman/data</code>
            关闭面板 SSL 恢复 HTTP 访问，重启后生效。
          </NAlert>
        </div>
      </NSpace>
    </NSpin>
  </NCard>
</template>

<style scoped lang="scss">
.muted {
  color: var(--text-secondary);
  font-size: 13px;
}

.section-title {
  display: flex;
  align-items: center;
  font-size: 14px;
  font-weight: 700;
  color: var(--text-primary);
  margin-bottom: 12px;
}

.bound-row {
  display: flex;
  align-items: center;
  gap: 12px;
  flex-wrap: wrap;
  margin-bottom: 4px;
}

/* 绑定说明段落：普通块级段落，不再作为 .bound-row 的 flex 子项，
   避免多行说明在 flex 行内被挤压、截断，只按常规折行完整展示。 */
.bound-tip {
  margin: 8px 0 0;
}

.switch-item {
  margin-bottom: 12px;
}

/* 上传已有证书表单：NForm 关闭 feedback 后 naive 不再给 item 间距，
   这里显式补齐 label 与控件、控件与下一项、按钮与控件之间的留白。 */
.upload-cert-collapse {
  :deep(.n-collapse-item__content-inner) {
    padding: 16px 0 8px;
  }
}

.upload-cert-form,
.bind-domain-form {
  :deep(.n-form-item) {
    margin-bottom: 14px;
  }

  /* 最后一项是提交按钮或末行输入，去掉尾部多余间距 */
  :deep(.n-form-item:last-child) {
    margin-top: 2px;
    margin-bottom: 0;
  }

  :deep(.n-form-item-label) {
    padding-bottom: 8px;
  }
}

.switch-label {
  font-size: 13px;
  color: var(--text-color-2);
}

.emergency-alert {
  margin-top: 16px;
  font-size: 13px;

  code {
    display: inline-block;
    padding: 2px 6px;
    margin: 2px 4px;
    background: rgba(0, 0, 0, 0.06);
    border-radius: 4px;
    font-family: monospace;
    font-size: 12px;
    color: var(--primary-color, #18a058);
  }
}

.issue-block {
  margin-top: 12px;
}

.dns-rec-block {
  margin-top: 10px;
  padding: 10px 12px;
  background: rgba(0, 0, 0, 0.03);
  border-radius: 6px;

  .dns-rec-line {
    display: flex;
    align-items: center;
    gap: 8px;
    margin-bottom: 6px;

    &:last-child {
      margin-bottom: 0;
    }

    .label {
      flex-shrink: 0;
      width: 56px;
      font-size: 12px;
      color: var(--text-color-3);
    }

    .mono {
      flex: 1;
      min-width: 0;
      font-family: monospace;
      font-size: 12px;
      word-break: break-all;
    }
  }
}

.cert-info-grid {
  display: flex;
  flex-direction: column;
  gap: 8px;
  font-size: 13px;
  background: var(--n-color-embedded, rgba(0, 0, 0, 0.02));
  padding: 12px 16px;
  border-radius: 6px;
  margin-bottom: 12px;

  .info-row {
    display: flex;
    align-items: baseline;
    gap: 8px;

    .label {
      color: var(--text-color-3);
      min-width: 110px;
      flex-shrink: 0;
    }
  }
}

.monospace-text {
  font-family: monospace;
  font-size: 12px;
}

.extra-domains-box {
  margin-top: 12px;
  padding-top: 10px;
  border-top: 1px dashed var(--n-border-color, rgba(128, 128, 128, 0.2));

  .extra-domains-title {
    font-size: 13px;
    font-weight: 500;
    color: var(--text-color-2);
    margin-bottom: 6px;
  }

  .extra-domains-tags {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
  }
}
</style>
