<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { Trash2 } from '@lucide/vue'
import { api, errorMessage, type RequestCaptureView } from '@/api/client'
import { useConfirm } from '@/lib/confirm'
import { toastError } from '@/lib/toast'
import { fmtBytes, fmtNum } from '@/lib/utils'
import { CardFooter } from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import { Switch } from '@/components/ui/switch'
import LoadError from '@/components/LoadError.vue'
import SettingCard from './SettingCard.vue'
import SettingRow from './SettingRow.vue'

// 设置页"数据"标签的请求正文：失败请求、拒答请求两个开关（切换即保存，默认都关）、已存的条数和占用（两种合计）、清空。
// 开着时上游返回了错误、被拒答的请求把发给上游的请求体存下，在用量详情里下载，排查为什么被拒；含用户的对话内容。
const confirm = useConfirm()
const view = ref<RequestCaptureView | null>(null)
const loadError = ref('')
const saving = ref<'' | 'enabled' | 'refusals'>('')
const clearing = ref(false)

onMounted(async () => {
  try {
    view.value = await api.get<RequestCaptureView>('/api/admin/usage/request-bodies')
  } catch (e) {
    loadError.value = errorMessage(e)
  }
})

// 只发改的那个开关，另一个服务端保持不变。
const switchNames = { enabled: '失败请求', refusals: '拒答请求' }
async function setSwitch(key: 'enabled' | 'refusals', on: boolean) {
  saving.value = key
  try {
    view.value = await api.put<RequestCaptureView>('/api/admin/usage/request-bodies', { [key]: on })
  } catch (e) {
    toastError(`${on ? '开启' : '关闭'}保存${switchNames[key]}的正文失败`, e)
  } finally {
    saving.value = ''
  }
}

// 清空不能恢复，先确认；开关不变。
async function clear() {
  const v = view.value
  if (!v) return
  const ok = await confirm({
    title: '清空已保存的请求正文？',
    description: `将删除 ${fmtNum(v.count)} 条正文，删除后不能恢复。用量记录和开关不变。`,
    confirmText: '清空',
    destructive: true,
  })
  if (!ok) return
  clearing.value = true
  try {
    view.value = await api.del<RequestCaptureView>('/api/admin/usage/request-bodies')
  } catch (e) {
    toastError('清空保存的请求正文失败', e)
  } finally {
    clearing.value = false
  }
}
</script>

<template>
  <LoadError v-if="loadError" :message="loadError" />
  <SettingCard v-else-if="view" title="请求正文" description="存下被拒绝、被拒答的请求，排查原因">
    <template #info>
      <p>只存上游返回了错误的请求和被拒答的请求，正常的请求不存；模型访问受限不算拒答。压缩和写入都在后台，不影响响应速度。</p>
      <p>
        失败的每分钟最多存 {{ view.per_minute }} 条；拒答的每分钟最多 {{ view.refusal_per_minute }} 条，同一下游用户每小时最多
        {{ view.refusal_per_user_hour }} 条（没带下游用户时按 IP），超出的跳过。两种合计最多保留最近 {{ fmtNum(view.max_count) }} 条、
        共 {{ fmtBytes(view.max_bytes) }}，超过用量保留期的随用量记录一起删。
      </p>
      <p>在用量详情里下载，内容是实际发给上游的请求（已做格式转换和系统提示词处理）。</p>
    </template>
    <SettingRow label="保存失败请求" description="会保存用户的对话内容" input-id="capture-on">
      <Switch id="capture-on" :model-value="view.settings.enabled" :disabled="!!saving" @update:model-value="setSwitch('enabled', Boolean($event))" />
    </SettingRow>
    <SettingRow label="保存拒答请求" :description="`同一下游用户每小时最多 ${view.refusal_per_user_hour} 条`" input-id="capture-refusals">
      <Switch id="capture-refusals" :model-value="view.settings.refusals" :disabled="!!saving" @update:model-value="setSwitch('refusals', Boolean($event))" />
    </SettingRow>
    <div class="py-4 last:pb-0">
      <dl class="grid grid-cols-[6rem_minmax(0,1fr)] gap-x-3 gap-y-2 text-sm">
        <dt class="text-muted-foreground">已保存</dt>
        <dd class="tabular-nums">
          {{ fmtNum(view.count) }} 条<span v-if="view.count" class="text-muted-foreground">，共 {{ fmtBytes(view.bytes) }}</span>
        </dd>
      </dl>
    </div>
    <template #footer>
      <CardFooter class="flex justify-end border-t">
        <Button variant="outline" :disabled="clearing || !view.count" @click="clear"><Trash2 />{{ clearing ? '清空中…' : '清空' }}</Button>
      </CardFooter>
    </template>
  </SettingCard>
</template>
