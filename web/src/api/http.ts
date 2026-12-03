// axios instance with JWT injection and 401/403 handling.
import axios, { AxiosError, type AxiosInstance } from 'axios'
import type { CallTrace } from './ai'

const baseURL = import.meta.env.VITE_API_BASE || '/api/v1'

export const http: AxiosInstance = axios.create({
  baseURL,
  timeout: 15000,
})

// Request interceptor: attach bearer token.
http.interceptors.request.use((config) => {
  const token = localStorage.getItem('watchman_token')
  if (token) {
    config.headers.Authorization = `Bearer ${token}`
  }
  return config
})

// Response interceptor: unwrap errors, handle 401.
http.interceptors.response.use(
  (resp) => resp,
  (
    error: AxiosError<{
      error?: string
      code?: string
      trace?: CallTrace
      needs_confirm?: boolean
      risk_level?: string
      matched_pattern?: string
      missing_domains?: string[]
      needs_permission_upgrade?: boolean
      missing_permissions?: string[]
      settings_url?: string
      install_settings_url?: string
    }>,
  ) => {
    const status = error.response?.status
    const data = error.response?.data
    const msg = data?.error || error.message
    if (status === 401) {
      // Token invalid/expired: clear and redirect to login.
      localStorage.removeItem('watchman_token')
      if (!window.location.pathname.startsWith('/login')) {
        window.location.href = '/login'
      }
    }
    const err = new Error(msg) as Error & {
      status?: number
      // 服务端返回的机器可读错误码（如 control_plane_unreachable），
      // 前端据此分支处理（强制保存确认）而不是只靠文案匹配。
      code?: string
      // Failed AI calls carry the partial step trace so the UI can render
      // which stage failed instead of only the error string.
      trace?: CallTrace
      needsConfirm?: boolean
      riskLevel?: string
      matchedPattern?: string
      // 反代绑定在域名缺少可用证书时返回 400 + 该清单，创建页/详情页据此批量签发后重试绑定。
      missingDomains?: string[]
      needsPermissionUpgrade?: boolean
      missingPermissions?: string[]
      settingsUrl?: string
      installSettingsUrl?: string
    }
    err.status = status
    err.code = data?.code
    err.trace = data?.trace
    err.needsConfirm = data?.needs_confirm
    err.riskLevel = data?.risk_level
    err.matchedPattern = data?.matched_pattern
    err.missingDomains = data?.missing_domains
    err.needsPermissionUpgrade = data?.needs_permission_upgrade
    err.missingPermissions = data?.missing_permissions
    err.settingsUrl = data?.settings_url
    err.installSettingsUrl = data?.install_settings_url
    return Promise.reject(err)
  },
)

// unwrap helper: return resp.data directly.
export async function unwrap<T>(p: Promise<{ data: T }>): Promise<T> {
  const r = await p
  return r.data
}