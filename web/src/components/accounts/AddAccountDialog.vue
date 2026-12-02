<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { Check, Circle, CircleAlert, CircleCheck, CircleX, Copy, ExternalLink, FileUp, LoaderCircle } from '@lucide/vue'
import { api, type ImportResult, type OAuthStart, type Proxy } from '@/api/client'
import { modelCount } from '@/lib/models'
import { choiceOf, freeProxies } from '@/lib/proxy'
import ProxyChoiceSelect from '@/components/proxies/ProxyChoiceSelect.vue'
import { copyText } from '@/lib/clipboard'
import { cn } from '@/lib/utils'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { Textarea } from '@/components/ui/textarea'
import BaseDialog from '@/components/BaseDialog.vue'

// 添加账号：Google 登录（打开授权页 → 粘贴回调地址），或粘贴凭据批量导入。已有的账号换上新凭据。
// 每添加成功一个就通知列表刷新。
const open = defineModel<boolean>('open', { required: true })
const emit = defineEmits<{ added: [] }>()
const props = defineProps<{ proxies: Proxy[] }>()

// 新账号绑定的代理：有空闲代理时默认自动分配，否则直连。换授权码、导入时的第一个请求就经它出网。
const proxyChoice = ref('none')
watch(open, (o) => {
  if (o) proxyChoice.value = freeProxies(props.proxies) ? 'auto' : 'none'
})
// 当前标签页；账号页提示 refresh token 失效时直接切到 Google 登录。
const tab = defineModel<'google' | 'import'>('tab', { default: 'google' })

function outcome(res: ImportResult): string {
  if (res.created) return '已添加'
  return res.reenabled ? '已更新凭据并重新启用' : '已更新凭据'
}
function outcomeDetail(res: ImportResult): string {
  const models = `${modelCount(res.account.models)} 个模型`
  return res.warning ? `${models}，模型目录没取到，稍后在账号页同步` : models
}

// --- Google 登录 ---

const session = ref<OAuthStart | null>(null)
const starting = ref(false)
const callback = ref('')
const oauthBusy = ref(false)
const oauthError = ref('')
const oauthDone = ref<ImportResult | null>(null)
const now = ref(Date.now())
// 含 // 的属性值写在脚本里再绑定：写在组件的静态属性上，vue-tsc 会把 // 当注释改写，类型检查出错（见 AGENTS.md 前端约定）。
const callbackPlaceholder = 'http://127.0.0.1:…/oauth-callback?state=…&code=…'
let timer: number | undefined
const expired = computed(() => !!session.value && now.value >= session.value.expires_at)
const minutesLeft = computed(() => (session.value ? Math.max(0, Math.ceil((session.value.expires_at - now.value) / 60_000)) : 0))

async function startSession() {
  starting.value = true
  oauthError.value = ''
  try {
    session.value = await api.post<OAuthStart>('/api/admin/accounts/oauth/start')
    now.value = Date.now()
  } catch (e) {
    oauthError.value = (e as Error).message
  } finally {
    starting.value = false
  }
}

const linkCopied = ref(false)
async function copyLink() {
  if (!session.value || !(await copyText(session.value.auth_url))) return
  linkCopied.value = true
  setTimeout(() => (linkCopied.value = false), 1500)
}

async function completeOAuth() {
  if (!session.value) return
  oauthBusy.value = true
  oauthError.value = ''
  oauthDone.value = null
  try {
    oauthDone.value = await api.post<ImportResult>('/api/admin/accounts/oauth/complete', {
      session_id: session.value.session_id,
      callback_url: callback.value.trim(),
      proxy: choiceOf(proxyChoice.value),
    })
    callback.value = ''
    emit('added')
    // 授权链接只能用一次，备好下一个，方便接着添加别的账号。
    await startSession()
  } catch (e) {
    oauthError.value = (e as Error).message
  } finally {
    oauthBusy.value = false
  }
}

// --- 导入凭据 ---

interface Item {
  label: string
  body: Record<string, unknown>
  state: 'pending' | 'running' | 'ok' | 'error'
  status: string
  detail: string
}
const importText = ref('')
const importPlaceholder = '1//0e…（每行一个）或 {"refresh_token":"…"}'
const importError = ref('')
// fileNote 是读取凭据文件的结果（读了几个文件、共几个账号），fileInput 是隐藏的文件选择框，dragging 是文件正拖在输入框上。
const fileNote = ref('')
const fileInput = ref<HTMLInputElement | null>(null)
const dragging = ref(false)
const items = ref<Item[]>([])
const importing = ref(false)
const doneCount = computed(() => items.value.filter((i) => i.state === 'ok' || i.state === 'error').length)

// 凭据里导入用得到的字段；email 只用来显示是哪个账号，不发给服务端。
const credentialKeys = ['email', 'refresh_token', 'client_id', 'client_secret', 'project_id', 'user_project_id']

// credentialsOf 解析粘贴或文件里的凭据：以 { 或 [ 开头的按 JSON（凭据导出的单个对象或数组），只取 credentialKeys；
// 否则每行一个 refresh token。JSON 不合法时抛错。
function credentialsOf(text: string): Record<string, unknown>[] {
  const t = text.trim()
  if (!t) return []
  if (t.startsWith('{') || t.startsWith('[')) {
    let v: unknown
    try {
      v = JSON.parse(t)
    } catch {
      throw new Error('不是有效的 JSON')
    }
    const list = (Array.isArray(v) ? v : [v]) as Record<string, unknown>[]
    return list.map((o) => {
      const pick: Record<string, unknown> = {}
      for (const k of credentialKeys) {
        if (o?.[k] != null) pick[k] = o[k]
      }
      return pick
    })
  }
  return t
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean)
    .map((rt) => ({ refresh_token: rt }))
}

function parse(text: string): Item[] {
  return credentialsOf(text).map(({ email, ...body }, i) => ({
    label: typeof email === 'string' && email ? email : `第 ${i + 1} 个`,
    body,
    state: 'pending',
    status: '等待',
    detail: '',
  }))
}

// readFiles 读凭据文件（.json 单个对象或数组，或每行一个 refresh token 的文本），和输入框里已有的合并成一个 JSON 数组
// （按 refresh token 去重），由使用者确认后点导入。只在浏览器里读，不单独上传文件。读不了、没有 refresh_token 的文件
// 写出文件名和原因，其它照常读。
async function readFiles(files: File[]) {
  if (!files.length || importing.value) return
  importError.value = ''
  fileNote.value = ''
  let existing: Record<string, unknown>[]
  try {
    existing = credentialsOf(importText.value)
  } catch {
    importError.value = '输入框里的内容不是有效的 JSON，先改好或清空再选文件'
    return
  }
  const read: Record<string, unknown>[] = []
  const failed: string[] = []
  for (const file of files) {
    try {
      const creds = credentialsOf(await file.text())
      if (!creds.some((c) => typeof c.refresh_token === 'string' && c.refresh_token)) throw new Error('没有 refresh_token')
      read.push(...creds)
    } catch (e) {
      failed.push(`${file.name}（${(e as Error).message}）`)
    }
  }
  if (read.length) {
    const seen = new Set<unknown>()
    const all = [...existing, ...read].filter((c) => !seen.has(c.refresh_token) && seen.add(c.refresh_token))
    importText.value = JSON.stringify(all, null, 2)
    fileNote.value = `已读取 ${files.length - failed.length} 个文件，共 ${read.length} 个账号`
  }
  if (failed.length) importError.value = `读不了：${failed.join('、')}`
}
function onPick(e: Event) {
  const input = e.target as HTMLInputElement
  readFiles([...(input.files ?? [])])
  input.value = '' // 同一个文件可以再选一次
}
function onDrop(e: DragEvent) {
  dragging.value = false
  readFiles([...(e.dataTransfer?.files ?? [])])
}

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms))

// 逐个导入，间隔 2 秒，不一起打到上游。
async function runImport() {
  importError.value = ''
  fileNote.value = ''
  let list: Item[]
  try {
    list = parse(importText.value)
  } catch {
    importError.value = 'JSON 格式不对'
    return
  }
  if (!list.length) {
    importError.value = '没有可导入的内容'
    return
  }
  items.value = list
  importing.value = true
  for (const [i, it] of items.value.entries()) {
    if (i > 0) await sleep(2000)
    it.state = 'running'
    it.status = '导入中'
    try {
      const res = await api.post<ImportResult>('/api/admin/accounts/import', { ...it.body, proxy: choiceOf(proxyChoice.value) })
      it.state = 'ok'
      it.label = res.account.email
      it.status = outcome(res)
      it.detail = outcomeDetail(res)
      emit('added')
    } catch (e) {
      it.state = 'error'
      it.status = '失败'
      it.detail = (e as Error).message
    }
  }
  importing.value = false
  importText.value = ''
}

// 打开弹窗、切到 Google 登录时备好授权链接：链接是真正的 <a>，点击直接打开，不会被拦截弹窗。
watch(
  [open, tab],
  ([o, t]) => {
    if (o) now.value = Date.now()
    if (o && t === 'google' && !starting.value && (!session.value || expired.value)) startSession()
    if (o && timer === undefined) timer = window.setInterval(() => (now.value = Date.now()), 5000)
    if (!o) {
      window.clearInterval(timer)
      timer = undefined
      callback.value = ''
      oauthError.value = ''
      oauthDone.value = null
      if (!importing.value) items.value = []
    }
  },
  { immediate: true },
)
onBeforeUnmount(() => window.clearInterval(timer))
</script>

<template>
  <BaseDialog v-model:open="open" title="添加账号" description="添加后立即同步身份、项目和模型目录；已有的账号会换上新凭据。" size="lg">
    <div class="grid min-w-0 gap-2">
      <Label for="add-proxy">代理</Label>
      <ProxyChoiceSelect id="add-proxy" v-model="proxyChoice" :proxies="proxies" allow-auto :disabled="importing" />
      <p class="text-xs text-muted-foreground">
        新账号从添加这一步起所有请求都经这个代理；已有的账号重新添加时保留原来的代理。浏览器登录 Google 那一步走的是你自己的网络。
      </p>
    </div>

    <Tabs v-model="tab" class="min-w-0 gap-4">
      <TabsList class="w-full">
        <TabsTrigger value="google">Google 登录</TabsTrigger>
        <TabsTrigger value="import">导入凭据</TabsTrigger>
      </TabsList>

      <TabsContent value="google" class="min-w-0 space-y-5">
        <section class="space-y-2.5">
          <h3 class="flex items-start gap-2 text-sm font-semibold">
            <span class="flex size-5 shrink-0 items-center justify-center rounded-full bg-muted text-xs">1</span>
            打开授权页，用要添加的 Google 账号登录并同意授权
          </h3>
          <div class="flex flex-wrap items-center gap-2 pl-7">
            <Button v-if="expired" size="sm" :disabled="starting" @click="startSession">重新生成链接</Button>
            <Button v-else-if="session" as="a" size="sm" :href="session.auth_url" target="_blank" rel="noopener noreferrer">
              打开授权页<ExternalLink />
            </Button>
            <Button v-else size="sm" disabled>{{ starting ? '正在生成链接…' : '打开授权页' }}</Button>
            <Button variant="outline" size="sm" :disabled="!session || expired" @click="copyLink">
              <Check v-if="linkCopied" /><Copy v-else />{{ linkCopied ? '已复制' : '复制链接' }}
            </Button>
            <span v-if="session && !expired" class="text-xs text-muted-foreground">{{ minutesLeft }} 分钟内有效</span>
            <span v-else-if="expired" class="text-xs text-muted-foreground">链接已过期</span>
          </div>
          <p class="pl-7 text-xs text-muted-foreground">要添加的不是浏览器当前登录的账号时，可以复制链接到无痕窗口打开。</p>
        </section>

        <section class="space-y-2.5">
          <h3 class="flex items-start gap-2 text-sm font-semibold">
            <span class="flex size-5 shrink-0 items-center justify-center rounded-full bg-muted text-xs">2</span>
            <Label for="oauth-callback" class="font-semibold">粘贴授权后的地址</Label>
          </h3>
          <div class="space-y-2 pl-7">
            <p class="text-xs text-muted-foreground">授权后浏览器会跳到一个打不开的 127.0.0.1 页面，这是正常的，把地址栏里的完整地址复制过来。</p>
            <Input
              id="oauth-callback"
              v-model="callback"
              class="font-mono text-xs"
              :placeholder="callbackPlaceholder"
              autocomplete="off"
              @keydown.enter="callback.trim() && !oauthBusy && completeOAuth()"
            />
          </div>
        </section>

        <Alert v-if="oauthError" variant="destructive">
          <CircleAlert />
          <AlertDescription class="wrap-anywhere">{{ oauthError }}</AlertDescription>
        </Alert>
        <Alert v-else-if="oauthDone">
          <!-- Alert 会把图标设成 text-current，用 ! 保留绿色 -->
          <CircleCheck class="text-emerald-600! dark:text-emerald-400!" />
          <AlertTitle>{{ outcome(oauthDone) }} {{ oauthDone.account.email }}</AlertTitle>
          <AlertDescription>{{ outcomeDetail(oauthDone) }}。要继续添加，用新的授权链接再走一遍。</AlertDescription>
        </Alert>
      </TabsContent>

      <TabsContent value="import" class="min-w-0 space-y-2">
        <div class="flex items-center justify-between gap-2">
          <Label for="import-credential">凭据</Label>
          <Button variant="outline" size="xs" :disabled="importing" @click="fileInput?.click()"><FileUp />选择文件</Button>
          <input ref="fileInput" type="file" multiple accept=".json,.txt,application/json,text/plain" class="hidden" @change="onPick" />
        </div>
        <!-- 随内容长高，从约 6 行到约 16 行，再多在框内滚动，粘贴大段 JSON 时弹窗不会超出屏幕。凭据文件也可以直接拖进来 -->
        <Textarea
          id="import-credential"
          v-model="importText"
          :disabled="importing"
          :class="cn('max-h-72 min-h-28 overflow-y-auto font-mono text-xs break-all', dragging && 'border-ring ring-3 ring-ring/50')"
          :placeholder="importPlaceholder"
          @dragover.prevent="dragging = !importing"
          @dragleave="dragging = false"
          @drop.prevent="onDrop"
        />
        <p class="text-xs text-muted-foreground">每行一个 refresh token，或 JSON 凭据（单个或数组），文件可直接拖进来。</p>
        <p v-if="fileNote" class="text-xs text-muted-foreground">{{ fileNote }}</p>
        <p v-if="importError" class="text-sm text-destructive">{{ importError }}</p>
        <ul v-if="items.length" class="divide-y rounded-md border text-sm" aria-live="polite">
          <li v-for="(it, i) in items" :key="i" class="flex gap-2 px-3 py-2">
            <LoaderCircle v-if="it.state === 'running'" class="mt-0.5 size-4 shrink-0 animate-spin text-muted-foreground" />
            <CircleCheck v-else-if="it.state === 'ok'" class="mt-0.5 size-4 shrink-0 text-emerald-600 dark:text-emerald-400" />
            <CircleX v-else-if="it.state === 'error'" class="mt-0.5 size-4 shrink-0 text-destructive" />
            <Circle v-else class="mt-0.5 size-4 shrink-0 text-muted-foreground/50" />
            <div class="min-w-0 flex-1">
              <div class="flex items-baseline justify-between gap-3">
                <span class="truncate">{{ it.label }}</span>
                <span :class="['shrink-0 text-xs', it.state === 'error' ? 'text-destructive' : 'text-muted-foreground']">{{ it.status }}</span>
              </div>
              <p v-if="it.detail" :class="['text-xs wrap-anywhere', it.state === 'error' ? 'text-destructive' : 'text-muted-foreground']">
                {{ it.detail }}
              </p>
            </div>
          </li>
        </ul>
      </TabsContent>
    </Tabs>

    <template #footer>
      <Button variant="outline" @click="open = false">关闭</Button>
      <Button v-if="tab === 'google'" :disabled="!session || !callback.trim() || oauthBusy" @click="completeOAuth">
        {{ oauthBusy ? '添加中…' : '完成添加' }}
      </Button>
      <Button v-else :disabled="importing || !importText.trim()" @click="runImport">
        {{ importing ? `导入中 ${doneCount}/${items.length}` : '导入' }}
      </Button>
    </template>
  </BaseDialog>
</template>
