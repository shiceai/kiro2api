// 账号套餐的显示名称：账号页的套餐标签、详情、概览的账号区共用。
import type { Subscription, Tier, TierConcurrency } from '@/api/client'

// planShort 是套餐简称：Google AI Pro 写 Pro、Google AI Ultra 写 Ultra，免费账号（付费档位是 Antigravity Starter
// Quota，或没有付费档）写 Free；认不出的写原名，没有时为"—"。降档另外标出（见 PlanBadge），这里不管。
export function planShort(plan: string, tier: Tier | undefined): string {
  if (tier === 'free') return 'Free'
  return plan.replace(/^Google\s+(One\s+)?AI\s+/i, '') || plan || '—'
}

// planName 是套餐全称：免费账号写 Free，其余是付费档位名称（没有时是当前档位）。
export function planName(s: Subscription): string {
  if (s.tier === 'free') return 'Free'
  return s.paid_tier || s.current_tier || '—'
}

// tierLabel 是按档次的设置（如默认并发上限）里账号所属的档次名称：认不出档次的按 Pro。
export function tierLabel(tier: Tier | undefined): 'Free' | 'Pro' | 'Ultra' {
  return tier === 'free' ? 'Free' : tier === 'ultra' ? 'Ultra' : 'Pro'
}

// tierDefault 返回账号没单独设置时按套餐档次的默认并发上限，认不出档次的按 Pro（和后端 pool.TierConcurrency.For 一致）。
export function tierDefault(defaults: TierConcurrency, tier: Tier | undefined): number {
  return tier === 'free' ? defaults.free : tier === 'ultra' ? defaults.ultra : defaults.pro
}
