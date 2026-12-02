<script setup lang="ts">
import { computed } from 'vue'
import type { Subscription } from '@/api/client'
import { fmtAgo, fmtNum } from '@/lib/utils'
import { planName, planShort } from '@/lib/plan'
import { Badge } from '@/components/ui/badge'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import DotBadge from './DotBadge.vue'

// 账号套餐：显示付费档位名称（如 Google AI Pro），免费账号（付费档位是 Antigravity Starter Quota，或没有付费档）显示
// Free；从付费档位降到 Starter 时显示橙点"已降档"。compact 时是邮箱后面的小胶囊，名称缩短（Google AI Pro 写 Pro），
// 还没检查过时不显示。悬停看说明、付费档位、当前档位、AI 积分、不符合资格的原因和检查时间。还没检查过（升级前导入的
// 账号）显示"—"。
const props = defineProps<{ subscription: Subscription | null; compact?: boolean }>()

const name = computed(() => (props.subscription ? planName(props.subscription) : '—'))
const shortName = computed(() => {
  const s = props.subscription
  return s ? planShort(s.paid_tier || s.current_tier || '', s.tier) : '—'
})
</script>

<template>
  <span v-if="!subscription && !compact" class="text-muted-foreground">—</span>
  <Tooltip v-else-if="subscription">
    <TooltipTrigger as-child>
      <span class="inline-flex cursor-default items-center whitespace-nowrap">
        <DotBadge v-if="subscription.downgraded" tone="warning">已降档</DotBadge>
        <Badge v-else-if="compact" variant="outline" class="font-normal">{{ shortName }}</Badge>
        <template v-else>{{ name }}</template>
      </span>
    </TooltipTrigger>
    <TooltipContent class="max-w-80">
      <div class="space-y-0.5">
        <div v-if="subscription.downgraded">原来是 {{ subscription.downgraded_from }}，付费档位降到了 Starter，订阅可能已到期或失效</div>
        <div v-else-if="subscription.tier === 'free'">免费账号，没有付费订阅</div>
        <div>付费档位：{{ subscription.paid_tier || '无' }}</div>
        <div>当前档位：{{ subscription.current_tier || '—' }}</div>
        <div v-if="subscription.credits != null">AI 积分：{{ fmtNum(subscription.credits) }}</div>
        <div v-for="r in subscription.ineligible ?? []" :key="r">不符合资格：{{ r }}</div>
        <div class="opacity-70">检查于 {{ fmtAgo(subscription.checked_at) }}</div>
      </div>
    </TooltipContent>
  </Tooltip>
</template>
