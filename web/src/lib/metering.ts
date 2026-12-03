// 下游计费（设置 → 价格的"用量口径"）：设了倍率时，用量页、概览、调用详情另外显示下游计费 = 官方价费用 × 倍率，
// 给运营和 credit、官方价费用对比。倍率每次打开管理端取一次，设置页保存后更新；0 表示没设，不显示。
import { ref } from 'vue'
import { api, type MeteringView } from '@/api/client'

const rate = ref(0)
let loading: Promise<void> | null = null

// useDownstreamRate 返回下游计费倍率（0 表示没设），第一次调用时从服务端取。
export function useDownstreamRate() {
  loading ??= api
    .get<MeteringView>('/api/admin/settings/metering')
    .then((v) => {
      rate.value = v.settings.downstream_rate
    })
    .catch(() => {
      loading = null // 下次再取
    })
  return rate
}

// setDownstreamRate 在设置页保存后更新倍率。
export function setDownstreamRate(v: number) {
  rate.value = v
}

// downstreamCost 是下游计费（十亿分之一美元）：官方价费用 × 倍率；没设倍率或没算费用时为 null。
export function downstreamCost(nanos: number | null | undefined, r: number): number | null {
  return r > 0 && nanos != null ? Math.round(nanos * r) : null
}

// fmtMultiplier 是倍率的写法，如 0.2 倍。
export const fmtMultiplier = (r: number) => `${r} 倍`
