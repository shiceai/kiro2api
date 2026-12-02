<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { EyeOff } from '@lucide/vue'
import {
  api,
  errorMessage,
  type AliasTestResult,
  type AnthropicCompatResponse,
  type ModelAliasResponse,
  type ModelAliasSettings,
  type ModelListResponse,
  type ModelListSettings,
} from '@/api/client'
import { cn } from '@/lib/utils'
import { toastError } from '@/lib/toast'
import { Field, FieldDescription, FieldLabel } from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import { Switch } from '@/components/ui/switch'
import { Textarea } from '@/components/ui/textarea'
import LoadError from '@/components/LoadError.vue'
import SettingCard from './SettingCard.vue'
import SettingGrid from './SettingGrid.vue'
import SettingRow from './SettingRow.vue'
import UnsavedBar from './UnsavedBar.vue'
import { Button } from '@/components/ui/button'

// 设置页"模型"标签：模型别名（客户端用的模型名不在号池里时，按规则换成号池里的模型，所有接口都生效，"试一下"按已保存
// 的规则解析）、对外模型列表里隐藏的模型、客户端兼容。别名和隐藏规则共用下面的保存条，客户端兼容切换即保存。
const form = ref<ModelAliasSettings | null>(null)
const presets = ref<ModelAliasResponse['presets']>([])
const saved = ref('')
const loadError = ref('')
const saving = ref(false)

// 对外模型列表：隐藏规则（list）和号池对外列出的模型（不管规则，预览和点选用）。
const list = ref<ModelListSettings | null>(null)
const listSaved = ref('')
const publicModels = ref<ModelListResponse['models']>([])

const testModel = ref('claude-haiku-5-5')
const testing = ref(false)
const result = ref<AliasTestResult | null>(null)

// 客户端兼容：单独的开关，切换即保存（见下方卡片）。
const systemAsUser = ref(true)
const savingCompat = ref(false)

const aliasDirty = computed(() => !!form.value && JSON.stringify(form.value) !== saved.value)
const listDirty = computed(() => !!list.value && JSON.stringify(list.value) !== listSaved.value)
const dirty = computed(() => aliasDirty.value || listDirty.value)

function apply(res: ModelAliasResponse) {
  form.value = { ...res.settings }
  presets.value = res.presets ?? []
  saved.value = JSON.stringify(res.settings)
}
function applyList(res: ModelListResponse) {
  list.value = { ...res.settings }
  listSaved.value = JSON.stringify(res.settings)
  publicModels.value = res.models ?? []
}

onMounted(async () => {
  try {
    const [aliases, models, compat] = await Promise.all([
      api.get<ModelAliasResponse>('/api/admin/settings/model-aliases'),
      api.get<ModelListResponse>('/api/admin/settings/model-list'),
      api.get<AnthropicCompatResponse>('/api/admin/settings/anthropic-compat'),
    ])
    apply(aliases)
    applyList(models)
    systemAsUser.value = compat.settings.system_as_user
  } catch (e) {
    loadError.value = errorMessage(e)
  }
})

// 隐藏规则的预览和点选，规则和服务端一样：每行一个完整模型名或带 * 的通配，# 开头是注释，不分大小写。
const escapeRe = (x: string) => x.replace(/[.+?^${}()|[\]\\]/g, (c) => '\\' + c)
const globMatch = (pattern: string, s: string) => new RegExp('^' + pattern.split('*').map(escapeRe).join('.*') + '$').test(s)
const hiddenRules = computed(() =>
  (list.value?.hidden ?? '')
    .split('\n')
    .map((l) => l.trim().toLowerCase())
    .filter((l) => l && !l.startsWith('#')),
)
// hiddenBy 返回隐藏这个模型的第一条规则，没被隐藏时为空。
const hiddenBy = (id: string) => hiddenRules.value.find((p) => globMatch(p, id.toLowerCase())) ?? ''
const hiddenCount = computed(() => publicModels.value.filter((m) => hiddenBy(m.id)).length)
// 点一个模型：列着的加一行它的完整名字；被它自己那行隐藏的删掉那行；被通配规则隐藏的要改规则，点了不动。
function toggleModel(id: string) {
  if (!list.value) return
  const rule = hiddenBy(id)
  if (!rule) {
    const text = list.value.hidden
    list.value.hidden = text && !text.endsWith('\n') ? `${text}\n${id}` : `${text}${id}`
  } else if (rule === id.toLowerCase()) {
    list.value.hidden = list.value.hidden
      .split('\n')
      .filter((l) => l.trim().toLowerCase() !== rule)
      .join('\n')
  }
}

// 兼容开关切换即保存；失败回滚。
async function setCompat(value: boolean) {
  savingCompat.value = true
  try {
    const res = await api.put<AnthropicCompatResponse>('/api/admin/settings/anthropic-compat', { system_as_user: value })
    systemAsUser.value = res.settings.system_as_user
  } catch (e) {
    systemAsUser.value = !value
    toastError('保存客户端兼容失败', e)
  } finally {
    savingCompat.value = false
  }
}

// 保存改过的部分（别名、隐藏规则各自保存，一边失败不影响另一边）。
async function save() {
  saving.value = true
  try {
    if (aliasDirty.value && form.value) {
      try {
        apply(await api.put<ModelAliasResponse>('/api/admin/settings/model-aliases', form.value))
        result.value = null // 规则变了，之前的试解析结果作废
      } catch (e) {
        toastError('保存模型别名失败', e)
      }
    }
    if (listDirty.value && list.value) {
      try {
        applyList(await api.put<ModelListResponse>('/api/admin/settings/model-list', list.value))
      } catch (e) {
        toastError('保存模型列表失败', e)
      }
    }
  } finally {
    saving.value = false
  }
}

function discard() {
  form.value = JSON.parse(saved.value)
  list.value = JSON.parse(listSaved.value)
}

async function test() {
  const model = testModel.value.trim()
  if (!model) return
  testing.value = true
  try {
    result.value = await api.post<AliasTestResult>('/api/admin/settings/model-aliases/test', { model })
  } catch (e) {
    toastError('解析失败', e)
  } finally {
    testing.value = false
  }
}
</script>

<template>
  <LoadError v-if="loadError" :message="loadError" />
  <div v-else-if="form" class="space-y-6">
    <SettingGrid>
      <SettingCard title="模型别名" description="客户端用的模型名不在号池里时，换成号池里的模型">
        <template #info>
          <p>先看原名在不在号池目录里（精确模型或家族名都算）；不在就去掉末尾的 [1m] 这类标记和 -20261015 这类日期再看；还不在就按规则找，自定义规则在前、预置在后，第一条匹配的生效。</p>
          <p>目标可以写精确模型或家族名，家族名按请求的思考参数选档。密钥的"允许的模型"按换过之后的模型判断；用量记录里的请求模型仍是客户端原来的名字。</p>
        </template>
        <SettingRow label="启用预置规则" description="Claude Code 等客户端用的官方模型名" input-id="alias-presets">
          <Popover>
            <PopoverTrigger as-child>
              <Button variant="link" size="xs" class="h-auto px-0 text-muted-foreground">看清单（{{ presets.length }}）</Button>
            </PopoverTrigger>
            <PopoverContent align="end" class="w-80">
              <div class="mb-2 text-sm font-semibold">预置规则</div>
              <ul class="space-y-1 text-sm">
                <li v-for="p in presets" :key="p.pattern" class="flex items-center gap-2">
                  <span>{{ p.pattern }}</span><span class="text-muted-foreground">→</span><span>{{ p.target }}</span>
                </li>
              </ul>
            </PopoverContent>
          </Popover>
          <Switch id="alias-presets" v-model="form.use_presets" />
        </SettingRow>
        <Field class="py-4 last:pb-0">
          <FieldLabel for="alias-rules">自定义规则</FieldLabel>
          <Textarea
            id="alias-rules"
            v-model="form.rules"
            rows="6"
            spellcheck="false"
            class="text-[13px]"
            placeholder="claude-*haiku* => gemini-3.5-flash-lite&#10;# 旧版本统一用新模型：&#10;gemini-2.5-pro => gemini-4-neon"
          />
          <FieldDescription>每行一条 别名 =&gt; 目标，别名可以用 * 通配，# 开头是注释；排在预置规则前面</FieldDescription>
        </Field>
      </SettingCard>

      <SettingCard title="试一下" description="看一个模型名最终会用哪个模型（按已保存的规则）">
        <form class="flex gap-2" @submit.prevent="test">
          <Input v-model="testModel" aria-label="模型名" placeholder="如 claude-sonnet-5-5-20261015" class="min-w-0 flex-1" />
          <Button type="submit" variant="outline" :disabled="testing || !testModel.trim()">解析</Button>
        </form>
        <dl v-if="result" class="grid grid-cols-[5.5rem_minmax(0,1fr)] gap-x-3 gap-y-2 pt-4 text-sm">
          <dt class="text-muted-foreground">命中规则</dt>
          <dd v-if="result.rule">{{ result.rule.pattern }} → {{ result.rule.target }}</dd>
          <dd v-else class="text-muted-foreground">没有（{{ result.target === result.model.toLowerCase() ? '原名' : '去掉后缀后' }}直接用）</dd>
          <dt class="text-muted-foreground">交给号池</dt>
          <dd class="wrap-anywhere">{{ result.target }}</dd>
          <dt class="text-muted-foreground">实际模型</dt>
          <dd v-if="result.resolved" class="wrap-anywhere">{{ result.resolved }}</dd>
          <dd v-else class="text-destructive">号池里没有这个模型</dd>
        </dl>
      </SettingCard>

      <SettingCard v-if="list" title="模型列表" description="下游获取模型列表时不列这些模型，按名字照样能调用">
        <template #info>
          <p>对 Gemini、Anthropic、OpenAI 三种格式的模型列表都生效；按名字查单个模型和调用都不受影响，管理端照常显示全部模型。</p>
          <p>写通配规则（如 claude-*）时，以后上游新加的同类模型也一起隐藏。想让某个密钥用不了某些模型，在密钥的"允许的模型"里限制。</p>
        </template>
        <Field class="pb-4">
          <FieldLabel for="hidden-models">隐藏的模型</FieldLabel>
          <Textarea
            id="hidden-models"
            v-model="list.hidden"
            rows="4"
            spellcheck="false"
            class="text-[13px]"
            placeholder="claude-*&#10;gemini-3.1-flash-image"
          />
          <FieldDescription>每行一个完整模型名，或用 * 通配；# 开头是注释</FieldDescription>
        </Field>
        <!-- 号池对外列出的模型：被隐藏的虚线框、灰字带图标。点一下把它的完整名字加进或移出规则，被通配规则隐藏的要改规则 -->
        <div class="space-y-2 pt-4">
          <div class="flex items-baseline justify-between gap-3 text-sm">
            对外模型
            <span class="text-xs text-muted-foreground tabular-nums">隐藏 {{ hiddenCount }} 个，列出 {{ publicModels.length - hiddenCount }} 个</span>
          </div>
          <p v-if="!publicModels.length" class="text-xs text-muted-foreground">号池里还没有模型目录</p>
          <div class="flex flex-wrap gap-1.5">
            <template v-for="m in publicModels" :key="m.id">
              <button
                v-for="rule in [hiddenBy(m.id)]"
                :key="rule"
                type="button"
                :class="
                  cn(
                    'inline-flex items-center gap-1 rounded-md border px-2 py-0.5 text-xs outline-none focus-visible:ring-2 focus-visible:ring-ring/50',
                    !rule && 'cursor-pointer hover:bg-muted',
                    rule && 'border-dashed text-muted-foreground',
                    rule === m.id.toLowerCase() && 'cursor-pointer hover:text-foreground',
                    rule && rule !== m.id.toLowerCase() && 'cursor-default',
                  )
                "
                :title="!rule ? `点击隐藏 ${m.name}` : rule === m.id.toLowerCase() ? `已隐藏，点击恢复列出` : `由 ${rule} 隐藏，要列出得改这条规则`"
                @click="toggleModel(m.id)"
              >
                <EyeOff v-if="rule" class="size-3" />
                {{ m.id }}
              </button>
            </template>
          </div>
        </div>
      </SettingCard>

      <SettingCard title="客户端兼容" description="把客户端 system 降为用户消息，绕过上游对 Claude Code、Codex 的拦截">
        <template #info>
          <p>上游会识别第三方客户端写在系统提示里的内容，返回伪装成额度耗尽的 429（与模型、措辞都无关，删改也躲不掉）。检测只看系统提示、不看对话内容，所以把客户端 system 降为开头的一条用户消息即可放行。</p>
          <p>代价：客户端 system 从 system 级降到 user 级，可能略微改变模型遵循指令的方式。只作用于 Anthropic 接口和 OpenAI Responses 接口（Claude Code、Codex 走这两个），不影响 Gemini 和 OpenAI Chat Completions 接口。</p>
        </template>
        <SettingRow label="降客户端 system 为用户消息" description="关掉后 Claude Code、Codex 等会被上游拦截（429）" input-id="compat-sysuser">
          <Switch id="compat-sysuser" :model-value="systemAsUser" :disabled="savingCompat" @update:model-value="setCompat(Boolean($event))" />
        </SettingRow>
      </SettingCard>
    </SettingGrid>

    <UnsavedBar :dirty="dirty" :saving="saving" @save="save" @discard="discard" />
  </div>
</template>
