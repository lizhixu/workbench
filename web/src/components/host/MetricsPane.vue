<script setup lang="ts">
import { onActivated, onBeforeUnmount, onDeactivated, onMounted, ref, watch, nextTick, computed } from 'vue'
import {
  NGrid,
  NGridItem,
  NRadioGroup,
  NRadioButton,
  NSpin,
  NTag,
  NButton,
  NIcon,
  NEmpty,
  NProgress,
  NModal,
  NForm,
  NFormItem,
  NInputNumber,
  NSpace,
  useMessage,
} from 'naive-ui'
import { RefreshOutline } from '@vicons/ionicons5'
// 按需引入 echarts：整包 import 会把地图、3D、所有图表类型都打进来，这里只用到
// 折线图和 tooltip/grid/title 三个组件。
import * as echarts from 'echarts/core'
import { LineChart } from 'echarts/charts'
import { GridComponent, TooltipComponent, TitleComponent } from 'echarts/components'
import { CanvasRenderer } from 'echarts/renderers'

echarts.use([LineChart, GridComponent, TooltipComponent, TitleComponent, CanvasRenderer])
import { getMetrics, getMetricsHistory, correctHostTraffic, type MetricPoint } from '../../api/hosts'
import type { Metrics, Mount, ProbeReading } from '../../api/types'
import { useSettingsStore } from '../../stores/settings'
import { useAuthStore } from '../../stores/auth'
import { fmtDateTime, fmtTime as fmtTimeOfDay } from '../../utils/time'
import { dedupeMountsByFilesystem, formatDiskBytes } from '../../utils/diskUsage'

const props = defineProps<{ hostId: string; probeEnabled?: boolean }>()
const settings = useSettingsStore()

type TimeSpan = 'realtime' | '1h' | '24h' | '7d'
const timeSpan = ref<TimeSpan>('realtime')

// 图表副标题（当前值摘要）一行里常常并排 2~3 组指标。11px 字号下单个「·」
// 与两侧单空格几乎糊成一片，读起来像一串数字连在一起；统一用两侧留白的分隔符。
const METRIC_SEP = '  ·  '

const loading = ref(true)
const errorMsg = ref('')
const currentMetrics = ref<Metrics | null>(null)
// 历史档位查询无数据时置真：明示空态而不是拿实时缓冲区顶替——否则三个
// 历史档位画出来是同一条最近几分钟的曲线，看起来像档位切换没生效。
const historyEmpty = ref(false)

// 月流量手动校正：只有 admin 能调（接口本身也是 adminOnly）。Agent 离线时
// 接口返回 503，保存失败会如实报错，不谎报成功。
const auth = useAuthStore()
const isAdmin = computed(() => auth.role === 'admin')
const message = useMessage()
const showCorrectModal = ref(false)
const correcting = ref(false)
const correctForm = ref({ rxGB: 0, txGB: 0 })

// 打开校正弹窗时预填当前值（字节 → GB，与卡片同一口径，保留两位小数）。
function openCorrectModal() {
  const m = currentMetrics.value
  if (!m) return
  correctForm.value = {
    rxGB: Math.round(((m.month_rx ?? 0) / (1 << 30)) * 100) / 100,
    txGB: Math.round(((m.month_tx ?? 0) / (1 << 30)) * 100) / 100,
  }
  showCorrectModal.value = true
}

async function handleCorrectSave() {
  const { rxGB, txGB } = correctForm.value
  if (rxGB == null || txGB == null || isNaN(rxGB) || isNaN(txGB) || rxGB < 0 || txGB < 0) {
    message.error('请输入有效的流量值（GB，不能为负数）')
    return
  }
  correcting.value = true
  try {
    await correctHostTraffic(props.hostId, rxGB, txGB)
    message.success('月流量已校正')
    showCorrectModal.value = false
    // 立即刷新一次指标，卡片显示校正后的数字，不用等下一次轮询。
    await fetchRealtimeMetrics()
  } catch (e: any) {
    message.error(e.message || '校正失败')
  } finally {
    correcting.value = false
  }
}

// Swap usage percent for the stats strip.
const swapPct = computed(() => {
  const m = currentMetrics.value
  if (!m || !m.swap_total) return null
  return (m.swap_used ?? 0) / m.swap_total * 100
})

// Disk usage for the stats strip: aggregate all mounts except boot
// partitions (/boot, /boot/efi), which are firmware partitions rather than
// usable storage. Same idea as the Baota panel, which keeps system
// partitions out of the headline disk figure.
//
// One filesystem can appear under several mountpoints (bind mounts reuse the
// source device, btrfs subvolumes share a device, and every ZFS dataset
// reports its pool's capacity). Collapse those duplicates before summing,
// otherwise the headline total multiplies; older agents send no device and
// are deduped by identical capacity+usage.
const diskMounts = computed(() =>
  dedupeMountsByFilesystem(
    (currentMetrics.value?.mounts ?? []).filter((m) => m.path !== '/boot' && !m.path.startsWith('/boot/')),
  ),
)
const diskTotal = computed(() => diskMounts.value.reduce((s, m) => s + (m.total || 0), 0))
const diskUsed = computed(() => diskMounts.value.reduce((s, m) => s + (m.used || 0), 0))
const diskPct = computed(() => {
  const t = diskTotal.value
  return t > 0 ? (diskUsed.value / t) * 100 : null
})

// Per-mount capacity list, fullest first so a nearly-full disk stands out.
// Unlike the headline disk chip, this lists every mount the Agent reports
// (including /boot/efi): hiding a partition here would hide a real problem.
const mountPct = (m: Mount) => (m.total ? (m.used / m.total) * 100 : 0)
const mountStatus = (m: Mount) => {
  const p = mountPct(m)
  return p >= 80 ? 'error' : p >= 60 ? 'warning' : 'success'
}
const sortedMounts = computed(() => {
  const mounts = currentMetrics.value?.mounts ?? []
  return [...mounts].sort((a, b) => mountPct(b) - mountPct(a))
})

// Load average color: warn when approaching/exceeding core count.
const loadColor = computed(() => {
  const m = currentMetrics.value
  if (!m || !m.load1) return 'var(--text-secondary)'
  return '#16a34a'
})

// DOM refs for charts
const cpuChartEl = ref<HTMLDivElement | null>(null)
const memChartEl = ref<HTMLDivElement | null>(null)
const netChartEl = ref<HTMLDivElement | null>(null)
const diskChartEl = ref<HTMLDivElement | null>(null)
const latencyChartEl = ref<HTMLDivElement | null>(null)
const lossChartEl = ref<HTMLDivElement | null>(null)

let cpuChart: echarts.ECharts | null
let memChart: echarts.ECharts | null = null
let netChart: echarts.ECharts | null = null
let diskChart: echarts.ECharts | null = null
let latencyChart: echarts.ECharts | null = null
let lossChart: echarts.ECharts | null = null

let timer: ReturnType<typeof setInterval> | null = null
let isActive = true
let isUnmounted = false
let reqSeq = 0
let needsRedrawOnActivate = false
let resizeObserver: ResizeObserver | null = null

// Realtime rolling cache (max 60 points)
const realtimePoints = ref<MetricPoint[]>([])

// 十进制（1 GB = 1e9 B）：只供磁盘吞吐速率用（阿里云监控 MBps 同款，
// 字节/秒十进制）。内存见 fmtMemBytes，磁盘容量见 formatDiskBytes，
// 月流量见 fmtTrafficBytes，三者都是 GB 标签、二进制数值。
function fmtBytes(n: number): string {
  if (!n || isNaN(n)) return '0 B'
  if (n >= 1e9) return (n / 1e9).toFixed(2) + ' GB'
  if (n >= 1e6) return (n / 1e6).toFixed(2) + ' MB'
  if (n >= 1e3) return (n / 1e3).toFixed(2) + ' KB'
  return n.toFixed(0) + ' B'
}

// 月流量：GB 标签、二进制数值（1 GB = 1024³ B，阿里云官方口径；见 AGENTS.md §3.11）。
// 与配额「流量限制 (GB)」同一口径，百分比才对得上。
function fmtTrafficBytes(n: number): string {
  if (!n || isNaN(n)) return '0 B'
  if (n >= 1 << 30) return (n / (1 << 30)).toFixed(2) + ' GB'
  if (n >= 1 << 20) return (n / (1 << 20)).toFixed(2) + ' MB'
  if (n >= 1 << 10) return (n / (1 << 10)).toFixed(2) + ' KB'
  return n.toFixed(0) + ' B'
}

// 内存（含 Swap）：GB 标签、二进制数值（1 GB = 1024³ B），与 free / 任务管理器
// 看到的数值一致（国内云厂商控制台同样写 GB，数值本身是二进制的）。
function fmtMemBytes(n: number): string {
  if (!n || isNaN(n)) return '0 B'
  if (n >= 1 << 30) return (n / (1 << 30)).toFixed(2) + ' GB'
  if (n >= 1 << 20) return (n / (1 << 20)).toFixed(2) + ' MB'
  if (n >= 1 << 10) return (n / (1 << 10)).toFixed(2) + ' KB'
  return n.toFixed(0) + ' B'
}

function fmtRate(n: number): string {
  return fmtBytes(n) + '/s'
}

// 网络速率：比特/秒（云厂商带宽口径，3M = 3 Mbps），十进制。入参仍是字节/秒。
function fmtNetRate(n: number): string {
  const bits = (n || 0) * 8
  if (!bits || isNaN(bits)) return '0 bps'
  if (bits >= 1e9) return (bits / 1e9).toFixed(2) + ' Gbps'
  if (bits >= 1e6) return (bits / 1e6).toFixed(2) + ' Mbps'
  if (bits >= 1e3) return (bits / 1e3).toFixed(1) + ' Kbps'
  return Math.round(bits) + ' bps'
}

// 速率 y 轴：整条轴按「峰值」统一选单位再保留小数。fmtBytes 是按单个数值
// 四舍五入的，直接拿去格式化刻度会把相邻刻度压成同一个标签（0 B/s、0 B/s、
// 1 B/s），这是空闲主机上 y 轴读不清的主要原因。
function rateAxisMax(peak: number): number {
  // 留 10% 余量避免曲线贴顶；峰值极小时兜底到 1 KB/s，免得刻度全挤在 0 附近
  return Math.max(1024, Math.ceil(peak * 1.1))
}

function rateAxisFormatter(axisMax: number): (v: number) => string {
  const unit = axisMax >= 1e9 ? 1e9 : axisMax >= 1e6 ? 1e6 : axisMax >= 1e3 ? 1e3 : 1
  const suffix = unit === 1e9 ? ' GB/s' : unit === 1e6 ? ' MB/s' : unit === 1e3 ? ' KB/s' : ' B/s'
  return (v: number) => {
    const scaled = v / unit
    if (unit === 1) return Math.round(scaled).toString() + suffix
    const digits = scaled >= 100 ? 0 : scaled >= 10 ? 1 : 2
    return scaled.toFixed(digits) + suffix
  }
}

// 网络图 y 轴：与 rateAxisFormatter 同款逻辑，但刻度走比特/秒（Mbps），
// 入参 axisMaxBytesPerSec 是字节/秒（与 series 数据同单位，yAxis.max
// 与 interval 都按它算）；formatter 内部再把刻度值 ×8 换算成比特。
// 这样 series 数据不用动，只改刻度单位。
function netRateAxisMax(peakBytesPerSec: number): number {
  // 留 10% 余量避免曲线贴顶；峰值极小时兜底到 1 KB/s，免得刻度全挤在 0 附近
  return Math.max(1024, Math.ceil(peakBytesPerSec * 1.1))
}

function netRateAxisFormatter(axisMaxBytesPerSec: number): (v: number) => string {
  const bitsMax = axisMaxBytesPerSec * 8
  const unit = bitsMax >= 1e9 ? 1e9 : bitsMax >= 1e6 ? 1e6 : bitsMax >= 1e3 ? 1e3 : 1
  const suffix = unit === 1e9 ? ' Gbps' : unit === 1e6 ? ' Mbps' : unit === 1e3 ? ' Kbps' : ' bps'
  return (v: number) => {
    const scaled = (v * 8) / unit
    if (unit === 1) return Math.round(scaled).toString() + suffix
    const digits = scaled >= 100 ? 0 : scaled >= 10 ? 1 : 2
    return scaled.toFixed(digits) + suffix
  }
}

// #rrggbb -> rgba() for echarts gradient stops.
function hexToRgba(hex: string, alpha: number): string {
  const n = parseInt(hex.slice(1), 16)
  return `rgba(${(n >> 16) & 255}, ${(n >> 8) & 255}, ${n & 255}, ${alpha})`
}

function fmtTime(ts: number, full = false): string {
  const d = new Date(ts * 1000)
  return full ? fmtDateTime(d) : fmtTimeOfDay(d)
}

// 卡片头部（标题 + 副标题）的垂直节奏：副标题上方（距标题）和下方（距绘图区）
// 共用同一个 HEADER_GAP，视觉上才是等距的。
// ECharts 单行文本行高约为字号 × 1.25，于是头部占位为：
//   TITLE_TOP + 标题行高 + GAP + 副标题行高 + GAP
// title.itemGap 与 grid.top 都由这组常量推导，改间距只改 HEADER_GAP 一处。
const TITLE_TOP = 2
const TITLE_FONT_SIZE = 13
const SUBTEXT_FONT_SIZE = 11
const HEADER_GAP = 14
const TITLE_LINE_HEIGHT = Math.round(TITLE_FONT_SIZE * 1.25) // ≈16
const SUBTEXT_LINE_HEIGHT = Math.round(SUBTEXT_FONT_SIZE * 1.25) // ≈14
const CHART_GRID_TOP =
  TITLE_TOP + TITLE_LINE_HEIGHT + HEADER_GAP + SUBTEXT_LINE_HEIGHT + HEADER_GAP // 60

// 绘图区固定内边距：left 需要容纳最长的 y 轴刻度（"1023 KB/s" 约 55px）+ 轴间距 8 + 余量，
// right 需要容纳末尾 x 轴标签 "HH:mm:ss" 的右半边（11px 字号约 26px）+ 余量，
// 否则末尾时间标签会被画布右缘裁掉（走查第 9 条："15:28:1"）。
// 六张图共用同一组数值，绘图区大小才会完全一致。
const CHART_GRID_LEFT = 70
const CHART_GRID_RIGHT = 32
const CHART_GRID_BOTTOM = 26

function getBaseChartOption(title: string, sub: string, yAxisFormatter?: (v: number) => string, max?: number) {
  const isDark = settings.themeMode === 'dark'
  return {
    backgroundColor: 'transparent',
    title: {
      text: title,
      subtext: sub,
      textStyle: { color: isDark ? '#f3f4f6' : '#1e293b', fontSize: TITLE_FONT_SIZE, fontWeight: 'bold' },
      subtextStyle: { color: isDark ? '#9ca3af' : '#64748b', fontSize: SUBTEXT_FONT_SIZE },
      // 标题与副标题之间的空隙；与副标题到绘图区的空隙共用 HEADER_GAP
      itemGap: HEADER_GAP,
      top: TITLE_TOP,
      left: 6,
    },
    tooltip: {
      trigger: 'axis',
      backgroundColor: isDark ? '#1f2937' : '#ffffff',
      borderColor: isDark ? '#374151' : '#e2e8f0',
      textStyle: { color: isDark ? '#f3f4f6' : '#1e293b', fontSize: 12 },
      axisPointer: { type: 'line', lineStyle: { color: isDark ? 'rgba(255,255,255,0.2)' : 'rgba(0,0,0,0.15)' } },
    },
    grid: {
      // 六张卡片必须共用同一套绘图区几何，否则看起来松紧不一：
      //   - 用 containLabel 时 ECharts 会把刻度文字实际宽度加进 left，"100%"（≈26px）
      //     和 "1023 KB/s"（≈55px）会把绘图区起点拉开近 30px，各图宽窄明显不同；
      //   - 所以这里关掉 containLabel，改用固定 left，六张图的绘图区完全对齐。
      // left 70 = 最长刻度 55 + 轴间距 8 + 余量 7，保证长刻度也不会被截。
      containLabel: false,
      left: CHART_GRID_LEFT,
      right: CHART_GRID_RIGHT,
      // = TITLE_TOP + 标题行高 + GAP + 副标题行高 + GAP，与 itemGap 同源，保证副标题上下等距
      top: CHART_GRID_TOP,
      bottom: CHART_GRID_BOTTOM,
    },
    xAxis: {
      type: 'category',
      boundaryGap: false,
      axisLine: { lineStyle: { color: isDark ? 'rgba(255,255,255,0.1)' : '#e2e8f0' } },
      // 24h/7d 档位的 "YYYY-MM-DD HH:mm:ss" 标签很长，拥挤时自动隐藏重叠项，
      // 末尾标签的防裁切靠 CHART_GRID_RIGHT 预留的右留白（见上）。
      axisLabel: { color: isDark ? '#9ca3af' : '#64748b', fontSize: 11, margin: 8, hideOverlap: true },
      splitLine: { show: false },
      data: [] as string[],
    },
    yAxis: {
      type: 'value',
      max: max,
      min: 0,
      // 刻度少而疏，避免数值轴上挤出一串几乎相同的标签（走查第 9 条：100%/90% 两行贴在一起）。
      // max 已知时直接按 max/4 定步长（如 0/25/50/75/100），不让 ECharts 自选 10 这样的密步长；
      // max 未知（如延迟图）时仍由 splitNumber 控疏密。
      splitNumber: 3,
      interval: max === undefined ? undefined : max / 4,
      // 小于 1 个单位的刻度（B、ms）四舍五入后会出现重复标签，强制最小步长
      minInterval: 1,
      axisLine: { show: false },
      axisLabel: {
        color: isDark ? '#9ca3af' : '#64748b',
        fontSize: 11,
        margin: 8,
        hideOverlap: true,
        formatter: yAxisFormatter || ((v: number) => v.toString()),
      },
      splitLine: { lineStyle: { color: isDark ? 'rgba(255,255,255,0.06)' : '#f1f5f9' } },
    },
  }
}

function initCharts() {
  if (cpuChartEl.value && !cpuChart) {
    cpuChart = echarts.init(cpuChartEl.value)
  }
  if (memChartEl.value && !memChart) {
    memChart = echarts.init(memChartEl.value)
  }
  if (netChartEl.value && !netChart) {
    netChart = echarts.init(netChartEl.value)
  }
  if (diskChartEl.value && !diskChart) {
    diskChart = echarts.init(diskChartEl.value)
  }
  if (latencyChartEl.value && !latencyChart) {
    latencyChart = echarts.init(latencyChartEl.value)
  }
  if (lossChartEl.value && !lossChart) {
    lossChart = echarts.init(lossChartEl.value)
  }
}

function updateChartsWithPoints(points: MetricPoint[]) {
  if (!points || points.length === 0) return

  const times = points.map((p) => fmtTime(p.ts, timeSpan.value === '24h' || timeSpan.value === '7d'))
  const latest = points[points.length - 1]

  // 1. CPU
  if (cpuChart) {
    const opt: any = getBaseChartOption('CPU 使用率', `当前: ${latest.cpu_usage.toFixed(1)}%`, (v) => `${v}%`, 100)
    opt.xAxis.data = times
    opt.series = [
      {
        name: 'CPU使用率',
        type: 'line',
        smooth: true,
        showSymbol: false,
        data: points.map((p) => p.cpu_usage.toFixed(1)),
        itemStyle: { color: '#6366f1' },
        areaStyle: {
          color: new echarts.graphic.LinearGradient(0, 0, 0, 1, [
            { offset: 0, color: 'rgba(99, 102, 241, 0.45)' },
            { offset: 1, color: 'rgba(99, 102, 241, 0.02)' },
          ]),
        },
      },
    ]
    cpuChart.setOption(opt)
  }

  // 2. Memory
  if (memChart) {
    const opt: any = getBaseChartOption(
      '内存使用率',
      `${fmtMemBytes(latest.mem_used)} / ${fmtMemBytes(latest.mem_total)} (${latest.mem_usage.toFixed(1)}%)`,
      (v) => `${v}%`,
      100,
    )
    opt.xAxis.data = times
    opt.tooltip.formatter = (params: any[]) => {
      const idx = params[0]?.dataIndex ?? 0
      const pt = points[idx]
      return `${fmtTime(pt.ts, true)}<br/>已用: ${fmtMemBytes(pt.mem_used)} / ${fmtMemBytes(pt.mem_total)}<br/>使用率: ${pt.mem_usage.toFixed(1)}%`
    }
    opt.series = [
      {
        name: '内存使用率',
        type: 'line',
        smooth: true,
        showSymbol: false,
        data: points.map((p) => p.mem_usage.toFixed(1)),
        itemStyle: { color: '#10b981' },
        areaStyle: {
          color: new echarts.graphic.LinearGradient(0, 0, 0, 1, [
            { offset: 0, color: 'rgba(16, 185, 129, 0.45)' },
            { offset: 1, color: 'rgba(16, 185, 129, 0.02)' },
          ]),
        },
      },
    ]
    memChart.setOption(opt)
  }

  // 3. Network
  if (netChart) {
    const netMax = netRateAxisMax(points.reduce((m, p) => Math.max(m, p.net_rx, p.net_tx), 0))
    const opt: any = getBaseChartOption(
      '网络吞吐',
      [`↓ ${fmtNetRate(latest.net_rx)}`, `↑ ${fmtNetRate(latest.net_tx)}`].join(METRIC_SEP),
      netRateAxisFormatter(netMax),
      netMax,
    )
    opt.xAxis.data = times
    opt.tooltip.formatter = (params: any[]) => {
      const idx = params[0]?.dataIndex ?? 0
      const pt = points[idx]
      return `${fmtTime(pt.ts, true)}<br/>↓ 下行: ${fmtNetRate(pt.net_rx)}<br/>↑ 上行: ${fmtNetRate(pt.net_tx)}`
    }
    opt.legend = {
      show: true,
      right: 10,
      top: 4,
      textStyle: { color: settings.themeMode === 'dark' ? '#9ca3af' : '#64748b', fontSize: 11 },
      data: ['下行 (Rx)', '上行 (Tx)'],
    }
    opt.series = [
      {
        name: '下行 (Rx)',
        type: 'line',
        smooth: true,
        showSymbol: false,
        data: points.map((p) => p.net_rx),
        itemStyle: { color: '#3b82f6' },
        areaStyle: {
          color: new echarts.graphic.LinearGradient(0, 0, 0, 1, [
            { offset: 0, color: 'rgba(59, 130, 246, 0.35)' },
            { offset: 1, color: 'rgba(59, 130, 246, 0.02)' },
          ]),
        },
      },
      {
        name: '上行 (Tx)',
        type: 'line',
        smooth: true,
        showSymbol: false,
        data: points.map((p) => p.net_tx),
        itemStyle: { color: '#8b5cf6' },
        areaStyle: {
          color: new echarts.graphic.LinearGradient(0, 0, 0, 1, [
            { offset: 0, color: 'rgba(139, 92, 246, 0.35)' },
            { offset: 1, color: 'rgba(139, 92, 246, 0.02)' },
          ]),
        },
      },
    ]
    netChart.setOption(opt)
  }

  // 4. Disk
  if (diskChart) {
    const diskMax = rateAxisMax(points.reduce((m, p) => Math.max(m, p.disk_read, p.disk_write), 0))
    const opt: any = getBaseChartOption(
      '磁盘读写',
      [`读 ${fmtRate(latest.disk_read)}`, `写 ${fmtRate(latest.disk_write)}`].join(METRIC_SEP),
      rateAxisFormatter(diskMax),
      diskMax,
    )
    opt.xAxis.data = times
    opt.tooltip.formatter = (params: any[]) => {
      const idx = params[0]?.dataIndex ?? 0
      const pt = points[idx]
      return `${fmtTime(pt.ts, true)}<br/>读速率: ${fmtRate(pt.disk_read)}<br/>写速率: ${fmtRate(pt.disk_write)}`
    }
    opt.legend = {
      show: true,
      right: 10,
      top: 4,
      textStyle: { color: settings.themeMode === 'dark' ? '#9ca3af' : '#64748b', fontSize: 11 },
      data: ['读取', '写入'],
    }
    opt.series = [
      {
        name: '读取',
        type: 'line',
        smooth: true,
        showSymbol: false,
        data: points.map((p) => p.disk_read),
        itemStyle: { color: '#f59e0b' },
        areaStyle: {
          color: new echarts.graphic.LinearGradient(0, 0, 0, 1, [
            { offset: 0, color: 'rgba(245, 158, 11, 0.35)' },
            { offset: 1, color: 'rgba(245, 158, 11, 0.02)' },
          ]),
        },
      },
      {
        name: '写入',
        type: 'line',
        smooth: true,
        showSymbol: false,
        data: points.map((p) => p.disk_write),
        itemStyle: { color: '#ec4899' },
        areaStyle: {
          color: new echarts.graphic.LinearGradient(0, 0, 0, 1, [
            { offset: 0, color: 'rgba(236, 72, 153, 0.35)' },
            { offset: 1, color: 'rgba(236, 72, 153, 0.02)' },
          ]),
        },
      },
    ]
    diskChart.setOption(opt)
  }

  // 5 & 6. Network latency / packet loss, one line per carrier (三网监控).
  // A missing carrier entry or latency <= 0 means "no probe data" (older
  // agent, probing off, or a round where every attempt failed); gaps are
  // rendered as nulls.
  const probeCarriers = [
    { key: 'telecom', label: '电信', color: '#3b82f6' },
    { key: 'unicom', label: '联通', color: '#f59e0b' },
    { key: 'mobile', label: '移动', color: '#10b981' },
  ]
  const probeReading = (p: MetricPoint, carrier: string): ProbeReading | undefined =>
    p.net_probe?.[carrier]
  const hasProbeData = points.some((p) =>
    probeCarriers.some((c) => {
      const r = probeReading(p, c.key)
      return !!r && (r.latency_ms > 0 || r.loss_pct > 0)
    }),
  )
  const lastProbePoint = [...points].reverse().find((p) => p.net_probe && Object.keys(p.net_probe).length > 0)
  const noProbeHint = '暂无数据（等待探测或未配置探测目标）'
  const carrierSummary = (pick: (r: ProbeReading) => string) => {
    if (!lastProbePoint) return noProbeHint
    const latest = lastProbePoint
    return probeCarriers
      .map((c) => {
        const r = probeReading(latest, c.key)
        return `${c.label} ${r ? pick(r) : '--'}`
      })
      .join(METRIC_SEP)
  }

  const probeLegend = () => ({
    show: true,
    top: 4,
    right: 8,
    itemWidth: 14,
    itemHeight: 8,
    textStyle: { color: settings.themeMode === 'dark' ? '#9ca3af' : '#64748b', fontSize: 10 },
  })
  // One series per carrier: latency breaks the line when the round had no
  // successful attempt, loss only when the carrier entry is absent.
  const probeSeries = (value: (r: ProbeReading) => number | null) =>
    probeCarriers.map((c) => ({
      name: c.label,
      type: 'line',
      smooth: true,
      showSymbol: false,
      connectNulls: false,
      data: points.map((p) => {
        const r = probeReading(p, c.key)
        return r ? value(r) : null
      }),
      itemStyle: { color: c.color },
      lineStyle: { width: 1.5, color: c.color },
      areaStyle: {
        color: new echarts.graphic.LinearGradient(0, 0, 0, 1, [
          { offset: 0, color: hexToRgba(c.color, 0.35) },
          { offset: 1, color: hexToRgba(c.color, 0.02) },
        ]),
      },
    }))

  if (latencyChart) {
    const opt: any = getBaseChartOption(
      '网络延迟',
      hasProbeData ? carrierSummary((r) => (r.latency_ms > 0 ? `${r.latency_ms.toFixed(1)} ms` : '无数据')) : noProbeHint,
      (v) => `${v} ms`,
    )
    opt.legend = probeLegend()
    opt.xAxis.data = times
    opt.tooltip.formatter = (params: any[]) => {
      const idx = params[0]?.dataIndex ?? 0
      const pt = points[idx]
      const lines = probeCarriers.map((c) => {
        const r = probeReading(pt, c.key)
        return `${c.label}: ${r && r.latency_ms > 0 ? r.latency_ms.toFixed(1) + ' ms' : '无数据'}`
      })
      return `${fmtTime(pt.ts, true)}<br/>${lines.join('<br/>')}`
    }
    opt.series = probeSeries((r) => (r.latency_ms > 0 ? +r.latency_ms.toFixed(1) : null))
    latencyChart.setOption(opt)
  }

  if (lossChart) {
    const opt: any = getBaseChartOption(
      '丢包率',
      hasProbeData ? carrierSummary((r) => `${r.loss_pct.toFixed(1)}%`) : noProbeHint,
      (v) => `${v}%`,
      100,
    )
    opt.legend = probeLegend()
    opt.xAxis.data = times
    opt.tooltip.formatter = (params: any[]) => {
      const idx = params[0]?.dataIndex ?? 0
      const pt = points[idx]
      const lines = probeCarriers.map((c) => {
        const r = probeReading(pt, c.key)
        return `${c.label}: ${r ? r.loss_pct.toFixed(1) + '%' : '无数据'}`
      })
      return `${fmtTime(pt.ts, true)}<br/>${lines.join('<br/>')}`
    }
    opt.series = probeSeries((r) => +r.loss_pct.toFixed(1))
    lossChart.setOption(opt)
  }
}

async function fetchRealtimeMetrics() {
  const targetHostId = props.hostId
  const seq = ++reqSeq
  try {
    const data = await getMetrics(targetHostId)
    if (isUnmounted || seq !== reqSeq || targetHostId !== props.hostId) return
    currentMetrics.value = data
    loading.value = false
    errorMsg.value = ''

    const pt: MetricPoint = {
      ts: data.ts || Math.floor(Date.now() / 1000),
      cpu_usage: data.cpu_usage || 0,
      mem_usage: data.mem_usage || 0,
      mem_total: data.mem_total || 0,
      mem_used: data.mem_used || 0,
      net_rx: data.net_rx || 0,
      net_tx: data.net_tx || 0,
      disk_read: data.disk_read || 0,
      disk_write: data.disk_write || 0,
      net_probe: data.net_probe,
    }

    realtimePoints.value.push(pt)
    if (realtimePoints.value.length > 60) {
      realtimePoints.value = realtimePoints.value.slice(-60)
    }

    if (!isActive) { needsRedrawOnActivate = true; return }
    await nextTick()
    if (isUnmounted || !isActive || targetHostId !== props.hostId) { needsRedrawOnActivate = true; return }
    initCharts()
    updateChartsWithPoints(realtimePoints.value)
  } catch (e: any) {
    if (isUnmounted || seq !== reqSeq || targetHostId !== props.hostId) return
    loading.value = false
    errorMsg.value = e.message || '获取实时监控数据失败'
  }
}

async function fetchHistoricalMetrics() {
  const targetHostId = props.hostId
  const seq = ++reqSeq
  loading.value = true
  try {
    const now = Math.floor(Date.now() / 1000)
    let from = now - 3600
    let step = 15

    if (timeSpan.value === '1h') {
      from = now - 3600
      step = 15
    } else if (timeSpan.value === '24h') {
      from = now - 86400
      step = 60
    } else if (timeSpan.value === '7d') {
      from = now - 7 * 86400
      step = 900
    }

    const res = await getMetricsHistory(targetHostId, {
      from: new Date(from * 1000).toISOString(),
      to: new Date(now * 1000).toISOString(),
      step,
    })
    if (isUnmounted || seq !== reqSeq || targetHostId !== props.hostId) return
    loading.value = false
    errorMsg.value = ''

    if (!isActive) { needsRedrawOnActivate = true; return }
    await nextTick()
    if (isUnmounted || !isActive || targetHostId !== props.hostId) { needsRedrawOnActivate = true; return }
    initCharts()
    if (res.points && res.points.length > 0) {
      historyEmpty.value = false
      updateChartsWithPoints(res.points)
    } else {
      // 历史区间确实无数据（主机离线时段、服务端刚重启、Agent 从未上报等）：
      // 显示明确空态，不再用实时缓冲区顶替——那会让所有历史档位渲染出同一条
      // 近几分钟曲线，档位切换形同虚设。
      historyEmpty.value = true
    }
  } catch (e: any) {
    if (isUnmounted || seq !== reqSeq || targetHostId !== props.hostId) return
    loading.value = false
    errorMsg.value = e.message || '获取历史监控数据失败'
  }
}

function handleTimeSpanChange() {
  if (timer) {
    clearInterval(timer)
    timer = null
  }

  if (timeSpan.value === 'realtime') {
    historyEmpty.value = false
    fetchRealtimeMetrics()
    timer = setInterval(fetchRealtimeMetrics, 3000)
  } else {
    fetchHistoricalMetrics()
  }
}

function handleResize() {
  cpuChart?.resize()
  memChart?.resize()
  netChart?.resize()
  diskChart?.resize()
  latencyChart?.resize()
  lossChart?.resize()
}

onMounted(() => {
  handleTimeSpanChange()

  window.addEventListener('resize', handleResize)
  if (typeof ResizeObserver !== 'undefined') {
    resizeObserver = new ResizeObserver(() => handleResize())
    if (cpuChartEl.value?.parentElement) {
      resizeObserver.observe(cpuChartEl.value.parentElement)
    }
  }
})

// 页签被 KeepAlive 缓存后组件不会卸载，实时轮询会在后台一直打接口。
// 切走时停掉，切回时重启并立刻取一次，图表不留一段空白。
onDeactivated(() => {
  isActive = false
  if (timer) {
    clearInterval(timer)
    timer = null
  }
})

onActivated(() => {
  isActive = true
  if (needsRedrawOnActivate) {
    needsRedrawOnActivate = false
    handleTimeSpanChange()
  } else if (timeSpan.value === 'realtime' && !timer) {
    fetchRealtimeMetrics()
    timer = setInterval(fetchRealtimeMetrics, 3000)
  }
  // 隐藏期间容器尺寸可能变了，图表要重新按当前宽高绘制
  nextTick(handleResize)
})

onBeforeUnmount(() => {
  isUnmounted = true
  isActive = false
  if (timer) clearInterval(timer)
  window.removeEventListener('resize', handleResize)
  resizeObserver?.disconnect()
  cpuChart?.dispose()
  memChart?.dispose()
  netChart?.dispose()
  diskChart?.dispose()
  latencyChart?.dispose()
  lossChart?.dispose()
})

watch(() => props.hostId, () => {
  reqSeq++
  currentMetrics.value = null
  realtimePoints.value = []
  errorMsg.value = ''
  historyEmpty.value = false
  if (isActive) handleTimeSpanChange()
  else needsRedrawOnActivate = true
})

watch(() => settings.themeMode, () => {
  if (!isActive) { needsRedrawOnActivate = true; return }
  handleTimeSpanChange()
})
</script>

<template>
  <div class="metrics-pane-container">
    <!-- 顶部时间跨度切换栏 -->
    <div class="metrics-sub-toolbar">
      <div class="toolbar-left">
        <NRadioGroup v-model:value="timeSpan" size="small" @update:value="handleTimeSpanChange">
          <NRadioButton value="realtime">实时 (3s)</NRadioButton>
          <NRadioButton value="1h">近 1 小时</NRadioButton>
          <NRadioButton value="24h">近 24 小时</NRadioButton>
          <NRadioButton value="7d">近 7 天</NRadioButton>
        </NRadioGroup>
        <span class="mode-hint">
          {{
            timeSpan === 'realtime'
              ? '每 3 秒实时轮询采样'
              : timeSpan === '1h'
              ? '15 秒粒度聚合'
              : timeSpan === '24h'
              ? '1 分钟粒度聚合'
              : '15 分钟粒度聚合 (保存 7 天)'
          }}
        </span>
      </div>
      <div class="toolbar-right">
        <NButton size="tiny" quaternary @click="handleTimeSpanChange">
          <template #icon><NIcon :component="RefreshOutline" /></template>
          刷新
        </NButton>
      </div>
    </div>

    <NSpin v-if="loading && (!cpuChart || timeSpan !== 'realtime')" class="spin-box" />

    <!-- 实时快捷指标条：负载 / Swap / 硬盘 / 连接数 / 进程数 / CPU 型号 -->
    <div v-if="currentMetrics" class="quick-stats-strip">
      <div class="stat-chip">
        <span class="chip-label">负载 (1/5/15m)</span>
        <span class="chip-value mono" :style="{ color: loadColor }">
          {{ (currentMetrics.load1 ?? 0).toFixed(2) }} / {{ (currentMetrics.load5 ?? 0).toFixed(2) }} / {{ (currentMetrics.load15 ?? 0).toFixed(2) }}
        </span>
      </div>
      <div class="stat-chip">
        <span class="chip-label">Swap</span>
        <span class="chip-value mono">
          <template v-if="swapPct !== null">{{ fmtMemBytes(currentMetrics.swap_used ?? 0) }} / {{ fmtMemBytes(currentMetrics.swap_total ?? 0) }} ({{ swapPct.toFixed(1) }}%)</template>
          <template v-else>未启用</template>
        </span>
      </div>
      <div class="stat-chip">
        <span class="chip-label">硬盘</span>
        <span class="chip-value mono">
          <template v-if="diskPct !== null">{{ formatDiskBytes(diskUsed) }} / {{ formatDiskBytes(diskTotal) }} ({{ diskPct.toFixed(1) }}%)</template>
          <template v-else>暂无数据</template>
        </span>
      </div>
      <div class="stat-chip">
        <span class="chip-label">TCP 连接</span>
        <span class="chip-value mono">{{ currentMetrics.tcp_established ?? 0 }} <span class="chip-sub">ESTABLISHED</span></span>
      </div>
      <div class="stat-chip">
        <span class="chip-label">UDP</span>
        <span class="chip-value mono">{{ currentMetrics.udp_count ?? 0 }}</span>
      </div>
      <div class="stat-chip">
        <span class="chip-label">进程数</span>
        <span class="chip-value mono">{{ currentMetrics.process_count ?? 0 }}</span>
      </div>
      <div v-if="currentMetrics.cpu_model" class="stat-chip chip-wide">
        <span class="chip-label">CPU 型号</span>
        <span class="chip-value chip-model" :title="currentMetrics.cpu_model">{{ currentMetrics.cpu_model }}</span>
      </div>
    </div>

    <!-- 月度流量统计 -->
    <div v-if="currentMetrics && (currentMetrics.month_rx || currentMetrics.month_tx)" class="monthly-traffic-card">
      <div class="traffic-header">
        <span class="traffic-title">本月流量</span>
        <span class="traffic-cycle">按账单周期累计 · Agent 重启/主机重启自动校正</span>
        <NButton v-if="isAdmin" size="tiny" quaternary @click="openCorrectModal">校正</NButton>
      </div>
      <div class="traffic-row">
        <div class="traffic-item">
          <span class="traffic-dir down">↓ 下行 (RX)</span>
          <span class="traffic-value mono">{{ fmtTrafficBytes(currentMetrics.month_rx ?? 0) }}</span>
        </div>
        <div class="traffic-item">
          <span class="traffic-dir up">↑ 上行 (TX)</span>
          <span class="traffic-value mono">{{ fmtTrafficBytes(currentMetrics.month_tx ?? 0) }}</span>
        </div>
        <div class="traffic-item">
          <span class="traffic-dir total">Σ 合计</span>
          <span class="traffic-value mono">{{ fmtTrafficBytes((currentMetrics.month_rx ?? 0) + (currentMetrics.month_tx ?? 0)) }}</span>
        </div>
      </div>
    </div>

    <!-- 月流量手动校正：统计出错（如幻影累计）时把本月累计改回正确值 -->
    <NModal
      v-model:show="showCorrectModal"
      preset="card"
      title="校正本月流量"
      style="width: 440px; max-width: 95vw"
    >
      <NForm label-placement="top" size="small">
        <NFormItem label="下行 (RX) · GB">
          <NInputNumber
            v-model:value="correctForm.rxGB"
            :min="0"
            :precision="2"
            placeholder="例如: 22.6"
            style="width: 100%"
          />
        </NFormItem>
        <NFormItem label="上行 (TX) · GB">
          <NInputNumber
            v-model:value="correctForm.txGB"
            :min="0"
            :precision="2"
            placeholder="例如: 4.8"
            style="width: 100%"
          />
        </NFormItem>
        <p class="muted" style="margin: 0">
          输入本月真实的累计流量（与服务商账单一致的数值）。校正后 Agent
          直接按该值继续累计，之后只加新产生的流量。Agent 离线或版本过旧时
          校正不会生效，请先确认 Agent 在线。
        </p>
      </NForm>
      <template #footer>
        <NSpace justify="end">
          <NButton @click="showCorrectModal = false">取消</NButton>
          <NButton type="primary" :loading="correcting" @click="handleCorrectSave">
            应用校正
          </NButton>
        </NSpace>
      </template>
    </NModal>

    <!-- 挂载点容量：逐分区明细，最满的排在最前面 -->
    <div v-if="currentMetrics && sortedMounts.length" class="mounts-card">
      <div class="mounts-header">
        <span class="mounts-title">挂载点容量</span>
        <span class="mounts-hint">按使用率从高到低</span>
      </div>
      <NGrid cols="1 s:2" :x-gap="12" :y-gap="8" responsive="screen">
        <NGridItem v-for="m in sortedMounts" :key="m.path">
          <div class="mount-bar">
            <div class="mount-label">{{ m.path }}</div>
            <div class="mount-progress">
              <NProgress :percentage="mountPct(m)" :status="mountStatus(m)" :show-indicator="false" :height="6" />
              <div class="mount-info">{{ formatDiskBytes(m.used) }} / {{ formatDiskBytes(m.total) }} ({{ mountPct(m).toFixed(1) }}%)</div>
            </div>
          </div>
        </NGridItem>
      </NGrid>
    </div>

    <div v-show="!historyEmpty && (!loading || cpuChart)" class="grid-4-container">
      <NGrid cols="1 s:2" :x-gap="14" :y-gap="14" responsive="screen">
        <!-- 1. CPU 监控 -->
        <NGridItem>
          <div class="chart-card">
            <div ref="cpuChartEl" class="echarts-box"></div>
          </div>
        </NGridItem>

        <!-- 2. 内存 监控 -->
        <NGridItem>
          <div class="chart-card">
            <div ref="memChartEl" class="echarts-box"></div>
          </div>
        </NGridItem>

        <!-- 3. 网络吞吐 监控 -->
        <NGridItem>
          <div class="chart-card">
            <div ref="netChartEl" class="echarts-box"></div>
          </div>
        </NGridItem>

        <!-- 4. 磁盘吞吐 监控 -->
        <NGridItem>
          <div class="chart-card">
            <div ref="diskChartEl" class="echarts-box"></div>
          </div>
        </NGridItem>

        <!-- 5. 网络延迟 监控（三网，需在主机配置中开启延迟/丢包监控） -->
        <NGridItem v-if="probeEnabled">
          <div class="chart-card">
            <div ref="latencyChartEl" class="echarts-box"></div>
          </div>
        </NGridItem>

        <!-- 6. 丢包率 监控（三网，需在主机配置中开启延迟/丢包监控） -->
        <NGridItem v-if="probeEnabled">
          <div class="chart-card">
            <div ref="lossChartEl" class="echarts-box"></div>
          </div>
        </NGridItem>
      </NGrid>
    </div>

    <!-- 历史档位无数据：明示空态与数据来源，避免误以为档位切换无效 -->
    <div v-if="timeSpan !== 'realtime' && historyEmpty && !loading" class="history-empty-box">
      <NEmpty description="该时间段暂无历史数据">
        <template #extra>
          <span class="muted">
            服务端每 15 秒自动采样并保存 7 天；主机离线时段与服务端重启后的时段不会有数据，可稍后切回「实时」等待采样积累。
          </span>
        </template>
      </NEmpty>
    </div>

    <NTag v-if="errorMsg" type="warning" class="error-banner">
      {{ errorMsg }}
    </NTag>
  </div>
</template>

<style scoped lang="scss">
.metrics-pane-container {
  display: flex;
  flex-direction: column;
  gap: 12px;

  .metrics-sub-toolbar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 2px 0 8px;

    .toolbar-left {
      display: flex;
      align-items: center;
      gap: 10px;

      .mode-hint {
        font-size: 12px;
        color: var(--text-secondary);
      }
    }
  }

  .history-empty-box {
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 48px 0;
    background-color: var(--bg-card-subtle);
    border: 1px dashed var(--border-color);
    border-radius: 6px;

    .muted {
      font-size: 12px;
      color: var(--text-secondary);
    }
  }

  .quick-stats-strip {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;

    .stat-chip {
      display: flex;
      flex-direction: column;
      gap: 2px;
      padding: 8px 12px;
      background-color: var(--bg-card-subtle);
      border: 1px solid var(--border-color);
      border-radius: 6px;
      min-width: 120px;
      box-shadow: var(--shadow-sm);

      &.chip-wide {
        flex: 1;
        min-width: 200px;
      }

      .chip-label {
        font-size: 11px;
        color: var(--text-secondary);
      }

      .chip-value {
        font-size: 13px;
        font-weight: 600;
        color: var(--text-primary);

        &.mono {
          font-family: 'SFMono-Regular', Consolas, monospace;
        }

        .chip-sub {
          // 数字与 ESTABLISHED 之间只靠模板里的单空格，渲染后几乎贴在一起
          // （走查第 9 条："127 ESTABLISHED" 无间距）；改用固定外边距保证间距。
          margin-left: 6px;
          font-size: 10px;
          font-weight: 400;
          color: var(--text-secondary);
        }
      }

      .chip-model {
        font-weight: 500;
        white-space: nowrap;
        overflow: hidden;
        text-overflow: ellipsis;
      }
    }
  }

  .mounts-card {
    background-color: var(--bg-card-subtle);
    border: 1px solid var(--border-color);
    border-radius: 6px;
    padding: 10px 14px;
    box-shadow: var(--shadow-sm);

    .mounts-header {
      display: flex;
      align-items: baseline;
      justify-content: space-between;
      gap: 8px;
      margin-bottom: 8px;

      .mounts-title {
        font-size: 13px;
        font-weight: 600;
      }

      .mounts-hint {
        font-size: 11px;
        color: var(--text-secondary);
      }
    }

    .mount-bar {
      margin-bottom: 8px;

      .mount-label {
        font-size: 12px;
        color: var(--text-secondary);
        margin-bottom: 2px;
      }

      .mount-progress {
        display: flex;
        align-items: center;
        gap: 8px;

        .mount-info {
          font-size: 13px;
          font-weight: 600;
          color: var(--text-primary);
          white-space: nowrap;
        }
      }
    }
  }

  .monthly-traffic-card {
    background-color: var(--bg-card-subtle);
    border: 1px solid var(--border-color);
    border-radius: 6px;
    padding: 10px 14px;
    box-shadow: var(--shadow-sm);

    .traffic-header {
      display: flex;
      align-items: baseline;
      justify-content: space-between;
      gap: 8px;
      margin-bottom: 8px;

      .traffic-title {
        font-size: 13px;
        font-weight: 600;
      }

      .traffic-cycle {
        flex: 1;
        font-size: 11px;
        color: var(--text-secondary);
      }
    }

    .traffic-row {
      display: flex;
      flex-wrap: wrap;
      gap: 24px;

      .traffic-item {
        display: flex;
        align-items: baseline;
        gap: 8px;

        .traffic-dir {
          font-size: 12px;
          font-weight: 500;

          &.down { color: #3b82f6; }
          &.up { color: #8b5cf6; }
          &.total { color: var(--text-secondary); }
        }

        .traffic-value {
          font-size: 16px;
          font-weight: 600;
        }
      }
    }
  }

  .grid-4-container {
    .chart-card {
      background-color: var(--bg-card-subtle);
      border: 1px solid var(--border-color);
      border-radius: 6px;
      padding: 10px;
      height: 220px;
      position: relative;
      box-shadow: var(--shadow-sm);

      .echarts-box {
        width: 100%;
        height: 100%;
      }
    }
  }

  .spin-box {
    display: flex;
    justify-content: center;
    padding: 80px 0;
  }

  .error-banner {
    margin-top: 8px;
  }
}

/* ===================== 移动端适配 ===================== */
@media (max-width: 768px) {
  .metrics-pane-container {
    .metrics-sub-toolbar {
      flex-wrap: wrap;
      gap: 6px;

      .toolbar-left {
        flex-wrap: wrap;
        gap: 6px;

        .mode-hint {
          width: 100%;
        }
      }
    }

    .quick-stats-strip {
      .stat-chip {
        flex: 1 1 calc(50% - 8px);
        min-width: 0;

        &.chip-wide {
          flex: 1 1 100%;
        }
      }
    }

    .monthly-traffic-card {
      .traffic-row {
        gap: 12px;

        .traffic-item {
          flex: 1 1 100%;

          .traffic-value {
            font-size: 14px;
          }
        }
      }
    }

    .grid-4-container {
      .chart-card {
        height: 200px;
      }
    }
  }
}
</style>
