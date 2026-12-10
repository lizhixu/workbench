<script setup lang="ts">
import { computed, h, onMounted, onUnmounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import {
  NButton,
  NCard,
  NDataTable,
  NDescriptions,
  NDescriptionsItem,
  NForm,
  NFormItem,
  NIcon,
  NSelect,
  NSpace,
  NTag,
  useMessage,
  type DataTableColumns,
} from 'naive-ui'
import { PulseOutline, RefreshOutline, ServerOutline, TimeOutline } from '@vicons/ionicons5'
import { health } from '../../api/hosts'
import type { HealthResponse, SystemServiceStatus } from '../../api/types'
import {
  SETTING_KEYS,
  getSystemSettings,
  saveSystemSettings,
} from '../../api/settings'
import { useAuthStore } from '../../stores/auth'
import { fmtDateTime, setPanelTimezone } from '../../utils/time'

// 系统设置 → 系统状态：控制端总览、核心服务运行状态与面板时区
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

// ---- 面板时区（system 作用域，仅管理员可改）-------------------------------
// 控制端进程本地时间与面板全部时间展示的基准。纯下拉选择，不接受自由输入
// （服务端仍以 LoadLocation 校验兜底）；留空 = 跟随服务器系统时区。
const TIMEZONE_GROUPS: { label: string; zones: string[] }[] = [
  { label: '常用', zones: ['Asia/Shanghai', 'UTC'] },
  { label: '亚洲', zones: ['Asia/Hong_Kong', 'Asia/Taipei', 'Asia/Singapore', 'Asia/Tokyo', 'Asia/Seoul', 'Asia/Bangkok', 'Asia/Jakarta', 'Asia/Manila', 'Asia/Kolkata', 'Asia/Dubai'] },
  { label: '欧洲', zones: ['Europe/London', 'Europe/Berlin', 'Europe/Moscow'] },
  { label: '美洲', zones: ['America/New_York', 'America/Chicago', 'America/Denver', 'America/Los_Angeles', 'America/Toronto', 'America/Vancouver', 'America/Mexico_City', 'America/Sao_Paulo'] },
  { label: '大洋洲 / 非洲', zones: ['Australia/Perth', 'Australia/Sydney', 'Pacific/Auckland', 'Africa/Cairo', 'Africa/Johannesburg'] },
]
const ALL_TIMEZONES = TIMEZONE_GROUPS.flatMap((g) => g.zones)

const tzVisible = ref(false) // 非管理员读不到 system 设置，整卡隐藏
const tzValue = ref('')
const tzSaving = ref(false)
const nowText = ref('')

const tzOptions = computed(() => {
  const opts: any[] = [
    { label: '跟随服务器系统时区', value: '' },
    ...TIMEZONE_GROUPS.map((g) => ({
      type: 'group',
      label: g.label,
      key: g.label,
      children: g.zones.map((z) => ({ label: z, value: z })),
    })),
  ]
  // 历史值或手改 settings.json 的时区不在列表内时单独置顶，保证可见、可改回。
  if (tzValue.value && !ALL_TIMEZONES.includes(tzValue.value)) {
    opts.splice(1, 0, {
      type: 'group',
      label: '当前值',
      key: '__current__',
      children: [{ label: tzValue.value, value: tzValue.value }],
    })
  }
  return opts
})

async function loadTimezone() {
  try {
    const res = await getSystemSettings()
    tzValue.value = (res.data[SETTING_KEYS.timezone] as string) || ''
    tzVisible.value = true
  } catch {
    tzVisible.value = false
  }
}

async function saveTimezone() {
  tzSaving.value = true
  try {
    await saveSystemSettings({ [SETTING_KEYS.timezone]: tzValue.value })
    // 立即在本机界面生效，无需等下一次设置加载。
    setPanelTimezone(tzValue.value)
    tickClock()
    message.success('面板时区已保存，即时生效')
  } catch (e: any) {
    message.error(e?.message || '保存失败')
    await loadTimezone()
  } finally {
    tzSaving.value = false
  }
}

let clockTimer: ReturnType<typeof setInterval> | null = null
function tickClock() {
  nowText.value = fmtDateTime(new Date())
}

onMounted(() => {
  loadHealth()
  loadTimezone()
  tickClock()
  clockTimer = setInterval(tickClock, 1000)
})

onUnmounted(() => {
  if (clockTimer) clearInterval(clockTimer)
})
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

    <NCard v-if="tzVisible" :bordered="false" size="small">
      <template #header>
        <span style="font-size: 16px; font-weight: 700">
          <NIcon style="vertical-align: middle; margin-right: 6px"><TimeOutline /></NIcon>
          面板时区
        </span>
      </template>
      <NForm label-placement="left" label-width="120px">
        <NFormItem label="时区">
          <NSpace vertical :size="4">
            <NSelect
              v-model:value="tzValue"
              :options="tzOptions"
              clearable
              placeholder="跟随服务器系统时区"
              style="width: 320px"
            />
            <p class="muted tip-hint">
              面板全部时间（告警、审计、会话、监控图表与服务端日志）按此时区显示；所有登录用户一致。
              保存即时生效，无需重启；Agent 的月流量计费周期仍按各主机本地时间。
            </p>
          </NSpace>
        </NFormItem>
        <NFormItem label="当前面板时间">
          <span class="mono-font">{{ nowText }}</span>
        </NFormItem>
        <NFormItem label=" ">
          <NButton type="primary" :loading="tzSaving" @click="saveTimezone">保存</NButton>
        </NFormItem>
      </NForm>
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
