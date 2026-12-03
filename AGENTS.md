# AGENTS.md

## 工作原则

- 先分析，再修改；修改前给出简短计划。
- 优先最小、局部且可验证的改动，不做猜测性预留。
- 遵循现有目录职责和代码风格，避免破坏性变更。
- Go `import` 非重名时不用别名。

## 项目概况

KIRO2API 把多个 Kiro 账号组成号池，对外提供 Anthropic Messages 接口，自带管理端。上游是 Kiro 使用的 AWS CodeWhisperer / Amazon Q 接口。

**开发中**：代码从 agy2api（Antigravity 账号池网关）的 692f85f 导入（不带它的提交历史），正在逐步把上游换成 Kiro。换完之前，
`internal/antigravity`、Gemini 入站、OpenAI 入站和下面目录职责里 Antigravity 相关的描述都还在，切换到 Kiro 时整体删掉。

名称写法：界面（管理端、告警通知）上写 Kiro2API，文档里指代产品时写 KIRO2API；命令、路径、网址、仓库、程序、镜像、服务、文件名等标识符保持小写 kiro2api。

和 agy2api 的关系：

- 管理端、存储、通知、运维、在线升级等通用部分保持同名同形：管理接口的路径和字段、表结构、设置键、前端组件一致，
  将来合进聚合产品时只需合并差异。
- 通用部分的修复两边同步，用补丁：在 agy2api 仓库导出（`git format-patch -1 <提交> --stdout`），这里用 `git am -3` 打上；
  这里修的通用问题也同样回到 agy2api。有意的差异记在维护者文档里。
- Kiro 上游的请求形态（请求头、请求体字段、登录流程）**还没有对照官方客户端实抓核对过**；这类代码的注释标"未实抓核对"，
  以后实抓时逐项核对。

技术栈：Go（chi、`modernc.org/sqlite` 纯 Go 无 CGO），管理端 Vue 3 + shadcn-vue（reka-ui，Tailwind 4），构建产物 `go:embed` 进二进制。

部署说明见 `docs/deploy.md`，各接口的转换规则和限制见 `docs/api.md`。设计说明和路线图由维护者另行维护，不在本仓库。

## 目录职责

| 目录 | 职责 |
| --- | --- |
| `main.go`（根目录） | 入口：读配置、选择运行的程序（在线升级）、打开存储、启动 HTTP 服务，在线升级或撤销后原地重启 |
| `internal/config` | 环境变量配置（前缀 `KIRO2API_`） |
| `internal/cryptox` | 凭据加解密（AES-256-GCM） |
| `internal/logx` | slog 初始化，按 ctx 自动附加请求 ID |
| `internal/store` | SQLite 打开、迁移执行、DAO；数据库访问只在这里 |
| `internal/antigravity` | Antigravity 上游：OAuth 刷新与控制面（loadCodeAssist、onboardUser、fetchAvailableModels，可选的每周额度 retrieveUserQuotaSummary），数据面（信封构造、生成与计数调用、SSE 解包、上游错误分类）、基址回退、按账号绑定的代理出网 |
| `internal/relay` | 与入站协议无关的执行层：选号、会话粘性、取令牌、上游错误处理决定（冷却、换号、停用）、调度设置、类型化错误、用量记录、后台额度刷新、账号检测、告警事件（账号被封、令牌失效、需要验证、没号可用）、封禁后全池暂停 |
| `internal/pricing` | 模型价格：同步并解析官方价格页（Anthropic）、手动价、内存价格表、算用量费用、补算 |
| `internal/notify` | 告警通知：通知设置（事件开关、实例名称、时区）、消息渲染（邮箱打码）、各渠道发送（通用 Webhook、钉钉加签、飞书签名、企业微信、Telegram）、后台队列（限频、重试、记录结果） |
| `internal/ops` | 运维页的数据来源：后台任务登记（各后台循环上报每次运行的结果）、进程和主机指标采样（Linux 读 `/proc` 和 cgroup，最近一小时留在内存里）、数据目录所在磁盘的容量 |
| `internal/pool` | 内存号池：启用账号快照、选号（含会话粘性的优先账号、额度避让、只用绑定代理的账号）、账号×模型冷却（落库，额度恢复后提前解除）、代理故障时暂停账号、每账号并发名额 |
| `internal/server` | HTTP：路由、中间件（客户端 IP 只认可信反代、管理端 IP 白名单、管理口令防爆破）、API Key 鉴权缓存（含到期、允许的模型、Token 上限检查）、Gemini 入站、Anthropic 入站（`/v1/messages`）、OpenAI 入站（`/v1/chat/completions`、`/v1/responses`）、客户端兼容（Claude Code、Codex 的 system 降为用户消息）、按请求区分入站接口（`/v1/models` 三种格式）、取客户端的会话标识（Claude Code 会话头、`X-Session-Id`）、模型别名、管理接口（含代理管理和测试、版本与在线升级、通知渠道和号池恢复）、把 relay 事件和代理测试、新版本检查转成告警通知、用量记录清理、运维页（体检、存储占用、后台任务、磁盘空间告警）、前端嵌入；账号变更后通知 relay 重新加载号池 |
| `internal/anthropic` | Anthropic Messages 入站的格式转换：请求转成 Gemini 请求体（system、消息、工具、思考参数，去掉 Claude Code 的计费块），非流式响应和流式事件转回 Messages 格式，错误格式，Gemini 思考签名经空思考块往返 |
| `internal/openai` | OpenAI 入站的格式转换：Chat Completions 请求转成 Gemini 请求体（system/developer、消息、工具、图片音频文件、`reasoning_effort`、`response_format`），响应和流式块转回（思考放 `reasoning_content`，生图模型的图片放 `images`）；Responses 请求（无状态，命名空间和自定义工具展开成函数）转成 Gemini 请求体，响应转成输出条目和流式事件（思考签名经 reasoning 条目的 `encrypted_content` 往返）；错误格式和模型记录 |
| `internal/upgrade` | 在线升级：查 GitHub Releases 的新版本，下载、校验、备份数据库后把新程序放进数据目录；启动时在自带的程序和数据目录里的新程序中选较新的运行，连续起不来时停用；原地重启（exec） |
| `internal/mockupstream` | 开发与测试用的模拟上游 |
| `ddl` | SQLite 迁移脚本，规则见 `ddl/README.md` |
| `web` | 管理端前端，构建输出到 `internal/server/webdist`；`web/src/demo` 是演示站的模拟后端 |
| `docs` | 部署说明（`deploy.md`：安装、反代、备份升级、卸载、环境变量）、接口说明（`api.md`：各入站接口的转换和限制、会话粘性） |
| `deploy` | 部署示例：systemd 服务、环境变量模板（Dockerfile、compose.yaml 在仓库根目录） |
| `scripts` | 构建、提交前检查、一键安装（`install.sh`，随 Release 发布）、从 CHANGELOG 取发布说明、更新演示站的目录快照 |
| `.github/workflows` | `ci.yml`：推送到 main 和 PR 时跑 `check.sh`、前端构建和镜像构建（只构建 amd64、不推送）；`release.yml`：推送 `v*` 标签时检查（调用 `ci.yml`）、推送镜像、构建二进制包、创建 Release（开发期不打标签）；演示站部署流程公开前再加 |
| `.github` | `dependabot.yml`：每周检查 Go、前端、Actions、镜像依赖的更新；`ISSUE_TEMPLATE`：问题反馈和功能建议表单（醒目提醒不要贴凭据）；安全策略在根目录 `SECURITY.md` |

## 开发流程

- Git 提交使用 Conventional Commits，**全部用英文**，例如 `fix(pool): restore accounts after cooldown expires`：标题用祈使句、小写开头、不加句号，正文说明改了什么、为什么。不写 `Co-Authored-By` 等合作者脚注。文档和代码注释仍用简体中文。
- 一个独立功能或修复验证通过后单独提交，不把无关改动放进同一个提交。
- 涉及表结构时先加迁移，规则见 `ddl/README.md`：文件名 `YYYYMMDD_NNN_description.sql`，已提交的迁移不得改名、修改或删除，只能追加。
- 改动影响使用方式（配置、部署、功能）时，在同一次工作中更新 README 和 `docs/deploy.md`（部署相关）或 `docs/api.md`（接口相关）的对应内容。
- README 有两份：`README.md`（简体中文，默认）和 `README_EN.md`（英文），内容保持一致，改一份时另一份一起改。
- 前端构建产物不入库：`internal/server/webdist` 只提交 `.gitkeep`，Vite 构建后会自动补回。
- 完整构建：`bash scripts/build.sh`；交叉编译传 `os/arch`，如 `bash scripts/build.sh linux/amd64`。版本号默认取 `git describe --tags --always --dirty`，注入 `main.version`。
- 发版按语义化版本打附注标签，如 `git tag -a v0.2.0`。1.0 之前用 `v0.x.y`：新功能升 MINOR，只修 bug 升 PATCH；预发布用 `v0.2.0-rc.1`。
- 打标签前先在 `CHANGELOG.md` 加 `## vX.Y.Z - YYYY-MM-DD` 一节：简体中文，写给使用者看，分"功能""改动""修复""升级说明"等小节。每条一句加粗的话说清使用者能感知的变化，必要时补一句用法或影响；不写实现原理、内部机制和排查过程，语气简洁专业，不用口语；`bash scripts/release-notes.sh vX.Y.Z` 可预览发布说明。推送 `v*` 标签后 `.github/workflows/release.yml` 依次做完整检查、推送 ghcr.io 镜像（多架构）、构建 5 个平台的二进制包，并用这一节创建 Release；没有这一节时发布中止。
- 演示站：`cd web && pnpm build:demo`（`--mode demo`，输出 `web/dist-demo`）构建，管理接口由 `web/src/demo/server.ts` 在浏览器里模拟，数据只在内存里；正式构建不含模拟后端。**新增或修改管理接口时同步改模拟后端**，否则演示站对应页面会报"演示站没有模拟这个接口"；模型目录、价格等快照用 `node scripts/demo-catalog.mjs` 从运行中的服务更新。开发期不部署演示站。
- 工作流里的第三方 Action 按提交 SHA 固定（注释写版本），升级时连 SHA 一起换；每个任务只给需要的权限，不引入 `GITHUB_TOKEN` 以外的密钥。

## 验证

- 提交前：`bash scripts/check.sh` 通过（gofmt、go.mod 整洁、go vet、staticcheck、go test、前端 `vue-tsc` 类型检查）。staticcheck 用 `go run` 按脚本里固定的版本运行，不进 go.mod；升级版本时改脚本里的 `STATICCHECK_VERSION`。
- 有 C 编译器时 `check.sh` 用 `-race` 跑测试（数据竞争检测需要 cgo，脚本里显式 `CGO_ENABLED=1`；正式构建仍无 CGO），没有时跑普通测试并提示跳过。Windows 可装 MinGW-w64 的 gcc；PATH 里有 gcc 后 Go 默认会开 cgo，建议 `go env -w CGO_ENABLED=0` 固定成关闭，只让 `-race` 打开。
- 前端改动：另外 `cd web && pnpm build`，确认能构建；界面改动截桌面和手机的图看效果。
- 涉及上游请求形态、号池或错误处理：用真实账号冒烟，至少覆盖非流式和流式各一次。

## 前端约定

- 基础组件用 shadcn-vue 生成到 `web/src/components/ui/<组件>/`，源码归项目所有，可以直接改。加组件：`cd web && npx shadcn-vue@2.9.0 add <组件>`。
- `shadcn-vue add` 每次都会往 `style.css` 加 Google Fonts 远程引入，要删掉（`check.sh` 会拦）：字体用本地打包的 `@fontsource-variable/inter`，管理端要能离线使用。
- vega 风格组件里的 `data-open`、`data-checked`、`data-active`、`data-horizontal` 等简写变体靠 `style.css` 里的 `@custom-variant` 映射到 reka-ui 的 `data-state`、`data-orientation`（摘自 `shadcn-vue/dist/tailwind.css`）。新组件用到没定义的简写变体时在那里补，否则选中、展开等样式会静默失效。
- 字重只用 400 和 600：Windows 的微软雅黑没有 500，`font-medium` 在中文上退成 400，和同一行英文粗细不一致。新生成的组件里的 `font-medium` 要改掉（`check.sh` 会拦）：控件和正文用默认字重，标题用 `font-semibold`，表头靠灰色区分。
- 等宽字体只用于请求 ID、Key 前缀、凭据这类标识，模型名、项目、版本号用普通字体。
- 组件的静态属性值里不写 `//`（如 `placeholder="http://…"`、`href="https://…"`）：vue-tsc 3.3 把组件属性压成一行时会把 `//` 改成块注释，生成代码语法出错，同一模板里会冒出莫名的类型错误（如对普通常量报 `.value` 不存在）或漏查。写成脚本里的常量再 `:属性="常量"` 绑定。
- 亮暗模式：浅色、深色、跟随系统（默认），`lib/theme.ts` 的 `useTheme` 和 `ThemeToggle`（桌面在侧边栏底部，手机在顶栏）；改主题走 `setTheme`，新主题从点击处圆形展开（View Transition）。颜色用主题变量（`bg-background`、`text-muted-foreground` 等），不写死浅色值；界面改动的截图浅色、深色各看一遍。
- 界面文案短：名称说"是什么"，说明只说"效果"、最多一行（约 25 字内），和名称意思重复的不写；背景、原理、取值依据不写在页面上，放进 ⓘ（Popover，手机上也能点开）。风险提示（如"会改变模型行为"）不藏，留在对应控件的一行说明里。
- 依赖固定精确版本（不用 `^`）；pnpm 12 会拦截发布不满一天的版本，选版本时避开刚发布的。
- 布局：桌面端用 shadcn-vue `Sidebar`（inset 样式，可收起成图标栏，不放 `SidebarRail`；宽 12rem；顶部是 40px 的标志，右边两行是名称（界面上写作 Kiro2API，见 `lib/brand.ts`）和版本号徽章，点开版本弹窗，有新版本时变绿带向上箭头；收起时标志缩成 32px，有新版本时右上角出绿点；底部是主题、GitHub、退出三个图标按钮，收起按钮靠右，收起时竖排、展开按钮在最下面；顶栏左侧也有收起按钮）；手机端用吸顶顶栏加底部标签栏，不用抽屉式侧边栏，有新版本时顶栏出升级图标。
- 页名只在顶栏出现一次（取自导航），内容区不放大标题；页面主操作（如"导入账号"）用 `PageActions` 放到顶栏右侧，用 `size="sm"` 按钮。有用的说明放到对应位置（卡片说明、按钮旁），复述页名的说明不写。
- 页面结构：所有页面铺满内容区，响应式排版按内容区宽度（`@container/main` 的容器查询，如 `@6xl/main:`），不按视口，侧边栏收起展开都准；设置页用 `SettingCard`（卡片头是标题、最多一句话的说明和分区操作，背景原理放 `info` 插槽、标题旁 ⓘ 点开看）装 `SettingRow`（shadcn Field，名称和一行说明在左、控件在右，放不下时控件折到下一行），卡片放进 `SettingGrid`（够宽时两列瀑布流），大块内容（模板文本框、价格表）的卡片单独占满整行；设置标签页的保存用 `UnsavedBar`（有改动才出现，琥珀色浅底停靠在内容面板底部、铺满宽度，保存成功时变浅绿，带放弃和保存、Ctrl+S 保存，并登记未保存状态，切换标签、离开页面前确认），不在页面底部放保存按钮；只有一个开关的卡片切换即保存；宽屏表格每条记录一行，主列加 `w-full` 吃掉多余宽度，其他列按内容收紧，操作列表头和按钮居中，手机上用卡片列表；表格正文 13px；分页栏在表格下方（左侧只放条数，右侧每页条数、页码、翻页按钮），每页默认 10 条；可点击筛选的值用 `FilterButton`（悬停出虚线下划线，点击筛选写在悬停说明里，不在页面上写操作提示）；互斥筛选用 `SegmentedControl`；行内图标按钮用 `IconAction`（带悬停说明，按危险程度给颜色：普通操作灰色；可恢复的如停用 `tone="warning"` 悬停变橙；不可恢复的如删除 `tone="danger"` 常驻淡红）；状态类标签用 `DotBadge`（`StatusBadge`、`HttpStatus` 基于它）；弹窗用 `BaseDialog`（标题、正文、底部按钮三段，内容多时只有正文滚动，正文超出时才出分隔线），不直接拼 `Dialog`、`DialogContent`；删除等不可恢复操作用 `useConfirm` 弹确认框；操作结果（同步、启停、删除、批量操作等）用 Toast（`lib/toast.ts`、vue-sonner，桌面右下、手机顶部），标题带上操作对象，失败的说明写可读原因，成功但列表上看不出变化的才提示成功；页面数据加载失败用内容区顶部的 `LoadError`（Alert），不在内容区放红字；批量操作用首列勾选框（表头全选，部分勾选显示横杠）加 `SelectionBar`：有勾选时顶栏进入选择模式（浅灰底，页名和页面操作收起，换成取消选择、已选数量和操作按钮），手机上操作按钮只显示图标。
## 数据与安全

- 真实凭据（refresh token、导出的凭据 JSON）、`data/` 目录、密钥文件不得入库；日志不输出 token 和 API Key 明文，不记 URL 查询串。
- 日志用 `log/slog`，请求链路上用带 ctx 的方法（`slog.InfoContext` 等），请求 ID 会自动带上。
- 所有 Cloud Code（`v1internal`）请求（控制面和数据面）必须带真实 Antigravity User-Agent，否则上游返回 `403 SUBSCRIPTION_REQUIRED`，看起来像账号没订阅。OAuth 令牌刷新按官方客户端实抓用 Go 默认 UA。
- 请求形态（请求头、传输层、信封字段）只照官方客户端实抓改，没有实抓依据的写法不引入。唯一的例外是每周额度的 `retrieveUserQuotaSummary`：没有实抓依据，按维护者要求做成默认关的开关（全局或按账号开启）。
- 时间存 Unix 毫秒；防重复靠唯一约束加 `ON CONFLICT`，不"先查再插"。
- 热路径不读库：选号、列模型走内存号池，API Key 鉴权走内存缓存；账号或 Key 变更落库后要重新加载对应快照。
- Windows 命令行直接传中文请求体会按本地代码页编码，测试中文内容时用 UTF-8 文件作为请求体。
