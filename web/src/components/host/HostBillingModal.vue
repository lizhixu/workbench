<script setup lang="ts">
import { ref, watch } from 'vue'
import {
  NModal, NForm, NFormItem, NInput, NInputNumber, NSelect, NSwitch,
  NButton, NSpace, NGrid, NGridItem, NDatePicker, useMessage,
} from 'naive-ui'
import { updateHostBilling } from '../../api/hosts'
import type { Host, HostBillingConfig } from '../../api/types'
import { hasNumericPrice, hasTrafficLimit, PAY_AS_YOU_GO_CYCLE } from '../../utils/billing'

const props = defineProps<{
  show: boolean
  host: Host | null
}>()

const emit = defineEmits<{
  (e: 'update:show', value: boolean): void
  (e: 'saved'): void
}>()

const message = useMessage()
const saving = ref(false)

const currencyOptions = [
  { label: 'CNY (人民币 ¥)', value: 'CNY' },
  { label: 'USD (美元 $)', value: 'USD' },
  { label: 'EUR (欧元 €)', value: 'EUR' },
  { label: 'HKD (港币 HK$)', value: 'HKD' },
  { label: 'JPY (日元 ¥)', value: 'JPY' },
  { label: 'GBP (英镑 £)', value: 'GBP' },
  { label: 'USDT (泰达币)', value: 'USDT' },
]

const cycleOptions = [
  { label: '月付 (Monthly)', value: '月付' },
  { label: '季付 (Quarterly)', value: '季付' },
  { label: '半年付 (Semi-Annually)', value: '半年付' },
  { label: '年付 (Annually)', value: '年付' },
  { label: '两年付 (Biennially)', value: '两年付' },
  { label: '三年付 (Triennially)', value: '三年付' },
  { label: '一次性 (One-time)', value: '一次性' },
  { label: '按量计费 (Pay As You Go)', value: '按量计费' },
]

const calcTypeOptions = [
  { label: '上行 + 下行 (双向)', value: 'both' },
  { label: '仅上行 (出向流量)', value: 'out' },
  { label: '仅下行 (入向流量)', value: 'in' },
]

interface BillingFormState {
  price: number | null
  currency: string | null
  billing_cycle: string | null
  expires_at: string
  auto_renewal: boolean
  traffic_limit_gb: number | null
  traffic_calc_type: string
  traffic_reset_day: number | null
  renewal_url: string
  probe_enabled: boolean
  probe_targets: Record<string, string>
  notes: string
}

const form = ref<BillingFormState>({
  price: null,
  currency: null,
  billing_cycle: null,
  expires_at: '',
  auto_renewal: false,
  traffic_limit_gb: null,
  traffic_calc_type: 'both',
  traffic_reset_day: 1,
  renewal_url: '',
  probe_enabled: false,
  probe_targets: { telecom: '', unicom: '', mobile: '' },
  notes: '',
})

const expiresTimestamp = ref<number | null>(null)

watch(
  () => props.show,
  (val) => {
    if (val && props.host) {
      const h = props.host
      const priced = hasNumericPrice(h)
      const rawCycle = (h.billing_cycle || '').trim()
      form.value = {
        price: priced ? Number(h.price) : null,
        // 未配置正数价格时不强行回填 "CNY" / "年付"，防止仅保存探测开关或备注时污染资费字段
        currency: priced ? ((h.currency || '').trim() || 'CNY') : null,
        billing_cycle: priced
          ? (rawCycle || '年付')
          : (rawCycle === PAY_AS_YOU_GO_CYCLE ? PAY_AS_YOU_GO_CYCLE : null),
        expires_at: h.expires_at || '',
        auto_renewal: !!h.auto_renewal,
        traffic_limit_gb: hasTrafficLimit(h) ? Number(h.traffic_limit_gb) : null,
        traffic_calc_type: h.traffic_calc_type || 'both',
        traffic_reset_day: h.traffic_reset_day || 1,
        renewal_url: h.renewal_url || '',
        probe_enabled: !!h.probe_enabled,
        probe_targets: {
          telecom: h.probe_targets?.telecom || '',
          unicom: h.probe_targets?.unicom || '',
          mobile: h.probe_targets?.mobile || '',
        },
        notes: h.notes || '',
      }
      if (h.expires_at) {
        const d = new Date(h.expires_at)
        expiresTimestamp.value = isNaN(d.getTime()) ? null : d.getTime()
      } else {
        expiresTimestamp.value = null
      }
    }
  },
  { immediate: true },
)

function handlePriceChange(val: number | null) {
  form.value.price = val
  if (val !== null && Number.isFinite(val) && val > 0) {
    if (!form.value.currency) form.value.currency = 'CNY'
    if (!form.value.billing_cycle) form.value.billing_cycle = '年付'
  }
}

function handleDateChange(ts: number | null) {
  if (!ts) {
    form.value.expires_at = ''
    return
  }
  const d = new Date(ts)
  const y = d.getFullYear()
  const m = String(d.getMonth() + 1).padStart(2, '0')
  const day = String(d.getDate()).padStart(2, '0')
  form.value.expires_at = `${y}/${m}/${day}`
}

async function handleSave() {
  if (!props.host) return
  saving.value = true
  try {
    const numericPrice =
      form.value.price !== null && Number.isFinite(form.value.price) && form.value.price > 0
        ? form.value.price
        : 0
    const cycle = (form.value.billing_cycle || '').trim()
    const currency = (form.value.currency || '').trim()
    const payload: HostBillingConfig = {
      price: numericPrice,
      currency: numericPrice > 0 ? currency : '',
      billing_cycle: numericPrice > 0 || cycle === PAY_AS_YOU_GO_CYCLE ? cycle : '',
      expires_at: form.value.expires_at.trim(),
      auto_renewal: form.value.auto_renewal,
      traffic_limit_gb:
        form.value.traffic_limit_gb !== null &&
        Number.isFinite(form.value.traffic_limit_gb) &&
        form.value.traffic_limit_gb > 0
          ? form.value.traffic_limit_gb
          : 0,
      traffic_calc_type: form.value.traffic_calc_type || 'both',
      traffic_reset_day: form.value.traffic_reset_day || 1,
      renewal_url: form.value.renewal_url.trim(),
      probe_enabled: form.value.probe_enabled,
      probe_targets: {
        telecom: form.value.probe_targets.telecom.trim(),
        unicom: form.value.probe_targets.unicom.trim(),
        mobile: form.value.probe_targets.mobile.trim(),
      },
      notes: form.value.notes.trim(),
    }
    await updateHostBilling(props.host.id, payload)
    message.success('主机财务与流量配置已保存')
    emit('update:show', false)
    emit('saved')
  } catch (e: any) {
    message.error(e.message || '保存失败')
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <NModal
    :show="show"
    preset="card"
    :title="`主机财务与规格配置 · ${host?.hostname || ''}`"
    style="width: 660px; max-width: 95vw"
    @update:show="(val) => emit('update:show', val)"
  >
    <NForm label-placement="top" size="small">
      <!-- 第一行：价格、货币、计费周期 -->
      <NGrid :cols="3" :x-gap="12">
        <NGridItem>
          <NFormItem label="价格">
            <NInputNumber
              :value="form.price"
              :min="0"
              :precision="2"
              clearable
              placeholder="例如: 111.11"
              style="width: 100%"
              @update:value="handlePriceChange"
            />
          </NFormItem>
        </NGridItem>
        <NGridItem>
          <NFormItem label="货币">
            <NSelect
              v-model:value="form.currency"
              :options="currencyOptions"
              clearable
              filterable
              tag
              placeholder="选择或输入币种"
            />
          </NFormItem>
        </NGridItem>
        <NGridItem>
          <NFormItem label="计费周期">
            <NSelect
              v-model:value="form.billing_cycle"
              :options="cycleOptions"
              clearable
              filterable
              tag
              placeholder="选择计费周期"
            />
          </NFormItem>
        </NGridItem>
      </NGrid>

      <!-- 第二行：到期时间、自动续费 -->
      <NGrid :cols="3" :x-gap="12">
        <NGridItem :span="2">
          <NFormItem label="到期时间">
            <NDatePicker
              v-model:value="expiresTimestamp"
              type="date"
              clearable
              format="yyyy/MM/dd"
              placeholder="请选择到期日期 (例如: 2028/11/11)"
              style="width: 100%"
              @update:value="handleDateChange"
            />
          </NFormItem>
        </NGridItem>
        <NGridItem>
          <NFormItem label="自动续费">
            <div style="display: flex; align-items: center; height: 34px; gap: 8px">
              <NSwitch v-model:value="form.auto_renewal" />
              <span style="font-size: 13px">{{ form.auto_renewal ? '已开启' : '未开启' }}</span>
            </div>
          </NFormItem>
        </NGridItem>
      </NGrid>

      <!-- 第三行：流量限制 (GB)、月流量计算类型、流量重置日 -->
      <NGrid :cols="3" :x-gap="12">
        <NGridItem>
          <NFormItem label="流量限制 (GB)">
            <NInputNumber
              v-model:value="form.traffic_limit_gb"
              :min="0"
              clearable
              placeholder="e.g. 1000"
              style="width: 100%"
            />
          </NFormItem>
        </NGridItem>
        <NGridItem>
          <NFormItem label="月流量计算类型">
            <NSelect
              v-model:value="form.traffic_calc_type"
              :options="calcTypeOptions"
            />
          </NFormItem>
        </NGridItem>
        <NGridItem>
          <NFormItem label="流量重置日">
            <NInputNumber
              v-model:value="form.traffic_reset_day"
              :min="1"
              :max="28"
              placeholder="每月 1 日"
              style="width: 100%"
            />
          </NFormItem>
        </NGridItem>
      </NGrid>

      <!-- 第四行：续费地址 -->
      <NFormItem label="续费地址 (控制台或服务商链接)">
        <NInput
          v-model:value="form.renewal_url"
          placeholder="例如: https://console.example.com/vps/billing"
        />
      </NFormItem>

      <!-- 第五行：延迟/丢包监控开关与三网探测目标 -->
      <NFormItem label="延迟 / 丢包监控（三网）">
        <div style="display: flex; align-items: center; height: 34px; gap: 8px">
          <NSwitch v-model:value="form.probe_enabled" />
          <span style="font-size: 13px">{{ form.probe_enabled ? '已开启' : '已关闭' }}</span>
        </div>
      </NFormItem>
      <NGrid :cols="3" :x-gap="12">
        <NGridItem>
          <NFormItem label="电信">
            <NInput
              v-model:value="form.probe_targets.telecom"
              :disabled="!form.probe_enabled"
              placeholder="zj-ct-v4.ip.zstaticcdn.com:80"
            />
          </NFormItem>
        </NGridItem>
        <NGridItem>
          <NFormItem label="联通">
            <NInput
              v-model:value="form.probe_targets.unicom"
              :disabled="!form.probe_enabled"
              placeholder="zj-cu-v4.ip.zstaticcdn.com:80"
            />
          </NFormItem>
        </NGridItem>
        <NGridItem>
          <NFormItem label="移动">
            <NInput
              v-model:value="form.probe_targets.mobile"
              :disabled="!form.probe_enabled"
              placeholder="zj-cm-v4.ip.zstaticcdn.com:80"
            />
          </NFormItem>
        </NGridItem>
      </NGrid>
      <p class="muted tip-hint" style="margin: -2px 0 8px">
        每 30 秒对三个运营商的探测目标各发起一轮 TCP 探测（4 次尝试，延迟取中位数），资源监控据此展示三网的网络延迟与丢包率。留空 = 不探测该运营商；全部留空时使用按主机所在地自动选取的 Zstatic CDN 默认节点。修改后对在线主机立即生效；离线主机在下次重连时生效。
      </p>

      <!-- 第六行：备注说明 -->
      <NFormItem label="备注信息">
        <NInput
          v-model:value="form.notes"
          type="textarea"
          :rows="2"
          placeholder="可记录主机优惠码、套餐配置、独立 IP 数、用途等任意备注说明"
        />
      </NFormItem>
    </NForm>

    <template #footer>
      <NSpace justify="end">
        <NButton @click="emit('update:show', false)">取消</NButton>
        <NButton type="primary" :loading="saving" @click="handleSave">
          保存配置
        </NButton>
      </NSpace>
    </template>
  </NModal>
</template>

<style scoped lang="scss">
:deep(.n-form-item) {
  margin-bottom: 8px;
}
</style>
