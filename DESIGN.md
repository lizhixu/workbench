# 前端设计文档（Web Console - 牧云主机管理助手 / 云堡垒机）

> **规范基准声明**：本设计文档全量整合并严格对齐后端与需求主文档 `AGENTS.md`。系统的核心目标为「自部署、自己掌控、永久可用、不依赖第三方 SaaS」。所有功能范围、数据契约、接口命名、权限模型与 AI 增强逻辑均**以 `AGENTS.md` 为唯一权威标准**。前端完整承载双层多页签、双侧边栏、顶部状态横幅与 4-宫格监控等云原生 UI 布局体系。

---

## 1. 产品定位与技术栈规范

### 1.1 产品定位 (与 Agent.md 1 对齐)
自托管的 Web 控制台 + 被管主机 Agent，Agent 主动反向出向回连控制端（gRPC over TLS/443），被管主机零开放端口。控制端构建产物经 `go:embed` 嵌入 Go 单二进制，前端通过同源 `/api/v1` 调 REST、`/api/v1/ws/*` 走 WebSocket。

### 1.2 前端技术栈 (与 Agent.md A.2 对齐)

| 层 | 选型 | 详细说明 |
| --- | --- | --- |
| 框架 | Vue 3 + `<script setup>` + TypeScript | 组合式 API，Strict TypeScript 类型检查 |
| 构建 | Vite 5 | 开发 HMR 代理；生产构建产物打包至 `dist/` 供 Go Embed |
| UI 库 | **Naive UI** (暗色/亮色双原生主题) | 主体 UI 组件库，原生 TypeScript 良好支持 |
| 路由 | Vue Router 4 | 路由守卫 + 顶部 Multi-Tab 工作区状态联动 |
| 状态管理 | Pinia | Workspace 标签 / Auth / Hosts / Messages / Sessions / Settings |
| 请求库 | Axios + 统一拦截器 | baseURL `/api/v1`，JWT Bearer Token 注入与 401 自动刷新 |
| WebSocket | 原生 WebSocket + 自动重连客户端 | 用于在线终端流、文件分片传输、消息日志与实时心跳推送 |
| Web 终端 | `@xterm/xterm` + `fit` + `webgl` + `search` + `web-links` | 堡垒机标准终端，支持 CJK / IME 及自适应尺寸 |
| 监控图表 | ECharts 5 (`echarts/core` 按需加载) | 4-宫格资源监控曲线、资产统计仪表盘 |
| 录像回放 | `asciinema-player` (v2 cast 格式) | 会话审计终端回放、时间轴 Scrubbing 与 Marker 标注 |
| 代码编辑器 | Monaco Editor (`@guolao/vue-monaco-editor`) | 文件在线编辑、文本预览、 Monaco Diff 模式 (按需懒加载) |
| 图标库 | `@vicons/ionicons5` / `@vicons/tabler` | Naive UI 官方 Icon 体系 |
| 辅助工具 | `@vueuse/core`、`dayjs`、`lodash-es` | 响应式 utils、时间格式化与高频操作防抖/节流 |

---

## 2. 目录结构与模块划分 (与 Agent.md B.1/B.4 对齐)

```
web/
├── index.html
├── vite.config.ts            # 开发代理 /api → http://localhost:443
├── tsconfig.json
├── package.json
└── src/
    ├── main.ts
    ├── App.vue
    ├── router/
    │   ├── index.ts          # 路由配置、全局守卫、Tab 状态拦截
    │   └── routes.ts         # 路由表定义
    ├── api/                  # REST API 客户端 (与 Agent.md B.4 对齐)
    │   ├── http.ts           # Axios 实例、请求/响应拦截器、JWT 逻辑
    │   ├── auth.ts           # /auth/login
    │   ├── hosts.ts          # /hosts、/hosts/enroll、/hosts/:id、批量执行、主机级 docker/files/sysinfo/terminals/exec、/sessions、/system/health
    │   ├── apps.ts           # /apps CRUD/部署/回滚/迁移/升级、卷备份、/apps/catalog、/apps/inspect-repo
    │   ├── groups.ts         # /groups、/groups/:id/users、/me/groups
    │   ├── users.ts          # /users、/users/:username/{password, role, reset-password}
    │   ├── commands.ts       # /commands（常用命令库）
    │   ├── alerts.ts         # /alerts/rules、/alerts/events、/alerts/webhook
    │   ├── audit.ts          # /audit
    │   ├── ai.ts             # /ai/config、/ai/chat、/ai/nl2command、/ai/diagnose、/ai/analyze-exec、/ai/plan、/ai/ops-reports、/ai/app-draft、/ai/app-chat、/ai/models、/ai/test
    │   ├── scan.ts           # /scans、/hosts/:id/scans、/ai/scan-report
    │   ├── certs.ts          # /certs、/certs/accounts、/certs/presets、面板证书 /system/panel-cert
    │   ├── vault.ts          # /vault/credentials
    │   ├── settings.ts       # /settings、/me/settings、/version
    │   ├── backup.ts         # /system/backup、/system/backups、/system/restore
    │   ├── snapshots.ts      # /backups/jobs、/backups/s3-targets
    │   ├── network.ts        # /network/nodes、/network/config
    │   ├── tunnels.ts        # /tunnels/mine、/tunnels/client-info
    │   ├── git.ts            # /git/providers、/git/github、/github-app
    │   ├── policy.ts         # /policy/command
    │   ├── upgrade.ts        # /system/upgrade、/system/upgrade-agents、/system/check-update
    │   └── types.ts          # TS DTO 类型契约 (与 Agent.md B.3 数据模型 100% 对齐)
    # WebSocket 无独立目录：连接在 TerminalSession.vue / SharedTerminal.vue 内直连建立，文件分片传输在 FileManagerPane.vue
    ├── stores/               # Pinia 状态管理
    │   ├── auth.ts           # 用户 token, role (admin/operator/viewer), 组别 Scope
    │   ├── workspace.ts      # 顶部 Multi-Tab 导航工作区状态
    │   ├── hosts.ts          # 主机列表、实时状态 (WS 推送更新)
    │   ├── notifications.ts  # 告警事件列表与未读计数
    │   ├── settings.ts       # 全局主题与 /me/settings 同步
    │   ├── termPrefs.ts      # 终端偏好（主题/字体/shell），经 /me/settings 的 terminal.* 键同步
    │   └── systemUpdate.ts   # 系统升级检查与在线升级状态
    ├── composables/          # 组合式 Hook (useCertIssuance, useIsMobile, useTablePagination)
    ├── components/
    │   ├── layout/           # AppShell.vue（应用壳：顶栏 + Tab + 侧栏）
    │   ├── host/             # 主机详情页签：FileManagerPane、MetricsPane、SysInfoPane、TerminalPane、TerminalSession、HostNetworkPane、HostHeaderBanner、MessageListPanel、HostBillingModal
    │   ├── terminal/         # RemoteAssistModal.vue、TerminalAiCopilot.vue
    │   ├── tunnels/          # OpsTunnelModal.vue
    │   ├── ai/               # AiCallTrace.vue（AI 调用链路展示）
    │   ├── apps/             # AppAiAssistant、AppMigrateModal、AppRuntimeLogs、AppTopologyPreview
    │   ├── cert/             # CertManager、CertLogModal、CertTimeSettingsModal
    │   └── common/           # CodeEditor.vue（CodeMirror 6 编辑器）、OsLogo.vue（系统 logo）
    ├── views/
    │   ├── auth/Login.vue
    │   ├── hosts/
    │   │   ├── HostList.vue            # 主机列表 (包含左侧分组树 + 实时消息流)
    │   │   └── HostDetail.vue          # 主机详情 (固定顶部状态栏 + 左侧二级 Icon 导航；页签见 hostTabs.ts)
    │   ├── hosts/tabs/
    │   │   ├── SystemCleanup.vue       # 系统清理页签
    │   │   └── Vulnerabilities.vue     # 服务器漏洞与安全基线
    │   │   # 其余页签（文件/监控/系统状态/终端/Docker/组网）用 components/host/*Pane.vue；CloudAssets.vue、Overview.vue 为无人引用的死文件
    │   ├── apps/
    │   │   ├── AppList.vue            # 应用中心列表
    │   │   ├── AppCreate.vue          # 统一创建入口（模板/单镜像/Compose/Git）
    │   │   └── AppDetail.vue          # 应用详情（部署历史/域名反代/拓扑）
    │   ├── exec/BatchExec.vue          # 批量命令推送与常用命令库
    │   ├── audit/
    │   │   ├── AuditList.vue           # 系统全量操作审计日志
    │   │   └── SessionList.vue         # 会话审计列表 + asciinema 回放
    │   ├── alerts/AlertList.vue        # 消息中心（消息列表 + 规则 CRUD + 通知订阅 + Webhook）
    │   ├── groups/GroupList.vue        # 分组树 + 主机/用户授权 (双视角)
    │   ├── users/
    │   │   ├── UserList.vue            # 用户管理与 RBAC 角色分配
    │   │   └── ChangePassword.vue      # 修改密码
    │   ├── ai/
    │   │   ├── AiChat.vue              # AI 智能运维助手
    │   │   └── OpsReport.vue           # AI 运维巡检报告
    │   ├── settings/SettingsLayout.vue # 设置中心壳 + 12 个 section（见 sections.ts）
    │   ├── network/NetworkList.vue     # 动态组网节点列表
    │   ├── vault/CredentialList.vue    # 凭据保险库
    │   ├── certs/CertList.vue          # 证书中心
    │   ├── snapshots/SnapshotList.vue  # 快照备份
    │   ├── docker/Docker.vue           # Docker 容器与镜像管理（观测运维；部署走应用中心）
    │   ├── files/FileManager.vue       # 独立文件管理页
    │   └── terminal/SharedTerminal.vue # 终端分享页
    └── styles/               # 主题 CSS 变量 (dark & light)
```

---

## 3. 路由设计与导航守卫 (与 Agent.md 3 & B.4 对齐)

### 3.1 路由映射表

```
/login                                  Login.vue（公开）
/share/terminal                          SharedTerminal.vue（终端分享）
/                                       → /hosts
/hosts                                  HostList.vue（主机列表与消息流）
/hosts/:id                              HostDetail.vue（主机详情页壳；页签由 ?tab= 切换，见 hostTabs.ts）
/batch-exec                             BatchExec.vue（批量推送命令）
/files/:id                              FileManager.vue（独立文件管理页）
/sessions                               SessionList.vue（会话历史与回放）
/audit                                  AuditList.vue（操作审计）
/alerts                                 AlertList.vue（消息中心：列表/规则/订阅/Webhook）
/vault                                  CredentialList.vue（凭据保险库）
/network                                NetworkList.vue（动态组网；/networks 重定向至此）
/apps                                   AppList.vue（应用中心列表）
  ├ /apps/create                        AppCreate.vue（统一创建：模板/单镜像/Compose/Git）
  └ /apps/:id                           AppDetail.vue（应用详情与域名反代）
/certs                                  CertList.vue（证书中心）
/snapshots                              SnapshotList.vue（快照备份）
/docker/:id                             Docker.vue（Docker 管理）
/groups                                 GroupList.vue（分组与权限）
/users                                  UserList.vue（用户管理）
/settings                               SettingsLayout.vue（设置中心，?s= 切 section）
/ai/chat                                AiChat.vue（AI 智能助手）
/ai/report                              OpsReport.vue（AI 运维巡检报告）
```

### 3.2 导航守卫与权限模型 (与 Agent.md 3.13/3.14 对齐)

- **路由拦截**：`router.beforeEach` 校验 JWT。如 JWT 缺失跳转 `/login`；如无主机访问权限（按 `user_groups` 组别 Scope 过滤）跳转 `403` 页面。
- **角色限制 (`meta.minRole`)**：
  - `admin`：可访问 `/users`、`/settings` 中的 AI 大模型配置与系统备份。
  - `operator`：可执行主机控制、终端操作、文件写操作、批量推送命令。
  - `viewer`：仅读视角，禁用写操作按钮（UI 呈 disabled 或隐藏）。
- **Workspace 多页签联动**：任何路由切换均自动调用 `workspaceStore.openTab()`，在顶部 Header 多页签中维持激活 Tab。

---

## 4. 界面布局架构（与 Agent.md 交互对齐）

系统支持**暗色模式 (Dark Theme)** 与 **亮色模式 (Light Theme)** 的双原生主题。

### 4.1 全局界面 Wireframe 架构

```
┌────────────────────────────────────────────────────────────────────────────────────────┐
│ 顶部导航栏 (Top Header Bar)                                                              │
│ [Logo] 牧云主机管理助手 │ [Tab 1: 牧云主机助手] [Tab 2: 系统设置] [Tab 3: game-pc ✖] ...   │ (版本进阶 · 讨论区 · 帮助 · ⚙ 设置 · ☀/🌙 主题 · 用户)  │
├────────────────────────────────────────────────────────────────────────────────────────┤
│ 页面主体 (Main Viewport)                                                                │
│                                                                                        │
│ 模式 A: 【主机列表页布局】                                                               │
│ ┌──────────────────────┬─────────────────────────────────────────────────────────────┐ │
│ │ 左侧双栏 Panel        │ 右侧主工作区 (Host Table Area)                              │ │
│ │ ├─ 分组树 Workspace  │ ┌─────────────────────────────────────────────────────────┐ │ │
│ │ │  Monster的个人空间 │ │ 筛选栏: 快速搜索🔍 | 共 15 台主机 | [绑定主机] [推送命令] [↻] │ │ │
│ │ ├─ 实时消息列表 99+  │ ├─────────────────────────────────────────────────────────┤ │ │
│ │ │  • 主机上线 game-pc│ │ 主机表格 Host Table                                       │ │ │
│ │ │  • 主机离线 nas    │ │ [主机/OS]  [状态/开机时长]  [CPU/内存配置]  [公网/内网 IP]  │ │ │
│ │ └────────────────────┴─────────────────────────────────────────────────────────┘ │ │
│                                                                                        │
│ 模式 B: 【主机详情页布局】                                                              │
│ ┌────────────────────────────────────────────────────────────────────────────────────┐ │
│ │ 顶部固定主机状态横幅 (Host Header Banner)                                             │ │
│ │ [🖥️ game-pc | Ubuntu 20.04]  CPU: 16核 | 内存: 15.6GB  内网: 172.20.69.191 | 外网...  │ │
│ │ 状态: [已开机 10天22小时]                                                  电源控制 [⏻]│ │
│ ├───────────┬────────────────────────────────────────────────────────────────────────┤ │
│ │ 左侧二级  │ 右侧内容工作区 (Sub-Module Content Pane)                                │ │
│ │ 图标导航  │                                                                        │ │
│ │ 📊 监控   │ 1. Overview: 4-宫格实时/历史图表 (CPU/内存/网络/磁盘)                   │ │
│ │ 📋 进程   │ 2. Sysinfo: 进程清单/网络端口/系统账号/登录历史                        │ │
│ │ 🚢 容器   │ 3. Docker: 容器列表/镜像管理                                           │ │
│ │ 📁 文件   │ 4. Files: 面包屑路径 / 导航工具栏 / 虚拟文件表                          │ │
│ │ 🛡️ 漏洞   │ 5. Terminal: 多 Shell Tab + [远程协助] 授权弹窗                        │ │
│ └───────────┴────────────────────────────────────────────────────────────────────────┘ │
└────────────────────────────────────────────────────────────────────────────────────────┘
```

---

## 5. 前端状态管理设计 (Pinia Stores)

### 5.1 `authStore`
- `token` / `refreshToken`：存储 JWT。
- `user`：`{ id, username, role, email }`。
- `groupScopes`：当前用户有权访问的 `group_id` 集合。
- actions: `login()`, `logout()`, `can(action, scope)`。

### 5.2 `workspaceStore`
- `activeTabKey`：当前激活页签的 Key (如 `/hosts/game-pc`)。
- `tabs`：`Array<{ key: string, title: string, path: string, icon?: string, closable: boolean }>`。
- actions: `openTab()`, `closeTab()`, `switchTab()`。

### 5.3 `hostsStore` (与 Agent.md 3.1 & B.2 实时心跳对齐)
- `list`：主机对象列表（包含 `agent_id`, `hostname`, `os`, `arch`, `distro`, `status`, `last_seen_at`, `uptime_str`, `internal_ip`, `external_ip`, `location`, `tags`）。
- **实时同步**：订阅 WebSocket `host_status` 事件，收到 Agent 上/下线或心跳变更时增量更新指定行，无须重刷列表。

### 5.4 `notificationsStore`
- `events`：告警事件列表（`AlertEvent[]`，来自 `/alerts/events`）。
- `unreadCount`：未读消息计数 (如 `99+`)。

### 5.5 终端会话状态（组件内状态，无独立 store；与 Agent.md 3.5 & B.5 终端与分享对齐）
- 多标签终端状态在 `TerminalPane.vue` 内维护（`tabs: TermTab[]`，含 `sid` / `hostId` / `shell` / `status`）。
- 远程协助状态在 `TerminalPane.vue` / `RemoteAssistModal.vue` 内维护。

### 5.6 `settingsStore`
- `theme`：`'dark'` | `'light'` | `'auto'`。
- 终端偏好由独立的 `termPrefs` store 维护（`{ theme, defaultShell, fontFamily, fontSize }`，经 `/me/settings` 的 `terminal.*` 键拉取并同步）。
- AI 配置不在 settingsStore 里：`AiConfig.vue` 直接调 `/ai/config`（见 `api/ai.ts`）。

---

## 6. 功能模块与页面详细设计 (完整涵盖 Agent.md 需求)

### 6.1 主机绑定与列表管理 `/hosts` (与 Agent.md 3.1 & B.7.2 对齐)

#### 功能点
- **一键绑定**：点击顶栏「绑定主机」按钮，弹出 Modal，显示控制端生成的安装命令（内含 `enroll_token`）：
  - Linux: `curl -fsSL https://console.example.com/install?token=xxx | bash`
  - Windows: 提供 `.exe` 安装包下载链接与 Token 填入说明。
- **双侧边栏布局**：
  - **左侧组别树**：显示 Workspace 分组结构及主机计数 (`Monster的个人空间 15`)。
  - **左侧消息列表 (`消息列表 99+`)**：实况推送日志（如 `• 主机上线 - game-pc (115.205...) 2024-10-21 19:53`）。
- **右侧主机表格**：
  - 展示 `主机` (OS 图标 + 主机名 + 系统发行版如 `Ubuntu 20.04.4 LTS` / `CentOS 7` / `Windows 11`)。OS 图标为发行版官方全彩 logo（`OsLogo.vue`：Devicon original 覆盖 12 个品牌，其余用 Simple Icons 单色路径填品牌色或随主题色；openEuler 用官网 SVG 裁出的官方符号；Alibaba Cloud Linux 用阿里云 logo（Simple Icons alibabacloud，#FF6A00）；Anolis / OpenCloudOS / 麒麟无任何 SVG 来源，沿用旧手绘字形——前两者官方 PNG 已存 `~/workspace/oslogo-assets/`，待定），无圆底徽章，列表与详情横幅内尺寸 28px。
  - `状态` (在线绿 Pill `已开机 10天22小时` / 离线红 Pill `当前已离线`)。
  - `配置` (硬件规格 `CPU 16核(x64)`, `内存 15.6 GB`)。
  - `IP` (双 IP 独立展示：`内 172.20.69.191`，`外 183.159.65.120 (浙江省-杭州市)`).
  - `操作`：快捷启动终端、管理文件、解绑/卸载 Agent。

---

### 6.2 4-宫格资源监控 `/hosts/:id/overview`（与 Agent.md 3.2 对齐）

#### 功能点
- **模式切换与时间选择**：
  - 模式 Segmented Radio: `实时` | `历史`。
  - 历史模式 DatePicker (`2024/10/31`) + TimePicker (`07:00`) + 快捷跨度 (`+1小时`, `+1天`)。
- **4-宫格监控网格 (2x2 Grid Layout)**：
  1. **CPU 监控**：显示 CPU 核心数 `16 Core`，绘制 CPU 使用率趋势曲线，叠加告警阈值虚线。
  2. **内存监控**：显示内存 `15.6 GB`，绘制柱状/面积图，悬浮 Tooltip 显示精准时间与容量 (`2024-10-31 07:10:00 内存 1.4 GB`)。
  3. **网络吞吐**：提供子切换 `双向` | `上传` | `下载`；双向吞吐柱状/折线图。
  4. **磁盘吞吐**：提供子切换 `双向` | `读取` | `写入`；Tooltip 交互显示读写速率 (`读取 0.0 B/s / 写入 629.3 KB/s`)。
- **挂载点容量**：展示各磁盘挂载点 (`/`, `/data`) 的已用与总量进度条。
- **硬盘使用率**：资源监控页顶部快捷指标条新增「硬盘」芯片（排在 Swap 之后），汇总全部挂载点的已用与总量（`已用 / 总量 (百分比)`，与 Swap 芯片同款），启动分区 `/boot`、`/boot/efi` 不计入汇总（宝塔同款口径：启动分区不进硬盘总数）；**同一文件系统只计一次**——同设备的重复挂载（bind mount、btrfs 子卷）与同池的多个 ZFS dataset 共享同一份容量，按 `device`（ZFS 按池容量）去重后再相加，否则总量会成倍虚高；旧 Agent 未上报 `device` 时回落为「容量 + 已用量完全相同」的去重兜底；容量一律按 1024 进制、GB/MB/KB/TB 标签显示，与 `df -h` 对齐；无挂载点数据时显示「暂无数据」。
- **挂载点容量**：资源监控页本月流量卡下方新增「挂载点容量」卡，逐分区列出每个挂载点的已用 / 总量与百分比（进度条，≥80% 红色、≥60% 橙色、其余绿色），按使用率从高到低排序，最满的分区排在最前面；明细列出 Agent 上报的全部挂载点（含 `/boot`、`/boot/efi`，不做汇总去重），容量同样按 1024 进制（GB 标签）显示。卡片不用 NCard，沿用本页流量卡同款样式（`--bg-card-subtle` 底、`--border-color` 描边、6px 圆角、13px/600 标题），内部分区按 2 列排、与上方图表网格对齐。
- **本月流量手动校正**：资源监控页「本月流量」卡片头右侧设「校正」按钮（仅 admin 可见），点开弹窗输入正确的下行 / 上行 GB（预填当前值，与卡片同一口径），保存后 Agent 直接按该值继续累计，卡片立即刷新显示校正后的数字；Agent 离线或版本过旧时校正不生效，保存失败如实报错，不谎报成功。

---

### 6.3 系统状态 `/hosts/:id/sysinfo`（与 Agent.md 3.3 对齐）

#### 功能点
- **子 Tab**：`进程清单` | `网络端口` | `系统账号` | `登录历史` | `防火墙`（Tab 由 HostDetail 在卡片外渲染，§9.5）。
- **进程清单**：展示 `进程名 / PID`、`用户 / UID`、`启动时间`、`CPU` (按点击降序排序 `CPU ↓`)、`内存`、`命令参数` (带展开/收起按钮)。点击操作列可弹出二次确认框「结束进程」。
- **网络端口**：展示 Listening 端口、Proto (TCP/UDP)、监听地址、关联进程 PID 与名称。
- **登录历史**：显示登录用户名、终端类型 (pts/tty)、源 IP 地址、登录时间与状态 (成功/失败)。

---

### 6.4 Web 终端与远程协助 `/hosts/:id/terminal`（与 Agent.md 3.5 & B.5 对齐）

#### 功能点
- **多标签与登录配置**：同一主机支持打开多个终端 Tab (`root@nas:~`, `htop`)；根据登录策略 (全局/单机: 禁止/口令/缺省账号) 自动完成免密/鉴权连接。支持 Windows (PowerShell/CMD)。
- **终端主题与控件**：内置 `Miku`、`Dracula`、`Solarized`、`Monokai` 等终端配色下拉选框。
- **远程协助（Terminal Share）模态框**：
  - 生成连接口令 (如 `2gw937`) 及随机重置按钮。
  - 链接有效期选择 (`5分钟`, `15分钟`, `1小时`).
  - 权限模式单选：
    - `只允许对方观看你的操作` (ReadOnly viewer)
    - `允许对方完全控制你的终端` (FullControl controller)
  - 拥有者可实时查看在线订阅者，并可随时一键切断授权。
- **AI 智能终端辅助条 (Nl2Command)**：在终端底部集成自然语言输入框，输入意图后调用 `/api/v1/ai/nl2command` 生成 Shell 代码块、中文解释与风险等级。高危命令强制要求确认后才注入终端执行。

---

### 6.5 文件管理 `/hosts/:id/files`（与 Agent.md 3.6 & A.5/B.5 对齐）

#### 功能点
- **面包屑路径导航**：顶栏包含 `返回` 按钮、`上级目录` 按钮及可编辑的路径面包屑 (`/ > root >` 或 `/ > tmp >`)。
- **操作工具栏**：`刷新`、`新建目录`、`上传文件`。
- **文件表单**：列出名称 (文件夹/文件图标)、大小 (`34.0 MB`)、用户 (`root`)、属性 (`drwxr-xr-x`, `-rw-r--r--`)、修改时间、操作 (`...` 下拉菜单: 预览/编辑、编辑权限、压缩、重命名、移动、复制、复制路径、删除)。点文件名直接打开文件（点目录名进目录），与菜单的「预览 / 编辑」同一入口。
- **主机顶部信息横幅折叠策略**：从外部直达独立 `/files/:id` 页（`FileManager.vue`）时，上方横幅（`HostHeaderBanner` 传 `:default-expanded="false"`）全端默认收起规格区（只留主机名、系统、在线状态与操作按钮，点展开按钮可展开）；在主机详情 `/hosts/:id` 内的「文件管理」与其他页签共用同一默认策略——**桌面端（>768px）默认展开**、**移动端（≤768px，经 `useIsMobile` 判定）自动默认收起**以保留首屏工作区高度，用户手动切换展开/收起后在同一页签会话内保持其选择。
- **编辑权限**：弹窗按所有者/所属组/其他用户/特殊权限（SetUID/SetGID/粘滞位）勾选读写执行，或直接填八进制值（0–7777），提交后刷新列表属性列；Windows 主机服务端明确拒绝。
- **压缩**：确认后把文件或目录压成同目录下的 `<名>.tar.gz`（纯 Go tar+gzip，符号链接存为链接、不跟随；同名自动加 `-1`/`-2` 序号；拒绝压缩根目录；大目录服务端等 120 秒，超时后后台继续压、刷新后可见）。
- **CodeMirror 6 在线编辑器**：任意 ≤2MB 的文件都可点「预览 / 编辑」，打开前先读前 8KB 按文件内容判定文本还是二进制（UTF-8 BOM 认文本；UTF-16 BOM、含 NUL 字节或非 UTF-8 内容判二进制并拒绝打开），扩展名只决定高亮语言、不决定能否编辑；编辑器行号、查找替换、Tab 缩进、Ctrl+S 保存。
- **分片传输与断点续传**：大文件上传下载走 WebSocket 分片传输 (`256KB~1MB` Chunk)，展示实时进度条，自动基于 SHA256 校验与 `.part` 记录续传。

---

### 6.6 Docker 管理 `/hosts/:id/docker`（与 Agent.md 3.4 对齐）

> Docker 面板定位为运行时观测与运维，不再承担应用部署入口——所有新建服务统一走 6.7 应用中心（`/apps/create`）。

#### 功能点
- **容器管理**：子 Tab `容器`。展示 Checkbox、`状态` (Green Pill `运行中 4月9天` / Red Pill `已停止`)、`名称` (容器名 + ID 如 `plex 2a0a02d23c1`)、`镜像` (`linuxserver/plex:...`)、`资源使用` (`CPU 0.2%, 内存 165.7 MB`)、`暴露端口`、`创建时间`。支持启动、停止、重启、查看日志、一键进入容器终端及批量操作。
- **纳管状态列**：识别容器 `watchman.app=<appID>` 与 `com.docker.compose.project=watchman-<appID>` 标签——应用中心部署的容器显示「应用中心纳管」并可跳转应用详情；标签对应应用已删除显示警告；外部/临时容器如实标注。容器操作列对「外部/临时」及「纳管记录已删除」的业务容器（排除系统反代与中继容器）提供「纳管」入口（仅 `admin`/`operator` 可见），跳转 `/apps/create?host_id=<当前主机>&adopt_container=<容器名>`。
- **部署新应用**：容器页签工具栏的「部署新应用」按钮跳转 `/apps/create?host_id=<当前主机>`（预选目标主机），由应用中心完成创建部署。
- **镜像管理**：子 Tab `镜像`。列表展示镜像 ID、Tag、大小、创建时间、使用状态（使用中/未使用，按是否被任意容器引用，含已停止容器）；支持单个删除、批量清理悬空镜像 (Prune)、拉取镜像（输入 `repo:tag`）；「深度清理」入口带 `docker system df` 预览与分项回收量回显（已停止容器、未使用镜像/网络、构建缓存，可选同时清理未使用卷；应用中心纳管的已停止容器与 -prev 回滚容器受保护不删除）；工具栏提供「镜像加速」入口，支持查看与修改 `daemon.json` 中的 `registry-mirrors`，内置常用国内加速源快捷添加，保存后平滑重载 Docker 守护进程。
- **系统清理（主机详情独立页签，与 Docker 页签并列）**：先预览每类可回收量（包管理器缓存、journal 日志、临时文件、旧日志），勾选后确认执行，分项回显每步回收量；支持 Debian/Ubuntu 与 RHEL 系（CentOS/RHEL/Fedora/Rocky/AlmaLinux 等），缓存行按实际发行版显示「APT 缓存」或「DNF/YUM 缓存」，其余系统直接提示不支持；执行为高危审计操作。
- **一键安装 Docker**：如主机未装 Docker，控制端检测后提供「一键安装 Docker」按钮。按钮为**分体式**——主按钮直接走默认「自动」（点一下就开始装，与加入安装源之前的单次点击等价），右侧箭头下拉只放「官方源 get.docker.com（境外主机推荐）」与「国内镜像源（阿里云 / 华为云 / 清华）」两条显式路径；整颗按钮包进下拉会让「一键安装」退化成两次点击，主次必须分开。主按钮文案与提示必须体现「按主机所在地自动选路」（国内走镜像、国外走官方），不得写成固定优先级或「国内镜像优先」，否则境外主机用户会以为又要白等一轮；显式路径用于用户已知链路情况的场合。安装为服务端内置脚本（脚本按所选源与判定出的区域分支执行，日志首行写明 auto 走了哪条），前端弹窗只消费脚本输出：安装中显示进度提示并**禁止关闭弹窗**（请求在后台继续跑，关掉就没人接结果），成功给出「安装完成」标签并按场景提供「立即重新部署」，失败展示完整 stdout/stderr、**在弹窗内就地给出安装源下拉与「重新安装」**（换源重试不必退出弹窗再找入口），安装请求超时 630 秒（服务端多源尝试预算 600 秒）。文案不得写死单一官方源命令，应说明实际执行的是按安装源选择的脚本。

---

### 6.7 应用中心 `/apps` (与 Agent.md 3.7 对齐)

> 原主机级「应用市场」Tab（`/hosts/:id/apps`）已废弃删除，全部部署能力收敛到全局应用中心。

#### 功能点
- **统一创建入口** (`/apps/create`)：四种正交部署来源——应用模板（Nginx/Redis/MySQL/雷池 WAF/Headscale 等，`GET /apps/catalog` 声明式目录，动态渲染参数表单）、容器镜像（输入 `repo:tag`，支持私有镜像仓库 Vault 凭据与 CI Webhook 自动升级）、Compose 编排（在线 YAML）、Git 源码仓库。支持从 Docker 管理页以 `?host_id=&adopt_container=` 进入「接管既有容器」流程：页面自动调用 `POST /apps/inspect-container` 并以轻量提示条（`NAlert`）展示接管对象、自动选择的模式（标准单容器 → 容器镜像，外部 Compose 栈或高级运行参数 → Compose 编排）、兼容性警告（如匿名卷）及切换期短暂停机提醒，同时自动预填表单。选择 Git 来源时默认为纯 GitHub App 选仓模式（展示单个仓库下拉，支持按安装账号/组织筛选、展示私有/语言标识、自动带出真实默认分支与仓库探测；未授权仓库提供行内跳转调整授权与原地同步），并支持切回「手动 Git 地址 + 凭据金库」以接入非 App 覆盖仓库或 GitLab/Gitee/自建 Git（填入已安装 GitHub App 的仓库 URL 自动识别为 App 托管）。Git 表单正式开放 `build_context`（工作子目录/构建上下文）填写；选定 GitHub 仓库后可一键切换为 **「GitHub Actions 远程构建（零编译部署）」**，以镜像部署 + CI Webhook 落库，避免低配主机本地编译 OOM。模板参数表单按 `env_fields`（进容器环境变量）与 `config_params`（只渲染模板配置文件，如 Headscale 的 `server_url`）两类混排展示；Headscale 的 `server_url` 按可达入口自动预填：已绑域名时优先用域名（该行 HTTPS 开关决定 scheme，启用 HTTPS 需证书就绪后客户端才连得上），未绑域名则用「所选主机公网 IP + 表单里映射的宿主端口」（默认 18090）；模板、主机、域名谁先选都能填上，主机/端口/域名变化时仅在用户未手改的前提下跟随更新（改成别的地址后保持原值），都不可用时留空由用户填写。同模板的「自建 DERP map 地址」为可选输入（逗号分隔，≤4 个），留空只用官方公共中继。
- **端口绑定范围**：每条端口映射可选「公网开放」（绑定 0.0.0.0）或「仅异地组网」（只绑定主机 Tailscale IP，公网不可达），联动展示所选主机的组网 IP。
- **创建时绑定域名**：填写域名与反代模式（节点本地 / 统一网关），每个域名带独立「HTTPS」开关（默认开启，关闭即仅 HTTP、不探测也不签发）；提交依次执行 创建应用 → 一次性下发 Nginx 反代并热加载（缺证书的域名先只开 80 明文，绑定立即生效、页面不等待签发）→ 管理员开启自动签发时由服务端后台为缺失域名签发证书，成功后自动升级为 443 并在详情页展示进度/失败原因；绑定失败不回滚应用。
- **绑定结果与待生效提示**：域名行内展示证书状态（已匹配可用证书 / 暂无证书将先按 HTTP 生效并后台签发 / 仅 HTTP 访问）；当存在缺失域名且数量 ≥2 或本应用已有可自动续签的 ACME 证书时，自动签发区默认选中「不合并（各自独立签发 / 新建独立证书）」，不会默认并入已有证书；用户可按需切换「不合并，各域名独立签发（共 N 张）」、「合并签发为一张新多 SAN 证书」或「并入本应用已有证书（扩签）」（多张候选下拉选择，预览合并 SAN 列表与数量）；详情页存在后台签发中的绑定时在表单上方展示待生效卡片（状态标签 + 域名清单 + 「查看签发日志」，独立多任务时按任务渲染「查看签发日志 #1/#2…」，扩签时明确提示原域名 HTTPS 正常服务；失败态追加失败原因、「重新签发」与证书中心深链），成功升级后卡片自动消失。证书中心批量操作栏新增「合并签发」按钮（仅管理员，勾选 ≥2 张已签发域名证书可用），弹出确认弹窗展示源证书清单、去重合并 SAN 预览（≤100）、ACME 账户/验证方式/备注与「旧证书保留由管理员手动删除」提示，受理后直达实时日志弹窗。
- **应用管理**：应用列表/详情支持部署、升级、回滚（Git 按 commit、Compose 按编排快照、镜像按历史 `image_ref` 快照）、启停、查看构建日志、部署历史、AI 排障诊断；详情页「编辑配置」弹窗完整支持 Git 源字段（分支——App 范围支持实时下拉、仓库地址、Git Vault 凭据、构建模式/路径、`build_context`、构建超时、`auto_deploy` 开关与 `watch_paths`）与 `image` 源字段（镜像地址、私有镜像 Vault 凭据、关联源仓库、CI 自动触发开关）；`template` 源在同一弹窗内提供「模板参数」分区，按 `/apps/catalog` 的 `env_fields` + `config_params` 渲染（必填标星、`is_secret` 用密码框、字段描述走 `feedback` 提示），打开弹窗时惰性拉目录，模板已下线时给出「未找到模板参数定义」提示而不阻断其它字段编辑；保存只提交改动过的参数（`template_params` 整体替换语义），已部署应用由「保存并重新部署」一次性生效；概览页精简自动部署状态为清晰的「GitHub App 托管 / 手动或 CI Webhook」，并针对 CI 联动应用提供「查看 Actions 工作流模板」弹窗（支持复制 `.github/workflows/watchman-deploy.yml`，并支持通过 GitHub App 一键推送 Secrets 与工作流文件到目标仓库，缺失 App 权限时就地提示前往 GitHub 升级授权；推送弹窗提供仓库 / 分支 / Dockerfile 路径 / 构建上下文 / 工作流文件路径 / Secrets 前缀 / 构建参数七项输入，构建上下文预填应用自身的 `build_context`，Dockerfile 在子目录而上下文仍为 `.` 时行内黄条提示改填该目录；后两项与文件路径用于「同一仓库多应用各推各的」——工作流文件名与 Secrets 前缀必须两两不同，手动配置区与 YAML 预览随前缀、文件名、构建参数与缓存 scope 实时联动），同时在「部署历史」工具栏提供「触发诊断（N）」入口，点开右侧抽屉按行查看最近推送与 CI 触发动态（含分支不匹配、`watch_paths` 未命中等跳过理由）；诊断记录不再常驻页签内，避免与高度自适应的部署表争夺纵向空间；健康检查探活失败自动保留旧版本（`-next`/`-prev` 滚动替换）。
- **运行日志页签**（详情页「部署历史」之后，`AppRuntimeLogs.vue`）：容器选择器 + 日志查看器。单容器应用直接显示该容器，多容器 Compose 应用按服务切换（容器清单取 `docker ps`，按 `watchman.app` / Compose 项目标签过滤）；控件含行数（100/200/500/1000）、时间范围（全部/1 小时/6 小时/24 小时/7 天）、时间戳开关、搜索实时过滤、仅错误开关；行渲染按时间戳弱化、错误行红、警告行黄区分；自动跟随（向上滚动暂停、回到底部恢复）与每 2 秒自动刷新（失败保留旧内容）；另有复制全部与下载 `.log`；viewer 角色页签内明示无权。
- **流量拓扑展示**：详情页「域名与反代」页签可视化 `公网用户 → 网关节点 (Nginx/SSL) → Tailscale 内网 → 应用容器`，网关模式下应用主机无需公网 IP。
- **列表运行状态列（批量拉取 + 等高位占位）**：状态列由 `GET /apps-status` 一次取回全部应用状态（服务端并发摊平），前端 15 秒轮询单次请求、在途请求未返回时跳过本轮，页面隐藏时不轮询；首轮状态未就绪时状态格渲染与 `NTag size="small"` 同高（22px）的圆角占位条（透明度呼吸动画，类名 `app-list-state-skeleton`，因由列渲染函数创建须放在非 scoped 样式块），**不得使用 `NSpin`**（其自带 28px 行高会把表格行先顶高、状态回填后再缩回，列表整体抖动）。

---

### 6.8 批量推送命令 `/exec` (与 Agent.md 3.8 对齐)

#### 功能点
- **主机多选**：左侧/弹出框组件 `HostPicker` 支持按分组树勾选多台目标主机。
- **编辑器与常用命令库**：支持 Bash/sh/CMD/PowerShell 类型切换；支持从「常用命令库」下拉加载已保存的脚本；支持上传/输入多行脚本。
- **结果聚合展示**：执行完成后按主机一行渲染主机名、stdout、stderr、exit_code 及耗时 (ms)，卡头给出成功/失败台数与「复制全部」；复制单条与复制全部都按 stdout / stderr / error 分段拼接（同时存在时不丢 stderr），超时/离线行的退出码与耗时显示「—」，不会误读成执行成功；耗时超过 1 秒改用 `s` 单位。输出列走固定宽度 + 限宽断行 tooltip（§9.4），超长单行不会被弹层裁掉，多行脚本输出在弹层内保留换行并限高滚动。主机选择表与结果表都按 §9.4 用 `flex-height` 撑满剩余视口（命令编辑卡按内容定高，两张表上下均分余量，表头固定、仅数据区滚动），两张表卡的内容区都经 `.card-inner` 补回 16px 内边距、表格与卡头左右对齐，窄屏（≤768px）改回页面自然滚动、两张卡各给 360px 固定高度。
- **AI 辅助生成**：集成自然语言转命令，自动填充至推送命令编辑器草稿。

---

### 6.9 动态组网 / 内网穿透 `/network` (与 Agent.md 3.9 & A.6 对齐)

#### 功能点
- **虚拟内网管理**：无需暴露端口，复用 Agent 反向隧道通道，在 Web 端勾选主机一键「加入组网」，自动分配虚拟 IP (`100.64.x.x`)。
- **拓扑可视化**：展示组网节点连通状态与端到端延迟。
- **控制面迁移防护**：控制面设置弹窗打开即自动检测登录服务器可达性（可达 / 可达但不是 Headscale / 不可达 + 原因 + 检测时间），保存时服务端再校验一次，不通时弹确认框、管理员可强制保存一次；地址变更后，已入网节点行内显示「需重新加入」标记、列表顶部出警告横幅并可按「需重新加入」筛选，单机与批量均可「重新加入」（复用加入链路，`--reset` 恒关闭，组网 IP 不变）。
- **预设 Auth Key 一键生成**：密钥在**应用详情页**产生——Headscale 模板应用概览下方的「预授权密钥」卡片可生成并一键写入组网预设（交互与布局见 §9.23）；组网设置弹窗只保留填写/保存与一行指引，不重复生成入口，密钥只回显一次、服务端不落库。

---

### 6.10 安全扫描与漏洞管理 `/vulnerabilities`（与 Agent.md 3.10 对齐）

#### 功能点
- **顶栏控制**：标题 `牧云·服务器漏洞管理`、`自动扫描周期: 无` 下拉框、`((·)) 一键扫描` 按钮。
- **4 大统计指标卡**：
  1. `需紧急修复的漏洞` (紧急红)
  2. `今日已处理漏洞风险事件` (安全绿)
  3. `累计已处理漏洞风险事件` (安全绿)
  4. `已管理服务器` (品牌蓝)
- **分类过滤 Tab**：`104 所有漏洞` | `0 有风险` | `无风险` | `POC验证` | `版本匹配` | `其它检测方式`。
- **漏洞列表**：展示 CVE/CT 编号、检测方式、披露时间、扫描时间、风险数及「立即检测」按钮。支持 AI 漏洞报告解读与一键生成修复命令。

---

### 6.11 监控告警与通知 `/alerts` (与 Agent.md 3.11 对齐)

#### 功能点
- **活跃告警列表**：展示主机上线/离线及自定义指标告警，按严重程度 (紧急 Critical / 高危 High / 提示 Info) 色标高亮，提供 Acknowledgement 操作。
- **告警规则 CRUD**：设置告警指标 (CPU/内存/网络/磁盘/主机离线)、操作符 (`>`)、阈值、检测窗口时间及生效主机范围。
- **通知渠道管理**：配置邮件 (SMTP) 与 Webhook (钉钉/飞书/企微/自定义) 通知通道。

---

### 6.12 常用命令库与系统设置 `/settings` (与 Agent.md 3.12 对齐)

#### 功能点
- **通用设置**（`GeneralPrefs.vue`）：进入主机管理时的首选落地页面配置、功能提示语 Toggle、默认文件路径、全局暗色/亮色主题，以及「面板时区」卡片（仅管理员可见）。
- **系统状态**（`SystemStatus.vue`）：保持 `NCard` 16px/700 图标 `#header` 风格（§9.3），包含两张卡片：①「系统状态」总览卡（右上角「更新于」时间与刷新按钮，展示运行状态 Tag、在线/总主机数、版本、`os/arch`、启动时间 `fmtDateTime` 与已运行时长）；②「核心服务状态」卡片（右上角汇总 `N 运行中` / `K 异常` / `M 未启用` Tag，内嵌 `NDataTable` 展示服务名+分类 Tag、状态 Tag `运行中`/`异常`/`未启用`、等宽监听/入口、运行说明，以及按角色过滤的只读跳转链接）。
- **代码源集成与凭据金库**：系统设置 → 代码源集成（`GitProviders.vue`）收口为单一 **GitHub App 集成卡片**（Manifest 一键创建、手动配置已有 App、安装列表与同步安装、Webhook 事件地址复制），移除经典 PAT 账号连接卡片。凭据金库（`/vault`，`CredentialList.vue`）新增「Git 访问令牌（`git_token`）」与「镜像仓库凭据（`container_registry`）」语义类型，分别服务私有手动仓库拉取与私有容器镜像拉取；详情弹窗「密钥保护」默认掩码，管理员点「查看密钥」经 `POST /vault/credentials/:id/secret` 按需拉取明文（每次查看记高危审计 `vault_secret_reveal`），明文等宽展示、可复制 / 隐藏，关闭弹窗即清空，常规列表与详情响应仍不回显密钥。
- **在线终端与文件配置**：默认登录账号、默认文件打开路径。
- **面板访问端口（系统设置 → 面板域名与证书，仅管理员）**：域名绑定区上方新增「面板访问端口」区——`NInput`（宽 140px）+「保存端口」主按钮 +「跟随启动参数」次按钮，下方灰字展示当前生效端口并说明「保存立即生效、新端口需先放行安全组/防火墙；80/443 归应用反代独占」。保存前用 `dialog.warning` 二次确认（明确告知当前页面会断开、附 `-reset-panel-port` 救援路径）；成功后用 `dialog.success` 给出完整新地址（等宽可复制）与「前往新地址」，**不自动跳转**——新端口未放行时自动跳转只会留下白屏。保存接口回执里的实际端口（`panel_http_port`）用于拼地址，前端不再靠猜。
- **面板证书一键签发 ACME 账户选择（`CertDomain.vue`）**：签发区提供可选 `NSelect`（`ACME 账户：自动选择`，可清空回 `null`），默认账户标注 `（默认）`，未绑定域名（IP 签发）模式下为 Google Trust Services 账户标注 `（不支持普通 IP）`；上方提示条动态说明当前实际使用的账户（IP 签发遇 GTS 默认账户时提示将自动改用 Let's Encrypt 等非 GTS 账户，或引导去证书中心添加）。任务报错区直接渲染 `{{ job.error }}`，不叠加重复 `签发失败：` 前缀。
- **面板附加域名管理（`CertDomain.vue`）**：未绑定主域名时，绑定表单同时展示「主域名」与「附加域名（可选，CF 优选 / 别名，支持逗号分隔）」两项输入，可一次原子绑定；已绑定主域名后，下方展示「附加域名（CF 优选 / 别名）」区块：逐条显示附加域名标签（附带 `已覆盖` 绿标或 `未覆盖（自签兜底）` 琥珀标及悬停 `NTooltip` 详情，支持点击关闭移除）、`NInput` +「添加」按钮（支持逗号/空格分隔批量输入，保存立即生效且不重置主证书绑定），并在下方提示对外回调仍以主域名为准、支持多 SAN 一键签发或按 SNI 自动匹配。
- **AI 适配层设置 (Admin 专享)**：配置 AI Provider (Ollama/vLLM/DeepSeek/GLM/OpenAI)、BaseURL、API Key、降级链 (Fallbacks)、频率限制与数据脱敏开关 (`mask_on_external`)。
- **模型选择行布局**：`AiConfig.vue` 的模型选择框与「探测模型」按钮使用 `.model-row` 直接 flex 排列（宽度 100%、垂直居中、间距 8px）；`NSelect` 以 `flex: 1; min-width: 0` 占满剩余宽度，按钮保持自然宽度。该行不使用会增加子项包装层的 `NSpace`，避免选择框上的 flex 属性失效；字段说明仍放在 `NFormItem` 的 `#feedback` 插槽内。
- **控制端备份与恢复**：设置分区采用 Naive UI 卡片与表单，按任务状态、自动备份策略、归档列表排列。自动策略含每日时间、保留份数与可选 S3 副本；归档表使用 `useTablePagination` 分页，类型区分手动、定时和恢复前安全副本，并展示 S3 复制结果。错误跟随记录：归档的 S3 错误只在归档行（S3 副本列）展示，任务卡顶部不重复；只有任务失败且无对应归档记录（打包失败、恢复失败）时，错误才在任务卡顶部展示。恢复弹窗统一选择已有归档或上传文件，旧归档可填原机器 Vault 密钥；确认条在页脚内联展开，说明重启、账号/域名变化和归档含密钥，确认期间文件与密钥只读。上传只显示实际上传进度，后台任务显示真实阶段、已处理文件数和字节数；待重启状态提供「重启并应用恢复」「取消待恢复」，不得展示恢复成功；任务状态卡仅在任务未成功时展示（进行中/失败/已取消/待重启），成功后自动收起、不展示「备份已完成」/「恢复已应用」标题，成功以归档列表的新记录为准；页顶不展示备份内容警告条。轮询遵循在途去重和 KeepAlive 激活纪律，错误不隐藏；布局用主题变量、窄屏表单换行，弹窗限制视口宽高。

---

### 6.13 分组与权限管理 `/groups` & `/users` (与 Agent.md 3.13 对齐)

#### 功能点
- **分组管理**：树状分组新增、重命名、删除；关联主机集合。
- **主机多分组**：一台主机可同时属于多个分组。主机列表分组列以多个小标签展示所属分组（无分组不展示）；「设置分组」弹窗为多选下拉，不选即移出全部分组；列表按分组筛选时多分组主机在每个所属分组下都出现，「未分组」只匹配无任何分组的主机；分组抽屉的「加入」把本分组追加进主机分组列表、「移出」只摘掉本分组，不动其他分组；分组主机数按「属于该分组」计数。
- **双视角授权**：
  - **分组视角**：选择指定分组，勾选关联的主机与授权的用户。
  - **用户视角**：选择指定用户，分配其可访问的组别 Scope 与 RBAC 角色 (`admin`, `operator`, `viewer`)。

---

### 6.14 用户认证与操作审计回放 `/audit` & `/sessions` (与 Agent.md 3.14 对齐)

#### 功能点
- **全量操作审计**：记录控制端登录、终端打开、文件读写、批量命令推送、高危操作及 AI 调用的审计日志，支持按时间、用户、动作筛选与导出。
- **终端会话回放 (Asciinema Playback)**：在 `/sessions` 列表中点击「回放」，弹窗唤起 `asciinema-player`，实时解析后端流式返回的 `.cast` 录像文件，支持倍速播放与控制权 Marker 标注。

---

### 6.15 AI 智能助手体系 (增强层) `/ai` & 全局浮窗 (与 Agent.md 3.15 & A.7 对齐)

#### 功能点
- **后端模型适配与安全**：前端调用 `/api/v1/ai/*`。所有 AI 功能均设可关/可降级逻辑；第三方模型上送前由后端自动脱敏。
- **自然语言转命令 (Nl2Command)**：在终端与推送命令中支持自然语言描述生成命令，返回 JSON `{command, explanation, risk_level, requires_confirm}`。高危命令呈现红色警告框，强制二次确认。
- **智能诊断与日志解读**：在监控告警与系统报错处提供「AI 根因诊断」按钮；支持粘贴/上传日志进行总结分析与排查向导。
- **平台数据自然语言问答 (Tool Calling)**：`/ai/chat` 对话框支持自然语言查询（如“哪台机器内存快满了？”），后端通过 Tool Calling 调取 `list_hosts`, `query_metrics`, `list_alerts` 等 API 返回结构化回答。

---

## 7. 关键组件接口设计 (Vue Components Specs)

### 7.1 `HostHeaderBanner.vue` (主机详情固定顶栏)
- **Props**: `host: Host`, `defaultExpanded?: boolean`（默认 `true`）
- **Emits**: `'refresh': []`
- **渲染与响应式**:
  - 头部展示主机 Icon、Name、OS、地域标签、在线/开机时长、负载及操作按钮（财务/流量配置 `HostBillingModal`、电源控制、展开/收起切换）；移动端（`≤768px`，经 `useIsMobile` 判定）自动默认收起，主行分上下两段（身份区占满首行、状态与控制栏占第二行且 `status-actions` 靠右），长主机名以单行省略号截断并由 `title` 给全称。
  - 展开后基于自身容器宽度（`container-name: host-banner`）自适应排布：横幅内容区 `>1380px` 时采用左身份、中 4 组规格、右状态的单行三区布局；`≤1380px`（覆盖主流笔记本及侧栏展开后的窗口）将头部与规格拆成上下两带——顶部横向对齐完整身份与状态操作栏，下方全宽单行铺开 4 组规格列并用细竖线分隔；`≤880px` 切为规整 2 列对齐网格；移动端视口（`≤768px`）切换为单列结构化清单（组间虚线分隔、长值安全断行）。展示 IP、异地组网、回连地址、CPU、内存、Agent 版本与升级操作、所属分组及已配置的财务/流量条目。
  - 主机上报了 IPv6 时在「IP 地址」下方增一行「IPv6」：等宽字体、点击复制、`max-width: 190px`（横幅内容区 `≤1380px` 收紧至 `150px`，移动端按行宽自适应）加省略号（完整地址放 `title`）；**多于一个地址**时地址后跟「共 N 个」按钮，点开 `NPopover`（`trigger="click"`, `placement="bottom-start"`）列出全部地址逐条点击复制——浮层内容被 teleport 到 body，其样式（`.ipv6-list` / `.ipv6-list-item`）必须写在 scoped 样式顶层，不能嵌在 `.host-header-banner` 内。无 IPv6 或地址已全部被内网/外网 IP 覆盖时不渲染该行。
  - **资费严格按有效配置渲染**（与 `HostList.vue` 共用 `web/src/utils/billing.ts`）：仅当 `price > 0`（或显式设为「按量计费」）时展示「资费」行，`HostBillingModal` 在未输入价格时使用 `null` 作为空值而不预填默认货币/周期，杜绝展示孤立的 ` / 年付` 或空财务列。

### 7.2 `MetricGrid.vue` (4-宫格资源监控网格)
- **Props**: `hostId: string`, `mode: 'live' | 'history'`, `timeRange: [Date, Date]`
- **内部封装**: 包含 4 个 ECharts 实例 (CPU, 内存, 网络吞吐, 磁盘吞吐)。支持网络与磁盘的 `双向/上传/下载/读取/写入` 按钮切换及悬浮 Tooltip 渲染。

### 7.3 `TerminalPane.vue` (xterm.js 终端面板)
- **Props**: `sid: string`, `hostId: string`, `theme: string`
- **Expose**: `focus()`, `sendCommand(cmd: string)`
- **内部机制**: 绑定 `@xterm/xterm` 与 WebGL/Fit/Search Addons；WebSocket 链接 `/api/v1/ws/terminal/:sid`；集成底部 AI 命令行 (`Nl2Command.vue`)。

### 7.4 `RemoteAssistModal.vue` (远程协助授权弹窗)
- **Props**: `visible: boolean`, `sid: string`
- **Form**: 随机连接口令 (如 `2gw937`)、有效期下拉 (`5m`, `15m`, `1h`)、权限模式单选 (`view` | `control`)。点击生成链接并自动复制。

### 7.5 `FileBreadcrumb.vue` (文件路径导航栏)
- **Props**: `currentPath: string`
- **Emits**: `'navigate': [path: string]`, `'back'`, `'up'`, `'refresh'`, `'mkdir'`, `'upload'`
- **渲染**: 返回按钮、上级目录按钮、可点击路径节点及右侧工具按钮。

---

## 8. 构建、部署与代码质量规范 (与 Agent.md B.6 & 7 对齐)

### 8.1 静态构建与 Embed 打包
1. 前端在 `web/` 执行 `npm run build` 生成生产产物于 `web/dist/`。
2. 控制端 Go 源码在 `server/web/embed.go` 中通过 `//go:embed web/dist/*` 嵌入二进制。
3. 路由使用 History 模式，控制端兜底匹配未命中静态资源的请求返回 `index.html`。

### 8.2 代码质量与编译零错误防线 (与 Agent.md 第 7 节对齐)
- **严格类型校验**：Vue Template 与 TS 脚本严格无类型错误，避免使用废弃 Emoji 表情或断句字符。
- **构建验证**：任何前端改动须通过 `vue-tsc --noEmit` 与 `vite build` 验证，确保编译零 Error / 零 Warning。

---

## 9. 前端页面布局与组件开发规范

### 9.1 组件选用准则：优先使用 Naive UI 原生组件，非必要不封装
- **核心原则**：所有视图与交互设计中，**一律优先使用 Naive UI 原生组件库**（`NCard`, `NDataTable`, `NTabs`, `NTabPane`, `NButton`, `NSpace`, `NTag`, `NModal`, `NAlert`, `NInput`, `NSelect`, `NRadioGroup` 等），**非必要绝不二次封装**或手写自定义 `div` 模拟组件结构。
- **杜绝低效套壳**：严禁无意义地对 Naive UI 原生控件包一层壳作为私有组件；业务组件仅在跨多页面复用高度特化业务逻辑时方可封装（如终端 `TerminalPane`、资源曲线 `MetricsPane` 等）。
- **统一主题感知**：原生组件深度绑定 Naive UI 的运行时暗色/亮色主题与 CSS 变量（如 `--bg-card`, `--border-color`, `--text-primary` 等），杜绝因私自定义类脱离主题变量而导致的色彩断层或样式漂移。
- **数字徽标（NBadge）个位数须为正圆**：Naive 2.44 的 `n-badge-sup` 没有 `min-width`，个位数时宽约 19px、高 18px 成横向小椭圆。用法是在调用处给 `NBadge` 加 class、用 `:deep(.n-badge-sup)` 覆盖：`box-sizing: border-box; min-width: 18px; padding: 0 5px; justify-content: center`（`box-sizing` 必须显式写，Naive 自身没设、content-box 下 `min-width` 会再叠加 padding；`padding` 须收至 5px，6px 时个位数仍宽于 18px）。两位数以上仍按内容横向拉长成胶囊。

### 9.2 页面留白与布局间距体系
- **全局外层内边距**：路由页面的外层内边距由 `AppShell` 的 `.app-body` 统一施加，统一绑定 CSS 变量 `--page-padding`（桌面端 `16px` / 窄屏移动端 `10px`）。
- **严禁页面私加外层 padding**：各路由页面根容器组件**自身不得再设置外层 `padding`**，否则各页面留白会出现不一致与双重缩进问题。
- **主卡片内边距**：页面内主卡片/主面板的内边距统一取 `--card-padding`（`16px`），与页面留白保持同一基准档位。

### 9.3 页面标题规范：外层单文字标题体系
- **标准语法**：凡具备独立页面标题的视图，统一在主视口外层顶栏左侧使用单文字 `<h2 class="page-title">标题名</h2>`，右侧配合 `NSpace` 承载页面级全局操作按钮组（如刷新、新增等）。
- **四项杜绝规范**：
  1. **杜绝中英文混排**：禁止出现 `(Tailscale / Headscale)` 等冗长括号英文，统一使用简炼中文（如 `异地组网`）。
  2. **杜绝图标混排**：标题文字前禁止附加各类修饰性 `NIcon`，保持极简统一的纯文本层级。
  3. **杜绝标题下方副标题说明**：取消标题下方的 `page-desc` 说明段落，界面交互以直观功能为主，必要说明使用 `NAlert` 或字段 Tooltip 呈现。
  4. **杜绝文字塞在卡片内部**：严禁将整页主标题写在 `<NCard title="推送命令">` 或内层卡片中；主标题必须外提至视口顶部，卡片内仅保留表单/表格内容。
- **系统设置分区例外**：设置页各分区卡片标题不走外层 `page-title`，单独保持 NCard 16px/700 图标标题样式——`<NCard :bordered="false" size="small">` + `#header` 插槽内图标（`vertical-align: middle; margin-right: 6px`）+ `font-size: 16px; font-weight: 700` 文字；**不得用 NCard `title` 属性直出标题**（样式与上述口径不一致）。
- **顶栏右侧可承载页面级汇总**：`.page-header` 右侧除操作按钮组外，可放一行关键汇总（如主机列表的年化成本与剩余价值合计），与左侧单文字标题保持同一行；汇总数字用 `var(--text-primary)` 加粗、说明文字用次级色，悬停以 `title` 给分项明细，窄屏下只保留数字、隐藏说明。

### 9.4 大数据表格布局规范：整页自适应 + 表头分页固定
凡是承载**不定长数据列表**的表格（审计日志、进程清单、端口清单、系统账号、登录历史、会话记录、文件列表、容器/镜像列表、扫描结果、告警消息、用户、凭据、分组、命令拦截审计、数据卷归档等），一律采用「整页填满视口 + 表头与分页固定 + 仅数据区滚动 + **必须分页**」的布局。严禁让整页跟着表格一起长高把分页条推到首屏之外，严禁不分页一次性渲染全量数据。

#### 1. Flex 三件套布局模型
1. **页面根容器**撑满可用高度并作为纵向 flex 容器（使用全局类 `.page-flex-column`）：
   ```scss
   .page-flex-column {
     display: flex;
     flex-direction: column;
     height: 100%;
     min-height: 0; // 必须，否则子项无法收缩
   }
   ```
2. **表格容器**吃掉剩余高度，必须同时声明 `min-height: 0`（使用全局类 `.table-flex-fill`）。flex 子项默认 `min-height: auto`，不写则永远不会收缩，滚动条会外溢到页面顶层：
   ```scss
   .table-flex-fill {
     flex: 1;
     min-height: 0;
     display: flex;
     flex-direction: column;
     overflow: hidden;

     // 包裹 NCard 时，卡片内容区必须具备同样的 flex 能力
     .n-card-content {
       flex: 1;
       min-height: 0;
       display: flex;
       flex-direction: column;
       overflow: hidden;
       padding: 0 !important;

       &:first-child {
         padding-top: 0 !important;
       }
     }

     .n-data-table {
       flex: 1;
       min-height: 0;
     }
   }
   ```
3. **`NDataTable` 一律加 `flex-height`**：让表格按父容器高度自适应计算滚动区，表头随之固定：
   ```vue
   <NDataTable flex-height :columns="columns" :data="rows" :pagination="pagination" />
   ```
   - `flex-height` 与写死的 `:max-height` 是互斥语义，用了前者严禁再写后者。
   - 横向可滚动的宽表继续保留 `:scroll-x`（如 `:scroll-x="1240"`），两者完全兼容。

4. **分页条固定在表格下方**：使用 `flex-shrink: 0` 钉住，不参与滚动。分页条需固定条高与上下对称内边距（`.table-pagination-bar`），让分页组件在条内垂直居中，避免紧贴卡片底边或导致下拉菜单被边缘裁切。若 `.table-pagination-bar` 嵌在带有 `padding: var(--card-padding)` 的自定义卡片内（如主机列表、组网列表），需通过负外边距抵消卡片左右与底部内边距（`margin: 0 calc(var(--card-padding) * -1) calc(var(--card-padding) * -1); padding: 10px var(--card-padding);`），保证分隔线通栏且分页条在底栏上下边界间严格垂直居中。

#### 2. 分页选型与页码收敛机制
凡不定长列表**必须分页**，按数据来源与交互场景二选一：
- **服务端分页**（数据持续累积且后端支持分页参数）：
  请求携带 `offset` / `page_size`，响应的 `total` 必须为**未分页的总条数**。前端使用独立的 `NPagination` 嵌入底部分离固定栏 `.table-pagination-bar`。换页、改变每页条数显式重新触发请求。
- **前端分页**（全量数组已在内存，或后端具备固定上限条数）：
  将全量数组交由 `NDataTable` 的 `:pagination`，统一接入 `web/src/composables/useTablePagination.ts`：
  ```ts
  const rowCount = computed(() => rows.value.length)
  const { pagination, resetPage } = useTablePagination({ pageSize: 20, rowCount })
  ```
  `rowCount` 用于**页码收敛**：删除某页末行或筛选条件收紧导致总行数变少时，页码自动被夹回最大有效页，杜绝「有数据却渲染成空白页」的缺陷；刷新、切页签或筛选条件变更时调用 `resetPage()` 回归第一页。自定义行列表（非 `NDataTable`，如异地组网）用独立 `NPagination` + 计算切片，分页条进全局 `.table-pagination-bar`，口径见 §9.20。

#### 3. 验收口径与表格防错
- **杜绝原生 `<NTable>` 承载不定长数据**：`NTable` 仅为静态 HTML 表格包装，无 `flex-height`、无固定表头与分页。数据表格必须使用 `NDataTable` + `columns` render 函数；单元格样式在 render 中生成时，scoped 样式必须使用 `:deep()` 穿透。
- **`flex-height` 高度生效验收**：`.table-flex-fill` 已配置 `flex: 1; min-height: 0`。若另行手写 flex 容器，必须确保 `NDataTable` 自身获得 `flex: 1`，验收口径为：**表格数据区 `clientHeight` 必须明显大于表头高度**（避免数据区 clientHeight 为 0 导致表格空白）。
- **固定列（fixed: left/right）纯色防透**：横向滚动表格中，固定列（如首列、操作列）背景色必须硬绑定不透明的 `var(--bg-card)`，行悬停时同步切换为不透明的 `tdColorHover`（`#18223a` / `#f8fafc`），杜绝半透明导致底层单元格文字穿透重叠。
- **单元格内容必须自带截断**：`NDataTable` 的 `td` 默认 `overflow: visible`，固定宽度列里的文本与 `NTag` 都**不会**自动截断——`NTag` 是 `inline-flex + nowrap`，长中文标签会直接画出单元格、盖住右侧相邻列（如操作审计页「操作」列的长 action 文案压住「目标」列）。固定宽度列必须二选一：纯文本走 `ellipsis: { tooltip: true }`；必须保留标签外观时，给标签根节点 `max-width: 100%`，并对内部 `.n-tag__content` 设 `min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap`（render 生成节点时用 `:deep()` 穿透，参考 `AuditList.vue` 的 `.audit-action-tag`），完整文案由 `title` 或 tooltip 承载。新增或调整固定宽度列后必须实测「内容右边界 ≤ 单元格右边界」，并确认行高不被超长用户名等字段撑成多行。
- **操作列按钮组不换行**：操作列的按钮组一律用 `NSpace` 加 `wrap: false`（只写 `wrapItem: false` 不够，容器本身默认会折行）；列宽按按钮实测总宽 + 单元格横向内边距（small 表每侧 8px、共 16px）留足，窄了即使不换行也会画出单元格，验收口径同上条「内容右边界 ≤ 单元格右边界」且行高不被撑成两行。
- **应用挂载卷「打开文件夹」深链**：应用详情「数据卷备份」页签的挂载卷表格每行末尾一个「打开文件夹」按钮，跳独立文件管理页 `/files/<hostId>?path=<宿主路径>`；文件管理面板以 `initialPath` 优先于设置默认路径打开该目录，路径指向单文件时自动进父目录、不存在时回落默认路径；具名卷未发现挂载点时按钮置灰并以 tooltip 说明原因；跳转时经 `workspace.openTab` 注册页签（path 不带 query，query 只作进入指令）。**类型列按宿主路径形态区分**（数据源 `DiscoveredVolume.source_kind`）：目录显示「宿主机目录」、单文件 bind（配置/证书挂载）显示「宿主机文件」、未探测到形态时显示「宿主机路径」，绝不把文件写成目录；单文件行的按钮文案为「打开所在目录」（同样跳父目录，因为单文件没有父容器可展示），其余行为与目录行一致。
- **文件管理内置编辑器（CodeMirror 6）**：文本编辑用 `web/src/components/common/CodeEditor.vue`（CodeMirror 6），行号、按文件名自动选语言高亮（json/yaml/js/ts/css/html/xml/sql/md/py/go/php/rs/java/cpp 与 shell/toml/nginx/ini/dockerfile 等 legacy 模式，语言包按需动态加载、无匹配时纯文本）、Ctrl+F 查找替换、Tab 缩进、Ctrl+S 保存（只读时不触发）、空文件显示「空文件」占位；弹窗宽 1100px、编辑器高度固定 `min(68vh, 640px)`、弹窗内滚动；底部状态栏显示「行/列 · 语言 · 文件大小 · 未保存标记」（语言由编辑器按解析结果回传）；深色主题用 one-dark、浅色用默认亮色，跟随面板主题；编辑器聚焦时边框取品牌色 `#6366f1`；编辑器外框 6px 圆角，`.cm-editor` 必须带 `overflow: hidden` 把行号栏/选中行等内部矩形背景裁到圆角内，否则方角会盖住圆角（深色下 one-dark 行号栏底色最明显）。能否打开不看扩展名：点开前先读前 8KB 嗅探内容（UTF-8 BOM 认文本；UTF-16 BOM、含 NUL 字节或非 UTF-8 内容判二进制并拒绝打开），超过 2MB 的直接提示下载。
- **移动端（≤768px）表格适配**：不断表、不改卡片视图，仍用 `NDataTable` + 分页——次要列在窄屏隐藏（只留主键、计数/状态与操作列，如分组页隐藏上级分组/描述/创建时间、用户页隐藏创建时间），`:scroll-x` 按可见列总宽同步收窄；分页经 `tablePagination`（`{ ...pagination, simple: true }`）切紧凑形态（仅上一页/页码输入/下一页），避免每页条数选择器撑出视口；页面工具栏 `flex-wrap: wrap` 换行、计数文字隐藏（窄屏只留标题与操作按钮）；长用户名/分组名单行省略（`title` 承载全文，不中途断字），抽屉内主机名同样以 `title` 给全文。窄屏判定统一走 `web/src/composables/useIsMobile.ts`（`matchMedia('(max-width: 768px)')` 实时监听），断点与 `global.scss` / `AppShell.vue` 的移动端规则同值，改断点须三处同步。
- **长内容列的省略 tooltip 必须限宽断行**：`ellipsis: { tooltip: true }` 的内置弹层默认单行铺开、无宽度上限，承载命令、长路径等超长单元格内容时会宽到被视口裁掉（遮挡不可读）。凡列内容可能超出可视宽度的（如命令拦截审计的「命令」列、推送命令的 stdout/stderr/错误列），必须给 `tooltip` 传约束（选项原样透传给 `NTooltip`）：`style: { maxWidth: '420px' }` 限宽 + `contentStyle: { wordBreak: 'break-all' }` 任意断行（长无空格 token 依赖此断行）+ `scrollable: true` 与 `contentStyle: { maxHeight: '320px' }` 限高滚动（超长内容在弹层内滚动，箭头由 Naive 滚动条承载不受影响）。**全局兜底**：`styles/global.scss` 对 `.n-popover.n-tooltip` 统一设 `max-width: min(420px, calc(100vw - 32px))`、`max-height: min(320px, calc(100vh - 48px))`，非 scrollable 弹层再给内容区限高与纵向滚动，全站任何 tooltip 都不会在任一方向超出视口。**宽度必须留出可居中空间**：Naive 的弹层按触发元素定位，宽度超出视口可用宽度时会退化成右对齐（右边界贴触发元素），反而被推出左边界——420px 是实测各视口（1280/1024/900/768/520 宽）都能完整落在屏内的取值，新增长内容列不得自行放大上限。
- **例外规范**：卡片内部的辅助性小表格（常用命令库、备份列表、执行主机勾选框、告警规则清单等），因数据量天然有限且非页面主体，允许使用固定 `:max-height` 限高且不分页，但**必须在代码注释中显式声明本例外**。

### 9.5 多页签与表格布局规范：Tab 与表格卡片分层架构
- **标准参考**：以「消息与告警中心（`AlertList.vue`）」为标准布局规范模板（快照备份 `SnapshotList.vue`、证书中心 `CertList.vue` 等均按此对齐）。
- **分层拓扑架构**：
  1. **顶层容器**：`.page-flex-column` 纵向 flex 撑满视口，`overflow: hidden`。
  2. **页面顶栏**：`.page-header`（左侧单文字标题，右侧操作按钮组）。
  3. **全局 Tab 栏**：使用独立的 `.tabs-container` 包裹 `<NTabs type="line">`，**严禁将 Tab 塞进表格内部或放在卡片容器内**。
  4. **页签内容区**：各个 `NTabPane` 内部由 `.tab-pane-content` 承载，若有指引则上方放 `NAlert`，下方紧跟 `<NCard :bordered="false" class="table-flex-fill">`。
  5. **表格自适应撑满**：表格统一设置 `flex-height` 和 `:bordered="false"`，结合 `.table-flex-fill` 与全局 flex 穿透样式，让表头与分页条牢牢钉在视口两端，仅数据区纵向滚动。

### 9.6 表格容器视觉规范：统一背景色与消除多余外边框
- **背景色绝对统一**：表格与主容器卡片一律统一使用系统标准卡片背景变量 `var(--bg-card)`（暗色 `#131b2e`，亮色 `#ffffff`），严禁使用任意无主题感知的 `rgba(128, 128, 128, 0.06)` 等伪背景。
- **消除多余外边框**：表格卡片容器严禁添加外层实线边框（如禁止出现 `border: 1px solid var(--border-color);` 与外层生硬的 `padding`），消除突兀内缩矩形框，保持平整、沉浸的云控制台视觉风格。
- **卡片内部边框禁用 `--n-border-color`**：卡片内层盒子、分隔线的边框一律用 `var(--border-color)`（亮色 `#e2e8f0`），严禁 `var(--n-border-color)`——`Card.borderColor` 已全局覆写为 `transparent`（见 App.vue），该变量在 NCard 内继承为透明，亮色下底色又与卡片同为白色，线会彻底消失。
- **带标题的表格卡片**（快照备份任务列表）：标题用 16px/700（与设置分区卡片标题同款，NCard small 默认标题字重偏轻、与 600 的表头比层级不突出），标题行底部加 `1px solid var(--border-color)` 分隔线；标题左缘与表格首列文字对齐（small 表格单元格横向内边距 8px，卡片 header 左内边距覆写为 8px）。任务列表为单表，不再按应用分多张卡片：应用数据卷任务按所属应用名升序、无所属应用的任务排最后、同应用内按任务名排序。

### 9.7 滚动容器与页签内高度约定
- **单一滚动源原则**：一个可滚动区域只允许存在一个激活的滚动条。页面外层把滚动职责交付给表格时，外层容器必须显式配置 `overflow: hidden`，杜绝内外双层滚动条嵌套出现。
- **长列表滚动优化**：所有滚动容器统一带有 `-webkit-overflow-scrolling: touch` 与 `overscroll-behavior: contain`（`global.scss` 中针对 `.scroll-container`, `.sub-view-pane`, `.host-list-container` 等集中声明），防止滚动链路冒泡到视口外部。
- **页签内滚动容器高度约束**：
  页签内的自定义滚动容器**必须显式声明 `height: 100%` 并搭配 `min-height: 0`**；单独写 `overflow-y: auto` 不成立。`NTabPane` 虽然内部撑满，但子容器若默认为 `height: auto` 会跟随内容无界长高并溢出页签底边，导致外层 `overflow: hidden` 将超出内容静默截断（用户看不见也无法滚动）。验收口径：容器在 `scrollHeight > clientHeight` 时必须能够产生大于 0 的有效 `scrollTop` 滚动位移。
- **路由与页签切换滚动记忆（`useRouteScrollMemory` / `useScopedContainerScroll`）**：
  `<KeepAlive>` 切走路由会将失活组件 DOM 移出文档流并由浏览器清零其 `scrollTop`/`scrollLeft`。`AppShell.vue` 通过 `useRouteScrollMemory` 在 `router.beforeEach` 离场前快照 `.app-body` 内已滚动容器并在回切渲染稳定（`nextTick` + 下一帧）后按原元素恢复，关闭页签时经 `prune()` 清理缓存；同一页面内共享外层滚动容器的子页签切换（`HostDetail` 的 `.sub-view-pane`、`SettingsLayout` 的 `.settings-content`）由 `useScopedContainerScroll` 按子键隔离记忆。终端（`.xterm`）、代码编辑器（`.cm-editor`）及带 `data-scroll-ignore` 属性的容器不参与自动恢复。

### 9.8 表单控件设计规范：NSelect 空值约定、暗色可见边框与自动填充抑制
#### 1. NSelect 空值约定
- **绑定 NSelect `v-model:value` 的字段一律用 `null` 作为空值**（声明 `null as string | null`），**严禁使用 `''`（空字符串）**。Naive UI 在遇到未命中选项列表的值时会触发默认 `fallbackOption`，把空字符串合成一个 `label: ''` 的真实选项，使选择器误认为「已选中空值」，导致 Placeholder 占位文本永不渲染（幽灵选中态）。只有 `null` 才会被识别为空，占位符方可正常显示。
- **唯一例外**：选项列表中**真实存在 `value: ''` 条目**时允许使用 `''`（如应用中心「高级：手动指定证书」中的「自动匹配（推荐）」选项）。
- **联动态**：重置表单与清空字段统一赋 `null`；提交接口载荷时通过 `value || undefined` 过滤；`Map.get(id)` 等强类型取值前先校验 truthy。

#### 2. 暗色模式表单控件可见边框
- Naive UI 暗色主题默认将 `Input` 与 `InternalSelection` 的常态边框设为全透明（`1px solid #0000`），仅在 hover/focus 时才呈现边框，导致暗色背景下输入框与下拉列表缺乏视界边界。
- 统一在 `web/src/App.vue` 的 `themeOverrides` 中全局补回可见边框：
  ```ts
  const darkControlBorder = '1px solid rgba(255, 255, 255, 0.16)'
  // Input: { border: darkControlBorder, borderDisabled: '1px solid rgba(255, 255, 255, 0.08)' }
  // InternalSelection: { border: darkControlBorder }
  ```
  该配置经 `NConfigProvider` 全局生效（含 InputNumber、DatePicker 以及 Modal 内控件），禁止在各个页面私自手写零散的输入框边框样式。

#### 3. 浏览器自动填充抑制（凭据类表单）
- **触发条件**：同一 `<form>` 内同时出现「邮箱 / 用户名类文本输入」与「密码型输入」时，Chrome / Edge 会把它识别为登录（或注册）表单，弹窗一打开就自动填充已保存的账号密码，并可能弹出「是否保存密码」。证书中心「添加/编辑 ACME 机构账户」就是典型：联系邮箱 + EAB HMAC Key（`type="password"`）。
- **统一写法**：
  1. `NForm` 上加 `autocomplete="off"`（NForm 根节点即 `<form>`）；
  2. 所有文本类 `NInput` 加 `:input-props="{ autocomplete: 'off' }"`，并给出语义中立、全站唯一的 `name`（如 `name: 'acme-contact'`），避免命中浏览器按 `name` / `id` / label 文案做的字段识别；
  3. **密码型 `NInput` 必须用 `:input-props="{ autocomplete: 'new-password' }"`**——Chrome 对 `type="password"` 会忽略 `autocomplete="off"`，只有 `new-password` 才能让它放弃回填已保存的凭据，同时也避免提交后弹出「保存密码」。
- **适用范围**：凡弹窗/表单内同时存在凭据类文本字段与密码型字段的场景（ACME 机构账户、凭据库、AI API Key、dns-mng Basic Auth、备份加密口令等）一律按此处理；纯搜索框、备注等业务输入无需添加。

### 9.9 紧凑表单与间距补偿规范
当 `NForm` 声明 `:show-feedback="false"` 启用紧凑模式时，Naive UI 会彻底移除 `.n-form-item` 底部的 `margin-bottom`（实测为 `0px`），导致多个相邻表单字段直接粘连。
- **显式间距补偿**：在紧凑表单外层定义专有类名补齐标准间距：
  ```scss
  .compact-form {
    :deep(.n-form-item) { margin-bottom: 14px; }
    :deep(.n-form-item:last-child) { margin-top: 2px; margin-bottom: 0; } // 末尾提交按钮
    :deep(.n-form-item-label) { padding-bottom: 8px; }                    // label 与控件间距
  }
  ```
- **折叠面板内容补偿**：折叠面板内部必须显式给 `.n-collapse-item__content-inner` 补偿 `padding: 16px 0 8px`，防止表单顶到面板标题或贴近底边。
- **度量基准**：Label 到控件间距 `8px`、控件之间间距 `14px`、提交按钮上方间距 `14px`。严禁在模板中写大量内联 `style="margin-top: ..."`。

### 9.10 顶部 Workspace 多页签拖拽排序交互规范
顶部多工作区页签（`AppShell.vue` 中的 `workspace-tab-item`）承载多任务多视图上下文，支持鼠标拖拽水平调整页签顺序：
1. **原生零依赖**：利用 HTML5 Drag and Drop 原生机制（`draggable="true"`, `@dragstart`, `@dragover`, `@drop`, `@dragend`），无需额外三方库。
2. **动态位移感知**：计算鼠标距离当前目标 item 左边缘的距离，按 `< width/2` 动态判断放置到当前 item 的左侧 (`left`) 或右侧 (`right`)。
3. **清晰指示线**：通过 `.drop-left::before` 与 `.drop-right::after` 伪元素在间隙处绘制品牌色垂直指示线，源节点半透明展示；关闭按钮加 `@mousedown.stop` 防止误触拖拽。
4. **Store 顺序持久响应**：在 Pinia `workspace` store 中执行 `moveTab`，通过 `splice` 自动修正索引偏移，确保顶部工作区与组件激活状态平滑响应。

### 9.11 功能提示语的可开关约定
- **样式标记**：各页面中用于功能指引、机制说明的说明性段落（如 `<p class="tip-hint">`）统一附加 `.tip-hint` 类名。
- **全局用户开关控制**：受用户设置 `appearance.show_tips` 控制。`App.vue` 监听设置并将 `.hide-tips` 挂在 `documentElement` 上；全局样式由以下规则自动隐藏：
  ```scss
  .hide-tips .tip-hint {
    display: none !important;
  }
  ```
- **业务安全红线**：操作警告、系统报错类 `NAlert` 以及核心业务数据展示文字**严禁添加 `.tip-hint`**；开关仅控制辅助性指引说明，不得隐藏任何业务关键信息。

### 9.12 外部 Markdown 内容渲染与排版规范
凡是展示外部输入的 Markdown（GitHub Release 更新日志、AI 部署助手分析、对话助手排版等），一律走 `web/src/utils/markdown.ts` 的 `renderMarkdown()`，**严禁直接使用 `<pre>{{ text }}</pre>` 裸文本输出**。
1. **零第三方依赖**：纯自研轻量解析，杜绝打包体积膨胀。
2. **语法覆盖**：支持 `#`~`######` 标题（映射为 h4~h6 保证容器内和谐）、有序/无序列表与缩进排版、`**加粗**`、`*斜体*`、`~~删除线~~`、行内 `code`、带语言标注的 ``` 代码块（提取语言至 `data-lang`）、安全链接、引用块 `>`、水平分割线 `---`、以及带有横向滚动外壳 `<div class="md-table-wrap">` 的 GFM 响应式表格。
3. **安全注入防御**：全局强制先转义 HTML 实体后再做 Markdown 标记解析；链接仅放行 `http://`, `https://`, `mailto:`, 锚点与站内绝对路径，其余降级为 `#`，确保直接配合 `v-html` 渲染时的绝对安全。
4. **样式穿透**：容器必须配置专有类（如 `.markdown-body` 或 `.changelog-body`），通过 scoped CSS `:deep()` 下发段落、标题、表格、代码块以及 `white-space: normal` 排版规则。
5. **AI 助手与部署助手集成**：
   - AI 运维助手页（`AiChat.vue`）与部署草稿卡片（`AppAiAssistant.vue`）统一接入 `renderMarkdown()`，消息气泡共用 `.markdown-body` 排版（段落/标题/列表/表格/代码块/引用/链接，全部走主题变量，不引入硬编码色）；代码块语言标记经 `data-lang` 显示在右上角；
   - 后端 `extractJSONPayload` 自动清洗 `<think>` 与 `<thought>` 思考标签，并经 `repairJSON` 修复未转义换行与尾随逗号，防止原始数据泄露或破坏气泡流式布局。

### 9.13 AI 运维助手输入卡规范（CherryStudio 风格一体化 Composer）
AI 助手页（`web/src/views/ai/AiChat.vue`）的输入区域采用现代化的一体化圆角输入卡（`.chat-composer`）：
1. **一体化外观**：容器 `14px` 圆角、`var(--bg-card)` 纯净底色、`var(--border-color)` 细微描边；`:focus-within` 聚焦时容器整体点亮品牌色边框并叠合 3px 柔和光晕；内部嵌入无边框透明 `NInput`（`:bordered="false"`）。
2. **底栏操作区**：`.composer-footer` 左侧提供等宽圆角键帽提示（`.hint-key`：`Enter 发送 · Shift+Enter 换行`，窄屏自动隐藏）；右侧为 `36px` 圆形强调色图标发送按钮（禁用时优雅降级为弱化背景），严禁回退为外挂长方形传统按钮。
3. **顶部高度拖拽把手**：输入卡顶部集成 `.chat-resize-handle`，鼠标向上拖拽增加高度、向下回落；双击把手立即复位至默认基准高度 `64px`。
4. **弹性上下限与防溢出保护**：下限 `MIN_INPUT_H = 64px`；上限按视口高度动态扣减，确保上层对话消息区保留至少 `180px`（`INPUT_MIN_LIST_H`）；集成 `ResizeObserver` 随窗口缩放自适应收敛高度。
5. **Pointer Capture 完整指针捕获**：使用 `setPointerCapture` 将指针事件锁定在把手元素，即便光标移出浏览器外松开也能安全触发 `pointerup` 并释放事件，避免拖拽粘滞。
6. **窄屏移动端自适应**：屏幕宽度 `≤768px` 时自动隐藏拖拽把手，输入框回落至固定 `64px`，快捷键提示隐藏、只保留发送按钮。
7. **消息区排版**：助手消息占满屏幕（消息行不设 `max-width` 上限，气泡随列表撑满整宽，AI 回答里的表格/列表有横向空间）；用户消息（右侧）按内容自适应——行宽上限 `85%`、靠右对齐，气泡只占内容宽度（`.msg-content` 用 `flex: none`，不撑满行宽）；空态建议问题横向换行居中排布；加载中的「正在思考…」行与正式消息同结构（头像 + 气泡），避免错位。
8. **调用过程（`AiCallTrace.vue`）时间线**：已完成/进行中的调用以折叠时间线呈现，**置于每条对话下方**（气泡之外、消息纵向列内，不与气泡并排），**默认折叠**（两处 AI 界面均不传 `default-expanded`，点头部才展开）；头部显示加粗总耗时、模型与 token 数，悬停有底色反馈；展开后各步骤沿左侧轨道线排列，节点为 16px 状态圆（完成绿勾、失败红叉、其他灰点），状态为弱底色 pill（完成绿/失败红），耗时等宽数字右对齐；有详情的步骤行可点开，详情盒等宽字体、上限 240px 内部滚动；进行中时只显示诚实计时（已用时间），不伪造分步进度。

### 9.14 登录门户工程美学与交互规范（/login）
登录页（`web/src/views/auth/Login.vue`）作为整个 Web 控制台的入口门户，定位于工业级、专业的云原生基础设施与堡垒机控制台，**坚决摒弃廉价泛滥的「AI 味」浮夸元素**（如大面积高饱和粉紫霓虹流体弥散光球、旋转光斑、科幻粒子飞舞或塑料毛玻璃眩光）：
- **双原生主题支持（Dual Native Themes）与设计令牌**：
  登录页全面适配暗色（Dark Theme，深空冷调）与亮色（Light Theme，白纸工程制图），通过 `.login-bg` 上的 CSS 自定义属性与 `:global(html.light .login-bg)` 响应式切换，全量属性均配备 `transition: 0.3s ease` 平滑过渡，杜绝亮暗切换瞬间生硬闪烁。**`:global()` 必须包裹整条选择器**：只写 `:global(html.light) .login-bg` 会被 scoped 编译器截断成裸 `html.light`（`.login-bg` 段被丢弃），亮色变量落在 `<html>` 上又被 `.login-bg` 元素自身的暗色声明按自定义属性继承规则压制，亮色覆盖整体失效——这正是「亮色模式仍是暗色观感」的根因。**亮色不是暗色的淡色涂装，而是独立的白纸制图语言**：画布近白明亮、毫米图纸线肉眼可辨、卡片为高对比纯白浮层，整体清爽通透，有明确的亮色模式观感：
  - **画布底色 (`--login-bg-color`)**：暗色 `#090d16`（纯净深空冷暗底，拒绝模糊弥散球）；亮色 `linear-gradient(180deg, #f9fafd 0%, #eef2f8 100%)`（近白垂直渐层，明亮清爽，顶部更亮、底部微沉以衬托卡片）。
  - **基础静态网格 (`--login-grid-base-color`)**：暗色 `rgba(255, 255, 255, 0.025)`（36px 超细白色线条 + 椭圆衰减遮罩）；亮色 `rgba(100, 116, 139, 0.09)`（36px 毫米图纸工程细线，肉眼可辨的真实制图纸质感，而非不可见的花纹）。
  - **动态探照灯网格 (`--login-grid-spotlight-color`)**：暗色 `rgba(129, 140, 248, 0.16)`；亮色 `rgba(99, 102, 241, 0.3)`（光标区域浮现清晰的靛蓝工程图纸准线，仅点亮网格，不产生大面积泛光污染）。
  - **核心卡片材质 (`--login-card-bg`, `--login-card-border`, `--login-card-shadow`)**：暗色为 `rgba(19, 27, 46, 0.82)` 配合微弱深色阴影与 `1px solid rgba(255, 255, 255, 0.08)`；亮色为 `rgba(255, 255, 255, 0.92)` 配合发丝级描边 `1px solid #e2e8f0`（对齐全局 `--border-color`）与三层轻量投影 `0 1px 2px rgba(15, 23, 42, 0.04), 0 8px 24px -6px rgba(15, 23, 42, 0.08), 0 24px 48px -16px rgba(15, 23, 42, 0.12)`（紧凑环境光 + 中层扩散 + 深层柔影，符合亮色 UI「近实远虚」的投影惯例）。均保留 `backdrop-filter: blur(16px)` 精密毛玻璃质感。
  - **卡片顶缘高光导线 (`--login-beam-color`)**：暗色 `rgba(99, 102, 241, 0.7)`；亮色 `rgba(99, 102, 241, 0.6)`，保持 1px 细微品牌流线点缀。
  - **文字与图标层级**：标题（暗色 `#f8fafc` / 亮色 `#0f172a`）、副标题（暗色 `#94a3b8` / 亮色 `#64748b`）、前缀图标（暗色 `#64748b` / 亮色 `#94a3b8`）、底部提示语（暗色与亮色均为 `#64748b`）。亮色模式下 Naive UI 下发的纯白输入框和深灰表单标签自然融入浅色磨砂卡片，彻底消除黑底白框的刺眼感。
- **右上角快捷主题切换与未登录态防回滚机制**：
  - 页面右上角固定部署主题切换轻量圆钮（`.theme-toggle-wrap`，`top: 20px; right: 24px; z-index: 10`，移动端自适应为 `12px`），交互与视觉语言对齐 `AppShell.vue` 顶栏，提供 `NTooltip` 悬停提示与日/夜图标平滑切换；
  - **未登录态持久化安全防回滚**：`settings` Store 的 `setThemeMode` 在触发时检测当前本地是否存在有效认证 token（`watchman_token`）；在未登录态（登录页或退出登录后）仅更新本地响应式状态与 `localStorage`，不向未授权的 `/api/v1/me/settings` 发起写请求，彻底避免 401 Unauthorized 报错触发 `catch` 回滚导致主题无法切换的问题。
- **动态探照灯与精密工程网格（鼠标跟随交互）**：
  - **纯粹双层网格结构**：底层由常驻的 36px 间距超细静态网格（`.bg-grid-base`，微弱暗色，带全局椭圆遮罩）铺底；上层叠加高亮网格（`.bg-grid-spotlight`），利用 `mask-image: radial-gradient(circle 340px at var(--mouse-x) var(--mouse-y), ...)` 实现光标扫过区域时网格线条细腻浮现的精密工业质感（仅照亮网格线条，不叠加大面积模糊色斑光圈）；
  - **RAF 物理阻尼插值**：通过 `pointermove` 捕获光标坐标，并利用 `requestAnimationFrame` 配合阻尼系数（`ease = 0.1`）平滑过渡 CSS 变量 `--mouse-x` 与 `--mouse-y`，光标静止或移出窗口时平滑回落至视口中心，避免机械生硬突变；
  - **设备感知与优雅降级**：通过 `window.matchMedia('(pointer: fine)')` 侦测指针精度，仅在 PC 鼠标等高精度设备上激活实时光标跟随循环，移动端与触控设备保持静态居中展示，节约算力并避免触控跳跃。
- **登录卡片细节与设计令牌契合**：
  - 顶部 Logo 采用纯净无边框贴合渲染（`.login-logo-img` 42px 直接呈现，与后台 AppShell 顶栏 Logo 形式统一），搭配纯净副标题文字与表单前缀图标（`PersonOutline`、`LockClosedOutline`），通透轻盈。

### 9.15 前端时间展示与时区规范
- **统一格式化工具**：全站所有表格、卡片、时间轴的时间展示一律调用 `web/src/utils/time.ts` 集中函数（`fmtDateTime` 含秒、`fmtDateTimeMinute` 不含秒、`fmtDate` 仅日期、`fmtTime` 仅时刻）。**严禁在前端组件中手写 `slice(0, 19).replace('T', ' ')` 等易错字符串切割**。
- **时区权威感知**：时间格式化工具严格消费后端下发的 `server.timezone` 系统时区配置；当服务端未显式配置时平滑降级为浏览器本地时区。
- **时间范围筛选控件规范**：凡具备时间范围筛选的列表（如操作审计、会话记录、监控历史等），统一采用 `NDatePicker type="datetimerange"`（输出标准时间戳区间，清空为 `null`），提交接口前通过 `new Date(ms).toISOString()` 序列化为标准 RFC3339 字符串，且在触发筛选时自动重置页码为第一页。

### 9.16 表单字段说明文字（Hint）的落位规范
- **一律走 `#feedback` 插槽**：字段的补充说明、机制解释写在 `NFormItem` 的 `<template #feedback>` 里，**严禁**把 `<span>` 直接追加在控件后塞进默认插槽。`.n-form-item-blank` 是 `display: flex; align-items: center` 的横向行，行内说明会被排到控件右侧并反向压缩控件宽度（实测说明折成两行、输入区只剩约一半宽），给 span 加 `display: block` 也无效。
- **字号与颜色不写内联**：说明文字统一附 `.tip-hint`（纳入 §9.11 的 `appearance.show_tips` 开关），并以局部类承载 12px / `line-height: 1.6` / `color: var(--text-secondary)`（如 `AppDetail.vue` 的 `.field-hint`）；不得依赖未定义的类名（如只写 `.hint` 而无对应样式规则），否则说明文字退化为正文样式。
- **间距由 feedback 区自带**：`feedbackHeightMedium` 默认预留 24px，单行说明正好落在既有间距内，不会把表单撑高；多行说明允许自然折行，但不要再叠加 `margin-top` 之类的内联补偿。

### 9.17 破坏性操作的二次确认规范：弹窗内联确认优先于浮层气泡
- **适用场景**：会在服务端产生不可逆后果的操作，如覆盖挂载卷数据、删除归档、停止并重建容器等，一律需要二次确认。
- **在弹窗内不再叠浮层**：当操作入口本身位于 `NModal` 内时，二次确认必须在该弹窗页脚**就地展开**（`NAlert type="warning"` + 按钮组），**严禁**使用 `NPopconfirm` / `NPopover` 等以触发器为锚点的浮层气泡。浮层会盖住用户正在核对的数据列表，且在弹窗之上再叠一层气泡会造成层级混乱（如离线备份恢复弹窗早前即因此遮挡文件配对列表）。
- **确认条排版**：提示条与按钮组纵向排列（`gap: 12px`），提示条占满页脚宽度、文本左对齐；按钮组仍右对齐，顺序为「返回核对（默认按钮）→ 确认执行（`type="error"`）」。入口按钮用 `type="warning"`，终态执行按钮用 `type="error"`，形成风险递进。
- **确认态回退**：重新识别、移除任意一行、提交失败、弹窗关闭时必须回退到核对步骤。主体配对控件在确认态一律 `disabled`（只读快照），并对配对数据深侦听兜底：`watch(弹窗开关)` 处理 ×/遮罩关闭，`watch(scanRows, { deep: true })` 处理勾选、改选、移除等任何数据变更；不允许把确认态残留到下一次打开，也不允许出现「确认 A 却按 B 提交」。
- **条件不满足要说明原因**：入口按钮与终态执行按钮都必须按同一组条件（`scanRowsReady` / `volumeBusy` / `deploying`）置灰；原因既在列表上方以主题变量 `--text-warning` 提示，也在确认条内就地复述，避免被弹窗内滚区挤出视野。提交函数的守卫**不得静默 `return`**，必须给出 `message`，否则按钮看似可点却毫无反应。
- **离线导入弹窗的配对行布局**：文件行用三列 grid（文件信息 / 目标卷 / 移除），多行之间列宽严格对齐；识别状态标签过长时在文件列内折行，绝不把文件名压成省略号；汇总条给出份数、合计大小与配对状态标签。行数有硬上限（10 份），属 §9.4 的「辅助性小列表」例外：允许固定 `max-height` 内滚且不分页，但**必须在模板与样式注释中显式声明本例外**。
- **主题感知**：状态提示、警告文字一律走主题变量（如 `--text-warning` 在亮色为深琥珀、暗色为亮琥珀），严禁硬编码单一色值导致跨主题对比度断层（§9.1）。

### 9.18 运行日志页签（`AppRuntimeLogs.vue`）组件规范
- **页签常驻**：承载该组件的 `NTabPane` 必须用 `display-directive="show:lazy"`，保证切到别的子页签再切回时选中容器、筛选条件、滚动位置不丢失（§8.4）；仅靠组件内 `onActivated/onDeactivated` 不足以应对 `NTabs` 默认的 `v-if` 语义。
- **单一滚动源**：外层容器只负责撑高（`height: 100%` + `overflow: hidden`），滚动职责完全交给组件内 `.log-box`（`flex: 1` + `min-height: 0`，父级已 `height: 100%`，等价于 §9.7 要求的显式高度约束）；不得出现内外双层滚动条。
- **日志原文不可改写**：服务端对 `logs` 固定返回 `raw` 文本，前端按行渲染、着色、搜索、复制与下载；严禁把 JSON 结构重新 `JSON.stringify` 成带缩进的文本再当日志显示。下载文件名后缀必须是 `.log`；Blob URL 需在 `<a>` 挂到 DOM 并点击后延迟释放，不能同步 `revokeObjectURL`。
- **轮询纪律**：2 秒自动刷新必须带 in-flight 去重（慢响应时不叠加请求），请求序号同时用于丢弃「快速切换容器」的迟到响应；页签停用、应用切换、容器清单失效时除了清 timer，还必须递增请求序号作废在途响应，防止旧数据回填。失败保留上次内容并就地提示。
- **说明文字**：页脚提示按 §9.16 自带局部 `.tip-hint` 样式（12px / 行高 1.6 / `var(--text-secondary)`），不能只挂类名而无样式规则；viewer 角色在页签内明示无权，不留静默空白。

### 9.19 品牌区与侧栏折叠联动规范（`AppShell.vue`）
- **折叠状态单一事实源**：左侧栏折叠由 `navCollapsed` ref 承载并持久化到 `localStorage`（`watchman_nav_collapsed`）；顶栏品牌区与侧栏共用该状态，品牌区不得维护第二份折叠状态。
- **标题即时收纳**：折叠时品牌标题（`.brand-title`）经模板 `v-if` 即时隐藏，与侧栏 `side-nav-label` 同款语义（宽度过渡、文字瞬隐）；展开时随状态恢复显示。
- **Logo 与图标列对齐**：折叠态下 logo（30px）须与侧栏折叠后的图标列中心对齐——侧栏 52px、内边距 8px、右边框 1px → 18px 图标居中列中心 x≈25.5；header 左内边距 16px → logo 中心 x=31。折叠时顶栏左内边距改为 10.5px 补偿（`.app-top-header.collapsed { padding-left: 10.5px }`，过渡 `0.18s ease` 与侧栏宽度过渡同步），logo 中心随之落在 x=25.5。**严禁在 `.brand-logo` 上用负 `margin-left` 平移补偿**：`.header-left` 是 `overflow: hidden`，负 margin 会把 logo 左缘顶出裁剪区（左约 5.5px 被切），且切完可见中心也对不齐目标——2026-11-12 浏览器像素取证已确认该裁剪（六边形左描边消失、K 笔画左移 5px），`transform: translateX` 同样会被同一裁剪祖先切掉。
- **窄屏豁免**：≤768px 移动端品牌标题恒隐藏、侧栏强制 48px 自有几何；logo 平移规则仅作用于 ≥769px 视口，不得影响移动端布局。

### 9.20 主机列表与异地组网行列表对齐规范（`HostList.vue` / `NetworkList.vue`）
两页是同一套自定义 flex 行列表（非 `NDataTable`），共享列与间距必须取同一组数，任一页改动须同步另一页：
- **卡片与行内边距**：列表卡片内边距统一取 `--card-padding`（16px），行内边距统一 `18px 12px`——行内容左缘距卡片边恒为 28px，右缘同理；严禁一页卡片有内边距、另一页没有，或两页行内边距各写各的数。
- **工具栏放卡片内**：搜索/筛选工具栏一律放在列表卡片内部（卡片为纵向 flex，`gap: 12px`），不得一页在卡内、一页在卡外，否则搜索框左缘差出一个卡片内边距。
- **共享列同宽**：logo 列 54px、主机名列 190px、状态 pill 列 170px、第 4 列 200px，列间统一 `padding-right: 12px`；主机名 15px/600，状态 pill 内边距 `4px 14px`。
- **页面纵向节奏**：两页根容器 `gap` 统一 12px。
- **固定列宽必须锁死**：每个固定列宽的列（`flex: 0 0 <宽>px`）必须同时写 `min-width: 0`，抵消 flex item 默认的 `min-width: auto`（自动最小值 = 内容 min-content）。不写时，长内容会把列撑大、顶偏后面所有列：主机名 `instance-20260909-083055`（自然宽度 253px）实测把主机列表后续列顶偏 +30px、组网顶偏 +65～+96px，而 `.host-name` 上写好的省略号因列宽未受限全程不生效。主机名只在列内截断显示省略号，悬停看全名（已有 `title`）。
- **组网节点域名与版本**：`.node-fqdn-box`（`flex: 1` 的 `.col-node` 内）同样遵循截断口径——域名 `.fqdn-text`（`flex: 1` + `min-width: 0` + 单行省略号，`title` 悬停看全名）、版本 `.ver-text`（`flex-shrink: 0` 不被挤掉）、外层 `.node-fqdn-box` 补 `min-width: 0`。此前两者均无截断，长域名换行两行、窄视口下溢出盖住后面的打洞通道与操作列。
- **分页（自定义行列表不用 `NDataTable` 的 `pagination`）**：行列表数据全量在内存时走前端分页——独立 `NPagination` 嵌在卡片底部的全局 `.table-pagination-bar`（`flex-shrink: 0`，固定在列表下方），按计算切片渲染当前页（`filteredNodes.slice((page - 1) * pageSize, page * pageSize)`）；每页 20 条、可选 20/50/100；搜索/筛选变化回第一页，筛选收紧导致总行数变少时页码夹回最大有效页；`.node-list` 本身是数据区滚动容器（`flex: 1; min-height: 0; overflow-y: auto`），分页条不参与滚动；窄屏（≤768px）分页切 `simple` 紧凑形态（`useIsMobile`）。无数据时分页条不渲染。主机列表同为自定义行列表，走同一套独立 `NPagination` + 计算切片、每页 20 条、可选 20/50/100。
- **不对齐的边界**：第 5 列之后两页内容语义不同（主机列表是 IP/计费列，组网是节点域名弹性列/打洞通道/操作组），只保证左缘、右缘与前 5 列起点对齐，不强求后段列宽相同；组网行末 `.col-derp`（130px）与 `.col-actions`（272px）同样加 `min-width: 0` 锁死，且未连入行末探测按钮与其余状态统一为图标按钮，确保三按钮行（「加入组网 + Ping 测速 + 探测图标」）完整落在 272px 内、不会向左挤压「打洞通道」。
- **批量勾选列（异地组网与主机列表）**：行首另加 28px 复选框列（`flex: 0 0 28px`，批量操作用），共享列宽不变，logo 列起点相应右移 28px。`NDataTable` 页的勾选列取 40px（28px 放不下复选框 + 单元格内边距），通用批量口径见 §9.22。
- **卡片栏目点击快速筛选（仅主机列表）**：卡片的状态 pill、分组标签、系统版本、地理位置可点筛选，与工具栏的搜索、分组下拉、状态下拉同源（同一 `filteredHosts`），再点同一值即清除；筛中项给激活态（状态 pill 与分组标签描边、系统版本与位置变色加底），悬停以 `title` 明示筛选含义。系统版本与位置没有工具栏下拉，筛中时工具栏下方只出现一条可关闭的提示条，不常驻占位；IP 行本身仍是点复制，位置文本单独拦截、不触发复制；点击栏目须拦截冒泡，不得触发整行进详情。分组标签用 `NTag` 时注意其自身不透传 `onClick`，须包一层元素拦截点击。
- **行内操作进度（单机与批量共用）**：状态列下方的进度行（排队中/安装中/加入中/已完成/失败原因）单机安装/加入同样复用；安装/加入均为异步任务（POST 返回 task_id 后每 2 秒轮询），行内进度即任务轮询状态，刷新列表时清空旧进度。

### 9.21 异步数据首载状态规范
- **加载态与空态必须分开**：异步数据未返回前只显示单个 `NSpin`，不得渲染空态内容。空值初始值（如 `ref('')`）不能直接当「无数据」分支的条件，否则首屏会闪现一次错误的空态再跳回真实内容。
- **依赖数据的区块只在拿到真实数据后渲染**：安装命令、手动作脚本链接这类由令牌派生的内容，加载中与加载失败时都不渲染，杜绝 `<TOKEN>` 这类占位内容闪现；加载失败时只留重试入口（「生成注册令牌」按钮），不展示不可用的派生内容。
- **加载标志初始即为真**：`onMounted` 才发起请求时，标志必须在声明时就初始化为 `true`，不能等请求发出后再置真——首次渲染发生在 `onMounted` 之前，晚置真仍会闪现一帧空态。请求结束（成功或失败）后在 `finally` 中置假；重新生成等再次请求同样走该标志，旧值在请求期间不展示。

### 9.22 列表批量操作通用口径
各顶级列表页的批量操作统一按组网批量（`NetworkList.vue`）的范式实现，不另起一套：
- **勾选列**：自定义 flex 行列表取 28px（§9.20）；`NDataTable` 页的 `selection` 列取 40px。勾选按 id 存入 `Set` 跨页保留；刷新后清理已不存在的勾选；筛选变化时只清理已不存在的行，被筛掉的行保留勾选。服务端分页表全量行不在内存时，用行快照保留跨页选择，切回某页时刷新快照状态，执行以快照 + 服务端最终校验为准。
- **批量操作栏**：有勾选时出现，贴在筛选条下方、列表上方；样式与组网同款 `.batch-bar`（圆角 8px、`.batch-info` 13px/600、`.batch-summary` 12px）。栏内显示已选数量与可执行数量、成功/失败/跳过汇总、「重试失败」与「取消选择」；执行期间按钮禁用。
- **执行编排**：前端 3 路并发，复用单机接口，不为批量新开后端接口；逐条记失败原因、不吞整批；完成后汇总并提供重试失败。刷新列表时清空旧进度（执行中除外，进度保留到汇总展示）。
- **行内进度**：排队中/执行中蓝 `#3b82f6`、已完成绿 `#059669`、失败红 `#dc2626`；失败原因悬停看全文；执行中行操作列置灰禁用。render 函数生成的进度节点样式须走 `:deep()` 穿透。
- **二次确认**：删除、解绑、离开组网等危险操作走 NModal 弹窗内就地确认（§9.17）；目标清单只列前 5 项 +「等 N 个…」，内部滚动 `max-height: 180px`。
- **审计批量导出**：审计列表只做批量导出、不做批量删除。前端批量导出与服务端 `ToCSV` 同款：10 列（`id,timestamp,username,action,target_type,target_id,risk_level,result,ip,detail`）、原始 action 码与字段值、不做中文翻译、引用规则（仅含 `,`/`"`/换行才加引号，引号双写）、UTF-8 BOM、行按时间升序、文件名 `watchman-audit-selected-YYYYMMDD-HHmmss.csv`。
- **文件管理批量状态列**：宽 110px，仅独立文件管理页开启，主机详情文件页签不展示。

### 9.23 Headscale 预授权密钥（`AppDetail.vue`）
pre-auth key 是 Headscale 实例自己的凭据（运行期落在它自己的 `db.sqlite`，不是模板参数），因此生成、复制、写入组网预设全部收敛在**该应用的详情页**；组网设置只是消费方，不在那里重复生成入口。
- **卡片落位**：仅 `source_type=template` 且 `template_id=headscale` 时，在概览 `NDescriptions` 下方渲染 `.hs-key-card`（1px `--border-color` 描边、8px 圆角、12/14px 内边距）。头行左侧标题「预授权密钥（pre-auth key）」+ 状态 `NTag`（读取 `/network/config` 的 `auth_key_set`：读取中为灰色「读取中…」，已配置为绿色「已写入组网预设」，否则灰色「组网预设未配置」；读取失败按未配置展示，不打断详情页），右侧「生成密钥」`secondary` 按钮（viewer 禁用）。标题下 12px 灰字说明 `tailscale up --authkey=… --login-server=…` 的用法（命令用底色小号等宽 `code`），卡尾一行 12px 灰字说明「其它主机要一键入网时点写入组网预设」。
- **实例不一致告警**：卡片内按 host 比对组网的 `server_url` 与本应用 `template_params.SERVER_URL`（scheme/端口差异不算不同、任一为空不告警），不一致时渲染 `.hs-key-mismatch` 的 `NAlert type="warning"`（12px 正文、地址用等宽 `code`），说明密钥由本应用签发、按组网地址入网会被拒，并给出该改哪里；只提示不阻断保存。
- **生成弹窗**：`NModal preset="card"`、`width: 560px`，字段固定为「用户名（默认 `watchman`）→ 可复用 `NSwitch`（默认开）→ 有效期（默认 `24h`）」，一次只针对当前应用，不再有应用下拉。
- **结果区**：`success` 提示（用户 / 可复用 / 有效期）+ 只读 `NInput`（等宽字体）+「复制」（复制后变「已复制」）+ 12px 灰字「只回显一次、服务端不保存」。页脚无结果时为「生成」，有结果时保留次按钮「重新生成」并切换主按钮为「写入组网预设」（调用应用接口写全局预设，成功即关闭弹窗并把卡片状态改为已配置；响应 `server_url_match=false` 时改用 `message.warning`（8 秒）说明「已写入但不是同一实例」；失败在弹窗内报错、保留密钥可继续复制）。
- **组网设置弹窗**：预设 Auth Key 行只保留密码输入框与保存，输入框下方一行 `.authkey-hint`（12px 灰字）指引「到应用中心该 Headscale 应用的详情页生成，可一键写入这里」；不放置生成按钮，避免两处入口产出不同密钥。

### 9.24 通知订阅页签（`AlertList.vue`）
消息中心新增「通知订阅」页签，与「消息列表」「告警规则」「通知渠道 (Webhook)」并列，按 §9.5 与表格卡片彻底分层；它承载的是**订阅开关**，不是数据列表，因此不使用 `NDataTable`，也不分页。
- **工具栏**：左侧一句 `.result-count` 说明（「按业务场景独立控制『站内消息中心』与『Webhook 外部推送』」），右侧 `NSpace` 放「恢复默认」（`quaternary`）与「保存订阅」（`primary`，`loading` 绑保存中标志）。保存是整表提交（`PUT /alerts/scenarios` 带 `reset: true` 提交当前全部场景偏好，服务端只持久化与默认不同的项），不做逐行即时保存，避免中途刷新丢失编辑态；「恢复默认」提交 `{scenarios: {}, reset: true}` 删除全部覆盖值、以服务端返回的列表刷新表单，不另起确认弹窗。
- **分组卡片**：按 7 大业务域（主机 / 网络 / 应用 / 证书 / 安全 / 备份 / 系统）各一张 `NCard size="small"`，纵向堆叠（`.scenario-groups` flex 列、间距 12px、底部留 16px）。卡片头为分类 `NTag`（复用列表页同一套 `categoryMeta` 的标签色，分类色只定义一次）+「N 项场景」12px 灰字。
- **场景行**：`.scenario-row` 为左右两端对齐的 flex 行（8px/10px 内边距、6px 圆角、`var(--bg-card-subtle)` 底）。左侧 `.scenario-info`（`flex: 1`、`min-width: 0`）为场景名（13px/500）+ 默认级别 `NTag size="tiny" round`，下一行 `.scenario-desc` 12px 灰字说明；右侧 `.scenario-toggles` 固定不压缩（`flex-shrink: 0`、间距 18px），两个 `.toggle-item` 各为「站内消息」「Webhook」标签 + `NSwitch size="small"`。
- **开关渲染守卫**：两个 `NSwitch` 都带 `v-if="scenarioPrefs[item.key]"`——偏好数据未到位前不渲染开关，杜绝「开关显示为关、实际只是还没加载」的误读（§9.21 加载态与空态必须分开）。
- **角色口径**：该页签与规则、Webhook 的**读取**对所有登录角色开放，**保存/删除等写操作**仅 admin + operator（服务端 `hostWrite` 组强制）；viewer 点保存会被服务端 403 拒绝，前端只需如实展示错误，不静默伪装成功。viewer 读取 Webhook 配置时服务端返回遮盖后的 URL（仅 `scheme://host/********?********`），前端原样展示、不尝试还原。
