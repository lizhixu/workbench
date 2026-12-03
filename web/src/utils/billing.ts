import type { Host } from '../api/types'

export const CURRENCY_SYMBOL_MAP: Record<string, string> = {
  CNY: '¥',
  USD: '$',
  EUR: '€',
  HKD: 'HK$',
  JPY: '¥',
  GBP: '£',
  USDT: 'USDT ',
}

export const PAY_AS_YOU_GO_CYCLE = '按量计费'

/** 判断主机是否配置了有效数值型价格（> 0）。 */
export function hasNumericPrice(h: Pick<Host, 'price'>): boolean {
  if (h.price === undefined || h.price === null || h.price === ('' as unknown)) {
    return false
  }
  const n = Number(h.price)
  return Number.isFinite(n) && n > 0
}

/** 判断主机是否具备可展示的资费条目（正数价格，或显式设为按量计费）。 */
export function hasBillingPrice(h: Pick<Host, 'price' | 'billing_cycle'>): boolean {
  return hasNumericPrice(h) || (h.billing_cycle || '').trim() === PAY_AS_YOU_GO_CYCLE
}

/** 格式化主机资费展示文本；无有效价格且非按量计费时返回 "-"，避免输出孤立 "/ 年付"。 */
export function formatBillingPrice(h: Pick<Host, 'price' | 'currency' | 'billing_cycle'>): string {
  const cycle = (h.billing_cycle || '').trim()
  if (!hasNumericPrice(h)) {
    return cycle === PAY_AS_YOU_GO_CYCLE ? PAY_AS_YOU_GO_CYCLE : '-'
  }
  const currency = (h.currency || 'CNY').trim() || 'CNY'
  const curSymbol = CURRENCY_SYMBOL_MAP[currency] || `${currency} `
  const cycleSuffix = cycle ? ` / ${cycle}` : ''
  return `${curSymbol}${h.price}${cycleSuffix}`
}

export function hasTrafficLimit(h: Pick<Host, 'traffic_limit_gb'>): boolean {
  return (
    h.traffic_limit_gb !== undefined &&
    h.traffic_limit_gb !== null &&
    Number.isFinite(Number(h.traffic_limit_gb)) &&
    Number(h.traffic_limit_gb) > 0
  )
}

export function hasExpiresAt(h: Pick<Host, 'expires_at'>): boolean {
  return !!(h.expires_at && h.expires_at.trim())
}

export function hasRenewalUrl(h: Pick<Host, 'renewal_url'>): boolean {
  return !!(h.renewal_url && h.renewal_url.trim())
}

export function hasBillingNotes(h: Pick<Host, 'notes'>): boolean {
  return !!(h.notes && h.notes.trim())
}

/** 列表卡片概要行是否有任一可展示的财务/流量/备注字段。 */
export function hasHostBillingSummary(
  h: Pick<Host, 'price' | 'billing_cycle' | 'traffic_limit_gb' | 'expires_at' | 'notes'>,
): boolean {
  return hasBillingPrice(h) || hasTrafficLimit(h) || hasExpiresAt(h) || hasBillingNotes(h)
}

/** 详情顶栏规格列是否有任一可展示的财务/流量/续费/备注字段（含独立续费行）。 */
export function hasHostBannerBilling(
  h: Pick<Host, 'price' | 'billing_cycle' | 'traffic_limit_gb' | 'expires_at' | 'renewal_url' | 'notes'>,
): boolean {
  return hasHostBillingSummary(h) || hasRenewalUrl(h)
}
