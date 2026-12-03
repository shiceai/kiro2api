// 用量口径（设置 → 价格）里管理端显示用的两项，每次打开管理端取一次，设置页保存后更新：
//   - 下游计费倍率：设了时，费用算式（用量页悬停、调用详情）和概览另外显示下游计费 = 官方价费用 × 倍率，给管理员和
//     credit、官方价费用对比成本；0 表示没设，不显示。
//   - credit 单价（美元/credit）：显示 credit 的地方悬停给出折合的美元金额；0 表示不折合。
import { ref } from 'vue'
import { api, type Metering, type MeteringView } from '@/api/client'
import { fmtCost } from '@/lib/cost'

const rate = ref(0)
const creditPrice = ref(0)
let loading: Promise<void> | null = null

function load() {
  loading ??= api
    .get<MeteringView>('/api/admin/settings/metering')
    .then((v) => setMetering(v.settings))
    .catch(() => {
      loading = null // 下次再取
    })
}

// useDownstreamRate 返回下游计费倍率（0 表示没设），第一次调用时从服务端取。
export function useDownstreamRate() {
  load()
  return rate
}

// useCreditPrice 返回 credit 单价（美元，0 表示不折合），第一次调用时从服务端取。
export function useCreditPrice() {
  load()
  return creditPrice
}

// setMetering 在设置页读到或保存设置后更新。
export function setMetering(s: Metering) {
  rate.value = s.downstream_rate
  creditPrice.value = s.credit_price
}

// downstreamCost 是下游计费（十亿分之一美元）：官方价费用 × 倍率；没设倍率或没算费用时为 null。
export function downstreamCost(nanos: number | null | undefined, r: number): number | null {
  return r > 0 && nanos != null ? Math.round(nanos * r) : null
}

// fmtMultiplier 是倍率的写法，如 0.2 倍。
export const fmtMultiplier = (r: number) => `${r} 倍`

// creditTip 是 credit 的悬停说明，如"$0.02/credit，折合 $0.00026"；没有 credit 或不折合时为空。
export function creditTip(credits: number | null | undefined, price: number): string {
  if (credits == null || !(price > 0)) return ''
  return `$${price}/credit，折合 ${fmtCost(Math.round(credits * price * 1e9))}`
}
