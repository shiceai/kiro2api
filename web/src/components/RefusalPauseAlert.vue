<script setup lang="ts">
import { computed, ref } from 'vue'
import { ShieldAlert } from '@lucide/vue'
import { api, type RefusalPause, type RefusalPauses } from '@/api/client'
import { refusalCaller, refusalKey } from '@/lib/refusal'
import { useAutoRefresh } from '@/lib/refresh'
import { Alert, AlertAction, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import RefusalPausesDialog from '@/components/RefusalPausesDialog.vue'

// 概览顶部的拒答保护提示：有调用方因拒答过多暂停中时出现，写第一个是谁，"查看"打开列表（可提前解除）。
// 琥珀色浅底，同号池暂停的提示。每分钟刷新一次；取不到时不提示，不打断概览。
const paused = ref<RefusalPause[]>([])
async function load(): Promise<boolean> {
  try {
    paused.value = (await api.get<RefusalPauses>('/api/admin/refusal-guard')).paused
    return true
  } catch {
    return false
  }
}
const { refresh } = useAutoRefresh(load, 60_000)

const first = computed(() => paused.value[0])
const open = ref(false)
</script>

<template>
  <Alert
    v-if="first"
    class="border-amber-300 bg-amber-50 text-amber-950 has-data-[slot=alert-action]:pr-4 @xl/main:has-data-[slot=alert-action]:pr-24 dark:border-amber-500/30 dark:bg-[color-mix(in_oklab,var(--color-amber-500)_12%,var(--background))] dark:text-amber-50"
  >
    <ShieldAlert class="text-amber-600 dark:text-amber-400" />
    <AlertTitle>{{ paused.length }} 个调用方因拒答过多暂停中</AlertTitle>
    <AlertDescription class="text-amber-900/80 dark:text-amber-50/80">
      {{ refusalCaller(first) }}（Key {{ refusalKey(first) }}）<template v-if="paused.length > 1">等</template>，暂停期间请求返回 429。
    </AlertDescription>
    <AlertAction class="static col-start-2 mt-2 justify-self-start @xl/main:absolute @xl/main:mt-0">
      <Button variant="outline" size="sm" @click="open = true">查看</Button>
    </AlertAction>
  </Alert>
  <RefusalPausesDialog v-model:open="open" @changed="refresh()" />
</template>
