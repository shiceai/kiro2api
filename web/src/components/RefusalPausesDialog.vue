<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { api, errorMessage, type RefusalPause, type RefusalPauses } from '@/api/client'
import { byIP, refusalCaller, refusalKey } from '@/lib/refusal'
import { toastError } from '@/lib/toast'
import { fmtRemaining, fmtShortTime, fmtTime } from '@/lib/utils'
import { Button } from '@/components/ui/button'
import BaseDialog from '@/components/BaseDialog.vue'

// 拒答保护暂停中的调用方：每个一行，写对象、Key、模型、拒答次数、第几次暂停和恢复时间，可以提前解除。
// 打开时取一次；解除后从列表里去掉（看得出变化，不另提示成功），并通知调用方（概览提示、设置卡片）刷新数量。
const open = defineModel<boolean>('open', { default: false })
const emit = defineEmits<{ changed: [] }>()

const list = ref<RefusalPause[]>([])
const loading = ref(false)
const error = ref('')
const busy = ref('')

async function load() {
  loading.value = true
  try {
    list.value = (await api.get<RefusalPauses>('/api/admin/refusal-guard')).paused
    error.value = ''
  } catch (e) {
    error.value = errorMessage(e)
  } finally {
    loading.value = false
  }
}
watch(open, (v) => v && load())

const anyByIP = computed(() => list.value.some(byIP))

async function resume(p: RefusalPause) {
  busy.value = p.id
  try {
    await api.post(`/api/admin/refusal-guard/${p.id}/resume`)
    list.value = list.value.filter((x) => x.id !== p.id)
    emit('changed')
  } catch (e) {
    toastError(`解除 ${refusalCaller(p)} 失败`, e)
  } finally {
    busy.value = ''
  }
}
</script>

<template>
  <BaseDialog v-model:open="open" title="拒答过多暂停中" description="暂停期间它们的请求返回 403，到时自动恢复" size="xl">
    <p v-if="error" class="text-sm text-destructive">{{ error }}</p>
    <p v-else-if="!list.length" class="py-6 text-center text-sm text-muted-foreground">{{ loading ? '加载中…' : '没有暂停中的调用方' }}</p>
    <div v-else class="space-y-3">
      <ul class="divide-y rounded-lg border">
        <li v-for="p in list" :key="p.id" class="flex items-center gap-3 px-3 py-2.5">
          <div class="min-w-0 flex-1 space-y-0.5">
            <div class="flex flex-wrap items-baseline gap-x-2 text-sm">
              <span class="wrap-anywhere">{{ refusalCaller(p) }}</span>
              <span v-if="byIP(p)" class="text-xs text-muted-foreground">没带下游用户，按 IP 认</span>
            </div>
            <div class="flex flex-wrap gap-x-2.5 gap-y-0.5 text-xs text-muted-foreground tabular-nums">
              <span>Key {{ refusalKey(p) }}</span>
              <span v-if="p.model">{{ p.model }}</span>
              <span :title="`10 分钟内拒答 ${p.refusals} 次，共 ${p.requests} 个请求`">拒答 {{ p.refusals }}/{{ p.requests }}</span>
              <span v-if="p.strikes > 1">第 {{ p.strikes }} 次</span>
              <span :title="`${fmtTime(p.since)} 开始`">{{ fmtShortTime(p.until) }} 恢复（剩 {{ fmtRemaining(p.until) }}）</span>
            </div>
          </div>
          <Button variant="outline" size="sm" class="shrink-0" :disabled="busy === p.id" @click="resume(p)">解除</Button>
        </li>
      </ul>
      <p v-if="anyByIP" class="text-xs text-muted-foreground">按 IP 认的若是前面网关的地址，网关后的用户会一起暂停：让网关带上 X-End-User 请求头</p>
    </div>
    <template #footer>
      <Button variant="outline" @click="open = false">关闭</Button>
    </template>
  </BaseDialog>
</template>
