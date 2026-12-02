import type { Account, Cooldown, ModelInfo } from '@/api/client'
import { groupOf, groupOrder, isPlaceholder, unavailableModels, type Group } from '@/lib/quota'

// 档位后缀（思考强度从低到高），和后端 antigravity.tierOrder 一致。
const tierOrder = ['low', 'medium', 'high', 'xhigh']
const tierOf = (id: string) => tierOrder.find((t) => id.endsWith(`-${t}`)) ?? ''
const stripTier = (name: string) => name.replace(/\s*\((minimal|low|medium|high|xhigh)\)\s*$/i, '').trim()
const byName = (a: { name: string; id: string }, b: { name: string; id: string }) =>
  a.name.localeCompare(b.name, 'en', { numeric: true }) || a.id.localeCompare(b.id)

// ModelEntry 是账号模型列表里的一项，按客户端的叫法：分档的家族合成一项（id 是家族名，tiers 是各档位，从低到高），
// 其余每个模型一项。ids 是它在目录里的模型 ID，group 是所在的额度组。
export interface ModelEntry {
  id: string
  name: string
  tiers: string[]
  ids: string[]
  group: Group
}

// ModelCatalog 是整理后的账号模型目录：listed 对外列出（和对外模型列表一致），internal 是官方客户端内部用、
// 不对外列出的（补全、搜索等），unavailable 是对这个账号不开放的（上游的占位条目，显示名）。legacy 是目录还没带官方
// 挑模型的信息（升级前取的，同步后更新），这时分不出内部模型，全部算对外。
export interface ModelCatalog {
  listed: ModelEntry[]
  internal: ModelEntry[]
  unavailable: string[]
  legacy: boolean
}

// modelCatalog 整理账号的模型目录，规则和后端 antigravity.PublicModels 一致：目录带官方挑模型的信息时，只有官方
// 客户端列出的模型对外，官方分组的家族合成一项；目录还没带这些信息时（升级前存下、还没刷新的）全部对外，带档位
// 后缀的按去掉后缀的名字合成一项（家族名照样能调用，见 antigravity.ResolveModel）。
export function modelCatalog(models: ModelInfo[] | null | undefined): ModelCatalog {
  const usable = (models ?? []).filter((m) => !isPlaceholder(m.id))
  const flagged = usable.some((m) => m.listed)
  const listed = new Map<string, ModelEntry>()
  const internal: ModelEntry[] = []
  for (const m of usable) {
    if (flagged && !m.listed) {
      internal.push({ id: m.id, name: m.display_name || m.id, tiers: [], ids: [m.id], group: groupOf(m.id) })
      continue
    }
    const tier = !flagged || m.family ? tierOf(m.id) : ''
    const id = flagged ? m.family || m.id : tier ? m.id.slice(0, -tier.length - 1) : m.id
    const entry = listed.get(id)
    if (entry) {
      entry.ids.push(m.id)
      if (tier && !entry.tiers.includes(tier)) entry.tiers.push(tier)
      continue
    }
    const name = (flagged && m.family_display_name) || stripTier(m.display_name || '') || id
    listed.set(id, { id, name, tiers: tier ? [tier] : [], ids: [m.id], group: groupOf(m.id) })
  }
  for (const e of listed.values()) e.tiers.sort((a, b) => tierOrder.indexOf(a) - tierOrder.indexOf(b))
  const rank = (e: ModelEntry) => groupOrder.indexOf(e.group)
  return {
    listed: [...listed.values()].sort((a, b) => rank(a) - rank(b) || byName(a, b)),
    internal: internal.sort((a, b) => a.id.localeCompare(b.id)),
    unavailable: unavailableModels(models ?? []),
    legacy: !flagged && usable.length > 0,
  }
}

// modelCount 是账号对外列出的模型数（分档的家族算一个），和对外模型列表的算法一致。
export const modelCount = (models: ModelInfo[] | null | undefined) => modelCatalog(models).listed.length

// groupLabel 是模型列表里额度组的标题：Claude 和 GPT-OSS 共用一组，按实际包含的写。
export function groupLabel(group: Group, entries: ModelEntry[]): string {
  if (group === 'gemini') return 'Gemini'
  if (group === 'other') return '其它'
  const claude = entries.some((e) => e.id.startsWith('claude'))
  const gpt = entries.some((e) => e.id.startsWith('gpt'))
  return claude && gpt ? 'Claude · GPT' : claude ? 'Claude' : 'GPT-OSS'
}

// resolvable 报告账号目录里能不能解析出这个名字（模型 ID，或家族名加档位后缀），和后端 antigravity.ResolveModel 一致。
export function resolvable(models: ModelInfo[] | null | undefined, id: string): boolean {
  const ids = new Set((models ?? []).filter((m) => !isPlaceholder(m.id)).map((m) => m.id))
  return ids.has(id) || tierOrder.some((t) => ids.has(`${id}-${t}`))
}

// CooldownEntry 是冷却列表里的一个对外模型（分档的家族合成一项）：tiers 是在冷却的档位，全部档位都在冷却时为空；
// reasons 是冷却原因（去重），until 是最晚恢复的时间，details 是各模型 ID 的冷却明细（悬停看）。
export interface CooldownEntry {
  id: string
  name: string
  tiers: string[]
  reasons: string[]
  until: number
  details: Cooldown[]
}

// cooldownGroups 把账号生效中的冷却按对外模型归并（和模型弹窗的口径一致：档位合成一项、内部模型另列）。额度用完时上游
// 按额度窗口限，同窗口的模型一起冷却，原始记录里各档位、内部模型都各占一条，直接数会远多于客户端能用的模型数。
// internal 是内部模型和目录里已经没有的模型的冷却。
export function cooldownGroups(account: Pick<Account, 'models' | 'cooldowns'>): { listed: CooldownEntry[]; internal: Cooldown[] } {
  const now = Date.now()
  const active = (account.cooldowns ?? []).filter((c) => c.until > now)
  const listed: CooldownEntry[] = []
  const seen = new Set<string>()
  for (const e of modelCatalog(account.models).listed) {
    const details = active.filter((c) => e.ids.includes(c.model))
    if (!details.length) continue
    details.forEach((c) => seen.add(c.model))
    const tiers = e.tiers.length && details.length < e.ids.length ? details.map((c) => tierOf(c.model)).filter(Boolean) : []
    listed.push({
      id: e.id,
      name: e.name,
      tiers: tiers.sort((a, b) => tierOrder.indexOf(a) - tierOrder.indexOf(b)),
      reasons: [...new Set(details.map((c) => c.reason))],
      until: Math.max(...details.map((c) => c.until)),
      details,
    })
  }
  return { listed, internal: active.filter((c) => !seen.has(c.model)).sort((a, b) => a.model.localeCompare(b.model)) }
}

// ModelOption 是账号页"模型"筛选的一个选项：total 是能用它的账号数（筛出来的条数），enabled 是其中启用的。
export interface ModelOption {
  id: string
  label: string
  total: number
  enabled: number
}

// modelOptions 汇总所有账号（含停用的）对外列出的模型，作为按模型筛选的选项：只有停用账号能用的模型也在里面
// （enabled 为 0），按名称排。还没带官方挑模型信息的旧目录全部算对外，其中新目录已知是内部模型的（补全、搜索等）
// 不算，免得选项里混进内部模型。重名的（不同模型同一个显示名）在后面带上 ID 区分。
export function modelOptions(accounts: Account[]): ModelOption[] {
  const catalogs = accounts.map((a) => modelCatalog(a.models))
  const internal = new Set(catalogs.filter((c) => !c.legacy).flatMap((c) => c.internal.map((e) => e.id)))
  const entries = new Map<string, ModelEntry>()
  // 新目录在前：同一个模型取新目录里的名称。
  for (const c of [...catalogs].sort((x, y) => Number(x.legacy) - Number(y.legacy))) {
    for (const e of c.listed) {
      if (entries.has(e.id) || (c.legacy && e.ids.some((id) => internal.has(id)))) continue
      entries.set(e.id, e)
    }
  }
  const names = new Map<string, number>()
  for (const e of entries.values()) names.set(e.name, (names.get(e.name) ?? 0) + 1)
  return [...entries.values()].sort(byName).map((e) => {
    const users = accounts.filter((a) => resolvable(a.models, e.id))
    return {
      id: e.id,
      label: (names.get(e.name) ?? 0) > 1 ? `${e.name}（${e.id}）` : e.name,
      total: users.length,
      enabled: users.filter((a) => a.status === 'enabled').length,
    }
  })
}
