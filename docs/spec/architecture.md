> 所属总纲：[AGENTS.md](../../AGENTS.md) | 范围：附录 A（技术选型 A.1–A.8）与附录 B（系统工程设计 B.1–B.5、B.7）

# 附录 A：技术选型方案

> 基于四路并行调研（开源项目、Agent 通信+Web 终端、组网/内网穿透、AI 适配层）汇总，务实面向个人开发者 / 小团队自部署。

## A.1 推荐架构总览

```
[被管机 Agent] ──(出站长连接 / TLS / 9090)──▶ [控制端 Server] ◀── [Web 浏览器]
   Go 单二进制            Go 单二进制              Vue3 + xterm.js
   反向回连                内含网关/RPC/隧道        WebSocket 终端
   主动出向，不开入站端口   公网入口，会话锚点/审计
```

核心原则见 §2.2（Agent 主动出站、控制端唯一公网入口、会话锚点、AI 可关可降级）。

## A.2 技术栈推荐

| 层 | 选型 | 理由 |
| --- | --- | --- |
| 后端语言（控制端 + Agent） | **Go** | 单二进制、跨平台交叉编译、goroutine 适合长连接/多 Agent 并发；1Panel/Tactical RMM/Teleport/frp/Headscale 全是 Go，生态成熟，维护成本最低 |
| 前端 | **Vue 3 + TS + Naive UI** | 运维类组件库丰富，社区中文资料多，1Panel/JumpServer Luna 均用 Vue |
| 数据存储 | **JSON/JSONL 文件**（`data/` 目录，按模块分文件落盘） | 实际落地形态，见 B.3/B.7.1；无 SQLite/PostgreSQL 依赖 |
| Web 终端前端 | **xterm.js + addon-fit + addon-webgl + addon-search** | 事实标准（VS Code/JumpServer/1Panel 均用），生态最全，支持 CJK/IME |
| Agent PTY | Linux/mac：**creack/pty**；Windows：**UserExistsError/conpty**（ConPTY） | 统一 `PTY` 接口 + build tag 分平台 |
| 控制端 ↔ 浏览器 | **WebSocket**（gorilla/websocket 或 nhooyr.io/websocket） | 浏览器唯一现实选择，xterm.js 生态绑定 |
| Agent ↔ 控制端 | **gRPC over HTTP/2 + TLS（:9090）** | gRPC 多 stream 天然多路复用、强类型 `.proto` |
| 会话录像 | **asciinema cast v2** 格式，控制端实时增量落盘 | 开放格式、现成播放器（asciinema-player）、增量写入断电不丢 |
| AI 适配层 | 自研 OpenAI 兼容适配层（见 §3.15） | OpenAI 协议为统一接口；热切换/降级/调用链路追踪内置 |
| 本地模型引擎 | 开发用 **Ollama**，生产用 **vLLM** | OpenAI 兼容 endpoint，零成本起步 |
| 组网底座 | **自研 Agent 回连反向隧道（frp 同构）** 为主，按需叠加 **Headscale + 自建 DERP** | 复用 Agent 通道、一键加入组网、稳定穿 NAT；mesh 直连需求出现再叠加 overlay |

一句话总结：**Go（控制端 + Agent 同语言）+ Vue3/xterm.js + SQLite/PostgreSQL + gRPC over TLS（Agent 反向回连）+ asciinema cast（录像）+ LiteLLM/Ollama（AI）+ 自研反向隧道组网**。

## A.3 Agent ↔ 控制端通信

传输、鉴权、心跳/重连与会话恢复见 B.2（`proto/agent.proto`）与 §8.5、§8.6。轻量替代 hashicorp/yamux 未采用；后续可升级 mTLS + 证书热轮换。

## A.4 Web 终端

已落地实现见 §3.5、§8.5 与 B.5（数据通路、ConPTY、终端分享、录像）。

## A.5 文件管理

已落地实现见 §3.6 与 B.2（FileOp 协议、分片传输、断点续传、内容嗅探预览/编辑）。

## A.6 组网 / 内网穿透

已落地实现见 §3.9、§8.7 与 §3.16（Headscale + 自建 DERP 组网、按需运维隧道）。早期「自研 Agent 回连反向隧道（frp 同构）」主路线已放弃，不再作为方案。

- **不采用**：nps（2021 停更，有安全风险）、WireGuard 原生（无控制面=自造 Tailscale，工程量不划算）、ZeroTier 自建 planet（改造深）。

## A.7 AI 适配层与模型接入

已落地实现见 §3.15（统一 OpenAI 兼容适配层、模型热切换、表单脱敏、调用链路追踪、降级、三层高危拦截）。早期 LiteLLM SDK 方案未采用；工具调用草案（`list_hosts` 等）未实现。

- **兼容性注意点**：通义千问 `tools` 与 `stream` 互斥（function calling 请求强制非流式）；不支持 tools 的模型降级为「prompt 内嵌工具说明 + 解析 JSON」。

## A.8 关键参考仓库（精读优先级）

1. **1Panel** `github.com/1Panel-dev/1Panel` — Go 后端 + Web 终端 + Docker/文件/监控/应用商店，产品形态最接近，通读 `agent` 目录。
2. **MeshCentral** `github.com/Ylianst/MeshCentral` — Agent 反向回连 + Web 控制台整体形态，最贴近牧云架构（Apache-2.0）。
3. **ttyd** `github.com/tsl0922/ttyd` — WS 帧协议 + ZMODEM 文件传输最小可行实现。
4. **gotty** `github.com/yudai/gotty` — Go `creack/pty + gorilla/websocket` 经典骨架，直接抄 PTY↔WS 桥接。
5. **JumpServer** `github.com/jumpserver/jumpserver` — 会话录像/命令审计/RBAC 模型参考（注意它是网关式而非 Agent 回连式）。
6. **Tactical RMM** `github.com/amidaware/tacticalrmm` — Go agent + NATS + Django + Vue 的 RMM 组合参考。
7. **frp** `github.com/fatedier/frp` — 反向隧道底座；**Headscale** `github.com/juanfont/headscale` — 可选 overlay 控制面。
8. **LiteLLM** `github.com/BerriAI/litellm` — AI 适配层；**New-API** — 可选网关。

---

# 附录 B：系统详细工程设计

> 目标：把技术选型落到规范的工程实现。覆盖目录结构、Agent 通信协议（gRPC）、数据模型、控制端 REST API、会话流转与部署配置。

## B.1 目录结构与模块划分

采用单仓多模块（monorepo）以便共享 `.proto` 与类型定义。

```
workbench/
├── go.mod
├── proto/agent.proto           # gRPC IDL（控制端 ↔ Agent 共享）
├── AGENTS.md / API.md / DESIGN.md
├── server/                     # 控制端（Go 单二进制）
│   ├── cmd/watchman/main.go
│   ├── web/                    # 前端构建产物（嵌入二进制，go:embed）
│   └── internal/
│       ├── ai/                 # AI 适配层（OpenAI 兼容）+ 调用链路
│       ├── alert/              # 告警规则与引擎
│       ├── api/                # REST API（RESTful + JWT）与审计中间件
│       ├── apps/               # 应用中心（部署/回滚/迁移/卷备份）
│       ├── audit/              # 操作审计日志
│       ├── auth/               # 用户/JWT/分组权限
│       ├── backup/             # 控制端备份与恢复
│       ├── cert/               # 证书中心（ACME/签发/续期）
│       ├── commands/           # 常用命令库
│       ├── githubapp/          # GitHub App 集成
│       ├── repoinspect/        # GitHub 仓库结构探测（App 令牌 / Vault / 匿名）
│       ├── groups/             # 分组与授权
│       ├── install/            # Agent 安装脚本与二进制下载
│       ├── metrics/            # 资源监控时序存储与采集
│       ├── network/            # 动态组网（Headscale）
│       ├── panelsec/           # 面板域名/SSL/安全入口
│       ├── policy/             # 命令拦截策略
│       ├── registry/           # 主机注册与分组可见性
│       ├── release/            # 版本探测与在线自升级
│       ├── rpc/                # gRPC server：接收 Agent 回连 stream
│       ├── scan/               # 安全扫描
│       ├── secentry/           # 安全入口
│       ├── session/            # 终端会话与录像（asciicast v2）
│       ├── settings/           # 统一设置（system/user 双作用域）
│       ├── snapshots/          # 主机快照备份
│       ├── vault/              # 凭据保险库（AES-GCM）
│       └── ws/                 # 浏览器 WebSocket 网关（终端/文件流）
├── agent/                      # Agent（Go 单二进制，装在被管机）
│   ├── cmd/watchman-agent/main.go
│   └── internal/
│       ├── cleanup/            # 系统清理执行
│       ├── config/             # 本地配置 + 凭证存储
│       ├── conn/               # gRPC 反向回连 + 断线重连 + 心跳
│       ├── docker/             # Docker 容器与镜像操作
│       ├── exec/               # 命令/脚本执行
│       ├── files/              # 文件操作（read/write/stat/list/分片）
│       ├── metrics/            # 资源监控采集（CPU/内存/磁盘/网络/三网探测）
│       ├── pty/                # 统一 PTY 接口（build tag 分平台）
│       ├── record/             # 终端录像
│       ├── scan/               # 安全扫描（基线/入侵/漏洞）
│       ├── shell/              # 终端会话管理
│       ├── sysinfo/            # 系统状态采集（进程/端口/账号/登录/清理预览）
│       ├── tunnel/             # 运维隧道腿
│       ├── uninstall/          # Agent 自卸载
│       └── upgrade/            # Agent 在线自升级
├── cmd/watchmanctl/            # 运维隧道 CLI（§3.16）
├── web/                        # 前端（Vue3 + TS + Vite + Naive UI）
│   └── src/
│       ├── views/              # 各页面
│       ├── components/         # xterm.js 终端、文件树、图表等
│       ├── api/                # REST/WS 客户端
│       ├── stores/             # Pinia 状态
│       ├── router/             # 路由
│       ├── composables/        # 组合式函数
│       └── utils/              # 工具（含时间、Markdown 渲染）
└── deploy/
    ├── install.sh              # 控制端一键安装/升级/卸载脚本（单二进制 + systemd）
    └── quick_start.sh          # 一键引导脚本（下载最新 install.sh 并透传参数）
```

模块依赖方向：`api/rpc/ws` → `audit/auth/settings`；`ai` 独立可裁剪；前端构建产物 `go:embed` 进控制端二进制（单文件部署）。

## B.2 Agent ↔ 控制端协议（gRPC）

`proto/agent.proto` 是唯一事实源，以下只列信封与成员对照，字段号与消息定义以 proto 文件为准，禁止从本文档抄字段号。Agent 主动回连，控制端为 server，Agent 为 client，所有业务通过一条 bidi stream 复用（控制端也可主动下发指令）。

`AgentService.Connect(stream AgentMessage) returns (stream ServerMessage)`。Agent 上行 `AgentMessage`：

| field | 成员 | 说明 |
| --- | --- | --- |
| 1 | register（RegisterRequest） | 首次注册：enroll_token 换 auth_token |
| 2 | heartbeat（Heartbeat） | 心跳 |
| 3 | term_out（TerminalOutput） | PTY 输出（带 session_id） |
| 4 | file_chunk（FileChunk） | 文件传输数据块/读结果 |
| 5 | exec_result（ExecResult） | 推送命令/脚本执行结果 |
| 6 | metrics（MetricsSample） | 资源监控上报 |
| 7 | sysinfo（SysInfoSnapshot） | 进程/端口/账号/登录快照 |
| 8 | docker（DockerEvent） | Docker 事件上报 |
| 9 | scan_progress（ScanProgress） | 安全扫描进度/结果 |
| 10 | upgrade_progress（UpgradeProgress） | Agent 自升级进度 |
| 11 | tunnel_data（TunnelData） | 反向隧道数据（Agent → 控制端） |
| 12 | tunnel_close（TunnelClose） | 反向隧道拆除 |
| 13 | cleanup（CleanupEvent） | 系统清理结果 |
| 14 | exec_output（ExecOutput） | 流式输出块 |
| 99 | ack（Ack） | 通用确认 |

控制端下行 `ServerMessage`：

| field | 成员 | 说明 |
| --- | --- | --- |
| 1 | register（RegisterResponse） | 颁发长期凭证 / 拒绝 |
| 2 | heartbeat（HeartbeatAck） | 心跳确认 |
| 3 | term_open（TerminalOpen） | 开新会话：shell/账号/cwd/尺寸 |
| 4 | term_in（TerminalInput） | 键盘输入 |
| 5 | term_resize（TerminalResize） | 终端尺寸 |
| 6 | term_close（TerminalClose） | 关会话 |
| 7 | file_op（FileOp） | 文件操作：read/write/stat/list/mkdir/move/remove/upload/download/chmod |
| 8 | exec（ExecRequest） | 下发命令/脚本 |
| 9 | sysinfo_q（SysInfoQuery） | 系统状态查询：process/port/user/login/osinfo/kill/cleanup/service/firewall/firewall_allow/firewall_deny/firewall_delete |
| 10 | metrics_q（MetricsQuery） | 拉取当前/历史指标 |
| 11 | docker_op（DockerOp） | Docker 操作下发 |
| 12 | scan（ScanRequest） | 安全扫描下发 |
| 13 | upgrade（UpgradeRequest） | Agent 自升级 |
| 14 | maintenance（MaintenanceNotice） | 维护/重启通知 |
| 15 | uninstall（UninstallRequest） | 卸载 Agent |
| 17 | tunnel_open（TunnelOpen） | 反向隧道建腿 |
| 18 | tunnel_data（TunnelData） | 反向隧道数据 |
| 19 | tunnel_close（TunnelClose） | 反向隧道拆除 |
| 20 | config_update（ConfigUpdate） | 面板改配置后对在线 Agent 即时下发（重连兜底见 RegisterResponse） |
| 21 | cleanup（CleanupRequest） | 系统清理执行 |
| 22 | exec_cancel（ExecCancel） | 取消在途 exec |
| 23 | traffic_correct（TrafficCorrect） | 手动校正月流量累计 |

运维隧道数据面（§3.16）：独立服务 `OperatorService.Connect`，挂在控制端独立 -opgrpc 端口（默认 :9443，强制 TLS + 面板 JWT），一条 bidi 流代理一条本地 TCP 连接。`OperatorOpen`（客户端首帧）→ `OperatorOpenAck`（服务端首帧：ok/error/conn_id）→ 双向 `OperatorData` → 任一侧 `OperatorClose`（带 reason）。服务端按角色/分组/端口白名单校验每次 open 并审计 open/close/deny。

约定：
- **鉴权**：首次 `RegisterRequest(enroll_token)` 换 `auth_token`；后续回连在 gRPC metadata 带 `authorization: bearer <auth_token>`。
- **心跳**：`heartbeat_interval_sec`（默认 30s），3 次未响应判定离线。
- **多路复用**：所有业务在一条 `Connect` bidi stream 上以 oneof 分发；终端/文件等高频通道按 `session_id`/`op_id` 路由，互不阻塞。
- **会话恢复**：控制端按 `session_id` 持有路由表，Agent 短暂断连时保留 PTY ~60s，重连续接。
- **未开放端口**：Agent 仅出站，不监听任何端口。
- **维护握手**：控制端重启前下发 `MaintenanceNotice`，Agent 自升级前落盘 `reconnect_reason = "upgrade"`，重连带理由消解告警（见 8.6）。
- **Agent 回连地址**（见 §3.1.1）：`ConfigUpdate.server_addr`（field 3）与 `RegisterResponse.server_addr`（field 10）下发目标地址，`RegisterRequest.server_addr`（field 15）回显 Agent 当前回连地址，`RegisterRequest.redirect_failed_target`（field 16）上报最近一次失败的重定向目标；空 target = 「无意见」，服务端与 Agent 均不得以空值清除已有重定向。

## B.3 数据模型（核心表）

存储用 JSON/JSONL 文件（`data/` 目录，按模块分文件落盘，无 SQLite/PostgreSQL 依赖）。下表为逻辑模型，列名示意。

```
users(id, username, password_hash, email, role, status, created_at)
  role: admin / operator / viewer

groups(id, name, parent_id, description, created_at)          # 分组树
user_groups(user_id, group_id, role)                          # 用户-分组授权
# 主机-分组关联不另建表：分组名列表直接存在主机记录上（hosts.groups json），
# 一台主机可属多个分组；改名/删分组时批量改写各主机记录的列表。

hosts(id, agent_id, hostname, os, arch, distro, agent_version,
      status, last_seen_at, tags json, groups json, created_at)
  status: online/offline/maintenance
  agent_id 唯一；一台主机 = 一个 agent 注册

# 主机登录账号凭证见 B.7.1（vault/credentials）；登录行为（禁止/口令/缺省账号）见 §3.5、§3.12。

term_sessions(id, host_id, user_id, account, shell, cols, rows,
              started_at, ended_at, status, share_mode, recording_path)
  recording_path 指向 asciicast v2 文件

audit_logs(id, ts, user_id, action, target_type, target_id,
           detail json, ip, user_agent, risk_level, result)
  action: login/term_open/exec/file_op/host_op/ai_call ...

metrics(agent_id, ts, cpu, mem_usage, mem_total, net_rx, net_tx,
        disk_read, disk_write)                                # 时序，保留 7 天（可配置）
  JSON 文件存储 + 定期清理

alerts(id, host_id, rule_id, severity, title, message,
       status, fired_at, acked_at, acked_by)

alert_rules(id, name, host_scope, metric, op, threshold,
            window_sec, severity, notify_channels, enabled)

commands_lib(id, user_id, name, shell, content, description, created_at)  # 常用命令
  # 批量推送命令（/hosts/batch-exec）无任务持久化：执行结果直接返回，不建 exec_tasks 表。

ai_configs(id, key, value json)                               # provider/base_url/model/key/开关
  # AI 调用链路（CallTrace：步骤/token 用量/耗时）随响应返回，不持久化；无 ai_tool_calls 表。

settings(key, value json)                                     # 通用设置（首选页/提示语等）
```

加密：账号凭证用对称加密（AES-GCM，主密钥来自配置/环境变量）存 `credential_ref`，不明文落库。

## B.4 控制端 REST API

接口契约已移至 `API.md`（唯一事实源，按资源分组的表格，含鉴权、角色与审计标注）。

- 风格：RESTful + JWT（`/api/v1`）。WS 端点见 `API.md`「WebSocket」一节。
- 鉴权：除 `auth/login`、`hosts/enroll` 与公开端点外均需 JWT；按分组权限校验 `host_id` 访问范围；写操作记审计。

## B.5 终端数据通路（落地细节）

```
浏览器 xterm.js
  │ onData → WS 帧 {type:"input", sid, data}
  │ resize → WS 帧 {type:"resize", sid, cols, rows}
  ↓ WS(443/TLS)
控制端 ws.TerminalHandler
  │ 校验 session_id/JWT/权限；按 sid 路由到 Agent stream
  │ 旁路：录制 goroutine → asciicast v2 落盘（"o"=输出,"i"=输入,"r"=resize,"m"=marker）
  │ 终端分享旁路：广播给会话订阅者；viewer 输入丢弃
  ↓ ServerMessage{term_in/term_resize}
Agent internal/shell
  │ 按 sid 找到本地 PTY，写入 ptmx；pty.Setsize 调整
  │ PTY 输出 → AgentMessage{term_out}
  ↑ 回传至控制端 → 控制端转发 WS {type:"output", data} → xterm.js
```

- **录像**：控制端对每个 session 开一个 writer，实时追加行：`[t,"o",out]` / `[t,"i",in]` / `[t,"r","COLSxROWS"]`；首行 header 含 `width/height/timestamp/title`。回放：前端用 asciinema-player 或 xterm.js + 时间轴驱动。
- **终端分享**：控制端维护 `session_id → [subscribers]`；Agent 输出 fan-out 给所有订阅者；`controller` 可发输入，`viewer` 输入被丢弃；控制权切换写 `"m"` marker + 审计。
- **Windows**：Agent 用 `UserExistsError/conpty` 实现 `PTY` 接口，注意 ConPTY 死锁坑（通信分线程、关闭前先排空）。


## B.6 部署与配置

> 本节独立拆至 [deploy-release.md](./deploy-release.md)（含 §B.6.5 发版流程与 §B.6.6 提交规范）。

## B.7 后端架构补充（查漏补缺）

> 对照第 3 节需求清单逐项核对后补充的设计点，覆盖数据模型与存储实现。

### B.7.1 补充数据模型

```
# 注册凭证管理
# enroll token 为内存票据（rpc.Registry.enroll，落盘持久化）：一次性、默认 24h 过期，用后即删；无独立持久表。

# 主机登录账号凭证（替代/细化 accounts.credential_ref）
credentials(id, host_id, name, type, secret_enc, created_at, updated_at)
  type: password/key/token；secret_enc = AES-GCM 密文；引用主密钥见 B.6

# 主机登录历史（来自 Agent sysinfo login kind，缓存/归档）
host_login_history(id, host_id, username, src_ip, login_type,
                   login_at, status)                 # status: success/failed

# 统一设置（system/user 双作用域，点分键；旧 term_prefs 表已并入，落库以跨设备一致）
settings(scope, key, value_json)          # 如 user/alice.terminal.theme, user/alice.appearance.theme_mode

# 应用中心（3.7 统一部署入口；模板目录为服务端声明式配置）
# 持久化实体走 apps.Store 的 Application/Deployment（JSONL 落盘），逻辑模型：
applications(id, name, host_id, source_type,        # git | image | template | raw_compose
             template_id, template_params json,
             repo_url, branch, auth_vault_id, auto_deploy, watch_paths,
             build_type, dockerfile, build_context, build_timeout_sec, compose_content,
             image, registry_vault_id, ci_repo,
             mesh_forward_enabled, mesh_forward_host_id, mesh_forward_entry_port, mesh_forward_target_port, mesh_forward_target, # 4层 TCP 组网端口中继
             env_vars json,
             ports json,                              # [{host, container, bind_scope}]，bind_scope: public|mesh
             volumes json, healthcheck_url, container_name,
             adopt_container, adopt_compose_project,
             proxy_domains json,                      # [{domain, cert_id, auto, force_https}]；cert_id 物化实际证书，auto=true 表示服务端自动匹配，force_https=true 时 80 端口 301 跳转 https（默认关闭、80 直接明文访问）
             proxy_mode,                              # local | gateway
             proxy_gateway_host_id,                   # gateway 模式下的网关主机
             proxy_upstream,                          # 127.0.0.1:port 或应用主机 Mesh IP:port
             current_commit, last_deploy_at, created_at)
deployments(id, app_id, commit_hash, commit_message, image_ref, trigger, status,
            started_by, started_at, finished_at, duration_ms, exit_code, error, build_log)
app_triggers(id, app_id, source, delivery_id, ref, commit, actor, outcome, reason, deployment_id, created_at)

# 动态组网
network_nodes(host_id, virtual_ip, status, joined_at)
network_routes(host_id, dest_host_id, type)          # direct/relay
```

### B.7.2 证书挑战验证策略

补充 REST API 清单已并入 `API.md`（证书中心 / 面板证书 / 手动 DNS-01 各节）。本节只保留不在接口契约里的行为规则：

- **挑战验证兼容策略**：普通域名优先 HTTP-01（无需 dns-mng；80 空闲时签发流程临时监听，80 被应用反代占用时由反代上的临时转发 vhost 把挑战代理回面板直连地址——共享注册表 + `cert.ServeSharedHTTP01`，中间件位于安全守卫之前）；80 端口不可用或 HTTP-01 失败时回退 DNS-01（需配置并启用 dns-mng 自动添加解析）；通配符域名仅支持 DNS-01；IP 标识（RFC 8738）仅支持 HTTP-01（DNS-01 对 IP 无效，手动 DNS-01 拒绝 IP）。
- **跨方式回退**：仅在「仍有其他可用验证方式」时发生，整单换方式重试至多一次（失败的挑战会毒化授权，回退必须重新下单）；显式锁定单一方式或本就只有一种方式可用时，失败直接以真实原因终止（挑战触发非 2xx 即报错并携带 CA problem 文档，不再空等 10 分钟轮询后丢弃原因；也不再以空求解器集重下一张必败订单）。
- **dns-mng present 不带 ttl**：只传 fqdn + value，由 dns-mng 落到各 provider 自身的默认值（tencentcloud 600 / cloudflare 1=自动 / huaweicloud 300 / desec 3600 …）。固定 TTL 无法对所有厂商合法：旧实现硬编码 300 会被腾讯云 DNSPod 免费套餐以 `LimitExceeded.RecordTtlLimit`（最小 600）拒绝，导致 DNS-01 全流程失败。
- **手动订单状态机**：`awaiting_dns → verifying → done | error`；本地先做 15s DNS TXT 预检查（未传播不通知 CA，避免浪费验证次数；预检查直接问公共递归解析器 `dns01PublicResolvers`，任一见到记录即通过，只有当全部公共解析器不可达时才回退本机系统解析器——系统 stub 解析器会缓存添加记录之前的 NXDOMAIN 到 SOA TTL 之后，用它预检会把已全球生效的记录误判为未生效）；error 分两种：预检查/网络/超时失败可直接重新确认（terminal=false，TXT 记录不变）；CA 终态判定（authorization invalid/expired）则 terminal=true，同一订单不可重试、必须新建订单。订单落盘 2 小时 TTL；verifying 中服务重启会转为可重试的 error（不会卡死），面板内存任务不持久化、重启后需重新发起。
- **签发弹窗验证方式**：签发弹窗与面板一键签发均提供「验证方式」显式选择（自动 / HTTP-01 / DNS-01 / DNS-01 手动解析），显式指定后不再自动回退。
- **DNS-01 自动验证机制**（批量呈现 + 权威 NS 传播预检 + 统一延迟清理）：见 §3.7「RFC 8555 批量呈现、权威 NS 传播预检与统一延迟清理」。

### B.7.3 协议补充

- **DockerOp/DockerEvent**：`op` 含 `ps/ps_all/images/start/stop/restart/rm/logs/inspect/remove_image/prune_images/pull/run/system_df/system_prune/volume_prune/prune`；Agent 侧 shelling out to the docker CLI 执行（`agent/internal/docker/docker.go`，带进程组隔离与超时整树清理；只读清单/统计类 `ps`/`ps_all`/`images`/`ps_images`/`system_df` 在 Agent 侧按信号量串行执行并做并发同操作 singleflight 合并、写操作前后失效，避免并发拉起多实例或锁竞争导致内存与磁盘读飙升；`ps` 与 `ps_all` 使用剔除 `.Size` 的显式字段 JSON 模板 `psJSONFormat`，避免 Docker CE 24.x 下 `{{json .}}` 触发 daemon 全量遍历容器 overlay2 可写层造成数十秒卡顿与内核 slab/RSS 暴涨；`Docker.vue` 同时顺序拉取 `loadAll` 与 `ps_all`、切到镜像页签按需补 `ps_all` 并兼容 `podman-docker` 返回形态；服务端 `formatDockerPayload` 对 `ps`/`ps_all`/`images` 统一按数组规范化）。`ps_all` 跑 `docker ps -a --format <psJSONFormat>` 供镜像表「使用状态」列判断镜像是否被任意容器引用（含已停止容器）；只读，不审计，30 秒超时。`system_df` 跑 `docker system df --format {{json .}}` 供深度清理预览；`system_prune`（`prune` 为别名）是复合操作，按容器（带 `label!=watchman.app` 过滤，保护应用中心纳管的已停止容器与 -prev 回滚容器）→ 镜像 `-a` → 网络 → 构建缓存 `-a` 顺序执行，返回 `{"steps":[{"name","reclaimed"}]}`；`volume_prune` 单独清理未使用卷（深度清理弹窗里默认关闭的可选项）。三者与 pull/run 同取 5 分钟超时（服务端 `dockerOpTimeout` 与 Agent `opTimeout` 同步）。`run` 的参数走 `DockerOp.args_json`：`{"name":"...","ports":["hostPort:containerPort"],"volumes":["/host:/container"],"env":["KEY=VALUE"],"restart_policy":"no|on-failure|always|unless-stopped","command":["arg1","arg2"]}`，空值条目跳过；**每个字段先过字符白名单正则（容器名/端口/卷/环境变量键/重启策略/镜像引用，拒绝以 `-` 开头等伪装 docker flag 的载荷）再进 argv，exec 不走 shell**；镜像缺失由 docker CLI 自动拉取，故 `pull/run` 的服务端下发与 agent 执行均取 5 分钟超时。`logs` 的参数同样走 `args_json`：`{"tail":200,"since":"24h","timestamps":true}`（`tail` 1~10000 默认 200；`since` 空或 `all` = 不传 `--since`，其余只接受 `数字+smhd` 的 duration；非法值直接失败、不拼进 argv；容器名为空或以 `-` 开头同样拒绝；老 Agent 忽略 `logs` 的 `args_json`、恒返回 `--tail 200`；服务端 `dockerCall` 对 `logs` 固定返回 `{"ok":true,"raw":<docker logs 原文>}`，不做结构化 `data` 包装，前端按行渲染/着色/搜索/导出，`ps`/`ps_all`/`images` 仍做数组规范化）。`logs` 的原文是容器 stdout 与 stderr 合并：docker CLI 把容器 stderr 分流到自身 stderr，Agent 侧对 logs 单独走合并抓取（其余 op 只抓 stdout，stderr 混入会污染 `ps`/`images` 的 NDJSON 解析）；老 Agent 只抓 stdout，写 stderr 的应用日志（如 Go 默认 log）在老 Agent 上继续缺失，直至 Agent 升级。`CleanupRequest`/`CleanupEvent`（系统清理执行，`cleanup` 字段）：`categories` 为 `apt_cache/journal/tmp_stale/logs_old` 子集（服务端与 Agent 双重白名单校验，空/未知/重复直接拒绝）；`apt_cache` 是历史 id，语义为「主机自身的包管理器缓存」，按 `/etc/os-release` 判定发行版族后选固定 argv：Debian 系跑 `apt-get clean`；RHEL 系优先 `dnf clean all`（量 `/var/cache/dnf` 与 dnf5 的 `/var/cache/libdnf5`，两者存在则求和）、无 dnf 时回退 `yum clean all`（量 `/var/cache/yum`，`test -x` 探测，两个都没有则该步明确报错），其余系统整个请求直接拒绝。journal、临时文件、旧日志三类与发行版无关，argv 为 `journalctl --vacuum-size=500M --vacuum-time=7d`、`find /tmp /var/tmp -type f -atime +10 -delete`（跳过 systemd 私有目录）、`find /var/log -type f -name '*.gz' -mtime +30 -delete`；每步前后量用量算回收量，单步失败不中断其余步，结果为 `{"steps":[{"name","reclaimed","ok","error"}]}`。预览走 sysinfo `cleanup` kind（只读，不审计，缓存类别的标题/描述按发行版族显示 APT 缓存或 DNF/YUM 缓存），执行走系统清理接口（见 API.md「Docker」），高危审计，5 分钟超时。
- **终端 PTY 启动（shell 带参数与启动失败回显）**：`TerminalOpen.shell` 可带参数——容器终端下发的是 `docker exec -it <容器> /bin/sh` 整行；Agent 按 shell 词法（空白分隔、单/双引号与反斜杠转义）拆成命令与参数后直接 exec，不走 shell 解释，单字 shell（如 `bash`）行为不变；Windows 沿用 ConPTY 命令行字符串语义。PTY 启动失败时 Agent 把错误文本作为该会话的终端输出回传、随后以空输出标记会话结束，面板显示错误而不是静默挂起（此前失败只记一条 WARN，浏览器侧一直显示已建立、按键还被转发到不存在的会话）。
- **安全扫描（基线/入侵痕迹/漏洞检查）**：`ScanRequest(type, rule_set)` / `ScanProgress(progress, done, findings_json, report_ref)`，走 exec + 结果回传，不引入新通道。
- **Agent 自更新**：新增 `UpgradeRequest(version, url, sha256)` / `UpgradeProgress`，控制端可下发升级，Agent 校验签名后热更新（解耦发布）。升级签名密钥由控制端启动时从 `vault-pass` 经域分隔 SHA-256 派生 Ed25519（重启稳定、无需新密钥文件，`api.InitSigner`），公钥 hex 经版本接口的 `upgrade_pubkey`（见 API.md「系统备份 / 恢复 / 升级」）公开；agent 安装脚本自动带上 `-upgrade-pubkey`，agent 验签（未配置则跳过，只校验 sha256）。下载 URL 走面板对外地址统一解析（绑定域名 → 请求 Host，解决反代/NAT 下 Host 不可信）。升级进度判定只认 stage：`UpgradeProgress.Error` 仅在 stage 为 `error` 时表示失败，非 error 阶段的 Agent 不得往 Error 字段填状态文案、服务端也不得把非 error 阶段的非空 Error 当失败处理（此前状态文案曾导致每次单台升级都在格式校验步骤被误判失败）。**Windows 试运行自检必须带可执行扩展名**：升级/安装的暂存二进制名都没有可执行后缀（`watchman-agent-new-<纳秒>`、安装器的 `watchman-agent.exe.downloading`），而 Windows 的 `CreateProcess` 按文件扩展名挑选可执行映像，`os/exec` 对扩展名不在 `PATHEXT` 的文件一律回 `executable file not found in %PATH%`——文件明明存在、输出为空，Windows 主机因此卡在「-version 试运行自检」这一步无法升级。修复收敛在唯一执行层 `internal/binval`：`SmokeTest` 在 Windows 上先把文件硬链接为同级 `<暂存名>.exe`（不支持硬链接的文件系统回退为复制），用该路径执行 `-version`，结束后删除链接；暂存名本身保持原样（后续还要 rename 落到正式路径）。Agent 升级、控制端在线自升级、安装器与上传二进制自检共用这一层，无需各自改名。注意这是自举缺陷：仍在跑旧版 Agent 的 Windows 主机无法靠自身升级拿到修复，需在该主机一次性手动替换/重装 Agent，之后升级链路才恢复正常。
- **Agent 卸载**：`UninstallRequest(remove_data)`（proto field 15）。三条路径：① 控制端解绑：删除主机接口（见 API.md「主机」）带 `uninstall_agent=true`（adminOnly），在线则下发卸载指令并等 agent 下线（15s 超时），离线直接 409（记录不删，提示先上线或去掉勾选）；超时未下线仍删记录但返回 `warning`。② agent 自卸载：`agent/internal/uninstall`，Linux 先 `signal.Ignore(SIGINT/SIGTERM)` 保命（**绝不能 `systemctl stop` 自己**：stop 的 SIGTERM 会杀死当前进程使清理中断；忽略信号后 stop 又会卡到 TimeoutStopSec 才被 SIGKILL），只做 disable + 删 unit + daemon-reload（unit 删掉后 systemd 即便 Restart=always 也无法重启已不存在的 unit）→ 删自身二进制 → remove_data=true 才删 data dir（路径须含 watchman 且非系统根目录）；sysvinit 同理只删脚本不 stop。Windows 删 Scheduled Task `WatchmanAgent`（安装脚本注册的是计划任务**不是** Windows service，`sc.exe` 找不到对象；`schtasks /Delete` 只删任务定义不杀当前运行实例）+ 延迟 cmd 自删（运行中 exe 删不掉，remove_data=false 时不拼 rmdir）。③ 安装脚本：`bash -s -- uninstall` / 落盘后 `& $f -Uninstall`（管道给 iex 传不了 switch 参数），停服务、删二进制与数据目录。

### B.7.4 安全与运维补充

- **备份/迁移**：控制端备份与恢复见 §3.12「控制端备份与恢复工程约定」（异步任务、64 GB 上限、S3 副本、跨机密钥延续）。
- **enroll token 管理**：一次性、可过期、可吊销（`revoked` 标志 + 删除即失效）；一机一 token，注册成功后 `used_at` 置位并失效；防止 token 被多次复用注册。
- **凭证加密**：`credentials.secret_enc` 用 AES-GCM，主密钥来自 `WATCHMAN_MASTER_KEY` 环境变量（B.6）；主密钥轮换需提供 re-encrypt 命令。
- **凭证脱敏与按需查看**：常规响应（列表 / 单条 / 创建与更新回执）中 `secret` 永不回传，仅返回 `has_secret: true`；明文唯一出口是管理员显式调用的 `POST /vault/credentials/:id/secret`（adminOnly + 高危审计 `vault_secret_reveal`，与 AI API Key / 证书私钥明文查看同惯例；用 POST 是因为共享审计中间件跳过 GET），每次查看各落一条审计。前端详情弹窗默认掩码，点「查看密钥」才拉取明文，可复制 / 隐藏，重新打开详情即清空。
- **JWT**：access token 有效期 24h，无 refresh token；写操作记 `audit_logs`。
- **数据保留与清理**：指标数据由 janitor 按 7 天固定保留期清理（每小时跑一次）；审计日志与会话录像无自动清理。

### B.7.5 可观测性（控制端自身）

- 健康自检接口（见 API.md「系统备份 / 恢复 / 升级」）：自检 DB、AI provider 可达性、在线 Agent 数、磁盘占用、录像/DB 体积。
- 结构化日志（`log/slog`）。

至此后端架构覆盖：目录结构、通信协议、数据模型、REST API、终端通路、部署配置、安全运维、可观测性、数据卷备份恢复与应用跨机迁移，以及 Docker 容器管理、应用中心全生命周期、动态组网、Mimosa 安全扫描、证书自动化轮换与 Agent 在线更新的完整工程实现。

