<script setup lang="ts">
import { ref, onMounted, onUnmounted, computed } from 'vue'
import {
  NCard,
  NButton,
  NSelect,
  NSwitch,
  NInput,
  NForm,
  NFormItem,
  NIcon,
  NSpace,
  NSpin,
  useMessage,
} from 'naive-ui'
import { SettingsOutline, TimeOutline } from '@vicons/ionicons5'
import { useSettingsStore } from '../../stores/settings'
import {
  SETTING_KEYS,
  getSystemSettings,
  saveSystemSettings,
  type SettingsData,
} from '../../api/settings'
// Single source of truth for host tabs: the same list HostDetail renders.
import { subNavItems } from '../hosts/hostTabs'
import { fmtDateTime, setPanelTimezone } from '../../utils/time'

const message = useMessage()
const settings = useSettingsStore()

const form = ref({
  defaultTab: 'files',
  showTips: true,
  defaultPath: '',
})
const saving = ref(false)
const loading = ref(false)

const tabOptions = computed(() =>
  subNavItems.map((i) => ({ label: i.label, value: i.key })),
)

function readForm(data: SettingsData) {
  const get = <T>(key: string, fallback: T): T => {
    const v = data[key]
    return v === undefined || v === null ? fallback : (v as T)
  }
  form.value = {
    defaultTab: get(SETTING_KEYS.defaultHostTab, 'files'),
    showTips: get(SETTING_KEYS.showTips, true),
    defaultPath: get(SETTING_KEYS.filesDefaultPath, ''),
  }
}

async function submit() {
  saving.value = true
  try {
    const data = await settings.saveUserKeys({
      [SETTING_KEYS.defaultHostTab]: form.value.defaultTab,
      [SETTING_KEYS.showTips]: form.value.showTips,
      [SETTING_KEYS.filesDefaultPath]: form.value.defaultPath.trim(),
    })
    readForm(data)
    message.success('通用设置已保存')
  } catch (e: any) {
    message.error(e.message || '保存通用设置失败')
  } finally {
    saving.value = false
  }
}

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
  const val = tzValue.value || ''
  try {
    await saveSystemSettings({ [SETTING_KEYS.timezone]: val })
    tzValue.value = val
    // 立即在本机界面生效，无需等下一次设置加载。
    setPanelTimezone(val)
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

onMounted(async () => {
  loading.value = true
  tickClock()
  clockTimer = setInterval(tickClock, 1000)
  try {
    await settings.load()
    readForm(settings.userData)
  } finally {
    loading.value = false
  }
  void loadTimezone()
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
          <NIcon style="vertical-align: middle; margin-right: 6px"><SettingsOutline /></NIcon>
          通用设置
        </span>
      </template>
      <NSpin :show="loading">
        <NForm label-placement="left" label-width="140px">
          <NFormItem label="主机默认页签">
            <NSelect
              v-model:value="form.defaultTab"
              :options="tabOptions"
              style="max-width: 280px"
            />
          </NFormItem>
          <NFormItem label="显示功能提示语">
            <NSwitch v-model:value="form.showTips" />
            <span class="muted tip-hint" style="margin-left: 8px">关闭后隐藏各页面的功能说明文字</span>
          </NFormItem>
          <NFormItem label="文件管理默认路径">
            <NInput
              v-model:value="form.defaultPath"
              placeholder="留空使用系统默认（Linux /root，Windows C:\）"
              style="max-width: 380px"
              clearable
            />
          </NFormItem>
          <NFormItem label=" ">
            <NButton type="primary" :loading="saving" @click="submit">保存</NButton>
          </NFormItem>
        </NForm>
        <p class="muted tip-hint">
          首选页面决定进入主机详情时默认展示的模块；文件默认路径支持 Linux 绝对路径与 Windows 盘符路径。
        </p>
      </NSpin>
    </NCard>

    <NCard v-if="tzVisible" :bordered="false" size="small">
      <template #header>
        <span style="font-size: 16px; font-weight: 700">
          <NIcon style="vertical-align: middle; margin-right: 6px"><TimeOutline /></NIcon>
          面板时区
        </span>
      </template>
      <NForm label-placement="left" label-width="140px">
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
