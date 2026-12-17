> 所属总纲：[AGENTS.md](../../AGENTS.md) | 范围：§8 前端工程与会话可靠性规范（§8.1–§8.16）

## 8. 前端工程与会话可靠性规范

> **文档分工与唯一定位说明**：
> 本节聚焦前端 Web 控制台与中心服务端的**工程可靠性架构、会话生命周期、并发锁纪律与长连接协议保障**（KeepAlive 状态保持、终端会话防抖与断线重连、双向维护握手信令、RPC Hub 锁纪律与并发安全等）。
> 涉及页面内边距留白、大数据表格 flex 布局、NSelect 空值处理、紧凑表单间距补偿、Markdown 外部渲染、输入卡交互机制、登录门户工程美学以及 UI 设计令牌（Design Tokens）等纯前端 UI/UX 与样式开发规范，**统一以 [DESIGN.md §9 前端页面布局与组件开发规范](./DESIGN.md) 为唯一权威事实源**，本文档不再冗余堆砌纯 CSS 样式类名与视觉细节。

### 8.1 页面留白与布局间距体系

路由页面的外层内边距由 `AppShell` 的 `.app-body` 统一施加，取值来自 `--page-padding`（桌面 16px / 窄屏 10px）。**页面组件自身严禁再设置外层 padding**，避免出现各页面留白不一致；页面内主卡片/面板内边距统一取 `--card-padding`。详细布局度量与间距体系详见 `DESIGN.md §9.2`。

### 8.2 大数据表格：整页高度自适应 + 表头分页固定

凡是承载**不定长数据列表**的表格（审计日志、进程清单、端口清单、系统账号、登录历史、会话记录、文件列表、容器/镜像列表、扫描结果、告警消息、用户、凭据、分组、命令拦截审计等），一律采用「整页填满视口 + 表头与分页固定 + 仅数据区滚动 + **必须分页**」的布局原则，严禁一次性渲染全量数据或让整页被无限撑高。

- **分页选型架构**：按数据特征严格二选一。数据量持续累加且后端支持分页的采用**服务端分页**（请求传 `offset` / `page_size`，响应 `total` 为未分页总数）；全量数据已在内存或带上限的采用**前端分页**（统一接入 `useTablePagination.ts`，基于 `rowCount` 自动执行页码收敛防空白）。
- **组件与类名规范**：统一使用 `NDataTable`（开启 `flex-height`，禁止用原生 `<NTable>` 承载不定长数据）；布局容器结构（`.page-flex-column`、`.table-flex-fill`、`.table-pagination-bar`）与详细样式实现严格遵循 `DESIGN.md §9.4`。
- **例外约束**：仅卡片内部天然有限的辅助性小表（如常用命令库、备份列表、批量执行的主机勾选框、告警规则清单等）允许使用固定 `:max-height` 限高且不分页，且**必须在代码注释中显式声明本例外**。

### 8.3 滚动容器约定

- **单一滚动源原则**：一个可滚动区域只允许存在一个激活的滚动条。页面外层把滚动职责交付给表格时，外层容器必须显式配置 `overflow: hidden`，杜绝内外双层滚动条嵌套出现。
- **长列表滚动优化**：所有滚动容器统一带有 `-webkit-overflow-scrolling: touch` 与 `overscroll-behavior: contain`。
- **页签内滚动容器高度约束**：页签内的自定义滚动容器**必须显式声明 `height: 100%` 并搭配 `min-height: 0`**（单独 `overflow-y: auto` 会导致高度无界塌陷或超出部分被静默截断）。
- 详细规范与样式实现详见 `DESIGN.md §9.7`。

### 8.3.1 NSelect 空值约定

- **绑定 NSelect `v-model:value` 的字段一律用 `null` 作为空值**（声明 `null as string | null`），**严禁使用 `''`（空字符串）**，避免触发 Naive UI 的 `fallbackOption` 导致占位符无法渲染的幽灵选中态。
- **唯一例外**：选项列表中真实存在 `value: ''` 条目时允许使用空字符串（如应用中心「高级：手动指定证书」中的「自动匹配（推荐）」）。
- 表单重置、清空及提交载荷过滤等规范详见 `DESIGN.md §9.8`。

### 8.4 页签工作区与 KeepAlive

顶部页签是工作区语义：切走再切回**不能丢状态**。终端会话、已填未提交的表单、翻到的页码、展开的树节点，都必须原样保留。

实现约定：

1. `AppShell` 的 `RouterView` 用 `KeepAlive` 包裹，`include` 直接从 `workspace.tabs` 的 `tab.path`（逐项经 `router.resolve(tab.path)`）与当前路由推导缓存键。对每个 `cacheKey`（如 `host-detail:<id>`），`AppShell` 创建并复用一个轻量稳定包装组件；包装组件名就是缓存键，按路由组件定义变化时才重建。这样同一页面组件的不同主机实例分别缓存，关闭单个页签只卸载对应实例（关闭主机 A 不影响主机 B），也不再依赖某个调用点记得传 `viewName` 才能缓存：

   ```vue
   <RouterView v-slot="{ Component, route: r }">
     <KeepAlive :include="keepAliveInclude">
       <component :is="wrapRouteComponent(Component, r)" v-if="Component" :key="cacheKeyOf(r)" />
     </KeepAlive>
   </RouterView>
   ```

   当前路由的缓存键也要并入 `include`：主机详情等页签可能在异步 `load()` 后注册，首屏渲染时尚未出现在 `workspace.tabs` 中。

2. 路由组件仍应使用 `defineOptions({ name: 'Xxx' })` 声明稳定组件名，路由表保留 `meta.viewName` 描述可缓存视图。包装组件使用缓存键作为稳定名字，`AppShell` 直接由解析后的路由元信息决定是否纳入缓存。

3. **缓存键要带路由参数**。同一个组件在不同参数下必须各自缓存，否则从主机 A 的详情切到主机 B，B 会复用 A 的实例并显示上一台主机的数据：

   ```ts
   function cacheKeyOf(r: CacheKeyRouteLike): string {
     const rawId = Array.isArray(r.params.id) ? r.params.id[0] : r.params.id
     return (rawId ? `${String(r.name)}:${rawId}` : String(r.name || r.path)).replace(/,/g, '_')
   }
   ```

4. **页签关闭即单独释放缓存**。`keepAliveInclude` 直接由页签路径解析得到缓存键，当前路由也临时纳入。页签一关，对应键从 `include` 与 `routeWrapperCache` 清除，`KeepAlive` 卸载该键对应实例并触发 `onUnmounted`；其它主机的缓存保持不变。不要另建缓存清单，两份状态会漂移。

5. **页内子页签要写进页签的 `path`**。主机详情的「文件管理 / 资源监控 / 在线终端」是 `?tab=` query，点顶部页签回来时走的是 `tab.path`；不带 query 就会退回默认子页签，正在用的终端随之被卸载。切换子页签时用 `openTab` 把带 query 的完整路径回写到页签上（见 `HostDetail.vue` 的 `rememberSubTab`）。

6. **动态参数页面必须冻结实例归属**。`HostDetail`、独立 `FileManager`、`Docker` 等多实例页面在 `setup` 阶段读取并冻结本实例 `ownHostId`，后续请求不得从不断变化的全局路由临时取主机 ID。所有依赖 `route.query` / `route.params` 的 watch、轮询与异步回调都要同时校验路由名和参数归属（例如 `route.name === 'host-detail' && route.params.id === ownHostId`），防止缓存实例响应其它页签的路由变化。HostDetail 的 `FileManagerPane`、`MetricsPane`、`SysInfoPane`、`FirewallPane`、`HostNetworkPane`、`TerminalPane`、Docker 和安全面板必须通过 props 接收 `hostId` / `hostname`；子面板严禁自行读取 `route.params.id` 或 `route.path`。异步回写页签标题、路径时使用 `workspace.updateTab`；它只更新仍存在的页签，不切换焦点，也不复活已关闭的页签。仅在页签不存在且实例仍匹配当前路由时，才允许以不激活方式 `openTab`。

7. **被缓存的组件不会卸载，副作用要按激活状态管理**：
   - 轮询、`setInterval`：`onDeactivated` 停、`onActivated` 起，并在恢复时立刻取一次数据，避免图表留空档。参考 `MetricsPane.vue`。
   - 依赖容器尺寸的组件（xterm、echarts）：隐藏时容器量到 0，`onActivated` 里 `nextTick` 后重新 `fit`/`resize`，终端还要把新尺寸同步给远端 PTY，否则回显错行。参考 `TerminalPane.vue`。
   - 长连接（WebSocket / PTY）**不要**在 `onDeactivated` 里断开，那正是页签要保住的东西。

### 8.5 终端会话的断线与重连

终端不是普通页面，它承载着一个真实运行的 shell。网络抖动、合盖休眠、切后台都不能让用户丢掉正在跑的进程。

服务端（`server/internal/ws/terminal.go`）：

1. **PTY 比 socket 活得久**。最后一个客户端离开时不立即发 `TermClose`，而是挂一个 `sessionGrace`（60 秒）定时器；期间有客户端按同一 `sid` 接回来就取消定时器，直接续上原 shell。这就是设计文档 A.3 承诺的「会话恢复」。

2. **重连不能重开 PTY**。`getOrCreateHub` 的第二个返回值表示「该会话已有活着的 PTY」，为真时必须跳过 `TermOpen`，否则会在原 shell 之上再开一个，用户看到的是被清空的终端。

3. **宽限期到期要彻底清理**：`TermClose` + `UnregisterSession(sid)` + 审计 `End`。少了 `UnregisterSession`，`sessionIdx` 会无限增长。**审计 `End` 不只在宽限期到期时调**：PTY 退出（Agent 发空输出、服务端广播 `ended` 帧）时即调 `End`——记录的终结不能等浏览器关 socket，标签页开着不关会把会话永远留在「0s 进行中」；`TermOpen` 下发失败时同样立即 `End`（PTY 从未启动）。`End` 必须幂等：多次调用只取首次落终态，后到的宽限期清理不得把 `EndedAt` 往后推、把时长撑大。**服务端启动时扫尾**：`sessions.json` 里仍 `Live` 的记录属于上一进程——PTY、hub 与宽限期定时器全在内存，重启后不可能还活着——加载时即按开始时间落 `End`、时长记 0，不编造结束时间。**记录在首次 WS 接入时创建，不在 REST 时创建**：`openTerminal` 只登记 `sessionIdx` 映射（连同操作人、主机名，供首次接入时归属），审计记录由 WS 入口的 `onStart` 在首次开 PTY 时调 `Start` 创建；`Start` 必须 create-if-absent，重连或第二位观众接入不得重置 `StartedAt`、不得复活一条已被 admin 删除的记录。WS 一次都没连上过的会话不留任何审计记录——这是「0s 进行中」幽灵行的根治。

4. **必须设读写超时**。浏览器每 25 秒发一次 ping，服务端 `SetReadDeadline(pongWait = 70s)`，任何客户端帧或 pong 都刷新它。没有这个，硬断线（拔网线、断电）要等 TCP keepalive 两小时才被发现，PTY 一直挂着占资源。写侧用 `SetWriteDeadline(10s)`，避免一个卡死的观众阻塞整个广播循环。

前端（`web/src/components/host/TerminalSession.vue`）：

5. **`onclose` 必须重连**，指数退避 1s→2s→4s→…→15s 上限；累计超过 60 秒（服务端宽限期）就放弃并提示用户新开标签——那时 PTY 已被回收，继续重试只会连到一个不存在的会话。

6. **重连复用同一个 xterm 实例**，只重建 WebSocket。重建终端等于清屏，用户会以为会话丢了。`term.onData` / `term.onResize` 只在 `start()` 里绑一次。

7. **区分「我们主动关」和「意外断开」**：组件卸载时先置 `closedByUs = true` 再 `ws.close()`，否则清理过程会触发一次无意义的重连。收到服务端 `ended` 帧同样要停止重连——那是 shell 真的退出了；同时主动 `ws.close()`，让服务端的宽限期计时启动、hub 得以清理，否则 socket 一直挂着、服务端永远等不到最后一个客户端离开。

8. 重连成功后要重新 `sendResize()`，把当前终端尺寸同步给远端 PTY。

9. **显式关闭走关闭终端会话接口（见 API.md「终端」），不要用它代替正常关标签**。该接口强制关闭一个活着的会话：审计 `End` + `ws.CloseSession`（停掉宽限期定时器、给已连接的浏览器发 `ended` 帧并关 socket）+ 给 Agent 发 `TermClose` + `UnregisterSession`；审计走 `auditMutation` 中间件，规则 `terminal_close`（high，目标 `session`）。只有会话操作人或 admin 能调，审计页 live 行上的「结束」按钮是唯一调用入口。正常关标签只关 WS、走宽限期——**绝不能在组件卸载时调 DELETE**，否则会把正在共享的观众一起踢掉；WS 从未连上过的会话没有审计记录，DELETE 只清 `sessionIdx` 映射、返回 `closed=false`。

### 8.6 维护握手与告警防抖规范

控制端重启升级与被控端 Agent 在线自升级是运维高频动作，绝不能因为短暂的断线与重连导致告警引擎向运维人员推送大面积虚假的「主机离线 / 主机上线」轰炸。系统必须采用**「双向维护握手信令（Controlled Maintenance Handshake）」**闭环机制。

实现约定：

1. **协议信令支撑（`proto/agent.proto`）**：
   - `ServerMessage` 增加 `MaintenanceNotice { reason, expected_duration_sec }`；
   - `RegisterRequest` 增加 `reconnect_reason`（支持 `"upgrade"` / `"maintenance"`）。

2. **控制端优雅退出广播（Server 重启/升级场景）**：
   - 控制端（`server/cmd/watchman/main.go`）捕获 `SIGTERM` / `SIGINT` 时，在调用 `GracefulStop` 之前，必须通过 `Registry.BroadcastMaintenance("server_restart", 120)` 向所有在线 Agent 广播下发维护预告帧；
   - Agent 收到后将 `reconnect_reason = "maintenance"` 落盘至 `agent-state.json`；
   - 控制端拉起后，在维护窗口内连回并携带 `reconnect_reason = "maintenance"` 的 Agent，告警引擎必须静默对齐状态，**严禁触发上线通知**。

3. **被控端在线自升级（Agent 自升级场景）**：
   - 控制端在发出 Agent 升级指令（见 API.md「主机」）前，必须自动调用 `alertMonitor.SetHostMaintenance(hostID, 180s, "agent_upgrade")`，为目标主机开启专属维护静默期；
   - 处于维护期内的主机，告警引擎在 `checkRule` 中评估 `RuleOffline` 时直接静默跳过，**严禁触发离线告警**；
   - Agent 在 `upgrade.Manager` 完成二进制自替换、准备 `os.Exit(0)` 重启前，必须将 `reconnect_reason = "upgrade"` 写入本地持久化状态；
   - Agent 重启后发送携带 `reconnect_reason = "upgrade"` 的 `RegisterRequest`；控制端收到后清除维护标记，平滑同步为在线，**严禁触发上线通知**。

4. **一次性理由自愈消费**：
   - Agent 收到服务端的 `RegisterResponse`（即鉴权注册成功）后，必须立即在本地状态文件中清空 `reconnect_reason`，确保后续运行过程中的异常掉线能恢复常规告警感知。

5. **版本号必须是构建产物，不能硬编码**：
   - Agent 上报的 `RegisterRequest.agent_version` 与控制端的 `CurrentAgentVersion` 一律取自 `internal/version`（`version.Get()`），发布时用 `make VERSION=v1.2.3 build-all` 注入（`-ldflags -X watchman/internal/version.Version=...`）；版本来源见头部维护约定第 3 条。
   - 若两处都写死同一个常量（例如都是 `0.1.0-dev`），「哪些 Agent 需要升级」的判定恒为 false，批量升级与前端「需升级」提示会永久失效；此场景可用批量升级接口的 `force=true` 强制重推。
   - Agent 本地状态（含 `reconnect_reason`）只能经 `config.Update` / `SetReconnectReason` 读写（带互斥锁 + 临时文件原子落盘），升级回调、收包协程、注册协程会并发访问。

6. **广播维护通知不得持锁下发**：
   - `Registry.BroadcastMaintenance` 先在 `r.mu.RLock()` 内快照 hub 列表，解锁后并发发送，并用 `broadcastTimeout` 兜底；`Hub.Send` 单台最多阻塞 5s，持锁发送会拖垮 `ListAgents`/HTTP 请求与告警 tick。

7. **Agent 重连退避分级（凭据/注册被拒直取上限）**：
   - Agent 的 `Run` 在连接中断后默认按 1s → 2s → 4s … 指数退避（单次基准上限 60 秒，叠加少量抖动）；传输超时、网络中断、`Unavailable` 等瞬时故障继续走这条路径。
   - 服务端明确拒绝身份时——gRPC 返回 `Unauthenticated` / `PermissionDenied`（含被 `%w` 多层包装的错误），或注册响应 `ok=false`（`errRegistrationRejected`）——快速重试不可能自愈，只会持续冲击控制端，因此直接跳到最大退避后再试，不经历 1 秒起步的快速轮次；其他错误仍按原指数退避。
   - 重定向成功后的主动断流仍按 §3.1.1 在 1 秒后重连，不走失败退避；回退成功后也立即重连。

8. **控制端优雅退出的等待顺序**：
   - 收到 `SIGTERM` / `SIGINT` 后依次取消后台任务上下文、广播维护通知、关闭 HTTP 服务、停止 Agent gRPC 与运维隧道 gRPC（各自 2 秒后强停兜底），随后等待指标异步写入落盘（`metricsStore.Wait()`，最多 3 秒，超时记警告），最后 `alertMonitor.Stop()` 刷新最后一批告警。
   - 该顺序保证关停期间不再产生新样本与告警事件，同时尽量不丢已采集的指标数据。

### 8.7 异地组网（Tailscale/Headscale）实现约定

实现位置：`server/internal/network/`（handlers/store）+ `web/src/views/network/NetworkList.vue`。

1. **`--reset` 必须显式授权，严禁默认携带**：
   - `tailscale up --reset` 会丢弃本地节点状态并以**新节点身份**重新注册（新 node key），控制面（Headscale）会重新分配 100.x.y.z —— 这正是「重新组网后 IP 变化」的根因。
   - `joinNode` 仅在请求体 `reset: true`（前端弹窗默认关闭的开关）时追加 `--reset`；日常重连/失败重试绝不能带。
   - 加入成功后须回报 `ip` / `previous_ip` / `ip_changed`，前端在 IP 变化时给出醒目提示。

2. **下发到 Agent 的命令必须按主机 OS 选择 shell，严禁硬编码 `bash`**：
   - 统一使用 `agentShellFor(agent)`（Windows→powershell，Alpine/BusyBox→sh，其余→bash）；`runExec(hub, hostID, cmd, timeout)` 内部已按 hostID 解析。
   - 硬编码 bash 会让 Windows/Alpine 主机上所有探测（status/ping）立即失败，表现为「功能坏了」而非报错。

3. **连通性测速（`tailscale ping`）命令与解析约定**：
   - 命令必须加 `--until-direct=false --timeout=5s`（v1.24+ 默认 until-direct=true，会持续探测直到直连，导致命令长时间不退出）；目标值须经 `shellQuoteArg` 转义。
   - 解析须兼容新旧输出：`pong from X via DERP(tok) in Nms`（旧）、`pong from node (100.x.y.z) via 1.2.3.4:41641 in Nms` / `via direct in Nms`（新），取**最后一条** pong 行，latency 支持 ms 与 s 两种单位。
   - 命令因不认识的 flag 失败时（老版本），降级为 `tailscale ping -c N <target>` 重试。
   - 失败时返回 `hint`（`pingFailureHint`：no reply / unknown node / not logged in 等），前端展示诊断建议，不能只给一个空白结果框。
   - 「Ping 测速」入口在**未连接**分支也要渲染（Agent 在线即可测），否则弱网/掉线节点无诊断入口。

4. **下发到远端的命令里所有变量必须按目标 shell 转义**：
   - `joinNode` 曾把 `--hostname`/`--advertise-routes`/`--login-server`/`--authkey` 直接拼进 shell 命令字符串（`pingNode` 用了 `shellQuoteArg` 而这里漏了），operator 可注入任意命令，且审计只记"加入组网"、看不到真实命令。已收敛为 `buildJoinArgs` 统一经 `shellQuoteArg(shell, …)` 转义。
   - `shellQuoteArg` 按目标 shell 选择转义：PowerShell 单引号内用 `''` 转义单引号，POSIX 用 `'\''`；无特殊字符的值原样返回。

5. **密钥永不经 GET 接口回显**：
   - 组网配置接口（见 API.md「动态组网」）曾明文返回 Tailscale Auth Key，而该接口挂在 `authed` 分组（所有登录用户，含只读 viewer）——viewer 拿 key 就能把自己的设备加进 tailnet，直达所有 100.x 节点。现只返回 `auth_key_set` 布尔值；PUT 空值表示"保持原密钥"（无清除语义，轮换请写入新值）；前端密钥输入框只写不读，保存后清空。

6. **部署用 Mesh IP 必须实时探测，缓存只做兜底**：
   - `bind_scope=mesh` 部署时（`apps/deploy.go:resolveMeshIP`）先对目标主机实时执行 `tailscale ip -4`（1 次 exec，无参数、与 shell 无关、无需转义），命中则直接采用并回写 `network.Store` 缓存（网关反代与 UI 同步受益）。
   - 实时探测失败时才用缓存 IP，并写 `WARN: 异地组网 IP 实时探测失败，使用缓存值 …` 明示；两者皆无才降级公网绑定。**禁止**在探测失败时静默降级公网——用户选了 mesh-only，静默公网暴露是安全回退。
   - 背景：`--reset` 重加入会让 Headscale 重新分配 100.x，纯缓存方案（`checkNode`/`joinNode` 才刷新）会拿过期 IP 去 `docker -p` 绑定，导致部署失败。网关反代侧（`proxy.go`）保持读缓存（per-request exec 不可行），由部署/探测/加入时的刷新覆盖。

7. **Alpine 一键安装对照官方 installer.sh 补齐预检**：
   - `installNode` 的 `sh` 分支（`buildInstallCommand`）先检查 `/etc/apk/repositories` 是否启用 community（`grep -Eq '^http.*/community$'`），缺失时 `setup-apkrepos -c -1` 自动启用；两者皆无则明确报错退出，不再是泛化的"安装脚本执行失败"。
   - 服务启动用 `rc-service tailscale start || rc-service tailscale restart`（与官方一致走 `start` 优先）：`restart` 在从未启动过的服务上退出码不可靠，曾导致"装好了但 UI 报失败"的误报。

8. **只读实时探测接口**（见 API.md「动态组网」）：
   - 创建应用页选中主机即调用：实时 `tailscale ip -4`（1 次 exec）优先，命中则采用并**回写 Store 缓存**（网关反代与网络列表同步受益）；失败回落缓存 `NodeStatus.IP`，两者皆无返回空。响应 `{ip, source}`，`source` ∈ `live`/`cache`/`""`（未加入组网或探测失败），前端据此标注「实时探测/缓存」。
   - **必须挂在 authed 读分组、免审计**：组网节点检查接口（见 API.md「动态组网」）虽能刷新缓存，但在 writeRG（审计），每次选主机都调会灌爆操作审计流；诊断类只读探测按 §7 豁免（与 `ai/nl2command` 同例）。
   - 部署侧（`resolveMeshIP`）保持自己的实时探测逻辑不读此端点——部署在 agent 侧执行，与此 API 互为独立实现，均遵循"live 优先、cache 兜底、禁止静默降级公网"。

9. **安装/加入走异步任务 + 轮询，禁止同步长请求**：
   - 安装（服务端最长 300 秒）与加入（90 秒）曾是同步请求：浏览器必须把一个 HTTP 请求挂到远端命令跑完才返回，链路上任何一环先断（Cloudflare 代理 100 秒切断、浏览器超时）就报超时，但服务端 handler 不跟死、任务继续跑——界面报失败、主机实际已进网。根治办法是异步：`POST install/join` 只做校验（离线 503、未找到主机 404、Auth Key 缺失 400）并立即返回 `202 {task_id, status:"running"}`，远端命令在 goroutine 里跑，前端每 2 秒轮询 `GET /network/nodes/:id/tasks/:taskId` 直至 `success`/`failed`（成功带真实原因、失败带 `detail`），完成后探活刷新行内状态。
   - **单主机单飞行**：同一主机同一时间只允许一个组网任务（install 与 join 共用互斥，安装器重启 tailscaled 时加入会撞上），重复提交返回 `409 {error, task_id, status}`，前端按已有任务轮询、不要另起一个。
   - **任务记录只放内存、不落盘**：完成结果保留 10 分钟供轮询，过后读作 404，前端回落到 `POST .../check` 探活确认；重启后任务记录丢失同样以 404 表达。持久化结果只写 `NodeStatus`（installed/online/IP），不另建任务表。
   - **审计在任务创建时记一次**（install/join 各一条，`recordAudit` 在 202 前调用），结果只影响任务记录，不补审计；任务查询接口挂 authed 读分组、免审计。

10. **控制面迁移防护（保存校验 + 加入预检 + 需重新加入标记 + 健康探测）**：
    - **保存时校验**：`PUT /network/config` 存 Headscale 地址前先过格式校验（须 `http(s)://`、主机必填、端口 1~65535、禁路径/查询/用户信息）再做可达性探测（5 秒预算：TCP 拨号 3 秒 + 匿名指纹探测 3 秒；指纹先 `GET /health`——免认证存活端点、与版本无关（部署模板的自动健康检查同一路径，要求 200 且响应体 JSON 含 `databaseConnectivity` 或 `status: "Pass"` 特征，避免任意普通服务的 200 `/health` 误判为 Headscale），未通过再退 `GET /key?v=<能力版本>`——`/key` 是 tailscaled 自身无鉴权取控制密钥的端点，但**必须带 `v`**，裸 GET 在健康 Headscale 上返回 400「capability version must be set」（漏带 `v` 曾让真实 Headscale 一律被报成「可达但不是 Headscale」），且能力版本不被接受时同样 400，故它只能作兜底；任一确认即 `is_headscale=true`）。不通返回 400 + `code: control_plane_unreachable` 且不落库；前端弹确认框，管理员可传 `force=true` 强制保存一次（形状校验不可绕过，强制保存记审计备注）。
    - **加入前预检**：`POST /network/nodes/:id/join` 在创建任务前先探测本次生效的登录服务器地址（请求覆盖值优先、否则取全局配置），不通直接 400 + 同款 code，不下发任务、不烧 90 秒超时。加入失败时若远端输出含取控制密钥失败，任务 detail 前附「控制面可能不可达」提示。服务端探测是必要不充分：节点自身网络不通仍要在加入时由任务失败暴露。
    - **需重新加入标记**：`NodeStatus` 记 `server_url`（该节点上次加入用的登录服务器地址）与 `needs_rejoin`（地址变更后是否需重新加入）。保存时地址变了，全部在线已入网节点置标记；加入成功（`runJoinTask`）写回本次地址并清标记；`logout` 离开清空两者；`checkNode`/`install` 探测只携带、不改写。标记只作展示，不影响节点在旧控制面的现有连接。
    - **健康探测端点**：`GET /network/control-plane/health`（只读、免审计）对当前配置地址做同一套探测，返回 `{server_url, reachable, is_headscale, latency_ms, checked_at, error}`；未配置 Headscale 地址时 `reachable=false` 并给出原因。前端只在控制面设置弹窗里按需调用（打开自动测一次 + 手动检测按钮），不随列表刷新。

11. **Linux 内网 CGNAT（100.64.0.0/10）冲突自动避让（`--netfilter-mode`）**：
    - **根因**：阿里云 ECS 等云厂商内网 DNS（`100.100.2.136` / `100.100.2.138`）、元数据服务（`100.100.100.200`）与内网路由位于 `100.64.0.0/10` 网段；`buildJoinArgs` 固定传递 `--accept-dns=false` 保留宿主机原有 DNS，而 Linux 下 `tailscaled` 默认 `--netfilter-mode=on` 会在 `ts-input` 链注入 `-s 100.64.0.0/10 ! -i tailscale0 -j DROP` 防伪造规则，导致物理网卡收到的内网 DNS 回包被静默丢弃、服务器无法联网。
    - **配置与请求选项**：`NetworkConfig.netfilter_mode` 与 `JoinRequest.netfilter_mode` 支持 `auto`（默认，空值向后兼容归一为 `auto`）、`on`、`nodivert`、`off`，非法值返回 400。
    - **自动探测规则**：仅在 Linux 主机且 `netfilter_mode=auto` 时于 `runJoinTask` 异步任务内执行（10 秒超时、不阻塞 `POST .../join` 的 202 返回；探测失败——执行出错、超时或非零退出——时**不传** `--netfilter-mode`、不调整模式，正常入网并经 `NetworkTask.warning` 回传「CGNAT 探测失败，未调整 netfilter 模式」），同时检查 `/etc/resolv.conf`、`/run/systemd/resolve/resolv.conf`（覆盖 `systemd-resolved` 仅在 `/etc/resolv.conf` 写入 `127.0.0.53` 的场景）与 `ip -4 route show table main`（Alpine/BusyBox 回退 `ip route show`）；路由目的网段与网关（`via`，含 `default via 100.64.0.0/10 内地址`）均判定；跳过 `dev tailscale*`、`dev lo`、目的为 `default`/掩码短于 `/10` 的路由以及 Tailscale 自用的 MagicDNS（`100.100.100.100`），避免二次入网误报。
    - **处理策略**：普通 Linux 节点检测到冲突时自动传递 `--netfilter-mode=off`（`tailscaled` 原生持久化该设置），并在任务 `message` / `detail` 中说明避让原因；启用了子网广播（`advertise_routes`）或出口节点（`advertise_exit_node`）的主机因需要转发与 NAT 规则，保持 `--netfilter-mode=on` 并通过 `NetworkTask.warning` 回传可操作的修复指引（如改用公共 DNS `223.5.5.5` 或手动放行内网网段）；未检测到冲突时显式传 `--netfilter-mode=on`（即 Linux 默认值，用于撤销此前自动避让写入的 `off`——`tailscale up` 遗漏曾设为非默认值的旗标会拒绝执行）；Windows 主机（按主机 OS 判定，而非执行 shell）无 `--netfilter-mode` 旗标，始终不传。

### 8.8 组件选用与页面布局进阶规范

前端组件选型、页面排版、卡片分层与设计令牌规范已完整收录于 `DESIGN.md §9`，遵循以下核心原则：
1. **优先使用 Naive UI 原生组件，非必要不封装**（`DESIGN.md §9.1`）。
2. **页面主标题统一为外层单文字**，严禁图文混排与副标题堆砌（`DESIGN.md §9.3`）。
3. **Tab 栏与表格卡片必须彻底分层**，以 `AlertList.vue` 为标准拓扑，严禁混放在同一个卡片内（`DESIGN.md §9.5`）。
4. **表格卡片背景色统一为 `var(--bg-card)`**，消除多余外边框与内缩边距（`DESIGN.md §9.6`）。
5. **暗色模式表单控件必须有可见边框**，由 `web/src/App.vue` 全局 `themeOverrides` 统一注水生效，页面内不散落重复样式（`DESIGN.md §9.8`）。
6. **功能提示语的可开关约定**：各页面说明性段落标注 `.tip-hint`，受 `appearance.show_tips` 开关控制；业务警告与核心数据严禁隐藏（`DESIGN.md §9.11`）。
7. **破坏性操作的二次确认在弹窗内就地展开**，严禁用浮层气泡叠在弹窗之上；确认态期间数据只读、变更即回退（`DESIGN.md §9.17`）。
8. **运行日志等常驻页签组件**遵循 `show:lazy` 状态保持、单一滚动源与轮询在途请求纪律（`DESIGN.md §9.18`）。

### 8.9 顶部 Workspace 多页签拖拽排序

顶部工作区页签（`AppShell.vue`）支持原生 HTML5 拖拽重排，Pinia `workspace` store 提供 `moveTab` 状态平滑同步，无第三方依赖。视觉交互、插入指示线与状态校准细则详见 `DESIGN.md §9.10`。

### 8.10 RPC Hub 生命周期与锁纪律（告警引擎冻结事故复盘）

`server/internal/rpc/registry.go` 的 `Hub` 是所有 Agent 长连接的会话锚点，`unbind`/`Send`/`ReapStale` 的并发正确性直接决定告警引擎能否运转。曾因 `unbind` 在持有 `hub.mu` 时直接调用响应处理器回调，而处理器（metrics 自动采集）第一条语句就重入 `SetRespHandler` 注销自身——`sync.Mutex` 不可重入，`hub.mu` 被永久钉死，所有读者（`LastMetrics` → 告警 `Monitor.evaluate` → `ListHosts`）随之冻结，表现为「主机离线/上线没有任何通知」但 HTTP 接口照常响应。事故复盘出的铁律：

1. **持锁期间严禁调用外部回调**：`unbind` 必须先在 `hub.mu` 内快照并清空 `respHandlers`/`termHandlers`，解锁后再逐个以 `fn(nil)` 通知断连；任何处理器都可能重入 `SetRespHandler` 注销自己，持锁调用即自死锁。回调用 `nil` 入参表达「连接已断」，处理器必须容忍 `msg == nil`。
2. **关闭共享 channel 必须带 closed 守卫**：`sendCh` 由 `unbind` 关闭，`Send` 可能并发投递；先在锁内置 `closed = true` 再 `close(h.sendCh)`，`Send` 在锁内检查 `closed` 后再入队，否则「向已关闭 channel 发送」直接 panic。
3. **读谁的字段就持谁的锁**：`ReapStale` 遍历 hub 判定过期时，`lastSeen`/`heartbeat` 与 `handleAgentMessage` 的写侧并发，必须在 `hub.mu` 内读取（快照后解锁再处理），裸读是数据竞争。
4. **回归测试钉住死锁**：`registry_test.go` 的 `TestUnbindWithReentrantHandlerNoDeadlock`（处理器先注销自身再返回，`unbind` 5 秒内必须完成）与 `TestUnbindThenRebindChannelFreshness`（旧 hub 关闭后新 hub 可正常收发）任一失败即并发语义回归，禁止删除或放宽。
5. **诊断手段**：`kill -QUIT <pid>` 可让 Go runtime 把全量 goroutine 栈Dump 到 stderr（journald 可查），`[sync.Mutex.Lock, N minutes]` 即锁等待时长，是定位「接口活着但后台协程全冻结」类问题的首选；systemd 会自动拉起被 QUIT 杀掉的进程，生产可用。

### 8.11 外部 Markdown 内容的渲染约定

凡是展示外部输入的 Markdown（GitHub Release 正文 `release_notes`、AI 助手回答、部署选型说明等），一律走 `web/src/utils/markdown.ts` 的 `renderMarkdown()`，**严禁直接用 `<pre>{{ text }}</pre>` 裸输出**。自研轻量解析、防 XSS 注入、思考标签清洗与代码块/GFM 表格渲染规范详见 `DESIGN.md §9.12`。

### 8.12 AI 助手页输入框（CherryStudio 风格输入卡）与拖拽调整高度

AI 运维助手页（`web/src/views/ai/AiChat.vue`）对话输入区采用一体化圆角输入卡（`.chat-composer`，CherryStudio 式风格），支持高度调节把手（`.chat-resize-handle`）、指针捕获（`setPointerCapture`）与窄屏自适应。交互细节与上下限约束详见 `DESIGN.md §9.13`。

### 8.13 关闭 feedback 的表单必须显式补间距

`NForm` 加 `:show-feedback="false"` 后，Naive UI 会彻底移除 `.n-form-item` 底部的间距。使用紧凑表单时必须在表单容器上显式补充标准间距（Label-控件 8px、字段间 14px、按钮上 14px、折叠面板内部 16px）。具体类名与样式口径详见 `DESIGN.md §9.9`。

### 8.14 时间字段、时区与时间范围过滤（现状）

本节记录系统时间处理与时区接口口径：

**时间字段与展示**
- 后端时间点使用 `time.Time`：结构体经 `encoding/json` 输出 RFC3339Nano（带时区偏移，秒后可能带小数）；部分手工组装的响应与 CSV 导出用 `Format(time.RFC3339)`（秒级），如审计 CSV、证书 `not_after`、分享链接 `expires_at`、发版检查 `checked_at`。
- 前端展示时间统一走 `web/src/utils/time.ts`（`fmtDateTime`、`fmtDate`、`fmtTime` 等），严格基于控制端下发的 `server.timezone` 呈现。前端组件严禁手写字符串切割（详见 `DESIGN.md §9.15`）。

**时间范围过滤（统一 RFC3339）**
- 审计查询与导出接口（见 API.md「审计」）：`from` / `to` 为 RFC3339 字符串，`server/internal/audit/handlers.go` 的 `queryFromContext` 用 `time.Parse(time.RFC3339, v)` 解析，格式非法直接 400（`invalid from time: ...`）；`audit.Query.match` 为闭区间，两端都包含，`from > to` 时两个条件互斥、结果为空。
- 指标历史接口（见 API.md「监控与告警」）：`from` / `to` 同样按 RFC3339 解析（`router.go:getMetricsHistory` 先试 RFC3339，失败再按 Unix 秒解析以兼容旧调用），`step` 为秒；缺省或非法时回退 `to=now`、`from=to-3600`、`step=15`，不报错（`metrics/store.go:QueryHistory`）。

**前端筛选控件**
- 统一采用 `NDatePicker type="datetimerange"`（输出标准时间戳区间，清空为 `null`），提交前序列化为 ISO 字符串并重置页码，详见 `DESIGN.md §9.15`。

### 8.15 登录页工程美学与交互规范

登录页（`web/src/views/auth/Login.vue`）作为系统的核心入口门面，定位于严谨、专业的云原生基础设施与堡垒机控制台，**坚决摒弃廉价泛滥的「AI 味」浮夸元素**（如大面积高饱和粉紫霓虹流体弥散光球、旋转光斑、科幻粒子飞舞或塑料毛玻璃眩光）：
- 采用纯净暗色深底（`#090d16`）、36px 精密工程蓝图网格、以及 RAF 物理阻尼插值鼠标探照灯网格追踪（仅高精度指针设备激活跟随，移动端保持静态居中降级）；
- 卡片采用微弱磨砂质感（对应 `#131b2e` 底色）、顶缘微高光流线，不堆砌冗余伪状态或硬编码端口；
- 顶部 Logo 采用纯净无边框贴合渲染（`.login-logo-img` 42px 直接呈现），保持沉浸通透；
- 完整设计令牌与 CSS 实现详见 `DESIGN.md §9.14`。

### 8.16 敏感/凭据类表单必须禁用浏览器自动填充

凡包含密码、密钥、Token、私钥或用户名/账号的凭据类表单（凭据金库新增/编辑、系统设置中的 AI Key、GitHub App 私钥、备份口令等），**必须显式关闭浏览器自动填充**。否则浏览器会把「用户名 + 密码」识别成登录表单，在打开编辑弹窗时自动填入已保存的站点凭据，污染表单，甚至导致误覆盖真实密钥：
- 密码/密钥输入（`type="password"` 或可切换明文）：`:input-props="{ autocomplete: 'new-password' }"`；
- 用户名、账号、App ID、凭据名称、主机名等普通文本输入：`:input-props="{ autocomplete: 'off' }"`；
- 凭据类表单禁止使用会被浏览器识别为登录语义的 `name`/`id`（如 `username` / `password`），无特殊需要不设置 `name`；
- 仅真实登录页（`web/src/views/auth/Login.vue`）允许浏览器密码管理器的填充与保存行为。
- 参考实现：`AiConfig.vue`、`GitProviders.vue`、`BackupRestore.vue`、`CredentialList.vue`。

> AI生成
