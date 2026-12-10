<script setup lang="ts">
import { onMounted, ref, computed, watch } from 'vue'
import {
  NButton, NSpace, NTag, NModal, NForm, NFormItem,
  NInput, NSelect, NSwitch, useMessage, NIcon, NAlert, NPagination, NPopconfirm, NText, NTooltip,
  NSpin, NEmpty, NCheckbox,
} from 'naive-ui'
import {
  RefreshOutline,
  CheckmarkCircleOutline, CloseCircleOutline, PlayOutline,
  CloudUploadOutline,
  SettingsOutline, CopyOutline, SearchOutline, RadioOutline,
} from '@vicons/ionicons5'
import {
  getNetworkConfig, updateNetworkConfig, listNetworkNodes,
  checkNetworkNode, startInstallNetworkNode, startJoinNetworkNode, runNetworkTask,
  leaveNetworkNode, getControlPlaneHealth,
  pingNetworkNode, NETFILTER_MODE_OPTIONS,
  type NetworkConfig, type NetworkNode, type PingResult, type ControlPlaneHealth, type NetfilterMode,
} from '../../api/network'
import { copyToClipboard } from '../../utils/clipboard'
import { fmtDateTime } from '../../utils/time'
import { useIsMobile } from '../../composables/useIsMobile'
import { useAuthStore } from '../../stores/auth'

defineOptions({ name: 'NetworkList' })

const message = useMessage()
const auth = useAuthStore()
const canWrite = computed(() => auth.role === 'admin' || auth.role === 'operator')
const nodes = ref<NetworkNode[]>([])
const loading = ref(false)
const searchKeyword = ref('')
const statusFilter = ref<'all' | 'connected' | 'not_joined' | 'not_installed' | 'needs_rejoin'>('all')

// 全局组网配置
const config = ref<NetworkConfig>({
  control_plane: 'headscale',
  server_url: '',
  auth_key: '',
  accept_routes: true,
  advertise_exit_node: false,
  netfilter_mode: 'auto',
})
const showConfigModal = ref(false)
const savingConfig = ref(false)
// 后端 GET 不再回显密钥，只告诉是否已配置
const authKeySet = ref(false)
// 控制面健康探测：只在控制面设置弹窗里按需检测（打开时自动测一次），
// 不随列表刷新——探测本身要等服务端拨号，最长 5 秒。
const controlPlaneHealth = ref<ControlPlaneHealth | null>(null)
const checkingHealth = ref(false)
// 控制面不可达时的强制保存确认弹窗
const showForceSaveModal = ref(false)
const forceSaveError = ref('')

// 节点加入网络弹窗
const showJoinModal = ref(false)
const targetNode = ref<NetworkNode | null>(null)
const joinForm = ref({
  auth_key: '',
  server_url: '',
  accept_routes: true,
  advertise_routes: '',
  advertise_exit_node: false,
  netfilter_mode: 'auto' as NetfilterMode,
  // 默认关闭：--reset 会丢弃节点状态并以新节点身份重新注册，
  // Headscale 会重新分配 100.x.y.z，导致组网 IP 变化。
  reset: false,
})
const joining = ref(false)

// Ping 连通性测速弹窗
const showPingModal = ref(false)
const pingSourceNode = ref<NetworkNode | null>(null)
const pingTarget = ref('')
const pinging = ref(false)
const pingResult = ref<PingResult | null>(null)

// 正在执行操作的主机 ID
const checkingIds = ref<Record<string, boolean>>({})
const installingIds = ref<Record<string, boolean>>({})
const leavingIds = ref<Record<string, boolean>>({})

// 批量安装 / 加入：多选 + 并发编排（3 台同时），零后端改动，复用单机接口。
const selectedIds = ref<Set<string>>(new Set())
const BATCH_CONCURRENCY = 3
type OpPhase = 'queued' | 'installing' | 'joining' | 'leaving' | 'done' | 'failed'
const opStatus = ref<Record<string, { phase: OpPhase; message?: string }>>({})
const batchRunning = ref(false)
const batchKind = ref<'install' | 'join' | 'leave' | 'rejoin' | null>(null)
const batchSummary = ref<{ done: number; failed: number; skipped: number } | null>(null)

// 批量离开确认弹窗：危险操作，弹窗内就地确认（不直接执行）
const showBatchLeaveModal = ref(false)

// 拓扑统计
const stats = computed(() => {
  const total = nodes.value.length
  const connected = nodes.value.filter((n) => n.online).length
  const installed = nodes.value.filter((n) => n.installed).length
  const needsRejoin = nodes.value.filter((n) => n.needs_rejoin).length
  return { total, connected, installed, needsRejoin }
})

// 批量操作的目标集合：勾选按 host_id 存、跨页保留，执行时按当时状态过滤。
const selectedNodes = computed(() => nodes.value.filter((n) => selectedIds.value.has(n.host_id)))
const batchInstallable = computed(() =>
  selectedNodes.value.filter((n) => n.agent_online && !n.installed),
)
const batchJoinable = computed(() =>
  selectedNodes.value.filter((n) => n.agent_online && !n.online),
)
// 批量重新加入的目标：已入网、在线、且控制面地址变更后被标记需重新加入。
// 重新加入不带 --reset，节点身份与组网 IP 保持不变。
const batchRejoinable = computed(() =>
  selectedNodes.value.filter((n) => n.agent_online && n.online && n.needs_rejoin),
)
// 批量离开的目标：在网的在线节点（离线节点调离开接口只会失败，提前过滤）
const batchLeavable = computed(() =>
  selectedNodes.value.filter((n) => n.agent_online && n.online),
)
const pageAllChecked = computed(() =>
  pagedNodes.value.length > 0 && pagedNodes.value.every((n) => selectedIds.value.has(n.host_id)),
)
const pageSomeChecked = computed(() =>
  !pageAllChecked.value && pagedNodes.value.some((n) => selectedIds.value.has(n.host_id)),
)

// 过滤后的数据列表
const filteredNodes = computed(() => {
  let list = nodes.value
  if (statusFilter.value === 'connected') {
    list = list.filter((n) => n.online)
  } else if (statusFilter.value === 'not_joined') {
    list = list.filter((n) => n.installed && !n.online)
  } else if (statusFilter.value === 'not_installed') {
    list = list.filter((n) => !n.installed)
  } else if (statusFilter.value === 'needs_rejoin') {
    list = list.filter((n) => n.needs_rejoin)
  }

  const q = searchKeyword.value.trim().toLowerCase()
  if (!q) return list
  return list.filter((n) =>
    (n.hostname && n.hostname.toLowerCase().includes(q)) ||
    (n.ip && n.ip.includes(q)) ||
    (n.internal_ip && n.internal_ip.includes(q)) ||
    (n.node_name && n.node_name.toLowerCase().includes(q))
  )
})

// 前端分页：组网节点全量已在内存，按 AGENTS.md §8.2 不定长列表必须分页。
// 自定义行列表不用 NDataTable，分页条用独立 NPagination + 计算切片
// （与审计会话列表 SessionList.vue 同款），数据区滚动、分页条固定在卡片底部。
const isMobile = useIsMobile()
const page = ref(1)
const pageSize = ref(20)
const pageSizes = [20, 50, 100]
const pagedNodes = computed(() => {
  const start = (page.value - 1) * pageSize.value
  return filteredNodes.value.slice(start, start + pageSize.value)
})
// 搜索/筛选变化回第一页
watch([searchKeyword, statusFilter], () => {
  page.value = 1
})
// 页码收敛：筛选收紧导致总行数变少时夹回最大有效页，杜绝空白页
watch([() => filteredNodes.value.length, pageSize], ([count, size]) => {
  const maxPage = Math.max(1, Math.ceil(count / size))
  if (page.value > maxPage) page.value = maxPage
})
function handlePageChange(p: number) {
  page.value = p
}
function handlePageSizeChange(size: number) {
  pageSize.value = size
  page.value = 1
}

async function copyText(text: string, label: string) {
  if (!text) return
  const ok = await copyToClipboard(text)
  if (ok) {
    message.success(`已复制${label}: ${text}`)
  } else {
    message.warning('复制失败，请手动复制')
  }
}

async function loadData() {
  loading.value = true
  try {
    const [cfg, list] = await Promise.all([
      getNetworkConfig().catch(() => ({
        control_plane: 'headscale' as const,
        server_url: '',
        auth_key: '',
        accept_routes: true,
        advertise_exit_node: false,
        netfilter_mode: 'auto' as NetfilterMode,
      })),
      listNetworkNodes().catch(() => []),
    ])
    const loadedCfg = cfg as NetworkConfig
    config.value = {
      ...loadedCfg,
      netfilter_mode: loadedCfg.netfilter_mode || 'auto',
    }
    authKeySet.value = !!(cfg as NetworkConfig).auth_key_set
    nodes.value = list as NetworkNode[]
    // 刷新后清掉已不存在的主机勾选，避免批量操作带上幽灵 ID
    const alive = new Set((list as NetworkNode[]).map((n) => n.host_id))
    selectedIds.value.forEach((id) => {
      if (!alive.has(id)) selectedIds.value.delete(id)
    })
    // 刷新拿到的是最新状态，旧的操作进度（已完成/失败）不再对应当前行；
    // 批量进行中时不动，等本轮跑完再由 runBatch 收尾。
    if (!batchRunning.value) {
      opStatus.value = {}
      batchSummary.value = null
    }
  } catch (e: any) {
    message.error(e.message || '获取网络拓扑失败')
  } finally {
    loading.value = false
  }
}

async function checkControlPlaneHealth() {
  if (config.value.control_plane !== 'headscale' || !config.value.server_url) {
    controlPlaneHealth.value = null
    return
  }
  checkingHealth.value = true
  try {
    controlPlaneHealth.value = await getControlPlaneHealth()
  } catch (e: any) {
    controlPlaneHealth.value = null
    message.error(e.message || '检测控制面失败')
  } finally {
    checkingHealth.value = false
  }
}

function openConfigModal() {
  showConfigModal.value = true
  controlPlaneHealth.value = null
  // 打开即测一次当前地址，保存之前就能看到控制面死活。
  checkControlPlaneHealth()
}

async function saveConfig(force = false) {
  savingConfig.value = true
  try {
    const saved = await updateNetworkConfig(config.value, force)
    authKeySet.value = !!saved.auth_key_set
    // 密钥只写不读：保存后清空本地输入框，不在内存里留存
    config.value.auth_key = ''
    message.success('组网配置已保存')
    showConfigModal.value = false
    showForceSaveModal.value = false
    // 地址可能变了，已入网节点是否需重新加入由服务端标记，刷新列表同步。
    await loadData()
  } catch (e: any) {
    if (!force && (e as any)?.code === 'control_plane_unreachable') {
      // 控制面不通：不直接报错，让用户决定是先修地址还是强制保存。
      forceSaveError.value = e.message || '控制面不可达'
      showForceSaveModal.value = true
    } else {
      message.error(e.message || '保存组网配置失败')
    }
  } finally {
    savingConfig.value = false
  }
}

async function handleCheck(node: NetworkNode) {
  checkingIds.value[node.host_id] = true
  try {
    const updated = await checkNetworkNode(node.host_id)
    const idx = nodes.value.findIndex((n) => n.host_id === node.host_id)
    if (idx !== -1) {
      nodes.value[idx] = { ...nodes.value[idx], ...updated }
    }
    if (updated.online) {
      message.success(`[${node.hostname}] 组网正常连接中 (${updated.ip})`)
    } else if (updated.installed) {
      message.info(`[${node.hostname}] 已安装 Tailscale，尚未加入网络`)
    } else {
      message.warning(`[${node.hostname}] 未检测到 Tailscale 客户端`)
    }
  } catch (e: any) {
    message.error(`探活失败: ${e.message}`)
  } finally {
    checkingIds.value[node.host_id] = false
  }
}

async function handleInstall(node: NetworkNode) {
  installingIds.value[node.host_id] = true
  opStatus.value[node.host_id] = { phase: 'installing' }
  try {
    const task = await runNetworkTask(node.host_id, () => startInstallNetworkNode(node.host_id))
    message.success(`[${node.hostname}] ${task.message}`)
    await handleCheck(node)
    opStatus.value[node.host_id] = { phase: 'done' }
  } catch (e: any) {
    opStatus.value[node.host_id] = { phase: 'failed', message: e.message || '执行出错' }
    message.error(`安装失败: ${e.message || '执行出错'}`)
  } finally {
    installingIds.value[node.host_id] = false
  }
}

function openJoinModal(node: NetworkNode) {
  targetNode.value = node
  joinForm.value = {
    // 后端不再回显全局密钥；留空则服务端用已存储的预设密钥
    auth_key: '',
    server_url: config.value.server_url || '',
    accept_routes: config.value.accept_routes,
    advertise_routes: '',
    advertise_exit_node: config.value.advertise_exit_node,
    netfilter_mode: config.value.netfilter_mode || 'auto',
    reset: false,
  }
  showJoinModal.value = true
}

async function doJoin() {
  if (!targetNode.value) return
  joining.value = true
  const hostId = targetNode.value.host_id
  opStatus.value[hostId] = { phase: 'joining' }
  try {
    const task = await runNetworkTask(hostId, () =>
      startJoinNetworkNode(hostId, {
        auth_key: joinForm.value.auth_key.trim(),
        server_url: joinForm.value.server_url.trim(),
        accept_routes: joinForm.value.accept_routes,
        advertise_routes: joinForm.value.advertise_routes.trim(),
        advertise_exit_node: joinForm.value.advertise_exit_node,
        netfilter_mode: joinForm.value.netfilter_mode,
        reset: joinForm.value.reset,
      }),
    )
    if (task.ip_changed) {
      message.warning(
        `注意：组网 IP 已从 ${task.previous_ip} 变为 ${task.ip}（本次启用了状态重置）`,
        { duration: 8000 },
      )
    } else if (task.detail) {
      message.success(task.message || '成功加入虚拟网络！', { duration: 6000 })
    } else {
      message.success(task.message || '成功加入虚拟网络！')
    }
    if (task.warning) {
      message.warning(task.warning, { duration: 10000 })
    }
    showJoinModal.value = false
    await handleCheck(targetNode.value)
    opStatus.value[hostId] = { phase: 'done' }
  } catch (e: any) {
    opStatus.value[hostId] = { phase: 'failed', message: e.message || '执行出错' }
    message.error(`加入失败: ${e.message}`)
  } finally {
    joining.value = false
  }
}

async function handleLeave(node: NetworkNode, action: 'down' | 'logout') {
  leavingIds.value[node.host_id] = true
  try {
    const res = await leaveNetworkNode(node.host_id, action)
    message.success(res.message)
    await handleCheck(node)
  } catch (e: any) {
    message.error(`退出组网失败: ${e.message}`)
  } finally {
    leavingIds.value[node.host_id] = false
  }
}

function toggleRow(hostId: string, checked: boolean) {
  if (checked) {
    selectedIds.value.add(hostId)
  } else {
    selectedIds.value.delete(hostId)
  }
}

function toggleSelectAllPage() {
  if (pageAllChecked.value) {
    pagedNodes.value.forEach((n) => selectedIds.value.delete(n.host_id))
  } else {
    pagedNodes.value.forEach((n) => selectedIds.value.add(n.host_id))
  }
}

function clearSelection() {
  selectedIds.value.clear()
  opStatus.value = {}
  batchSummary.value = null
  batchKind.value = null
}

function isOpBusy(hostId: string) {
  const st = opStatus.value[hostId]
  return !!st && (st.phase === 'queued' || st.phase === 'installing' || st.phase === 'joining' || st.phase === 'leaving')
}

// 批量加入沿用单机弹窗的默认值：密钥留空走服务端预设、reset 恒 false
// （§8.7：--reset 必须显式授权，批量绝不默认携带）。
function batchJoinParams() {
  return {
    auth_key: '',
    server_url: config.value.server_url || '',
    accept_routes: config.value.accept_routes,
    advertise_routes: '',
    advertise_exit_node: config.value.advertise_exit_node,
    netfilter_mode: config.value.netfilter_mode || 'auto',
    reset: false,
  }
}

async function runBatch(kind: 'install' | 'join' | 'leave' | 'rejoin', targets: NetworkNode[]) {
  if (kind === 'join' || kind === 'rejoin') {
    // 密钥 GET 永不回显，但接口返回 auth_key_set 布尔值：未配置时逐台都会 400，
    // 提前拦截比跑完一圈失败更清楚。
    if (!authKeySet.value) {
      message.error('未配置预设 Auth Key，请先在「控制面设置」里配置后再批量加入')
      return
    }
    if (config.value.control_plane === 'headscale' && !config.value.server_url) {
      message.error('未配置 Headscale 服务端地址，请先在「控制面设置」里填写后再批量加入')
      return
    }
  }
  // 离开不涉及 --reset（那是加入才有的显式授权开关），只复用单机离开接口
  //（默认 action=down：断开虚拟局域网，Tailscale 客户端保留、可随时重新加入）。
  const eligible = kind === 'install'
    ? targets.filter((n) => n.agent_online && !n.installed)
    : kind === 'join'
      ? targets.filter((n) => n.agent_online && !n.online)
      : kind === 'rejoin'
        ? targets.filter((n) => n.agent_online && n.online && n.needs_rejoin)
        : targets.filter((n) => n.agent_online && n.online)
  const skipped = targets.length - eligible.length
  if (eligible.length === 0) {
    message.warning(kind === 'install'
      ? '所选主机中没有可安装的（须在线且未安装）'
      : kind === 'join'
        ? '所选主机中没有可加入的（须在线且未加入组网）'
        : kind === 'rejoin'
          ? '所选主机中没有需重新加入的（须在线、已加入组网且控制面已变更）'
          : '所选主机中没有可离开的（须在线且已加入组网）')
    return
  }

  batchRunning.value = true
  batchKind.value = kind
  batchSummary.value = null
  opStatus.value = {}
  eligible.forEach((n) => {
    opStatus.value[n.host_id] = { phase: 'queued' }
  })
  let done = 0
  let failed = 0
  let ipChanged = 0
  let warningCount = 0

  // 每台独立链路：安装 →（加入时）加入；（离开时）离开；3 台并发，失败一台不影响其他。
  // install/join 都是异步任务：先 POST 拿 task_id 再轮询，不再挂长请求。
  // 离开是同步短接口（tailscale down），直接调单机接口、复用同一套逐行进度。
  const queue = [...eligible]
  async function worker() {
    while (queue.length > 0) {
      const node = queue.shift()!
      try {
        let rowNote: string | undefined
        if (kind === 'leave') {
          opStatus.value[node.host_id] = { phase: 'leaving' }
          await leaveNetworkNode(node.host_id, 'down')
          node.online = false
        } else {
          if (!node.installed) {
            opStatus.value[node.host_id] = { phase: 'installing' }
            await runNetworkTask(node.host_id, () => startInstallNetworkNode(node.host_id))
            node.installed = true
          }
          // 重新加入复用同一条加入链路：batchJoinParams 的 reset 恒 false，
          // 节点身份与组网 IP 保持不变，只换控制面。
          if (kind === 'join' || kind === 'rejoin') {
            opStatus.value[node.host_id] = { phase: 'joining' }
            const task = await runNetworkTask(node.host_id, () =>
              startJoinNetworkNode(node.host_id, batchJoinParams()),
            )
            if (task.ip_changed) ipChanged += 1
            if (task.warning) {
              warningCount += 1
              rowNote = task.warning
            }
          }
        }
        // 成功后探活一次，把行内状态（installed/online/IP）刷新为准；
        // 探活本身失败不影响已完成的结果。
        try {
          const updated = await checkNetworkNode(node.host_id)
          const idx = nodes.value.findIndex((n) => n.host_id === node.host_id)
          if (idx !== -1) nodes.value[idx] = { ...nodes.value[idx], ...updated }
        } catch { /* ignore */ }
        opStatus.value[node.host_id] = rowNote ? { phase: 'done', message: rowNote } : { phase: 'done' }
        done += 1
      } catch (e: any) {
        opStatus.value[node.host_id] = { phase: 'failed', message: e.message || '执行出错' }
        failed += 1
      }
    }
  }
  await Promise.all(
    Array.from({ length: Math.min(BATCH_CONCURRENCY, eligible.length) }, () => worker()),
  )
  batchRunning.value = false
  batchSummary.value = { done, failed, skipped }
  const verb = kind === 'install' ? '安装' : kind === 'join' ? '加入' : kind === 'rejoin' ? '重新加入' : '离开'
  const skipText = skipped > 0 ? `，跳过 ${skipped} 台` : ''
  const ipText = ipChanged > 0 ? `，其中 ${ipChanged} 台组网 IP 已变化` : ''
  const warnText = warningCount > 0 ? `，${warningCount} 台有配置告警` : ''
  if (failed === 0 && warningCount === 0) {
    message.success(`批量${verb}完成：成功 ${done} 台${skipText}${ipText}`)
  } else if (failed === 0) {
    message.warning(`批量${verb}完成：成功 ${done} 台${skipText}${ipText}${warnText}，请查看对应主机提示`)
  } else {
    message.warning(`批量${verb}完成：成功 ${done} 台，失败 ${failed} 台${skipText}${ipText}${warnText}，可点「重试失败」只重跑失败的主机`)
  }
}

function retryBatchFailed() {
  if (!batchKind.value || !batchSummary.value || batchSummary.value.failed === 0) return
  const failedIds = Object.entries(opStatus.value)
    .filter(([, st]) => st.phase === 'failed')
    .map(([id]) => id)
  const targets = nodes.value.filter((n) => failedIds.includes(n.host_id))
  runBatch(batchKind.value, targets)
}

// 批量离开：弹窗内确认后才执行，确认时以当时状态重新过滤目标
//（弹窗打开后若有节点掉线，runBatch 会按 agent_online && online 再过滤一次）。
async function confirmBatchLeave() {
  showBatchLeaveModal.value = false
  await runBatch('leave', selectedNodes.value)
}

function openPingModal(node: NetworkNode) {
  pingSourceNode.value = node
  // 智能预选一个其他已在线的节点 IP
  const other = nodes.value.find((n) => n.host_id !== node.host_id && n.ip)
  pingTarget.value = other ? other.ip : ''
  pingResult.value = null
  showPingModal.value = true
}

async function doPing() {
  if (!pingSourceNode.value || !pingTarget.value.trim()) {
    message.warning('请指定要 Ping 的目标虚拟 IP 或节点名')
    return
  }
  pinging.value = true
  pingResult.value = null
  try {
    const res = await pingNetworkNode(pingSourceNode.value.host_id, pingTarget.value.trim(), 3)
    pingResult.value = res
  } catch (e: any) {
    message.error(`Ping 执行失败: ${e.message}`)
  } finally {
    pinging.value = false
  }
}

onMounted(loadData)
</script>

<template>
  <div class="network-view page-flex-column">
    <!-- Header: 标题 + 统计指标 + 控制面配置 -->
    <div class="network-header">
      <div class="header-left">
        <div class="title-wrap">
          <h2 class="page-title">异地组网</h2>
        </div>
      </div>

      <div class="header-right">
        <NSpace align="center" :size="12">
          <NTag size="small" :bordered="false" round type="success">
            {{ config.control_plane === 'headscale' ? 'Headscale 自托管' : 'Tailscale 官方' }}
          </NTag>
          <NTag
            v-if="config.server_url"
            size="small"
            :bordered="false"
            round
            type="info"
            class="server-url-tag"
            :title="config.server_url"
          >
            {{ config.server_url }}
          </NTag>
          <NButton secondary type="primary" @click="openConfigModal">
            <template #icon><NIcon :component="SettingsOutline" /></template>
            控制面设置
          </NButton>
          <NButton :loading="loading" @click="loadData">
            <template #icon><NIcon :component="RefreshOutline" /></template>
            刷新拓扑
          </NButton>
        </NSpace>
      </div>
    </div>

    <!-- 卡片行列表：与主机列表共用同一套行距/列宽（见 DESIGN.md §9.20） -->
    <div class="network-card-wrap">
      <!-- 筛选条：与主机列表一致，放在卡片内（见 DESIGN.md §9.20） -->
      <div class="network-toolbar">
        <NSpace align="center" :size="12">
          <NCheckbox
            v-if="canWrite"
            :checked="pageAllChecked"
            :indeterminate="pageSomeChecked"
            :disabled="batchRunning"
            @update:checked="toggleSelectAllPage"
          >
            全选本页
          </NCheckbox>
          <NInput
            v-model:value="searchKeyword"
            placeholder="搜索主机名、物理 IP 或虚拟组网 IP..."
            clearable
            style="width: 280px"
          >
            <template #prefix><NIcon :component="SearchOutline" /></template>
          </NInput>

          <div class="filter-pills">
            <button
              class="pill-btn"
              :class="{ active: statusFilter === 'all' }"
              @click="statusFilter = 'all'"
            >
              全部节点 ({{ stats.total }})
            </button>
            <button
              class="pill-btn"
              :class="{ active: statusFilter === 'connected' }"
              @click="statusFilter = 'connected'"
            >
              已连接 ({{ stats.connected }})
            </button>
            <button
              class="pill-btn"
              :class="{ active: statusFilter === 'not_joined' }"
              @click="statusFilter = 'not_joined'"
            >
              未加入 ({{ stats.installed - stats.connected }})
            </button>
            <button
              class="pill-btn"
              :class="{ active: statusFilter === 'not_installed' }"
              @click="statusFilter = 'not_installed'"
            >
              未安装 ({{ stats.total - stats.installed }})
            </button>
            <button
              class="pill-btn"
              :class="{ active: statusFilter === 'needs_rejoin' }"
              @click="statusFilter = 'needs_rejoin'"
            >
              需重新加入 ({{ stats.needsRejoin }})
            </button>
          </div>
        </NSpace>
      </div>

      <!-- 控制面地址变更提醒：已入网节点仍在旧控制面，需重新加入（不带 --reset，组网 IP 不变） -->
      <NAlert
        v-if="stats.needsRejoin > 0"
        type="warning"
        :bordered="false"
      >
        控制面地址已变更，{{ stats.needsRejoin }} 台已入网主机仍在旧控制面，需重新加入才能回到新控制面（不重置节点身份，组网 IP 保持不变）。
        <NButton size="small" quaternary type="warning" @click="statusFilter = 'needs_rejoin'">
          查看需重新加入的主机
        </NButton>
      </NAlert>

      <!-- 批量操作栏：仅具备写权限且有勾选时出现，执行期间按钮禁用、行内逐台显示进度 -->
      <div v-if="canWrite && selectedIds.size > 0" class="batch-bar">
        <span class="batch-info">
          已选 {{ selectedIds.size }} 台
          <span class="text-muted">（可安装 {{ batchInstallable.length }} 台 · 可加入 {{ batchJoinable.length }} 台 · 需重新加入 {{ batchRejoinable.length }} 台 · 可离开 {{ batchLeavable.length }} 台）</span>
        </span>
        <NButton
          size="small"
          type="primary"
          secondary
          :loading="batchRunning && batchKind === 'install'"
          :disabled="batchRunning || batchInstallable.length === 0"
          @click="runBatch('install', selectedNodes)"
        >
          批量安装
        </NButton>
        <NButton
          size="small"
          type="primary"
          :loading="batchRunning && batchKind === 'join'"
          :disabled="batchRunning || batchJoinable.length === 0"
          @click="runBatch('join', selectedNodes)"
        >
          批量加入
        </NButton>
        <NButton
          size="small"
          type="primary"
          secondary
          :loading="batchRunning && batchKind === 'rejoin'"
          :disabled="batchRunning || batchRejoinable.length === 0"
          @click="runBatch('rejoin', selectedNodes)"
        >
          批量重新加入
        </NButton>
        <NButton
          size="small"
          type="warning"
          secondary
          :loading="batchRunning && batchKind === 'leave'"
          :disabled="batchRunning || batchLeavable.length === 0"
          @click="showBatchLeaveModal = true"
        >
          批量离开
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
        <NButton size="small" quaternary :disabled="batchRunning" @click="clearSelection">
          取消选择
        </NButton>
      </div>
      <NSpin v-if="loading && nodes.length === 0" style="padding: 60px" />

      <div v-else-if="filteredNodes.length === 0" class="empty-box">
        <NEmpty description="未找到匹配的主机节点" />
      </div>

      <div v-else class="node-list">
        <div
          v-for="row in pagedNodes"
          :key="row.host_id"
          :class="['node-row', { 'is-op-busy': isOpBusy(row.host_id) }]"
        >
          <!-- 0. 批量勾选列：28px 窄列，共享列宽不变（见 DESIGN.md §9.20） -->
          <div v-if="canWrite" class="col-check">
            <NCheckbox
              :checked="selectedIds.has(row.host_id)"
              :disabled="batchRunning"
              @update:checked="(v: boolean) => toggleRow(row.host_id, v)"
            />
          </div>

          <!-- 1. 纯色扁平主机状态圆点徽标 (去除彩色背景大 Logo) -->
          <div class="col-logo">
            <div class="host-avatar-box">
              <span class="status-dot-indicator" :class="{ 'is-online': row.agent_online, 'is-offline': !row.agent_online }"></span>
              <span class="host-avatar-text">{{ (row.hostname || 'H').slice(0, 2).toUpperCase() }}</span>
            </div>
          </div>

          <!-- 2. 主机名与物理 IP -->
          <div class="col-host">
            <div class="host-title-row">
              <NTooltip trigger="hover">
                <template #trigger>
                  <span class="host-name">{{ row.hostname || row.host_id.slice(0, 8) }}</span>
                </template>
                {{ row.hostname || row.host_id.slice(0, 8) }}
              </NTooltip>
              <NTag v-if="row.agent_online" size="tiny" :bordered="false" type="success">在线</NTag>
              <NTag v-else size="tiny" :bordered="false" type="error">离线</NTag>
            </div>
            <div class="host-phy-ip" title="物理网卡 IP">
              物理 IP: {{ row.internal_ip || row.public_ip || '-' }}
            </div>
          </div>

          <!-- 3. 组网状态 -->
          <div class="col-status">
            <div v-if="!row.agent_online" class="status-pill is-offline">
              主机离线
            </div>
            <div v-else-if="row.online" class="status-pill is-connected">
              <NIcon size="15" :component="CheckmarkCircleOutline" style="margin-right: 4px;" />
              已连接 WireGuard
            </div>
            <div v-else-if="row.installed" class="status-pill is-unjoined">
              <NIcon size="15" :component="CloseCircleOutline" style="margin-right: 4px;" />
              未加入网络
            </div>
            <div v-else class="status-pill is-not-installed">
              未安装客户端
            </div>
            <!-- 控制面已变更：该节点仍在旧控制面，重新加入后回到新控制面（组网 IP 不变） -->
            <NTag
              v-if="row.needs_rejoin"
              size="tiny"
              type="warning"
              :bordered="false"
              title="控制面地址已变更，该节点仍在旧控制面，重新加入后回到新控制面（组网 IP 不变）"
              style="margin-top: 4px"
            >
              需重新加入
            </NTag>
            <!-- 批量进度：执行期间逐行显示当前阶段，失败时显示原因（悬停看全文） -->
            <div
              v-if="opStatus[row.host_id]"
              class="op-progress"
              :class="[`is-${opStatus[row.host_id].phase}`, { 'is-warning': opStatus[row.host_id].phase === 'done' && !!opStatus[row.host_id].message }]"
              :title="opStatus[row.host_id].message || ''"
            >
              <template v-if="opStatus[row.host_id].phase === 'queued'">排队中…</template>
              <template v-else-if="opStatus[row.host_id].phase === 'installing'">安装中…</template>
              <template v-else-if="opStatus[row.host_id].phase === 'joining'">加入中…</template>
              <template v-else-if="opStatus[row.host_id].phase === 'leaving'">离开中…</template>
              <template v-else-if="opStatus[row.host_id].phase === 'done'">
                <template v-if="opStatus[row.host_id].message">已完成（告警）：{{ opStatus[row.host_id].message }}</template>
                <template v-else>已完成</template>
              </template>
              <template v-else>失败：{{ opStatus[row.host_id].message || '执行出错' }}</template>
            </div>
          </div>

          <!-- 4. 虚拟 IP -->
          <div class="col-ip">
            <div class="field-label">虚拟组网 IP (100.x.x.x)</div>
            <div
              v-if="row.ip"
              class="virtual-ip-tag"
              title="点击复制虚拟 IP"
              @click="copyText(row.ip, '虚拟 IP')"
            >
              <NIcon size="14" :component="CopyOutline" />
              <span>{{ row.ip }}</span>
            </div>
            <div v-else class="text-muted">-</div>
          </div>

          <!-- 5. 节点域名与客户端版本 -->
          <div class="col-node">
            <div class="field-label">节点内部域名 / 版本</div>
            <div v-if="row.installed" class="node-fqdn-box">
              <span class="fqdn-text" :title="row.node_name">{{ row.node_name || '-' }}</span>
              <span class="ver-text">{{ row.version ? `v${row.version}` : '' }}</span>
            </div>
            <div v-else class="text-muted">未部署客户端</div>
          </div>

          <!-- 6. 通道直连状态 -->
          <div class="col-derp">
            <div class="field-label">打洞通道</div>
            <div v-if="row.online">
              <NTag v-if="row.direct" size="small" type="success" :bordered="false">P2P 直连</NTag>
              <NTag v-else size="small" type="info" :bordered="false">{{ row.derp || 'DERP 转发' }}</NTag>
            </div>
            <div v-else class="text-muted">-</div>
          </div>

          <!-- 7. 操作按钮 -->
          <div class="col-actions">
            <!-- 未安装 -->
            <template v-if="!row.installed">
              <NButton
                size="small"
                type="primary"
                secondary
                :loading="installingIds[row.host_id]"
                :disabled="!row.agent_online"
                @click="handleInstall(row)"
              >
                <template #icon><NIcon :component="CloudUploadOutline" /></template>
                安装 Tailscale
              </NButton>
              <NButton
                size="small"
                quaternary
                :loading="checkingIds[row.host_id]"
                :disabled="!row.agent_online"
                @click="handleCheck(row)"
              >
                <template #icon><NIcon :component="RefreshOutline" /></template>
              </NButton>
            </template>

            <!-- 已安装但未连接 -->
            <template v-else-if="!row.online">
              <NButton
                size="small"
                type="primary"
                :disabled="!row.agent_online"
                @click="openJoinModal(row)"
              >
                <template #icon><NIcon :component="PlayOutline" /></template>
                加入组网
              </NButton>
              <NButton
                size="small"
                type="info"
                secondary
                :disabled="!row.agent_online"
                @click="openPingModal(row)"
              >
                <template #icon><NIcon :component="RadioOutline" /></template>
                Ping 测速
              </NButton>
              <NButton
                size="small"
                quaternary
                title="探测状态"
                aria-label="探测状态"
                :loading="checkingIds[row.host_id]"
                :disabled="!row.agent_online"
                @click="handleCheck(row)"
              >
                <template #icon><NIcon :component="RefreshOutline" /></template>
              </NButton>
            </template>

            <!-- 已在线已连接 -->
            <template v-else>
              <NButton
                v-if="row.needs_rejoin"
                size="small"
                type="primary"
                secondary
                :disabled="!row.agent_online"
                @click="openJoinModal(row)"
              >
                <template #icon><NIcon :component="PlayOutline" /></template>
                重新加入
              </NButton>
              <NButton
                size="small"
                type="info"
                secondary
                @click="openPingModal(row)"
              >
                <template #icon><NIcon :component="RadioOutline" /></template>
                Ping 测速
              </NButton>

              <NPopconfirm @positive-click="() => handleLeave(row, 'down')">
                <template #trigger>
                  <NButton size="small" type="warning" secondary :loading="leavingIds[row.host_id]">
                    断开
                  </NButton>
                </template>
                确认将主机 [{{ row.hostname }}] 从虚拟局域网断开吗？
              </NPopconfirm>

              <NButton
                size="small"
                quaternary
                :loading="checkingIds[row.host_id]"
                @click="handleCheck(row)"
              >
                <template #icon><NIcon :component="RefreshOutline" /></template>
              </NButton>
            </template>
          </div>
        </div>
      </div>
      <div v-if="filteredNodes.length > 0" class="table-pagination-bar">
        <NPagination
          :page="page"
          :page-size="pageSize"
          :item-count="filteredNodes.length"
          :page-sizes="pageSizes"
          :simple="isMobile"
          show-size-picker
          @update:page="handlePageChange"
          @update:page-size="handlePageSizeChange"
        />
      </div>
    </div>

    <!-- 弹窗 0: 批量离开组网（危险操作，弹窗内就地确认） -->
    <NModal
      v-model:show="showBatchLeaveModal"
      preset="card"
      title="批量离开组网"
      style="width: 520px; max-width: 90vw"
    >
      <div class="batch-leave-body">
        <NAlert type="warning" :bordered="false">
          确认将以下 {{ batchLeavable.length }} 台主机从虚拟局域网断开吗？断开后主机不再能通过虚拟组网 IP 访问，Tailscale 客户端保留在主机上，可随时重新加入。
        </NAlert>
        <div class="batch-leave-list">
          <div v-for="n in batchLeavable.slice(0, 5)" :key="n.host_id" class="batch-leave-item">
            {{ n.hostname }}<span class="batch-leave-ip">{{ n.ip ? `（${n.ip}）` : '' }}</span>
          </div>
          <div v-if="batchLeavable.length > 5" class="batch-leave-item muted">
            等 {{ batchLeavable.length - 5 }} 台…
          </div>
        </div>
        <div v-if="selectedNodes.length > batchLeavable.length" class="batch-leave-note">
          另有 {{ selectedNodes.length - batchLeavable.length }} 台因离线或未加入组网不在本次操作范围内。
        </div>
      </div>
      <template #footer>
        <NSpace justify="end">
          <NButton @click="showBatchLeaveModal = false">取消</NButton>
          <NButton type="warning" @click="confirmBatchLeave">
            确认离开（{{ batchLeavable.length }} 台）
          </NButton>
        </NSpace>
      </template>
    </NModal>

    <!-- 弹窗 1: 控制面设置 -->
    <NModal
      v-model:show="showConfigModal"
      preset="card"
      title="组网控制面配置 (Headscale / Tailscale)"
      style="width: 540px; max-width: 90vw"
    >
      <NForm label-placement="top" autocomplete="off">
        <NFormItem label="控制面类型" required>
          <NSelect
            v-model:value="config.control_plane"
            :options="[
              { label: '自建 Headscale (完全自控自托管)', value: 'headscale' },
              { label: 'Tailscale 官方控制面 (login.tailscale.com)', value: 'tailscale' },
            ]"
          />
        </NFormItem>

        <NFormItem
          v-if="config.control_plane === 'headscale'"
          label="Headscale 服务端地址 (Login Server URL)"
          required
        >
          <NInput
            v-model:value="config.server_url"
            :input-props="{ autocomplete: 'off' }"
            placeholder="例如: http://<公网IP>:18090"
          />
        </NFormItem>

        <!-- 控制面可达性：打开弹窗即测一次，保存时服务端再校验一次 -->
        <div v-if="config.control_plane === 'headscale' && config.server_url" class="cp-health">
          <NButton size="small" secondary :loading="checkingHealth" @click="checkControlPlaneHealth">
            检测连通性
          </NButton>
          <span v-if="checkingHealth" class="cp-health-text">检测中…</span>
          <span v-else-if="controlPlaneHealth" class="cp-health-text">
            <template v-if="controlPlaneHealth.reachable && controlPlaneHealth.is_headscale">
              控制面可达（Headscale，延迟 {{ controlPlaneHealth.latency_ms }}ms）
            </template>
            <template v-else-if="controlPlaneHealth.reachable">
              地址可达，但未识别为 Headscale（/key 与 /health 均未通过）
            </template>
            <template v-else>
              控制面不可达：{{ controlPlaneHealth.error || '连接失败' }}
            </template>
            <span class="text-muted">（检测于 {{ fmtDateTime(controlPlaneHealth.checked_at) }}）</span>
          </span>
          <span v-else class="cp-health-text text-muted">尚未检测</span>
        </div>

        <NFormItem label="预设 Auth Key (节点一键入网密钥)">
          <NInput
            v-model:value="config.auth_key"
            type="password"
            show-password-on="click"
            :input-props="{ autocomplete: 'new-password' }"
            :placeholder="authKeySet ? '已设置，留空保持不变，输入新值则替换' : '例如: hskey-auth-xxxxxxx'"
          />
          <div v-if="config.control_plane === 'headscale'" class="authkey-hint">
            密钥属于某台 Headscale 实例：到应用中心该 Headscale 应用的详情页「预授权密钥」卡片生成，可一键写入这里。
          </div>
        </NFormItem>

        <NFormItem label="自动接受子网路由 (--accept-routes)">
          <NSwitch v-model:value="config.accept_routes" />
        </NFormItem>

        <NFormItem label="允许作为公网出口网关 (--advertise-exit-node)">
          <NSwitch v-model:value="config.advertise_exit_node" />
        </NFormItem>

        <NFormItem label="Linux 防火墙模式 (--netfilter-mode)">
          <NSelect
            v-model:value="config.netfilter_mode"
            :options="NETFILTER_MODE_OPTIONS"
          />
          <template #feedback>
            阿里云 ECS 等内网 DNS（100.100.2.136）与 Tailscale 同处 100.64.0.0/10，默认「自动检测」会在普通 Linux 节点自动切换为 off 避免断网
          </template>
        </NFormItem>

        <NAlert type="info" :bordered="false">
          提示：配置保存后，所有主机在执行「加入组网」时将默认使用上述控制端地址与预设密钥。地址变更后，已入网主机会标记为「需重新加入」，重新加入不重置节点身份、组网 IP 不变。
        </NAlert>
      </NForm>

      <template #footer>
        <NSpace justify="end">
          <NButton @click="showConfigModal = false">取消</NButton>
          <NButton type="primary" :loading="savingConfig" @click="saveConfig()">
            保存配置
          </NButton>
        </NSpace>
      </template>
    </NModal>

    <!-- 弹窗 1b: 控制面不可达，强制保存确认 -->
    <NModal
      v-model:show="showForceSaveModal"
      preset="card"
      title="控制面不可达，仍要保存？"
      style="width: 520px; max-width: 90vw"
    >
      <NAlert type="warning" :bordered="false">
        {{ forceSaveError }}。保存后该地址将作为新的登录服务器，但节点加入组网时会失败，直到控制面恢复可用。
      </NAlert>
      <div class="force-save-note">
        建议先检查 Headscale 服务是否在运行、防火墙是否放行对应端口，确认无误后再保存；确实要先把地址改过去时，可点「仍要保存」。
      </div>
      <template #footer>
        <NSpace justify="end">
          <NButton @click="showForceSaveModal = false">取消</NButton>
          <NButton type="warning" :loading="savingConfig" @click="saveConfig(true)">
            仍要保存
          </NButton>
        </NSpace>
      </template>
    </NModal>

    <!-- 弹窗 2: 加入网络 -->
    <NModal
      v-model:show="showJoinModal"
      preset="card"
      :title="`加入异地组网: ${targetNode?.hostname || ''}`"
      style="width: 520px; max-width: 90vw"
    >
      <NForm v-if="targetNode" label-placement="top" autocomplete="off">
        <NFormItem label="Auth Key (入网预授权密钥)">
          <NInput
            v-model:value="joinForm.auth_key"
            type="password"
            show-password-on="click"
            :input-props="{ autocomplete: 'new-password' }"
            placeholder="留空则使用全局预设密钥"
          />
        </NFormItem>

        <NFormItem
          v-if="config.control_plane === 'headscale'"
          label="Login Server (Headscale 节点接入地址)"
        >
          <NInput
            v-model:value="joinForm.server_url"
            :input-props="{ autocomplete: 'off' }"
            placeholder="留空则复用全局配置地址"
          />
        </NFormItem>

        <NFormItem label="接受其他节点广播的局域网路由 (--accept-routes)">
          <NSwitch v-model:value="joinForm.accept_routes" />
        </NFormItem>

        <NFormItem label="广播本机局域网子网 (可选，例如: 192.168.1.0/24)">
          <NInput
            v-model:value="joinForm.advertise_routes"
            :input-props="{ autocomplete: 'off' }"
            placeholder="留空表示不广播子网路由，多段用逗号分隔"
          />
        </NFormItem>

        <NFormItem
          v-if="!(targetNode.os || '').toLowerCase().includes('windows')"
          label="Linux 防火墙模式 (--netfilter-mode)"
        >
          <NSelect
            v-model:value="joinForm.netfilter_mode"
            :options="NETFILTER_MODE_OPTIONS"
          />
          <template #feedback>
            自动检测会在入网前检查宿主机 DNS/路由是否使用 100.64.0.0/10（如阿里云内网 DNS），普通节点自动关闭接管以防断网
          </template>
        </NFormItem>

        <NFormItem>
          <template #label>
            重置节点状态 (--reset)
            <NText depth="3" style="font-weight: normal; margin-left: 6px; font-size: 12px">
              默认关闭。开启后会丢弃原节点身份重新注册，组网 IP 会发生变化
            </NText>
          </template>
          <NSwitch v-model:value="joinForm.reset" />
        </NFormItem>
      </NForm>

      <template #footer>
        <NSpace justify="end">
          <NButton @click="showJoinModal = false">取消</NButton>
          <NButton type="primary" :loading="joining" @click="doJoin">
            确认连接 Up
          </NButton>
        </NSpace>
      </template>
    </NModal>

    <!-- 弹窗 3: Ping 测速 -->
    <NModal
      v-model:show="showPingModal"
      preset="card"
      :title="`节点连通性测速 (源: ${pingSourceNode?.hostname || ''})`"
      style="width: 560px; max-width: 90vw"
    >
      <NForm label-placement="top">
        <NFormItem label="目标虚拟 IP 或主机名" required>
          <NInput
            v-model:value="pingTarget"
            placeholder="输入 100.x.x.x 虚拟 IP 或节点名"
          />
        </NFormItem>

        <NButton
          type="primary"
          :loading="pinging"
          style="width: 100%; margin-bottom: 12px"
          @click="doPing"
        >
          <template #icon><NIcon :component="RadioOutline" /></template>
          开始探测打洞链路 (tailscale ping)
        </NButton>

        <div v-if="pingResult" class="ping-result-box">
          <div class="result-header">
            <NTag :type="pingResult.ok ? 'success' : 'error'" size="small">
              {{ pingResult.ok ? (pingResult.direct ? '连通 (P2P 直连)' : '连通 (DERP 中继)') : '探测超时或失败' }}
            </NTag>
            <span v-if="pingResult.latency_ms > 0" class="latency-tag">
              往返耗时: {{ pingResult.latency_ms }} ms
            </span>
            <NTag v-if="pingResult.derp" size="small" type="info">
              链路: {{ pingResult.derp }}
            </NTag>
          </div>
          <NAlert
            v-if="pingResult.hint || pingResult.error"
            :type="pingResult.ok ? 'warning' : 'error'"
            size="small"
            style="margin-bottom: 8px"
            :show-icon="true"
          >
            {{ pingResult.hint }}
            <template v-if="pingResult.error">
              <br />{{ pingResult.error }}
            </template>
          </NAlert>
          <pre class="ping-output">{{ pingResult.output || '(命令无输出)' }}</pre>
        </div>
      </NForm>

      <template #footer>
        <NSpace justify="end">
          <NButton @click="showPingModal = false">关闭</NButton>
        </NSpace>
      </template>
    </NModal>
  </div>
</template>

<style scoped lang="scss">
.network-view {
  gap: 12px;
  overflow-y: auto;
}

.network-header {
  display: flex;
  justify-content: space-between;
  align-items: flex-start;
  gap: 16px;
  flex-wrap: wrap;

  .header-left {
    .title-wrap {
      display: flex;
      align-items: center;
      gap: 10px;

      .page-title {
        margin: 0;
        font-size: 18px;
        font-weight: 600;
        color: var(--text-primary);
      }
    }

    .page-desc {
      margin: 6px 0 0;
      font-size: 13px;
      color: var(--n-text-color-3);
      max-width: 680px;
      line-height: 1.5;
    }
  }

  .header-right {
    display: flex;
    align-items: center;

    // 服务地址过长时截断，完整地址由 title 承载
    .server-url-tag {
      max-width: 260px;

      :deep(.n-tag__content) {
        min-width: 0;
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
      }
    }
  }
}

.network-toolbar {
  display: flex;
  justify-content: space-between;
  align-items: center;

  .filter-pills {
    display: flex;
    background: var(--bg-card);
    border: 1px solid var(--border-color);
    border-radius: 8px;
    padding: 3px;
    gap: 4px;

    .pill-btn {
      background: transparent;
      border: none;
      outline: none;
      cursor: pointer;
      font-size: 12px;
      padding: 4px 10px;
      border-radius: 6px;
      color: var(--n-text-color-2);
      transition: all 0.2s;

      &:hover {
        color: var(--n-text-color-1);
      }

      &.active {
        background: var(--n-color-hover);
        color: var(--n-primary-color);
        font-weight: 600;
      }
    }
  }
}

// 批量操作栏：有勾选时出现，贴在筛选条下方、列表上方
.batch-bar {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
  background: var(--bg-card);
  border: 1px solid var(--border-color);
  border-radius: 8px;
  padding: 8px 12px;

  .batch-info {
    font-size: 13px;
    font-weight: 600;
    color: var(--text-primary);
  }

  .batch-summary {
    font-size: 12px;
    color: var(--text-secondary);
  }
}

// 控制面可达性检测行（控制面设置弹窗内，地址输入框下方）
.cp-health {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
  margin-bottom: 18px;

  .cp-health-text {
    font-size: 12px;
    color: var(--text-secondary);
  }
}

// 强制保存确认弹窗内的补充说明
.force-save-note {
  margin-top: 12px;
  font-size: 13px;
  line-height: 1.5;
  color: var(--text-secondary);
}

// 预设 Auth Key 下方的指引：密钥在 Headscale 应用详情页生成（不在此处生成）
.authkey-hint {
  margin-top: 6px;
  font-size: 12px;
  line-height: 1.5;
  color: var(--text-secondary);
}

// 批量离开确认弹窗：目标清单内部滚动，行数多也不撑出视口（DESIGN.md §9.22）
.batch-leave-body {
  display: flex;
  flex-direction: column;
  gap: 12px;

  .batch-leave-list {
    max-height: 180px;
    overflow-y: auto;
    border: 1px solid var(--border-color);
    border-radius: 6px;
    padding: 4px 12px;
  }

  .batch-leave-item {
    font-size: 13px;
    padding: 6px 0;
    border-bottom: 1px solid var(--border-color);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;

    &:last-child {
      border-bottom: none;
    }

    &.muted {
      color: var(--text-secondary);
    }
  }

  .batch-leave-ip {
    color: var(--text-secondary);
  }

  .batch-leave-note {
    font-size: 12px;
    color: var(--text-secondary);
  }
}

.network-card-wrap {
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
  gap: 12px;
  background: var(--bg-card);
  border: 1px solid var(--border-color);
  border-radius: 8px;
  padding: var(--card-padding);
  overflow: hidden;

  // 抵消卡片左右与底部 padding，让分隔线通栏且分页组件在底栏内严格垂直居中
  .table-pagination-bar {
    margin: 0 calc(var(--card-padding) * -1) calc(var(--card-padding) * -1);
    padding: 10px var(--card-padding);
  }

  .empty-box {
    padding: 60px 20px;
    display: flex;
    justify-content: center;
  }

  // 数据区滚动：列表吃掉卡片剩余高度、内部滚动，分页条固定在卡片底部（见 DESIGN.md §9.4）。
  .node-list {
    flex: 1;
    min-height: 0;
    overflow-y: auto;
    display: flex;
    flex-direction: column;

    .node-row {
      display: flex;
      align-items: center;
      padding: 18px 12px;
      border-bottom: 1px solid var(--border-color);
      transition: background-color 0.15s ease;

      &:hover {
        background-color: var(--hover-bg, rgba(99, 102, 241, 0.04));
      }

      &:last-child {
        border-bottom: none;
      }

      // 批量执行中的行：操作列整体置灰禁用，防单机操作与批量并发冲突
      &.is-op-busy {
        .col-actions {
          pointer-events: none;
          opacity: 0.5;
        }
      }

      .col-check {
        flex: 0 0 28px;
        min-width: 0;
        display: flex;
        align-items: center;
      }

      .col-logo {
        flex: 0 0 54px;
        display: flex;
        align-items: center;

        .host-avatar-box {
          position: relative;
          width: 38px;
          height: 38px;
          border-radius: 8px;
          background: var(--bg-card-subtle);
          border: 1px solid var(--border-color);
          display: flex;
          align-items: center;
          justify-content: center;

          .host-avatar-text {
            font-size: 13px;
            font-weight: 700;
            color: var(--text-secondary);
            letter-spacing: 0.5px;
          }

          .status-dot-indicator {
            position: absolute;
            bottom: -2px;
            right: -2px;
            width: 9px;
            height: 9px;
            border-radius: 50%;
            border: 2px solid var(--bg-card);

            &.is-online {
              background-color: #10b981;
            }

            &.is-offline {
              background-color: #94a3b8;
            }
          }
        }
      }

      // 主机名列：与主机列表 .col-host-info 同款，min-width: 0 锁死 190px 列宽，
      // 长主机名只在列内截断、不得撑大列宽顶偏后面各列（见 DESIGN.md §9.20）。
      .col-host {
        flex: 0 0 190px;
        min-width: 0;
        display: flex;
        flex-direction: column;
        gap: 4px;
        padding-right: 12px;

        .host-title-row {
          display: flex;
          align-items: center;
          gap: 6px;
          min-width: 0;

          :deep(.n-tag) {
            flex-shrink: 0;
          }

          .host-name {
            flex: 1;
            min-width: 0;
            font-weight: 600;
            font-size: 15px;
            color: var(--text-primary);
            white-space: nowrap;
            overflow: hidden;
            text-overflow: ellipsis;
          }
        }

        .host-phy-ip {
          font-size: 12px;
          color: var(--text-secondary);
        }
      }

      .col-status {
        flex: 0 0 170px;
        min-width: 0;
        display: flex;
        flex-direction: column;
        align-items: flex-start;
        justify-content: center;
        gap: 4px;
        padding-right: 12px;

        .status-pill {
          display: inline-flex;
          align-items: center;
          padding: 4px 14px;
          border-radius: 14px;
          font-size: 12px;
          font-weight: 500;

          &.is-connected {
            background-color: #e6f8f0;
            color: #059669;
          }

          &.is-unjoined {
            background-color: #fef3c7;
            color: #d97706;
          }

          &.is-not-installed,
          &.is-offline {
            background-color: rgba(148, 163, 184, 0.15);
            color: #94a3b8;
          }
        }

        // 批量进度行：单行省略号、失败原因悬停看全文
        .op-progress {
          font-size: 12px;
          max-width: 100%;
          white-space: nowrap;
          overflow: hidden;
          text-overflow: ellipsis;

          &.is-queued,
          &.is-installing,
          &.is-joining,
          &.is-leaving {
            color: #3b82f6;
          }

          &.is-done {
            color: #059669;

            &.is-warning {
              color: #d97706;
            }
          }

          &.is-failed {
            color: #dc2626;
          }
        }
      }

      .col-ip {
        flex: 0 0 200px;
        min-width: 0;
        display: flex;
        flex-direction: column;
        gap: 3px;
        padding-right: 12px;

        .field-label {
          font-size: 11px;
          color: var(--text-tertiary, #8c8c8c);
        }

        .virtual-ip-tag {
          display: inline-flex;
          align-items: center;
          gap: 6px;
          cursor: pointer;
          font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
          font-size: 13px;
          font-weight: 600;
          color: #10b981;
          padding: 2px 6px;
          border-radius: 4px;
          width: fit-content;
          transition: all 0.15s;

          &:hover {
            background-color: rgba(16, 185, 129, 0.1);
            color: #059669;
          }
        }
      }

      .col-node {
        flex: 1;
        min-width: 0;
        display: flex;
        flex-direction: column;
        gap: 3px;
        padding-right: 12px;

        .field-label {
          font-size: 11px;
          color: var(--text-tertiary, #8c8c8c);
        }

        // 域名与版本同一行：域名过长时只在列内截断（单行省略号），版本不被挤掉；
        // 此前两者均无任何截断样式，长域名会换行两行、窄视口下溢出盖住后面的列。
        .node-fqdn-box {
          display: flex;
          align-items: baseline;
          gap: 6px;
          min-width: 0;

          .fqdn-text {
            flex: 1;
            min-width: 0;
            font-size: 12.5px;
            font-weight: 500;
            color: var(--text-primary);
            white-space: nowrap;
            overflow: hidden;
            text-overflow: ellipsis;
          }

          .ver-text {
            flex-shrink: 0;
            font-size: 11px;
            color: var(--text-secondary);
          }
        }
      }

      .col-derp {
        flex: 0 0 130px;
        min-width: 0;
        display: flex;
        flex-direction: column;
        gap: 3px;
        padding-right: 12px;

        .field-label {
          font-size: 11px;
          color: var(--text-tertiary, #8c8c8c);
        }
      }

      .col-actions {
        flex: 0 0 272px;
        min-width: 0;
        display: flex;
        align-items: center;
        justify-content: flex-end;
        gap: 8px;
        white-space: nowrap;
      }
    }
  }
}

.text-muted {
  color: var(--n-text-color-3);
  font-size: 12px;
}

.text-success {
  color: #10b981;
}

.text-info {
  color: #3b82f6;
}

.ping-result-box {
  background: var(--bg-card-subtle);
  border: 1px solid var(--border-color);
  border-radius: 6px;
  padding: 10px;

  .result-header {
    display: flex;
    align-items: center;
    gap: 8px;
    margin-bottom: 8px;

    .latency-tag {
      font-size: 12px;
      font-weight: 600;
      color: #10b981;
    }
  }

  .ping-output {
    margin: 0;
    font-family: monospace;
    font-size: 12px;
    white-space: pre-wrap;
    word-break: break-all;
    max-height: 180px;
    overflow-y: auto;
    color: var(--n-text-color-2);
  }
}
</style>
