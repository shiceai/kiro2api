import type { RefusalPause } from '@/api/client'

// 拒答保护暂停的调用方怎么写：带了下游用户（X-End-User）时写用户，没带时写 IP 并注明按 IP 认——
// 那个 IP 若是前面网关的地址，网关后的用户会一起被暂停，管理员一眼能看出要让网关带上请求头。
export function refusalCaller(p: RefusalPause): string {
  const who = p.end_user ? `下游用户 ${p.end_user}` : `IP ${p.client_ip}`
  return p.scope === 'session' ? `${who} 的一个对话` : who
}

// byIP 报告这个调用方是不是按 IP 认的（请求没带下游用户）。
export const byIP = (p: RefusalPause) => !p.end_user

export function refusalKey(p: RefusalPause): string {
  return p.api_key_name || `#${p.api_key_id}`
}
