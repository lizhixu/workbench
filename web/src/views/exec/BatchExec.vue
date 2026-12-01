<script setup lang="ts">
import { ref, computed, onMounted, watch, h } from 'vue'
import { useRoute } from 'vue-router'
import {
  NCard, NSpace, NButton, NInput, NSelect, NCheckbox, NDataTable,
  useMessage, useDialog, NSpin, NIcon, NTag, NModal, NEmpty,
} from 'naive-ui'
import { CopyOutline, BookmarksOutline } from '@vicons/ionicons5'
import { listHosts, batchExec } from '../../api/hosts'
import { listCommands, markCommandUsed, type CommandEntry } from '../../api/commands'
import type { Host, BatchExecResult } from '../../api/types'
import { copyToClipboard } from '../../utils/clipboard'

// KeepAlive 按组件名缓存页签视图，名字必须与 AppShell 里登记的一致
defineOptions({ name: 'BatchExec' })

const message = useMessage()
const dialog = useDialog()
const route = useRoute()
const hosts = ref<Host[]>([])
const loading = ref(true)
const selectedHostIds = ref<string[]>([])
const command = ref('')
const shell = ref('')
const isScript = ref(false)
const running = ref(false)
const results = ref<BatchExecResult[]>([])

// Saved-command library picker.
const showLibrary = ref(false)
const libraryEntries = ref<CommandEntry[]>([])
const libraryLoading = ref(false)
const libraryKeyword = ref('')

const onlineHostCount = computed(() => hosts.value.filter((h) => h.status === 'online').length)
const offlineHostCount = computed(() => hosts.value.length - onlineHostCount.value)
const canRun = computed(() => command.value.trim() !== '' && selectedHostIds.value.length > 0)
const runDisabledReason = computed(() => {
  if (!command.value.trim() && selectedHostIds.value.length === 0) return '请输入命令并选择目标主机后执行'
  if (!command.value.trim()) return '请输入命令后执行'
  if (selectedHostIds.value.length === 0) return '请先选择目标主机'
  return ''
})

const shellOptions = [
  { label: '自动', value: '' },
  { label: 'bash', value: 'bash' },
  { label: 'sh', value: 'sh' },
  { label: 'powershell', value: 'powershell' },
  { label: 'cmd', value: 'cmd' },
]

const filteredLibrary = computed(() => {
  const kw = libraryKeyword.value.trim().toLowerCase()
  if (!kw) return libraryEntries.value
  return libraryEntries.value.filter(
    (e) =>
      e.name.toLowerCase().includes(kw) ||
      e.content.toLowerCase().includes(kw) ||
      (e.description || '').toLowerCase().includes(kw),
  )
})

async function openLibrary() {
  showLibrary.value = true
  libraryLoading.value = true
  try {
    libraryEntries.value = await listCommands()
  } catch (e: any) {
    message.error(e.message || '加载常用命令失败')
  } finally {
    libraryLoading.value = false
  }
}

// applyLibraryEntry drops the saved command into the editable draft rather than
// executing it, matching the "生成的命令默认进入可编辑草稿" requirement.
async function applyLibraryEntry(entry: CommandEntry) {
  command.value = entry.content
  shell.value = entry.shell
  isScript.value = entry.content.includes('\n')
  showLibrary.value = false
  message.success(`已套用「${entry.name}」，确认后再执行`)
  try {
    await markCommandUsed(entry.id)
  } catch {
    // Usage counting is best-effort; never block the operator on it.
  }
}

async function loadHosts() {
  loading.value = true
  try {
    const res = await listHosts()
    hosts.value = res.data || res
    // 离线主机不可选：剔除此前已选、现已离线的主机，避免带着失效勾选执行
    selectedHostIds.value = selectedHostIds.value.filter((id) =>
      hosts.value.some((h) => h.id === id && h.status === 'online'),
    )
  } catch (e: any) {
    message.error(e.message)
  } finally {
    loading.value = false
  }
}

async function run() {
  if (!command.value.trim()) {
    message.warning('请输入命令')
    return
  }
  if (selectedHostIds.value.length === 0) {
    message.warning('请选择目标主机')
    return
  }
  running.value = true
  results.value = []
  try {
    results.value = await batchExec(selectedHostIds.value, command.value, shell.value, 120)
  } catch (e: any) {
    // 409 = high-risk command requires confirmation.
    if (e.status === 409 && e.needsConfirm) {
      running.value = false
      dialog.warning({
        title: '高危命令确认',
        content: `该命令被标记为高危操作：${e.message || '需要二次确认'}\n\n即将执行的命令：\n${command.value}`,
        positiveText: '确认执行',
        negativeText: '取消',
        onPositiveClick: async () => {
          running.value = true
          try {
            results.value = await batchExec(selectedHostIds.value, command.value, shell.value, 120, true)
          } catch (e2: any) {
            message.error(e2.message || '执行失败')
          } finally {
            running.value = false
          }
        },
      })
      return
    }
    // 403 = blocked by policy.
    if (e.status === 403) {
      message.error(`命令已被拦截：${e.message || '命中黑名单规则'}`)
    } else {
      message.error(e.message || '执行失败')
    }
  } finally {
    running.value = false
  }
}

async function copyCommand() {
  if (!command.value.trim()) {
    message.warning('请先输入需要复制的命令')
    return
  }
  const ok = await copyToClipboard(command.value)
  if (ok) {
    message.success('已复制命令到剪贴板')
  } else {
    message.error('复制失败，请手动选中文本复制')
  }
}

// 复制时按 stdout / stderr / error 分段：三者可能同时存在，旧的 `stdout ||
// stderr` 会把失败命令最关键的 stderr 吞掉。每段先去掉尾部换行再拼，否则
// stdout 自带的结尾换行会在 `[stderr]` 前多出一个空行。
function copyBody(r: BatchExecResult) {
  const parts: string[] = []
  if (r.stdout) parts.push(r.stdout.trimEnd())
  if (r.stderr) parts.push(`[stderr]\n${r.stderr.trimEnd()}`)
  if (r.error) parts.push(`[error] ${r.error}`)
  return parts.join('\n')
}

async function copyResult(r: BatchExecResult) {
  // 没输出的命令（mkdir、rm、service 重启）也要能复制出结果：回退到退出码，
  // 否则单条复制只剩一句「无输出」，而「复制全部」那边是有兜底的。
  const content = copyBody(r) || (r.exit_code !== undefined ? `退出码: ${exitDisplay(r)}` : '')
  if (!content) {
    message.warning('该执行结果无输出内容')
    return
  }
  const ok = await copyToClipboard(content)
  if (ok) {
    message.success('已复制执行输出到剪贴板')
  } else {
    message.error('复制失败，请手动选中文本复制')
  }
}

// 结果表按所选主机逐行呈现：主机名而不是裸 ID，输出与耗时都来自同一次执行回执。
const hostNameById = computed(() => {
  const m = new Map<string, string>()
  for (const h of hosts.value) m.set(h.id, h.hostname || h.id)
  return m
})

const resultSummary = computed(() => {
  let ok = 0
  let failed = 0
  for (const r of results.value) {
    if (r.error || r.exit_code !== 0) failed++
    else ok++
  }
  return { ok, failed }
})

function hostLabel(id: string) {
  return hostNameById.value.get(id) || id
}

function fmtDuration(ms?: number, hasError = false) {
  if (ms === undefined || ms === null || Number.isNaN(ms)) return '—'
  const n = Number(ms)
  // 超时/离线行没有真实耗时，0 显示成「0 ms」会被读成瞬间执行完
  if (n <= 0) return hasError ? '—' : '0 ms'
  if (n < 1000) return `${n} ms`
  const s = n / 1000
  const text = s < 10 ? s.toFixed(1).replace(/\.0$/, '') : String(Math.round(s))
  return `${text} s`
}

// 退出码的唯一展示口径：没有退出码（离线/超时）时不能显示 0，否则看起来像
// 执行成功。表格单元格和复制文本共用它，避免两处各写一套判断。
function exitDisplay(r: BatchExecResult) {
  return r.error && !r.exit_code ? '—' : String(r.exit_code ?? '—')
}

// 命令输出常是无空格的超长单行（base64、长路径）：内置 ellipsis tooltip 默认
// 单行铺开且无宽度上限，弹层会宽到被视口裁掉（DESIGN.md §9.4）。限宽 + 任意
// 断行 + 限高内滚（tooltip 选项原样透传给 NTooltip），并保留换行让多行脚本
// 输出在弹层里仍按行显示。宽度 420 与 global.scss 的浮层兜底同口径——超过
// 视口可用宽度时 Naive 会退化成右对齐定位，反而把弹层推出左边界。
const OUTPUT_ELLIPSIS = {
  tooltip: {
    scrollable: true,
    style: { maxWidth: '420px' },
    contentStyle: {
      maxHeight: '320px',
      whiteSpace: 'pre-wrap' as const,
      wordBreak: 'break-all' as const,
    },
  },
}

function outputCell(text: string) {
  if (!text) return h('span', { class: 'cell-empty' }, '—')
  return h('span', { class: 'cell-mono' }, text)
}

function exitCell(r: BatchExecResult) {
  // 没有退出码（agent 离线/超时）时不能借 0 冒充成功，显示占位而不是绿标签。
  const text = exitDisplay(r)
  if (text === '—') {
    return h(NTag, { size: 'small', type: 'warning', bordered: false }, { default: () => '—' })
  }
  return h(
    NTag,
    { size: 'small', type: r.exit_code === 0 ? 'success' : 'error', bordered: false },
    { default: () => text },
  )
}

async function copyAllResults() {
  if (!results.value.length) return
  const blocks = results.value.map((r) => {
    const body = copyBody(r) || '(无输出)'
    return `===== ${hostLabel(r.host_id)} (${r.host_id}) · 退出码 ${exitDisplay(r)} · ${fmtDuration(r.duration_ms, !!r.error)} =====\n${body}`
  })
  const ok = await copyToClipboard(blocks.join('\n\n'))
  if (ok) {
    message.success(`已复制 ${results.value.length} 台主机的执行输出`)
  } else {
    message.error('复制失败，请手动选中文本复制')
  }
}

const hostColumns = [
  {
    type: 'selection' as const,
    width: 40,
    // 离线主机列出但不可选（走查：离线主机无声缺席）
    disabled: (row: Host) => row.status !== 'online',
  },
  { title: '主机名', key: 'hostname', width: 220, ellipsis: { tooltip: true } },
  { title: '系统', key: 'os', width: 100, ellipsis: { tooltip: true } },
  {
    title: 'IP 地址',
    key: 'ip',
    width: 160,
    ellipsis: { tooltip: true },
    render: (row: Host) => row.public_ip || row.internal_ip || '-',
  },
  {
    title: '状态', key: 'status', width: 90,
    render: (row: Host) => row.status === 'online'
      ? h(NTag, { type: 'success', size: 'small', bordered: false }, { default: () => '在线' })
      : row.status === 'maintenance'
        ? h(NTag, { type: 'warning', size: 'small', bordered: false }, { default: () => '维护' })
        : h(NTag, { type: 'default', size: 'small', bordered: false }, { default: () => '离线' }),
  },
]

function rowProps(row: Host) {
  // 离线行整行不可点选，只读展示
  if (row.status !== 'online') {
    return { style: 'cursor: not-allowed' }
  }
  return {
    style: 'cursor: pointer',
    onClick: (e: MouseEvent) => {
      // 避免点在 checkbox 自身时触发双重 toggle
      if ((e.target as HTMLElement)?.closest('.n-checkbox')) return
      const idx = selectedHostIds.value.indexOf(row.id)
      if (idx === -1) {
        selectedHostIds.value = [...selectedHostIds.value, row.id]
      } else {
        selectedHostIds.value = selectedHostIds.value.filter((id) => id !== row.id)
      }
    },
  }
}

// 结果表：主机名 + 退出码 + 耗时 + stdout/stderr/error + 复制输出（DESIGN.md §6.8）。
// 各列固定宽度合计 1140，配 :scroll-x 横向滚动，窄屏也不挤成一列。
const resultColumns = [
  {
    title: '主机',
    key: 'host_id',
    width: 190,
    ellipsis: OUTPUT_ELLIPSIS,
    render: (r: BatchExecResult) => h('span', { class: 'cell-host' }, hostLabel(r.host_id)),
  },
  { title: '退出码', key: 'exit_code', width: 80, render: exitCell },
  {
    title: '耗时',
    key: 'duration_ms',
    width: 90,
    render: (r: BatchExecResult) => h('span', { class: 'cell-duration' }, fmtDuration(r.duration_ms, !!r.error)),
  },
  {
    title: 'stdout',
    key: 'stdout',
    width: 240,
    ellipsis: OUTPUT_ELLIPSIS,
    render: (r: BatchExecResult) => outputCell(r.stdout),
  },
  {
    title: 'stderr',
    key: 'stderr',
    width: 240,
    ellipsis: OUTPUT_ELLIPSIS,
    render: (r: BatchExecResult) => outputCell(r.stderr),
  },
  {
    title: '错误',
    key: 'error',
    width: 180,
    ellipsis: OUTPUT_ELLIPSIS,
    render: (r: BatchExecResult) => outputCell(r.error),
  },
  {
    title: '操作',
    key: 'actions',
    width: 120,
    // 操作列按钮组不换行（DESIGN.md §9.4）：只给列宽不留 NSpace wrap:false，
    // 「复制输出」仍会被挤成两行画出单元格。
    render: (r: BatchExecResult) =>
      h(NSpace, { wrap: false, size: 4, justify: 'center' }, {
        default: () => [
          h(NButton, {
            size: 'tiny',
            secondary: true,
            type: 'primary',
            onClick: () => copyResult(r),
          }, {
            icon: () => h(NIcon, { component: CopyOutline }),
            default: () => '复制输出',
          }),
        ],
      }),
  },
]

function applyRouteQuery() {
  if (route.query.command) {
    command.value = String(route.query.command)
  }
  if (route.query.shell) {
    shell.value = String(route.query.shell)
  }
  if (route.query.host_ids) {
    // 多台：逗号分隔的 id 列表；已知离线的主机不预选（离线不可执行）
    const ids = String(route.query.host_ids).split(',').map((s) => s.trim()).filter(Boolean)
    selectedHostIds.value = ids.filter((id) => {
      const t = hosts.value.find((h) => h.id === id)
      return t && t.status === 'online'
    })
  } else if (route.query.host_id) {
    const hid = String(route.query.host_id)
    // 已知离线的主机不预选（离线不可执行）
    const target = hosts.value.find((h) => h.id === hid)
    if (target && target.status !== 'online') return
    if (!selectedHostIds.value.includes(hid)) {
      selectedHostIds.value = [hid]
    }
  }
}

watch(
  () => route.query,
  () => {
    if (route.name !== 'batch-exec') return
    applyRouteQuery()
  },
  { deep: true },
)

onMounted(async () => {
  await loadHosts()
  applyRouteQuery()
})
</script>

<template>
  <div class="batch-exec-view page-flex-column">
    <div class="batch-exec-toolbar">
      <h2 class="page-title">推送命令</h2>
    </div>
    <div class="batch-exec-body">
      <NCard :bordered="false" class="command-card">
        <NSpace vertical :size="12">
          <NSpace align="center">
            <span>Shell:</span>
            <NSelect v-model:value="shell" :options="shellOptions" style="width: 140px" />
            <NCheckbox v-model:checked="isScript">多行脚本</NCheckbox>
            <NButton size="small" secondary @click="openLibrary">
              <template #icon><NIcon :component="BookmarksOutline" /></template>
              从常用命令库选取
            </NButton>
          </NSpace>
          <NInput
            v-model:value="command"
            :type="isScript ? 'textarea' : 'text'"
            :rows="isScript ? 6 : undefined"
            placeholder="输入要执行的命令，如: uptime; df -h; free -m"
          />
          <NSpace align="center">
            <NButton type="primary" :loading="running" :disabled="!canRun" @click="run">执行</NButton>
            <NButton secondary :disabled="!command.trim()" @click="copyCommand">
              <template #icon><NIcon :component="CopyOutline" /></template>
              复制命令
            </NButton>
            <span class="muted selected-count">已选 {{ selectedHostIds.length }} 台主机</span>
            <span v-if="runDisabledReason" class="run-hint">{{ runDisabledReason }}</span>
          </NSpace>
        </NSpace>
      </NCard>

      <NCard :bordered="false" class="table-flex-fill hosts-card" size="small">
        <template #header>
          <span class="card-title">选择目标主机</span>
        </template>
        <template #header-extra>
          <!-- 提示并入汇总行，省掉表格上方一整行文字，把高度留给数据区 -->
          <span class="host-count">共 {{ hosts.length }} 台（在线 {{ onlineHostCount }} 台 · 离线 {{ offlineHostCount }} 台，离线不可选）</span>
        </template>
        <div class="card-inner">
          <NSpin v-if="loading" />
          <template v-else>
            <!-- 主机勾选框：辅助性小表格，靠 flex-height 填满剩余高度、不分页（DESIGN.md §9.4 例外） -->
            <NDataTable
              flex-height
              :columns="hostColumns"
              :data="hosts"
              :row-key="(r: Host) => r.id"
              v-model:checked-row-keys="selectedHostIds"
              :row-props="rowProps"
              :bordered="false"
              size="small"
              :scroll-x="610"
            />
          </template>
        </div>
      </NCard>

      <NCard v-if="results.length > 0" :bordered="false" class="table-flex-fill result-card" size="small">
        <template #header>
          <span class="card-title">执行结果</span>
        </template>
        <template #header-extra>
          <NSpace align="center" :size="12">
            <span class="result-summary">
              共 {{ results.length }} 台 · 成功 <strong class="ok">{{ resultSummary.ok }}</strong>
              · 失败 <strong class="failed">{{ resultSummary.failed }}</strong>
            </span>
            <NButton size="tiny" secondary @click="copyAllResults">复制全部</NButton>
          </NSpace>
        </template>
        <!-- 结果条数 = 所选主机数，天然有限；表头固定、数据区随视口自适应滚动（DESIGN.md §9.4 例外） -->
        <div class="card-inner">
          <NDataTable
            flex-height
            :columns="resultColumns"
            :data="results"
            :row-key="(r: BatchExecResult) => r.host_id"
            :bordered="false"
            size="small"
            :scroll-x="1140"
          />
        </div>
      </NCard>
    </div>

    <!-- Saved-command library picker -->
    <NModal v-model:show="showLibrary" preset="card" title="常用命令库" style="width: 720px">
      <NSpace vertical :size="12">
        <NInput v-model:value="libraryKeyword" clearable placeholder="搜索名称 / 内容 / 说明" />
        <NSpin :show="libraryLoading">
          <div class="library-list">
            <div
              v-for="entry in filteredLibrary"
              :key="entry.id"
              class="library-item"
              @click="applyLibraryEntry(entry)"
            >
              <div class="library-head">
                <span class="library-name">{{ entry.name }}</span>
                <NTag size="tiny" :bordered="false">{{ entry.shell }}</NTag>
                <NTag v-if="!entry.owner" size="tiny" type="success" :bordered="false">共享</NTag>
                <span class="library-count">使用 {{ entry.use_count }} 次</span>
              </div>
              <code class="library-content">{{ entry.content }}</code>
              <div v-if="entry.description" class="library-desc">{{ entry.description }}</div>
            </div>
            <NEmpty v-if="!libraryLoading && !filteredLibrary.length" description="暂无匹配的常用命令，可在「系统设置 - 自定义常用命令」中维护" />
          </div>
        </NSpin>
      </NSpace>
    </NModal>
  </div>
</template>

<style scoped lang="scss">
.batch-exec-view {
  height: 100%;
  min-height: 0;
  box-sizing: border-box;
  overflow: hidden;
}
.batch-exec-toolbar {
  margin-bottom: 16px;
  flex-shrink: 0;
}
/* 命令编辑卡按内容定高，主机选择与执行结果两张表各吃一半剩余视口高度，
   表头固定、只有数据区滚动（DESIGN.md §9.4） */
.batch-exec-body {
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
  gap: 12px;
  overflow: hidden;
}
.command-card { flex: 0 0 auto; }
.hosts-card,
.result-card { flex: 1 1 0; }
/* 两张表卡里都还有一行卡头/提示：.table-flex-fill 会把卡片 content 的 padding
   清零，这里用内层容器补回内边距，同时保证表格仍能 flex 撑满、表格与卡头左右对齐 */
.card-inner {
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
  padding: 8px 16px 0;
  overflow: hidden;
}
/* 窄屏放不下上下分栏：页面改回自然滚动，两卡各给固定高度，表内仍可滚动 */
@media (max-width: 768px) {
  .batch-exec-view { overflow-y: auto; }
  .batch-exec-body { overflow: visible; }
  .hosts-card,
  .result-card { flex: 0 0 360px; height: 360px; }
  /* 卡头右侧汇总会挤压标题（「选择目标主机」被压成一列单字），窄屏只留标题 */
  .host-count { display: none; }
}
.page-title {
  margin: 0;
  font-size: 18px;
  font-weight: 600;
  color: var(--text-primary);
}
.muted { color: #9ca3af; font-size: 13px; }
.selected-count { margin-left: 8px; }
.run-hint { font-size: 12px; color: var(--text-secondary); }
.card-title { font-size: 16px; font-weight: 700; color: var(--text-primary); }
.host-count { font-size: 13px; color: var(--text-secondary); }
.result-summary { font-size: 12px; color: var(--text-secondary); }
.result-summary .ok { color: #059669; }
.result-summary .failed { color: #dc2626; }

/* 单元格内容由 columns render 生成，scoped 样式须 :deep() 穿透（DESIGN.md §9.4） */
:deep(.cell-host) { font-weight: 600; font-size: 13px; color: var(--text-primary); }
:deep(.cell-mono) { font-family: monospace; font-size: 12px; }
:deep(.cell-empty) { font-size: 12px; color: #9ca3af; }
:deep(.cell-duration) {
  font-size: 12px;
  color: var(--text-secondary);
  font-variant-numeric: tabular-nums;
}

.library-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
  max-height: 420px;
  overflow-y: auto;
}
.library-item {
  padding: 10px 12px;
  border: 1px solid var(--border-color);
  border-radius: 6px;
  background: var(--bg-card-subtle);
  cursor: pointer;
  transition: border-color 0.15s, background 0.15s;

  &:hover {
    border-color: #6366f1;
    background: var(--bg-hover);
  }
}
.library-head {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 6px;
}
.library-name {
  font-weight: 600;
  font-size: 14px;
  color: var(--text-primary);
}
.library-count {
  margin-left: auto;
  font-size: 12px;
  color: var(--text-secondary);
}
.library-content {
  display: block;
  padding: 6px 8px;
  border-radius: 4px;
  background: var(--cmd-box-bg);
  color: var(--cmd-text-color);
  font-family: monospace;
  font-size: 12px;
  white-space: pre-wrap;
  word-break: break-all;
}
.library-desc {
  margin-top: 6px;
  font-size: 12px;
  color: var(--text-secondary);
}
</style>