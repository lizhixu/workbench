<script setup lang="ts">
import { ref, onMounted, onUnmounted, watch } from 'vue'
import {
  NCard, NSpace, NTag, NButton, NInput, NSelect, NSwitch, NAlert, NPopconfirm,
  NIcon, useMessage, NDescriptions, NDescriptionsItem, NDivider, NSpin, NForm, NFormItem,
  NModal, NText,
} from 'naive-ui'
import {
  GitNetworkOutline, RefreshOutline, CheckmarkCircleOutline,
  PlayOutline, CloudUploadOutline, RadioOutline,
  CopyOutline, SwapHorizontalOutline,
} from '@vicons/ionicons5'
import {
  checkNetworkNode, startInstallNetworkNode, startJoinNetworkNode, runNetworkTask,
  leaveNetworkNode,
  pingNetworkNode, getNetworkConfig, NETFILTER_MODE_OPTIONS,
  type NetworkNode, type NetworkConfig, type PingResult, type NetfilterMode,
} from '../../api/network'
import { copyToClipboard } from '../../utils/clipboard'
import OpsTunnelModal from '../tunnels/OpsTunnelModal.vue'

const props = defineProps<{
  hostId: string
  hostname?: string
  os?: string
}>()

const message = useMessage()
const loading = ref(true)
let reqSeq = 0
let isUnmounted = false
onUnmounted(() => { isUnmounted = true; reqSeq++ })
const node = ref<NetworkNode | null>(null)
const config = ref<NetworkConfig | null>(null)

const checking = ref(false)
const installing = ref(false)
const joining = ref(false)
const leaving = ref(false)

// 加入网络弹窗
const showJoinModal = ref(false)
const joinForm = ref({
  auth_key: '',
  server_url: '',
  accept_routes: true,
  advertise_routes: '',
  advertise_exit_node: false,
  netfilter_mode: 'auto' as NetfilterMode,
  reset: false,
})

// Ping 测速弹窗
const showPingModal = ref(false)
const pingTarget = ref('100.64.0.1')
const pinging = ref(false)
const pingResult = ref<PingResult | null>(null)

// 按需运维隧道入口（kubectl port-forward 式，与是否组网无关）
const showTunnel = ref(false)

async function copyText(text: string, label: string) {
  if (!text) return
  const ok = await copyToClipboard(text)
  if (ok) {
    message.success(`已复制${label}: ${text}`)
  } else {
    message.warning('复制失败')
  }
}

// DERP 中继地域码说明：`tailscale status --json` 的 Self.Relay 是裸地域码
// （如 lax / syd / tok），表示当前经哪座 DERP 中继服务器转发；直连时不展示。
// 地域码本身是标识（如机场代码），不硬编码映射城市名：自建 Headscale / DERP
// 可使用自定义地域码，原文保留在括号内。
function derpLabel(derp?: string): string {
  if (!derp) return 'DERP 转发'
  const code = derp
    .replace(/^DERP\(/i, '')
    .replace(/\)\s*中继\s*$/, '')
    .replace(/\)$/, '')
    .trim()
  if (!code || /^direct$/i.test(code)) return 'DERP 转发'
  return `DERP 中继（${code}）`
}

async function loadData() {
  const targetHostId = props.hostId
  const seq = ++reqSeq
  loading.value = true
  try {
    const [cfg, st] = await Promise.all([
      getNetworkConfig().catch(() => null),
      checkNetworkNode(targetHostId).catch(() => null),
    ])
    if (isUnmounted || seq !== reqSeq || targetHostId !== props.hostId) return
    config.value = cfg
    node.value = st
  } catch (e: any) {
    if (isUnmounted || seq !== reqSeq || targetHostId !== props.hostId) return
    message.error(e.message || '加载组网状态失败')
  } finally {
    if (!isUnmounted && seq === reqSeq) loading.value = false
  }
}
watch(() => props.hostId, () => { node.value = null; config.value = null; void loadData() })

async function handleCheck() {
  checking.value = true
  try {
    const updated = await checkNetworkNode(props.hostId)
    node.value = updated
    if (updated.online) {
      message.success(`组网正常连接中 (${updated.ip})`)
    } else if (updated.installed) {
      message.info('已安装 Tailscale，尚未加入网络')
    } else {
      message.warning('未检测到 Tailscale 客户端')
    }
  } catch (e: any) {
    message.error(`探活失败: ${e.message}`)
  } finally {
    checking.value = false
  }
}

async function handleInstall() {
  installing.value = true
  try {
    // 异步任务：POST 拿 task_id 后轮询直至终态，不再挂 300 秒长请求
    // （会被 Cloudflare 代理 100 秒切断而假超时）。
    await runNetworkTask(props.hostId, () => startInstallNetworkNode(props.hostId))
    message.success('安装成功')
    await handleCheck()
  } catch (e: any) {
    message.error(`安装失败: ${e.message}`)
  } finally {
    installing.value = false
  }
}

function openJoinModal() {
  joinForm.value = {
    auth_key: config.value?.auth_key || '',
    server_url: config.value?.server_url || '',
    accept_routes: config.value?.accept_routes ?? true,
    advertise_routes: '',
    advertise_exit_node: config.value?.advertise_exit_node ?? false,
    netfilter_mode: config.value?.netfilter_mode || 'auto',
    reset: false,
  }
  showJoinModal.value = true
}

async function doJoin() {
  // 留空时由服务端回退到全局预设 Auth Key（GET 不回显密钥，无法预填）。
  joining.value = true
  try {
    const task = await runNetworkTask(props.hostId, () =>
      startJoinNetworkNode(props.hostId, {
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
      message.success(task.message || '成功加入虚拟局域网！', { duration: 6000 })
    } else {
      message.success(task.message || '成功加入虚拟局域网！')
    }
    if (task.warning) {
      message.warning(task.warning, { duration: 10000 })
    }
    showJoinModal.value = false
    await handleCheck()
  } catch (e: any) {
    message.error(`加入失败: ${e.message}`)
  } finally {
    joining.value = false
  }
}

async function handleLeave(action: 'down' | 'logout') {
  leaving.value = true
  try {
    const res = await leaveNetworkNode(props.hostId, action)
    message.success(res.message)
    await handleCheck()
  } catch (e: any) {
    message.error(`操作失败: ${e.message}`)
  } finally {
    leaving.value = false
  }
}

function openPing() {
  pingResult.value = null
  showPingModal.value = true
}

async function doPing() {
  if (!pingTarget.value.trim()) {
    message.warning('请输入要探测的目标虚拟 IP')
    return
  }
  pinging.value = true
  pingResult.value = null
  try {
    const res = await pingNetworkNode(props.hostId, pingTarget.value.trim(), 3)
    pingResult.value = res
  } catch (e: any) {
    message.error(`Ping 测速失败: ${e.message}`)
  } finally {
    pinging.value = false
  }
}

onMounted(loadData)
</script>

<template>
  <div class="host-network-pane">
    <NSpin v-if="loading" style="padding: 40px" />

    <div v-else class="network-content">
      <!-- 状态概览卡片 -->
      <NCard :bordered="false" class="overview-card">
        <div class="header-box">
          <div class="left-box">
            <div class="title-row">
              <NIcon size="20" color="#10b981"><GitNetworkOutline /></NIcon>
              <h3 class="pane-title">异地组网状态 (Tailscale / Headscale)</h3>
              <NTag v-if="node?.online" type="success" size="small" round :bordered="false">
                <template #icon><NIcon :component="CheckmarkCircleOutline" /></template>
                已建立 WireGuard 安全连接
              </NTag>
              <NTag v-else-if="node?.installed" type="warning" size="small" round :bordered="false">
                已部署客户端 · 未加入网络
              </NTag>
              <NTag v-else type="default" size="small" round :bordered="false">
                未部署 Tailscale 客户端
              </NTag>
            </div>
            <p class="pane-desc tip-hint">
              无公网 IP 节点之间自动打洞加密直连，通过虚拟网段 (100.64.0.0/10) 实现跨机房、家庭内网免端口映射互通。
            </p>
          </div>

          <div class="action-box">
            <NSpace :size="8">
              <NButton v-if="!node?.installed" type="primary" :loading="installing" @click="handleInstall">
                <template #icon><NIcon :component="CloudUploadOutline" /></template>
                一键安装 Tailscale
              </NButton>

              <template v-else-if="!node?.online">
                <NButton type="primary" @click="openJoinModal">
                  <template #icon><NIcon :component="PlayOutline" /></template>
                  一键连接 Up
                </NButton>
                <NButton type="info" secondary @click="openPing">
                  <template #icon><NIcon :component="RadioOutline" /></template>
                  Ping 测速
                </NButton>
              </template>

              <template v-else>
                <NButton type="info" secondary @click="openPing">
                  <template #icon><NIcon :component="RadioOutline" /></template>
                  Ping 测速
                </NButton>

                <NPopconfirm @positive-click="() => handleLeave('down')">
                  <template #trigger>
                    <NButton type="warning" secondary :loading="leaving">
                      断开连接
                    </NButton>
                  </template>
                  确认暂时断开本机的虚拟局域网连接 (tailscale down) 吗？
                </NPopconfirm>

                <NDivider vertical class="action-divider" />

                <NPopconfirm @positive-click="() => handleLeave('logout')">
                  <template #trigger>
                    <NButton type="error" quaternary :loading="leaving">
                      注销节点
                    </NButton>
                  </template>
                  确认注销本机节点并清除授权凭证吗？
                </NPopconfirm>
              </template>

              <NButton quaternary :loading="checking" @click="handleCheck">
                <template #icon><NIcon :component="RefreshOutline" /></template>
                探测状态
              </NButton>

              <NButton secondary type="tertiary" @click="showTunnel = true">
                <template #icon><NIcon :component="SwapHorizontalOutline" /></template>
                临时隧道
              </NButton>
            </NSpace>
          </div>
        </div>

        <NDescriptions :columns="3" label-placement="left" class="info-grid">
          <NDescriptionsItem label="虚拟 IPv4">
            <span v-if="node?.ip" class="mono-ip is-clickable" title="点击复制虚拟 IP" @click="copyText(node.ip, '虚拟 IP')">
              {{ node.ip }}
              <NIcon size="13"><CopyOutline /></NIcon>
            </span>
            <span v-else class="text-muted">未分配</span>
          </NDescriptionsItem>

          <NDescriptionsItem label="虚拟 IPv6">
            <span v-if="node?.ipv6" class="mono-text">{{ node.ipv6 }}</span>
            <span v-else class="text-muted">-</span>
          </NDescriptionsItem>

          <NDescriptionsItem label="节点内部域名">
            <span v-if="node?.node_name" class="mono-text">{{ node.node_name }}</span>
            <span v-else class="text-muted">-</span>
          </NDescriptionsItem>

          <NDescriptionsItem label="Tailscale 版本">
            <span v-if="node?.version">v{{ node.version }}</span>
            <span v-else class="text-muted">未安装</span>
          </NDescriptionsItem>

          <NDescriptionsItem label="打洞直连状态">
            <span v-if="!node?.online" class="text-muted">-</span>
            <span v-else-if="node?.direct" class="text-success font-semibold">P2P 直连</span>
            <span v-else class="text-info">{{ derpLabel(node?.derp) }}</span>
          </NDescriptionsItem>

          <NDescriptionsItem label="控制面地址">
            <span v-if="config?.server_url" class="mono-text">{{ config.server_url }}</span>
            <span v-else class="text-muted">Tailscale 官方控制面</span>
          </NDescriptionsItem>
        </NDescriptions>

        <NAlert v-if="node?.error_message && !node.online" type="warning" class="error-alert">
          {{ node.error_message }}
        </NAlert>
      </NCard>
    </div>

    <!-- 加入网络 Modal -->
    <NModal
      v-model:show="showJoinModal"
      preset="card"
      title="加入异地虚拟局域网"
      style="width: 520px; max-width: 90vw"
    >
      <NForm label-placement="top" autocomplete="off">
        <NFormItem label="Auth Key (预授权入网密钥)" required>
          <NInput
            v-model:value="joinForm.auth_key"
            type="password"
            show-password-on="click"
            :input-props="{ autocomplete: 'new-password' }"
            placeholder="留空则使用全局预设密钥"
          />
        </NFormItem>

        <NFormItem label="Login Server (控制端接入地址)">
          <NInput
            v-model:value="joinForm.server_url"
            :input-props="{ autocomplete: 'off' }"
            placeholder="留空默认使用全局预设地址"
          />
        </NFormItem>

        <NFormItem label="自动接受其他节点广播的局域网路由 (--accept-routes)">
          <NSwitch v-model:value="joinForm.accept_routes" />
        </NFormItem>

        <NFormItem label="广播本机局域网子网 (可选，例如: 192.168.1.0/24)">
          <NInput
            v-model:value="joinForm.advertise_routes"
            :input-props="{ autocomplete: 'off' }"
            placeholder="留空表示不广播子网路由"
          />
        </NFormItem>

        <NFormItem
          v-if="!(props.os || '').toLowerCase().includes('windows')"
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

    <!-- Ping 测速 Modal -->
    <NModal
      v-model:show="showPingModal"
      preset="card"
      title="WireGuard 链路 Ping 测速"
      style="width: 540px; max-width: 90vw"
    >
      <NForm label-placement="top">
        <NFormItem label="目标节点虚拟 IP (100.x.x.x) 或节点名" required>
          <NInput
            v-model:value="pingTarget"
            placeholder="例如: 100.64.0.2"
          />
        </NFormItem>

        <NButton
          type="primary"
          :loading="pinging"
          style="width: 100%; margin-bottom: 12px"
          @click="doPing"
        >
          <template #icon><NIcon :component="RadioOutline" /></template>
          开始打洞链路探测 (tailscale ping)
        </NButton>

        <div v-if="pingResult" class="ping-box">
          <div class="result-bar">
            <NTag :type="pingResult.ok ? 'success' : 'error'" size="small">
              {{ pingResult.ok ? (pingResult.direct ? '连通 (P2P 直连)' : '连通 (DERP 中继)') : '探测超时或失败' }}
            </NTag>
            <span v-if="pingResult.latency_ms > 0" class="latency-lbl">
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
          <pre class="ping-raw">{{ pingResult.output || '(命令无输出)' }}</pre>
        </div>
      </NForm>

      <template #footer>
        <NSpace justify="end">
          <NButton @click="showPingModal = false">关闭</NButton>
        </NSpace>
      </template>
    </NModal>

    <!-- 按需运维隧道入口：生成 watchmanctl 命令并可管理本人隧道 -->
    <OpsTunnelModal
      v-model:show="showTunnel"
      :prefill="{ hostId, hostname, port: 8080 }"
    />
  </div>
</template>

<style scoped lang="scss">
.host-network-pane {
  display: flex;
  flex-direction: column;
  height: 100%;
  min-height: 0;

  .network-content {
    display: flex;
    flex-direction: column;
    gap: 16px;
  }

  .overview-card {
    background: var(--bg-card);
    border: 1px solid var(--border-color);
    border-radius: 8px;
    padding: 16px;

    .header-box {
      display: flex;
      justify-content: space-between;
      align-items: flex-start;
      margin-bottom: 16px;
      gap: 16px;
      flex-wrap: wrap;

      .title-row {
        display: flex;
        align-items: center;
        gap: 10px;

        .pane-title {
          margin: 0;
          font-size: 16px;
          font-weight: 700;
        }
      }

      .pane-desc {
        margin: 6px 0 0;
        font-size: 12px;
        color: var(--n-text-color-3);
        max-width: 600px;
        line-height: 1.5;
        text-wrap: balance;
      }
    }

    .info-grid {
      margin-top: 12px;
      background: var(--n-color-modal);
      padding: 12px 16px;
      border-radius: 6px;
      border: 1px solid var(--n-border-color);
    }

    .error-alert {
      margin-top: 12px;
    }
  }
}

.mono-ip {
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
  font-weight: 600;
  color: #10b981;
  display: inline-flex;
  align-items: center;
  gap: 4px;

  &.is-clickable {
    cursor: pointer;
    border-radius: 4px;
    padding: 1px 4px;
    margin-left: -4px;
    transition: all 0.15s;

    &:hover {
      background: rgba(16, 185, 129, 0.1);
    }
  }
}

.mono-text {
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
  font-size: 12px;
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

// 「断开连接」与「注销节点」之间的竖线分隔：与按钮等高、垂直居中，
// 让危险操作（注销节点）在视觉上与临时断开明确分开。
.action-divider {
  align-self: center;
  height: 22px;
}

.ping-box {
  background: var(--n-color-modal);
  border: 1px solid var(--n-border-color);
  border-radius: 6px;
  padding: 10px;

  .result-bar {
    display: flex;
    align-items: center;
    gap: 8px;
    margin-bottom: 8px;

    .latency-lbl {
      font-size: 12px;
      font-weight: 600;
      color: #10b981;
    }
  }

  .ping-raw {
    margin: 0;
    font-family: monospace;
    font-size: 12px;
    white-space: pre-wrap;
    word-break: break-all;
    max-height: 160px;
    overflow-y: auto;
    color: var(--n-text-color-2);
  }
}
</style>
