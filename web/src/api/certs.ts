import { http, unwrap } from './http'
import type { DomainBinding } from './apps'

export interface CertHubConfig {
  enabled: boolean
  base_url: string
  username: string
  password: string
  updated_at?: string
}

export interface ACMEPreset {
  id: string
  name: string
  directory_url: string
  requires_eab: boolean
  /** CA rejects newAccount without a contact address (GTS) */
  requires_contact?: boolean
  description: string
}

export interface ACMEAccount {
  id: string
  name: string
  provider_id: string
  directory_url: string
  email: string
  eab_key_id?: string
  eab_hmac_key?: string
  is_default: boolean
  created_at: string
}

export interface Certificate {
  id: string
  status?: 'pending' | 'issued' | 'failed' | string
  account_id?: string
  // 签发/续期首选验证方式（auto/http-01/dns-01；手动 DNS-01 仅当次有效，不存）
  challenge?: ChallengeMode
  domains: string[]
  not_before: string
  not_after: string
  issuer?: string
  auto_renew: boolean
  created_at: string
  renewing?: boolean
  last_error?: string
  last_log_at?: string
  // 管理员备注（≤200 字，仅元信息；经 PUT /certs/:id/remark 编辑）
  remark?: string
  // 列表由服务端派生（与详情端点同源），前端不再自行推断：
  // 申请方式 / 签发所用 ACME 账户名
  source?: 'acme' | 'manual_dns01' | 'manual_upload'
  account_name?: string
}

// 详情弹窗的扩展视图：服务端对存储的证书链现场解析 leaf 得到的 X.509
// 元数据 + 用途反查。chain_pem 仅为公钥证书链；私钥不随本响应下发，
// 明文查看走 getCertKey 显式端点。
export interface CertDetail extends Certificate {
  source: 'acme' | 'manual_dns01' | 'manual_upload'
  account_name?: string
  subject_cn?: string
  serial_number?: string
  sha256_fingerprint?: string
  public_key_algorithm?: string // 如 "RSA 2048" / "ECDSA P-256"
  signature_algorithm?: string
  chain_length?: number
  valid_now?: boolean
  not_yet_valid?: boolean
  days_remaining?: number
  auto_renew_days?: number
  panel_bound?: boolean
  panel_fallback?: boolean
  used_by_apps?: { id: string; name: string; domain: string }[]
  chain_pem?: string
  parse_error?: string
}

export function getCertConfig() {
  return unwrap<{ data: CertHubConfig }>(http.get('/certs/config')).then((r) => r.data)
}

export function updateCertConfig(cfg: CertHubConfig) {
  return unwrap<{ data: CertHubConfig }>(http.put('/certs/config', cfg)).then((r) => r.data)
}

export function listPresets() {
  return unwrap<{ data: ACMEPreset[] }>(http.get('/certs/presets')).then((r) => r.data)
}

export function listACMEAccounts() {
  return unwrap<{ data: ACMEAccount[] }>(http.get('/certs/accounts')).then((r) => r.data)
}

export function createACMEAccount(req: Partial<ACMEAccount>) {
  return unwrap<{ data: ACMEAccount }>(http.post('/certs/accounts', req)).then((r) => r.data)
}

export function updateACMEAccount(id: string, req: Partial<ACMEAccount>) {
  return unwrap<{ data: ACMEAccount }>(http.put(`/certs/accounts/${id}`, req)).then((r) => r.data)
}

export function deleteACMEAccount(id: string) {
  return unwrap<{ ok: boolean }>(http.delete(`/certs/accounts/${id}`))
}

// 查看机构账户已保存的 EAB HMAC Key 明文（账户弹窗眼睛按钮按需调用）：常规响应
// 一律只返回掩码，这里是唯一显式入口——adminOnly + 高危审计
// （cert_account_key_reveal），与证书私钥 / AI API Key 明文查看同惯例；用 POST
// 以确保命中审计中间件（其跳过 GET 请求）。
export function getACMEAccountKey(id: string) {
  return unwrap<{ data: { eab_hmac_key: string } }>(http.post(`/certs/accounts/${id}/key`)).then(
    (r) => r.data.eab_hmac_key,
  )
}

export function listCerts() {
  return unwrap<{ data: Certificate[] }>(http.get('/certs')).then((r) => r.data)
}

// 覆盖探测（只读，登录即可）：该域名是否已有证书覆盖。服务端走
// hub.FindByDomain 的同源匹配规则（精确 SAN 或通配符），与反代绑定时的
// 证书解析完全一致——创建页输入域名实时预检、签发流程轮询终态判定都用
// 它，预检与最终绑定永不出现规则分叉。非法/空域名返回 400。
export interface CertCover {
  covered: boolean
  // usable=false 表示存在覆盖该域名的证书但当前不可用（过期/未生效/缺私钥），
  // reason 给出不可用原因；covered=false 表示完全没有覆盖证书。
  usable?: boolean
  reason?: string
  cert?: Certificate
}

export function getCertCover(domain: string) {
  return unwrap<{ data: CertCover }>(
    http.get('/certs/cover', { params: { domain } }),
  ).then((r) => r.data)
}

export function getCertDetail(id: string) {
  return unwrap<{ data: CertDetail }>(http.get(`/certs/${id}/detail`)).then((r) => r.data)
}

// 查看证书私钥明文（详情弹窗「私钥」区）：常规响应一律不出私钥，这里是唯一显式
// 入口——adminOnly + 高危审计（cert_key_reveal），与 AI API Key 明文查看同惯例；
// 用 POST 以确保命中审计中间件（其跳过 GET 请求）。
export function getCertKey(id: string) {
  return unwrap<{ data: { key_pem: string } }>(http.post(`/certs/${id}/key`)).then(
    (r) => r.data.key_pem,
  )
}

// 下载证书公钥链（服务端提供 <主域名>.crt 文件名，仅公钥链、私钥永不外发）。
// 浏览器直接导航下载：JWT 走 ?token= 查询参数（与审计导出 / 备份下载同惯例，
// 鉴权中间件对无法带 header 的导航类请求提供查询参数回退）。
export function certDownloadUrl(id: string): string {
  const base = import.meta.env.VITE_API_BASE || '/api/v1'
  const token = localStorage.getItem('watchman_token') || ''
  const tokParam = token ? `?token=${encodeURIComponent(token)}` : ''
  return `${base}/certs/${id}/download${tokParam}`
}

// challenge: ''（自动）| 'http-01' | 'dns-01' | 'dns-01-manual'（手动添加 DNS TXT 解析）。
export type ChallengeMode = '' | 'http-01' | 'dns-01' | 'dns-01-manual'

export interface IssueTask {
  id: string
  cert_id?: string
  domains: string[]
  account_id?: string
  challenge?: string
  status: 'running' | 'success' | 'failed'
  error?: string
  log?: string
  created_at: string
  updated_at: string
}

export interface CertLog {
  id: string
  running: boolean
  status?: 'running' | 'success' | 'failed' | ''
  error?: string
  log: string
  updated_at: string
}

// proxyHostId：域名流量落地的服务主机（local = 应用主机，gateway = 网关主机）。
// 提供时，http-01 签发会在该主机临时下发 ACME 转发 vhost（挑战请求回转发到控制端），
// 让 CA 能通过域名真实指向的主机完成验证——不提供则 http-01 仅在控制端本地监听 80。
export function issueCert(
  domains: string[],
  accountId?: string,
  challenge?: ChallengeMode,
  proxyHostId?: string,
) {
  return unwrap<{ ok: boolean; task_id?: string; cert_id?: string; data?: IssueTask; message: string }>(
    http.post('/certs/issue', {
      domains,
      account_id: accountId,
      challenge: challenge || undefined,
      proxy_host_id: proxyHostId || undefined,
    }),
  )
}

export interface MergeCertsRequest {
  source_cert_ids: string[]
  account_id?: string
  challenge?: ChallengeMode
  remark?: string
}

export interface MergeCertsResponse {
  ok: boolean
  task_id: string
  cert_id: string
  domains: string[]
  source_cert_ids: string[]
  affected_apps?: string[]
  warnings?: string[]
  data: IssueTask
  message: string
}

export function mergeCerts(req: MergeCertsRequest) {
  return unwrap<MergeCertsResponse>(http.post('/certs/merge', req))
}

export function getCertLog(id: string) {
  return unwrap<{ data: CertLog }>(http.get(`/certs/${id}/log`)).then((r) => r.data)
}

export function listIssueTasks() {
  return unwrap<{ data: IssueTask[] }>(http.get('/certs/tasks')).then((r) => r.data)
}

export function getIssueTask(taskId: string) {
  return unwrap<{ data: IssueTask }>(http.get(`/certs/tasks/${taskId}`)).then((r) => r.data)
}

// ---- 手动 DNS-01（管理员手动添加 TXT 解析） ----

export interface DNSRecord {
  domain: string // 标识符，如 example.com 或 *.example.com
  host: string // _acme-challenge.example.com
  type: string // 'TXT'
  value: string // TXT 记录值
}

export interface ManualDNSOrder {
  id: string
  account_id: string
  identifiers: string[]
  records: DNSRecord[]
  status: 'awaiting_dns' | 'verifying' | 'done' | 'error'
  cert_id?: string
  error?: string
  // terminal=true 表示 CA 已终态判定失败，该订单不可重试，需重新发起
  terminal?: boolean
  created_at: string
  expires_at: string
}

// 发起手动 DNS-01 签发：服务端创建 ACME 订单并返回待添加的 TXT 记录，
// 管理员在 DNS 服务商添加解析后调用 confirmManualDNSOrder 触发 CA 验证。
export function startManualDNSIssue(domains: string[], accountId?: string) {
  return unwrap<{ data: ManualDNSOrder }>(
    http.post('/certs/issue', { domains, account_id: accountId, challenge: 'dns-01-manual' }),
  ).then((r) => r.data)
}

export function getManualDNSOrder(id: string) {
  return unwrap<{ data: ManualDNSOrder }>(http.get(`/certs/manual/${id}`)).then((r) => r.data)
}

// 确认已完成 DNS 解析，通知 CA 开始验证（异步，轮询 getManualDNSOrder 看结果）。
export function confirmManualDNSOrder(id: string) {
  return unwrap<{ ok: boolean; message: string }>(http.post(`/certs/manual/${id}/confirm`))
}

// 取消待处理的手动 DNS-01 订单（CA 侧订单自然过期；已添加的 TXT 记录需自行到 DNS 服务商删除）。
export function cancelManualDNSOrder(id: string) {
  return unwrap<{ ok: boolean; message: string }>(http.delete(`/certs/manual/${id}`))
}

export function renewCert(id: string) {
  return unwrap<{ ok: boolean; message: string }>(http.post(`/certs/${id}/renew`))
}

// 按新配置重新签发已有证书（同一条记录、同一批绑定）：账户、域名、
// 验证方式任一改动都走这里。手动 DNS-01 时返回 order（两阶段）；
// 其他验证方式返回 task_id（异步签发，轮询证书 renewing 状态看终态）。
export function reissueCert(
  id: string,
  domains: string[],
  accountId?: string,
  challenge?: ChallengeMode,
) {
  return unwrap<{ ok: boolean; task_id?: string; cert_id?: string; order?: ManualDNSOrder; message: string }>(
    http.post(`/certs/${id}/reissue`, { domains, account_id: accountId, challenge: challenge || undefined }),
  )
}

// 编辑证书管理员备注（≤200 字，仅元信息，不影响证书本身；adminOnly + 审计）。
export function updateCertRemark(id: string, remark: string) {
  return unwrap<{ data: Certificate }>(http.put(`/certs/${id}/remark`, { remark })).then(
    (r) => r.data,
  )
}

// 上传已有证书（其他渠道申请的 PEM 证书+私钥）：导入证书中心，
// 进入已签发证书列表，可用于应用代理或面板绑定。私钥不经接口回显。
export function importCert(certPEM: string, keyPEM: string) {
  return unwrap<{ data: Certificate }>(
    http.post('/certs/import', { cert_pem: certPEM, key_pem: keyPEM }),
  ).then((r) => r.data)
}

export function deleteCert(id: string, force = false) {
  return unwrap<{ ok: boolean }>(http.delete(`/certs/${id}${force ? '?force=true' : ''}`))
}

// 绑定不再强制要求证书：https=false 的域名只走 80；https 开启但暂无可用证书
// 时，服务端先把域名以 HTTP 绑定生效，并把缺失证书放进 proxy_pending，由后端
// 后台签发（成功后自动升级到 443）。管理员显式 auto_issue 时才会启动签发。
export interface ProxyBindDomain {
  domain: string
  cert_id?: string
  // true/缺省 = 希望启用 HTTPS；false = 仅 HTTP 访问，不匹配也不签发证书。
  https?: boolean
  // true = 该域名 80 端口 301 跳转 https；缺省/false = 80 直接提供明文访问。
  // 域名没有证书时忽略（没有可跳转的 https 端点）。
  force_https?: boolean
}

// 待生效的后台绑定（域名已按 HTTP 生效，证书签发成功后自动升级 HTTPS）。
export interface ProxyPendingDomain {
  domain: string
  cert_id?: string
  https?: boolean
  force_https?: boolean
}

export interface ProxyPending {
  domains: ProxyPendingDomain[]
  mode: string
  gateway_host_id?: string
  upstream?: string
  account_id?: string
  challenge?: string
  merge_cert_id?: string
  separate_certs?: boolean
  task_id?: string
  task_ids?: string[]
  status: 'issuing' | 'failed'
  error?: string
  created_at: string
  updated_at?: string
  serving_host_id?: string
}

export interface ProxyBindRequest {
  domains?: ProxyBindDomain[]
  domain?: string
  cert_id?: string
  mode: 'local' | 'gateway'
  gateway_host_id?: string
  upstream?: string
  websocket?: boolean
  // 仅管理员：缺失证书交给后端后台签发（立即返回，不阻塞绑定）。
  auto_issue?: boolean
  account_id?: string
  challenge?: string
  merge_cert_id?: string
  separate_certs?: boolean
}

export function bindProxy(appId: string, req: ProxyBindRequest) {
  return unwrap<{
    ok: boolean
    domains?: DomainBinding[]
    domain?: string
    mode: string
    upstream: string
    warnings?: string[]
    // 绑定已生效但证书在后台签发时返回。
    pending?: ProxyPending
    missing_domains?: string[]
    message?: string
  }>(http.put(`/apps/${appId}/proxy`, req))
}

export function unbindProxy(appId: string) {
  return unwrap<{ ok: boolean; warnings?: string[] }>(http.delete(`/apps/${appId}/proxy`))
}

// ---- 面板一键证书签发 ----

export interface PanelCertJob {
  id: string
  mode: 'domain' | 'ip'
  target: string
  challenge?: ChallengeMode
  status: 'running' | 'awaiting_dns' | 'done' | 'error'
  cert_id?: string
  error?: string
  account_id?: string
  pending_id?: string
  dns_records?: DNSRecord[]
  // terminal=true 表示 CA 已终态判定失败，不可重试，需重新发起
  terminal?: boolean
  created_at: string
}

// 启动面板证书签发任务（异步）：mode=domain 为绑定域名签发（HTTP-01 优先，
// 未接入 80 端口时回退到 DNS-01，需配置 dns-mng；通配符仅支持 DNS-01），
// mode=ip 为公网 IP 签发免费证书（HTTP-01，需临时开放 80 端口）。
// challenge 可显式指定验证方式：'' 自动 | 'http-01' | 'dns-01' | 'dns-01-manual'。
// 手动 DNS-01 时任务状态为 awaiting_dns 并返回 dns_records，管理员添加解析后
// 调用 confirmPanelCertIssue 触发验证。
export function issuePanelCert(mode: 'domain' | 'ip', ip?: string, challenge?: ChallengeMode, accountId?: string) {
  return unwrap<{ data: PanelCertJob; message?: string }>(
    http.post('/system/panel-cert/issue', { mode, ip, challenge: challenge || undefined, account_id: accountId || undefined }),
  )
}

// 确认面板手动 DNS-01 任务：已添加 TXT 解析后通知 CA 开始验证（异步）。
export function confirmPanelCertIssue(jobId: string) {
  return unwrap<{ data: PanelCertJob; message?: string }>(
    http.post(`/system/panel-cert/issue/${jobId}/confirm`),
  )
}

// 取消面板手动 DNS-01 任务（同时取消证书中心的待处理订单）。
export function cancelPanelCertIssue(jobId: string) {
  return unwrap<{ ok: boolean; message: string }>(
    http.delete(`/system/panel-cert/issue/${jobId}`),
  )
}

export function getPanelCertJob(jobId: string) {
  return unwrap<{ data: PanelCertJob }>(http.get(`/system/panel-cert/issue/${jobId}`)).then(
    (r) => r.data,
  )
}

// 检测服务器公网出口 IP（用于 IP 证书签发）。
export function detectPublicIP() {
  return unwrap<{ data: { ip: string } }>(http.get('/system/panel-cert/public-ip')).then(
    (r) => r.data.ip,
  )
}
