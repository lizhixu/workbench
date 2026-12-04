import { http, unwrap } from './http'
import type { BatchExecResult, EnrollResponse, HealthResponse, Host, HostBillingConfig, ListResponse, ProbeReading, SessionRecord } from './types'
import type { FirewallStatus } from '../components/host/sysinfo-types'

export function listHosts() {
  return unwrap<ListResponse<Host>>(http.get('/hosts'))
}

export function getHost(id: string) {
  return unwrap<{ data: Host }>(http.get(`/hosts/${id}`)).then((r) => r.data)
}

export function enroll() {
  return unwrap<EnrollResponse>(http.post('/hosts/enroll'))
}

/** Build the one-line agent install command for Linux (bash) or Windows (PowerShell). */
export function buildInstallCommand(baseUrl: string, osType: 'linux' | 'windows', token: string): string {
  const cleanBase = baseUrl.replace(/\/+$/, '')
  if (osType === 'windows') {
    return `irm '${cleanBase}/install?os_type=windows&token=${token}' | iex`
  }
  return `curl -kfsSL '${cleanBase}/install?token=${token}' | sudo bash`
}

export function health() {
  return unwrap<HealthResponse>(http.get('/system/health'))
}

export function deleteHost(id: string, uninstallAgent = false) {
  return unwrap<{ ok: boolean; uninstalled?: boolean; warning?: string }>(
    http.delete(`/hosts/${id}`, { params: { uninstall_agent: uninstallAgent } }),
  )
}

export function setHostGroup(id: string, groups: string[]) {
  return unwrap<{ ok: boolean }>(http.put(`/hosts/${id}/group`, { groups }))
}

export function setHostTags(id: string, tags: string[]) {
  return unwrap<{ ok: boolean }>(http.put(`/hosts/${id}/tags`, { tags }))
}

export function updateHostBilling(id: string, billing: HostBillingConfig) {
  return unwrap<{ ok: boolean }>(http.put(`/hosts/${id}/billing`, billing))
}

// One-time manual correction of the host's monthly traffic totals.
// rxGB/txGB are binary GB (1 GB = 1024^3 B), the same unit the panel
// displays. The agent must be online; an offline agent gets a 503.
export function correctHostTraffic(id: string, rxGB: number, txGB: number) {
  return unwrap<{ ok: boolean; month_rx: number; month_tx: number }>(
    http.post(`/hosts/${id}/traffic/correct`, { rx_gb: rxGB, tx_gb: txGB }),
  )
}

// ---- Terminal ----
export interface TerminalSession {
  session_id: string
  ws_url: string
}

export function openTerminal(hostId: string, shell = '') {
  // Pass the current JWT as ws_token so the server echoes it back in ws_url;
  // the WS gateway requires ?token=<jwt> for authentication.
  const token = localStorage.getItem('watchman_token') || ''
  return unwrap<TerminalSession>(
    http.post(`/hosts/${hostId}/terminals`, shell ? { shell } : null, {
      params: token ? { ws_token: token } : {},
    }),
  )
}

export interface ShareTerminalResponse {
  share_token: string
  share_code: string
  session_id: string
  mode: 'view' | 'control'
  expires_at: string
}

export function shareTerminal(hostId: string, sid: string, data: { expire_minutes?: number; mode?: 'view' | 'control' } = {}) {
  return unwrap<ShareTerminalResponse>(http.post(`/hosts/${hostId}/terminals/${sid}/share`, data))
}

export interface ShareInfoResponse {
  session_id: string
  host_id: string
  hostname: string
  mode: 'view' | 'control'
  expires_at: string
}

export function getShareInfo(token: string) {
  return unwrap<ShareInfoResponse>(http.get(`/terminals/share/${token}`))
}

// ---- Files ----
export function fileList(hostId: string, path: string) {
  return unwrap<{ data: any[] }>(http.get(`/hosts/${hostId}/files`, { params: { path } })).then((r) => r.data)
}

export function fileStat(hostId: string, path: string) {
  return unwrap<{ data: any }>(http.get(`/hosts/${hostId}/files/stat`, { params: { path } })).then((r) => r.data)
}

export function fileMkdir(hostId: string, path: string) {
  return unwrap<{ ok: boolean }>(http.post(`/hosts/${hostId}/files/mkdir`, { path }))
}

export function fileMove(hostId: string, path: string, destPath: string) {
  return unwrap<{ ok: boolean }>(http.post(`/hosts/${hostId}/files/move`, { path, dest_path: destPath }))
}

export function fileCopy(hostId: string, path: string, destPath: string) {
  return unwrap<{ ok: boolean }>(http.post(`/hosts/${hostId}/files/copy`, { path, dest_path: destPath }))
}

export function fileRemove(hostId: string, path: string) {
  return unwrap<{ ok: boolean }>(http.delete(`/hosts/${hostId}/files`, { params: { path } }))
}

export function fileChmod(hostId: string, path: string, mode: number) {
  return unwrap<{ ok: boolean }>(http.post(`/hosts/${hostId}/files/chmod`, { path, mode }))
}

// fileCompress archives path as <name>.tar.gz next to the source and returns
// the archive path and size. The server waits up to 120s, so the HTTP
// timeout is aligned a little above it.
export function fileCompress(hostId: string, path: string) {
  return unwrap<{ data: { archive: string; size: number } }>(
    http.post(`/hosts/${hostId}/files/compress`, { path }, { timeout: 150000 }),
  ).then((r) => r.data)
}

export function fileDownloadUrl(hostId: string, path: string) {
  const token = localStorage.getItem('watchman_token') || ''
  const tokParam = token ? `&token=${encodeURIComponent(token)}` : ''
  return `/api/v1/hosts/${hostId}/files/download?path=${encodeURIComponent(path)}${tokParam}`
}

export async function fileUpload(hostId: string, path: string, file: File) {
  const resp = await http.post(`/hosts/${hostId}/files/upload?path=${encodeURIComponent(path)}`, file, {
    headers: { 'Content-Type': 'application/octet-stream' },
  })
  return resp.data
}

// fileReadText fetches a file as UTF-8 text for the preview/edit panel. Large
// files are rejected client-side by the caller after a fileStat size check.
export async function fileReadText(hostId: string, path: string) {
  const resp = await http.get(`/hosts/${hostId}/files/download`, {
    params: { path },
    responseType: 'text',
    transformResponse: [(d) => d],
    timeout: 60000,
  })
  return typeof resp.data === 'string' ? resp.data : String(resp.data ?? '')
}

// fileReadHead fetches the first `length` bytes of a file (default 8KB) for
// text/binary sniffing, so the editor can decide by content — not by
// filename — whether the file is safe to open as text.
export async function fileReadHead(hostId: string, path: string, length = 8192): Promise<Uint8Array> {
  const resp = await http.get(`/hosts/${hostId}/files/content`, {
    params: { path, offset: 0, length },
    responseType: 'arraybuffer',
    timeout: 30000,
  })
  return new Uint8Array(resp.data as ArrayBuffer)
}

// fileWriteText saves edited text back to the host, reusing the chunked upload
// endpoint so no separate write path is needed.
export async function fileWriteText(hostId: string, path: string, content: string) {
  const resp = await http.post(
    `/hosts/${hostId}/files/upload?path=${encodeURIComponent(path)}`,
    new Blob([content], { type: 'application/octet-stream' }),
    { headers: { 'Content-Type': 'application/octet-stream' }, timeout: 60000 },
  )
  return resp.data
}

// ---- Exec ----
export function execCommand(hostId: string, command: string, shell = '', timeoutSec = 60, isScript = false, confirmRisk = false) {
  // The default axios timeout (15s) is far shorter than a long-running command
  // (a Docker install pulls packages for minutes). Align the HTTP timeout with
  // the requested server-side exec timeout, plus headroom for round-trip, so
  // the browser doesn't abort a command the agent is still running. The floor
  // covers the server's own default window (120s + 30s) for an omitted
  // timeout_sec: 60s would abort the page before the server answers.
  const httpTimeout = Math.max(timeoutSec + 30, 150) * 1000
  const headers = confirmRisk ? { 'X-Confirm-Risk': 'true' } : undefined
  return unwrap<any>(http.post(`/hosts/${hostId}/exec`, {
    command,
    shell,
    timeout_sec: timeoutSec,
    is_script: isScript,
  }, { timeout: httpTimeout, headers }))
}

export function batchExec(hostIds: string[], command: string, shell = '', timeoutSec = 60, confirmRisk = false) {
// The server holds this request for the whole batch and only answers after
  // the slowest host (timeout_sec + 30s, or its own 120s default when
  // timeout_sec is omitted). The global 15s axios timeout would abort the
  // request in the browser while the command keeps running, so size it exactly
  // like the single-host exec call, floor included.
  const httpTimeout = Math.max(timeoutSec + 30, 150) * 1000
  const headers = confirmRisk ? { 'X-Confirm-Risk': 'true' } : undefined
  return unwrap<{ results: BatchExecResult[] }>(http.post('/hosts/batch-exec', {
    host_ids: hostIds,
    command,
    shell,
    timeout_sec: timeoutSec,
  }, { timeout: httpTimeout, headers })).then((r) => r.results)
}

// ---- Metrics ----
export function getMetrics(hostId: string) {
  return unwrap<any>(http.get(`/hosts/${hostId}/metrics`))
}

export interface MetricPoint {
  ts: number
  cpu_usage: number
  mem_usage: number
  mem_total: number
  mem_used: number
  net_rx: number
  net_tx: number
  disk_read: number
  disk_write: number
  // Extended metrics (zero/absent on older records).
  load1?: number
  load5?: number
  load15?: number
  swap_total?: number
  swap_used?: number
  tcp_established?: number
  udp_count?: number
  process_count?: number
  month_rx?: number
  month_tx?: number
  // Network quality probe readings per carrier ("telecom" / "unicom" /
  // "mobile"); absent on records from older agents.
  net_probe?: Record<string, ProbeReading>
}

export interface MetricsHistoryResponse {
  host_id: string
  from: number
  to: number
  step: number
  points: MetricPoint[]
}

// from / to 传 RFC3339（与审计接口一致）；服务端仍兼容旧的 Unix 秒写法。
export function getMetricsHistory(hostId: string, params: { from?: string; to?: string; step?: number } = {}) {
  return unwrap<MetricsHistoryResponse>(http.get(`/hosts/${hostId}/metrics/history`, { params }))
}

// ---- App Store ----
export interface EnvField {
  key: string
  label: string
  default: string
  type?: 'text' | 'password' | 'number'
  required?: boolean
  description?: string
}

export interface AppTemplate {
  id: string
  name: string
  category: string
  icon: string
  version: string
  description: string
  image: string
  default_port: number
  container_port: number
  default_volume: string
  env_fields: EnvField[]
}

export interface AppInstance {
  name: string
  app_id: string
  image: string
  status: string
  state: string
  ports: string
  created: number
  running: boolean
}

export function getAppCatalog() {
  return unwrap<{ data: AppTemplate[] }>(http.get('/apps/catalog')).then((r) => r.data || [])
}

export function getInstalledApps(hostId: string) {
  return unwrap<{ data: AppInstance[] }>(http.get(`/hosts/${hostId}/apps`)).then((r) => r.data || [])
}

export function installApp(
  hostId: string,
  payload: {
    app_id: string
    name?: string
    port?: number
    volume?: string
    env?: Record<string, string>
    restart?: string
  },
) {
  return unwrap<any>(http.post(`/hosts/${hostId}/apps/install`, payload))
}

export function uninstallApp(hostId: string, appName: string) {
  return unwrap<any>(http.delete(`/hosts/${hostId}/apps/${appName}`))
}

export interface DockerInstallResult {
  ok: boolean
  exit_code: number
  stdout: string
  stderr: string
}

// Which repository the installer should use:
//   auto     — decide from the host's registered region (mainland → mirrors,
//              overseas → official, unknown → mirrors then official)
//   official — get.docker.com only（境外主机推荐：国内镜像对它必然是三次超时）
//   mirror   — domestic docker-ce mirrors only（不能访问官方脚本的主机）
export type DockerInstallSource = 'auto' | 'official' | 'mirror'

// installDocker runs the server-side one-click Docker install script on the
// host. The script is defined on the server, not sent by the client, so the
// command that actually runs cannot be tampered with from the browser; the
// client only picks one of the allowlisted sources.
// The timeout must exceed the server-side exec budget (600s): the auto path
// may still walk more than one repository before giving up.
export function installDocker(hostId: string, source: DockerInstallSource = 'auto') {
  return unwrap<DockerInstallResult>(
    http.post(`/hosts/${hostId}/docker/install-script`, { source }, { timeout: 630000 }),
  )
}

// ---- SysInfo ----
export function getSysInfo(hostId: string, kind: string) {
  return unwrap<any>(http.get(`/hosts/${hostId}/sysinfo/${kind}`))
}

export interface KillProcessResult {
  ok: boolean
  pid: number
  name: string
  force: boolean
}

// killProcess terminates one process on the host. force selects SIGKILL over
// SIGTERM; name is sent for the audit trail only.
export function killProcess(hostId: string, pid: number, force = false, name = '') {
  return unwrap<KillProcessResult>(
    http.post(`/hosts/${hostId}/processes/${pid}/kill`, { force, name }),
  )
}

// ---- Firewall ----

// getFirewall lists the host firewall backend, state and rules. Old agents
// that do not know the firewall kind answer with an error, which the panel
// renders as "需升级 Agent".
export function getFirewall(hostId: string) {
  return unwrap<FirewallStatus>(http.get(`/hosts/${hostId}/sysinfo/firewall`))
}

export interface FirewallChangeResult {
  ok: boolean
  action: string
  port: number
  protocol: string
  already?: boolean
  deleted?: number
  backend: string
}

// firewallAllow opens a port on the host firewall (idempotent).
export function firewallAllow(hostId: string, port: number, protocol = 'tcp') {
  return unwrap<FirewallChangeResult>(
    http.post(`/hosts/${hostId}/firewall/allow`, { port, protocol }),
  )
}

// firewallDeny blocks a port on the host firewall (idempotent).
export function firewallDeny(hostId: string, port: number, protocol = 'tcp') {
  return unwrap<FirewallChangeResult>(
    http.post(`/hosts/${hostId}/firewall/deny`, { port, protocol }),
  )
}

// firewallDelete removes the firewall rule for a port/protocol pair.
export function firewallDelete(hostId: string, port: number, protocol = 'tcp') {
  return unwrap<FirewallChangeResult>(
    http.post(`/hosts/${hostId}/firewall/delete`, { port, protocol }),
  )
}

// ---- Docker ----
export function dockerPs(hostId: string) {
  return unwrap<{ data: any[] }>(http.get(`/hosts/${hostId}/docker/ps`)).then((r) => r.data || [])
}

export function dockerImages(hostId: string) {
  return unwrap<{ data: any[] }>(http.get(`/hosts/${hostId}/docker/images`)).then((r) => r.data || [])
}

// dockerAll fetches containers + images in a single round trip.
// 客户端超时必须长于服务端 30 秒预算（router.go dockerOpTimeout），否则浏览器先在
// 15s 默认超时处中断报错，而 Agent 侧仍在继续执行，列表也就等不到结果（dockerOp 同款问题）。
export function dockerAll(hostId: string): Promise<{ containers: any[]; images: any[] }> {
  return unwrap<{ data: { containers: any[]; images: any[] } }>(
    http.get(`/hosts/${hostId}/docker/all`, { timeout: 40000 }),
  ).then((r) => r.data || { containers: [], images: [] })
}

// dockerPsAll fetches all containers (including stopped ones) so the images
// table can mark each image used/unused: Docker's own "unused" means "not
// referenced by any container", and `docker ps` alone only lists running ones.
export function dockerPsAll(hostId: string) {
  return dockerOp(hostId, 'ps_all').then((r: any) => r?.data || [])
}

// dockerSystemDf reports per-category disk usage for the deep-clean preview.
// 同 dockerAll：服务端预算 30 秒，客户端超时须长于它。
export function dockerSystemDf(hostId: string) {
  return unwrap<{ data: any[] }>(
    http.get(`/hosts/${hostId}/docker/system-df`, { timeout: 40000 }),
  ).then((r) => r.data || [])
}

// ---- System cleanup ----

export interface CleanupCategory {
  name: string
  title: string
  desc: string
  reclaimable: number
  error?: string
}

export interface CleanupPreview {
  os: string
  supported: boolean
  categories: CleanupCategory[]
}

// systemCleanupPreview fetches per-category reclaimable bytes. The server
// returns the agent's raw JSON through the sysinfo path, not a {data} wrapper.
export function systemCleanupPreview(hostId: string) {
  return unwrap<CleanupPreview>(http.get(`/hosts/${hostId}/sysinfo/cleanup`))
}

export interface CleanupStep {
  name: string
  reclaimed: number
  ok: boolean
  error?: string
}

// systemCleanup executes the selected categories. Client timeout matches the
// server's 5-minute budget (apt/journal/find can take a while on big hosts).
export function systemCleanup(hostId: string, categories: string[]) {
  return unwrap<{ data: CleanupStep[] }>(
    http.post(`/hosts/${hostId}/system-cleanup`, { categories }, { timeout: 320000 }),
  ).then((r) => r.data || [])
}

// dockerOp 的客户端超时必须长于服务端同操作预算（router.go dockerOpTimeout：
// pull/run 与清理操作 5 分钟、其余 30 秒），否则大镜像拉取时浏览器先在 15s 默认超时处
// 中断报错，而 Agent 侧仍在继续执行，列表也就等不到结果。
export function dockerOp(hostId: string, op: string, container = '', image = '', args?: Record<string, unknown>) {
  const timeout =
    op === 'pull' ||
    op === 'run' ||
    op === 'system_prune' ||
    op === 'prune' ||
    op === 'volume_prune'
      ? 320000
      : 40000
  return unwrap<any>(
    http.post(`/hosts/${hostId}/docker/${op}`, { container, image, args_json: args }, { timeout }),
  )
}

export function dockerGetMirrors(hostId: string) {
  // 服务端读 daemon.json 最长等 20 秒，客户端超时须长于它（dockerOp 同款问题）。
  return unwrap<{ ok: boolean; mirrors: string[] }>(
    http.get(`/hosts/${hostId}/docker/mirrors`, { timeout: 40000 }),
  )
}

export function dockerSetMirrors(hostId: string, mirrors: string[]) {
  return unwrap<{ ok: boolean; mirrors: string[] }>(
    http.put(`/hosts/${hostId}/docker/mirrors`, { mirrors }, { timeout: 45000 }),
  )
}

// ---- Sessions ----
export function listSessions(params?: { offset?: number; page_size?: number }) {
  return unwrap<ListResponse<SessionRecord>>(http.get('/sessions', { params }))
}

export function getSession(id: string) {
  return unwrap<{ data: SessionRecord }>(http.get(`/sessions/${id}`)).then((r) => r.data)
}

export function deleteSession(id: string) {
  return unwrap<{ ok: boolean }>(http.delete(`/sessions/${id}`))
}

// Force-close a live terminal session (DELETE /api/v1/terminals/:sid). Only
// the session operator or an admin may call it; a normal tab close never
// does, so shared viewers are not cut off.
export function closeTerminal(id: string) {
  return unwrap<{ ok: boolean; closed: boolean }>(http.delete(`/terminals/${id}`))
}

export function sessionRecordingUrl(id: string): string {
  const baseURL = (http.defaults.baseURL || '/api/v1').replace(/\/$/, '')
  const token = localStorage.getItem('watchman_token') || ''
  return `${baseURL}/sessions/${id}/recording?token=${encodeURIComponent(token)}`
}

export interface UpgradeAgentResult {
  ok: boolean
  version: string
  message: string
}

// upgradeAgent triggers in-place self-upgrade on a target managed host.
// The agent downloads the latest binary for its platform from the server,
// verifies sha256, replaces itself, and reboots seamlessly.
export function upgradeAgent(hostId: string, version = '', sha256 = '') {
  return unwrap<UpgradeAgentResult>(
    http.post(`/hosts/${hostId}/upgrade`, { version, sha256 }, { timeout: 130000 }),
  )
}