import { computed, ref } from 'vue'
import {
  getCertConfig, listACMEAccounts,
  type ACMEAccount, type ChallengeMode,
} from '../api/certs'
import { useAuthStore } from '../stores/auth'

// 应用域名证书的签发配置（创建页与详情页共用）。
//
// 绑定不再由前端发起/等待签发：服务端受理绑定后立即以 HTTP 生效，缺失的
// 证书在后台签发（见后端 proxy_pending），成功后自动升级到 443。前端这里
// 只负责“用哪个 ACME 账户 / 哪种验证方式”（随 bindProxy 的 auto_issue 一起
// 提交），以及打开证书中心的任务日志弹窗（按 task_id 实时查看）。
export function useCertIssuance() {
  const auth = useAuthStore()
  const canIssue = computed(() => auth.role === 'admin')

  const accounts = ref<ACMEAccount[]>([])
  const accountId = ref<string | null>(null)
  // '' 自动 | 'http-01' | 'dns-01'；手动 DNS-01 两阶段走证书中心，不在此处
  const challenge = ref<ChallengeMode>('')
  const dnsReady = ref(true)
  const accountOptions = computed(() =>
    accounts.value.map((a) => ({
      label: a.is_default ? `${a.name}（默认）` : a.name,
      value: a.id,
    })),
  )

  const logShow = ref(false)
  const logTaskId = ref('')
  const logDomains = ref<string[]>([])

  async function loadSupport() {
    const [list, cfg] = await Promise.all([
      listACMEAccounts().catch(() => [] as ACMEAccount[]),
      getCertConfig().catch(() => null),
    ])
    accounts.value = list
    dnsReady.value = !!cfg && cfg.enabled && cfg.base_url !== ''
    if (!accountId.value) {
      const def = list.find((a) => a.is_default) || list[0]
      accountId.value = def ? def.id : null
    }
  }

  // 打开某个签发任务的实时日志（待生效绑定的 task_id 由 bindProxy 响应给出）。
  function openTaskLog(taskId: string, domains: string[] = []) {
    if (!taskId) return
    logTaskId.value = taskId
    logDomains.value = domains
    logShow.value = true
  }

  return {
    canIssue,
    accounts,
    accountId,
    challenge,
    dnsReady,
    accountOptions,
    loadSupport,
    logShow,
    logTaskId,
    logDomains,
    openTaskLog,
  }
}
