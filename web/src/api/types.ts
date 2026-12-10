// Central TypeScript types mirroring the control server REST DTOs.

export type Role = 'admin' | 'operator' | 'viewer'

export interface User {
  username: string
  role: Role
}

export interface UserRecord {
  id: string
  username: string
  role: Role
  created_at: string
  updated_at: string
}

export interface LoginResponse {
  token: string
  user: User
  expires_in: number
}

export interface EnrollResponse {
  enroll_token: string
  expires_in: number
  install: string
  install_win?: string
}

export interface Host {
  id: string
  hostname: string
  os: string
  arch: string
  distro: string
  agent_version: string
  agent_latest_version?: string
  agent_outdated?: boolean
  status: 'online' | 'offline' | 'maintenance'
  // In-progress agent upgrade state tracking
  upgrading?: boolean
  upgrade_stage?: string
  upgrade_target?: string
  upgrade_error?: string
  last_seen: string
  registered: string
  groups: string[]
  tags: string[]
  uptime: number
  cpu_cores?: number
  mem_total?: number
  internal_ip?: string
  public_ip?: string
  // Every usable IPv6 address (global unicast first, then ULA); absent on
  // hosts without IPv6 and on old agents.
  ipv6_addrs?: string[]
  location?: string
  // Control-plane address this agent last reported dialing (after any
  // redirect), and the redirect target it last reported failing to
  // reach. Empty for old agents that never reported them.
  server_addr?: string
  redirect_failed_target?: string
  // Extended live metrics from the agent's latest sample.
  cpu_model?: string
  load1?: number
  swap_usage?: number
  month_rx?: number
  month_tx?: number
  // Optional billing & traffic quota configurations
  price?: number
  currency?: string
  billing_cycle?: string
  expires_at?: string
  auto_renewal?: boolean
  traffic_limit_gb?: number
  traffic_calc_type?: 'both' | 'out' | 'in' | string
  traffic_reset_day?: number
  renewal_url?: string
  probe_enabled?: boolean
  probe_targets?: Record<string, string>
  notes?: string
}

export interface HostBillingConfig {
  price?: number
  currency?: string
  billing_cycle?: string
  expires_at?: string
  auto_renewal?: boolean
  traffic_limit_gb?: number
  traffic_calc_type?: 'both' | 'out' | 'in' | string
  traffic_reset_day?: number
  renewal_url?: string
  probe_enabled?: boolean
  probe_targets?: Record<string, string>
  notes?: string
}

export interface ListResponse<T> {
  data: T[]
  total: number
}

export interface SystemServiceStatus {
  key: string
  name: string
  category: 'core' | 'background' | 'integration' | string
  status: 'running' | 'disabled' | 'degraded' | string
  endpoint?: string
  detail: string
}

export interface HealthResponse {
  ok: boolean
  agents: number
  online_agents?: number
  version: string
  agent_latest_version?: string
  os?: string
  arch?: string
  started_at?: string
  uptime_seconds?: number
  services?: SystemServiceStatus[]
}

// ---- Terminal ----
export interface TerminalSession {
  session_id: string
  ws_url: string
}

// ---- Files ----
export interface FileInfo {
  name: string
  path: string
  size: number
  is_dir: boolean
  mode: string
  mod_time: string
}

// ---- Exec ----
export interface ExecResult {
  exec_id: string
  exit_code: number
  stdout: string
  stderr: string
  duration_ms: number
  error: string
}

export interface BatchExecResult {
  host_id: string
  exit_code: number
  stdout: string
  stderr: string
  duration_ms: number
  error: string
}

// ---- Metrics ----
export interface Mount {
  path: string
  total: number
  used: number
  // Backing device (or ZFS dataset) and filesystem type. Absent on older
  // agents; used to collapse duplicate mountpoints of one filesystem.
  device?: string
  fstype?: string
}

export interface Metrics {
  ts: number
  cpu_usage: number
  mem_usage: number
  mem_total: number
  mem_used: number
  net_rx: number
  net_tx: number
  disk_read: number
  disk_write: number
  mounts: Mount[]
  // Extended metrics (zero/absent on older agents).
  load1?: number
  load5?: number
  load15?: number
  swap_total?: number
  swap_used?: number
  tcp_established?: number
  udp_count?: number
  process_count?: number
  cpu_model?: string
  month_rx?: number
  month_tx?: number
  net_probe?: Record<string, ProbeReading>
}

// One carrier's network quality probe reading (latency in ms, loss in percent).
export interface ProbeReading {
  latency_ms: number
  loss_pct: number
}

// ---- Docker ----
export interface DockerContainer {
  ID: string
  Image: string
  Names: string
  Status: string
  Ports: string
}

export interface DockerImage {
  Repository: string
  Tag: string
  ID: string
  Size: string
}

// ---- Session / Audit ----
export interface SessionRecord {
  id: string
  agent_id: string
  hostname: string
  operator: string
  started_at: string
  ended_at: string
  duration_sec: number
  live: boolean
  cast_path: string
}