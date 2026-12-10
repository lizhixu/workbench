<script setup lang="ts">
import { computed, h, onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import {
  NButton,
  NCard,
  NDataTable,
  NDescriptions,
  NDescriptionsItem,
  NIcon,
  NSpace,
  NTag,
  useMessage,
  type DataTableColumns,
} from 'naive-ui'
import { PulseOutline, RefreshOutline, ServerOutline } from '@vicons/ionicons5'
import { health } from '../../api/hosts'
import type { HealthResponse, SystemServiceStatus } from '../../api/types'
import { useAuthStore } from '../../stores/auth'
import { fmtDateTime } from '../../utils/time'

// 系统设置 → 系统状态：控制端总览与核心服务运行状态
defineOptions({ name: 'SystemStatus' })

const router = useRouter()
const auth = useAuthStore()
const message = useMessage()
const isAdmin = computed(() => auth.role === 'admin')

const healthData = ref<HealthResponse | null>(null)
const healthLoading = ref(false)
const lastUpdated = ref('')

async function loadHealth() {
  healthLoading.value = true
  try {
    healthData.value = await health()
    const d = new Date()
    const pad = (n: number) => String(n).padStart(2, '0')
    lastUpdated.value = `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`
  } catch (e: any) {
    message.error(e.message)
  } finally {
    healthLoading.value = false
  }
}

function formatUptime(sec?: number): string {
  if (sec === undefined || sec === null || sec < 0) return '—'
  const days = Math.floor(sec / 86400)
  const hours = Math.floor((sec % 86400) / 3600)
  const mins = Math.floor((sec % 3600) / 60)
  if (days > 0) return `${days} 天 ${hours} 小时 ${mins} 分`
  if (hours > 0) return `${hours} 小时 ${mins} 分`
  if (mins > 0) return `${mins} 分`
  return `${sec} 秒`
}

const services = computed<SystemServiceStatus[]>(() => healthData.value?.services ?? [])

const serviceSummary = computed(() => {
  let running = 0
  let degraded = 0
  let disabled = 0
  for (const s of services.value) {
    if (s.status === 'running') running++
    else if (s.status === 'degraded') degraded++
    else disabled++
  }
  return { running, degraded, disabled }
})

const CATEGORY_LABELS: Record<string, string> = {
  core: '核心接入',
  background: '后台任务',
  integration: '扩展集成',
}

interface QuickLink {
  label: string
  to: string
  adminOnly?: boolean
}

const SERVICE_LINKS: Record<string, QuickLink> = {
  http: { label: '域名与证书', to: '/settings?s=cert-domain', adminOnly: true },
  agent_grpc: { label: '安装部署', to: '/settings?s=install' },
  alert: { label: '告警中心', to: '/alerts' },
  auto_healer: { label: '应用中心', to: '/apps' },
  cert_hub: { label: '证书中心', to: '/certs' },
  scheduler: { label: '备份恢复', to: '/settings?s=backup', adminOnly: true },
  ai: { label: 'AI 配置', to: '/settings?s=ai' },
  network: { label: '异地组网', to: '/network' },
}

const serviceColumns = computed<DataTableColumns<SystemServiceStatus>>(() => [
  {
    title: '服务',
    key: 'name',
    width: 210,
    render: (row) =>
      h('div', { class: 'svc-name-cell' }, [
        h('span', { class: 'svc-name-text' }, row.name),
        h(
          NTag,
          { size: 'tiny', bordered: false, type: 'default' },
          { default: () => CATEGORY_LABELS[row.category] || row.category },
        ),
      ]),
  },
  {
    title: '状态',
    key: 'status',
    width: 100,
    render: (row) => {
      const cfg =
        row.status === 'running'
          ? { text: '运行中', type: 'success' as const }
          : row.status === 'degraded'
            ? { text: '异常', type: 'warning' as const }
            : { text: '未启用', type: 'default' as const }
      return h(NTag, { size: 'small', bordered: false, type: cfg.type }, { default: () => cfg.text })
    },
  },
  {
    title: '监听 / 入口',
    key: 'endpoint',
    width: 140,
    render: (row) => h('span', { class: 'mono-font' }, row.endpoint || '—'),
  },
  {
    title: '运行说明',
    key: 'detail',
    minWidth: 220,
  },
  {
    title: '操作',
    key: 'action',
    width: 110,
    render: (row) => {
      const link = SERVICE_LINKS[row.key]
      if (!link || (link.adminOnly && !isAdmin.value)) return '—'
      return h(
        NButton,
        {
          size: 'tiny',
          text: true,
          type: 'primary',
          onClick: () => router.push(link.to),
        },
        { default: () => link.label },
      )
    },
  },
])

onMounted(loadHealth)
</script>

<template>
  <NSpace vertical :size="16">
    <NCard :bordered="false" size="small">
      <template #header>
        <span style="font-size: 16px; font-weight: 700">
          <NIcon style="vertical-align: middle; margin-right: 6px"><PulseOutline /></NIcon>
          系统状态
        </span>
      </template>
      <template #header-extra>
        <NSpace align="center" :size="8">
          <span v-if="lastUpdated" class="muted update-hint">更新于 {{ lastUpdated }}</span>
          <NButton size="tiny" quaternary :loading="healthLoading" @click="loadHealth">
            <template #icon><NIcon><RefreshOutline /></NIcon></template>
            刷新
          </NButton>
        </NSpace>
      </template>
      <NDescriptions :column="3" label-placement="left" bordered v-if="healthData">
        <NDescriptionsItem label="状态">
          <NTag type="success" size="small">运行中</NTag>
        </NDescriptionsItem>
        <NDescriptionsItem label="在线主机">
          {{ healthData.online_agents ?? healthData.agents }} / {{ healthData.agents }}
        </NDescriptionsItem>
        <NDescriptionsItem label="版本">
          <span class="mono-font">{{ healthData.version }}</span>
        </NDescriptionsItem>
        <NDescriptionsItem label="运行环境">
          <span class="mono-font">{{ healthData.os && healthData.arch ? `${healthData.os}/${healthData.arch}` : '—' }}</span>
        </NDescriptionsItem>
        <NDescriptionsItem label="启动时间">
          {{ healthData.started_at ? fmtDateTime(healthData.started_at) : '—' }}
        </NDescriptionsItem>
        <NDescriptionsItem label="已运行时长">
          {{ formatUptime(healthData.uptime_seconds) }}
        </NDescriptionsItem>
      </NDescriptions>
    </NCard>

    <NCard v-if="services.length > 0" :bordered="false" size="small">
      <template #header>
        <span style="font-size: 16px; font-weight: 700">
          <NIcon style="vertical-align: middle; margin-right: 6px"><ServerOutline /></NIcon>
          核心服务状态
        </span>
      </template>
      <template #header-extra>
        <NSpace :size="6">
          <NTag size="small" type="success" :bordered="false">{{ serviceSummary.running }} 运行中</NTag>
          <NTag v-if="serviceSummary.degraded > 0" size="small" type="warning" :bordered="false">
            {{ serviceSummary.degraded }} 异常
          </NTag>
          <NTag v-if="serviceSummary.disabled > 0" size="small" type="default" :bordered="false">
            {{ serviceSummary.disabled }} 未启用
          </NTag>
        </NSpace>
      </template>
      <NDataTable
        :columns="serviceColumns"
        :data="services"
        :bordered="false"
        size="small"
        :scroll-x="760"
        :row-key="(r: SystemServiceStatus) => r.key"
      />
    </NCard>
  </NSpace>
</template>

<style scoped lang="scss">
.update-hint {
  font-size: 12px;
  color: var(--text-secondary);
}

:deep(.svc-name-cell) {
  display: flex;
  align-items: center;
  gap: 8px;
}

:deep(.svc-name-text) {
  font-weight: 500;
  color: var(--text-primary);
}
</style>
