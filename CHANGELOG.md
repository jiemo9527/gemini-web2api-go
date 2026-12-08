# 更新日志

本项目遵循 [语义化版本](https://semver.org/lang/zh-CN/)。

## 4.34.1-jm.5（fork）

超长对话改为网关侧压缩，多轮路径的代理断开改为换出口重试，减少客户端看到的 400 / 502。

- **超长压缩**：拼好的 prompt 超过上限时，把较早的历史交给外部 OpenAI 兼容模型总结成一条摘要，保留系统提示、工具定义和最近几轮原文，压到 `max_prompt_bytes` 的 60% 左右，不再直接回 `context_length_exceeded`。多轮首轮按 `max_prompt_bytes` 判；单轮登录态在附件可读上限（15 万字节）以内仍走无损的转附件，超过才压缩。
- 配置：环境变量 `COMPRESS_BASE_URL` / `COMPRESS_API_KEY` / `COMPRESS_MODEL` / `COMPRESS_FALLBACK_MODELS`（逗号分隔），或 config.json 的 `compress_*`。主模型失败按顺序用备选；全部失败时退回本地裁剪（丢最早的历史并在 prompt 里注明）。不配置时行为与之前完全一致。
- 摘要按历史前缀缓存（3 小时），下一轮只要放得下就复用同一份摘要，压缩后的前缀保持稳定，`multi_turn` 续接仍能命中；放不下时在旧摘要基础上滚动总结。切点只落在 user/assistant 之前，不会拆开工具调用和结果。单条超大消息掐中间保头尾。带图片/文件或媒体模型的请求不压缩。
- **多轮出口重试**：`multi_turn` 路径取 XSRF 或生成时出口代理断开（`proxy_failed`、提取代理中途断开），熔断该出口，同一个号换出口重试，最多 3 次；已经吐出内容不重试。续接轮出口失败时改为新会话全量重发。以前只处理出口 403，代理断开直接变成 502。
- 验证：新增 14 个单元测试，全量测试通过；本地实例以 284 KB 历史实测，经 gpt-6.1-terra 压到 57 KB，匿名 3.6 Flash 正确答出第 3/17/29 轮埋入的三条事实。

## 4.34.1-jm.4（fork）

代理池改为紧凑操作台，并在手动测活后查询实际出口 IP，解决宽表按钮裁切、首屏空间不足的问题。

- 代理页按内容区宽度切换表格／紧凑行，按浏览器实际可见高度分配列表区域；提取源默认收起，说明折叠，节点只保留「测活／更多」两个直接操作。启停、重置、删除及提取源全部维护操作保留在可键盘访问的弹窗里。来源链接的悬浮提示也做脱敏。
- 测活行显示 TLS 延迟和出口 IP；刷新列表及切换语言后保留当前页面内的结果。IP 获取失败单独提示，不把成功的 Gemini TLS 握手判为失败。
- IP 回显固定访问 `https://api64.ipify.org?format=json`，强制经过所选代理，不带 Cookie、不跟重定向、不退回直连；响应最多 1 KiB，仅接受公网 IPv4/IPv6。仅用户手动测活成功后查询，额外最长 4 秒（TLS 最长 10 秒），并发仍限制 4；xray 查询仍用短生命周期子进程隔离。每次多一次 TLS＋小 GET，约几 KB 级，未新增后台定时流量。
- 回显结果是该代理访问回显服务时的出口；会按目标分流或每次连接轮换 IP 的供应商不保证与 Gemini 那次连接完全相同。
- 实测复现：1389×797 CSS 视口、DPR 1.575 下，旧版页面总宽虽不溢出，但按钮被裁切、仅 2 行完整可见；新版按钮不裁切、8 行完整可见。浏览器验收覆盖 1920×1080、1366×768、1111×637、926×531、820×900、390×844、320×700，以及测活结果刷新／语言切换和更多菜单。
- 独立本地实例通过真实 HTTPS 出口获得公网 IP；该出口先有两次 10 秒超时，第三次 Gemini TLS 用时 2763ms 并成功读回出口。测试未改节点状态，也未产生生成请求记录。

## 4.34.1-jm.3（fork）

代理池补齐批量追加和轻量测活，避免逐条添加与用真实生成请求判断出口是否连通。

- 「批量追加」每行一个 http/https/socks5 或 xray 分享链接，每批最多 200 条非空行、JSON 请求体最多 1 MiB。只新增、不覆盖现有节点和启停状态；忽略 URI 备注、VMess `ps` 去重，优先用备注命名，逐行显示新增、跳过或校验失败。导入使用数据库事务及专用行锁；备注按 UTF-8 安全截断并脱敏，不把凭据写进名称。
- 代理列表新增「测活」「测选中」「测全部」、复选框、延迟／失败结果及实时进度。测活仅通过指定代理连接 `gemini.google.com:443` 并完成 TLS 握手，不携带 Cookie、不发 HTTP 生成请求、不改启停和失败计数、不自动删除节点。手动测试可包含禁用节点；成功只证明隧道和 TLS 连通，不代表账号可用或 Gemini 一定能生成。
- 服务端最多同时 4 个手动探测，每项限时 10 秒；浏览器请求另设 15 秒整体超时，登录失效停止队列。批量追加另有 30 秒等待上限，超时提示结果未确认，不自动重发。
- xray 测活用同一二进制的短生命周期子进程隔离（最多 4 个；不是常驻 xray 服务）。链接只经 stdin 传递；请求取消／超时会终止子进程，回收 HTTPUpgrade 卡住的连接及 gRPC／XHTTP／Hysteria2 内核全局缓存，避免影响生成链路。普通 HTTP／SOCKS 测活仍在进程内执行；无新增定时出网，空闲流量不变。
- 兼容存量未写端口的 http/https 代理测活（默认 80/443）。普通代理列表和悬浮提示不再显示 URL 备注，防止备注中夹带的凭据外露。
- 验证：本地浏览器实点追加得到新增 1／跳过 2／失败 1，原有禁用节点记录不变；单个／选中／全部测活可完成；中英文 320/390/768/1408px 无页面横向溢出。真实 HTTPS 出口在独立本地实例中测活通过（4226ms、1064ms），测试前后节点字段不变；该出口先前也出现过 10 秒超时，不保证持续可用。

## 4.34.1-jm.2（fork）

代理池支持 xray 内核出口：手工代理可以直接填 `vmess://` / `vless://` / `trojan://` / `ss://` / `hysteria2://`（`hy2://`）分享链接。

- 实现（`internal/app/xray_proxy.go`）：每条链接在进程内起一个只有 outbound、不监听端口的 xray-core 实例（`github.com/xtls/xray-core v1.260327.0`），用 `core.Dial` 给 `http.Transport.DialContext` 提供连接，目标域名交给远端解析。支持 raw/tcp（含 http 伪装）、ws、httpupgrade、grpc、xhttp 传输，以及 tls、reality 安全层；vmess 只认 v2rayN 的 base64 JSON 格式。
- 入池时会完整编译一次配置，链接写错直接返回 400，不会等到请求时才失败。xray 已在 2026-06-01 移除 `allowInsecure`，带 `allowInsecure=1` / `insecure=1` 的链接需要改用 `pcs=<证书 SHA256>`；带 plugin 的 ss 链接和端口跳跃写法的 hy2 链接不支持。
- 错误分类不变：出口不通时在 TLS 握手前就失败，仍然归 `proxy_failed`（换出口重试，不记账号失败）。xray 连接本身不支持 deadline，这里用定时关闭补上，所以 15 秒建连上限对它同样有效。
- 脱敏：日志、错误信息和面板列表里只显示 `协议://***@服务器:端口`，UUID、密码、公钥都不显示。改 URL 或删除代理时，会一起关闭对应的 xray 实例和连接池。`PATCH /admin/api/proxies/{id}` 修改 URL 时也会校验（以前不校验）。
- 提取源保持只收 http/https/socks5：提取 API 返回分享链接时直接忽略。
- 代价：linux 二进制从 18.4MB 增加到 42.7MB（`-s -w`）。xray 的弃用警告不再写到 stdout。
- 实测：本地 vless/vless-ws/vmess/trojan/ss 端到端测试 400/400 通过；真实 Gemini 请求经 `https://` 代理和「vless-ws → https 代理」链路，各 5 次里分别成功 4 次和 3 次。失败的几次都是该 https 出口本身的 EOF / `bad record MAC`，被正确归为 `proxy_failed`。

## 4.34.1-jm.1（fork）

同步上游 `v4.34.1`（`579d5d6`），修复引用标记漏出、`<Steps>` 裸标签和登录账号多轮续接缺少回复 ID。细节见下方 `## 4.34.1`。保留 fork 的代理提取源、出口选择和代理错误分类；本次没有数据库迁移。

- 补齐上游同步时发现的回归：保留代码围栏内的引用字样（含波浪号和引用块）；流式暂扣帧尾半截引用及其前面的空白（包括带 URL 的引用）；匿名续接仍不发送候选回复 ID。

## 4.34.0-jm.1（fork）

### 同步上游 v4.34.0（`27af7bf`）

上游改动明细见下方 `## 4.34.0`。jm.11 未单独发布，其同步内容（至 `4e39807`）并入本版。fork 侧的适配：

- **strict_model 按额度冷却**：fork 调整了 `internal/app/tier.go` 的 `accountQuotaReset`。账号未绑定出口、或绑定的出口已失效时，改用 `keepaliveProxyURL()` 借用代理池出口；池空且未开 `fallback_direct` 时跳过查询，不走本机直连。查询时代理层报错，调用 `markProxyBrokenByURL` 标记该出口故障。
- **临时对话 / 自动删会话**：`tempChatHolds` 采用上游的 `tempChat`（视频、音乐不走临时对话，#102），判断 `inner[49]` 时沿用 fork 的 `paidModelCompatibilityTool` 常量（值同为 40）。
- **XSRF 后台提前刷新（#112）**：复用触发请求的出口，不会退回直连；刷新失败只记日志，不记账号失败，也不标记出口故障。
- 冲突只在 `admin.go`、`admin_ui/index.html`、`gemini_test.go`、`messages.go`、`gemini.go`（一行）和版本号，fork 的提取源和代理错误分类逻辑没有改动。

## 4.33.1-jm.10（fork）

### 修复：普通号「用量」查询失败

- Google 改了 `/usage` 页面结构：`getUsageInfo` 从 `viewer.rpcs` 挪到了 `viewer.if_can_see_usage_limits.rpcs`。旧解析找不到数据，个人号一律报「无法读取官方用量」，跟 jm.9 的改动无关。现在两处都读，新位置优先；用真实个人号页面验证能解析出 TIER1、5 小时池和周池。

### 调整：Workspace 号用不了 Neon / Carbon 时自动换号

- 为什么：个人付费号上，网关靠 `inner[49]=40` 绕开 Neon / Carbon 的浏览器校验（botguard）；Workspace（Dasher）号整单拒绝这个参数，回 `1061`「Gemini isn't available for your account」。改回 `49=0` 又被校验换成拒答话术（个人号同样如此），网页能用是因为浏览器带了真校验令牌，网关生成不了。所以同号没有补救办法。
- 遇到 `1061`（且一个内容帧都没有）：不重发同号，不记 Cookie 失败、不熔断出口；按（账号, 上游 mode）记 6 小时冷却并换号。同一 mode 的别名一起跳过（Neon / Neon-thinking / 3.1-pro 都是 mode 3；Carbon / Argon 系列是 mode 8）。之后挑号直接绕开它，不看 `strict_model` 开关。单轮和新会话都换号；续接会话只记冷却，客户端重试时按新会话挑别的号。
- 池里只剩用不了的号时返回 `400 model_not_available`，明确说明原因和建议（加个人付费号或改用 `gemini-4-hydrogen`），不再是笼统的 502。请求记录分类为 `model_not_available`，面板有说明。
- 实测 Workspace 号（同一 cookie，单号直连）：能用 `gemini-4-hydrogen`、`-thinking`（4 Hydrogen High）、`gemini-3.6-flash`、`-thinking`、`gemini-3.8-flash`（都回报 4 Hydrogen）、`gemini-3.5-flash-lite`（回报 Auto）；`gemini-4-neon*`、`gemini-4-carbon` / `argon*` 回 `1061`；生图、画布、音乐、`3.5-flash-lite-thinking` 这一轮回 `1095` 空响应，但随后连 Hydrogen 也开始回 `1095`，判断是这个号当时被临时限流，不是这几个模型确定不支持，没有据此改动。

## 4.33.1-jm.9（fork）

### 修复：Workspace 账号和失效账号的「用量」显示

新导入的 #7 点「用量」只显示「获取失败」。原因有两个，跟之前的解析逻辑都对不上：

- **Workspace（Dasher）账号官方就不给用量**：在 Vivaldi 里打开 Workspace 号的 `/u/N/usage`，页面里
  `getUsageInfo` 为 null，同时返回 `PERMISSION_DENIED`（bard_error_code 1007），
  并且 `canSeeUsageLimits=false`、`isDasherAccount=true`。浏览器打开后也会跳回 `/app`。
  原来代码把这种情况当成「格式变了」处理；现在识别为 `unsupported` + `workspace:true`，
  面板显示「Workspace 账号官方不提供用量」，不再报失败。只有 gate 明确为 false 才这样判断，gate 缺失时仍然报错。
- **#7 实际上是 cookie 失效**：它的 `/usage` 和 `/app` 返回的都是匿名页（没有 SNlM0e，只有 Sign in 按钮），保活也拿到了 401。
  现在用量的错误分成三类：「Cookie 已失效（页面没有登录态 / 跳到登录页）」「出口连接失败」「其他」，
  完整说明直接写在单元格里，不用再悬停 title 才能看到。原始错误仍然不回传。

### 改进：面板适配窄屏和移动端

- 900px 以下：顶部导航吸顶，可横向滑动，不显示没用的折叠按钮；标题和按钮组放不下时换行，不再一字一行。
  定高列表（请求 / 日志 / Cookie）改成随内容增高、整页滚动，避免出现页面和表格两层滚动。
- 640px 以下：列表表格改成卡片显示，每行一张卡，每格左侧显示列名（中英文切换后列名同步更新）。
- 视口边界：支持 `dvh` 的浏览器用动态视口高度，避免手机地址栏伸缩时底部被遮住；弹窗限高，超出时在内部滚动。
- 实测 390 / 768 / 1024 / 1366 宽度下七个页面都没有页面级横向溢出。
- Cookie 池改按内容定高，合并账号与状态相关列，按列表实际宽度切换表格和卡片。1408px 视口两条记录复测：
  列表内部横向溢出从 22px 降为 0，面板底边距从 236px 降为 20px；各行六个按钮保持两排。在 320–1920px 间抽测 9 个宽度，中英文均无横向溢出。

## 4.33.1-jm.8（fork）

### 修复：出口被拦不再停用账号

线上唯一账号在同一个代理出口上 20 秒内连吃 3 个 `/app` 403 就被自动停用，换个出口马上就好——
出口 IP 被 Google 拦时 `/app` 也回 403，原来一律算成 cookie 失效。

- **出口被拦换出口重试**：经代理拿到的裸 401/403（没跳登录页、也不是「没登录态」）熔断该出口，
  同一个号换出口重试（单轮和多轮新会话都一样）。仍记一次账号失败，但带上出口。
- **停用要交叉验证**：连续 3 次鉴权失败之外，还要有可靠信号（页面没登录态 / 跳登录页），
  或失败来自至少 2 个不同出口才停用；可用出口不足 2 个时退回只看次数。
- **自动停用的号定时复检**：每 30 分钟换出口抓一次 `/app`，拿到登录态就重新启用；
  确认没登录态的保持停用。手动停用的号不受影响，复检期间手动改状态或换了 cookie，复检结论作废。

## 4.33.1-jm.7（fork）

### 改动：长对话不再上传读不全的附件

线上一条 Hermes agent 会话每轮发 51–54 万字节（工具输出约 29 万、助手消息约 16 万、工具定义约 5.5 万、系统提示约 2 万）。
网关把超过 12.8 万字节的 prompt 转成 `message.txt`，但附件实测只读得到前约 16 万字节，最新提问在末尾。
最近 150 条请求里 128 条超过 12.8 万字节，其中 113 条一个字都没回。

- **超过附件可读上限就不上传**：prompt 超过 15 万字节（实测 157,833 可读、163,371 不可读）时直接返回
  400 `context_length_exceeded`，让客户端压缩后重试；12.8 万–15 万字节仍转附件。
  这个检查在挑号、占出口、取 XSRF 之前做，不占用账号和出口，也不会被代理或账号错误抢先报成别的问题。
  确定走匿名（`anon_first`）时没有附件这条路，超过 `max_prompt_bytes` 同样提前拒绝。
- **多轮模式也检查长度**：`multi_turn` 开启时，首轮全量和续接增量超过 `max_prompt_bytes` 都本地拒绝；
  续接被拒时把会话放回原处，客户端压缩后重试仍能续接。提示改为压缩内容（多轮没有附件路，不再提示导入 cookie）。
- **请求记录按 400 记**：超长被拒原来记成 502、在面板里归为网络错误，改为 400 并归为「请求问题」（含视频任务）。
  Responses 流式的 `response.failed` 也带上 `context_length_exceeded` 错误码。
- 已知未改：带远程图片 URL 的超长请求仍会先下载图片再做长度检查。
- **报错措辞让客户端认得**：错误信息以 `context length exceeded:` 开头。Hermes 对 400 优先按文字判断，
  旧措辞被当成格式错误、不会压缩；新措辞实测被识别为上下文超长并压缩，且不会把字节数误当成上下文窗口。
- **`/v1/models` 报告 `context_length: 64000`**，客户端可提前压缩（Hermes 要求至少 64K）。
- **工具定义改为紧凑 JSON**：同一会话的 32 个工具定义从 66,293 字节降到 53,032 字节（少 20%）。
- Hermes 端建议同时设 `providers.gemini-web.context_length: 64000`，让压缩在约 3.2 万 token 时触发，请求可完整内联。

## 4.33.1-jm.6（fork）

### 新增：Cookie 池显示官方用量及重置时间

- 每个账号增加「官方用量 / 重置时间」列和「用量」按钮，显示套餐等级（如 Pro (TIER1)）、五小时和每周已用百分比、用量条、本地时区重置时间和更新时间；悬浮可看官方原始时间。
- 只读抓取 `https://gemini.google.com[/u/N]/usage` 的 Relay JSON，不发生成请求，不从本地请求数估算额度。支持多账号序号和现有代理出口，坏出口换路重试。
- 打开页面只读本地缓存，点按钮才出网；成功缓存 5 分钟、到重置时间提前失效，失败短暂退避。服务端全局最多 2 个查询，不消耗生成请求 RPM/RPH，不新增后台轮询（无人操作时新增流量为 0）。
- 查询失败保留上次数据并标明旧数据，不显示成 0%，不改变账号健康度；缺字段、登录过期和暂不支持用量分别处理，不回传 cookie / 原始页面 / 代理凭据。
- 实测官方页面解析和本机独立实例真实账号查询成功；Go 单测覆盖缓存、跨站保护、账号隔离、真实路由与传输层，面板 JS 渲染/语法校验通过。

## 4.33.1-jm.5（fork）

### 改动：空闲时池子空了不再连提

线上空闲时池子掉到 0，一轮连提 3 次（12 个 IP 全没过验活），10 秒后又提前补提一次，共 4 次提取。
空闲时没有请求在等，不需要抢救：

- 空闲时每轮最多提取 1 次，验不过就等正常提取间隔，不再 10 秒后提前补提。
- 忙时不变：池子空了一轮最多连提 3 次，可用不足 2 个时 10 秒后提前补。
- 空闲时池子空着，下一个请求会立刻触发补货（`markProxyDemand`），这个请求可能多等几秒。

## 4.33.1-jm.4（fork）

### 改动：提取源空闲时省流量

空闲 6 小时实测：几乎所有代理流量来自入池验活（每个新 IP 完整 GET gemini.google.com/app，
响应头约 30KB + 页面压缩后约 146KB），探测和保活可以忽略。

- **验活只做 TLS 握手**：经代理建隧道到 `gemini.google.com:443` 完成一次 TLS 握手即通过，不发 HTTP 请求（几 KB）。
  查不出被 Google 拦的出口，那种在真实请求时被删、请求换出口重试。
- **探测**改为共用同一套建隧道逻辑（CONNECT / SOCKS5），仍不握 TLS。
- **空闲缩池**：超过「空闲判定」（默认 10 分钟）没有真实请求时只维持「空闲时保留」个（默认 2）；
  请求一来立刻恢复按「池子上限」补货，不等提取间隔。面板显示当前目标数和「空闲」标记。

## 4.33.1-jm.3（fork）

### 修复：自动代理在请求中途死掉

- 经自动代理（提取型短效 IP）的请求，连接建好之后出的传输层错误——读到一半断开、`tls: bad record MAC`、
  连接重置、空闲超时——现在算作出口失败：该 IP 立即删除，请求换出口重试（同 jm.2 的连接失败，最多 3 次，
  已向客户端输出过内容的不重试）。以前在同一个快死的出口上重试，或者原样报 502。
- 经自动代理的请求没配 `stream_idle_timeout_sec` 时默认 45 秒空闲超时，等响应头最多 60 秒；
  出口死在半路不再干等 `request_timeout_sec`（默认 180 秒）。手工代理和直连行为不变。

## 4.33.1-jm.2（fork）

### 改动：API 提取源改成「滚动提取、坏了就丢」

提取型代理（udeal 实测）的出口寿命几分钟、而且没法预测：同一批里有的拿到就通、有的一直不通，
能用的过几分钟就回 `611 白名单不存在` / `607 ip 端口过期`。jm.1「维持 N 个、按有效期换」会让整池同时过期，
期间请求全部失败。

- **滚动提取**：每「提取间隔」提一批（自动改写链接里的 `num` 为「每批个数」），可用的到「池子上限」就停；
  可用不到 2 个时提前补（最快 10 秒一次）。各批入池时间错开，到期也错开。
- **坏了就丢**：入池验活一次不过直接丢（不再预热重试）；后台每「探测间隔」对每个 IP 做一次 CONNECT 握手，
  被拒 / 超时就删；真实请求失败一次也删。
- **两段到期**：软到期后不再分配新请求、硬到期删除。
- **挑 IP 优先最新提取的**，账号不再粘着已经很旧的自动 IP。
- 设置项改为：每批个数、提取间隔、池子上限、软到期、硬到期、探测间隔、验活。jm.1 的库自动迁移。

### 修复

- **代理层失败被当成 cookie 失效**：出口代理连不上（拒绝 CONNECT 如 611/407、CONNECT 时断开、拨号 / 握手超时）
  现在单独识别为 `proxy_failed`，不再记到账号头上、不再触发 cookie 轮转，面板写明「不是 cookie 的问题」。
  同一个请求自动换出口重试（最多 3 次，已吐过内容的不重试）；保活和「检测」遇到出口坏了也会换出口再试。
- 连代理 + CONNECT + TLS 握手合计设上限，黑洞出口不再等满请求超时（默认 180 秒）才失败。

### 面板

- 各页面刷新后停留在当前页（地址栏 `#页面名`），不再回到概览。

## 4.33.1-jm.1（fork：jiemo9527/gemini-web2api-go，基于上游 4.33.1）

### 新增

- **代理池支持 API 提取源**：填代理商的提取链接（返回 `ip:port` 列表），服务端自动拉 IP 进代理池，
  到期 / 连续失败 / 被手动禁用时删掉并补新的，始终维持设定数量。
  - 兼容纯文本（换行 / 逗号 / 分号分隔）、`ip:port:user:pass`、`user:pass@ip:port`、完整代理 URL，
    以及 JSON（`{"ip","port","user","pass","protocol"}` 对象或字符串数组，任意嵌套）。
  - 每个源可设：代理协议、维持数量、有效期（分钟，0 = 只按失败换）、失败几次就换、入池前验活。
  - 验活：新 IP 先经它请求一次 `gemini.google.com/app`，连不上、超时或被 Google 302 到 `/sorry/` 的直接丢弃。
  - 后台每 30 秒巡检；自动 IP 请求失败时立即触发一轮，不等定时。
  - 提取 API 报错（余额不足、白名单没加）时把原文显示在面板上，并按 1/2/4/8…15 分钟退避，不会每 30 秒打一次。
  - 面板「代理池」页新增「API 提取源」区：立即补齐、换一批（清空后重新提取）、测试（只调 API 看解析结果，不入池）、编辑、启用/禁用、删除。
  - 接口：`/admin/api/proxy-sources`（GET / POST）、`/admin/api/proxy-sources/{id}`（PATCH / DELETE）、
    `/admin/api/proxy-sources/{id}/{toggle|refresh|rotate|test}`（POST）。

### 修复（安全相关）

- **配了提取源后池子暂时为空不会退回直连**：全部到期或提取 API 出错时返回 `proxy_unavailable`，
  除非打开了「无可用代理时退回直连」。
- **保活不再从本机 IP 出去**：账号绑定的出口被删除（自动 IP 换掉后很常见）时，保活改为借用池子里的可用出口；
  池子一个都没有就跳过本轮，而不是走直连。
- 删除代理时一并清理它的限流 slot 和连接池。
- 面板里提取链接的 `password` / `key` / `token` 等参数、代理 URL 里的密码打码显示。

## 4.34.1

### 修复

- **回复里漏出 `[cite: N]` / `[cite_start]` / `[cite_end]` 标记（#125，感谢 @ai-obsessed）**：读附件、读图的回答里上游会插
  网页端的引用标记，以前原样转给客户端。现在代码块外的这类标记都删掉，流式输出也不会因此丢字或错位。
- **`<Steps>` 步骤卡片显示成裸标签（#126，感谢 @ai-obsessed）**：上游的步骤卡片有时写成 `<Steps>`，现在跟 `<Sequence>`
  一样渲染成带序号的步骤。
- **登录号多轮续接没带回复 id（#127，感谢 @ai-obsessed）**：开着 `multi_turn` 时，续接请求里本该带上一轮的回复 id（`rc_…`），
  以前一直取不到、发的是空值。现在能正确取到，登录号实测两轮续接正常。

## 4.34.0

### 新增

- **原生文件附件（#116，感谢 @weypro）**：Chat Completions 的 `file`、Responses 的 `input_file`、Gemini 格式的 `inlineData`
  都能传文档（PDF、Word、Excel、PowerPoint）、文本 / 代码、压缩包和音频，原样上传给 Gemini，不在本地提取或转码。
  需要登录账号。每个请求最多 10 个附件、解码后合计 50 MiB；请求体超过 80 MiB 回 413。
- **`strict_model` 降级时按账号额度冷却**：被降级后会查一次账号用量（网页 /usage 用的接口），额度确实用完的冷却到
  额度重置时间 + 1 分钟，不再一律冷却 `strict_model_cooldown_min`。额度没用完或查不到时仍按固定时长。思路来自 #100，
  感谢 @Shakya47。

### 修复

- **付费号的 4 Hydrogen 偶发挂起（思路来自 #118，感谢 @nerimoe）**：付费号上 Hydrogen 和 Auto 的普通档请求时不时挂到超时。
  现在付费号（按账号档位判断）请求这两种时补发 4.33.1 给 Neon 加的那个参数，同号交替实测改后 20/20、5-12 秒返回。
  思考档、免费号、匿名不补：思考档不补也不挂、补了会丢 High；免费号本来就正常。
- **开着 `temporary_chat` 时视频、音乐生成成功却取不回（#102）**：临时对话的会话查不到历史，而视频和音乐的文件只能从
  历史里取，于是一直报「hNvQHb 里没等到可下载的产物链接」。现在这两种请求不走临时对话，取回文件后自动删掉会话，
  仍然不留会话。同号交替实测：音乐走临时对话 0/3、不走 3/3。
- **生图被上游拒绝时返回 502（#107）**：Gemini 拒绝生图时回的是一句话（如「I can't generate …」），没有图，以前被当成
  下载失败返回 502、原话丢掉，还先空等 12 秒。现在原样返回这句话（200）；真的出了图却取不回时仍然 502。
- **流式输出偶尔只拿到开头一小段（#111，感谢 @MichaelZiYan）**：上游写到 URL 时会先把半截包成链接、下一帧再改写，
  之后的增量全被丢弃，客户端照常收到 stop。现在帧尾未写完的 URL 先扣住，写完再发。
- **工具调用 JSON 写坏时整轮 502（#121，感谢 @evangelineak、@aron-intframe）**：长上下文转附件后插进来的 `[cite: …]`
  标记、参数里的裸换行、`\'` `\$` 这类非法转义，都会让调用解析失败。现在严格解析失败后修一遍再解析，本来合法的
  JSON 不受影响；还是解析不了时，报错里写明围栏长度和 JSON 出错位置，面板单独归为 `bad_tool_output`。
- **工具调用参数里嵌了代码块时被截断（思路来自 #97，感谢 @georgelichen）**：参数里带 ```` ```mermaid ```` 之类的代码块、
  JSON 又写坏时，会截在内层代码块上，后半截漏成正文。现在按第一个能解析的位置切；没闭合的调用不再原样留在正文里。
- **Chrome 扩展漏同步非 Secure 的 `SID` / `HSID` / `APISID`（#120，感谢 @Koredake）**。

### 改进

- **XSRF token 提前在后台刷新（思路来自 #112，感谢 @MichaelZiYan）**：缓存满 15 分钟后，请求照常用旧 token，同时后台
  换新，不再到期时让一个请求多等 0.6-1.2 秒。
- **工具定义按紧凑 JSON 写进提示词（来自 #109，感谢 @q514168795）**：工具多时提示词更短，更不容易超过
  `max_prompt_bytes` 被转成附件。

## 4.33.1

### 修复

- **付费号请求 4 Neon 经常挂起**：付费号上网页会带一个按问题现算的校验 token，我们发不了，Neon 请求大多挂到超时。
  现在登录态请求 Neon 时多发一个请求参数（跟 4 Carbon 已经在用的同一个）绕过去。同号同时段交替实测：改后 8/8 成功、
  每次 11 秒内返回；改前 8 次里挂了 3 次。**代价：`gemini-4-neon-thinking` 目前只能拿到普通档、没有 High**，跟
  `gemini-4-argon-thinking` 一样。
- **开了 `multi_turn` 时 4 Carbon / 4 Neon 照样挂**：多轮续接的请求漏了上面那组参数，现在跟单轮一致。
- **4 Carbon / 4 Neon 开着临时对话也会在账号里留会话**：上面那个参数会让临时对话失效。现在这种情况下自动删掉这条会话，
  只要开了 `temporary_chat` 或 `auto_delete_conversation` 其中一个就会删。
- **匿名请求拿到的模型跟名字对不上**：匿名时同一个模型编号拿到的模型跟登录态不同，`gemini-3.6-flash` 匿名实际拿到
  3.5 Flash-Lite、`gemini-3.5-flash-lite` 匿名反而拿到 4 Hydrogen。现在匿名请求改发匿名下对应的编号：`gemini-3.6-flash`
  走网页的 Auto（按问题在 4 Hydrogen 和 3.5 Flash-Lite 之间挑），`gemini-3.5-flash-lite` 固定 3.5 Flash-Lite。
  `gemini-4-hydrogen` 仍然要登录。匿名多轮续接同样生效。

## 4.33.0

### 新增

- **浏览器扩展自动同步 cookie**（`extension/`，Firefox / Chrome / Edge）。每隔几分钟把浏览器里当前的 gemini.google.com
  cookie 推到服务端，`__Secure-1PSIDTS` 等关键项一变化 30 秒内再推一次；同一浏览器登了多个号时按账号序号分别同步。
  安装见 `extension/README.md`。
- **`POST /admin/api/cookies/sync`（#99，感谢 @wizd）**：按 `SAPISID + __Secure-1PSID` 加账号序号找到账号更新，找不到就新建；
  更新时清失败计数，被自动停用的号重新启用。
- **导入 Cookie 改成粘贴框（#99）**：认 Cookie-Editor / EditThisCookie 导出的 JSON 数组、Playwright `storageState`
  （按 domain 只留发往 gemini.google.com 的项）、`k=v` 整串和「复制为 cURL」整条命令（含 Windows 的 cmd 版），实时预览识别结果。
- **面板「系统日志」页（#95，感谢 @Shakya47）**：内存环形缓冲里的最近日志，可按级别筛选、复制；接口 `GET /admin/api/logs`。

### 修复

- **多轮续接取 XSRF 失败时不换号（#106）**：失效账号每次都被选中、请求间歇性 502，失败也不记到账号上。现在记一次鉴权失败
  （连续 3 次自动停用）并换下一个号。
- **保活返回 401/403 时不计入账号健康（#106）**：现在保活被拒时检测一次登录态，确实失效的计入失败，面板上不再一直显示正常。
- **文本模型被上游切去生图时判成降级（#105）**：`strict_model` 把 Nano Banana 出图当成降级重试，产生重复图片、最后返回 429。
  现在回报生图 / 音乐后端时不算降级，图片照常附在回复里返回。
- **端口被占时仍打印 Listening（#101）**：现在先绑定端口再打印，`Listening` 行可以当作就绪信号；端口显示实际绑定的端口。
- **系统日志级别把字节数、账号编号当成状态码**（如「1500 字节」「账号 #401」被标成 ERROR），`tail` 超过容量时退回 100。

### 文档

- 故障排查补了一条：开着代理软件 TUN 模式时 Go 自带的 DNS 解析会绕开代理，设 `GODEBUG=netdns=cgo` 改走系统解析（#96）。

## 4.32.0

### 新增

- **账号严格绑定出口（`strict_proxy_binding`，#80 #82）**，默认关。每个号第一次用到哪个代理就绑定哪个；原来绑定的代理
  满了（并发 / RPM / RPH）或在熔断冷却时，会换到别的出口并改绑，同一个号就在几个 IP 之间来回跳。打开后改成换号、不换出口，
  号都出不去就返回 429。代理被删除或手动禁用时仍会重新绑定。多轮续接、检测、视频配额都遵守同一规则。
- **面板可手动指定账号绑定的出口（#80）**。Cookie 池「编辑」里多了「绑定出口」下拉框（配了代理池时显示），可以选「自动」清掉绑定。
- **`multi_turn` 下 Responses 的工具调用也能续接（#93，感谢 @georgelichen）**。按最长的已知历史前缀续接，发送前缀之后的
  全部新增消息（例如工具结果加两条用户消息），不再只发最后一条。续接状态按模型、工具配置和调用方（API key、
  `prompt_cache_key`、`user`）隔离。

### 修复

- **`/v1/responses` 里单独出现的 `function_call` 条目被当成空的用户消息（#93）**。Codex 这类客户端按条目回放工具调用时，
  模型看到的是一条空消息；工具结果也没带上工具名。现在还原成带调用 ID 和参数的 assistant 工具调用。
- **不走代理直连时，请求头里 User-Agent 是 `Go-http-client/2.0`（#87，感谢 @Murat-1001）**，跟 Chrome 的 TLS 握手对不上。
  现在直连和代理两条路发的浏览器请求头一致。同时：
  - `Sec-Fetch-Site` 按目标地址判断（gemini 本站 `same-origin`，其它 google.com 子域 `same-site`，图片下载、上传、外部图片
    `cross-site`），原来一律 `same-origin`。
  - UA 和 `Sec-CH-UA` 的 Chrome 版本跟 TLS 指纹实际用的版本走：`impersonate` 设 `chrome_133` 就报 133，不支持的名字
    （如 `chrome_157`）握手落到 146，请求头也报 146。原来一律写 146。
  - 匿名多轮拿会话时请求 `/app` 改用打开网页的请求头，跟取 XSRF 那次一致。
- **视频任务接口的数据竞争**。创建、续写、查询视频任务时序列化任务没加锁，后台同时在改它的状态；`go test -race` 能复现，已修。

## 4.31.1

2026-11-20 前后起，**gemini.google.com 要求 cookie 里带 `OSID`**，缺了打开 Gemini 就被 302 到 Google 登录页
（`accounts.google.com/ServiceLogin?...&osid=1`），所有登录号同时失效、换号换代理都一样（#90）。实测同一份
Firefox 导出的 cookie：带 `OSID` 回 200 且有登录态，只去掉 `OSID` 就 302；`__Secure-OSID` 不是必需。

**升级后请检查 Cookie 池**：标了「缺 OSID」的账号要在已登录的 gemini.google.com 页面重新导出（F12 → 网络 →
任一发往 gemini.google.com 的请求 → 复制为 cURL，取 `Cookie:` 那一整行）。在 google.com 页面导出、或者只抄
面板逐项模式那七项，都会漏掉 `OSID`。

### 修复

- **面板逐项模式加上 `OSID`**；列表里缺它的账号标「缺 OSID」，关键项从 9 项变成 10 项。
- **导入缺 `OSID` 的 cookie 会先弹窗提醒**（可以「仍然导入」，不硬拦），日志里也记一条。
- **「检测」和请求报错直接点名缺 `OSID`**：跳登录页且 cookie 里没有 `OSID` 时，不再只说「被重定向到登录页」。
- 两份 README 的 cookie 导出说明改成推荐整串复制、必需项加 `OSID`，故障排查加一行。

## 4.31.0

上游把 3.1 Pro 的位置换成了新模型 **4 Neon**（网页上描述是「Deeper analysis」）。2026-11-19 付费号的模型选择器是
Auto（3.5 Flash-Lite）/ 4 Hydrogen / 4 Neon / 4 Carbon。

### 新增

- **`gemini-4-neon` / `gemini-4-neon-thinking`（#84）**。要付费 / Ultra 号的 cookie。实测普通档回报 `4 Neon`，思考版回报
  `4 Neon High` 并带 `reasoning_content`。Neon 不是 Argon 的继任者：Argon 改名成了 Carbon，`gemini-4-argon` 仍落到 4 Carbon。
- **`request_timeout_sec` 上限从 600 提到 1200 秒（#83）**。总超时不会被持续输出重置，Carbon 长思考 + 长输出能跑过 600 秒。
  卡住不出字的请求由 4.30.0 的 `stream_idle_timeout_sec` 掐断，放宽上限不会让它们白等。

### 修复

- **`gemini-3.1-pro` / `-thinking` 恢复可用，现在是 `gemini-4-neon` 的旧名称**。4.29.0 把它们当成已下线、直接返回 400，
  当时付费号请求 3.1 Pro 被换成 3.5 Flash-Lite、清单里也还没有 Neon；现在同一个位置上是 4 Neon，继续拦等于把 Neon 拦在门外。
  开着 `strict_model` 时 `3.1 Pro` 和 `4 Neon` 两个回报名互认。
- 文档更正：免费号请求 `gemini-4-carbon` 现在拿到的是 4 Hydrogen，不再是 3.5 Flash-Lite。

## 4.30.0

### 新增

- **流式空闲超时 `stream_idle_timeout_sec`（#81）**。上游开流后连续这么多秒一个 chunk 都不来，就掐断当瞬时错误重试。
  「上游超时」（`request_timeout_sec`）是整条请求的总时限，管不到「首字节两秒就到、之后两三分钟一个字不来」这种挂法——
  报告里实测这样挂了 254 秒、输出 0。新开关专补这个缺口：卡住的请求几十秒就换一次，而不是干等到总超时。掐断后无条件重试
  （跟空响应重发一个路子，不受「超时后重试」开关影响），所以它触发时首字节其实已经来过、出口是通的，不计进代理健康度。
  只老协议（StreamGenerate）生效——新协议 processSession 的下行长轮询本就约 60 秒空闲一次，装了会误杀。0=关（默认），建议 60。
  这是 #72（4.28.1 修的「零输出返 200」）在流式下的残留：非流式早已报错，流式一旦开了流（保活或首帧）状态码就锁 200，
  这版靠「早掐早重试」在还没吐内容时换一次拿到真结果。

## 4.29.0

2026-11 上游 Gemini 网页端换了一轮模型，这版跟着改。实测：付费号的模型选择器里只剩 3.5 Flash-Lite / 4 Hydrogen /
4 Carbon；登录号（免费号也是）请求 Flash 路由回报的是 4 Hydrogen；匿名请求 Flash 路由回报的是 3.5 Flash-Lite。

### 新增

- **`gemini-4-hydrogen` / `gemini-4-hydrogen-thinking`（#74、#77，PR #76，@georgelichen）**。跟原来的 3.8 Flash
  是同一条路由，上游原地改了名。**免费号也能用**，只是免费号的思考版没有 High 档。
- **`gemini-4-carbon`**：上游把 4 Argon 改名成了 4 Carbon，`gemini-4-argon` 及其思考版照样能用，是同一条路由。

### 修复

- **4 Carbon / 4 Argon 请求卡到超时（PR #71，@plxzy）**。请求里补了浏览器会发的几个参数，起作用的是其中一个，
  Ultra 号上实测带它 15/15 成功、不带只有 9/27。**代价**：这个参数会关掉思考档，`gemini-4-argon-thinking` 现在回答的是
  普通档。先保证不卡，两者兼得的办法还在找。
- **开着 `strict_model` 时，Argon 和 3.6 Flash 的每个请求都被判成降级**。上游改名后它们回报的是 `4 Carbon` / `4 Hydrogen`，
  现在改名前后的名字互认。匿名请求 `gemini-3.6-flash` 拿到的是 3.5 Flash-Lite，开着 `strict_model` 时仍判降级。

### 变更

- **`gemini-3.1-pro` / `gemini-3.1-pro-thinking` 下线**。上游已经不提供 3.1 Pro：免费号请求会卡到超时，付费号会被换成
  3.5 Flash-Lite。现在不再发给上游，直接返回 400 说明原因和替代（`gemini-4-hydrogen` / `gemini-4-carbon`），也不出现在
  模型列表里。默认模型设成了 3.1 Pro 的，启动时自动改成 `gemini-3.6-flash` 并打一行日志，面板里存的其余设置不受影响。
- **`gemini-3.6-flash` 实际拿到的模型变了**：匿名是 3.5 Flash-Lite，挂 cookie 是 4 Hydrogen。名字没改，免得老配置失效。
- 两份 README 的模型表按实测重写。

## 4.28.1

### 修复

- **回复只有一个解析不了的 tool_call 块时返回 200 + `content: null`（#72）**。模型把工具调用的 JSON 写坏、或者没写工具名时，
  去掉这个块后正文为空、也没有工具调用，之前照样回 200，客户端看不出请求失败了。现在直接返回错误，
  跟多轮续接（`multi_turn`）原来的处理一致。
- **日志里出现「SIDCC 保活失败: RotateCookies 返回 HTTP 429」（#73）**。这是 Google 对 SIDCC 那条保活限流，
  同一轮里 `__Secure-1PSIDTS` 照常换发，号没有问题。现在遇到 429 按响应里给的时间（#73 里是 600 秒）暂停这个号的 SIDCC 保活，
  日志改成一条「被限流，N 秒内不再请求」，不再每轮报失败。
- **新协议（`web_channel`）连接失败时，错误信息里带着完整请求 URL**。握手 URL 里有 `SAPISIDHASH` 授权头和 API key，
  会进日志、请求记录和返回给客户端的错误。现在错误里只保留路径，查询串换成 `<redacted>`。

## 4.28.0

### 新增

- **「超时后重试」开关（`retry_on_timeout`，#70）**。上游等满「上游超时」还没回完时，原来会按重试次数再发，
  一个请求最坏要等「超时 × 重试次数」，超长输入或 Argon 下能拖十几分钟。关掉后超时直接报错，其他失败照常重试。
  默认开，跟之前行为一致。
- **流式保活（`stream_keepalive_sec`，#70）**。流式请求在等上游出字时，连续这么多秒没写东西就发一次保活，
  防止前面的 nginx / Cloudflare / newapi 等中间层因连接空闲回 504。默认 0（关），建议 15。代价：开流后再失败只能
  在流里报错，拿不到 502/429 状态码；秒级就失败的请求不受影响。非流式请求无效。

### 修复

- **新版 `google-genai` SDK 调用 404**。3.x 配自定义 `base_url` 时默认请求 `/v1/models/{model}:generateContent`
  而不是 `/v1beta`，现在两种路径都支持，README 里的示例不用改。

## 4.27.1

### 修复

- **回答偶尔是一句固定的出错话术（#68）**。上游有时回 HTTP 200，正文却是「I seem to be encountering an error…」
  「Sorry, something went wrong…」「我只是一个语言模型…」这类固定句子，之前被当正常回答返回。这是上游偶发失败，
  跟账号、模型、新老协议都无关；现在能识别出来并自动重试，流式在吐字之前就拦下。多轮续接（`multi_turn`）也一样。
- **工具调用的参数变成 `null`（#69）**。模型没写 `arguments`、把参数写在 `parameters` / `input` 里或平铺在外层、
  或者把参数写成一段 JSON 字符串时，之前会发出 `"arguments": "null"`（客户端报「must be a JSON object」中断），
  或者整个调用被丢掉、只剩正文。现在参数一律整理成 JSON 对象，取不到就给 `{}`；没写工具名的调用不再发出。
  `/v1beta` 原生接口的 `functionCall.args` 随之修好。
- **回答里夹着 `<ElicitationsGroup>`、`<Sequence>`、`<Carousel>` 等标签**。上游近期开始在正文里直接写网页端的
  卡片组件，匿名和登录态都有。现在转成 Markdown：步骤卡片变成带序号的小标题，视频轮播变成视频链接列表，
  清单变成任务列表，追问建议变成列表。流式同样处理，代码块里的标签不动。
- **生图回复里多一行打不开的 `http://googleusercontent.com/image_generation_content/0_N`**。这是网页上放图片的占位，
  现在去掉了，图片照旧附在末尾。

## 4.27.0

### 新增

- **多账号登录的「账号序号」（#59）**。同一个浏览器里登了多个 Google 号时，导出的那串 cookie 能当其中任何一个号用，
  选哪个号由请求地址决定；之前一律落在默认号上，订阅在别的号上时付费模型会被静默降级成 3.5 Flash-Lite，
  「检测」却显示有效。现在 Cookie 池每条可以填「账号序号」（那个号的 Gemini 地址栏 `/u/1/` 就填 1），
  对话、看图和长文本附件的上传、生图/音乐/视频的产物下载、会话列表/删除都会落到这个号上。同一串 cookie 可以导入多次、
  各填各的序号，当几个号用。管理接口 `POST/PATCH /admin/api/cookies` 新增 `authuser` 字段。
- **生图下载原图 / 放大（#62）**。新开关 `image_upscale`（面板「设置」→「生图下载原图/放大」，默认关）。
  打开后生成的图照网页「下载」按钮那样取：Ultra 号的图放大到宽高各 2 倍（1376×768 → 2752×1536），
  普通号拿到未重新压缩的原始文件（尺寸不变，约 0.8MB，默认那张约 0.2MB）。取不到就退回默认那张，不重新生成。
- **新协议 processSession（#43）**。新开关 `web_channel`（面板「设置」→「新协议（processSession）」，默认关）。
  打开后对话改走网页新版用的 WebChannel 接口，而不是老的 StreamGenerate；后端是同一个，只换传输方式。
  老接口目前仍正常，留作老接口出问题时的备用。文本（流式/非流式）、看图、生图、匿名已实测；多轮续接仍走老接口；
  扩展思考在新协议上暂时不生效。

### 修复

- **断网时好号被自动停用**。取登录 token 时的网络错误（如 EOF）被当成鉴权失败计数，连续 3 次就把账号停掉。
  现在只有确实是 cookie 的问题（页面没有登录态、401/403、被跳到登录页）才计数；断网、被 Google 拦（跳 `/sorry`）、
  429、5xx 都不算。
- **工具调用的参数里带 ``` 时被截断（#65）**。写文件这类工具的参数里常有 markdown 代码块，之前遇到第一个 ```
  就当围栏结束：这次调用整个丢掉，参数后半截被当正文发出去。现在按 JSON 解析完整个调用再找闭合围栏，流式和非流式都改了。
- **代理池全部熔断时报成「RPH 已满」（PR #61，@Guuuu233）**。现在报 `proxy_unavailable`（HTTP 502），
  不再误导人去调高限额；真正的并发/频率限制仍回 429。
- 面板「检测」遇到出口被 Google 拦（跳 `/sorry`）时，不再显示成「cookie 无效：被重定向到登录页」。
- 视频配额页只在确实是登录态问题时才显示 `not signed in`，断网或代理不可用时显示原始错误。

## 4.26.0

### 新增

- **面板「关于」页和检查更新**。显示当前 / 最新版本，有新版本时顶栏出现提示，「关于」页给出更新说明、
  Docker 更新命令和各平台二进制下载链接。由浏览器直接查询 GitHub，服务端不发任何请求；结果缓存 6 小时，
  可在「关于」页关掉自动检查。顶栏新增 GitHub 入口。

### 改进

- **设置页排版**。开关类选项单独成行（开关在左、说明在右），不再挤在输入框的多列网格里；复选框换成
  开关样式；「请求行为」里的会话相关开关拆成「会话与账号」一组。

## 4.25.0

### 新增

- **Google 原生 Gemini API 接口（#58）**。同一端口新增 `POST /v1beta/models/{model}:generateContent`、
  `:streamGenerateContent`（真流式；`?alt=sse` 回 SSE，不带回 JSON 数组）、`:countTokens`，以及
  `GET /v1beta/models`。给只说 Google 格式的客户端用：`google-genai` SDK、Bifrost 等网关的 Google provider。
  - 支持 function calling：`tools[].functionDeclarations`、`toolConfig.functionCallingConfig`（`AUTO` / `ANY` /
    `NONE`、`allowedFunctionNames`）、历史里的 `functionCall` / `functionResponse`；模型的调用以 `functionCall`
    part 返回，SDK 的自动函数调用可用。底下跟 OpenAI 接口同一套 prompt 级实现。
  - `thinkingConfig.includeThoughts` 时思考摘要以 `thought` part 返回；生图 / 音乐产物以 `inlineData` 返回；
    `inlineData` / http(s) `fileData` 的图片和视频作为输入（需要 cookie）。
  - 错误体用 Google 的 `{"error":{code,message,status}}` 形状，状态码跟 OpenAI 接口一致。
  - 模型名用本项目的（`gemini-3.6-flash` 等）。
- **API key 也认 `x-goog-api-key` 头和 `?key=` 参数**（Google SDK 的带法），原有的 `Authorization: Bearer` /
  `x-api-key` 不变。

## 4.24.1

### 修复

- **面板改 `request_timeout_sec` 不重启就不生效（#55）**。HTTP 客户端在创建时把超时定死并缓存，
  保存设置后新请求仍用旧超时（比如面板显示 180，实际还按之前的 20 秒断开，日志是
  `Client.Timeout` / `context deadline exceeded`）。现在改完立刻生效，跟面板的说明一致。

## 4.24.0

### 新增

- **`strict_model`：上游静默降级时不当成功返回（#41 / #45 / #56）**。付费模型（3.1 Pro / 4 Argon 等）
  额度用完或号没权限时，Google 不报错，而是静默换成 3.5 Flash-Lite 照样回 200。开关打开后，服务端
  自报的显示名跟请求的模型对不上就在第一个字发出前掐断，换池子里下一个号重试；全池都被降级时回
  `429 insufficient_quota`（`code: model_downgraded`，带 `Retry-After`）。被降级的号按（账号, 模型）冷却
  `strict_model_cooldown_min` 分钟，不影响它跑别的模型。默认关，面板「设置」可开。
  - 判据：只看帧里的显示名（整词前缀比较，兼容 `High` / `扩展` 等思考档后缀）。帧里的模型 hex 现在
    一律是 `cf41b0e0dd7d53e5`，不管请求哪个模型，已不能用来判断。
- **`/v1/videos` 图生视频、竖屏、续写（PR #50，@ape1121）**。`input_reference` 首帧（data / http(s) URL、
  `{"image_url": …}` 或 multipart 文件）；`size` `720x1280` / `aspect_ratio` `9:16`；
  `POST /v1/videos/{id}/extend` 在原会话里续写，返回加长后的完整 MP4（需要 `temporary_chat` 和
  `auto_delete_conversation` 都关着，否则回 409）。
- **视频额度用完自动换号 + `GET /admin/api/video-quota`（PR #51，@ape1121）**。额度被拒的号冷却到
  Google 写在拒绝里的重置时间（没写按 1 小时），同一任务里换下一个号；全池都在冷却时
  `POST /v1/videos` 回 `429 video_quota_exhausted` + `Retry-After`。统计接口读各号自己的会话历史，
  所有上游请求过代理池和限流器。
- **MCP 媒体工具（#54）**。`/mcp` 新增 `generate_image`（可带参考图）、`generate_music`、
  `create_video_task` / `get_video_status`。产物用 MCP 原生的 `image` / `audio` / embedded resource
  内容返回，不把 base64 写进文本；视频默认只回状态，`include_video=true` 才附 MP4。

### 修复

- **一次 `/v1/videos` 请求生成了 3 个视频（#50 / #55）**。视频提交的受理响应本来就没有内容帧，旧代码
  把它当空响应重试了 3 次。现在受理帧算提交成功。
- **视频下载挑到放不了的封装包（#50）**。以前多份下载链里挑最大的那份，现在挑真正的 MP4。
- **视频额度用完 / 被文字拒绝时干等约 6 分钟（#50）**。现在立即失败，错误带 `video_quota_exhausted`
  或 `video_refused: <Gemini 的回复>`。

## 4.23.0

### 新增

- **`gemini-4-argon-thinking-medium`——4 Argon 中档思考（延续 #35）**。思考档从 bool 扩成可显式
  指定线值（低=1 / 高=2 / 中=4，`ModelConfig.ThinkWire`）。中档在服务端内部完成、响应不带思考链，
  故不映射 `reasoning_content`；登录门控同 Argon（付费 / Ultra 号 cookie）。
  - 判据：2026-10-19 processSession 抓包里选中档时 think 槽（新协议字段 #81 = 老 `inner[80]`）发的
    就是 4；现有模型取值逐字不变（argon=1 / argon-thinking=2 / flash=1、2），`buildModelHeader` 输出逐个核对。

- **浏览器指纹实验开关 `firefox_fingerprint`（PR #40 之上）**。开 → 强制 Firefox/Zen 指纹（TLS profile
  Firefox_147 + Firefox UA + 去掉 Chromium 专有的 `Sec-CH-UA`）；关 → 用 `impersonate`（默认 Chrome）。
  直连才是完整 Firefox 指纹，走代理时 TLS 这层仍是 Go 标准库的（HTTP CONNECT 隧道限制）。面板「设置」
  可开关，默认关。合入 #40 的应用层 header / UA 对齐。

- **管理面板英文 i18n（PR #38）**。面板页面、弹窗、后端错误信息补齐英文。

### 文档

- README / README_EN 加目录（首屏二级标题锚点跳转）、「能用 Gemini 4 Argon 吗？怎么用？」FAQ、首屏
  定义句补 4 Argon、快速开始末尾 star 引导、文末 Star History。

## 4.22.0

### 新增

- **`gemini-4-argon` / `gemini-4-argon-thinking`（issue #35 / #36）**。接入 Gemini 网页端
  「4 Argon」（otAQ7b 清单主 hex `95a4c0abcba24364`、代号 `Argon4p0`、desc「复杂任务」）。
  付费 / Ultra 账号专属，免费号发它被静默降级成 3.5 Flash-Lite，故没 cookie 时不暴露、
  也不走匿名。`-thinking` 版带 `reasoning_content`。
  - 判据：拿一个 Ultra 号端到端实测，真正选中 Argon 的是 **MODE=8**（`x-goog-ext-525001261-jspb`
    下标 14 / `inner[79]`）而不是 hex——单变量对照：hex=Argon 配 mode=1 回报「3.8 Flash」、
    hex=Argon 配 mode=8 回报「4 Argon」、hex=3.8Flash 配 mode=8 也回报「4 Argon」（mode 决定、
    hex 被忽略）。issue #35 给的 hex 没错，但只填 hex 不填对 mode 会落到 3.8 Flash。
  - `-thinking`：mode=8 + `inner[80]=2`（上游把这档显示成 `High`）实测回报「4 Argon High」，
    硬题下带 985 字符思考链，走既有 `[4][0][37][0][0]` 抽取路径，无需改代码即映射成
    `reasoning_content`；同次对照 3.1 Pro 也回报「3.1 Pro High」（扩展思考后缀上游统一改叫
    `High`，仅显示名变、抽取不变）。

## 4.21.0

### 新增

- **临时对话 `temporary_chat`（issue #34）**。开启后发请求塞 `inner[45]=1`，走 Gemini 网页端
  原生「临时对话」：会话压根不进账号的会话列表、不用于模型训练，比 #19 的「自动删会话」
  （`auto_delete_conversation`）更干净——根本不建、不用删，顺带省掉那次 `GzXR5e` 删除请求。
  只对登录号有意义（匿名本就不落账号）；与「服务端多轮续接」互斥，`multi_turn` 开着时不生效
  （临时对话不留列表，多轮要靠服务端留会话）。面板「设置」可开关，默认关。
  - 判据：实测坐实 `inner[45]=1` 就是这个开关——登录号发两条、单一变量，不带它的进会话列表
    （rpc MaZiqc），带 `inner[45]=1` 的不进（控制臂在、实验臂消失）。参考实现里一起设的
    `inner[41]=[1]` 是噪音，我们默认本就发 `[1]`。

## 4.20.2

### 修复

- **bl 自动跟随适配上游服务改名**。2026-10 上游把 bl 服务名从 `assistant-bard-web-server`
  改成 `gemini-web-uiserver`（当前 `boq_gemini-web-uiserver_20261007.01_p0`）。校验正则原来
  把服务名钉死，改名后自动跟随会把抓到的新值当"形状不对"拒掉、永远回退到配置里那个旧 bl。
  放宽成只校验 `boq_<服务名>_<日期>.<版本>_p<数字>` 的总体形状，服务名随它改，兜底值也更到
  当前。新旧两个 bl 实测都仍可用（端点路径没变），所以不影响在用的部署，只是让自动跟随恢复正常。

## 4.20.1

### 修复

- **RPH 补上「0=不限」的显示，跟并发 / RPM 对齐**（issue #32 #33）。并发和 RPM 都做了
  0=不限（设置页 hint 写了、概览「距离封禁红线」的用量后面显示 ∞），RPH 两处都漏了——
  hint 没写、概览 note 行没列 RPH，设成 0 时看不出是不限。补齐。纯显示，后端三者本就一致。

## 4.20.0

### 新增

- **Cookie 池失效账号标红**（issue #18）。账号鉴权在失败（`fail_count>0`，即 401/403）时，
  面板状态列标红「疑似失效」、整行红底加左红条，顶部汇总「N 疑似失效」，一眼看出哪些该用
  Firefox 重新导出。手动「检测」发现失效会立刻转红，检测通过或成功使用后自动转回正常。
  （#18 里另提的内嵌 mini 浏览器不做，跟单二进制设计冲突。）

## 4.19.0

### 新增

- **Cookie 自动续命**（issue #6，合并 @s1oz 的 #25）。以前每 10 分钟的 `RotateCookies` 保活走
  浏览器 iframe 那条 `[658, session_id]`，只刷 `SIDCC` / `*PSIDCC`，**换不了** `__Secure-1PSIDTS`
  ——那才是约 30 分钟过期的短命票，所以登录号看着半小时就死、保活按钮也救不回来。现在先用哨兵
  payload `[000,"-0000000000000000000"]`（只带 `__Secure-1PSID` + `__Secure-1PSIDTS` 两项子集，
  多带会 401）换发一张新 `*PSIDTS`，再跑原来的 SIDCC 保活；导入后 15 秒先刷一次、同号 60 秒内
  不重复打（避免 429）。
- 实测（纯 HTTP、全程无浏览器）：不刷的静态号 20-30 分钟就死，开哨兵连续续命 3 小时不掉。
  **Firefox 导出的 cookie 可以一直续**；Chrome 新版的设备绑定会话（DBSC）换发会 401，反复 401
  就改用 Firefox 重新登录再导出。

## 4.18.0

### 新增

- **匿名优先开关 `anon_first`**（issue #20）。默认关。开启后不需要登录态能力的请求
  （纯文本、非思考、无工具、不带图）走匿名、不占用 cookie 账号，最大化省账号额度；
  用到 3.1 Pro / 3.8 Flash / 扩展思考 / 生图·音乐·视频·画布 / 传文件这些才挑号。
  在设置页勾选。

### 修复

- **cookie 挑号并发可能选中同一账号**。挑号是「SELECT 最久未用的号 + UPDATE 标记它
  刚用过」两步，之前没串起来：并发请求会 SELECT 到同一个号、各自 UPDATE，同一瞬间
  双双用它，轮转失效。加锁把这两步锁成原子。

## 4.17.0

### 新增

- **面板设置页加「服务端多轮续接」(`multi_turn`) 开关**（issue #27）。这个运行时开关一直存在，
  但之前只能靠手写 `config.json` 开——面板上没有、也不读环境变量，docker/群晖这类部署尤其别扭。
  现在设置页直接勾。开启后同一串连续对话复用同一个 gemini 网页会话（按历史前缀认续接，命中只发
  最新一句、历史留服务端），不再每发一条就新开一个会话。

### 修复

- **修 `multi_turn` 在面板点「保存并生效」后被静默重置成 `false`**。它是唯一没列进面板配置表单的
  运行时字段，而保存走的是整体反序列化，表单没带的字段会被解成零值——所以只要在面板保存过一次，
  `config.json` 里设的 `multi_turn` 也会被冲掉。列进表单一并修掉。

## 4.16.0

### 新增

- **`gemini-3.8-flash`（+ `-thinking`）**（issue #26）。Google 把原 3.7 Flash 那个 hex
  （`56fdd199312815e2`）原地升成了 3.8——同 hex，服务端显示名从 `"3.7 Flash"` 变 `"3.8 Flash"`
  （付费号 HAR 响应帧确认）。**付费 Gemini 账号专属**（不是灰度）：免费号仍降级成 3.5 Flash-Lite。
  `gemini-3.7-flash` / `gemini-3.7-flash-thinking` 保留为别名（同 hex），老客户端不受影响。
## 4.15.0

### 新增

- **`/v1/videos` 端点**（issue #24）。OpenAI(Sora) 形状的异步视频生成：`POST /v1/videos`
  {model, prompt} 建任务、立即返回 `{id, status}`；`GET /v1/videos/{id}` 轮询状态；
  `GET /v1/videos/{id}/content` 完成后下 MP4。底层复用 `gemini-video` 那条生成链（要登录态 Pro 号）。
  视频要几十秒到几分钟，异步比 chat/completions 阻塞式更合适。原来 `/v1/chat/completions` +
  `model=gemini-video`（返回 base64 data URL）仍保留可用。

## 4.14.0

### 新增

- **MySQL / PostgreSQL 支持**（issue #22）。设 `SQL_DSN` 环境变量即可，不设仍默认 SQLite、无需改动。
  `SQL_DSN=mysql://user:pass@host:3306/db` 或 `postgres://user:pass@host:5432/db?sslmode=disable`。
  建表自动完成，三种库共用一套 schema；方言差异（`?`/`$N` 占位符、upsert、自增主键、TEXT 键列、
  `IFNULL`/`COALESCE`）全收敛在 `dbdialect.go`，业务层 ~70 条查询不动。用真 mysql8 + pg16 各跑通验证。

### 修复

- SSE 响应补 `X-Accel-Buffering: no`，避免流式经 nginx 一类反代被整体缓冲成一次性下发
  （客户端直连本就是流式，仅「自己在前面架了反代」的部署需要）。注：issue #21 里 Dify 的
  一次性输出不是这个原因——实测经 Dify 的 squid(ssrf_proxy) 是流式透传的，那问题在 Dify 侧。

## 4.13.0

### 新增

- **读视频**。客户端在 content 里传 `video_url` / `input_video`（data URL）即可让模型分析
  视频内容，跟读图同一条上传路径（文件元组类型位 2=视频）。要 cookie（匿名引用被上游拒）。
  实测传红→绿→蓝测试片、问依次哪三色，模型答「红、绿、蓝」——真逐帧看了。
- **生视频**（`gemini-video`）。`inner[49]=11` 提交异步任务，轮询 hNvQHb 拿
  `contribution.usercontent.google.com` 下载链，取回 MP4（base64 data URL）。实测「日落
  海浪」出真 10 秒 720p H.264+AAC 视频。**要 Pro/付费号**（自报 3.7 Flash）；免费号被
  Google 视频内容政策拒时会明确报错。生成要几十秒到几分钟，客户端记得配长超时。
- **自动删会话**（issue #19，配置 `auto_delete_conversation`，默认关）。出完结果自动删掉
  gemini.google.com 上留下的这条会话（rpc GzXR5e），免得账号里堆一堆。只登录态生效，
  异步 best-effort 不影响响应。

## 4.12.0

### 修复

- **agentic 客户端的工具循环收敛**（承接 #15）。Codex 这类客户端的命令成功结果是一段
  带「Process exited with code 0 / Output:（空）」的包装文本；写文件、设值这类命令没有
  stdout，弱模型（尤其匿名 3.6 Flash）把「无输出」当成「没干成」，于是换个写法一遍遍重试
  ——实测「写 hello 到 a.txt」一个任务试了 26 种命令、90 秒不收敛（文件其实第一次就写对了）。
  现在把工具结果压成一行清爽的成功/失败信号（✅ exit 0 并说明无输出是正常的、别重跑；
  ❌ exit N），并在指令里加终止条款（看到成功就停、别重试同一件事）。实测同一任务从
  26-27 轮降到 2-4 轮、且正常给出最终答复。只加终止条款不配清爽信号无效，两者要一起。

## 4.11.0

### 修复

- **带 tools 的请求「已读乱回」**（issue #15）。agentic 客户端（Codex 等）发来的请求，中间
  夹着几十 KB 客户端自带的开发者提示，里面写着「emit function calls to run terminal
  commands」这类原生工具框架措辞，把我们放在最顶部的 ```tool_call``` 格式指令冲没——模型
  于是答「我没有工具 / 无法访问文件系统」或答非所问。现在 `buildPrompt` 在所有消息之后
  （紧挨用户问题）再锚一次工具格式（含一个行为化示例，明确唯一执行通道是 ```tool_call```、
  不许写 ```powershell 代码块给用户看、一次只发一个），并放宽围栏正则以容错模型吐的 inline
  变体（无换行）。实测 Codex 真实客户端下工具正常调用；有 tools 时普通对话不误触发。
- **纯代码产物响应不再返空导致 502**。问数学 / 算式时模型直接跑代码、整条回复只有代码执行
  产物，清洗掉 `?code_reference/stdout` 标记后为空，会被当「无内容帧」报 502。现在清洗后为空
  时保留代码和结果、当普通代码块返回。

## 4.10.0

### 新增

- **`gemini-canvas`（画布）**。生成 immersive 交互 HTML 文档。跟生图/音乐不同，产物是
  HTML、**内联在响应里**（一个 ```html 代码块），不用另外下载。要 cookie，没配时不暴露。
  实测返回完整的 `<!DOCTYPE html>…</html>` 交互网页（含脚本），客户端拿到后可提取渲染。

## 4.9.0

### 新增

- **管理面板中英切换**（issue #13）。顶栏加了个语言按钮，默认中文，点一下切英文
  （记在 localStorage）。约 190 条词条覆盖导航、KPI、表头、按钮、下拉、状态徽章、
  运行时配置字段与提示、错误分类、连通性诊断、弹窗、部署表。带数字变量的插值句
  （如"还能再打约 N 次"）保持中文。

## 4.8.0

### 修复

- **生图取原图**（issue #14）。plain gg-dl 链默认下来是 ~500px（512×279）的缩略图；
  在链尾加 `=s0` 取原始尺寸后拿到全分辨率（实测 1408×768）。格式仍是 PNG。
- **媒体模型不再被多轮路径吞掉产物**。4.5.0 起把多轮 gate 放宽到带 tools 的请求时，
  把媒体模型（生图/音乐）也放进了多轮路径，而多轮只处理文本——于是开了 `multi_turn`
  再打 `gemini-image` / `gemini-music` 只回一句占位文本、没有图/乐。现在媒体模型始终
  走带产物取回的那条路，跟 `multi_turn` 开关无关。

## 4.7.0

### 新增

- **`gemini-3.7-flash`（含 `-thinking` 版）**。Gemini 网页端按账号灰度放出 3.7 Flash，
  接进来。要配 cookie，且**账号得已灰度到 3.7**，否则降级成 3.5 Flash-Lite（跟 3.1 Pro
  一样，没 cookie / 没灰度就不给假成功）。

  hex 用 3.7 条目的主 hex `56fdd199312815e2`（两个独立已灰度账号的 otAQ7b 清单里都是它、
  有 3.7 号的用户实测发它回报 "3.7 Flash"）。没用 compat 列表里的 `797f3d0293f288ad`——
  那是「当前 Flash」泛指针，老批次号发它拿到的是 3.6，会拿 3.6 冒充 3.7。

## 4.6.0

### 修复

- **流式 `tool_calls` 补 `index` 字段**（issue #10）。流式 delta 里的每个 tool_call 少了
  `index`，OpenAI 流式规范要求客户端靠它把分片的 tool_call 拼起来；漏了导致部分客户端
  拼不起来。现在按顺序给每个补上。

## 4.5.0

### 修复

- **`/v1/responses` 流式补全 item 生命周期事件**。以前只发 `response.created` 就直接推
  `output_text.delta`，漏了先用 `response.output_item.added` + `content_part.added` 声明
  item。严格的 Responses 客户端（Codex、zcode 等）收到不合规的事件序列会中途报错
  （"OutputTextDelta without active item" / "Turn execution failed"），而 HTTP 请求本身
  返回 200、chat 模式不受影响，所以面板看着正常、很难定位。现在补齐了 message 和
  function_call 两种 item 的 added → content_part → done 完整生命周期。

### 新增

- **可选多轮（`multi_turn`，默认关）**。开启后走 Gemini 原生 conversation_id 服务端续接：
  客户端每轮重发全历史，服务端按"除最后一条外的历史"做指纹识别续接，命中就只发最后一句
  新消息、历史留 Google 服务端，绕开单请求约 13 万字节的墙。登录 / 匿名都可用（匿名首轮
  就地 GET /app 拿 session cookie 当会话载体，不需要账号）。带 tools 的 agentic 客户端
  也走这条。

  实测：两轮各 110KB、全量重发会撞字节墙报 400 的场景，续接只发新消息 → 200，长会话
  不再撞墙。注意多轮**不放大模型的上下文窗口**——超出窗口的早期内容仍会被挤出（滑动窗口
  留最近），它解决的是"长对话不撞单请求墙 + 保住最近上下文"，不是"喂超长文档"。

## 4.4.0

### 新增

- **生图 / 音乐**。两个新模型 `gemini-image`（Nano Banana）和 `gemini-music`
  （Lyria，约 30 秒），走 `/v1/chat/completions`。产物字节以 **base64 data URL** 直接
  塞进返回的 `content`（图片 `![]`、音频 `[]`），不转外链——外链要 cookie 才下得到，
  客户端拿不到。都要登录态，没配 cookie 时不进 `/v1/models`。

  产物取回卡了很久的下载 403，根因三条（抓包 + 实测确认）：下载 host 只认 `.google.com`
  域那 18 项 cookie（整串塞过去连 accounts 主机专属那几项一起发就 403）；图片链跨域
  302，客户端默认不把 Cookie 带到新域（手动跟随、每跳重发解决）；图片响应给的是
  `gg-dl` plain 链、GET 只回 text/plain 指针，真图要改成 `rd-gg-dl` 前缀。

  base64 不计进 output token——一张图上百万字符，按它计费等于让用户为二进制买单。

  实测：`gemini-image` → 512×279 PNG（106KB，可解码）；`gemini-music` → 744KB 合法 MP3。

## 4.3.0

### 新增

- **MCP server（web_search）**。除了 OpenAI 接口，同一个进程、同一个端口现在还挂了一个
  MCP server 在 `/mcp` 上，把 Gemini 网页端的联网搜索暴露成一个 `web_search` 工具，
  让 Claude Desktop / Claude Code / Cursor 这类 MCP 客户端「用 Gemini 去搜网」，
  返回合成答案 + 来源链接。

  传输走 HTTP（Streamable HTTP），部署成服务器后远程客户端连 URL 就能用，复用后端的
  账号池 / 代理池 / 限流；匿名即可搜，不必挂 cookie。用同一把 API key 鉴权
  （`Authorization: Bearer <key>`）。手写 JSON-RPC 2.0，不引第三方 SDK。

  客户端配置见 README 的「MCP」一节。`web_search(query)` 返回答案，末尾附 `Sources:`
  来源清单。

- **解析联网搜索的来源**。以前只返回答案文本，把 grounding 来源丢了；现在从响应帧里
  抠出每条来源的 url / 标题 / 摘要，去掉 URL 尾部的 `#:~:text=` 片段锚。当前用在 MCP
  的 `web_search` 上，OpenAI 接口的响应不受影响。

## 4.2.0

### 新增

- **扩展思考：三个模型都能开**。新增 `gemini-3.6-flash-thinking` /
  `gemini-3.5-flash-lite-thinking` / `gemini-3.1-pro-thinking`，服务端回报的模型名
  带 `Extended`，思考链实测 2467 / 1059 / 583 字符（对应普通版 0 / 0 / 268）。
  跟 3.1 Pro 一样只在挂了 cookie 时暴露 —— 匿名请求带上这个开关会被服务端静默忽略
  （用完整 header 复测过，不是我们发漏了）。

  它是网页 UI 上「扩展思考」那个开关，跟模型正交，不是三个额外的模型。

  **开关在模型 header 里，不在 payload。** 我们原来只发 5 个元素的最小形式
  `[1,null,null,null,"<hex>"]`，浏览器发的是 18 个元素，下标 14 = 模型 MODE、
  下标 15 = 思考位。只填 payload 里的 `inner[80]=2` 实测三个模型思考链全是 0 字符，
  补上 header 才生效 —— 跟模型选择本身「header 压过 inner[79]」是同一个规律。

  配套：`inner` 从 80 槽扩到 97 槽（浏览器就是 97-98 槽，`inner[80]` 在 80 长度的
  数组里连位置都没有）；补发 `x-goog-ext-525005358-jspb` 以及固定值的
  `x-goog-ext-73010989-jspb` / `-73010990-jspb`；补 `inner[91]` / `inner[96]`。
  补完之后跟浏览器逐槽比对只差 `[3,4]` —— botguard token 和它配对的 nonce，
  那两个服务端不认我们算的，是故意不发的。

### 修复

- **死号自动停用**：连续 3 次鉴权失败（只有 401/403 算）自动改成 disabled。以前
  `fail_count` 只累加不处理，而挑号是 `ORDER BY fail_count ASC` —— 坏号排在最后，
  但池子里只剩坏号时照样会被选中，于是每个请求都要先为它付一次 XSRF 往返才轮到
  报错。停用不删除：cookie 是用户导入的数据，判断可能出错，留着让用户自己决定。
- **刷新 cookie 前校验身份**：合并 Set-Cookie 后如果 `SAPISID` 或 `__Secure-1PSID`
  变了就整个丢弃不写。不校验的话，上游若在响应里换掉整套会话，A 号的凭据会被静默
  写进 B 号那一行 —— 面板上显示的还是原标签，实际发出去的是别人的会话。
- **cookie 失效前先救一次**：取不到 XSRF token 时先强制轮转一次再重取，救不回来才
  换下一个账号。以前直接换号，等于放弃一个可能只是 cookie 陈旧的号。

## 4.1.1

### 修复

- **面板反代到子路径下打不开**（比如 `example.com/gemini/admin`）。`index.html` 里
  30 处地址都是绝对的，浏览器按站点根解析，全落到 `example.com/admin/api/…`，前缀
  丢了。现在改成相对地址。

  顺带说清一个坑：**光改成相对地址不够**。相对地址是按文档 URL 的**目录**解析的，
  而 `/admin` 和 `/admin/` 的目录差一层——`api/stats` 在 `/gemini/admin/` 下解析成
  `/gemini/admin/api/stats`（对），在 `/gemini/admin` 下解析成 `/gemini/api/stats`
  （错）。所以服务端会把 `/admin` 301 到 `admin/`，把文档 URL 统一到带斜杠的形式。
  Location 用的是**相对值**——写成 `/admin/` 的话浏览器会跳到站点根，前缀又丢了。

  反代不需要任何额外配置，把 `/前缀/` 转发到本服务的 `/` 即可。

## 4.1.0

### ⚠️ 破坏性变更

- **代理和 cookie 各自只剩一个入口**：代理只认「代理池」页面，cookie 只认
  「Cookie 池」页面。「设置」页的「静态代理」输入框、cookie 卡片的单 cookie 输入
  和 `/admin/api/cookie` 端点都已移除。

  为什么不是"多一个简单选项"而是必须删：这两条单例路径走的都是"ID=0"那条分支，
  于是跟直连共用同一个限流 slot、健康度回写函数开头就 `id<=0 return` 直接跳过。
  结果是 fail_count 恒为 0、last_ok_at 恒为空、没有轮转、没有熔断冷却，面板上还
  看不出流量到底走了代理还是直连（实测：迁移前走静态代理的请求在 requests 表里
  记的是 `proxy_id=0`，跟真直连无法区分）。池子里放一个，处处严格更好。

  **升级时自动迁移，且不动你原来的值**：kv 里存的静态代理和单 cookie 会在首次
  启动时搬进对应的池子，原值原样留着（所以回滚到 4.0.0 依然可用）。迁移只在
  **入池成功后**才记"已迁移"，失败就留到下次启动重试 —— 4.0.0 对静态代理字段
  零校验，存的可能是缺 scheme 的 `1.2.3.4:8080`，先清值再入池会让它凭空消失。

- **`--proxy` / `--cookie-file` 改成声明式跟随**：值变了替换池子里对应的那一条，
  而不是再加一条。值没变时完全不碰池子，你在面板上的增删改停用都以面板为准。
  轮换 `cookie.txt` 的部署尤其要注意这个变化 —— 按值去重的话会一次次往池子里堆
  死 cookie，而它们仍然 enabled、仍然参与轮转。

- **`--proxy` / `--cookie-file` / `config.json` 降级成播种参数**。它们不再是"第二套
  配置"，只在启动时把值导入池子（按 URL / cookie 内容去重），之后一律以池子为准。
  改了重启即生效。原来 `--proxy` 的语义是"代理池为空时的兜底"，而且**一旦你在面板
  保存过一次设置，kv 里就有了完整记录，`--proxy` 就永远不再生效**——改 compose 会
  发现没用。现在没有这个坑了。

### 新增

- **超长请求不再让上游吃掉你刚问的那句**。上游单请求约 **13 万 UTF-8 字节**封顶，
  超了**从尾部静默截断**且不报错；而我们按顺序拼 prompt、最新消息在末尾 ——
  被截掉的正好是用户刚问的话，模型只看到前面的系统前言，回一句通用开场白，
  既不答题也不调工具。表现看着像"模型变笨"或"工具支持不好"。

  现在分两种情况：

  - **挂了 cookie**：超长的对话自动转成 `message.txt` 附件发上去，请求体里只剩
    一句短指令，那堵墙就绕过去了。**但附件也有上限**——模型能看到的内容合计
    约 16 万字节，超出部分传上去了但读不到。所以这条路把可用长度从 13 万提到
    约 16 万，是有限的改善，真正的长对话仍需客户端自己压缩。
    （上传失败时**不静默退回内联**：那样上游会截掉最新提问，客户端拿到一个
    答非所问的 200 却看不出问题，宁可明确报错。）
  - **没挂 cookie**：直接返回 400 + `context_length_exceeded`，错误信息里提示
    导入 cookie 可以拿到更长的上限。匿名态能把文件传上去，但在对话里引用会被
    服务端拒绝，所以匿名没有别的办法。

  **不自己丢历史**：那还是静默丢数据，只是换了个地方丢，客户端以为整段都发出去了、
  模型却忘了东西。`context_length_exceeded` 是 OpenAI 兼容客户端认得的信号，
  agentic 客户端收到会自己压缩上下文再试，比我们盲丢几段聪明得多。

  上限 `max_prompt_bytes` 默认 128000，可在面板改，0 = 关掉检查。
  **单位是 UTF-8 字节不是 token**：实测上游的墙按字节走，跟语言无关 —— 中英文
  对齐到同一字节数各打 3 次，约 129,950 字节各 3/3 通过、135,990 字节各 1/3，
  而同一批请求的 token 数差 1.9 倍。按 token 设阈值的话，同一个数字对英文偏松、
  对中文会卡在真实容量的三分之一左右。

- **读图（挂 cookie 时）**：`/v1/chat/completions` 的 `image_url` 和 `/v1/responses`
  的 `input_image` 现在会真的传给模型。支持 `data:` URL 和 http(s) 链接（后者下载
  下来再传——直接把链接给上游是不行的，它只认自己存储里的附件），单张 12MB 封顶。
  远程图走跟对话同一个出口，不然等于多暴露一个 IP。匿名态不支持，理由同上。

- **Cookie 自动续期**。上游几乎每个响应都会用 `Set-Cookie` 刷新 `SIDCC` /
  `__Secure-1PSIDCC` / `__Secure-3PSIDCC`，浏览器收下就一直是活的；我们以前只发不收，
  我们以前只发不收，存的那份就一直是导入时的旧值。现在每次请求都把刷新的项合并
  回账号，跟浏览器行为一致。

  **但这没能延长账号寿命**：同一来源的 cookie，带续期+保活的活了 86 分钟，两者都
  没有的活了 114 分钟（n=3，且都是跟真实浏览器共用同一个会话，很可能是两边各自
  轮转 SIDCC 撞在一起）。所以这条只声明"跟浏览器行为一致"，不声明"号能活更久"
  —— 账号到底为什么一两小时就死，还没查清。

- **会话保活**。浏览器每 10 分钟往 `accounts.google.com/RotateCookies` 打一次，
  间隔由服务端在页面里指定（响应体 `[["identity.hfcr",600],…]` 的 600 秒）。
  这个调用**也会**返回 Set-Cookie，刷的是跟上一条同一组三项（两份抓包 12 次里 9
  次、15 次里 14 次），所以同样要合并回账号。整份抓包里没有任何响应重设过
  `__Secure-1PSIDTS`。失败**不计入 cookie 健康度**：打的是
  `accounts.google.com`，跟对话能不能用是两码事，网络抖一下就把号标坏会让它在
  挑号时沉底，反而伤可用性。

- **Cookie 池加「检测」按钮**，点一下就知道这个号还能不能用，不用发一次真实对话去试。
  区分"登录态有效"和"过期/无效"——后者上游并不拒绝，只是把你当匿名，光看请求成功
  是分不出来的。

- **导入 Cookie 弹窗改成两种填法**，默认「整串粘贴」：直接把浏览器复制的
  `name=value; name=value; …` 贴进来即可，这也最接近真实浏览器发出去的形态。
  想逐项填的切到另一个 tab。

- **cookie 失效时换下一个账号**，不再让整个请求陪葬。以前挑中的号一坏，这次请求
  就直接失败，池子里其它好号完全没机会——池子越大反而越容易踩雷。

- **每个 cookie 账号粘住自己的出口**。以前 cookie 池和代理池各自独立轮转，同一个
  Google 账号会从几十个不同 IP 发出请求，这在 Google 眼里是账号共享的典型特征。
  现在账号首次用到哪个出口就绑定下来，之后一直走它，出口不可用了才换。

- **请求记录带上用了哪个 cookie 账号**（失败的记录也带），面板上直接看得到是哪个号
  在出问题，不用再靠时间去猜。没挂 cookie 的显示「匿名」。

- **真流式补齐最后两条路**：`/v1/responses` 现在推 `response.output_text.delta`，
  带 `tools` 的 `/v1/chat/completions` 也边出边发。以前这两条都是收完再发，因为
  ```` ```tool_call ```` 围栏要完整文本才能解析。现在正文过一道增量闸门，只放行
  **确定不在围栏里**的部分——尾巴上压着半个开围栏（`` `` `` 或 `` ```tool_c ``）
  也要扣住等下一帧，先发出去再发现是围栏就晚了。实测流式与非流式结果逐字相同。
- **代理熔断改冷却制**：连续失败 5 次熔断后默认歇 120 分钟自动放回池子，时长可在
  「设置」页改，0 = 退回旧的永久除名。120 这个数照实测来的——被 Google 拦掉的出口
  106-121 分钟自动恢复。以前熔断即永久除名，也就永远等不到一次成功把计数清零，
  只能手动重置。
- **两个降级开关，默认都关**（保持旧行为，打开是明确选择）：
  - `fallback_direct`：代理池一个出口都用不上时退回直连。关着返回 429，本机 IP
    不会暴露给上游；开了会写日志说明这次走了直连。
  - `fallback_anon`：cookie 失效时降级匿名继续跑。关着直接报错——cookie 失效后
    上游并不拒绝，只是把你当匿名用户，`3.1 Pro` 被静默降级成 `3.5 Flash-Lite`、
    思考链消失，客户端完全看不出来，所以默认宁可明确失败。
- **`bl` 版本号自动跟随上游**：每 6 小时从 `/app` 页面抓一次，形状对不上或抓不到
  就继续用配置里钉的值。可在「设置」页关掉。

### 修复

- **容器起不来，报 `unable to open database file (14)`**。镜像以 nonroot(uid 65532)
  运行，而 bind mount 会用宿主目录的属主盖掉镜像里 `/data` 的属主；宿主上目录不
  存在时 Docker 自动建、属主是 root，于是写不进去。compose 默认改成具名卷，
  bind mount 保留为注释并写明要先 `sudo chown -R 65532:65532 ./data`。报错信息也
  改成把当前 uid、目录和两种解法一起打出来 —— 14 是 SQLITE_CANTOPEN，光看字面
  没人会想到是权限。

- **设了 `HTTP_PROXY` / `ALL_PROXY` 却没生效且毫无提示**。本程序有意不读这些环境
  变量（宿主机上随手一个 export 会悄悄改变出口 IP，而面板仍显示直连），但"不读"
  和"不吭声"是两回事。现在启动时检测到它们、且代理池为空，会打一行说明。

- **偶发绕过代理走直连**。`loadProxies` 的 `Scan` 出错走 `continue`、`rows.Err()`
  根本不查，遍历中断被当成正常读完，于是代理列表被半截结果甚至空列表覆盖；而
  「有没有配代理池」正是拿这个列表长度判断的，一空就退回直连，把部署者的真实 IP
  暴露给上游，日志上只是几条普通请求。触发条件是每个请求结束都全表重读一次代理表，
  和自己刚发出的 UPDATE 在 WAL 上撞 SQLITE_BUSY。现在读失败保留上一次的池子，
  且结果回写只改内存里那一条，不再整表重读。
- **空响应不重试**。上游偶尔返回 HTTP 200 但一个内容帧都没有（瞬时拒绝），旧代码
  只在非 200 或网络错误时重试，于是一次可自愈的抖动直接变成客户端可见的 502。
  判据是**有没有内容帧**，不能用 `BardErrorInfo`——正常响应的结束帧里也带错误码。
- **`inner[41]` 跟浏览器不一致**：我们发 `[2]`，浏览器三种场景抓包全是 `[1]`。
  这个值是早期抄来的，协议层已被证伪。

### 文档更正

- **「放慢节奏没用」是错的**。旧判据是住宅出口上突发档 103-177 与慢速档 81-166
  几乎完全重叠。观察没错，归因错了——住宅出口跑久了自己退化（8 个预筛干净的出口
  跑慢节奏，6 个中途失败率超 40%），退化的方差盖过了节奏。换静态 IP 排除这个混淆项
  后：同一个 IP 突发打在 **188 次**被拦，改成 **10 次/分钟连打 800 次、跨 110 分钟
  一次没被拦**。所以 `per_ip_rph=80` 是突发档的保守下沿，按低速率跑可以调高很多。
- **被拦后的恢复时长**从「未测」补成实测 **106-121 分钟**。
- 面板和代码注释里残留的「约 85 次」全部换成实测区间。

## 4.0.0

### ⚠️ 破坏性变更

- **移除 5 个旧模型别名**：`gemini-3.5-flash`、`gemini-3.5-flash-thinking`、
  `gemini-3.5-flash-thinking-lite`、`gemini-auto`、`gemini-flash-lite` 传了会返回
  **400**。它们在服务端没有对应条目，实际全都落到同一个后端，留着只会让人以为有
  五种模型可选。现在只暴露服务端清单里真实存在的三个：`gemini-3.6-flash`、
  `gemini-3.5-flash-lite`、`gemini-3.1-pro`。
  **升级前请检查客户端配的模型名。**

数据库无需迁移，建表语句都是 `IF NOT EXISTS`，老库直接可用。

### 新增

- **Cookie 池**：可导入多个 Google 登录态账号，请求按最久未用优先自动轮转，池空
  才回落到「设置」页的单 cookie。列表只显示脱敏摘要（cookie 数量 / 关键项是否齐全 /
  SAPISID 末 4 位 / 失败次数），完整 cookie 不出网。
- **思考链（`reasoning_content`）**：`gemini-3.1-pro` 每次回答前的推理过程现在会
  暴露出来。非流式放 `message.reasoning_content`，流式按 `delta.reasoning_content`
  推，且思考块全部推完才开始推正文（跟上游顺序一致）。token 单列在
  `usage.reasoning_tokens`，**不计入 `completion_tokens`**——客户端默认折叠不展示，
  算进去等于让用户为看不见的输出买单。
- **管理面板改版**：改用 Gemini 设计语言的亮色主题，列表定高撑满视口 + 分页，
  错误按「该怎么办」分类，首屏主角换成「距离封禁红线」。
- **多架构容器镜像**：push 到 main 或打 tag 时自动构建并推送到 ghcr。

### 修复

- **配了有效 cookie 会导致所有请求 400**。带 cookie 的请求必须额外携带 XSRF token
  （表单字段 `at`），我们只发了 `f.req`。匿名请求不要求这个字段，所以这个缺陷长期
  没暴露——只要挂上**有效** cookie，cookie 功能就是 100% 不可用；而挂一个**过期**
  cookie 反而"正常"（被当匿名处理），正好把问题盖住了。现在会自动从 Gemini 页面取
  token、按 cookie 缓存、过期自动重取。
- **Cookie 池的健康度从来没被回写过**。`markAccountResult` 是死代码，`fail_count`
  恒为 0、`last_ok_at` 恒为空，而面板把这两列显示出来了——等于给运维看一份「永远
  全部健康」的假报表。现在请求结束会回写，且**只把 401/403 算作 cookie 的错**：
  网络错误、代理失败、被 Google 拦（302）一律不计，否则住宅代理的高失败率会让
  这个数字变成代理噪音，好 cookie 反而被记成失败最多的那个。
- 管理面板若干显示缺陷：趋势图无限变高、登录卡被拉满高、按钮溢出卡片、点击当前
  页会整页重渲染。
- 设置页从 2234px 压到 1075px：12 个配置项按语义分成四组、组内自适应多列。

### 文档更正（都是被实测推翻的旧结论）

- **`gemini-3.1-pro` 配了有效 cookie 是真能用的**。旧文档写「免费号即使登录也只
  拿到 3.6 Flash」——那个观察是在缺 XSRF token 的条件下得到的，当时带 cookie 的
  请求根本发不出去。补齐后连打 6 次全部回报 `3.1 Pro`，且每次都带思考链。
- **单 IP 上限**从「约 85 次」改成实测区间 **80–180 次**，并写清它主要由**连接
  策略和出口质量**决定，不由请求快慢决定：同样并发 10，复用连接池能打到 172/177，
  每次新建连接只有 106/109。
- **走代理时 Google 看到的是我们自己的 TLS 指纹**，不是出口节点的（JA3 实测：
  stdlib 直连与过代理同指纹，同一代理下换 tls-client 则不同）。代码注释原来写反了。
  但实测这不影响封禁阈值，所以没有因此改实现。

## 3.0.0

单二进制 OpenAI 兼容反代 + 中文管理面板。
