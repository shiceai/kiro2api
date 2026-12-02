<script setup lang="ts">
import { computed, ref } from 'vue'
import { Ban, Check, ChevronRight, Copy, Info } from '@lucide/vue'
import type { Account } from '@/api/client'
import { copyText } from '@/lib/clipboard'
import { groupLabel, modelCatalog, type ModelEntry } from '@/lib/models'
import { groupOrder, weeklyOut } from '@/lib/quota'
import { resultLabel } from '@/lib/usage'
import { cn, fmtRemaining, fmtTime } from '@/lib/utils'
import { Button } from '@/components/ui/button'
import DotBadge from '@/components/DotBadge.vue'

// 账号能用的模型（模型弹窗的正文）：按额度组（Gemini、Claude · GPT）列出对外的模型，每项是显示名、客户端里
// 填的名字（旁边的图标复制）和档位；额度用完、每周额度用完、冷却中的标出状态和恢复时间，正常的不标。对这个账号不开放的
// 列在后面，官方客户端内部用的模型默认收起；旧目录分不出内部模型，底部说明。
const props = defineProps<{ account: Pick<Account, 'models' | 'cooldowns' | 'quota_summary' | 'weekly_quota_on'> }>()

const catalog = computed(() => modelCatalog(props.account.models))
const groups = computed(() =>
  groupOrder
    .map((g) => {
      const entries = catalog.value.listed.filter((e) => e.group === g)
      return { key: g, label: groupLabel(g, entries), entries }
    })
    .filter((g) => g.entries.length),
)
const empty = computed(() => !catalog.value.listed.length && !catalog.value.internal.length && !catalog.value.unavailable.length)
const showInternal = ref(false)

interface Status {
  tone: 'warning' | 'danger'
  label: string
  // when 是恢复时间的说明，title 是悬停看的明细。
  when: string
  title: string
}
// 只标会让这个账号暂时不接这个模型的状态，按严重程度取一个：额度用完、每周额度用完、冷却中。
function statusOf(e: ModelEntry): Status | null {
  const now = Date.now()
  const out = (props.account.models ?? [])
    .filter((m) => e.ids.includes(m.id) && m.remaining_fraction === 0 && m.reset_time && Date.parse(m.reset_time) > now)
    .map((m) => Date.parse(m.reset_time as string))
  if (out.length) {
    const reset = Math.max(...out)
    return { tone: 'danger', label: '额度用完', when: `${fmtRemaining(reset)}后恢复`, title: `到 ${fmtTime(reset)}` }
  }
  const weekly = weeklyOut(props.account).find((w) => w.group === e.group)
  if (weekly) {
    return { tone: 'danger', label: '每周额度用完', when: `${fmtRemaining(weekly.reset)}后恢复`, title: `到 ${fmtTime(weekly.reset)}` }
  }
  const cooling = (props.account.cooldowns ?? []).filter((c) => e.ids.includes(c.model) && c.until > now)
  if (cooling.length) {
    const until = Math.max(...cooling.map((c) => c.until))
    // 只有部分档位在冷却时写出是哪几档。
    const tiers = e.tiers.length && cooling.length < e.ids.length ? cooling.map((c) => c.model.slice(e.id.length + 1)).join('、') + ' ' : ''
    return {
      tone: 'warning',
      label: `${tiers}冷却中`,
      when: `${fmtRemaining(until)}后恢复`,
      title: cooling.map((c) => `${c.model}：${resultLabel(c.reason)}，到 ${fmtTime(c.until)}`).join('\n'),
    }
  }
  return null
}
const statuses = computed(() => new Map(catalog.value.listed.map((e) => [e.id, statusOf(e)])))

// 复制客户端里填的名字，图标变成对勾一会儿。
const copied = ref('')
async function copy(id: string) {
  if (!(await copyText(id))) return
  copied.value = id
  setTimeout(() => copied.value === id && (copied.value = ''), 1500)
}
</script>

<template>
  <p v-if="empty" class="px-4 py-3 text-xs text-muted-foreground">还没有模型目录，同步后显示</p>
  <div v-else class="text-sm">
    <div v-for="g in groups" :key="g.key" class="border-b px-1.5 py-1.5 last:border-0">
      <div class="px-2 pt-1 pb-0.5 text-xs text-muted-foreground">{{ g.label }}</div>
      <!-- 一项：第一行是显示名，状态在同一行靠右（只和较短的显示名争宽度，档位多时也不会被挤到下面；手机上放不下时整个
           换到显示名下面，显示名不折断）；第二行是客户端里填的名字、复制图标和档位。没有显示名时第一行就是填的名字和复制
           图标，档位放第二行。两行间隔 4px（状态标签带边框、档位标签有底色，贴着不好看）。复制按钮 24px，上下各收 2px，
           和档位标签（20px）同高，不撑高这一行 -->
      <div v-for="e in g.entries" :key="e.id" class="px-2 py-1.5">
        <div class="flex flex-wrap items-start justify-between gap-x-3 gap-y-1">
          <div v-if="e.name !== e.id" class="min-w-0">{{ e.name }}</div>
          <div v-else class="flex min-w-0 items-center gap-x-1.5">
            <span class="wrap-anywhere">{{ e.id }}</span>
            <Button variant="ghost" size="icon-xs" class="-my-0.5 -ml-1 text-muted-foreground" :aria-label="`复制 ${e.id}`" @click="copy(e.id)">
              <Check v-if="copied === e.id" /><Copy v-else />
            </Button>
          </div>
          <template v-for="st in [statuses.get(e.id)]" :key="0">
            <div v-if="st" class="flex shrink-0 items-center gap-1.5 text-xs whitespace-nowrap text-muted-foreground" :title="st.title">
              <DotBadge :tone="st.tone">{{ st.label }}</DotBadge>
              <span class="tabular-nums">{{ st.when }}</span>
            </div>
          </template>
        </div>
        <div v-if="e.name !== e.id || e.tiers.length" class="mt-1 flex flex-wrap items-center gap-x-1.5 gap-y-1">
          <template v-if="e.name !== e.id">
            <span class="text-xs wrap-anywhere text-muted-foreground">{{ e.id }}</span>
            <Button variant="ghost" size="icon-xs" class="-my-0.5 -ml-1 text-muted-foreground" :aria-label="`复制 ${e.id}`" @click="copy(e.id)">
              <Check v-if="copied === e.id" /><Copy v-else />
            </Button>
          </template>
          <span v-for="t in e.tiers" :key="t" class="rounded-sm bg-muted px-1.5 text-xs leading-5 text-muted-foreground">{{ t }}</span>
        </div>
      </div>
    </div>
    <p v-if="catalog.unavailable.length" class="flex items-start gap-1.5 border-t px-3.5 py-2 text-xs text-muted-foreground">
      <Ban class="mt-px size-3.5 shrink-0" />
      这个账号不能用：{{ catalog.unavailable.join('、') }}
    </p>
    <p v-if="catalog.legacy" class="flex items-start gap-1.5 border-t px-3.5 py-2 text-xs text-muted-foreground">
      <Info class="mt-px size-3.5 shrink-0" />
      模型目录是旧版取的，内部模型也列在里面，同步后按官方列表显示
    </p>
    <template v-if="catalog.internal.length">
      <button
        type="button"
        class="flex w-full items-center gap-1 border-t px-3 py-2 text-left text-xs text-muted-foreground outline-none hover:bg-muted focus-visible:ring-2 focus-visible:ring-ring/50 focus-visible:ring-inset"
        :aria-expanded="showInternal"
        @click="showInternal = !showInternal"
      >
        <ChevronRight :class="cn('size-3.5 shrink-0 transition-transform', showInternal && 'rotate-90')" />
        另有 {{ catalog.internal.length }} 个内部模型，不在对外模型列表里
      </button>
      <ul v-if="showInternal" class="flex flex-wrap gap-x-3 gap-y-0.5 px-3 pb-2.5 pl-7.5 text-xs text-muted-foreground">
        <li v-for="e in catalog.internal" :key="e.id" class="wrap-anywhere">{{ e.id }}</li>
      </ul>
    </template>
  </div>
</template>
