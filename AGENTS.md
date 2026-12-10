# 自研云堡垒机 / 主机管理助手 需求文档

> 参考对象：长亭百川云「牧云·主机管理助手 / 云堡垒机」
> 参考来源：<https://rivers.chaitin.cn/product/co1som8hp38s73e07jog> 及其官方文档 `/docs/zh/cloudwalker/{intro,function,start}`
> 背景：原 SaaS 服务说停就停、不提供服务，数据与可用性不可控，故自研一套可自部署的等价系统，核心目标是「自己掌控、永久可用、不依赖第三方 SaaS」。
>
> **必读 + 维护约定**：
> 1. 本文档**每次会话/每次任务开工前必须完整阅读**，并且**必须严格遵循其中的全部约束**（§7 代码质量校验、§8 前端工程与会话可靠性规范、§8.5 终端断线重连、§8.6 维护握手与告警防抖、`API.md` 接口契约、DESIGN.md §9 前端页面布局与组件规范等）。开工前先读、改代码时对照，不得凭印象或惯例行事；与文档冲突时以文档为准，若文档确实过时则先更新文档再改代码。
> 2. **文档分工与唯一事实源边界**：
>    - 本文档是系统功能需求、业务架构、通信协议（gRPC/WebSocket；REST 契约见 `API.md`）、数据模型、安全与审计边界、以及底层系统可靠性（长连接维护握手、终端会话持久化、RPC 锁纪律等）的**唯一权威事实源**。
>    - `DESIGN.md` 是前端 Web 控制台页面布局、视觉设计令牌（Design Tokens）、UI/UX 交互规范、组件选用与封装、CSS/SCSS 样式类名以及前端架构的**唯一权威事实源**（特别是 `DESIGN.md` 第 9 节「前端页面布局与组件开发规范」）。
>    - `API.md` 是控制端 REST API 契约（方法、路径、权限、关键入参与返回）的**唯一权威事实源**，按资源分组的表格呈现。接口改动先改 `API.md`，再在本文档对应功能章节补行为说明；本文档不重复罗列接口清单。
>    - **严禁在本文档中堆砌纯前端 CSS 类名、内边距度量、表单像素间距、按钮圆角等纯 UI 视觉实现细节**；凡涉及前端页面设计、布局结构、组件规范或交互美学的改动，必须完整维护并同步更新 `DESIGN.md`。涉及协议字段、数据模型与后端工程规则的，必须在本文档对应章节补齐；接口契约只写进 `API.md`，本文档只保留指向它的引用与行为说明。
> 3. **版本唯一真相源**：**版本完全由官方 Release 提供，严禁任何自行决定或拼凑版本的行为**。系统版本、安装包与升级清单必须 100% 来源于 Git tag 触发 GitHub Actions 产出的官方 Release（形如 `v1.2.3` / `v1.2.3-beta.1`）及 CI 生成的 `manifest.json`；严禁在任何环境部署或升级流程中私自捏造/拼接版本号（如 `0.1.0-<hash>`）。
> 4. **正文与章节标题不得出现「更新时间」式日期标注**：不要写 `（YYYY-MM-DD）`、`（YYYY-MM-DD 修复）`、`（YYYY-MM-DD 起）`、`（YYYY-MM-DD 加固）`、`落地日期：YYYY-MM-DD`、`调研日期：YYYY-MM-DD`、`已于 YYYY-MM-DD …` 这类变更时间戳（此处用 `YYYY-MM-DD` 占位，正文也不写具体日期）。本文档描述的是**当前事实**，不是变更流水：需要交代来历时用「此前 / 早前 / 旧实现」等相对表述，新增章节不带日期后缀（写 `§8.13 xxx`，不写 `§8.13 xxx（YYYY-MM-DD）`）。时间字段本身的格式、时区与接口时间参数按 §8.14（及 DESIGN.md §9.15）记录，不受此条限制。

---

## 1. 产品定位

简单、易用的主机一体化运维托管平台，用浏览器像「放羊」一样集中管理分散在各处（本地、内网、多云、家用）的服务器/PC，覆盖运维、监控、安全三类能力，面向个人开发者与小型团队自部署。

一句话：**一个自托管的 Web 控制台 + 装在被管主机上的 Agent，Agent 主动回连控制端，打通内网，实现远程运维、监控、安全审计。**

---

## 2. 总体架构

### 2.1 组件

| 组件 | 职责 | 说明 |
| --- | --- | --- |
| 控制端（Server / Console） | Web 控制台 + API 网关 + 接入服务 + 数据存储 + 告警引擎 | 自部署的中心节点，对外提供 Web UI 与 API，接收 Agent 回连 |
| Agent（被管端） | 采集主机信息、执行下发指令、提供终端/文件/Docker 操作通道 | 轻量常驻进程，兼容 Linux/Windows、arm64/amd64 |
| 组网模块 | 内网穿透 / 虚拟组网 | 把处于不同内网的主机打通成一个大内网 |
| AI 引擎 | 对接大模型，提供智能诊断、命令生成、报告解读等能力 | 可接入第三方模型（OpenAI / 兼容 OpenAI 协议的网关）或本地模型；通过统一适配层调用，模型可热切换 |

### 2.2 关键设计原则（对标原产品痛点）

- **无需开放端口**：Agent 主动出向回连控制端（WebSocket / 长连接），被管主机不需要公网 IP、不对外暴露 SSH/RDP 端口。
- **一键绑定**：控制端生成一条安装命令（含 token），在被管主机执行后即完成注册；Windows 提供安装包。
- **跨架构/跨系统**：Agent 兼容 Linux 与 Windows，兼容 arm64 与 amd64。
- **永久托管**：自部署，数据落本地，不受第三方停服影响。
- **自包含部署**：控制端可一键部署（建议 Docker / 单二进制 + 内置 DB），不依赖外部云服务。
- **AI 可选可插**：AI 能力为增强项，模型走统一适配层（兼容 OpenAI 协议），可接第三方或本地模型；未配置模型时系统其余功能照常可用，不硬依赖 AI。

---

## 3. 功能需求

### 3.1 主机绑定与管理（核心）

- **一键绑定**：控制台生成安装命令，复制到被管主机执行即完成绑定；Windows 可下载安装包点击安装。
- **主机列表**：展示所有已绑定主机，支持分组、搜索、筛选、排序。
- **主机详情**：进入单台主机的管理视图，按 tab 切换各功能模块。
- **IPv6 地址展示**：Agent 注册时扫描本机网卡（跳过 Docker/组网/VPN 等虚拟网卡，以及回环、链路本地、组播地址），把**全部**可用 IPv6 地址去重后上报——全局单播在前、ULA 在后，各自沿用系统枚举顺序（**刻意不排序**：枚举顺序近似「系统首选地址」，排序会把这个信号丢掉）。经 `RegisterRequest.ipv6_addrs`（field 17，`repeated string`）上报；服务端存进主机记录（`agents.json` 的 `ipv6_addrs`，空列表不覆盖旧值，兼容不上报的旧 Agent）。主机详情横幅在「IP 地址」下方增加「IPv6」行：首条作主地址展示（等宽字体、点击复制全文、超长以省略号收敛且 title 给全量），**多于一条时在地址后显示「共 N 个」入口**，点开浮层列出全部地址、逐条点击复制；地址与 `internal_ip`/`public_ip` 重复时去重后不重复渲染，一个都不剩则不显示该行。多前缀、双上行、开启隐私扩展（临时地址轮换）的主机因此不会只看到一条来路不明的地址。**偏好顺序与 `internal_ip` 相反**：`internal_ip` 面向本网段（ULA 优先），该行首位展示的是运维真正会去连的全局单播。
- **主机状态**：在线/离线状态实时显示。
- **解绑/卸载**：支持从控制端解绑主机，并支持卸载 Agent。

#### 3.1.1 Agent 直连接入地址

Agent 回连控制面的地址，新装机与已纳管共用同一入口；主控迁移时让 Agent 自动跟随新地址，无需逐台改 `-server` 旗标：

- **设置入口**：系统设置 → 安装部署「Agent 直连接入地址」卡片（仅管理员），填 `agent.grpc_host`（`host[:port]`，留空 = 跟随面板地址）。该地址同时是新安装命令的 `-server` 来源。
- **下发通道**：保存即经 `ServerMessage.config_update`（field 20，`ConfigUpdate.server_addr`）对在线 Agent 即时广播；离线 Agent 由下次重连时的 `RegisterResponse.server_addr`（field 10）兜底。重新保存同一地址可再次下发。
- **空值语义**：留空 = 跟随面板地址（新装机用面板地址 + :9090）；但对已迁走的 Agent，服务端下发的空 target = 「无意见」，**绝不清除** Agent 已有重定向——否则刚迁到新主控、新主控设置为空时会被清掉重定向、拨回旧地址无限横跳。重定向的清除只来自：回退、操作员改 `-server` 旗标、或服务端显式推回旧地址。
- **Agent 侧流程**：收到非空 target → 与当前有效地址相同则忽略 → 命中失败冷却（15 分钟）则忽略 → TCP 预检（3 秒）不通则忽略并留守原主控 → 通了才持久化到 `state.json`（`redirect_target` / `redirect_previous` / `redirect_applied_at`）并尽力同步 `agent.conf` 的 `server=` 行，随后断流按新地址重连（1 秒后，不走失败退避）。
- **回退**：重定向生效后连续失败满 10 分钟且旧地址预检仍通 → 回退旧地址并记失败 target；旧地址也不通则继续死磕新地址（防迁移中途横跳）。同一 target 失败冷却 15 分钟内不重复应用；失败 target 经 `RegisterRequest.redirect_failed_target`（field 16）上报、服务端存主机记录、主机详情横幅展示。
- **防抖**：5 分钟内收到「回拨上一个地址」的重定向视为两端互指（两侧都留了指向对方的重定向），拒绝并记日志，5 分钟后才接受（人为回迁不受影响）。
- **启动优先级**：有效地址 = 已持久化的 `redirect_target`（非空时）> `-server` 旗标。启动时旗标 ≠ 上次持久化的 `ServerAddr` 且有重定向 → 自动清除重定向（改 unit/重装自动清重定向，安装流程不受影响）。
- **面板展示**：主机详情横幅「回连地址」行显示 Agent 当前回连地址（`RegisterRequest.server_addr`，field 15 的回显）；有未处理重定向失败时另显「重定向失败」行。
- **旧设置迁移**：旧 `agent.redirect_to` 在加载时一次性并入 `agent.grpc_host`（grpc_host 已有值时 redirect_to 被丢弃并记警告），该键已从注册表移除。

### 3.2 资源监控

- **实时监控**：CPU、内存、网络吞吐、磁盘读写吞吐的实时占用情况。
- **单位口径**：内存（含 Swap）、磁盘容量、月流量与文件大小统一按国内云厂商控制台口径——**GB 标签、二进制数值**（1 GB = 1024³ B；阿里云/腾讯云/华为云控制台同样写 GB，数值本身是二进制的），与 `free` / `df -h` 看到的数值一致；网络速率用 **Mbps**（比特/秒，十进制，云厂商带宽口径），磁盘吞吐用 **MB/s**（字节/秒，十进制）。
- **网络质量监控（三网延迟 / 丢包率）**：按**电信 / 联通 / 移动**三个运营商分别探测（键固定为 `telecom` / `unicom` / `mobile`，map 化设计为后续扩展第四线路留出空间）。Agent 每 30 秒对每个运营商的探测目标各发起一轮 **TCP 连接探测**（`net.DialTimeout`，4 次尝试、单次 3 秒超时、尝试间隔 200ms），`MetricsSample.probe_results`（field 26，`map<string, ProbeResult>`）上报各运营商最近一轮结果：`ProbeResult.latency_ms` 为成功尝试 RTT 的**中位数**（毫秒；0 = 该轮无成功尝试），`ProbeResult.loss_pct` 为失败尝试占比（0–100，连不上即失败）。探测在独立协程运行、不阻塞指标采样，采集时只读最近一轮结果；某运营商至少完成过一轮探测才上报对应条目。探测目标按主机在「财务与规格」以**三个可编辑输入框**配置（电信 / 联通 / 移动，值形如 `zj-ct-v4.ip.zstaticcdn.com:80`，留空 = 不探测该运营商），经 `RegisterResponse.probe_targets`（field 9，`map<string,string>`，键 = 运营商、值 = `host[:port]`，端口缺省 80）在每次（重）连时下发；面板保存「财务与规格」后经 `ServerMessage.config_update`（field 20，`ConfigUpdate.probe_targets`）对**在线 Agent 即时下发**（`Registry.PushRuntimeConfig`，保存即生效），离线 Agent 收不到、由下次重连时的 RegisterResponse 兜底；每台主机带独立开关 `probe_enabled`（默认关闭）：开启才下发目标并在资源监控展示两张图，关闭时下发空 map、Agent 停止探测、前端不展示。三个目标全部留空时使用内置默认 **Zstatic CDN 三网节点** `{省份}-{ct|cu|cm}-v4.ip.zstaticcdn.com:80`（ct=电信、cu=联通、cm=移动），省份按主机注册时的 `location`（如「浙江省-杭州市」→ `zj`，兼容省/市/自治区后缀与无分隔拼接）自动解析，无法识别回落北京 `bj`；服务端校验目标必须是 `host[:port]` 形式的 TCP 端点（端口 1–65535、主机名 ≤253 字符、拒绝 URL scheme 与空格、键限三个运营商）。控制端存储降采样时**按运营商分别**累加：延迟仅对有数据的样本（latency>0）求平均，丢包率对有该运营商条目的样本求平均。前端资源监控提供「网络延迟」「丢包率」两张曲线图，每张三线（电信 #3b82f6 / 联通 #f59e0b / 移动 #10b981），tooltip 一次展示三家，无探测数据时图内明示暂无数据。**兼容说明**：本改造移除了早期的单目标协议（`RegisterResponse.probe_url` field 8 与 `MetricsSample.net_latency_ms`/`net_loss_pct` field 24/25）；更早版本的 Agent 收不到 `probe_targets`（字段 8 已删、字段 9 被旧代码忽略）即停止探测，其旧字段被新服务端按未知字段跳过，新旧组合均不会报错，升级 Agent 后恢复三网探测。`ConfigUpdate`同理：旧 Agent 收到未知 oneof 字段静默忽略、行为退化为下次重连生效，新 Agent 连旧服务端则永远收不到该消息、同样靠重连兜底，双向组合均无错误。
- **存储监控**：展示各挂载点的容量与占用情况；面板「硬盘」汇总按文件系统去重（同设备 bind/btrfs 子卷、同池 ZFS dataset 只计一次），容量按 1024 进制显示、与 `df -h` 对齐。
- **历史监控**：默认保存 7 天历史数据，支持按起止日期、时长查看历史占用曲线。
- **自定义阈值告警**：可按参数设置告警条件（见 3.11 监控告警）。

### 3.3 系统状态

- **进程清单**：进程名、PID、UID、CPU/内存使用率、启动时间，支持排序，支持结束进程。
- **网络端口**：协议、监听地址、进程名等端口信息。
- **系统账号**：系统用户名、账号状态、UID 等。
- **登录历史**：登录用户名、登录状态、登录时间等记录。
- **防火墙端口控制（Linux v1）**：系统状态页签内「防火墙」子页签，按 ufw → firewalld → iptables 顺序探测当前后端与启用状态并展示规则（端口/协议/放行或拒绝）；放行/关闭 = 填端口 + TCP/UDP，Agent 用固定 argv 执行（不拼 shell 字符串），支持删除规则，重复放行幂等算成功；放行与拒绝按端口/协议互斥，切动作时先删反向规则（ufw/firewalld 首条匹配生效，留着反向规则再追加正向规则不会生效）；ufw 只认入方向规则，OUT 方向规则不展示、不参与冲突判断；Agent 侧单次操作整体 8 秒预算（服务端 sysinfo 10 秒超时内作答，超时快速失败并报「请稍后重试」）；9090（Agent 回连端口）前端、服务端与 Agent 三重硬拒，22 二次确认，仅 admin/operator 可操作、viewer 只读，放行/关闭/删除记高危审计，老 Agent 不认新操作时前端显示「需升级 Agent」。审计走 handler 内显式埋点（端口进 detail、失败也记），不在中间件规则表内，测试 TestExplicitAuditRoutesExcludedFromMutationTable 钉死该口径。v1 不做一键启用防火墙（`ufw enable` + 默认拒绝会断 SSH，只显示状态与手动指引）、端口范围、源 IP 限制、Windows。

### 3.4 Docker 管理

> Docker 面板定位为**运行时观测与运维**（容器/镜像的查看、启停、日志、终端、镜像加速），**不再承担应用部署入口**。所有新建服务一律走 §3.7 应用中心统一部署。

- **容器管理**：容器运行状态、名称、镜像、资源使用、暴露端口、创建时间；默认展示全部容器（含已停止容器，由工具栏「显示已停止容器」开关切换，数据源走 `ps_all` 并复用给镜像使用状态）；支持启停、重启、删除、查看日志；支持批量操作。
- **纳管状态列**：容器列表识别 `watchman.app=<appID>` 与 `com.docker.compose.project=watchman-<appID>` 标签：由应用中心部署的容器显示「应用中心纳管」并可跳转对应应用详情；标签指向的应用已删除时显示警告；无标签的外部/临时容器如实标注；对「外部/临时」及「纳管记录已删除」容器（排除 `watchman.managed=proxy` 等系统托管反代及 `watchman-fwd-*` 中继容器）提供「纳管」入口（仅 admin/operator），跳转 `/apps/create?host_id=<当前主机>&adopt_container=<容器名>` 进入应用中心接管流程。
- **部署新应用**：容器页签工具栏提供「部署新应用」入口，跳转 `/apps/create?host_id=<当前主机>`，预选目标主机后由应用中心完成创建。
- **镜像加速**：主机详情 Docker「镜像」页签提供「镜像加速」入口，支持查看当前主机的 `registry-mirrors`、快捷选取常用国内加速源（DaoCloud、1ms 等）、手动编辑加速镜像列表，保存后自动平滑更新 `daemon.json` 并重载 Docker 守护进程，无需停机或重启现有容器。
- **容器终端**：一键进入容器 shell。
- **镜像管理**：镜像名称、ID、大小、创建时间、使用状态（使用中/未使用，按是否被任意容器引用，含已停止容器）；支持删除单个、批量删除、清除悬空镜像；深度清理带磁盘占用预览（已停止容器、未使用镜像/网络、构建缓存，可选同时清理未使用卷），应用中心纳管的已停止容器（含 -prev 回滚容器）受保护不删除。
- **系统清理**：主机详情「系统清理」页签（与 Docker 页签并列）。先预览每类可回收量（包管理器缓存、journal 日志、临时文件、旧日志），勾选后确认执行，分项回显每步回收量。发行版族按 `/etc/os-release` 判定：Debian 系（`ID` 为 debian/ubuntu 或 `ID_LIKE` 含 debian）用 `apt-get clean` 清 `/var/cache/apt/archives`；RHEL 系（`ID` 为 rhel/centos/fedora/rocky/almalinux/alinux/anolis/amzn/ol 等或 `ID_LIKE` 含 rhel/centos/fedora）优先 `dnf clean all` 清 `/var/cache/dnf` 与 dnf5 的 `/var/cache/libdnf5`，无 dnf 的老系统（CentOS/RHEL 7）回退 `yum clean all` 清 `/var/cache/yum`，两者都缺失时该步明确报错；其余系统直接提示不支持。类别 id 沿用历史名 `apt_cache`（跨发行版表示「包管理器缓存」，改名会破坏老面板/老 Agent 的协议兼容），预览的标题/描述按实际发行版族展示（APT 缓存 / DNF/YUM 缓存）。journal、临时文件、旧日志三类在两端通用，与发行版无关。执行为高危审计操作，5 分钟超时。autoremove 不在 v1 范围内。
- **一键安装 Docker**：若主机未安装 Docker，控制端可一键为其安装。**安装源由调用方选择**（`source` 字段，见 API.md「Docker」）：`auto`（默认）按**主机所在地**选路——控制端用主机注册时上报的 `location` 判定，境内（可识别为中国大陆省级行政区或国家名「中国」）走国内 docker-ce 镜像、境外（任何其他地区名，含港澳台）直接走 `get.docker.com`，判定不出（`location` 为空，即注册时地理查询失败）才退回「国内镜像 → 官方脚本」的历史顺序；两条路各自失败会回退另一条。`official` 只走官方脚本，适合境外主机——对它来说三家国内镜像只是三次必然 DNS 超时；`mirror` 只走国内镜像，适合不能访问 `get.docker.com` 的主机。三个取值是服务端白名单常量，脚本内容始终在服务端拼装（只把枚举关键字替换进 `DOCKER_INSTALL_SOURCE`、把判定结果替换进 `DOCKER_INSTALL_REGION`，不接受调用方文本），非法值返回 400；各分支失败时的文案分别指向「换官方源」「换国内源」或手动安装。**区域判定口径**（`dockerInstallRegionOf` → `cn` / `intl` / `unknown`）：`location` 形如「浙江省-杭州市」（ip-api 的 RegionName-City）时经 `rpc.IsMainlandLocation` 判定是否中国大陆——认省级行政区名（省/自治区/直辖市，含「广东深圳」这类拼接写法）、国家名「中国」，以及 ip-api 未翻译的拼音/英文省名（`Zhejiang-杭州`、`Inner Mongolia`、`Guangxi Zhuang`；ip-api 只翻国家名、regionName 仍为英文，不认这一层会把境内主机误判成境外）；港澳台与任何其他地区名一律算境外；空串算未知。判定只在控制端做，脚本不探测网络——境外主机不会为镜像白跑三轮超时，境内主机也不会先撞 `get.docker.com` 的 DNS 墙；安装日志首行会写明 auto 走了哪条（`auto: mainland-China host…` / `auto: overseas host…` / `auto: host region unknown…`），失败时用户也可在下拉里显式换源。**入口形态**：Docker 页为分体按钮——主按钮直接跑 `auto`（一次点击即开始安装，与加安装源之前等价），右侧箭头下拉只列 `official` / `mirror` 两条显式路径；应用详情安装弹窗为「安装源下拉 + 安装按钮」。两处失败后都在弹窗内就地给出安装源下拉与「重新安装」，安装中禁止关闭弹窗（请求仍在后台执行），避免关窗后结果无人接管。**镜像源细节（auto / mirror 分支）**：依次尝试阿里云 `mirrors.aliyun.com/docker-ce`、华为云 `mirrors.huaweicloud.com/docker-ce`、清华 TUNA `mirrors.tuna.tsinghua.edu.cn/docker-ce`，每个源按 `/etc/os-release` 的 `ID` 选路：Ubuntu/Debian 走 apt（`gpg` + `sources.list.d/docker.list`，codename 取 `VERSION_CODENAME`/`UBUNTU_CODENAME`，架构取 `dpkg --print-architecture`），CentOS/RHEL/Fedora 走 dnf/yum（直接取镜像的 `docker-ce.repo`），Rocky/AlmaLinux/Alibaba Cloud Linux（`alinux`）/Anolis 映射到 `centos` 子树（镜像不单独发布对应目录，centos 与之 ABI 兼容；`alinux` 安装 `centos/docker-ce.repo` 时自动将 `$releasever` 固定为兼容主版本 8/9，避免 Alinux 3 下 `$releasever=3` 导致 404 或引导用户误装 `podman-docker`），Alpine 走发行版仓库 `apk add docker docker-cli-compose`。安装包集合为 `docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin`，老仓库缺少插件包时回退只装核心三个；apt/yum 失败会清掉本次写入的源文件，避免污染宿主机后续 `apt-get update`（清理前先把宿主机原有的 `docker.list` / `docker-ce.repo` 备份为 `*.watchman-bak`，三家镜像全部不可用时恢复原文件——安装器覆盖的可能是运维自建的源，不能一删了之；成功则删除备份）。下载优先 `curl`、缺失时回退 `wget` 并带连接/总时长上限，官方脚本 `sh` 失败时清掉 `/tmp/watchman-get-docker.sh`。所选路径全部不可达时以非零退出码结束并给出可操作文案（曾出现 `curl` 失败后脚本仍继续执行 `systemctl`/`docker` 导致假性「安装完成」，现安装后强制执行 `command -v docker` 校验）。**apt 锁竞争按「等一下、不行就停」处理**：宿主机开机后常跑 unattended-upgrades 或运维手动升级，dpkg 前端锁被占时 apt 会立刻失败；此前每面镜像 × 两轮包集合会把同一条 `Could not get lock /var/lib/dpkg/lock-frontend` 原样打六遍、再被官方脚本以同样原因补一刀。现 `apt-get` 统一带 `-o DPkg::Lock::Timeout=120` 等待而非立即报错，输出落临时文件并按 `Could not get lock` 识别锁竞争；命中即返回专用状态码中止镜像循环（不再换源重试，官方脚本同样要跑 apt）、还原本次写入的仓库文件，最终日志点名「另一个 apt/dpkg 进程占用 dpkg 前端锁」并给出 `while fuser /var/lib/dpkg/lock-frontend >/dev/null 2>&1; do sleep 2; done` 的等待命令，可用 `fuser` 时附带占用 PID，无 `fuser` 时回退 `lsof /var/lib/dpkg/lock-frontend`、再回退 `pgrep -a 'apt|dpkg'` 列出占用进程并给出对应等待命令。apt 与官方脚本的输出各落一个 `mktemp` 私有临时文件（不用固定 `/tmp` 文件名），`trap ... EXIT` 清理；官方脚本（`official` 模式及 auto 的官方分支）同样 grep `Could not get lock` 识别锁竞争，命中即按锁专用文案收尾、不再误报为 get.docker.com 不可达，也不再回退镜像。下载统一带重试（curl `--retry 2 --retry-delay 1`、wget `-t 2`），单次 `curl: (35) Recv failure: Connection reset by peer` 不再让整条镜像/官方路径直接判死。脚本内含 systemd 与 sysvinit 双启动路径（`systemctl enable --now docker` 失败回退 `service docker start`）。执行超时为 600 秒（一条路径失败后仍要回退另一条，多源尝试需要更长预算），前端请求超时同步放宽为 630 秒。

### 3.5 在线终端（Web Terminal）

- **浏览器内 SSH/Shell**：无需本地安装客户端，浏览器随时连接主机终端。
- **免密登录**：通过配置登录账号实现一键免密登录。
- **多标签**：同一主机可开多个终端标签。
- **主题切换**：提供多套终端主题。
- **终端分享**：生成临时口令 + 分享链接，支持「观看」「控制」两种模式，多人可同时使用同一个终端，拥有者可实时查看/打断/终止分享。
- **登录行为配置**：全局登录行为可选「禁止登录 / 口令登录 / 缺省账号登录」；也可为单台主机单独配置登录账号，单机配置优先于全局。
- **Windows 支持**：支持 PowerShell / CMD。

### 3.6 文件管理

- **目录操作**：新建目录、移动目录（可同时改名）。
- **文件操作**：上传、下载、复制、移动、删除、预览、编辑、权限编辑（chmod，0–07777；Windows 主机不支持）、压缩为 tar.gz（同目录、同名加序号）、复制路径。
- **点击文件名打开**：点目录名进目录，点文件名直接打开预览/编辑（同菜单入口，含 2MB 上限与内容嗅探）。
- **初始化路径**：可配置进入文件管理时的默认路径。
- **大文件/进度**：上传下载需展示进度。

### 3.7 应用中心（统一部署入口）

> 原主机级「应用市场」Tab 与 Docker「创建容器」表单已废弃删除：所有应用部署（模板/单镜像/Compose/Git）统一收敛到全局应用中心，主机详情不再有应用市场页签。模板目录接口（见 API.md「应用中心」）保留，作为应用中心「应用模板」来源的数据。

- **四种部署来源**（`Application.source_type`）：
  - `template`：内置模板一键部署（Nginx、Redis、MySQL、PostgreSQL、雷池 WAF、Headscale 等），只填模板参数即可拉起；模板经 `ResolveTemplate` 解析为镜像 + 启动命令 + 环境变量 + 默认端口/卷 + 健康检查路径，走与应用中心一致的引擎部署流（持久化、健康检查、滚动替换）。模板参数分两类：环境变量（进容器 env）与配置参数（只用于渲染模板配置文件，如 Headscale 的 server_url）；带配置文件的模板在 `docker run` 前把渲染后的文件写到目标主机（base64 落盘，与 raw_compose 写 compose.yaml 同款），模板是文件的唯一事实源、重新部署会覆盖手改内容。模板参数在部署后仍可修改：应用详情页「编辑应用配置」按模板目录（`/apps/catalog` 的 `env_fields` + `config_params`）渲染输入项，保存走 `PUT /apps/:id` 的 `template_params`（整体替换、仅 `template` 来源可传），服务端用与部署同一个 `ResolveTemplate` 预校验（必填缺失 / server_url 非法 / DERP 非法当场 400，不会存成下次部署渲染不出来的状态；创建 `POST /apps` 走同一套校验，非法模板参数直接 400、不落库，不再出现「创建成功但首次部署必失败」的僵尸记录），再点「保存并重新部署」即按新参数重渲染——已部署的模板应用换登录地址、追加 DERP 中继不需要删应用重建。Headscale 模板的两个配置参数都只进 `config.yaml`：`SERVER_URL` 是客户端拨的登录地址（形如 `http(s)://host[:port]`，绑域名就用域名），`DERP_MAPS`（可选、逗号或换行分隔、最多 4 个）追加自建 derpmap 地址——官方公共 DERP map 恒为垫底（自建中继不可达时仍有兜底），两者都在 `ResolveTemplate` 前置校验，非法地址直接拒绝部署。**模板健康检查必须是匿名存活端点**：`HealthcheckPath` 会被拼成 `http://127.0.0.1:<首个宿主机端口><path>`，而部署管线只把 2xx 当通过（12 次 × 5 秒后判失败并移除本次启动的替换容器），所以这个路径必须无需认证、直接返回 200。Headscale 模板早期写的是 `/key`——Noise 公钥端点，客户端必须带 `?v=` 能力参数，裸 GET 返回 400，结果每次部署都必然卡满探测窗口后失败，容器本身早已正常启动却被移除；现改为 `/health`（无需认证的存活探针），并在 `apps.json` 加载时把既有应用的自动地址（仅 `http://127.0.0.1:<端口>/key` 这一形态）一并修好，操作员手填的地址不动。首次部署（没有可回滚的旧版本）健康检查失败时，记录文案为「健康检查未通过，已移除本次启动的容器」，不再误称保留了旧版本。**预授权密钥（pre-auth key）不属于模板参数**：它是 Headscale 运行期写在 `db.sqlite` 里的凭据，模板只渲染 `config.yaml`；它又是这台实例自己的凭据，所以生成与消费都在**应用详情页**——Headscale 模板应用的概览下方渲染「预授权密钥」卡片（`AppDetail.vue`，仅 `source_type=template` 且 `template_id=headscale` 时出现），点「生成密钥」在应用容器内执行 `headscale -c /etc/headscale/config.yaml users create <用户>`（用户已存在视为成功）→ `users list -o json` 按 name 精确匹配取**数值用户 ID** → `preauthkeys create --user <ID> [--reusable] --expiration <时长>`（缺省 `watchman` / 可复用 / `24h`）。三处 CLI 事实必须遵守：`preauthkeys create --user` 的 flag 是 uint64 **用户 ID，不是名字**（传名字直接 flag 解析失败，故先列用户；解析不到 ID 就报 502，绝不猜）；flag 名是 `--expiration`（`--expiry` 不存在）；官方镜像是 distroless、二进制在 `/ko-app/headscale`，脚本一律先 `docker inspect -f '{{.Path}}'` 取真实入口点再 `docker exec`（脚本本身跑在宿主机，宿主机有 shell）。用户名与有效期走白名单校验、所有参数经 `shellQuote` 转义进 POSIX sh 脚本（不接受调用方拼命令）；有效期里的 `d` 在服务端换算成 `N*24h` 再下发（`--expiration` 是 Go duration，没有 `d` 单位，透传会被 CLI 拒绝并变成假性 502），响应 `expiry` 回的是实际下发的归一值；**stdout 与 stderr 分开解析**——`users list -o json` 只读 stdout（headscale 会往 stderr 写版本/弃用提示，拼起来再 `json.Unmarshal` 会把正常输出误判成「定位不到用户」），stderr 仅用于错误摘要，密钥兜底解析也要求 token 含 `-auth-` 片段，绝不把日志行当密钥回显；仅 `template` 来源且 `template_id=headscale` 可用，Windows 主机与离线 Agent 分别 400 / 503，容器不存在/未运行时脚本直接给出可读原因，命令非零退出或解析不到 `hskey-auth-…` / `tskey-auth-…` 返回 502 并附输出摘要（`POST /apps/:id/headscale/preauthkey`）。密钥只回显一次、服务端不落库；弹窗内「写入组网预设」走 `POST /apps/:id/headscale/preauthkey/apply`（再次校验 `^(hskey|tskey)-auth-[A-Za-z0-9_-]{8,}$`），由路由注入的 `SetNetworkPreset` 把密钥写进 `network.Store` 的全局 `AuthKey`（只改密钥、不动控制面地址，故不触发控制面探测），写成功后组网设置弹窗的预设密钥即显示「已设置」。**密钥只对签发它的那一个实例有效**：apply 时按 host 比对组网 `server_url` 与本应用 `template_params.SERVER_URL`（scheme/端口差异不算不同，任一为空视为未知），不一致仍写入、但响应 `server_url_match=false`，应用详情卡片常驻告警并在 apply 后弹警告——不做硬拦截，管理员可能先写密钥再改地址。组网设置弹窗本身只保留填写/保存（下方一行灰字指引去应用详情生成），不在那里重复生成入口——同一能力只留一个来源，避免两处入口给出不同密钥。
  - `image`：直接输入镜像引用（`nginx:alpine`、`registry.example.com/app:1.0`）部署单容器；同时承载 **GitHub Actions 远程构建联动模式（低配主机零编译部署）**：
    - `Application` 新增可选字段 `registry_vault_id`（引用 Vault 中的 `Username + Secret` 认证，如 GHCR / Docker Hub / 私有 Registry）与 `ci_repo`（关联源仓库名或地址，用于前端生成 `.github/workflows/watchman-deploy.yml` 模板并识别来源），并开放 `auto_deploy`；
    - 拉取私有镜像前（`pullImage` / `ensureImagePresent`），若配置了 `registry_vault_id`，Agent 使用一次性临时 `DOCKER_CONFIG` 目录（`mktemp -d` + `docker --config "$TMP" login ... --password-stdin` + `docker --config "$TMP" pull` + `trap` 清理），凭据不写入宿主机全局 `~/.docker/config.json`，且从部署日志中脱敏；
    - `POST/GET /apps/webhook/:token` 针对 `image` / `raw_compose` 应用免除 Git 分支匹配，支持携带 `Authorization: Bearer <token>` 或 URL token，可接收可选 `{tag?, image?, actor?}` 载荷：显式传 `tag` 时校验合法 tag 字符并在同仓库名下替换为新 tag 落库升级；传完整 `image` 时必须与原镜像仓库名一致（禁止 Webhook 篡改为任意外部镜像源）；均以 `trigger=ci` 触发 `StartCIDeploy` 拉取新镜像并滚动替换（`raw_compose` 支持直接拉新重起或附带镜像替换前校验）；
    - `Deployment` 新增 `image_ref` 快照字段，每次 `image` / `template` / `git` 成功部署记录实际落地的完整镜像引用，使使用不可变 tag（如 `:${{ github.sha }}`）的镜像应用可直接通过 `StartRollback` 按历史 `ImageRef` 回滚（使用 `:latest` 浮动标签且无差异快照时提示建议在 Workflow 中打 SHA 标签）。
  - `raw_compose`：在线编写 Docker Compose YAML 编排微服务栈（同样支持 CI/手动 Webhook 触发升级与 `compose_content` 快照回滚）。
  - `git`：链接 Git 仓库（GitHub App 统一选仓或手动 URL + 凭据金库），支持 Dockerfile / Compose 构建，推送自动部署（GitHub App 级事件或通用 `/apps/webhook/:token`）；新增 Monorepo 与浅克隆部署约定：
    - **浅克隆与分支/换源适配**：Agent 拉取代码默认采用 `git clone --depth 1 --branch <branch>` 浅克隆；日常更新先校验 `origin` URL 是否匹配（若用户改了 `repo_url` 则清理重克隆），再执行 `git fetch --depth 1 --force origin <branch>:refs/watchman/target` + `checkout --force refs/watchman/target` + `reset --hard refs/watchman/target` + `clean -fd`（允许随时在详情页改切任意分支）。回滚指定历史 commit（`pin != ""`）时若本地浅历史缺少该提交，先尝试 `git fetch --depth 1 origin <pin>`，不支持按 SHA 浅取的远端在 `.git/shallow` 存在时回退 `git fetch --unshallow origin`、非浅仓直接 `git fetch --force origin` 后再检出；
    - **Monorepo `build_context` 对双模式统一生效**：Dockerfile 模式执行 `docker build -t <tag> -f <dockerfile> <buildContext>`（工作目录为仓库根，`dockerfile` 与 `build_context` 均相对于仓库根目录，禁止 `..` 与绝对路径）；Compose 模式进入 `join(repoDir, buildContext)` 工作目录下执行 `docker compose -f <composeFile> -p watchman-<id> up -d --build --remove-orphans`（`composeFile` 相对所选工作目录或仓库根，使子项目内 `.env`、`build: .` 与相对卷路径正确解析）。
- **GitHub App 统一部署与代码源收口（彻底替代 PAT 与逐仓 Webhook）**：
  - **单一 GitHub 集成入口**：下线历史经典 PAT 账号连接（`gitprovider` 包、`/git/*` 接口、`git_provider.json`）与逐仓 Webhook 自动注册（`/apps/:id/webhook/sync`、`/apps/:id/github-app/switch`）；系统设置「代码源集成」（`GitProviders.vue`）只保留 **GitHub App** 配置卡片，其他私有仓库（未被 App 覆盖的 GitHub 仓、GitLab/Gitee/自建 Git）与私有镜像仓库统一走凭据金库（Vault 新增语义类型 `git_token` / `container_registry`）。
  - **一次安装覆盖全部/部分仓库**：面板「系统设置 → 代码源集成」新建 GitHub App（Manifest 两步流：填名称 + 目标（个人/组织）→ 跳 GitHub 创建 → 回调换 code（1 小时内，state 防 CSRF，state 嵌在 redirect_url 的 `github_app_state` 参数里带回——submit URL 的 query GitHub 不保证透传）→ 配置落盘；或手动填已有 App 的 App ID/私钥/Webhook Secret）→ 到 GitHub 安装页选账号/组织与仓库范围 → 面板「同步安装」拉取安装与完整仓库元数据清单。**名称可留空**：`DefaultAppName` 生成 `watchman-<8 位小写 hex>`，响应回传实际取值、前端回填以便重试；填了名称则原样使用。
  - **完整仓库元数据（`InstallationRepo`）**：`Installation.Repos` 从裸字符串切片升级为结构化条目（`full_name`、`private`、`description`、`default_branch`、`language`、`pushed_at`），并兼容旧 `github_app.json` 中字符串数组格式的无缝反序列化；`/github-app/installations/repos` 返回带安装账号信息的完整清单并按最近推送时间倒序排列，创建页选仓后自动采纳仓库真实的 `default_branch`。
  - **事件入口**：GitHub App webhook（见 API.md「GitHub App」），HMAC-SHA256 验签、恒时比较、`X-GitHub-Delivery` 去重；仅 `refs/heads/` 分支推送触发，tag 推送跳过；push 按 `repository.full_name` 归一化匹配应用，分支匹配 + `auto_deploy` 门 + `watch_paths` + 在途校验，复用 `StartDeployment`，`trigger=github-app`；`installation`/`installation_repositories` 事件同步安装状态与仓库清单——`installation_repositories` 的 `added`/`removed` 按事件负载就地增删缓存仓库清单（不额外调 GitHub API，删除最后一个仓库也如实落空列表；本地尚无安装记录时按事件里的 installation 对象补建），`installation` 事件的仓库清单刷新走异步，upsert 本身同步落盘，持久化失败返回 5xx 供 GitHub 重投；卸载则相关应用降级提示——`deleted` 事件把「删除安装记录」与「受影响私有仓库记入 `degraded_repos`」合并为一次落盘（`RemoveInstallationAndMarkDegraded`，失败 5xx 让 GitHub 整事件重投），`installation_repositories` 的 `removed` 同样把被移出的私有仓库记入降级清单，公开仓库不记录（匿名拉取仍可用）；`degraded_repos` 经 `GET /github-app/status` 下发，应用详情按 `repo_url` 命中时提示重新安装 App 或配置 Git 访问凭据，代码源集成页列出受影响的仓库；仓库重新被覆盖（`added` 事件或全量同步）即自动清除对应条目）。安全入口开启时该端点仍可达（secentry 豁免）。
  - **触发与跳过可观测性（`TriggerEvent`）**：应用存储为每台应用维护最近 30 条推送/CI 触发记录（落盘于 `<dataDir>/app_triggers.jsonl`，按应用索引持久化），`github-app` Webhook 与通用 `/apps/webhook/:token` 无论 `triggered`、`skipped`（分支不匹配、未命中 `watch_paths`（附变更路径摘要）、在途部署占用、`auto_deploy` 未开）还是 `rejected` 均记入事件流，经 `GET /apps/:id/triggers` 在详情页直观呈现。
  - **部署取数优先级（唯一规则）**：应用显式指定的 `auth_vault_id` 凭据 > GitHub App `installation token`（现取现用、内存缓存 1h、过期前 5 分钟刷新；仓库不在缓存清单时用 App JWT 调 `GET /repos/{owner}/{repo}/installation` 定向确认，命中即直接取 token、不再全量刷新，404 视为未覆盖并负缓存 5 分钟；同一安装的并发未命中合并为一次取用，取 token 的 HTTP 调用不持全局锁，慢响应不阻塞其他安装）> 公开匿名拉取。**刷新合并语义**：部分安装刷新失败时保留其旧缓存（只丢 GitHub 侧已不存在的安装），失败数如实返回调用方；配置变更/断开时清空内存 token 缓存并以代次号作废在途取用（旧身份签发的 token 不缓存、不返回）。
  - **统一仓库探测（`POST /apps/inspect-repo` + AI 创建助手）**：探测服务迁移自原 `gitprovider` 至独立 `repoinspect` 模块，令牌按上述唯一优先级链（`Vault > GitHub App Installation Token > 匿名`）获取，支持请求显式指定 `branch` 与 `build_context` 子目录，使仅配置 GitHub App 的用户在创建页与 AI 创建助手中均能探测私有仓库配置。
  - **凭据存储**：App ID/私钥/Webhook Secret 存 `github_app.json`（dataDir、0600、tmp+rename 原子写、API 永不回显），**不用 Vault**——Vault 是用户自管凭据的 UI，程序性塞入系统私钥反而会暴露在 Vault 界面。
  - **前端交互**：GitProviders.vue 展示 GitHub App 管理卡片（创建/手动/安装/同步/断开/事件地址复制，以及按安装实时展示 Actions 推送所需权限就绪/升级指引）；AppCreate.vue 统一为 4 个部署来源（应用模板 / 容器镜像 / Compose 编排 / Git 源码仓库），Git 内默认单下拉选仓（支持按安装账号筛选、显示 `[私有]`/简介/语言、行内跳转修改 App 选仓并就地同步），支持切手动 URL（命中 App 范围时自动识别托管）并正式暴露 `build_context` 输入及「GitHub Actions 远程构建」一键切换；AppDetail.vue 开放 Git 与镜像应用全字段编辑（分支实时下拉或输入、仓库地址、Git/Registry Vault 凭据、构建方式/路径、`build_context`、超时、`auto_deploy` 开关与 `watch_paths`）、Actions Workflow 一键复制及一键推送工作流/Secrets 到仓库弹窗（支持指定 Dockerfile 相对路径，默认仓库根目录 Dockerfile；并开放工作流文件路径、Secrets 前缀与构建参数三项，见下条）与触发事件动态卡片。
  - **同仓库多应用一键推送（多镜像）**：面板是「一应用一镜像一生命周期」，同一仓库出多个 GHCR 包就是多个 `image` 应用共用一份 `container_registry` Vault 凭据。此时一键推送必须三项各取各的：`workflow_path`（工作流文件名，缺省 `.github/workflows/watchman-deploy.yml`，第二个应用改 `watchman-deploy-edge.yml`，否则第二次提交 409 撞同一文件）、`secret_prefix`（Secrets 前缀，缺省 `WATCHMAN_`，第二个应用用 `WATCHMAN_EDGE_`，否则两应用互相覆盖 webhook 地址导致一边永不部署）、`build_args`（多行 `KEY=VALUE`，写进 `with.build-args`——Dockerfile 默认国内源而 runner 在境外时靠它换官方源）。生成模板的构建 `context:` 取应用的 `build_context`（请求 `build_context` 优先，缺省沿用应用值，仍为空取 `.`），必须与面板部署同一目录：子目录 Dockerfile（如 `edge/Dockerfile`）若把 context 停在仓库根，Dockerfile 里相对自身目录的 `COPY scripts ./scripts` 会在 runner 上解析到仓库根并报 `"/scripts": not found`（面板部署强制用 `Application.BuildContext`，CI 模板此前硬编码 `context: .`，是该错误的根因）。生成模板按镜像仓库名做 `cache-from` / `cache-to` 的 GHA 缓存 scope（`type=gha,scope=<repo slug>`），避免多镜像共用 `latest` 层级缓存互相污染；与仓库自带 matrix 工作流并存时，模板只负责「构建单镜像 + 回调面板」，不替代仓库原有构建。
  - **存量数据平滑兼容**：`Application` 加载兼容旧版 `webhook_auto_managed` / `github_hook_id` / `webhook_error` 字段并在新保存时渐进清理；对于曾由 PAT 自动注册过逐仓 Webhook 的历史应用，前端检测若留有旧标记则提示管理员按需到 GitHub 仓库移除旧 Webhook；`git_provider.json` 保留在磁盘但不被控制端读取或写入。
  - **监听目录（Watch paths）**：git 来源应用可配 `watch_paths`（仓库相对目录前缀或精确文件路径，空 = 监听全部）；push 触发时先比对本次推送的变更文件（取自 push 事件 `commits[].added/removed/modified`），无一命中则跳过本次部署并记录跳过事件（含实际变更路径摘要）；GitHub App 事件与通用 Webhook 两条路径共用同一套提取与匹配。拿不到文件清单时照常部署：GitLab/Gitee 推送不带文件清单、GitHub 一次 push 超 20 个 commit 会截断 `commits` 数组，此时无法判断、以部署为准并记日志；手动重新部署/升级不受监听目录影响。
  - **前提与边界**：GitHub App 事件投递要求面板有 GitHub 可达的公网地址。Manifest 的 `hook_attributes.url` / `redirect_url` / `url` 与状态接口的 `webhook_url` 统一走面板对外地址解析（见下文「面板对外地址统一解析」小节，唯一配置来源是绑定的 `security.panel_domain`，未绑定则取请求 `scheme://Host`）；地址来自绑定域名时前三者视为显式配置（`public_url_configured=true`）；未绑定域名时地址取自浏览器访问方式（内网 IP/localhost），GitHub 投递不到，创建页与设置页弹 warning；反代终结 TLS 时对外 scheme 不再凭请求头推导（见下文「面板对外地址统一解析」）：面板自身未开 SSL 时对外地址为 http，如需 https 须开启面板 SSL、让 :443 实际提供 TLS。内网面板不在自动推送范围内。权限清单：`contents:write`（拉取代码并提交工作流文件）+ `metadata:read` + `workflows:write`（GitHub 强制要求提交 `.github/workflows/*.yml` 必须具备）+ `secrets:write`（写入 Actions Secrets `<前缀>WEBHOOK_URL` / `<前缀>WEBHOOK_TOKEN`（前缀默认 `WATCHMAN_`）等，使用 `golang.org/x/crypto/nacl/box` 的 anonymous sealed box 加密）；只订阅 `push`（安装事件自动处理 `new_permissions_accepted` 并刷新缓存权限）；存量 App 缺写权限时在设置页与推送失败响应中给出精确缺失项及 GitHub App 权限/安装页跳转链接；v1 不含 PR 预览。
  - **审计**：`github_app_manifest`（low）/ `github_app_config`（high）/ `github_app_disconnect`（high）/ `github_app_install_sync`（medium）/ `app_actions_setup`（high，一键推送工作流与 Actions Secrets）；已移除 `git_token_set`、`git_account_delete`、`app_webhook_sync`、`app_github_app_switch`。
- **集成组网端口转发（4 层 TCP 流量中继）**：
  - 组网转发彻底从独立的假应用收敛为**具体业务应用的内置 4 层网络中继能力**（与 7 层 HTTP/HTTPS 域名反代并列）。
  - 用户在部署或维护任意具体应用（模板/镜像/Compose/Git）时，可开启「组网端口转发」，指定**入口主机**（`mesh_forward_host_id`，如带公网 IP 的跳板机/网关节点，不能是应用主机自身）、**入口监听端口**（`mesh_forward_entry_port`，1~65535）与**目标端口**（`mesh_forward_target_port`，缺省预填应用暴露端口）。
  - **部署引擎自动联动**：主应用在应用主机成功部署后，引擎自动在入口主机调度运行 companion `alpine/socat` 容器（`watchman-fwd-<appID>`，`--entrypoint /usr/bin/socat`，`TCP-LISTEN:<entryPort>,fork,reuseaddr TCP:<targetIP>:<targetPort>`）。
  - **双路径自动解析**：应用主机与入口主机双方均在异地组网内时，流量经 Tailscale 组网直接指向应用主机 Mesh IP（`100.x:targetPort`，应用主机无需公网 IP）；若未组网则平滑回退直连路径（应用主机公网 IP 或内网 IP）。
  - **全生命周期协同**：应用的主机启停（`stop`/`start`/`restart`）及彻底删除（`purge`）自动协同操作入口主机上的中继容器；关闭转发或修改配置时自动平滑更新或清理旧中继容器（加固）：
    - **创建与更新同一套校验**（`validateMeshForward`）：开启转发时入口主机必填、入口主机不能是应用主机自身、入口/目标端口均须 1~65535；更新时应用主机不可变更，故以存储的 `host_id` 为准校验。
    - **（入口主机， 入口端口）全应用唯一**（`meshForwardConflict`）：创建与更新均校验（更新排除自身），冲突返回 409 并提示占用方应用名。
    - **入口主机变更/关闭转发即拆除旧中继**：入口主机变更时先按旧坐标 `CleanMeshForwarder`（新表单已清空旧字段，不清理会遗留孤儿容器）；purge 以**记录过入口主机**为准（而非仅看 Enabled 开关），历史遗留配置仍可被回收。
    - **更新响应同步化**：应用更新接口（见 API.md「应用中心」）在转发配置变化时同步执行 `SyncMeshForwarder`，结果经响应字段 `mesh_forward_target`（生效的中继目标）/ `mesh_forward_warning`（同步失败原因）返回，不再只依赖异步协程。
    - **中继清理失败不再静默**：`CleanMeshForwarder`/`SyncMeshForwarder` 改为返回 error；更新时入口主机变更或禁用转发，先预清理旧中继，失败则 409 且不落库（旧坐标得以保留，杜绝孤儿中继）；部署成功路径的中继失败仍只记 WARN（记录告警并允许主服务上线，避免辅助中继故障阻断主部署）。
    - **部署完成重读存储**：`finishDeploySuccess` 创建中继前重新 `GetApp`，应用在部署期间被删除则跳过并在部署日志说明（消除用过期指针建中继的竞态）。
    - **启停联动结果可观测**：`containerAction`（stop/start/restart）对中继容器的联动失败（入口主机离线/执行失败/非零退出）以响应字段 `relay_warning` 上抛，主操作仍按自身结果返回。
  - **拓扑预览协同**：创建页与详情页的流量拓扑实时呈现 TCP 4 层中继链路与 7 层 HTTP/HTTPS 反代链路。
- **端口绑定范围**（`PortMapping.bind_scope`）：每条端口映射可选「公网开放」（默认，`-p host:container` 绑定 0.0.0.0）或「仅异地组网」（`-p <tailscaleIP>:host:container` 只绑定主机 Tailscale IP，公网不可达）。选择「仅异地组网」时目标主机必须已加入组网，引擎找不到 Mesh IP 时降级为公网绑定并在部署日志中告警。
- **域名与反代集成**（见 API.md「应用中心：域名绑定」）：
  - **系统托管反代容器（对齐 1Panel OpenResty / dokploy-traefik 的面板托管反代模式）**：反代 Nginx 不要求宿主机安装任何 nginx 服务（宝塔式宿主安装污染系统、跨发行版负担，不采纳），而是由系统在绑定域名时于目标主机**自动初始化并持续保障**专用伴生容器 `watchman-proxy-nginx`（`nginx:alpine`，`--restart unless-stopped --network host --label watchman.managed=proxy`，挂载 `/opt/apps/nginx/conf.d:/etc/nginx/conf.d:ro` 与 `/opt/apps/nginx/certs:/opt/apps/nginx/certs:ro`，两个宿主目录由保障脚本 `mkdir -p` 自建，不假定运维手工准备）。命名**刻意脱离 `watchman-app-*` 用户应用命名空间**（防用户部署同名 nginx 应用劫持/冲突，与 dokploy-traefik 保留名同哲学）。`ensureProxyNginx` 幂等保障：先跑 30s 检查脚本（mkdir 两目录 + `command -v docker` + `docker info` + `docker inspect` 容器状态与两挂载），容器运行中且挂载齐全则跳过重建（秒回、不动用户在线服务）；缺失/停止/挂载不符/用户手工改坏 → 执行 300s 重建脚本（`docker rm -f` 吞不存在 → `docker run` 重建 → sleep 2 验 running，起后即退则抓 `docker logs --tail 30` 分类），与 socat 中继容器同一套幂等替换先例（`server/internal/apps/proxy.go`）。bind 在目标主机 hub 解析后、**证书解析前**执行 ensure（基础设施坏了快速失败，不浪费同步 ACME 签发）；ensure 与文件推送/续期回推共用 `pushMu` 全串行（重建不与在途 reload 竞态），但**不跨证书解析持锁**（慢 ACME 不阻塞他人）。`RepushAppCerts` 系统动作**不做 ensure**（保持轻量；容器被手动删除由下次用户绑定自愈）。**`--network host` 的因果**：local 模式上游是 `127.0.0.1:<port>`，bridge 网络下容器内 127.0.0.1 指向容器自身（流量黑洞），host 网络下语义正确且 80/443 直监听宿主（无 `-p` 映射需维护）。**错误分类**（`classifyEnsureError`，纯字符串表驱动可测）：Docker 不可用 → 409「一键安装或启动 Docker」；80/443 被占（nginx 日志含 `address already in use`）→ 409；`nginx:alpine` 拉取失败 → 409「配置镜像加速」；其余 → 500 + 日志摘要（≤200 字符截断），绝不静默吞错。**Windows 主机前置 400**（「反代绑定暂仅支持 Linux 主机」）：保障脚本假定 Linux 宿主，明确拒绝而非在 docker exec 深处晦涩失败。vhost 443 块含 `client_max_body_size 64m;`（nginx 默认 1m，走反代的上传会被 413 静默截断）。**保留 nginx 而非 Traefik 的取舍**：gateway 模式上游是另一台主机的 mesh/公网 IP（Dokploy 的 docker.sock label 发现无法表达跨主机）；nginx 容器零 docker.sock 攻击面；证书中心是唯一证书真相源（ACME/续期/回推闭环，不建第二套）；conf.d 文件推送 + agent reload 与既有实现零迁移成本。
  - `local` 模式：应用所在主机运行系统托管反代容器，上游 `127.0.0.1:<port>`。端口取第一个发布端口：表单/模板的 `ports[0].host` 优先，其次解析 `raw_compose` 编排文件的首个发布端口（服务按名字典序，首个有效的 `host:container` 或长格式 `published`；仅容器端口、端口范围、IPv6 写法跳过不猜），两者皆无时回落 8080（`defaultUpstream` / `syncFirstPort`）。**存量 8080 占位修复**：非手动记录上存的 `127.0.0.1:8080` 只是「当时无端口信息」的占位，不是选择——下次反代同步（重新绑定/迁移）时若已能解析出真实端口则自动修正为该端口；手动指定的 upstream 永不改写；真实发布 8080 的应用重算后值不变。证书续期回推只推证书文件、不重算上游，不触发该修复。
  - `gateway` 模式：另选一台有公网 IP 的网关主机运行 Nginx，公网流量在网关卸载 TLS 后转发到应用主机。**异地组网不是必需条件**，上游按两条路径自动解析（`defaultUpstream`）：
    - **组网路径**：应用主机与网关主机**双方都已在组网内** → 上游取应用主机的 Tailscale Mesh IP（100.64.0.0/10），应用主机无需公网 IP、可隐藏在 NAT 后；
    - **直连路径**：否则 → 上游取应用主机的**公网 IP**，无公网 IP 再回退**内网 IP**（同局域网/VPC 场景），仅两者皆无时才报错并要求在详情页手动填写 Upstream。
    - 上游永不用 `127.0.0.1`（会指向网关自身造成流量黑洞）；网关主机**不能是应用主机自身**（相同场景即 local 模式）。
  - **多域名与证书自动匹配（宝塔式站点模型）**：
    - **契约（`ProxyDomains []DomainBinding`）**：`Application.Domain` 单值字段升级为 `ProxyDomains []DomainBinding`（`{domain, cert_id, auto, https, force_https}`），一个应用支持绑定多个独立域名；**绑定域名不要求证书**——`cert_id` 可省略/留空，表示由服务端按域名自动匹配当前可用的覆盖证书（命中则物化 ID 并置 `auto=true`，未命中则 `cert_id` 留空、该域名只走 HTTP）。运行期没有动态 SNI 匹配：Nginx vhost、续期回推、删除守卫都读已存储的 ID。**每个域名可单独设置是否启用 HTTPS**（`https`，`*bool`：nil/true = 启用，有可用证书则 443、无证书则先只开 80；false = 仅 HTTP，不匹配也不签发证书）。**强制跳转 HTTPS**（`force_https`，默认关闭：80 端口直接提供明文访问；开启时 80 端口 301 跳转 https）仅在该域名渲染出 443 块时生效，无证书时忽略。
    - **自动匹配口径（`hub.FindUsableByDomain`）**：与 `FindByDomain` 同一套确定性排序（精确 SAN > 通配符；通配符标签深度多者优先；`NotAfter` 新者优先；证书 ID 字典序兜底），但只接受**当前可用**的证书——已生效（`NotBefore ≤ now`）、未过期、且私钥材料齐全；过期/未生效/缺私钥的证书不会被自动选中（`CertUnusableReason` 给出原因）。**解析不阻断绑定**：`resolveProxyCerts` 逐域名解析，`https=false` 的域名直接清空 `CertID` 给 nil-cert pair，启用了 HTTPS 但没有可用证书的域名同样返回 nil-cert pair 并计入 `missing`（响应字段 `missing_domains`，不再是 400），本次绑定照常写入主机、按纯 HTTP 立即生效。
    - **显式证书仍严格校验**：传了具体 `cert_id` 时按显式绑定处理（`auto=false`），校验存在性（400）、**SAN 覆盖域名（`cert.DomainCovers`，未覆盖 400）**与私钥材料完整性（409）；显式指定的过期证书仍允许保存（便于接管遗留材料，UI 标注），下次续期按身份回推。UI 标注的口径：手动指定行的提示按证书有效期给语气——已过期或尚未生效时为警告（仍允许保存，仅说明后果），有效时才为正常；手动下拉里过期证书的剩余天数不写「剩余 0 天」，直接标「已过期」。缺私钥无法从列表数据判断（私钥永不出网），只按有效期标注，不可用的最终判定仍以服务端绑定校验为准。
    - **`auto` 标志持久化**：服务端自动选中的绑定记 `auto=true`，前端展示为「自动匹配：<证书 SAN>」；重新载入后该行仍按「未指定证书」提交，下一次保存会按当时可用证书重新解析——避免把已物化的旧 ID 钉成显式选择，导致证书过期后绑回旧证。存量迁移与遗留单域名解析同样写 `auto=true`。
    - **多域名 Nginx Virtual Host 渲染**：统一生成至单文件 `watchman-<appID>.conf`，为每个渲染出 443 的域名独立生成 HTTP 80 server 块与 HTTPS 443 反代 server 块，各自引用专用证书与密钥文件（`/opt/apps/nginx/certs/<domain>.crt` 与 `<domain>.key`）。**`cert_id` 为空的域名只渲染 80 块**（不出现 `listen 443`、`ssl_certificate`、`return 301`，`force_https` 一并忽略），该域名先以明文提供访问、待证书就绪后由异步升级重放绑定才长出 443 块。80 块按该域名的 `force_https` 渲染：开启时 `return 301 https://$host$request_uri`，关闭时直接反代上游（与 443 同款 location 块，只是明文、`X-Forwarded-Proto http`，同样带 `client_max_body_size 64m`）。**双栈监听**：服务主机上报过可用 IPv6 地址（`RegisterRequest.ipv6_addrs`）时，每个 server 块在 `listen 80` / `listen 443 ssl` 之外另加 `listen [::]:80` / `listen [::]:443 ssl`，纯 IPv6 公网主机否则收不到 Cloudflare 回源；未上报 IPv6 的主机只渲染 IPv4 监听，避免 IPv6 内核禁用的主机上 nginx 起不来。HTTP-01 临时转发 vhost 同样按服务主机是否上报 IPv6 决定是否加 `listen [::]:80`。解绑应用反代或彻底删除应用时，联动清理全部绑定域名的证书与配置文件（含从 HTTPS 降级为 HTTP 而不再需要证书的域名）。
    - **身份优先证书回推（Identity-First Re-push）**：证书自动化续期成功后，`ProxyHandler.RepushAppCerts` 遍历各应用，优先匹配 `binding.CertID == crt.ID`（或存量未物化空 CertID 条目且域名覆盖）；更新并热重载 Nginx，杜绝多厂商/新签证书跨应用漂移劫持。
    - **确定性最佳证书匹配（Deterministic SAN Ranking）**：`FindByDomain` 改为绝对确定性排序：精确 SAN 匹配 > 通配符覆盖；通配符按标签深度（label count）多者优先；再按剩余有效期 `NotAfter` 新者优先；证书 ID 字典序作为确定性 tie-breaker。驱动覆盖探测端点、存量条目解析与面板 SNI 降级。`storeResult` 保存续期证书时严格保留管理员既有 `Remark`。
    - **证书删除守卫与强制清绑（Delete Guard & Force Override）**：删除证书接口（见 API.md「证书中心」）检查证书是否正被任何应用的 `ProxyDomains` 引用（按物化后的 `cert_id` 匹配，自动匹配物化的绑定同样受守卫）；若有引用则返回 409 Conflict 并列出占用方应用名称，防止误删生产在线证书；支持传入 `?force=true` 强制删除，删除时通过回调解耦将相关应用的绑定 `cert_id` 安全置空（回落「待重新绑定」的自动解析语义，不破坏正在运行的 Nginx 实例）并完成删除。**面板守卫**：面板显式绑定的证书（`panelCertInfo` 返回的 `SSLCertID`）另受面板守卫，一律 409，`?force=true` **不可绕过**——面板绑定只能从「系统设置 → 面板域名与证书」解除后才能删除（cert 包内无安全的反向解绑入口，放行 force 会回到删证后面板静默换证）。**守卫触发条件收紧**：仅当面板 SSL 启用且证书来源模式为 `cert_center` 时拦截；切到 custom PEM 或关闭 SSL 后残留的 `SSLCertID` 不再拦删除（面板此时并不实际服务该证书）。残留风险：面板 SSL 开启但未显式绑定时，面板实际服务的是 `FindByDomain(panelDomain)` 命中的证书，删掉那张证书仍不会被守卫拦截（已收紧回退链：已绑定域名时不再回退 `List()[0]` 任意证书，仅无域名时保留该兜底）。
    - **存量数据平滑迁移与物化冻结**：Store 加载 `apps.json` 时自动将历史 `Domain` 字段迁移为 `ProxyDomains=[{domain: Domain, cert_id: ""}]`（`auto` 未标记）；存量空 `cert_id` 条目在首次证书回推或迁移同步时，由 `resolveBindingCerts` 用 `FindByDomain`（确定性最佳匹配）解析并以 `auto=true` **物化冻结回写**到应用元数据，实现无缝平滑升级。该路径**刻意不做可用性过滤**（不用 `FindUsableByDomain`）：正在服务线上流量的存量绑定不能因为证书刚好到期就解析不到而中断回推，运维人员从应用详情重新绑定才会走「只认当前可用证书」的自动匹配口径。
    - **前端多域名行式编辑器与自动优先交互**：`AppDetail.vue` 与 `AppCreate.vue` 统一为「域名输入 + HTTPS 开关 + 实时证书状态」行式编辑：域名输入防抖 400~500ms 调证书覆盖探测（见 API.md「证书中心」），显示「已匹配可用证书：<SAN>（保存时自动绑定）」/「已有覆盖证书但当前不可用（原因），保存时先按 HTTP 生效并尝试后台签发」/「暂无覆盖证书，保存时先按 HTTP 生效并尝试后台签发」，**不再自动预选具体证书**（不再出现逐域名必选的证书下拉）。每行带 HTTPS 开关（默认开启；关闭时该行隐藏强制跳转开关、不发起覆盖探测、不匹配也不签发证书，提示「仅 HTTP 访问」）。详情页进页不自动探测（只查看不触发请求，查看不是编辑），探测只在域名输入改动时触发；未探测行的提示留空、「暂无可用证书」区不收录，不按无证书误报；新探测排期时即作废旧结果与在途请求，探测进行中的行同样按「未知」处理，不按旧结论闪烁提醒。手动指定收进「高级：手动指定证书」折叠区，逐域名一个 NSelect，首个选项为「自动匹配（推荐）」（真实 `value: ''`，符合 §8.3.1 例外），其余选项格式化为 `SAN 列表 · 颁发者 · 剩余天数`。`AppMigrateModal` 与 `AppTopologyPreview` 支持多域名展示与拓扑节点证书状态联动。
  - 网关主机 ID 持久化在 `Application.proxy_gateway_host_id`，解绑时同时清理应用主机与网关主机两侧配置，并清空该字段（修复：此前解绑残留旧网关 ID 的脏字段）。
  - **反代加固**：手动 `upstream` 实行严格白名单（仅 IP/严格主机名 + 1~65535 端口，拒绝空格与 `;{}#$/?@` 及缺失端口，非法 400）；`SyncProxyForHost` 两分支改用存量 upstream（空值/非法值回退默认计算）与存量 `ProxyWebSocket`（不再硬编码 true），网关模式下存量 upstream 若仍指向旧应用主机则重新计算（防迁移后网关指回旧主机，旧主机离线无法确认时按手动值保留）；`Application.ProxyWebSocket` 为 `*bool`——nil 表示未记录选择（存量记录、未传该字段的绑定），渲染时等同 true（与改动前恒 true 一致），仅显式 false 关闭，杜绝存量应用迁移后静默丢失 Upgrade 头。`SyncProxyForHost` 网关分支补齐 Windows 拒绝、`ensureProxyNginx` 与逐域名证书推送（与 local 分支对称）；绑定失败时补偿删除本次写入的 conf 与已推证书并再 reload（破损 conf 不再滞留 `conf.d` 毒化后续 `nginx -t`，但写 conf 之前失败时不删已推的新证书——旧 conf 仍引用旧证书路径，删了反而让旧 conf 引用缺失文件）；换绑时清理旧目标主机的旧 conf 与被剔除域名的证书，清理失败进响应 `warnings`（首绑跳过旧目标清理）；解绑时离线主机/exec 失败/reload 非零各进 `warnings`，`UpdateApp` 失败改返 500（此前静默丢弃却报成功），解绑同时清 `ProxyWebSocket`；绑定/解绑成功响应新增可选 `warnings` 字段。**补偿双守卫与上游手动标志**：`pushVhost` 的 `confWritten` 只在写 conf 成功后才置位（此前先置位，写失败时补偿会删掉完好的旧 conf 与已推新证书）；`nginx -t` 失败时补偿只在 `-t` 输出归因到本应用时触发（提及本应用 conf 文件名或本次推送的证书文件——证书缺失时 -t 报的是证书路径而非 conf，必须算归因），输出未提及本应用时保留本次 conf+证书并记日志（超时等无法归因的失败保持原有补偿行为）；手动 `upstream` 端口串必须全数字（`+8080` 此前被 `Atoi` 放过、到 nginx 才拒收，现直接 400）。新增 `Application.ProxyUpstreamManual`：`bindProxy` 在请求带 `upstream` 时置 true、无 upstream 的重绑清零、解绑清零；`SyncProxyForHost` 网关分支对 manual 记录直接沿用存量、跳过旧主机启发式重算（此前手动值撞旧主机+首发布端口会被当计算值覆盖），存量未标记记录继续走既有启发式，local 分支恒沿用不变。
- **证书自动匹配与就地签发编排**：
  - **覆盖探测**（见 API.md「证书中心」）：复用 `hub.FindByDomain` 确定性同源匹配（精确 SAN 或通配符覆盖子域名、不含通配符裸域名本身），响应带 `usable` 与 `reason`：有可用证书时返回可用证书，仅有不可用证书（过期/未生效/缺私钥）时返回不可用原因，完全没有覆盖时返回未覆盖。PEM 永不出网；前端永不复刻匹配规则、预检与最终绑定不会分叉；域名非法/空/通配符的校验语义与反代 `validProxyDomain` 镜像一致。
  - **签发配置 composable**（`web/src/composables/useCertIssuance.ts`）：集中 ACME 账户列表（预填默认账户）、challenge 单选（自动推荐 / HTTP-01 / DNS-01）、dns-mng 就绪判定（`enabled && base_url` 同款）、`canIssue`（仅 admin）与签发任务日志弹窗状态。应用绑定流程**不再由前端发起签发、不再轮询**——签发参数作为 `auto_issue`/`account_id`/`challenge` 随绑定请求交给服务端后台执行；前端只保留 `openTaskLog(taskId, domains)` 用于 pending 卡片里查看签发日志。
  - **异步签发与 `proxy_pending`（绑定永不因缺证书失败）**：
    - **绑定先落地 HTTP**：`bindProxy` 分三段——`planProxyBind`（纯校验：域名合法/重复/跨应用占用、mode、网关非应用主机、upstream 白名单、Windows 守卫，不做任何主机写）→ `resolveProxyCerts`（自动匹配证书；`https=false` 的域名清空 `CertID`，启用 HTTPS 但没有可用证书的域名给 nil-cert pair 并计入 `missing`）→ `applyProxyBind`（`ensureProxyNginx`、算上游、`pushVhost`、`UpdateApp` 持久化并清 `ProxyPending`、`cleanupStaleProxyTargets`）。无证书域名进入渲染即为 80-only vhost，**请求同步返回 200**（响应带 `domains`/`mode`/`upstream`/`missing_domains`/`pending`/`message`/`warnings`），不存在"缺证书 400 / 202"分支。
    - **后台签发条件**：仅当 `missing` 非空、请求带 `auto_issue=true` 且调用者角色为 admin 时，`startPendingBind` 启动后台任务；非管理员或未开启自动签发时该批域名保持纯 HTTP，并在 `warnings` 中提示"已按 HTTP 访问，如需 HTTPS 请管理员签发证书"。
    - **自动验证方式对不可达 HTTP-01 的跳过**：`auto`（默认「HTTP-01 优先」）在续期/后台场景下先判断 HTTP-01 是否真能被 CA 取回——目标域名由应用主机反代承载、且面板未绑定对外域名时（既无服务主机转发 vhost 回传、域名也不指向面板），面板本地挑战必然 pending 到 10 分钟授权轮询超时才回退；此时若 DNS-01 可用则直接选 DNS-01，并在 `[挑战选择]` 日志写明「HTTP-01 无法回传验证，自动改用 DNS-01」。判据经 `Hub.SetHTTP01LocalUnusable` 由 wiring 层注入（应用绑定命中 + `settingsStore.BaseURL("", "")` 为空）；域名未绑定应用、或面板已绑定域名（可走转发 vhost）时行为不变，显式选择 HTTP-01 也不受影响。
    - **`Application.ProxyPending *ProxyPending`**（json `proxy_pending`）**只记录意图、不是证书记录**：`{Domains, Mode, GatewayHostID, Upstream, WebSocket, AccountID, Challenge, MergeCertID, SeparateCerts, TaskID, TaskIDs, Status, Error, CreatedAt, UpdatedAt, ServingHostID}`，`Status` 仅 `issuing`（签发中）/ `failed`（失败，站点继续 HTTP）。后台签发支持三条路径：① 默认新签合并：用 `hub.StartBindIssueTask` 为缺失域名签发**一张多 SAN 证书**，**失败必须在证书中心留记录**（证书 ID 由域名集合 `bindCertID` 派生，同一批重试覆盖同一条记录，若该固定 ID 已为 `issued` 则另开随机 ID，被删后重试前清墓碑）；② **按域名各自独立签发（`separate_certs=true`）**：当缺失域名 ≥2 且未传 `merge_cert_id` 时，为每个缺失域名分别调用 `hub.StartBindIssueTask` 独立签发单域名证书，`TaskIDs` 记录全部任务（`TaskID` 保留首任务以兼容单任务视图），`pendingTaskVerdict` 等待所有运行中任务结束后再统一判定失败或升级；③ **同应用原地扩签合并（`merge_cert_id`，与 `separate_certs` 互斥）**：当同一应用存在已绑定的可自动续签 ACME 证书（非手动上传/手动 DNS-01/IP 证书、非 pending/failed/renewing、合并去重 SAN ≤ 100）且调用方传入 `merge_cert_id` 时，`startPendingBind` 走 `hub.StartReissueTaskWithForward` 将缺失域名并入该证书原记录原地扩签（经 `pendingMultiForwardSpec` 覆盖全部服务主机），扩签期间原域名继续由旧材料提供 HTTPS（零中断），失败不改动原证书 SAN 与材料，成功后 `reconcilePendingBind` 优先将缺失域名绑定至 `pp.MergeCertID` 升级为 443。**扩签域名集 = 目标证书中仍被承载的域名（绑定了该证书的应用域名，或面板自身绑定的域名）∪ 本次缺失域名**：已解绑/应用已删的域名会被自动剔除，不再随扩签（或之后的续期）一起重签——没有主机为它应答 HTTP-01，留着也只会让证书长期覆盖废弃名称；剔除结果写入绑定日志。**续期同样收缩**：`finishRenew` 经注入的 `SetServingDomainsFilter`（wiring 层指向 `ProxyHandler.LiveCertDomains`，判定口径与扩签一致：应用绑定、面板域名、通配符、IP 一律保留）先裁剪标识符再下 ACME 订单；裁剪后一个都不剩时不签空单，改为跳过续期、暂停该证书自动续期并在证书日志写明原因（避免每轮扫描重复失败）。通配符始终保留（无法按子域枚举判定承载），被剔除后证书收缩、需要时重新绑定即触发新签发；目标证书的域名全部不再被承载时返回 400，要求直接签发新证书。
    - **后台编排（`server/internal/apps/proxy_pending.go`）**：`RunPendingLoop` 启动即 reconcile 一次、随后 30s ticker + `pendingWake` 唤醒（`kickPending` 在绑定/重试后立即触发；进程生命周期，`stop=nil`）。`reconcilePendingBind` 不持 `pendingMu` 做慢操作：先评估任务终态（`pendingTaskVerdict`：无 TaskID 超 2 分钟 →「签发任务未启动」，任务丢失超 30 分钟 →「签发任务已丢失」，`TaskFailed` → 任务错误），再检查全部缺失域名是否已被可用证书覆盖（优先匹配 `pp.MergeCertID`），覆盖后以 `pendingEpoch` 守卫重放 `planProxyBind` + `resolveProxyCertsWithPreferred` + `applyProxyBind`（`UpdateApp` 会把 `CertID` 物化进绑定且不自动开启 `force_https`，升级为 443；清 `ProxyPending` 时同样受 epoch 守卫，避免覆盖期间人工改动被冲掉）。重放的整批绑定沿用 pending 里存的 mode/网关/upstream/websocket，保证升级不改变拓扑。
    - **HTTP-01 转发**：后台任务按 `pendingForwardSpec` / `pendingMultiForwardSpec` 自行构造 `cert.HTTP01ForwardSpec`（仅 challenge 为 auto/http-01 且面板对外地址可解析时下发临时转发 vhost），与证书中心签发同一机制；通配符仍只能 DNS-01（后台自动签发对通配符走 auto 时由 ACME 侧择路）。
    - **幂等与清理**：同域名同模式（含 `merge_cert_id`）重复保存复用同一个 pending（`samePendingBinding` 比较 domain/cert_id/force_https/https/merge_cert_id），不重复下单；解绑（含"原本没有绑定域名"的提前返回分支）清 `ProxyPending`；应用删除/彻底删除随应用记录一并消失；写入 pending 前先落 intent 再启动任务，任务启动失败走 `failPendingBind` 记 `status=failed` + `error`，站点保持 HTTP。
  - **创建页编排**（`AppCreate.vue`，`bindDomainsWithCert`，单次绑定）：创建应用成功后按当前域名列表（未手动指定证书的不带 `cert_id`，`https=false` 的不参与证书匹配与签发）调一次 `bindProxy`，带 `auto_issue`（管理员且已配置 ACME 账户时）、`account_id`、`challenge`。绑定返回即视为完成——按 `missing_domains`/`pending`/`warnings` 提示「已按 HTTP 绑定，证书后台签发，成功后自动升级 HTTPS」，**不再签发、不再轮询、不再分批重试**；无 ACME 账户时给证书中心深链；创建按钮 loading 只需「绑定反代中…」，不阻塞在签发上；签发失败不回滚应用创建、不阻断跳转。
  - **详情页编排**（`AppDetail.vue` 域名与反代页签）：同一套「域名 + HTTPS 开关 + 状态 + 高级覆盖」交互，保存同样单次 `bindProxy`（不等待签发）；存在 `proxy_pending` 时在表单上方展示待生效卡片（`issuing`：签发中 + 查看签发日志；`failed`：失败原因 + 重新签发 + 证书中心深链），重新签发即带 `auto_issue` 再调一次绑定以复用/重建 pending；已绑定域名的标签区分「自动匹配：<SAN>」「仅 HTTP」与显式证书。
  - **验证方式边界（HTTP-01）**：ACME HTTP-01 的挑战响应必须能从 `http://<被签域名>/.well-known/acme-challenge/` 取回，按域名指向分两条路：
    - **域名解析到控制端**（面板自身域名、IP 证书、与面板同机部署的应用）：两种服务方式自动择一——面板本机未运行应用反代（`:80` 空闲）时签发流程临时监听；面板本机运行了应用反代（`:80` 被反代占用）时由**反代上的临时转发 vhost**把挑战代理回面板——签发流程把挑战响应写入 cert 包的共享注册表，面板主处理器在安全守卫（安全入口/域名限制/强制 HTTPS）**之前**应答 `GET /.well-known/acme-challenge/<token>`（`cert.ServeSharedHTTP01`；面板本机同机转发优先走 `http://127.0.0.1:<主端口>` 避免云主机 Hairpin NAT/安全组拦截，跨机转发走 `http://<面板公网 IP>:<主端口>`；面板自身永不监听 :80，故临时监听失败后不再保留 HTTP-01 求解器，须靠转发 vhost 或 DNS-01；IP 证书与绑定面板域名一键签发同走 `IssueWithChallenge` → `HTTP01ForwardFactory`）。基础设施路径、只读无状态、按 §7 豁免操作审计（与 Agent enroll/Webhook 同例）。
    - **域名解析到应用主机/网关**（绑定域名的常态拓扑）：CA 的取回请求只会到达服务主机，控制端自己的 80 端口永远收不到。绑定本身已不要求先有证书（http-01 未通过前站点先走 80 明文），但要为站点域名签发证书，验证应答必须经服务主机回到控制端，否则应用域名在线签发事实上只剩 DNS-01 可选。现由**服务主机转发**破解：签发接口（见 API.md「证书中心」）接受可选 `proxy_host_id`（应用绑定流程按 local=应用主机 / gateway=网关主机传入；未传时对已绑定域名按绑定关系自动解析），http-01 可用（自动或显式指定、非通配符）时签发流程先 `ensureProxyNginx`，在该主机 `conf.d` 下发**临时转发 vhost** `00-watchman-acme-forward.conf`（`server_name` 为本次标识符白名单校验后的域名列表，`location ^~ /.well-known/acme-challenge/` 把请求原样 `proxy_pass` 回控制端对外地址——面板地址统一解析取 `settings.BaseURL`；文件名的 `00-` 前缀是必需的：绑定已先落 HTTP，应用自身 vhost 在签发期间已占用同名 `server_name`，nginx 对同端口重复的 `server_name` 只认读取顺序最靠前的块，前缀确保挑战块胜出；该块若能按域名解析出唯一属主应用（全部域名属于同一台宿主上的同一个应用且该应用已有持久化 upstream）则同时镜像 `location /` 透传，否则只应答挑战路径——避免签发期间站点整体 404），并 `nginx -s reload` 生效；CA 取回 → 服务主机 Nginx → 控制端 HTTP 栈 → 共享注册表应答；订单结束（成功/失败）删除临时 vhost 并重载。cert 包侧对应新增 `http01ForwardChallenge` 求解器（只写共享注册表、不起本地 80 监听，`buildSolvers(forwarded)` 有转发时不尝试本地绑定）与 `http01ForwardSpec` 安装钩子（签发全程在 `hub.acmeMu` 下串行，固定文件名幂等覆盖）；**续期/重新签发同样经此机制**：`Renew` 走 `SetHTTP01ForwardFactory` 注入的「域名 → 绑定应用 → 服务主机」解析（后台无请求上下文，面板地址仅在绑定面板域名时可解析，未绑定的内网面板自动续期保持控制端本地应答语义），reissue 未显式传主机时同按绑定关系解析。前提边界：服务主机 80 端口可达（与反代绑定同一约束，Windows 主机直接拒绝）、服务主机能访问控制端对外地址（域名解析/防火墙放行）、通配符域名仍只能 DNS-01。**转发不可用时当场改用 DNS-01**：转发 vhost 下发失败（服务主机离线、反代容器起不来、Windows 主机、控制端地址非法）说明 http-01 本轮必然取不回，只要 DNS-01 求解器可用就记 WARN 并切 DNS-01 重走订单，而不是把一个「验证方式本身不可用」报成签发失败——与 http-01 在 CA 校验阶段失败后的回退口径一致（显式指定 HTTP-01 或 DNS-01 不可用时仍如实失败）。转发 vhost 的挑战 `location` 在面板地址为 https 时输出 `proxy_ssl_server_name on;`：不带 SNI 的握手会被基于域名的面板 vhost 或前置 CDN/WAF 拒绝/回错站点，CA 只看到来自服务主机的 502；http 面板地址不输出该指令。下发成功另在服务端日志记录服务主机、`panel_base`、域名清单与 conf 路径（502 排障所需的全部坐标）。创建页与详情页签发配置区明示该边界；dns-mng 就绪时 DNS-01 仍是通配符与复杂拓扑的推荐路径。
  - **拓扑协同**：`AppTopologyPreview` 接收 `:domains` 与 `:cert-status`（多域名综合状态），Nginx/SSL 节点实时展示「已有证书 / 后台签发 / 仅 HTTP / 指定证书」小标签（探测中/失败/未填域名不展示）。
  - **AI 一致性**：AI 草稿仅填充首行域名、**不新增任何证书字段**（证书选择与 `auth_vault_id` 同理必须人工选）；`sanitizeAppDraft` 现状已不含证书字段，仅在此注明边界。
- **创建页异地组网防错与拓扑预览**：
  - **网关主机约束**（前端禁用 + 提交校验 + 后端兜底）：网关主机**不能与应用主机相同**（相同场景即 local）。**异地组网非必需**：网关到应用主机可走组网（双方都在组网内 → 100.x）或直连（应用主机公网 → 内网 IP），下拉按「有公网 IP」优先排序并标注 `组网直达`/`直连` 路径，未组网主机不再禁选。后端 `bindProxy`：同主机返回 400；两条路径都无法解析出上游时返回 409 并提示手动填写 Upstream。
  - **组网 IP 实时探测**：选中主机即调组网 IP 实时探测（见 API.md「动态组网」，§8.7 第 8 条），提示区分「实时探测/缓存」；mesh 端口但主机未组网时，端口区给出 NAlert 与「前往加入组网」深链（`/hosts/:id?tab=network`），不再等到提交才报错。
  - **组网全局未配置引导**：创建页拉取组网配置（见 API.md「动态组网」），未配置 Auth Key/控制面时顶部 NAlert 提示并深链 `/network`（可关闭）。
  - **local 模式与主机公网能力不匹配**：填写域名后若 local 模式但应用主机无公网 IP，NAlert 建议切「统一网关」并提供一键切换。
  - **流量拓扑预览卡片**（`web/src/components/apps/AppTopologyPreview.vue`，创建页选中主机后渲染）：随表单实时展示 公网用户 → 网关主机(Nginx/443) → （`Tailscale 组网` 或 `直连`）→ 应用主机 → 应用容器 的链路与每条端口的绑定范围（`0.0.0.0:host` 公网开放 / `meshIP:host` 仅异地组网），节点离线时降亮；链路箭头的「组网/直连」由双方是否都有组网 IP 决定。视觉语言复用 AppDetail「域名与反代」页 topology-box（§8.8 组件规范）。
  - **AppDetail 域名与反代同步**：网关下拉同样标注组网状态与 `组网直达`/`直连` 路径、仅禁用应用主机自身；保存前校验网关非应用主机自身（两路径均由后端解析，不强制组网）；已绑定应用的拓扑展示按 `proxy_upstream` 是否落在 100.64.0.0/10 判定并显示「Tailscale 组网」或「直连」。
  - **AI 草稿一致性**：`app_assist` 系统规则第 11 条与对话规则要求 `gateway_host_id` 为在线主机、不能等于 `host_id`（网关可走组网或直连，不强制组网）；`sanitizeAppDraft` 仅在同主机时丢弃并告警，未组网时追加「将按直连转发，请确认网络可达」提示而不丢弃。
- **创建页 AI 辅助**：创建应用页（`AppCreate.vue`）右侧挂载 AI 部署助手（`web/src/components/apps/AppAiAssistant.vue`），复用统一 LLM 适配层（§3.15），提供两种能力：
  - **智能填充**：用户用自然语言描述需求，创建应用草稿接口（见 API.md「AI」）返回结构化表单草稿（`Assistant.AppDraft`，实现位于 `server/internal/ai/app_assist.go`）。服务端把在线主机清单（仅 id/主机名/系统/公网IP/组网IP）与模板目录（含 `env_fields`）作为接地上下文注入提示词；模型只能从清单中选 `host_id`/`template_id`，不得输出 `auth_vault_id`（Git 凭据必须人工选）。返回前经 `sanitizeAppDraft` 消毒（来源类型白名单、端口 1~65535、模板参数按声明字段过滤、`bind_scope=mesh` 与主机组网IP 一致性告警等），并计算 `missing`（还需用户补充的字段）；前端点「填充到表单」才合并进表单，**AI 永不直接创建应用**，最终提交仍走原有已审计的应用创建与前端校验（§3.15.6 草稿-确认模型）。
  - **环境变量与挂载卷事实补齐**：仅靠提示词要求模型填 `env_vars`/`volumes` 不可靠（模型在用户未点名时习惯留空），故服务端在消毒后做确定性补齐（`alignDraftWithFacts` / 模板默认值填充），不依赖模型是否配合：镜像来源按 Registry 探测到的容器路径生成 `/opt/apps/<应用名>/<目录>:/容器路径` 挂载、按探测到的非密钥环境变量默认值预填；Git Dockerfile 来源按 Dockerfile `ENV` 与 `.env.example` 键补齐；模板来源按声明的非密钥默认值预填参数、按 `DefaultVolume` 补齐挂载。补齐只在草稿与表单都未提供该字段时发生，永不覆盖用户或模型已填的值；密钥类变量（口令/密钥/token）与无值的示例变量不编造，改为进 `missing` 让用户手动填；Compose 来源不补齐（编排文件本身即权威）。
  - **参考来源**：草稿与对话 patch 响应带 `sources`（`DraftSource{kind, ref, fields, detail}`，服务端在消毒后按字段实际取值与探测值比对生成，**不是模型自述**）：`image`（Registry 免拉取探测）、`repo`（GitHub 仓库探测）、`template`（模板目录声明）、`host`（在线主机清单）；前端在草稿结果与 patch 卡片中展示「参考来源」，让用户一眼看出端口/变量/卷是实测来的还是模型猜的。
  - **对话辅助**：创建页对话辅助接口（见 API.md「AI」）每次请求携带**当前表单快照**与最近 10 轮对话，回答可附带 `form_patch`（结构化改动，同样经消毒与事实补齐、带 `sources`），前端以「建议修改」卡片呈现，用户点「应用到表单」才生效，禁止静默改表。
  - **调用过程可视化（Codex 风格时间线）**：三个 AI 入口（`app-draft`、`app-chat`、运维问答 `ai/chat`）的响应都带 `trace`（`CallTrace{steps, total_ms}`，实现位于 `server/internal/ai/trace.go`）与 `usage`（provider 上报的 token 量，OpenAI `usage` / Ollama eval counts，未上报则为空、不编造零值）。步骤是服务端实测的真实阶段：创建页两入口为「事实探测 → 模型调用 → 解析、消毒与来源归因」，运维问答为「收集平台数据 → 模型调用」；每步含状态（done/failed）、毫秒耗时与一句话详情（探测到几个端口/变量/卷、模型名与 token 量、缺失/警告数）。`total_ms` 是从调用开始到响应组装完成的墙钟，含步骤之间未归因的时间（如 prompt 拼接），故各步之和略小于 total 属正常。调用失败时 503 响应同样带已跑完的 partial trace（`TracedError`，`handlers.go:writeAIError`），前端在报错旁展开失败步骤。前端共享组件 `web/src/components/ai/AiCallTrace.vue` 渲染时间线（草稿结果默认展开、对话消息默认收起、可点步骤展开详情）；等待中因后端是非流式单请求、前端无法知道当前跑到哪一步，**只显示真实已用时计时，不伪造分步进度**——真·实时步骤推进需服务端 SSE，那是下一步，不在本批范围。
  - **脱敏**：表单快照送模型前在服务端脱敏（`redactFormForLLM`）：环境变量值、模板密钥参数（`is_secret`）一律掩码为 `***`（只给键名与已填标记），Compose 内容中疑似口令行掩码，`auth_vault_id` 清空；不信任前端脱敏。AI 未启用/未配置时右侧面板明示并可跳转系统设置，手动填表完全不受影响（§3.15.1 降级原则）。两个接口均不改变系统状态，属 AI 诊断类，按 §7 豁免操作审计（与 `ai/nl2command` 同例）。
- **镜像/仓库真实元数据探测（免拉取，防 AI 臆造端口）**：面对任意镜像引用（如 `ghcr.io/xerxes-2/clewdr`）或 GitHub 仓库，系统在生成草稿/填表前先**客观读取**目标的真实配置，彻底取代凭先验知识猜测：
  - **镜像探测**（`server/internal/registry`，新包，纯标准库无 SDK）：走 Docker Registry V2 / OCI 协议——`GET /v2/<repo>/manifests/<tag>`（Accept 声明 manifest v2/list + OCI manifest/index）→ 401 时按 `Www-Authenticate` 握手匿名 Bearer token（仅 pull scope）→ manifest list 自动选 `linux/amd64`（跳过 attestation 伪条目）→ 跟进 30x 读 config blob（上限 1MB）抽取 `ExposedPorts/EnvVars/Volumes/Cmd/Entrypoint`。**免拉取镜像层**，秒级往返；SSRF 防护拒绝解析为环回/私网地址的 registry；registry 传输不可达时回退 Docker Hub 镜像 `docker.m.daocloud.io` 重试一次。默认单请求超时 12s（ghcr.io 的 config blob 会 302 到 CDN）。
  - **仓库探测**（`server/internal/repoinspect`，配合 `githubapp`）：不 clone，默认经 `Vault > GitHub App 安装令牌 > 公开匿名` 取数，支持指定 `branch`（未指定时查默认分支）与 `build_context` 子目录，按 `docker-compose.yml`/`compose.yaml` → `Dockerfile`/`docker/Dockerfile` → `.env.example` → 语言栈标记的优先级梯队拉取并解析：compose 经 yaml 解析 `services.*.ports/environment`（原文上限 64KB），Dockerfile 行级正则解析 `EXPOSE/ENV/VOLUME/ENTRYPOINT/CMD`；仅支持 github.com（其余 Git 地址返回明确的「暂不支持探测」而非报错）。
  - **AI 管线集成**（`server/internal/ai/app_facts.go`）：智能填充/对话辅助在调用模型**前**，从需求文本与表单快照扫描镜像引用（`registry.LooksLikeImageRef`，排除时间串/URL 等误报）与 `github.com/<o>/<r>` URL 并探测（镜像 6s / 仓库 8s ctx 上限，5 分钟内存缓存容量 64）；命中则把 `【已客观读取的真实配置】`事实区块（含真实端口、变量名、构建方式，密钥类变量值掩码 `***`）置顶注入 prompt 并附「事实优先级最高」规则。`sanitizeAppDraft` 再做**确定性兜底**（`alignDraftWithFacts`）：草稿端口与真实暴露端口不符时自动对齐/补齐并向 `warnings` 追加中文说明；仓库仅检出 Dockerfile 而草稿选了 compose（或反之）时自动纠正 `build_type` 与路径；环境变量与挂载卷同样按事实补齐（镜像/仓库探测值、模板非密钥默认值，密钥类只进 `missing` 不编造），响应附 `sources` 说明每项取自哪次探测；探测失败不改行为、仅在 warnings 提醒核实。模型输出始终只是草稿，创建仍走应用创建的审计链路。
  - **表单手动触发**：创建页「镜像地址」失焦/`Enter` 自动探测并展示紧凑提示条（「已客观读取：端口 8484 · 预置变量 N 项」）+「按真实配置填入」一键带入（仅替换未填的端口占位/空的环境变量与默认健康检查，不覆盖用户已填值；环境变量过滤通用运行时变量与空值，挂载卷按 `/opt/apps/<应用名>/<目录>:/容器路径` 生成，名字先按仓库末段补齐再生成卷路径）；Git 来源仓库失焦探测展示「默认分支 / Dockerfile（EXPOSE x）/ compose / 语言栈」徽章，并在用户未手动改动构建方式时自动对齐 `build_type`、分支与端口预填，Dockerfile 模式另自动带入 Dockerfile `ENV` 与 `VOLUME`（均仅字段为空时），环境变量再与 `.env.example` 合并：Dockerfile `ENV` 优先，示例文件补其余声明键——示例值原样带入、无值以 `KEY=` 形式保留进表单提醒填写（声明了键就是必要的变量，不因无值丢掉整项；提交前用户看得见，不是编造值）；Compose 模式下编排文件本身即权威，不填表单 env/卷；健康检查不自动补——端口给不出该服务是不是 HTTP，静默填 http 探针会让 TCP 服务部署后探针失败。其余表单级自动补充一律只填空值、不猜多选项：在线主机仅一台时预选目标主机、切网关模式且仅一个可选网关时选中它、组网转发目标端口在开启后或端口后填入时跟随首个端口补齐；域名、凭据 Vault、入口主机（多选）不自动猜。探测失败静默降级为提示条文字（「（不影响手动填写）」），不打断手动流程。单请求超时放宽为镜像 20s / 仓库 30s（必须覆盖服务端 15s/20s 的 ctx 预算，短了会把慢响应误报为失败）。接口为只读、无状态，按 §7 豁免操作审计。**角色与限速**：两探测端点改为仅 admin/operator 可用（viewer 调用 403——此前所有登录角色可用，且仓库探测无条件取用管理员存量 GitHub token，可读私有仓库完整 compose 与 env 值），每用户每分钟 30 次限速（超限 429，viewer 被拒不消耗配额）。**registry SSRF 纵深**：拨号层改为解析后校验公网 IP（拒绝环回/私网/链路本地/CGNAT/保留段，混合解析 fail-closed，拨号直连校验过的 IP 以关闭 DNS 重绑定窗口，TLS ServerName 仍取 URL 主机名）；重定向目标与 token realm 主机走同一套校验（ghcr blob 302 到 CDN 只要解析为公网 IP 即放行）；上游非 2xx 错误不再回显响应体（仅状态码）。拒绝清单另补 `0.0.0.0/8`（`0.1.2.3` 类此前可过，Linux 上 0.x 常路由本机）与 `198.18.0.0/15`（RFC 2544 benchmarking 段）。收紧注意：此前可用「解析到内网 IP 的自建 registry 主机名」探测，现会被拨号层拒绝（探测不影响部署本身）。
- **既有 Docker 容器与外部 Compose 栈接管纳管**：
  - **只读探测（`POST /apps/inspect-container`）**：仅 admin/operator 可用（沿用 `requireProbeRole` 与每用户每分钟 30 次频控，免审计，Agent 离线或探测失败返回 HTTP 200 `{data: null, error}`）。在目标主机单次只读脚本中联合获取目标容器 `docker inspect`、其镜像 `docker image inspect` 基线；若容器携带非 Watchman 的 `com.docker.compose.project` 标签，则一并 `docker inspect` 该项目下全部兄弟容器。
  - **去噪对比与模式分流**：① 与基础镜像 `Config.Env` 逐项精确差集并剔除 `PATH` 等基础运行环境，只提取用户实际注入/覆盖的环境变量；② 对比容器与镜像的 `Cmd`/`Entrypoint`/`WorkingDir`，仅在确实覆盖镜像默认值时才视为自定义启动参数；③ 过滤 `/etc/hosts`、`/etc/resolv.conf`、`docker.sock` 等 Docker 内部挂载，bind/具名卷统一保留只读 `:ro` 标记，无明确挂载路径的匿名卷记入警告提示不会自动迁移；④ 对包含外部 Compose 栈标签，或使用自定义 `Cmd`/`Entrypoint`/`WorkingDir`、`host`/自定义 Docker 网络、`Privileged`/`CapAdd`/`ExtraHosts`/`Devices`/`ShmSize` 的高级单容器，服务端自动合成自包含 Compose YAML（全部宿主路径转为绝对路径，既有 Docker 具名卷与外部自定义网络声明为 `external: true`，推荐 `raw_compose` 模式确保参数零丢失）；其余标准单容器推荐 `image` 模式并保留原 `container_name`。若检测到 `watchman.app` 或 `watchman-<id>` 指向尚存的应用记录，直接返回 `already_managed_app_id` 防重复接管。
  - **安全平滑切换与失败回滚**：`Application` 新增一次性接管元数据 `adopt_container` / `adopt_compose_project`（仅在首轮部署尚未成功、即 `LastDeployAt.IsZero()` 时生效，后续升级/改配置不再触碰）。① **单容器接管**：`preflightSingleContainer` 允许端口由 `adopt_container` 持有（即便用户修改了新 `container_name`）；首轮部署走 `stop-first`（`docker stop -t 30` 停止原容器），运行 `<container>-next` 并完成探活；切换时若保留原容器名则自动将原容器重命名为 `<container>-prev` 留作冷备、若改名则保持原容器停止，任何失败/取消自动重起原容器；② **Compose 接管（`raw_compose`）**：`up -d` 前先停止 `adopt_compose_project` 下运行中容器或 `adopt_container`，将与目标容器冲突（或被接管源容器）重命名为 `<name>-prev`（**严禁执行 `compose down -v`**，保留全部宿主目录与具名卷），拉起 `watchman-<appID>` 栈；若 `up -d` 或探活失败/取消，则清理新创建的 `watchman-<appID>` 栈并将原 `<name>-prev`/已停原容器恢复原名并重新 `docker start`，避免服务停在半接管状态。
- **系统设置面板安全与应用反代职责彻底解耦**：
  - 应用中心独立负责业务容器的反向代理与域名绑定（在应用详情 `AppDetail.vue` 的「域名与反代」页签中配置，经 Nginx 容器路由流量到应用容器或网关节点）；
  - 「系统设置 → 面板域名与证书」（`web/src/views/settings/CertDomain.vue`，`sections.ts` 注册 `key: 'cert-domain'`，`adminOnly` 仅管理员可见）**专用于 Watchman 控制台/面板自身的访问与安全配置**，与应用反向代理彻底解耦，采用宝塔式简化模型。**域名绑定与防锁死宽限态**：`security.panel_domain` 为空表示通过 IP 访问；绑定或更换域名时若同次写入显式携带了新证书（`security.panel_ssl_cert_id` 或 custom PEM），或经 `SetPanelCertResolver` 从证书中心自动匹配到覆盖该域名的可用证书（`certHub.FindUsableByDomain`），则在同一次原子写入中直接关联证书并启用 HTTPS（不清空 SSL）；若绑定域名时尚未配置有效 HTTPS 证书，则进入**防锁死宽限态**：未授权域名仍被 403 拦截，但保留字面 IP 访问（回环地址与 Agent 注册/数据接口等基础设施路径、以及受 `adminOnly` JWT 保护的 `GET /api/v1/system/panel-cert/issue/:job_id` 轮询路径恒豁免），同时 `DynamicListener` 始终嗅探 TLS ClientHello（`0x16`）并在无正式证书时使用内存临时自签 ECDSA 证书兜底（兼容 Cloudflare Full 模式在 `8443`/`2053`/`2083`/`2087`/`2096` 等仅 HTTPS 端口访问，避免 525 死锁；`InspectActiveCert`/`HasActiveCert` 仍报未启用正式证书）；一旦正式证书生效且启用 HTTPS，严格域名限制自动激活、直连 IP 返回 403。宽限态只适用于「从未配置正式证书」（`security.panel_ssl_enabled=false`）；已启用面板 SSL 但证书过期、被删除或不覆盖绑定域名（`HasActiveCert` 以 `leaf.VerifyHostname(panel_domain)` 校验覆盖，判定结果按证书材料 + 面板安全设置指纹短时缓存）属于「曾配置但失效」，保持严格域名限制（直连 IP 仍 403，并以每分钟一次的限流 WARN 记录），不回退宽限态；`DomainMiddleware` 未注入证书状态判定时在 SSL 启用下默认严格。临时自签证书的 CN/SAN 只取绑定域名（未绑定为 `localhost`），不随客户端 SNI 变化，进程内按域名只生成一份（并发握手串行化、日志只记一次）；`DynamicListener` 的首字节嗅探（1500ms 截止）在独立协程内完成，静默连接不阻塞其他连接的 Accept。面板只监听主端口（默认 `:18789`），访问须带端口，`:80`/`:443` 归应用反代容器独占、面板不在反代里建 vhost。**面板对外地址**：绑定的 `security.panel_domain` 是面板对外地址的**唯一**配置来源——Agent 安装/升级、Git webhook、卷备份恢复（上传恢复只接受该域名推导出的显式地址）、组网 CLI endpoint 等全部对外 URL 都按面板实际服务状态生成：恒为 `<scheme>://域名:主端口`（scheme 跟面板 SSL）；本次请求是 https、强制 HTTPS 开启、反代透传 `X-Forwarded-Proto: https` 均不再改变该结果——面板只监听主端口，地址恒带端口。未绑定域名时按本次访问地址推导（对 GitHub 等外部方通常不可达）。面板默认最外层，不为前置反代做设计；如需对外 https，须开启面板 SSL、让主端口实际提供 TLS。旧版本的 `server.public_url` 设置与 `-public-url` 启动参数已合并进该域名：前者在加载配置时一次性迁移为绑定域名（仅接受主机名；IP 与非标准端口无法迁移，记警告后丢弃），后者仅保留参数以免旧服务单元启动失败、实际被忽略。设置页该分区展示当前实际对外地址，便于核对。**面板证书**：已绑定域名时「为绑定域名申请免费证书」（经证书中心 ACME 签发：普通域名优先 HTTP-01，需服务器 80 端口可被 CA 访问——80 空闲时签发流程临时监听，80 被应用反代占用时由反代上的临时转发 vhost 把挑战代理回面板；80 不可用或 HTTP-01 验证失败时自动回退 DNS-01，需预先在证书中心配置 ACME 账户与 dns-mng；通配符域名仅支持 DNS-01；另支持「DNS-01（手动解析）」两阶段签发——服务端创建订单并展示 TXT 记录，管理员手动到 DNS 服务商添加解析后确认，CA 验证通过后自动绑定，不依赖 dns-mng）；未绑定域名时「为 IP 申请免费证书」（为公网 IP 签发 Let's Encrypt 等免费 IP 证书，走 HTTP-01 验证（80 空闲时签发流程临时监听，80 被应用反代占用时由反代上的临时转发 vhost 代答），证书有效期短、自动续期阈值按有效期 1/3 自适应，基准天数可在「证书中心 → 证书时间设置」中配置 `certs.auto_renew_days`）；签发成功后自动写入证书中心并绑定为面板证书、开启 HTTPS。另支持手动上传已有证书（先导入证书中心并校验、私钥不再直存 settings，再以 cert_center 模式绑定）与「强制 HTTPS 访问」（`security.panel_force_https`，明文 HTTP 自动 301 重定向至 HTTPS）。
  - **主端口访问与换域名自动清证书**：面板只监听主端口（默认 `:18789`），永不监听 `:80`/`:443`——那两个端口归应用反代容器独占；面板域名只是管理面地址，访问须带主端口（如 `https://<域名>:18789`）。面板启动时自愈反代：曾被旧冲突弄聋的反代（面板占着 :80/:443 时 nginx 绑不上端口）在启动后被重载一次，重新抢到端口后应用域名即恢复（`ProxyHandler.ReconcileLocalProxies`，后台一次性、离线主机跳过）。**换域名即原子清除旧证书配置**：`settings.SetMany` 在 system 作用域检测 `security.panel_domain` 变化（大小写不敏感），变更时在同一次原子写入中把 `security.panel_ssl_enabled`/`security.panel_force_https` 置 false、`security.panel_ssl_mode` 复位 `cert_center`、`security.panel_ssl_cert_id` 与 custom PEM 清空，避免旧证书与新域名不匹配导致面板不可访问；同值（含仅大小写差异）重写不触发清除。证书回退链同步收紧：已绑定域名时不再回退 `List()[0]` 任意证书（仅 `SSLCertID` → SNI → `PanelDomain` 覆盖匹配）；签发任务绑定时校验目标仍是当前域名（域名已变更、或 IP 证书遇到已绑定域名，均拒绝绑定并报错）。**绑定域名后孤儿 IP 证书自动暂停续期**：严格域名限制使面板对 IP 访问 403，IP-only 证书（SAN 全为 IP 字面量，`Certificate.IsIPOnly`，判定刻意收窄——域名证书可能被应用反代复用，永不被本机制触碰）失去唯一消费者，此前会以 `auto_renew=true` 被续期循环永久续签浪费 CA 配额。现三通道封死：① `settings.SetOnPanelDomainChange` 回调（post-commit 锁外执行、携带旧/新域名，同值含仅大小写差异不触发）在绑定/换绑落库的当下即时触发 `certHub.PauseOrphanedIPCerts()`——把已签发 IP-only 证书的 `auto_renew` 置 false 并落库（记录保留、可随时删除，幂等、已暂停行不重复落笔），暂停原因以 `[自动续期]` 前缀写入该证书日志，证书中心该行翻「手动维护」；② 6 小时续期扫描 `renewExpiring` 开头先对账一遍（兜底覆盖 CLI 救援开关直改 `settings.json` 等旁路路径），过滤链再按「IP-only 且面板已绑定域名」二次跳过，杜绝扫描中途换绑域名的竞态——续期只发生在扫描内部，对账先行意味着孤儿一次都不会再续；③ 域名绑定期间对该类证书的手动 ACME 操作一律拦截报错「面板已绑定域名，IP 证书不再适用」：证书中心「申请」续期（`Hub.Renew`）、编辑后重签（`Hub.StartReissueTask`，按**请求的标识符**判定——把 SAN 改成域名是合法转换、仍可签）与再发起「为 IP 申请证书」（`panelsec.PanelCertIssuer.StartIssue` ip 模式前置拒绝，与 `bindPanelCertificate` 既有的绑定时拒绝同口径）。解绑域名**不**自动恢复续期（届时证书早已过期）；重新「为 IP 申请证书」即恢复（签发天然置 `auto_renew=true`）。绑定/换绑域名的确认弹窗与换绑后引导弹窗均提示该行为并**建议删除**已无用途的 IP 证书（确认弹窗内嵌「证书中心」深链，点击先关闭弹窗再跳转，便于先删除再回来完成绑定）。三个 CLI 救援开关直接改写 `settings.json` 后退出，运行中的 watchman-server 需重启才会应用。**修正**：强制 HTTPS 跳转改为「目标端口可用才跳转」——目标为 `:443` 时仅当主监听端口本身就是 `:443` 才跳转，否则降级直接提供 HTTP（不再 301 到拒连端口）；显式主端口仍照常跳转。**回环客户端始终放行**（域名校验里 127.0.0.1/localhost 直接通过），保证本机救援访问不受影响；面板域名防失联见设置页「域名防失联与紧急恢复」（`-reset-panel-domain` 救援路径）。
  - 面板服务采用**端口级协议动态嗅探（Dynamic Listener）**技术，在控制台默认端口（18789）上原生自适应处理 HTTP 明文与 TLS 握手，热重载或开关 SSL 无需重启服务或更改端口。端口本身也可在设置页热切换：`panelsec.ReloadableListener` 包住监听 socket，新端口先 `net.Listen` 预绑定（被占用直接 400、不落库），设置写盘成功后 `Swap` 关闭旧 socket 并继续在新 socket 上 `Accept`；`Accept` 把「旧 socket 被 swap 关闭」当重试而非错误，`http.Server.Serve` 不返回、进程不重启，旧端口已建立的连接继续服务到自然结束。`security.panel_http_port` 为 `0` 表示跟随 `-http`（安装脚本默认 18789），80/443 一律拒绝（归应用反代容器独占）。
  - **防失联与紧急恢复**：若配置错误域名或无效证书导致无法登录，提供控制机命令行救援开关：`watchman-server -reset-panel-domain -data <数据目录>`（解绑面板域名；绑定即严格，解绑后恢复 IP 访问）以及 `watchman-server -reset-panel-ssl -data <数据目录>`（关闭面板 SSL 与强制 HTTPS 重定向）、`watchman-server -reset-panel-port -data <数据目录>`（清除面板内保存的监听端口，回到 `-http` 启动参数）。
  - 独立「证书中心」（`/certs`，`CertList.vue` + `CertManager.vue`）保持作为全局基础设施，管理 ACME 自动化证书与证书凭证，供面板及各业务应用按需选用；**工具栏「证书时间设置」**（仅管理员，`CertTimeSettingsModal.vue`，原「系统设置 → 证书时间设置」分区已移除）就地配置自动续期与手动证书到期提醒的提前天数（**全局策略，对全部证书生效**，无按证书覆盖；实际阈值按各证书有效期 1/3 收紧；`certs.auto_renew_days` / `certs.expiry_reminder_days`，1~90，保存即时生效；入口仍走管理员专用的系统设置接口），与证书列表、续期操作同屏；另提供只读覆盖探测端点 `GET /certs/cover?domain=`（登录即可、免操作审计，与 `FindByDomain` 同源匹配并返回 `usable`/`reason`，见 §3.7「证书自动匹配与就地签发编排」）。已签发证书列表每行提供「详情」弹窗：只读端点 `GET /certs/:id/detail`（登录即可、免操作审计）对存储的证书链现场解析 leaf（序列号、SHA-256 指纹、密钥算法/长度、签名算法、链张数，解析失败降级为基本元信息 + `parse_error`），并反查用途（面板证书显式绑定或按 `panel_domain` 兜底匹配 `panel_bound`/`panel_fallback`、应用按域名经 `hub.FindByDomain` 同源规则匹配 `used_by_apps`）及来源推断（`source` = acme / manual_dns01 / manual_upload）；弹窗内可展开查看并复制证书链 PEM 与私钥（「证书材料」区并列展示）：私钥明文经显式查看端点 `POST /certs/:id/key` 返回（adminOnly + 审计 `cert_key_reveal`/high，与 AI API Key 明文查看同惯例；用 POST 是因为共享审计中间件跳过 GET），打开详情弹窗时随证书链一并拉取、每次查看各落一条审计；常规响应（列表/单查/详情/下载）仍一律剥离私钥，该端点是唯一出口。证书列表「操作」列提供「下载证书」按钮：`GET /certs/:id/download`（登录即可、只读免操作审计、浏览器导航下载、JWT 走 `?token=` 查询参数——与审计导出/备份下载同惯例，鉴权中间件为无法带 header 的导航请求提供查询参数回退）以附件返回存储的公钥链，文件名取主域名 `<域名>.crt`（通配符 `*` 置换为 `_wildcard`、其余文件名不安全字符折叠为 `_`、无域名回退证书 id），下载仅公钥链、不打包私钥（私钥查看/复制走上述显式端点）。操作列按钮排布规范：文字按钮放前面（「详情」「编辑」「申请」），图标按钮放后面（「下载」「删除」），视觉风格统一；原「续期」按钮更名为「申请」（代表对该域名的重新申请与签发覆盖），仅对有 ACME 账户的证书展示：手动上传（`manual_upload`）的证书无账户，服务端续期会回落到默认账户重新签发并覆盖上传材料，故不展示申请按钮（`manual_dns01` 两阶段证书有账户，保留申请）；其续命方式应为「编辑」改配置后重新签发（或重新上传）；新增显式「编辑」按钮：唤起编辑证书模态框（备注 + 签发配置，见末段）；占位与失败状态守卫：当状态为 `pending` 或 `failed` 时，因尚无有效公私钥材料，操作列自动隐藏「下载」按钮，过期时间列显示为「签发中」或 `-`。（详情弹窗视觉打磨）弹窗为 `NModal preset="card"` 自定义头部：主域名 + 状态标签一行可读；内容按「指纹与算法 / 有效期与续期 / 使用情况」三区展示（分区标题 13px 加品牌色强调条；原第四区「基本信息」移除——来源/颁发机构/备注/SAN/最近错误与列表列及弹窗头部全重复，失败原因全文已由日志列悬停弹层承载），序列号与 SHA-256 指纹行内提供一键复制，有效期以进度条呈现（颜色随剩余天数分档：>30 天绿 / >7 天琥珀 / 其余红），PEM 折叠区冠以与三区同一视觉语言的「证书材料」分区标题（补充，自渲染节点复刻 13px + 品牌色竖条样式），等宽字体 + 主题变量底色；内容区 `maxHeight calc(100vh - 120px)` 内部滚动、头部固定。注意 scoped CSS 锚定：`NModal` teleport 到 body 后卡片根节点不带组件 `data-v` 作用域，`:deep()` 必须锚定在模板内自渲染的 `.cert-detail-body` 包裹层上才能命中 Naive 内部节点。已签发证书列表为宝塔式 11 列：域名 / 其他域名 / 申请方式 / ACME 账号 / 状态 / 日志 / 颁发组织 / 备注 / 自动续签 / 过期时间 / 操作；其中「申请方式」「ACME 账号」由服务端在列表响应中派生（`source`/`account_name`，与 detail 端点同一推断规则，前端不再自行推断）；「日志」列与运行状态合并呈现为交互式入口：续期中展示转圈动画 Tag「续期中 · 日志」，报错展示警告 Tag「异常 · 查看日志」（悬停以 `NPopover` 限宽弹层展示 `last_error` 全文摘要：小标题「最近一次失败原因」+ 12px 小字、`break-all` 换行、内容区 `max-width: 340px`、`max-height: 200px` 超长内部滚动，单元格内自行省略截断——不用内置省略 tooltip，对长错误实测单行铺出 1088px 宽溢出屏幕；点击打开日志弹窗），正常展示「查看日志」按钮，点击统一调起终端风格日志弹窗（`CertLogModal.vue`，等宽字体、背景 `#18181c`、支持自动跟随滚动、手动刷新与复制，活跃时 2s 静默轮询）；申请证书（`POST /certs/issue`）在启动后台异步任务前**立即同步创建**一条 `Status="pending"` 的占位证书记录并回传 `cert_id`，前端受理后立刻刷新展示「签发中」，彻底杜绝用户点击后数分钟界面毫无反应的体感；占位记录无公私钥材料、有效期为零值，`FindByDomain` 与 `FindUsableByDomain` 显式跳过 `pending` 与 `failed` 状态的记录，占位记录绝不遮蔽真实可用证书，不影响 SNI 与反代下发；同时立即调起日志弹窗实时展示全流程步骤日志，成功通过 `storeResult` 原地更新为 `issued`、失败通过 `markIssueFailed` 原地置为 `failed` 并保留 `LastError` 与排障日志；服务重启时，`loadCerts` 执行未决状态对账：残留的 `pending` 证书置为 `failed`（`服务重启，签发中断`），并复位落盘的 `renewing` 标记（该标记只表示「本进程内有协程在推进」，进程已重启则持有者不复存在；不复位会让这张证书被续期循环永久跳过、手动续期/重新签发一直 409「正在续期中」，直到自然过期），杜绝死等与永久卡死；签发中的占位记录不可删除（409，handler 前置守卫 + `Hub.Delete` 哨兵 `ErrCertificateBeingIssued` 双层）：在途任务完成时 `storeResult` 会原地更新为已签发，删了也会复活，失败记录可删；已签发证书在 Renew 在途期间被删除时，`storeResult` 依据删除墓碑丢弃迟到结果并清理孤儿 PEM、`markIssueFailed` 只对 `pending` 生效，杜绝删除后复活与把已签发证书降级为 failed；`Renew` 的状态与互斥守卫在 `h.mu` 锁内读当前记录，避免并发重复签发；自动续期循环每 6 小时扫描一次（启动后 1 分钟先扫一次：面板在续期窗口内停机/重启时不必再等满 6 小时），仅对已签发证书生效——`pending`/`failed` 占位记录不参与（签发中重复签发与失败无限重试即由此杜绝），对 `pending` 记录直接调续期同样拒绝，失败记录可经「申请」重试；手动 DNS-01 验证弹窗支持「查看验证日志」；「状态」列新增 `pending`「签发中」（info 浅蓝）与 `failed`「签发失败」（error 浅红），其余在续期中/异常之外按有效期给出已过期/未生效；「日志」列针对 `pending` 状态展示转圈动画 Tag「签发中 · 日志」，点击调起日志弹窗实时查看执行进度。每张证书带管理员备注字段 `Certificate.remark`（≤200 字，仅元信息，不影响证书）；行内铅笔按钮与操作列「编辑」按钮均弹起同一编辑证书模态框：备注经 `PUT /certs/:id/remark` 保存（adminOnly + 审计 `cert_remark`/medium 补齐此前缺失的审计规则，前端 `audit.ts` 标签同批补齐，另含 `cert_key_reveal`、`ai_config_key_reveal` 两处同类缺口）；模态框另提供「签发配置」区：CA 机构账户下拉、域名列表、验证方式（自动/HTTP-01/DNS-01/手动 DNS-01，泛域名强制 DNS-01 的联动与申请弹窗一致），保存时配置有改动即经 `POST /certs/:id/reissue` 按新配置重新签发（审计 `cert_reissue`/high）：后台异步任务、老证书继续服务、成功后原地覆盖到同一条记录（同一 ID 与绑定，备注保留），失败老材料与域名不动、只记 LastError；验证方式持久化到记录 `Certificate.challenge`（手动 DNS-01 仅当次有效、不存），续期（申请）与自动续期循环按存量验证方式走（手动/非法值回落自动）；手动 DNS-01 走两阶段（订单 `CertID` 指向原记录，确认后落到同一条记录并保留自动续期设置，目标已删则确认失败、绝不复活）；签发中/续期中拒绝 409；仅改备注不触发签发；自动续期设置编辑不碰、原样保留；列表/详情/导入/签发等响应不再回显私钥的既有约束不变。
    - **ACME 机构预设目录地址（只收录官方 directory，唯一事实源）**：内置预设 `Presets`（`server/internal/cert/types.go`，前端「新建机构」的默认值与之同源）只收录各 CA 官方公布的 ACME directory —— Let's Encrypt `https://acme-v02.api.letsencrypt.org/directory`（测试 `https://acme-staging-v02.api.letsencrypt.org/directory`）、Google Trust Services `https://dv.acme-v02.api.pki.goog/directory`（测试 `https://dv.acme-v02.test-api.pki.goog/directory`）、ZeroSSL `https://acme.zerossl.com/v2/DV90`、SSL.com `https://acme.ssl.com/sslcom-dv-ecc`。此前 GTS 预设误写为 `dv.acme.pki.goog` / `dv.acme.staging.pki.goog`，这两个主机并非 ACME 端点：解析会落到 Google 通用前端，TLS 握手返回 `*.google.com` 的默认多 SAN 证书，请求在协议层之前就失败为 `x509: certificate is valid for *.google.com ... not dv.acme.pki.goog`。该错误已改正，并由 `NormalizeDirectoryURL`（表驱动 `legacyDirectoryURLs`、匹配时忽略尾部斜杠）在 `loadAccounts` 与 `PutAccount` 两处把历史账户里存下的旧地址就地迁移为官方地址；自定义 CA（Step-CA / Pebble / 企业内网）地址原样透传，升级后无需手工重建机构账户。
    - **EAB 凭据读写约定（掩码为常态，明文仅管理员按需查看）**：ACME 机构账户的 `eab_hmac_key` 以 0600 落盘在 `<dataDir>/certs/accounts.json`，任何常规响应（账户列表、创建/更新回执）都经 `ACMEAccount.Redacted()` 把非空值替换为固定掩码 `••••••••`，**没有明文出口**；唯一例外是账户弹窗眼睛按钮按需调用的 EAB 明文查看接口（见 API.md「证书中心」）（adminOnly + 审计 `cert_account_key_reveal`/high，与证书私钥 / AI API Key 明文查看同惯例；用 POST 以确保命中审计中间件——其跳过 GET；账户未配置 EAB 时返回 404）。**前端编辑态不回填掩码**：`openEditAccount` 只根据掩码是否为空记录「已配置」事实（`hasEABHMAC`），输入框保持空值并以占位「已配置，留空则保持不变」+ 标签行「已配置」标签提示；提交时为空即原样发送空串。**眼睛预览（`toggleHMACPreview`）**：输入框已有内容时只做明/密文切换（`hmacRevealed` 控制 `type`），编辑态且输入框为空但账户已配置时，点击才经上述 admin-only 端点拉取真值回填并明文展示，每次查看各落一条高危审计；非管理员该按钮禁用（`canPreviewHMAC` 判定，悬停提示仅管理员可预览），拉取期间若用户已输入新值则不覆盖。**更新语义**：`updateAccount` 仅在 `eab_hmac_key` 非空且不含掩码字符时才覆盖旧值，因此「留空保存 = 保持原密钥、填写 = 替换」，不存在把掩码写成真实密钥或误清空密钥的路径。
    - **EAB 只用于首次注册，账户 URL 持久化复用（防止续期必失败）**：EAB 是注册凭据而非每次请求凭据，GTS 的 EAB key **自创建起仅 7 天有效**；此前实现每次签发都重新 `newAccount` 并携带 EAB，导致账户注册成功后的第一次续期（90 天后或 7 天后的任何再次签发）必然被 CA 拒绝为 `403 unauthorized / Unknown external account binding (EAB) key`。现 `ensureAccount` 按三级顺序定位账户：① 缓存的账户 URL（RFC 8555 `kid`）用 POST-as-GET 复核，2xx 直接复用、不调用 `newAccount`、不发送 EAB；② 无缓存（或缓存失效）时先发 `{"onlyReturnExisting": true}`（**不带 EAB**）试探密钥是否已注册，2xx 即取回 `Location` 复用——这样即使创建账户时的 EAB 已过期，存量账户仍可继续签发；③ 前两步均未命中才走 `newAccount` + EAB 注册新账户。账户 URL 以 `{"directory_url","account_url"}` 形式 0600 落盘于 `<dataDir>/certs/acme-account-<id>.account.json`（原子写 tmp+rename），加载时校验目录一致——机构账户改 Directory 或换 CA 环境时不复用旧 kid（`PutAccount` 检测目录变更即删除缓存，`DeleteAccount` 一并清理）。注册失败的错误经 `explainEABError` 补上「GTS EAB 仅 7 天有效 / 过期、被删除、环境或项目不匹配 / 已注册账户无需更新 EAB」的可操作提示。
    - **EAB 凭据输入归一化（控制台整行粘贴）**：`NormalizeEABKeyID` 去除 `keyId:` / `kid:` / `eab_key_id:` 标签、分隔符与全部空白（ACME kid 不含空格，Windows 终端复制出的尾随 `\r` 会把 key id 带坏）；`NormalizeEABHMACKey` 去除 `b64MacKey:` 标签与全部空白/换行（终端按 76 列折行的 base64 若原样保存会解码失败，误报为 `invalid EAB HMAC key`）。掩码标记 `••••••••` 原样透传，保证「留空保持、填写替换」的更新语义不变。两个归一化在 `createAccount` / `updateAccount` 两处入口生效。
    - **联系邮箱策略（按 CA 主机判定，先于网络请求拦截）**：RFC 8555 §7.3 把 `contact` 列为可选，Let's Encrypt 等机构不带 contact 也能注册（且会以 `invalidContact` 拒绝无公共后缀的域名，历史上自动播种的 `admin@watchman.local` 因此在加载时被清空）；Google Trust Services 相反，无 contact 的 `newAccount` 直接返回 `400 malformed (urn:ietf:params:acme:error:malformed): Accounts must have at least one contact.`。因此 `cert.RequiresContact(directoryURL)` 按 Directory **主机名**（`pki.goog` 及其子域，与预设 ID 解耦，手工填写的 GTS 地址同样生效）判定，命中时 `ValidateAccountContact` 要求邮箱非空、`mail.ParseAddress` 可解析且域名具备公共后缀（`publicsuffix.PublicSuffix` 的 `icann` 为真，`admin@watchman.local` 这类直接拦下），任一不满足即在**发出请求之前**返回可操作的中文错误。其中格式校验对全部 CA 生效（保存格式错误的邮箱即 400，不限于要求联系邮箱的机构），公共后缀校验只对要求联系邮箱的机构生效（私有 CA 的内网邮箱域名不受其约束）；域名还须在公共后缀之外另有注册标签，裸后缀本身（如 `com`）同样不通过。校验有两个入口：创建/更新机构账户的 HTTP handler（400 回给前端）与 `acmeClient.ensureAccount` 起始处（覆盖自动签发、续期、手动 DNS-01 下单三条路径，历史存量账户无需重建即可得到明确提示）。预设 `Presets` 通过 `requires_contact` 下发同一事实，前端账户弹窗据此把「联系邮箱」标为必填、在 `#feedback` 给出说明并在提交前拦截，避免用户跑到签发阶段才看到 CA 的原始报文。
    - **泛域名强制 DNS-01（前置校验与跨机制回退守卫）**：RFC 8555 §8.4 规定通配符标识符的授权只会下发 `dns-01` 挑战，因此 `firstWildcard(identifiers)` 在 `issueACME` 创建订单**之前**识别 `*.` 前缀并分两步拦截：① 验证方式显式为 HTTP-01 时直接拒绝（「泛域名只能使用 DNS-01 验证」，不再走到 CA 才报 `no usable challenge`）；② 求解器就绪后若 `dns` 为空（dns-mng 未配置/未启用）同样直接拒绝，并给出「配置 dns-mng 或改用 DNS-01（手动解析）」的可操作指引。**RFC 8555 §7.1.4 授权识别**：CA 下发的泛域名授权中 `identifier.value` 为基础域名且标记 `wildcard: true`，反序列化授权时显式解析 `Wildcard bool`，`pickSolvers` 按 `wildcard || strings.HasPrefix(value, "*.")` 判定求解器，杜绝泛域名授权误选 HTTP-01；求解器候选为空时统一提示明确中文文案。**跨机制回退守卫**：在 `obtainCertificate` 发生 `challengeFailedError` 时，若 DNS-01 失败且订单包含泛域名，因剩余的 HTTP-01 无法验证泛域名授权，系统立即终止重试并如实上抛真实错误，禁止重新下单烧毁 CA 配额。前端签发表单按同一判据（`wildcardDetected`）禁用 HTTP-01 单选项、在验证方式说明处提示「已识别到泛域名」，并在已选 HTTP-01 又输入 `*.` 时自动退回「自动」；提交前再拦一次。自动模式（`""`）对混合域名仍按标识符逐个选路：普通域名 HTTP-01 优先，泛域名固定 DNS-01。
    - **RFC 8555 批量呈现、权威 NS 传播预检与统一延迟清理（Lego 模式）**：针对单域名与泛域名混合订单（如 `lizhixu.cn` 与 `*.lizhixu.cn`）共用相同 `_acme-challenge.<base>` FQDN 的场景，系统遵循 RFC 8555 最佳实践重构订单验证流程，彻底杜绝串行写入/删除导致的解析震荡：① **批量呈现（Batch Present）**：在通知 CA 之前，为订单内全部授权同时向 DNS 接口调用添加 TXT 记录（前置要求：dns-mng 的 present 须为追加语义、同一 FQDN 下多条不同值的 TXT 记录并存；若服务端以覆盖方式写入，传播预检会在通知 CA 之前失败，并在错误中提示覆盖可能，不消耗 CA 验证次数），收集全部清理闭包；② **权威 DNS 传播预检（Authoritative Propagation Check）**：呈现完成后，本地通过纯 Go 实现的 RFC 1035 UDP 客户端向上追溯并直连域名的权威 NS 服务器（UDP :53），**真实轮询**探测直到多数权威 NS 见到记录（严格多数，分母只计**实际应答**的权威 NS：如 12 个地址中 6 个可应答，则需 4 个命中；连不上的地址（本机缺少某地址族出口时，v4-only 主机的 v6 权威 NS、IPv6-only 主机的 v4 权威 NS 同理）不计入分母，同一地址族首次 `network is unreachable` 后其余同类地址直接跳过，既不让 quorum 数学上不可达，也不白耗每次探测的预算；单节点命中不再放行——2026-11-05 ZeroSSL 实证：16 个 NS 之一 3 秒命中、CA 却因其余节点未同步而 pending 超时），再经公共解析器复核可见，方可通知 CA（总预算 `dns01PropagationCheckTimeout = 600s`（10 分钟）——按主流国内 DNS 服务商（阿里云/腾讯云 dnspod）NS 集群跨节点分钟级同步收敛、部分 NS 节点迟到或被过滤丢包的最慢实测场景设定：记录数秒内进服务商 API，但服务商默认 TTL 600 只作用于缓存解析器、管不住授权 NS 自身的跨节点同步延迟，等待窗口必须覆盖这类服务商；观察窗口统一对齐 10 分钟：后端权威 NS 传播预检 600s、前端 composable 任务轮询 300 次 × 2s = 10 分钟、前端管理表格完成轮询 120 次 × 5s = 10 分钟；窗口覆盖的是传播预检单项，多域名订单的 CA 逐授权轮询（每授权 10 分钟、顺序执行）还可能更久，窗口结束时证书中心与应用创建页/详情页编排三处均明示「仍在签发中、后台继续执行」而非谎报失败（`useCertIssuance` 返回 `in_progress` 状态位，调用方不得显示「签发失败」或诱导重试重复下单），列表与任务日志继续带回终态；阶梯式校验调度（`dns01PollSchedule`）：轮询探测采用先密后疏的阶梯间隔——0~60s 每 3 秒（密集探测快速命中秒级收敛的服务商）、60~180s 每 10 秒、180s 以后每 30 秒（长窗口平滑探测），在保障快速生效的同时彻底杜绝 10 分钟长窗口下的日志刷屏；单次探测整体预算 `dns01AttemptTimeout = 10s`、单条 UDP 查询读写上限 `dns01QueryTimeout = 3s`、首次检查防抖 `dns01PropagationMinWait = 2s`；主校验路径的 NS 与 NS IP 解析只做一次（失败诊断 `lookupAuthoritativeTXTValues` 会再发现一次 NS），轮询仅花在 TXT 查询上；每轮探测轮转 NS 顺序，避免单次预算被排头慢节点/被过滤节点占满、尾部 NS 永远排不上；无权威 NS 或全不可达时回退系统解析器并如实记录；系统解析器仅在两种情形下可作通过依据——未定位到权威 NS/全不可达，或权威 NS 全部应答但未返回任何 TXT 记录（CNAME 委托情形），有 TXT 记录在权威 NS 上时系统解析器绝不覆盖多数判定；公共解析器复核（`verifyPublicTXTPropagation`）：多数命中后，再**直连公共递归解析器**复核（`dns01PublicResolvers`：Google DNS 优先，其次 Cloudflare、AliDNS、DNSPod、114DNS；每个解析器单次查询上限 `dns01PublicQueryTimeout = 1.2s`，预算 `dns01PublicCheckTimeout = 3 分钟`、共享 10 分钟总预算），任一可达解析器见到记录即通过。**绝不用本机 stub 解析器做这一步**——systemd-resolved（127.0.0.53）/dnsmasq/云厂商内网 DNS 会把写记录前的 NXDOMAIN 缓存到 SOA TTL 之后，传播完成后仍报「no such host」，曾让 6/6 权威 NS 已生效的记录被判为未传播、白白等满 3 分钟并导致续期失败。**全部公共解析器不可达时**（出口被过滤/离线）记 WARN 并放行继续通知 CA：权威多数已证明、CA 自行验证才是最终口径，网络限制不应变成签发失败。阶段 1 已走系统解析器通过时复核与之一致、直接跳过）。**探测必须可观测**：每次探测（含命中与未命中及原因）逐条写入 `[挑战呈现]` 阶段日志，杜绝「一行开头 + 90 秒死寂 + 裸 `context deadline exceeded`」式假轮询——单条 UDP 丢包最多消耗 3 秒（查询级上限），不会吃掉整个剩余预算；每次探测以剩余时间与探测预算独立限时。**超时诊断**：预检超时的错误永远携带总等待时长、探测次数与最后一次未命中的具体原因（「DNS 已应答但尚未返回该 TXT 记录」= 正常传播中；「权威 NS 查询失败： …」= NS 不可达/丢包），区分「记录未生效」与「NS 联系不上」；多数未达时错误附最多 X/Y 个 NS 见到记录（部分同步诊断），公共复核超时另给独立诊断（「DNS 公共解析器校验超时」），与权威 NS 超时区分；外层 ctx 预算比总预算多留一个轮询间隔的余量，诊断性超时信息恒定跑赢裸 ctx 取消（预检链路自建 `context.Background()` 超时、未接父 ctx，服务关闭只能靠进程退出中断该等待）。预检超时则直接失败清理，绝不通知 CA 避免消耗验证失败次数；③ **统一触发与统一轮询**：确认两阶段传播预检通过后，再统一向 CA 逐个触发验证并轮询授权状态，CA 查询时可一次性命中全部 TXT 记录并直接转为 valid；④ **统一延迟清理（Deferred Cleanup）**：所有挑战临时凭据（DNS-01 TXT 记录与 HTTP-01 共享注册表）延迟保留至整个订单完全结束（CSR Finalize 及证书链下载完成）后，在 `defer` 阶段统一批量清理，避免提前删除导致 CA 后续验证节点查询失败。
    - **证书关键日志体系（ACME 签发、续期与验证日志链路）**：此前 ACME 签发/续期过程黑盒、首次签发失败信息丢弃、列表日志列仅有简单 Popover。为彻底解决上述问题，系统构建了贯穿内存、持久化与 Web UI 的全生命周期结构化日志体系：
      - **结构化日志缓冲与实时追踪机制（certLogger & liveLogs）**：每个证书操作拥有专属的内存 `certLogger`（上限 64KB，对齐应用构建日志规范，环形有界截断；带时间戳与标准阶段前缀 `[YYYY-MM-DD HH:mm:ss] [阶段] 具体说明...`，警告以 `[WARN:阶段]` 标识；同步流向服务端 `slog.Info/Warn`；私钥材料严格剥离，绝不写入普通日志）。`Hub` 维护 `liveLogs`（`sync.Map`），活跃的签发任务（`task_<16位hex>`）、续期中的证书（`crt_xxx`）与手动验证订单（`mord_xxx`）在执行期间注册其内存 logger，提供 `LiveLog(id)` 实时读取流，终态后注销并持久化至磁盘。
      - **ACME 全生命周期关键阶段标准打点**：覆盖 `[准备账户]`（Directory 获取、EAB 签名、账户注册/定位；kid 缓存未被采用时打印具体原因——本机无缓存 / 解析失败 / 属于另一个 Directory，亦打印 CA 拒绝 `onlyReturnExisting` 时的 problem detail，使「账户确实不存在」与「CA 要求每次注册都带 EAB」不再在日志里同形）、`[创建订单]`（提交 SAN 标识符与 Profile 协商）、`[挑战选择]`（匹配 HTTP-01 / DNS-01 / 手动 DNS）、`[挑战呈现]`（80 端口空闲时临时监听及冲突告警、面板自持 80（绑定域名）时写入共享挑战注册表交由面板 HTTP 栈代答 / dns-mng 批量下发 TXT 记录与权威 NS 传播预检 / 手动 DNS 本地探测预检结果）、`[CA验证]`（两阶段传播预检通过后统一向 CA 触发验证、轮询授权状态及 RFC 8555 problem JSON 详细错误提取）、`[清理挑战]`（订单完成后统一延迟清理：释放临时 80 端口并清理共享挑战注册表 / 批量移除 DNS TXT 记录）、`[生成CSR]`（生成 ECDSA P-256 私钥与 PKCS#10 CSR）、`[提交Finalize]`（提交 CSR 并等待订单就绪）、`[下载证书]`（拉取公钥链 PEM、解析叶子证书有效期与颁发者）、`[完成入库]`（落盘至证书存储及关联任务状态回写）、`[反代回推]`（触发 `onRenewed` 回调分发给各应用 Nginx 容器并热重载）。**轮询与重试口径**：`jwsRequest` 遇 RFC 8555 `badNonce` 换新 nonce 重发一次（CA 未产生任何状态变更，重发安全；其余 4xx 是 CA 判决不重试）；订单 `ready` 轮询与 `finalize` 后的证书轮询均对传输层失败容忍连续 5 次（约 15 秒）后才放弃，单次网络抖动不再作废一个已 finalize 的订单；两者等待预算统一为 5 分钟；证书轮询以 `status=valid` 为唯一终态（`processing` 阶段 CA 可能已填 `certificate` 字段，不能以「URL 非空」当完成），授权轮询超时时若期间存在请求失败会附带最后一次错误，避免「授权超时」被误读为 CA 一直 pending。**通知 CA 校验时的传输错误不触发换验证方式重下单**：网络/网关失败在 CA 侧没有产生判定，换 DNS-01/HTTP-01 只会把同一故障再撞一次并白耗订单，仅 CA 返回 problem document（验证方式被真正拒绝）才按其回退。
      - **任务化签发与日志持久化**：首次签发解耦为 `IssueTask` 任务机制，签发接口（见 API.md「证书中心」）异步受理后返回 `task_id`。任务创建先构造候选快照并原子写入 `<dataDir>/certs/tasks.json`，只有写入与 rename 成功后才提交内存状态；失败时返回错误、不启动后台任务，并保留原内存与磁盘内容。任务更新同样采用候选快照事务语义，持久化失败会保留旧状态并记录服务端错误。任务保留策略为**全部保留 `running`，终态仅保留按创建时间最新 30 条**，因此运行中任务较多时总数可超过 30；控制端启动时执行未决任务对账，将残留的 `running` 状态置为 `failed`（`服务重启，任务已中断`），杜绝前端永久死等。已签发证书每次续期/重新签发生成的全量日志持久化在 `<dataDir>/certs/logs/<crt_id>.log`；删除证书（`Delete`）时联动清理该日志文件；`Certificate` 元数据扩展 `last_log_at` 时间戳。
      - **多证书合并签发（`POST /certs/merge`）**：证书中心批量栏支持勾选 ≥2 张已签发域名证书一键合并签发一张新多 SAN 证书（去重并集 SAN 2~`MaxSANsPerCert`(100)，拒绝 `pending`/`failed`/`renewing`、IP 证书与 `dns-01-manual`，含通配符禁用 `http-01`；高危审计 `cert_merge`）。签发入库后、触发 `notifyRenewed` 之前同步执行 `SwitchCertBindings` 将所有关联应用的 `DomainBinding.CertID`（含匹配的 `ProxyPending` 引用）迁移到新证书，再由 `RepushAppCerts` 批量推给全部服务主机并热重载 Nginx；**所有旧证书原样保留由管理员手动删除**；若命中面板当前激活绑定的 SSL 证书则不自动改写面板配置，在响应 `warnings` 中提醒手动切换。
      - **查询**：证书执行日志、签发任务列表与单任务日志（见 API.md「证书中心」）均为登录即可、只读免操作审计。日志读取优先活跃续期 `liveLogs`，无活跃任务回退读落盘 `<crt_id>.log`；任务列表精简载荷，单任务含全量步骤日志、运行中叠加 live log。Hub 级 `acmeMu` 串行保护自动签发、续期以及手动 DNS-01 下单/确认的实际 ACME 网络与挑战流程，避免仅锁 HTTP handler 却让后台任务并发竞争端口、挑战和 CA 限流。手动 DNS-01 的 `mord_*.log` 属于临时订单日志：订单过期、JSON 损坏或管理员取消时与订单 JSON 一并清理；成功确认产生的 `crt_*.log` 独立保留，不会被订单清理误删。
- **全生命周期管理**：部署历史、构建日志、健康检查探活失败自动保留旧版本（`-next`/`-prev` 滚动替换）、回滚、启停、AI 排障诊断，对所有来源的应用一致生效。
  - **部署取消与强制重新部署**：
    - **取消执行（Context 级全链路熔断）**：活跃部署由 `Engine` 记录其 `context.CancelFunc`、Agent 通道与正在构建的替换容器名（`-next`）。调用 `CancelDeployment` 时立即触发 context 取消，各阶段边界（代码拉取、Docker 构建、启动新容器、健康探活、swap 切换前）检测 `ctx.Done()` 并提前熔断；
    - **安全清理（零停机保障）**：若新容器（`watchman-app-<appID>-next`）已被拉起，取消时异步调用 `removeContainer` 仅清理半拉起容器，在线服务容器全程不受影响；部署记录状态置为 `cancelled`，记录 `CancelledBy` 操作员与 `FinishedAt`；
    - **强制重新部署（`force=true`）**：在已有部署执行时，部署接口（见 API.md「应用中心」）支持 `force=true`（Query 或 JSON Body），服务端自动先终止当前在途任务、释放槽位并立即启动全新部署，前端弹窗确认「当前已有部署任务正在进行中，继续将终止当前任务并启动全新部署」；
    - **历史记录与多点控制**：顶部操作栏展示醒目「终止部署」按钮与二次确认；部署历史列表针对 `queued`/`building`/`deploying` 记录提供行内「停止」按钮；部署状态 Tag 增加「已取消」（warning 琥珀色），提交信息列展示取消人。
    - **部署历史页签（重做）**：独立工具栏（共 N 次部署 / N 个进行中 / 最近一次时间，右侧「刷新」与「重新部署」，空态给「立即部署」CTA）+ 标准表格布局（`NCard.table-flex-fill` + `flex-height` NDataTable + 独立 `.table-pagination-bar` NPagination，符合 §8.2）。状态列对非终态记录带转圈；触发列第二行显示发起人；耗时列对进行中记录按当前时间滚动累加；开始时间统一走 `fmtDateTime`（面板时区，零值时间显示 `-`）；操作列 `fixed: 'right'`。**自动刷新**以「列表/最新记录里是否存在 queued/building/deploying」为依据每 2 秒静默拉一次（`loadDeployments(true)` 不点亮 loading、失败不弹错），全部落终态即停表，并有 30 分钟有界窗口防止脏记录永久轮询；不再依赖 `status.deploying`——前置检查类失败 1 秒内落终态，5 秒状态轮询可能一次都没看到“部署中”，新记录会永远停在“排队”。换页/改每页条数显式重新请求：改条数会把页码重置为 1，若只 `watch(page)`，用户本来就在第 1 页时不会触发任何请求。**布局根因**：此前 `NDataTable flex-height` 直接放进自建 flex 列，表格自身没有 `flex: 1`，`flex-height` 拿到的可用高度是 0，页签里只剩表头和分页条、所有记录都渲染在 0 高滚动区里——这是「部署历史完全没法用」的直接原因。
    - **部署日志弹窗**：列表接口不返回日志正文（`build_log` 单条上限 64KB，20 条 × 2 秒轮询会变成兆级流量），打开弹窗时按 depID 单独取全文；运行中的记录随上述 2 秒轮询刷新（单条部署记录接口在记录尚未落终态时叠加引擎内存中的实时构建缓冲 `Engine.LiveLog`，任务结束移除缓冲，以记录里的终态 `build_log` 为准；`logBuffer` 读写加锁，API 读取与管线写入不再有数据竞争）。弹窗头部展示状态 Tag、触发方式与发起人、耗时、开始时间；提供「自动跟随」（新内容贴底，可关闭）、刷新、复制；构建中尚无输出时提示「等待构建输出…」。
    - **取消与终态加固**：Compose 部署取消时自动 `compose down` 清理已上线栈（raw_compose 与 git-compose 两分支；清理失败时记录 Error 明确标注栈仍在运行，请手动 down，禁止静默记干净取消）；部署记录终态守卫——success/failed/cancelled 一旦写入，任何后续阶段/取消/成功路径不得重写（此前探活取消可被 fail 覆盖丢 `CancelledBy`、swap 后取消可翻 success）；`-next` 容器名带 depID 后缀（`watchman-app-<id>-next-dep_<8字符>`，新旧两 run 容器名必然不同，旧管线清理删不掉新容器，purge 与迁移清理同步覆盖新旧两种命名）；swap 前与 `finishDeploySuccess` 入口查应用存活，已删则删 `-next` 并 fail（不建中继）；`deployApp` 补 engine nil 守卫（503）。
  - **应用升级**（见 API.md「应用中心」）：详情页「升级」按钮的后端入口，与重新部署共用同一条单槽位部署队列与部署记录（`trigger=upgrade`，审计 `app_upgrade`/high），拉取步骤写进部署日志。按来源分：`image`/`template` 先 `docker pull` 解析后的镜像再走正常滚动替换；`raw_compose` 在写好 `compose.yaml` 后先 `docker compose pull` 再 `up -d`；`git` 无额外拉取步骤——`fetch` + 构建本身就是刷新（构建不带 `--pull`，基础镜像仍用缓存）。**`git` 来源应用详情页不显示「升级」按钮**：对这类应用升级与重新部署完全等价（push 自动部署或点重新部署即刷新），摆两个按钮会误导；按钮仅 `image`/`template`/`raw_compose` 显示。拉取失败即本次部署失败、旧容器原样保留；部署进行中再点升级返回 409（按钮在部署中禁用，无 force 语义）。v1 不做镜像 digest 前后比对：固定 tag 拉取无变化时仍会走一次完整重新部署。
  - **部署 Docker 前置检查**：管线在 Agent 在线校验通过后、拉取代码/构建之前，先对目标主机执行 Docker 可用性检查（`command -v docker` 与 `docker info` 两段、退出码区分，复用反代保障的分类口径）：未安装 → 快速失败「目标主机未安装 Docker：请先在主机详情 Docker 页一键安装 Docker 后重试」；daemon 未起 → 「目标主机 Docker 服务未运行：请先启动 Docker 服务后重试」；检查本身传输失败（Agent 断连/exec 超时）不归类为 Docker 问题。覆盖全部来源（git/镜像/模板/Compose 终点都是 docker），此前缺失该检查时，无 Docker 主机会一路跑到起容器才以裸 `docker: command not found`（exit 127）失败。创建即部署同样走该检查，失败时经 `deploy_warning` 带出同一文案。不覆盖：`docker compose` 插件缺失（`docker info` 通过但 compose 子命令不存在）仍在 Compose 步骤以原错误失败，属后续缺口。**前端安装提醒**：光给文字提示不够便捷，`AppDetail.vue` 在最新一次部署死于“未安装 Docker”时给两条路——详情页眉与正文之间的常驻警告横幅（一键安装 Docker 按钮）与本页会话内发起的部署刚失败时的自动弹窗（问是否安装，安装中禁关、装完给「立即重新部署」）；安装走现有的一键安装 Docker 接口（见 API.md「Docker」，服务端内置脚本，前端 630 秒超时）。识别靠部署记录 `error` 含固定文案“未安装 Docker”（记录无 error_code 字段，改后端文案须同步前端）；提醒状态取最新一条记录（单独拉第 1 页第 1 条，不依赖历史页签当前页码）；部署结束（部署中→非部署中）时补刷一次历史与最新记录，否则 1 秒内落终态的快速失败永远刷不出来。
  - **创建即部署**：创建应用接口（见 API.md「应用中心」）持久化成功后立即 `engine.StartDeployment(app, "create", …)` 入队首轮部署（`Deployment.trigger` 新增 `create`，详情页展示为「创建」），响应附 `deployment`；引擎忙/启动失败不失败创建本身，仅附 `deploy_warning`（应用记录合法，可手动重试）。前端创建页提示「已创建，正在部署…」，详情页既有轮询自然展示 排队→构建→发布→成功/失败 与日志。
  - **应用列表**：列为 应用名称 / 服务器 / 来源 / 当前版本 / 状态 / 最近部署 / 最近更新 / 操作。「服务器」由前端并行 `listHosts()` 按 `host_id → hostname` 映射（应用列表接口不 join 主机，主机接口失败不阻断应用列表）；「来源」替代原只对 Git 有意义的 `repo_url @ branch` 列（git → 仓库+自动部署标记、image → 镜像、template → 模板、raw_compose → Docker Compose）；「最近更新」取 `Application.updated_at`。右上角入口文案「创建应用」（原「链接 Git 应用」）。
  - **`updated_at` 语义**：`Application.UpdatedAt` 在任何持久化变更时推进，写入点唯一——`Store.UpdateApp` 内统一打点（覆盖配置编辑、部署成功/失败收尾、反代绑定/解绑、组网中继同步），`PutApp` 在空值时以 `CreatedAt` 播种；时间戳单调（`nextUpdatedAt`，时钟回拨不回退）。历史 `apps.json` 缺该字段时，加载期回填 `max(CreatedAt, LastDeployAt)`，老应用不显示空白。`UpdateApp` 为事务写入：在候选副本上执行变更、`saveAppsLocked` 成功后才替换内存记录，失败回滚内存并返回错误，杜绝「内存已改、磁盘没写」的分叉。
  - **应用更新接口为部分更新**（见 API.md「应用中心」）：改用独立 `updateAppReq`，全部可变字段为 `*T` 指针——未提交的键保持原值，显式 `false`/`""`/`{}` 才清空。此前复用 `createAppReq` 会无条件覆盖 `auto_deploy`/`auth_vault_id`/`healthcheck_url`/`mesh_forward_*`，导致「只保存环境变量」或「只保存 Compose」静默清空这些配置（已修复）。组网转发按「存储值 + 本次改动」的有效配置校验，且仅当请求触及任一 `mesh_forward_*` 字段时才校验（无关编辑不会因入口主机离线而失败）；`mesh_forward_enabled=false` 时坐标清空。**镜像地址仅 `source_type=image` 可改**（模板镜像由模板解析、Git/Compose 走各自构建产物，其余来源 400）；`host_id`/`source_type`/`container_name` 不可改。前端 `AppDetail.vue` 概览页签「编辑配置」弹窗（名称/镜像/健康检查/端口映射/挂载卷，仅提交差异字段，已部署应用可「保存并重新部署」），环境变量页签改为行式编辑器（支持 `{{ vault:… }}` 原文引用、模板来源提示变量会被模板参数重渲染）；**值首尾成对的引号在展示时剥除**（`syncEnvRows` 经 `stripEnvQuotes`），口径与后端解析 `.env.example` / Dockerfile `ENV`（`parseEnvFile`/`parseEnvPairs` 的 `strings.Trim(v, "'\"")`）一致——`.env` 风格粘贴（`KEY="value"`）带进来的引号不属于值本身，不应在编辑器里占位；无引号时不改动值（不清洗两侧空格）。仅在载入表单时剥除，用户重新输入并保存的引号仍按原文入库。**显式清空真正生效**：`dockerfile`/`build_context`/`build_timeout_sec`/`compose_content`/`build_type` 五字段的显式空值此前被非空守卫静默忽略（文档写「显式清空」而代码不清空），现已改为指针非 nil 即赋值（`build_timeout_sec` 显式 0 入库后由管线按 900 默认执行）。
  - **挂载卷备份与恢复**：应用挂载卷（单容器应用声明卷 `Application.Volumes` 及 Docker Compose 运行时挂载卷）补齐卷数据全生命周期管理，全面支持单容器与 Docker Compose 应用、整应用多卷原子快照、受管主机本地存储与 S3 对象存储双引擎、三种一致性模式及跨主机纯净回滚。实现位于 `server/internal/apps/volbackup.go`（引擎与 `VolumeStore`）、`volcompose.go`（Compose 卷发现与生命周期调度）与 `handlers_volbackup.go`（HTTP 面）：
    - **卷形态与 Compose 全面覆盖**：支持单容器应用 bind mount（`/opt/apps/xxx/data:/data`）与 Docker 具名卷（`volname:/data`）；全面支持 `raw_compose` 与 `git+compose` 编排应用——动态扫描匹配 Compose 项目（`com.docker.compose.project=watchman-<appID>`）的全部具名卷（`docker volume ls`）与容器运行时 Mounts（`docker inspect`），自动剔除 `/etc/resolv.conf`、`/etc/hostname`、`docker.sock` 等系统内部挂载，精确提取业务挂载卷及其所属 Compose 服务名称（`com.docker.compose.service`）。`parseVolumeSpec` 兼容 Windows 盘符路径（`C:\data:/data`）；`..` 穿越与空路径一律拒绝。**单文件 bind 挂载**（`/etc/app/app.toml:/app/app.toml`，配置/证书/单文件数据库）按文件而非目录处理：Compose 动态扫描在 `docker inspect` 的 Mounts 上追加宿主源形态探测（`-d` 目录 / `-f` 文件，具名卷挂载点恒为目录、不参与判定，旧 Agent 只有 7 字段时视为「未探测」），单容器应用按声明卷批量探测一次（`volkind` 脚本，失败降级为「未探测」、不阻断挂载卷列表）；`DiscoveredVolume.source_kind` 回传 `dir` / `file` / 空（未探测，含离线静态解析），前端据此把类型列显示为「宿主机目录 / 宿主机文件 / 宿主机路径」、单文件行的按钮改为「打开所在目录」。该事实随归档条目落库（`VolumeItemArchive.is_file`；不含卷条目的旧记录与上传恢复记录用 `VolumeArchive.host_path_is_file`）。
    - **整应用多卷原子快照模型**：备份归档采用整应用多卷快照设计，一次备份任务同时捕获该应用当前生效的全部挂载卷（亦支持按需选择指定卷子集），生成一份全局唯一的应用级快照归档（`vbk_<archiveID>.tar.gz`）。归档包内包含统一元数据描述文件 `manifest.json`（记录 AppID、快照 ID、各卷规格与宿主/容器对应路径、哈希及创建时间）与各卷子目录 `volumes/vol_0/`、`volumes/vol_1/` 等；主机打包采用符号链接解引用技术（`ln -s` + `tar -czhf`），零复制避免打包前产生双倍磁盘占用。跟随是全量的：卷内软链无论指向卷内还是卷外都会被解引用打进归档，卷内若有指向宿主敏感路径的软链，其内容同样会进入归档，备份前需确认卷内无越界软链。恢复支持整应用一键原子回滚（单次停机一次性覆盖全部卷），亦支持选择性单卷提取恢复。
    - **受管主机本地存储与 S3 双存储引擎**：解除了此前对 S3 外部对象存储的硬依赖。备份目标可选「受管主机本地存储」（`storage_target="local"`，保存在 `/var/backups/watchman/apps/<appID>/<archiveID>.tar.gz`）或 S3 存储目标（经 `snapshots.Store` 解析）：未配置 S3 时默认使用本地存储，无需任何外部对象存储即可开箱即用；配置了 S3 时可自主选择直传 S3 异地容灾。S3 上传遵循 direct-to-storage 原则，由主机暂存后直接 curl PUT 至预签名地址，上传结束即删暂存。对象键为 `<目标前缀>/apps/<appID>/<archiveID>.tar.gz`。元数据落控制端 `app_volume_archives.json`（事务级候选快照落盘），每应用上限 100 条；控制端启动时把残留 `running` 对账为 `failed`。本地归档在按保留份数裁剪时原地执行 prune 脚本清理旧包；S3 归档超额时自动删除 S3 对象并清理元数据（保留策略归定时任务，手动备份不裁剪，见「与快照备份统一调度」）。
    - **三种一致性模式（Consistency Modes）**：发起备份支持三种一致性级别：① `online`（在线热备，默认）：容器不间断运行，适用于无持续大流量写入的静态或日志卷；② `pause`（写暂停）：打包前调用 `docker pause` 或 `docker compose pause` 挂起容器写入，快速打包后立即在 `defer` 中执行 `unpause` 恢复，消除文件切片写入风险；③ `stop`（停机冷备）：调用 `docker stop` 或 `docker compose stop` 安全停机，打包完成后在 `defer` 中自动启动容器，为数据库等强事务一致性场景提供最严谨的备份保障。Compose 应用启停与暂停统一使用带项目名前缀 `-p watchman-<appID>` 的标准 Compose 编排命令。
    - **恢复语义与纯净回滚（Clean Restore）**：恢复前校验归档完整与 SHA256 哈希（S3 归档先下载至暂存；本地归档直接校验），校验失败不产生停机；状态判定为 fail-closed，明确输出运行态后才执行安全停机（Compose 执行 `docker compose stop`，单容器执行 `docker stop`）。恢复前自动在受管主机生成 `<id>.pre-restore.tar.gz` 安全副本；支持「清空现有卷目录残留文件（纯净快照回滚）」（`clean_restore: true`，默认勾选）：在解压前清空卷目录内非隐藏文件（保留宿主根目录及挂载点 inode，严防破坏 Docker 容器内挂载映射），彻底消除备份后新增的脏文件残留；解压时根据归档内容自动识别格式——若包含 `manifest.json` 则提取对应卷子目录（`--strip-components=2 volumes/vol_<i>`）；未包含的裸 tar 按上传识别时判定的布局解包：顶层目录与目标卷容器/宿主基名一致时去一层包装目录、条目全在完整容器路径之下时按路径深度去层，其余平铺解包（判定只在布局无歧义且扫描完整时才去层，扁平、混杂或单个顶层文件的归档保持原样解压，杜绝静默丢文件；去层数随确认落到归档记录的 `strip_components` 字段、恢复时照此解包，旧记录无该字段时按 0 处理即原样解包）。解包完成后由具名返回值及 `defer` 保证自动拉起容器——恢复前在运行的应用重启，恢复前停着的应用在解包成功后同样拉起（拉起失败则恢复记失败，不报假成功）；解包失败时停着的应用保持停止、其安全副本仍可回滚；执行结果写回 `last_restore_*` 供回溯。**单文件卷（`is_file`）不走目录语义**：只重建父目录、绝不 `mkdir` 文件路径本身（文件已存在时会以 `File exists` 直接失败，不存在时会在该位置长出目录，容器随后把目录挂到配置文件上），安全副本改为对文件 `cp -p`（`pre-restore-<i>.orig`），快照解包把成员 `volumes/vol_<i>` 取到临时目录后 `mv` 回原路径，裸 tar 要求归档内恰好一个普通文件（多个直接报错，不擅自挑一个）；类型判定顺序为「归档成员类型（`tar -tvf` 首列，快照权威）→ 记录的 `is_file` 提示（裸 tar）→ 目标现状是否已是文件」，裸 tar 在上述都给不出结论时（备份时形态探测失败、人工上传）再按归档形态兜底：成员恰好一个、无目录成员且该成员基名与目标基名一致才按文件处理（目录卷同样可能只装一个文件，不能单凭文件数判定），目录/文件形态翻转时纯净回滚先清掉旧形态、非纯净恢复直接报错拒绝；打包侧对文件源改为按基名从父目录打包（`tar -C <父目录> <基名>`），跨主机迁移同样按此准备目标路径与打包解包（`ensureVolumeDir` 对文件返回父目录而非 mkdir 文件）。备份脚本在为每个卷建软链前先判源是否存在（`[ -e ]`，缺失时直接报「挂载源不存在: <宿主路径>」），不再把悬空软链交给 `tar -h` 换来一句只提 `volumes/vol_N` 的 `File removed before we read it`；失败分支同时清掉暂存包目录 `pkg_<archiveID>`，不在主机上留垃圾。跨主机迁移支持：解除旧实现对主机 ID 必须一致的硬限制，应用迁移到新主机后，历史 S3 归档与上传归档可直接在新主机上对齐挂载点并恢复。
    - **同应用串行与互斥**：`volMu/volBusy` 按 `appID` 互斥，同一应用的备份、恢复、删除严格互斥（409「该应用已有备份或恢复任务在执行」）；部署与迁移管道与卷操作双向互斥（互查槽位）；purge 应用时全程抢占卷槽，联动清理该应用全部本地与 S3 归档及对应任务。
    - **下载与前端交互**：归档下载接口（见 API.md「应用中心：挂载卷备份」）对 S3 归档返回 302 预签名重定向，对本地存储归档通过 Agent RPC 文件流读取直接流式输出给浏览器，均支持导航带 JWT `?token=` 下载。应用详情页「数据卷备份」Tab 完整呈现三张规整卡片（应用挂载卷、备份归档记录、定时备份计划）：右上角按钮分别唤起「手动数据卷备份」模态框与「离线备份上传与恢复」模态框，主界面专注资产与历史表格；恢复快照模态框支持选择恢复全部或指定卷子集、纯净回滚开关；备份任务管理以及归档历史分页表格显示整应用快照标签与展开浮层、一致性模式、本地/S3 存储标识、大小、SHA256 复制、恢复与下载操作。
    - **离线备份上传与恢复（上传识别 → 核对配对 → 内联二次确认 → 提交恢复）**：详情页「数据卷备份」提供「离线备份上传与恢复」模态框（由备份归档记录卡片右上角「离线导入恢复」按钮唤起），支持不选目标卷直接上传——服务端自动识别每份文件该恢复到哪个挂载卷，操作员核对/改选后才执行恢复（恢复是清空式覆盖，识别结果必须先过目，不做盲自动恢复）。**第一步 上传识别接口**（见 API.md「应用中心：挂载卷备份」）（multipart，多个 `file` 部件，一次最多 10 份、单份 2GB 上限，多余的非 file 字段静默丢弃；Windows 主机 400）：每个文件经 `hashingReader` 流式落面板暂存目录的同时由服务端计算 SHA256（不再依赖客户端填写），随后解开 tar 客观读取内容做自动识别——gzip 魔数嗅探自动适配压缩/未压缩（`docker cp` 管道导出的裸 `.tar` 同样可用），归档含顶层 `manifest.json` 即判为系统导出的多卷快照（`Snapshot=true`），按清单以 VolumeSpec 或 ContainerPath 匹配当前候选卷（`match=manifest`）；否则为普通数据包，按容器路径命中/前缀=`container_path`、文件名特征与基名=`filename`、顶层目录与基名=`basename`（去除前导点等标点规范化）综合评分，命中分 ≥20 的唯一最高分则 `unique` 预选；同一轮识别还按归档顶层布局判定裸 tar 解包的去层数（顶层目录与目标卷基名一致去一层、条目全在完整容器路径之下按路径深度去层，其余不去层，只在布局无歧义且扫描完整时判定），判定结果随提交落到归档记录、恢复时照此解包；单个弱命中（分数不足 20，如文件名包含 18 分、宿主基名 15 分）与多个同分候选均为 `ambiguous` 待人工确认；应用仅单个可写卷时兜底为 `single_candidate`（`unique` 预选）、其余 `none`。候选卷来源：单容器应用取声明的 `Application.Volumes`（过滤 `ro` 只读卷），Compose 应用优先取在线 Agent 动态挂载发现、Agent 离线或服务停止时自动回退至静态解析 `ComposeContent` YAML（`staticComposeVolumes`）；动态发现失败且静态解析无结果时返回错误而非空列表：挂载卷清单接口（见 API.md「应用中心」）返回 500，离线导入的两步返回 503，归档列表仍保持可读并以 `volumes_error` 字段附带中文原因、前端就地提示（调用方不再把失败误读为无挂载卷或卷不在白名单），同时自动过滤 `/etc/localtime`、`/etc/timezone`、`docker.sock` 等系统只读与内部挂载；相对路径 bind mount（`./data`、`.\data`、`.`、`../shared`）正确识别为 bind 挂载并按 compose 文件所在目录解析宿主路径（解析结果必须仍位于 `/var/lib/watchman/apps` 之内，逃出该应用根目录的相对 bind 卷直接丢弃，防止成为清空式恢复的 `rm -rf` 目标）；long-form 里 `tmpfs` 等非 bind/非 volume 类型与无 source 的匿名卷直接跳过（不产生畸形候选）。识别有资源护栏：条目数、目录数、manifest 大小与总耗时预算上限，超限只截断识别用的元数据采集、不阻断导入（快照清单由备份脚本写在归档首部，正常产物必在截断前读到，大归档不会因条目多而被拒）；但根级 `manifest.json` 损坏/超限/缺少卷清单，或清单合法却找不到 `volumes/` 卷目录时**整批 400 拒绝**并回滚暂存文件（fail-closed，不按裸 tar 降级）——扫描侧与主机端恢复脚本对「是否快照」的判定必须一致，否则非快照归档会被按 `volumes/vol_0` 解到错误目标卷；恢复脚本的快照探测同时接受 `manifest.json` 与 `./manifest.json`。响应逐文件返回识别结果（含 `match`/`matched[]`）；暂存登记进内存扫描注册表（`stagedScan`），TTL 2 小时与下载 token 一致、每次 scan 调用时顺带清扫过期条目与文件，面板重启即失效。任一文件无法识别（非 tar/损坏）整批 400 并回滚已暂存文件。**第二步 确认配对接口**（见 API.md「应用中心：挂载卷备份」）（JSON `{pairs:[{archive_id, specs[]}]}`，一次最多 10 对）：前置校验顺序 Windows→卷槽位(409)→部署中(409)→Agent 在线(503)→面板域名推导下载地址(400，拒绝请求 Host)；先对全部配对校验、全部通过才消费任何扫描登记（被拒的提交不破坏任何已上传文件，可改选后重试）——未知/已失效/已被消费的 archive_id 410「请重新上传识别」、specs 必须全部落在应用候选卷白名单内（支持按原相对规格、绝对规格或容器目标路径匹配，拒绝任意宿主目录写入）、空选择 400（含快照，杜绝落库阶段 `chosen[0]` 越界）、非快照文件只能选一个目标、快照所选卷必须存在于其 manifest、同一挂载卷在一次导入中只能出现一次、同一 `archive_id` 被重复引用时 Phase A 前置 400（不白白作废整批暂存）、具名卷的宿主挂载点在提交时经 Agent 现查（bind 直接取声明源路径）。快照记录**保留 manifest 全量卷顺序**（tar 按 `volumes/vol_<Index>` 位置解包，选择子集只经逐条 `specs` 过滤表达、绝不重排序号，否则会解错卷），被选中的条目改写为应用当前坐标（VolumeSpec/HostPath/ContainerPath），未选条目保留原值仅被过滤。校验通过后逐对创建 `VolumeArchive`（`Source=upload`、`Status=uploaded`、SHA256 取服务端计算值）并签发一次性下载 token，受理后返回 `archive_ids`（`archive_id` 为首个，兼容单目标调用方）。**整批原子语义沿用批量恢复核心**：全部文件经 Agent 回拉到主机 staging 并按服务端 SHA256 硬校验（无 SHA 时才回落 `tar -tf` 探测）之后才停机——任一文件拉取或校验失败整批取消、失败目标记录真实原因、其余目标记录「批次导入已取消」未做任何改动；随后一次停机、逐对 安全副本→清空残留→解包（含 manifest 的按 `volumes/vol_<i>` 提取、无 manifest 的整包解压）、一次（重）启动；停机后单对失败只标记该对、其余照常；结果逐对写回 `last_restore_*`，面板暂存文件与 token 无论成败在批次终态统一销毁。审计：`app_volume_upload_scan`（medium）/`app_volume_upload_restore`（high）。前端交互：多选上传控件一次选多份备份文件（accept `.tar/.tar.gz/.tgz`），点「上传并识别」后逐文件成行展示文件名、大小与识别状态标签（快照·内含 N 个卷 / 已识别 / 识别到多个候选，请选择 / 识别到 1 个弱匹配候选，请确认选择 / 未能识别，请选择目标卷）；快照行以复选框组列出 manifest 内匹配到的卷（可只勾一部分），普通行以目标卷下拉单选；仅 `manifest`/`unique` 自动预填，`ambiguous`/`none` 留空待人工选择；跨行不得重复选同一卷、每行至少一个有效目标才允许进入二次确认；二次确认在弹窗页脚就地展开（说明会停容器、覆盖卷数据、失败整批取消），点「确认恢复」才提交，确认态期间配对控件只读且任何配对变更都退回核对步骤（弹窗布局与二次确认规范见 DESIGN.md §9.17）；提交后清空识别区并按 `archive_ids` 轮询归档历史展示各自最近恢复结果。
    - **审计与互斥**：备份/恢复/删除归档均为 admin+operator 写操作并落审计——`app_volume_backup`（medium）/`app_volume_restore`（high）/`app_volume_backup_delete`（high）；归档列表与下载是只读、免审计。
    - **与快照备份统一调度**：应用数据卷备份不再只是详情页的手动动作，快照备份模块新增一等任务类型 `app_volume`（`snapshots.KindAppVolume`）：任务定义新增 `Job.AppID` 绑定应用，`HostID` 由应用推导（创建时不要求用户选主机）。职责边界——快照模块持有任务定义、定时调度（复用 `cron.go` 每分钟捡拾）、保留份数、统一归档历史；应用引擎持有执行语义（声明卷白名单、S3-only、SHA 校验、停机恢复）。两者经 `snapshots.AppVolumeHost` 接口解耦（`apps` 已 import `snapshots`，反向 import 会成环）：接口声明在 `snapshots`，由 `apps.Engine` 实现，`main.go` 中 `snapshotEngine.SetAppVolumeHost(appEngine)` 注入；恢复预检 `CheckAppVolumeRestore(appID)` 不做任何操作、只报告「为什么现在不能恢复」，可重试冲突返回 `snapshots.ErrVolumeRestore{Busy,Deploying,Offline}` 哨兵错误供 HTTP 层映射 409/503。同一份 `VolumeArchive` 记录同时出现在应用详情「数据卷备份」与快照任务「历史归档」：定时/手动任务产生的归档可在详情页下载/恢复，详情页手动备份的归档也出现在对应任务历史；快照归档响应为 app_volume 携带派生的 `storage_target_name`/`status`/`error`/`note`/`last_restore_*`。保留策略按「应用 + 卷规格」共享，任务保留份数经 `runBackupAppVolumesWith(..., keep)` 传入（缺省 `volumeRetention`=5，失败记录不占配额）。**保留策略只归定时任务（手动备份永不裁剪）**：一次手动备份是一次刻意的安全副本，绝不能顺手删掉旧归档——尤其不能把定时任务刻意保留的滚动窗口裁短。引擎经 `effectiveVolumeKeep` 解析 keep：`noPruneVolumes`（-1）哨兵表示本次运行后不裁剪，其余非正值回落默认 `volumeRetention`=5，正值按任务窗口裁剪（失败记录不占配额）；手动备份的 `retention` 缺省/0 映射为不裁剪（面板手动备份即此形态，界面上不再有份数输入），显式传正数（1~100，上限与 `volumeArchiveMetaCap` 对齐）才裁剪，快照任务按任务配置（默认 7）传入。因此裁剪上限完全由任务配置决定，「谁后跑谁定上限」的歧义不复存在；仅手动备份的应用归档自然累积，可在归档表逐条删除或交给任务管理保留窗口。任务 PUT 更新为**部分更新**（`updateJobReq` 全字段 `*T` 指针，与应用更新接口同款契约）：未提交的键保持原值，显式 `""`/`0`/`false` 才写入（`cron` 空串=仅手动、`db_name` 空串=全部库）；`target`/`storage_target` 以合并后的有效值过 `resolveAppVolumeJob` 白名单校验，不再因省略而清空或误报 400（前端契约 `Partial<CreateJobReq>` 与此一致）。创建/更新任务时 `resolveAppVolumeJob` 实时校验：应用存在、非 Windows、目标卷逐条在当前应用挂载清单内；单容器取 `Application.Volumes`，`raw_compose` 与 `git+compose` 复用 `DiscoverAppVolumes`（在线发现优先、静态解析兜底），与应用详情卷列表同源；发现失败透传真实原因，不误报无挂载卷；存储目标须为存在的 S3 目标（明确拒绝 `local`，仅 `default` 或具体 S3）；运行时 `RunAppVolumeBackup` 按同一来源重新解析应用与挂载清单，指定子集逐项校验，再交统一快照引擎执行；卷被移除或应用已消失则本轮任务失败并写 `LastError`。**目标卷多选与全选（`Job.Target` 语义）**：`target` 取 `ALL`（`snapshots.AppVolumeTargetAll`，整应用全部挂载卷——运行时按当时的挂载清单解析，任务创建后新增的卷自动纳入备份）或逗号拼接的卷规格清单（裸单规格为历史形态、两者同语义）；`snapshots.ParseAppVolumeSpecList` 解析（大小写不敏感识别 ALL、空白与重复条目丢弃），创建与部分更新在落库前经 `NormalizeAppVolumeTarget` 归一化，白名单逐条校验、清单解析为空即 400「必须选择挂载卷」；任务历史 `ListAppVolumeArchives` 按**选择集合精确匹配**过滤——`ALL` 匹配恰好覆盖当前挂载清单的快照（Compose 同样走卷发现，不读取空的 `Application.Volumes`；多个服务共用同一卷规格按集合去重比较）、多选清单匹配恰好该子集的快照（不看归档记录上的 `ALL` 多卷标签、以 `Volumes` 条目清单为准；无条目的普通上传记录回落单规格标签匹配，保持既有可见性），各任务只看到自己口径的归档，声明集变更后旧口径归档自然移出该任务历史（应用详情页仍全量可见）。**purge 删除应用即连带清理任务**：`apps.Engine.PurgeVolumeArchives` 先调 `snapshots.Store.DeleteJobsByApp`（按 `Kind==app_volume && AppID` 精确匹配、原子重写 `snapshots.json`、返回删除条数记 info 日志）再清归档，避免 cron 每分钟对着已消失的应用反复失败并追加失败记录（`dir`/`volume`/`database` 任务即使带 `AppID` 也绝不受影响，测试 `snapshots/store_test.go` 锁住）；`apps` 对快照的反向依赖同样走窄接口 `apps.SnapshotJobStore` + `SetSnapshotJobStore`，在 `main.go` 装配。快照历史里的恢复/删除委托 `RestoreAppVolumeByID`/`DeleteAppVolumeByID`（与应用级 `RestoreAppVolume`/`DeleteAppVolumeArchive` 区分命名），恢复语义与详情页一致（停机→校验 SHA256→安全副本→解压→重启）；`running` 归档禁止删除（409）、非 `success` 禁止恢复（400）。前端「新建备份任务」选择「应用数据卷」后展示应用下拉 + **挂载卷多选**（「全部挂载卷」勾选项；仅列出已声明挂载卷的非 Compose 应用，勾选全部或选中全部选项时提交归一为 `ALL`），存储位置只列 S3 目标（无默认目标时警示并引导去「S3 异地存储配置」）；任务表「目标对象」展示应用名 + 目标卷（`全部挂载卷` / `N 个挂载卷` / 单卷规格，悬停可见原始清单），归档弹窗展示状态/最近恢复/错误并按状态禁用恢复/删除；应用详情页「数据卷备份」新增「备份任务」区块：本应用的 app_volume 任务在详情页直接新建/编辑/删除/立即执行/开关启用，任务弹窗的「目标卷」为同一套多选 + 全部勾选（新建计划默认勾选全部挂载卷），复用快照模块的备份任务接口（见 API.md「快照备份」）（任务定义与调度仍归快照模块，执行与归档仍走应用引擎；任务列表前端按 `app_id` 过滤，不新增接口）；快照页任务表新增「按应用聚合」视图（app_volume 按应用分组折叠，其他种类平铺，默认聚合视图，可切回平铺）。备份日志 = 归档表（每次运行一条，含状态/错误）+ 任务行的最近执行/上次错误（逐行 tar/上传输出服务端不落盘，不在日志范围内）。
  - **服务迁移（应用跨主机迁移）**：把一个已部署的应用从当前主机整体搬到另一台主机，可选携带声明的挂载卷数据，并同步重定向反代与组网转发；实施落在 `server/internal/apps/migrate.go`（引擎）与 `handlers_app.go`（HTTP 面）。四条硬约束：
    - **契约**：迁移接口（见 API.md「应用中心」）（写组 + 审计 `app_migrate`/high）受理 `MigrateAppReq{target_host_id, migrate_volumes, clean_source}`，**同步校验后 202 返回 `Deployment`**（`trigger="migrate"`），进度与日志沿用部署历史轮询（前端迁移成功后自动切到「部署历史」页签）；迁移预检接口（见 API.md「应用中心」）（读组、免审计、只读）返回 `MigratePrecheckResp{target_host_id, agent_online, docker_running, volume_count, s3_ready, s3_bucket, port_conflicts, warnings}`，**一切问题都只以 `warnings` 上报、不阻断**（操作员仍可决定），供弹窗选中目标主机后实时展示 Agent/Docker/S3/端口占用四张状态卡。
    - **同步前置校验**（`StartMigration`，失败即 HTTP 409、不产生排队任务）：目标主机非空且不等于当前主机；目标 Agent 在线；目标**非 Windows**（迁移管线是 POSIX `tar`/`set -e` 语义，与反代绑定同款前置拒绝）；应用无在途部署（`IsRunning`）与卷操作（`VolumeBusy`）；`migrate_volumes=true` 且应用有卷时必须已配置默认 S3 目标（否则 409「数据卷迁移需要 S3 存储目标」），并**同步抢占卷槽**（`acquireVolumeSlot`，协程 `defer` 释放）——迁移与备份/恢复共用同一把按应用的互斥。**新增**：源主机 Agent 在线校验（离线 409「源主机 Agent 不在线」）与源非 Windows 校验（409）；此前从未部署过的应用若源离线也无法再受理迁移，属行为收紧。
    - **六阶段执行与自动回滚**（`runMigration`）：① 源容器先停（迁移期不写入，保证 tar 快照一致）；② 逐卷 `tar.gz` → 预签名 PUT 直传 S3 → 目标主机预签名 GET 下载 → **SHA256 逐卷比对** → 解压到目标（bind mount 直接 tar 宿主路径，具名卷先 `docker volume inspect` 解析挂载点，与 §3.7 卷归档同一套脚本契约；暂存文件与 S3 中转对象在每卷结束或失败时立即清理）；③ 落库切换 `HostID` 并 `SyncProxyForHost`（local 模式在目标主机 `ensureProxyNginx` + 推证书/vhost + reload 并清理源主机旧 vhost；gateway 模式向网关重新推上游）与 `syncMeshForwarder`（socat 中继改指目标主机 Mesh IP/直连 IP）。**绑定切换可观测**：主机绑定统一经 `persistMigrationHost`——写库后重读确认实际绑定并同步 `app_volume` 快照任务的 `HostID`（`UpdateAppVolumeJobHost`），任一步失败即 fail + rollback；回滚同样重读存储，仅当确认绑定已回到源主机（`bindingRestored`）才把反代与组网转发指回源主机，否则保留现状并将原因计入回滚问题清单；④ 按四种 `source_type` 在目标主机完整构建 + 拉起 + 健康探活（**`compose up` 前预置外部网络**：解析 Compose 文件 `networks.<键>.external: true`（含 `external: {name: …}` 旧写法的真实名与 `name:` 覆盖名）得到实际 Docker 网络名，逐個 `docker network inspect` 缺失即 `docker network create`（幂等、并发创建视为成功、Docker 不可达 fail-closed）；`raw_compose` 用记录里的编排内容解析，git+compose 在读回仓库内的 compose 文件后解析（读失败只 WARN、交由 `compose up` 报真实原因），部署与迁移两条路径共用同一实现——从 Dokploy 等外部编排纳管/迁移来的栈常声明 `dokploy-network` 这类只存在于原宿主机的外部网络，不预置则 `compose up` 必报「network X declared as external, but could not be found」并整单回滚）；⑤ 可选清理源主机容器（**bind mount 宿主目录严格保留**，绝不删除）；⑥ `finishDeploySuccess` 收尾。**任一步失败均调用 `rollback`**：恢复 `HostID=oldHostID`、反代与组网转发指回源主机、源容器重新 `start`（Compose 则 `compose up -d`）、清理目标主机残留容器——服务绝不会停在半迁移状态；日志全程写入 `build_log` 并以 `[ROLLBACK]` 标记回滚过程。**失败语义收紧**：阶段 3 反代/组网同步失败改为 fail + rollback（此前仅 WARN 继续并打「迁移完成」，域名会指向已停的源容器，违反本节「任一步失败均回滚」）；阶段 1 停源失败（transport 错误或非零退出码）同样 fail + rollback；阶段 2 全部失败点（卷目录解析、tar、预签 PUT/GET、上传/下载、SHA 校验、解压）统一 fail + rollback；阶段 3 前取消改为先回滚再置取消（此前只置取消不回滚）；Compose 迁移探活改为仅 `HealthcheckURL` 非空时做 HTTP 探活，无 URL 不探活（此前无 URL 时必败回滚）；回滚卷清理改为仅删本 run 解压的文件清单（解析 `tar -tzf` 成员，跳过目录/`..`/绝对路径，绝不清整个目标目录、不删具名卷；解压本身仍是 overlay，备份后新增文件在回滚后仍保留——与「恢复覆盖归档时间点之后所有数据」的表述仍有偏差，文档待二选一澄清）；回滚失败时记录 Error 追加「回滚未完成，需人工检查源主机容器与反代状态」后缀并记 server Error 日志（告警中心/webhook 未接线，属已知缺口）；阶段边界存活检查：开局、阶段 3/4/5 之前查应用存活，已删则尽力清目标残留并 fail；Stage 5 git-compose 清理改为 `compose down`（原 `docker rm -f <container> <container>-next` 对 `<project>-<service>-1` 容器名无效，源栈会继续运行）。**第二批收紧**：阶段 3 之后取消同样走取消回滚（阶段 3 失败分支、阶段 3 成功后、阶段 4 入口见终态时各补一次 `cancelled()` 检查；此前阶段 3 内 HostID 已切、反代/组网已指目标、源容器已停，取消落在此窗口会静默中断服务）；迁移管线全部 compose 命令统一带 `-p watchman-<appID>`（回滚清理、阶段 5 源清理、abortIfGone 清理、阶段 1 停源、回滚重启——此前 bare 命令命中目录派生项目名为空操作，目标/源栈双活残留）；阶段 1 状态探测 exec 失败 fail-closed（此前静默跳过停源，随后 tar 可能拍到在线写入的卷）；阶段 1 探测按类型分流——探测脚本统一输出 `STATE|KIND|TARGET` 三字段（`RUNNING|container|<容器>` / `RUNNING|compose|<项目>` / `MISSING||`），单容器候选取 `ContainerName` 与 `AdoptContainer`（均空才用 `watchman-app-<id>`）并以 `watchman.app=<id>` label 兜底，Compose 项目候选取 `watchman-<id>` 与 `AdoptComposeProject` 且先按 `com.docker.compose.project` label 判定，该项目探测对单容器类型同样作为最后兜底（记录被归为单容器、实际由 Compose 驱动、容器又无 `watchman.app` label 时，只有项目 label 能定位）；**按真实容器定位**——记录里的 `ContainerName` 只是创建时派生的默认名，纳管容器保留原名、compose 里写了显式 `container_name`、手工改名时都会不一致，只信记录名会得到 `No such object` 并整单失败；明确的 `No such object` 或无匹配容器视为 MISSING（容器或栈已被手工删除、或从未在该主机部署），跳过停源继续迁移（此时没有写入方需要静默，卷数据仍值得搬），只有 Docker 不可达等无法判定的探测才 fail-closed（探测首步 `docker version` 失败即非零退出，避免把「Docker 挂了」误判成「没在跑」）；停源、回滚重启与阶段 5 清理一律按探测到的 kind/target 操作，Compose 走 `cd <workDir> && docker compose -f <file> -p <project>`（此前只特判 `raw_compose`，git compose 按单容器名停/启必然 No such object）；阶段 2 源 SHA 为空即 fail（此前跳过校验）；回滚卷清理看退出码（`set -e` 脚本中途 abort 不再静默通过）；abortIfGone 对 Compose 应用改用带 `-p` 的 compose down 并尽力清理本 run 已解压的卷文件；迁移开局 Building 写走终态守卫；已删应用部署路径的 compose down 失败不再静默，失败信息进记录 Error 与构建日志。
    - **边界**：Compose 来源的应用卷在编排 YAML 内声明、记录不持有，卷迁移无意义（前端对 Compose 关闭该开关并说明）；预检额外提示两类拓扑冲突——组网转发入口主机恰为目标主机（迁移后入口不再可行）、网关模式网关主机恰为目标主机（上游会指向自身）；`clean_source` 不勾选时源容器保持停止状态作为冷备，可再迁回。
    - **删除互斥**：`deleteApp` 在 purge 前查 `IsRunning`（在途部署/迁移）与 `VolumeBusy`（卷备份/恢复），命中即 409；此前删除是全包唯一不查在途状态的写入口，删除后在途部署 swap 上线孤儿容器（迁移中途删除同根因，另由阶段边界存活检查兜底；检查与删库之间仍有微小 TOCTOU 窗口，无法 100% 消除）。purge 第 2 步追加 `-next`（含 dep 后缀新命名）与 `-prev` 清理；purge 全程持卷槽（入口抢占、defer 释放），卷操作在 purge 期间无法新起；**检查与 purge 之间新起的卷操作**：purge 抢槽失败返回哨兵错误、`deleteApp` 映射为 409（与前置 `VolumeBusy` 检查同码），其余 purge 失败仍 503。
  - 实现备注：`deploySingleContainer` 的起新容器命令只清理残留的 `-next` 容器（`docker rm -f <name>-next`），旧版本容器在 swap 前全程运行、失败时原样保留——此前曾误删旧容器（`rm -f` 目标写成了正式容器名），与"探活失败自动保留旧版本"的设计相悖，已修复。部署前预检（`preflightSingleContainer`）：先清上次失败残留的 `<容器>-next-dep_*` 孤儿容器，再按绑定地址逐端口查占用——被非本应用容器占用直接 fail 并点名占用容器；预检本身失败只记 WARN 继续部署。`docker run` 超时分支同样清理本 run 的 `-next`（超时时 Agent 侧会杀掉整棵进程树，见下条；清理兜底的是超时前已建起来的容器，晚于清理建起来的由下次预检扫除）。**exec 超时杀整棵进程树**：Agent 执行命令超时时不再只杀 shell——shell 在自有进程组里运行，超时回调杀掉整个进程组（Linux `kill(-pgid, SIGKILL)`，Windows `taskkill /F /T`），子进程（`docker run` 拉镜像的 CLI 等）一并死亡，不再留下孤儿进程；`WaitDelay` 另兜底，万一有子进程用 setsid 逃出进程组并占住输出管道，结果最多再等 5 秒也必回传。此前只杀 shell 时，孤儿 CLI 占住管道导致 Agent 迟迟不回结果，服务端等满 `timeout+30 秒` 先放弃、部署记失败，而孤儿 CLI 随后仍把容器建起来——即部署孤儿 `-next` 容器的根因。服务端 `execOnAgent` 的等待预算恒为 `timeout+30 秒`，Agent 的超时结果总先到；`docker run` 的容器本身是 daemon 侧进程，CLI 被杀时若容器已建起、仍由部署管线超时分支的 `docker rm -f <next>` 清理。**失速检测（operative 限制）**：`ExecRequest.stall_timeout_sec`（字段 6），0=关闭、>0=连续这么多秒无 stdout/stderr 输出即杀整棵进程组，error 为 `stalled: no output for <N>s`、exit -1；Agent 侧 1 秒 ticker 看门狗，命令结束即停；墙钟 `timeout_sec` 仍是外层兜底（`timeout after Xs` 文案不动）；服务端不做失速检测，Agent 是权威。部署引擎统一 stall=120 秒；卷/迁移传输类（tar/curl/sha256sum 全程静默到结束）与用户临时脚本 stall=0。**流式输出**：Agent 每 ~200ms 或满 4KB 发一个 `ExecOutput` 块（AgentMessage oneof 字段 14），同时累积进最终 stdout/stderr，`ExecResult` 内容不变；服务端按 exec_id 路由进部署日志 live log，现有 2 秒轮询即实时可见，无需前端改动。**主动取消**：`ExecCancel`（ServerMessage oneof 字段 22）；部署取消或 `execOnAgent` 服务端等待超时时经 hub.Send 发 ExecCancel，Agent 杀整棵进程组、回 `ExecResult`（error `cancelled`）。旧 resp handler 只认 ExecResult，chunk 到达时继续等、不注销（此前只取 `GetExecResult()` 的 handler 会在首个 chunk 到达时误判断开）。`image`/`template` 非升级部署先 `docker image inspect || docker pull`（1800 秒），镜像已缓存则跳过拉取；长步骤墙钟预算放宽：docker build 900→1800 秒、拉镜像 300→1800 秒、`docker run` 120→600 秒（部署与迁移两处），短步骤不动，router.go 的 dockerOpTimeout 与前端超时不动。**先停旧容器（stop-first）**：带宿主端口的单容器应用重新部署时，旧容器运行时新容器绑不上同一端口、滚动替换无从谈起——预检发现端口被本应用当前运行容器占用时不再 fail，而是先 `docker stop -t 30` 停旧容器（短暂停机，数据库有 30 秒优雅关停），再起新容器、探活、swap（swap 脚本原样把已停的旧容器改名 -prev）；停旧容器失败（容器仍在运行）则直接 fail、旧版本继续服务。停旧容器之后、swap 完成之前任何失败（起新容器失败、探活失败、用户取消）都尽力 `docker start` 重启旧容器，失败文案如实说明旧容器是否已恢复、未恢复时提示手动启动；**swap 失败现在回滚**（`rollbackSwap`：先同步删 -next——它占着宿主端口，否则 `docker start` 旧容器必因端口冲突失败——再按状态恢复旧容器：live 名存在但停了→start，live 名没了但 -prev 在→改名回来再 start，live 在且运行→no-op）；**取消路径先删 -next 再重启旧容器**（原顺序先 restart 后清理，带端口应用上 restart 必然失败）；探活失败与起容器失败分支同样先同步删 -next 再 restart（异步删时 restart 必因端口被占而失败，应用会被留在停机状态；同步删在 Agent 无流时立即返回，不会卡住引擎槽位）。`removeContainer` 在 Agent 无流时立即返回，不再白等 30 秒。
  - 实现备注（发布流程 review）：git 拉取脚本必须 `set -e`——此前 `fetch` 失败会落到 `checkout --force` 用本地旧代码继续部署并上报成功；Git token 只持久化在 server 端 vault，下发时经 `git -c http.extraHeader="Authorization: Basic <base64(git:token)>"` 随单次 clone/fetch 使用，不再 `remote set-url` 写进 agent 的 `.git/config`（自动发布每次从 vault 现取，不受影响）；下发到 agent 的命令里所有用户输入变量必须 shell 转义（环境变量值曾因空格打散 `docker run` 参数）；swap 脚本 `set -e`，`docker rename` 失败不得被末尾 `docker inspect` 的退出码掩盖；镜像清理只针对 `watchman-app-*` 自建镜像、按创建时间保留最新 5 个（此前 `docker images repo:tag` 只匹配单个 tag 导致从不清，且 `head -n 6 | tail -n +6` 语义错误）；store 的 `GetApp/ListApps/FindAppByWebhookToken` 返回深拷贝——部署协程 `ResolveTemplate` 原地写 EnvVars map 时 HTTP 层正 marshal 同一对象，曾有 crash 风险；反代域名做严格 hostname 校验并检查跨应用重复绑定；网关模式上游按「组网（双方都在组网内 → 100.x）→ 直连（应用主机公网 IP → 内网 IP）」顺序解析，绝不回退 `127.0.0.1`（会指向网关自身造成流量黑洞），两条路径都拿不到才报错要求手动填 Upstream（早期版本在拿不到 Mesh IP 时直接报错，现改为直连兜底）；`raw_compose` 每次部署快照 compose 内容到部署记录，回滚时恢复快照（此前"回滚"实际重部署了当前内容）；healer 跳过有部署在途的应用。
- **已安装管理**：应用列表/详情支持重启、停止、启动、查看日志、删除（`watchman.app` 标签标记容器归属）。**Compose 整栈操作**：`stop` / `start` / `restart` 对 `raw_compose` 与 git+compose 应用按 `docker compose -f <compose 文件> -p watchman-<id> <op>` 整栈执行，位置解析复用部署同款 `gitComposeLocation`——Monorepo 带 `build_context` 时必须 `cd` 到子目录，否则 compose 文件找不到、或相对 `build` / `env_file` / volume 路径按仓库根解析；命令失败（文件漂移、解析失败）按 `com.docker.compose.project` label 回退 `docker stop/start/restart $CIDS`，两路都失败时 `ok=false` 且把两段 stderr 一并回传（此前回退失败会丢掉真正原因）。`restart` 对应 `docker compose restart`，只重启正在运行的服务，已停止的服务需要 `start` 拉起。「已部署」判据是 `CurrentCommit`（`finishDeploySuccess` 写 `compose`）：`ContainerName` 创建时就被派生填充，不能用它判断是否部署过。**Compose 状态聚合**：`GET /apps/:id/status` 按项目 label 取容器并聚合——全运行 `running`、部分运行 `degraded`、全退出 `exited`、无容器 `missing`（`current_commit` 为空时映射 `undeployed`），`compose run` 的一次性容器（`com.docker.compose.oneoff=True`）不计入（否则整栈永远显示 `degraded`）；`started_at` 取运行中容器里最早的 StartedAt。Compose 应用仅支持 Linux 主机：Windows 主机 status 返回 `unknown` + `unsupported`，启停直接 400（探针与回退都是 POSIX 脚本，Windows Agent 走 PowerShell 必然失效）。**状态查询与批量快照**：单台 `GET /apps/:id/status` 与列表批量 `GET /apps-status` 共用同一 `appStatusOf`，字段完全一致；批量接口并发上限 8 台一次返回全部（应用中心列表 15 秒轮询只发一次请求，在途未回时跳过本轮、页面隐藏时不轮询）。单容器的状态探测按主机 shell 分支：POSIX 用 `docker inspect ... || echo missing`，Windows 用 PowerShell 语法（`2>$null` + 显式 `exit 0`，否则 `$LASTEXITCODE` 非零会被当成执行失败）；输出按行取 docker 自报的状态值，且只接受 `created/running/restarting/removing/paused/exited/dead/missing/undeployed` 白名单，其它文本（探测脚本报错、shell 噪声）一律回 `unknown`，不写进状态列。前端状态文案统一走 `web/src/utils/appState.ts`（`degraded`/`missing` 等不得以英文直出；首部署失败在服务端口径里与「从未部署」同形——无容器且 `current_commit` 为空，详情页据最新部署记录在本地派生 `deploy_failed`「部署失败」并把主按钮改成「重新部署」，列表页仍按后端 `undeployed` 展示，不改接口口径），启停接口 `ok=false` 视为失败并展示 stderr（此前只按 HTTP 状态判断，失败也会弹「已停止」）。**运行日志页签**（详情页「部署历史」之后）：单容器应用直接显示该容器，多容器 Compose 应用按服务切换查看——容器清单取主机 Docker 页同款 `docker ps`，按 `watchman.app=<appID>` 或 `com.docker.compose.project=watchman-<appID>` 标签过滤（组网中继容器 `watchman-fwd-<id>` 两者皆无、天然排除；滚动替换期 `-next`/`-prev` 与正式容器并存时同列，运行中优先）；日志走现有的容器日志接口（见 API.md「Docker」）（Agent 侧 `docker logs`，`args_json` 支持 `tail` 1~10000 默认 200、`since` 全部/`1h`/`6h`/`24h`/`168h`、`timestamps`，非法值 fail-closed，老 Agent 忽略参数恒返回 200 行、新面板自然降级）；页签内提供搜索实时过滤、仅错误开关、错误行红 / 警告行黄 / 时间戳弱化、自动跟随（向上滚动暂停、回到底部恢复）与每 2 秒自动刷新（与部署日志同节奏，失败保留旧内容），另有复制全部与下载 `.log`；查看日志是只读、不记审计，但仅 admin/operator 可用，viewer 角色页签内明示无权而非静默空白；拉取带请求序号、旧响应到达时丢弃（快速切换容器不串日志），搜索与仅错误筛选只改变呈现行、不触发自动跟随，容器不存在时中文提示并引导刷新容器列表。**容器终端入口**（概览页右上角「终端」按钮，仅 admin/operator 可见）：弹窗复用 Docker 页的 TerminalPane 模式，`docker exec -it <容器> /bin/sh` 进应用容器；单容器直接进，多容器 Compose 应用先在弹窗内选择容器再连接，切换容器即重连新会话，旁有刷新按钮重拉清单；容器清单与运行日志页签同款取数（`docker ps` 按 `watchman.app=<appID>` 或 `com.docker.compose.project=watchman-<appID>` 标签过滤，含 `container_name` 兜底），无运行中容器时按钮禁用；点开时刷新一次清单。页签使用 `display-directive="show:lazy"` 保住选中容器、筛选与滚动位置（§8.4）；2 秒轮询带 in-flight 去重，页签停用、应用切换或容器清单失效时统一递增请求序号作废在途响应；日志框是页签内唯一滚动源（DESIGN.md §9.7）；下载文件名后缀为 `.log`。
- **可扩展**：模板定义为服务端声明式配置（`server/internal/apps/templates.go` 的 `Catalog`），支持自定义接入新模板。

### 3.8 推送命令（批量执行）

- **批量选择主机**：在主机列表勾选目标主机。
- **多 Shell 类型**：Linux Bash、Linux sh、Windows CMD、Windows PowerShell。
- **命令编辑 / 常用命令**：支持编辑命令，或从「自定义常用命令」库中选取。
- **执行与结果**：一键开始推送，按主机展示执行结果输出。
- **预算与去重**：`POST /hosts/batch-exec` 对 `host_ids` 先去重（空列表 400），整批共享一个截止时间 `timeout_sec + 30s`（与单台执行同一余量，缺省 120s、上限 900s），不会因某台主机沉默就逐台重等；截止后仍无回执的主机补一行 `error=timeout`，并清掉其 `exec_id` 的响应回调，迟到回执不再占着 hub。浏览器侧请求超时同步放宽为 `max(timeout_sec + 30, 150)` 秒，下限要盖住服务端缺省 120s 窗口 + 30s 余量，否则调用方省略 `timeout_sec` 时页面会先于服务端中断；结果表耗时列对超时/离线行显示「—」而不是 `0 ms`。
- **脚本支持**：支持下发脚本（不仅是单行命令）。
- **Windows 输出编码归一**：Windows 主机的 shell 按控制台代码页（简体中文即 GBK/CP936）产出字节，面板按 UTF-8 渲染，此前中文输出在结果里全是 `����λ��` 乱码。Agent 在 stdout/stderr 的写入路径上做一次编码嗅探（`agent/internal/exec/decode.go`）：纯 ASCII 原样放行；首个非 ASCII 分片若是合法 UTF-8（含被写入边界截断的多字节字符）按 UTF-8 透传，否则按 GBK 解码为 UTF-8；跨写入被切开的多字节序列由解码器缓冲续接，流结束时由 `decodeTail` 补发。归一后的字节同时进入实时分片（`ExecOutput`）与最终 `ExecResult`，所以实时输出和结果表都不再乱码；解码仅在 Windows 上启用，Linux 侧保持原样（其工具本就输出 UTF-8）。嗅探是启发式的：英文系统代码页（CP1252/CP437）的非 UTF-8 字节仍会落到 GBK 解码路径，显示为近似字符而非乱码方框——本系统面向中文环境，未做代码页探测。**脚本模式的 shell 启动方式**：Windows 上的脚本（`IsScript=true`）必须以 `powershell -NoLogo -NoProfile -NonInteractive -Command -` 的 stdin 管道模式启动（`pwsh`/绝对路径同样识别）。裸 `powershell` 接 stdin 会进入交互模式：启动 banner、`PS C:\>` 提示符和逐条命令回显全落进 stdout，被面板当成命令输出（曾导致应用状态列显示 PowerShell 版权 banner）。Linux 侧 `bash`/`sh` 本身读 stdin，不受影响。

### 3.9 自动组网 / 内网穿透

- **动态组网**：将不同内网的主机组到一个虚拟内网，使家中的电脑与办公室的服务器等能互联互通。
- **操作简单**：选择主机加入组网即可，尽量零配置。
- **跨区域组网**：打通处于不同内网的主机之间连通关系。

### 3.10 安全扫描

- **安全基线扫描**：对服务器进行安全基线检查。
- **入侵痕迹排查**：扫描主机上的入侵痕迹。
- **漏洞扫描**：对服务器进行漏洞扫描（对标原产品「百川漏扫」联动能力）。
- **扫描报告**：展示扫描结果，可查看与导出。

### 3.11 监控告警

- **内置监控项**：默认提供「主机上线」「主机离线」告警。
- **月流量超额预警（内置，非规则）**：基于每台主机在「财务与规格」中配置的「流量限制 (GB)」与「月流量计算类型」（双向/仅上行/仅下行）自动判定：达到 80% 触发警告、达到 100% 触发严重告警（触发 ID 为 `builtin-traffic-80` / `builtin-traffic-100`），回落后自动标记解决。**不存在也不允许再创建 `traffic_high` 类型的告警规则**——流量配额是主机属性而非全局规则，告警中心的规则类型选项中已移除该项。未配置流量限制的主机不产生流量告警。
  - 实现备注（流量计量重写）：Agent 按**网卡逐个**跟踪内核累计计数器的增量并落盘（`agent/internal/metrics/traffic.go`），**回环网卡（lo / Windows Loopback）不计入**；只计连续两次采样之间观测到的增量，**累计值本身永不直接计入**——主机重启（boot time 变化）与单网卡计数器回落时均只重建基线、本次采样计 0，杜绝误判重启把整机累计流量一次性计入当月；网卡消失（docker 网络删建、VPN 启停等）只丢弃其基线、**不再把剩余网卡的累计总量误作增量**（旧逻辑的幽灵流量 bug）。默认只统计承载默认路由的网卡（外网网卡），docker/tailscale 等虚拟网卡不再与其底层网卡重复计数同一报文；路由表读不到时回落全部非回环网卡，Agent 启动参数 `-traffic-ifaces=eth0` 可显式限定统计网卡。
  - **流量重置日**由面板「财务与规格」统一下发：`RegisterResponse.traffic_reset_day`（proto field 7）在每次 Agent（重）连时推送，Agent 经 `SetResetDay` 热应用并持久化，**面板保存后同时经 `ServerMessage.config_update`（field 20，`ConfigUpdate.traffic_reset_day`）对在线 Agent 即时下发**（`Registry.PushRuntimeConfig`，离线 Agent 下次重连兜底，见 §3.2 兼容说明）；取值范围统一为 1~28（server 侧 `SetAgentBilling` 同步钳制，前端输入框 `max=28`）。
  - **月流量手动校正**：统计出错（如幻影累计）时，admin 在主机详情「资源监控」页「本月流量」卡片点「校正」，输入正确的下行/上行 GB（与卡片同一口径），面板经月流量校正接口（见 API.md「主机」）下发 `ServerMessage.traffic_correct`（field 23，`TrafficCorrect`），Agent 经 `SetTrafficCorrection` 把 MonthRx/MonthTx 设为该值并落盘，之后只加新产生的增量。Agent 必须在线（离线返回 503，不谎报成功）；旧版 Agent 不认识该字段会静默忽略，校正按钮须等 Agent 升级后才生效。
  - **单位**：配额换算与展示按 §3.2 单位口径（1 GB = 1024³ B）。
- **到期续费提醒（内置，非规则）**：主机在「财务与规格」中配置了「到期时间」后，按 **30 天（`warning`）→ 7 天（`warning`）→ ≤1 天/逾期（`critical`）** 三档阶梯自动发起续费提醒（触发 ID `builtin-expiry-remind`，场景 `host.expiry_remind`，升档时自动收敛上一档未解决事件）；当主机勾选了「自动续费（`auto_renewal=true`）」时跳过 30 天与 7 天常规提醒，仅在 ≤1 天且到期日尚未刷新时发一次 `critical` 兜底提醒；续费（到期时间推后至 30 天以外）后提醒自动解除。
- **Agent 重定向失败提醒（内置，非规则）**：当主机存在未解决的重定向失败目标（`RedirectFailedTarget != ""`）时自动发出 `host.redirect_failed`（`warning`），恢复后自动收敛。
- **三网网络质量告警（规则）**：告警规则新增 `probe_latency_high`（TCP 探测延迟 > 阈值 ms）与 `probe_loss_high`（TCP 探测丢包率 > 阈值 %），支持通过 `metric` 指定运营商（空 = 全部 / `telecom` / `unicom` / `mobile`）及 `duration` 持续窗口防抖，属于 `network` 分类（`network.probe_alert`）。
- **证书到期提醒（内置，非规则）**：不会自动续期的证书（手动 DNS-01 两阶段签发的、手动上传的）在到期阈值内自动发起一次到期提醒（触发 ID `builtin-cert-expiry`，警告级别，走告警中心与 webhook 通知，告警可跳转证书中心）；提前天数可在「证书中心 → 证书时间设置」中配置（`certs.expiry_reminder_days`，默认 30 天，1~90）；阈值与自动续期缩放一致（`min(配置天数, 有效期/3)`）；证书被续期/替换（到期时间推后）或删除后提醒自动解除，逾期未处理保持提醒且不重复触发。手动 DNS-01 签发的证书不自动续期（续期走自动验证通道，与管理员选择手动的原因相悖）。
- **全域业务事件接入与场景订阅**：消息中心通过统一事件发布总线（`Monitor.Emit` + 冷却/状态去重）覆盖 7 大业务分类（`host` 主机、`network` 网络、`app` 应用、`cert` 证书、`security` 安全、`backup` 备份、`system` 系统），接入应用部署失败/自动部署/容器自愈、ACME 自动续期与后台签发结果、连续登录失败（10 分钟 ≥5 次，15 分钟冷却）、高危命令黑名单拦截、安全扫描高危发现、定时控制端备份/恢复/定时快照结果、控制端新版本发布（按版本号去重）与 Agent 升级失败。采用低噪默认策略（异常/失败默认开启站内+Webhook，常规成功类通知作为可选 `info` 订阅默认关闭），支持在「通知订阅」页签按场景独立开关站内记录与 Webhook 推送，Webhook 同时支持最低推送级别（`min_severity`）过滤。
- **自定义监控项**：可添加监控参数并设置告警条件。
- **消息通知**：支持配置告警 Webhook 通知（钉钉 / 企业微信 / 飞书 / 通用 JSON）。
- **秒级感知**：主机状态变化及时告警。

### 3.12 系统设置

> **设置中心架构与工程实现**：
> 1. **统一存储与作用域**：所有设置项统一持久化于 `server/internal/settings`（`settings.json`，支持 system/user 双作用域、点分命名空间、类型与注册表校验），前端经 `stores/settings` 统一读写。`appearance.theme_mode` 统一由服务端落盘持久化（浏览器 localStorage 仅作首屏首态加载缓存兜底）。秘密类凭证（AI Key / Git Token 等）不进统一设置，独立由专用安全存储持有。
> 2. **前端页面架构与导航**：设置中心采用左右两栏工程布局（`SettingsLayout.vue`：左侧为分组导航与快捷搜索框，右侧为主内容展示区；`views/settings/sections.ts` 集中注册各分区：key、label、icon、component、keywords 与 group）。分区切换统一走 `?s=` 查询参数（与主机详情 `?tab=` 模式对齐：URL 深链优先、非法值自动回退 general 分区，并在选中后把包含深链的完整路径回写至工作区页签）。路由保持单条 `/settings`（组件名为 `Settings`，`meta.viewName` 保持稳定），配合内层 `<KeepAlive>` 缓存，既避免了嵌套路由导致 AppShell 页面重复重建，又保证了用户在切换不同设置分区时不会丢失正在编辑的未保存表单内容；搜索支持按 label 与 keywords 联合模糊匹配，回车即可聚焦首个命中项。
> 3. **全局首选项与偏好配置**：支持配置 `navigation.default_host_tab`（进入主机详情时的默认页签，URL `?tab=` 深链优先级高于首选项；选项与 HostDetail 保持同源）、`appearance.show_tips`（功能说明提示语全局展示开关，机制见 DESIGN.md §9.11）、`files.default_path`（文件管理初始路径，空值依系统类型默认回退至 Linux `/root` 或 Windows `C:\`，服务端严格校验必须为绝对路径）。各分区对应组件（如 `GeneralPrefs.vue`、`SystemStatus.vue`、`AiConfig.vue`、`GitProviders.vue`、`InstallDeploy.vue` 等）按模块化独立解耦维护。

- **通用设置**：
  - 首选页面（进入主机管理时默认展示的模块：资源负载/系统状态/Docker/在线终端/文件管理）。
  - 开关加载页面时的功能提示语。
- **面板时区**（`server.timezone`，system 作用域，管理员在「系统设置 → 系统状态」中配置）：IANA 时区名称（如 `Asia/Shanghai`），空 = 跟随服务器系统时区。控制端进程本地时间（日志、API 时间戳、日界计算）与面板全部时间展示（告警、审计、会话、监控图表）统一按此时区渲染，所有登录用户一致；保存即时生效，无需重启。Agent 的月流量计费周期仍按各 Agent 所在主机的本地时间，不受此项影响。
- **自定义常用命令**：增删改查，用于推送命令快速选取。
- **监控告警**：见 3.11。
- **在线终端配置**：登录行为、各主机登录账号、默认账号。
- **文件管理配置**：默认管理路径。
- **动态组网**：组网管理入口。
- **分组权限**：见 3.13。

#### 控制端备份与恢复工程约定

设置中的「备份与恢复」管理控制端数据，独立于被管主机/应用卷快照。归档包含持久化业务配置、用户、主机登记、凭据、证书、录像、监控与审计；排除备份目录、下载的程序缓存、上传恢复暂存文件及原子写临时文件（`.state-*.json`、`.write-*`、`settings-*.json`，写进程中途死掉的残留，不含真实数据）。归档带格式清单、逐文件 SHA256 与控制端真实构建版本；创建与恢复统一限制数据总量 64 GB、条目数 200000，压缩归档上限 65 GB，HTTP 上传按相同上限另留 multipart 开销，禁止导出超出自身恢复能力的归档。

- **恢复先暂存，启动前应用**：HTTP 恢复只校验归档并在备份目录暂存，返回待重启状态，不覆盖运行中的数据；管理员经既有受控重启入口广播维护通知后重启。控制端在初始化任何业务存储、启动后台任务和接收 Agent 前处理待恢复事务。恢复采用覆盖合并语义，未包含的现有文件保留；应用前生成安全备份，逐文件替换有持久化回滚日志，任一步失败自动回滚，异常退出后的下次启动先回滚未完成事务；回滚失败时禁止启动服务。待恢复任务可取消，任务阶段和终态可查询，严禁把“待应用”呈现为“已恢复”。
- **校验与隔离**：现有归档恢复核对记录的压缩包 SHA256；上传归档完整读取 gzip 尾部、验证 tar、清单文件集与逐文件哈希，再验证 JSON 配置和凭据解密；恢复时跳过归档内的原子写临时文件（含清单核对），不因此拒绝整个归档。拒绝路径穿越、符号链接、重复条目、备份目录覆盖与特殊文件。备份、恢复与删除操作串行，异步入口在忙时返回 409；临时文件独占创建，索引采用临时文件原子替换。
- **跨机密钥延续**：数据目录 `server-secrets.json`（0600）持有 JWT 与 Vault 根密钥，首次启动从 CLI 密钥参数初始化，参数为空时生成并持久化；存在时以此文件为准，确保重启与迁移延续同一凭据解密和 Agent 升级签名身份。该文件包含在管理员专用备份中，常规 API 永不回显。旧归档缺少密钥文件时，优先验证本机密钥；不匹配时要求提供原机器的 Vault 密钥，拒绝静默跳过凭据。迁移后使用归档内的面板域名、安全入口和账号，页面在确认前明确说明。
- **控制端定时备份**：独立策略持久化到 `control-backup-policy.json`（随归档迁移），提供每日执行时间（控制端时区）、启用开关、自动备份保留份数（1~100）及可选 S3 副本目标；复用快照模块已配置的 S3 目标，控制端直接上传。手动备份和恢复前安全备份不被自动保留策略裁剪；S3 上传失败保留本地归档并记录失败，删除/裁剪同步清理已记录的 S3 副本，删除失败保留记录供重试；归档已记录的 S3 目标此后被删除属永久状态（重试永远无法成功），删除/裁剪按尽力而为放行本地清理并在删除响应 `warning` 字段中提示（远程孤儿副本需到对象存储中手动清理），不得因此永久阻塞归档删除或保留裁剪；`Meta.Kind` 在创建归档时即随索引落库（manual/scheduled/safety），不得事后改写——中途崩溃不得把定时归档错记为豁免裁剪的安全副本。
- **接口与审计**：既有创建/恢复接口接受异步任务模式，新增备份状态查询、备份策略读写与取消待恢复任务三个接口（见 API.md「系统备份 / 恢复 / 升级」），全部管理员可用；策略保存和取消分别审计 `system_backup_policy`/medium、`system_restore_cancel`/high，现有创建、删除和恢复审计继续保留。上传恢复的 multipart 请求中 `vault_pass` 部件必须位于 `file` 部件之前（服务端流式读取、遇 file 部件即停止扫描，其后部件不再读取）。上传进度与服务端打包/校验/待重启/应用结果分开展示，实际进度不得伪造；S3 副本上传按已上传字节数约每秒刷新任务进度。

### 3.13 分组与权限

- **分组管理**：分组的新增、修改、删除。
- **分组-主机关联**：给分组关联主机；一台主机可同时属于多个分组（分组名列表存在主机记录上），分组页的加入/移出只动本分组、不影响该主机的其他分组。
- **分组-用户授权**：给分组授权用户，使用户获得该分组下主机的访问权限；主机可见性取并集——用户只要被授权了该主机的任一分组即可访问该主机。
- **分组视角**：从分组出发管理主机与用户关系。
- **用户视角**：从用户出发进行分组授权。

### 3.14 用户与认证

- **登录认证**：控制端登录（账号密码，可扩展 OAuth/SSO）。
- **多用户**：支持多用户，配合分组权限实现隔离。
- **操作审计（自研增量）**：记录谁在何时对哪台主机做了什么操作（原产品为 SaaS，自研需自保审计日志，满足「停服自担」背景下的可追溯要求）。
- **安全入口（宝塔式）**：系统设置 → 安全入口（`web/src/views/settings/SecureEntry.vue`，`sections.ts` 注册 `key: 'secure-entry'`，`adminOnly` 仅管理员可见）。开启后只能通过秘密入口地址访问/登录面板：秘密入口端点（见 API.md「安全入口」）校验通过后签发 HttpOnly cookie（`wm_secure_entry=<路径>.<HMAC>`，密钥由 JWT 签名密钥域分离派生 `server/internal/secentry`）并 302 到 `/`；之后才能看到登录页并发起登录。直接访问常规页面/API、无有效 JWT 又无入口 cookie 的请求一律 404（不暴露面板存在）。豁免：Agent 安装/注册（Agent 安装/注册等公开路径，见 API.md「安装与下载」「主机」）、应用 webhook、终端分享链接、入口自身端点。Web 控制台经 `go:embed` 打进 server 二进制（`server/web`，构建见 DESIGN.md §8.1），由 Go 直接提供静态页面——无需 nginx；安全入口启用时，guard 中间件对 `/`、`/index.html`、`/assets/*` 同样返回 404（无 cookie/JWT 时），静态页面层同样隐藏。配置键：`security.secure_entry_enabled`（bool）、`security.secure_entry_path`（6~64 位 URL 安全字符，`settings` 注册表校验）；保存设置本就 adminOnly + 审计。**忘记路径**：控制机执行 `watchman-server -reset-secure-entry -data <数据目录>`（置 false 后退出）或改 settings.json 后重启。

### 3.15 AI 能力（增强）

> 设计原则：AI 是「增强」而非「必需」。通过统一模型适配层（兼容 OpenAI 协议）接入，可接第三方（OpenAI / 兼容网关 / 国产大模型）或本地模型，模型可热切换；未配置模型时其余功能不受影响。所有 AI 调用需可审计、可关闭。

#### 3.15.1 模型接入与配置
- **统一适配层**：兼容 OpenAI Chat Completions 协议；支持配置 BaseURL / API Key / 模型名。设置页模型字段支持从当前端点主动探测可用模型列表（OpenAI 兼容 `/models`、Ollama `/api/tags`）下拉选择，也可手动输入；探测用表单当前值、未保存也可测，失败时手动输入仍可用。
- **单 provider 配置**：BaseURL / API Key / 模型名 + provider 预设（`deepseek` / `openai` / `ollama` / `custom`），可接第三方或本地模型；一次只生效一个 provider。
- **可观测**：每次调用随响应返回 CallTrace（步骤、token 用量、耗时），前端展示；不持久化。
- **开关与降级**：全局开关（`enabled`）；模型未配置或不可用时 AI 功能静默关闭，常规流程不受影响。

#### 3.15.2 智能终端助手
- **自然语言转命令**：在在线终端/推送命令中用自然语言描述意图，AI 生成对应 Shell（Bash/PowerShell/CMD）命令。
- **命令解释**：对任意命令给出中文解释与风险评估（高危命令提示）。
- **一键执行 / 编辑**：生成的命令默认进入可编辑草稿，确认后再执行，不自动盲跑。
- **上下文感知**：可携带当前主机信息（主机名、系统、发行版、架构、默认 Shell）提升生成准确度。

#### 3.15.3 智能诊断
- **异常根因分析**：当主机离线、资源告警、进程异常、端口异常时，AI 结合监控数据与系统状态给出可能原因与处置建议。
- **日志/报错解读**：把日志或报错文本作为上下文发给 AI 诊断（diagnose 接口），总结要点、定位报错、给出修复建议。
- **故障排查向导**：多轮对话式排查，AI 根据反馈建议下一步要执行的诊断命令（用户确认后下发）。

#### 3.15.4 安全扫描报告解读
- **基线 / 漏洞 / 入侵痕迹报告解读**：扫描完成后 AI 生成中文解读：风险概述、影响范围、修复优先级、修复命令/步骤。
- **可对话追问**：对报告内容多轮追问，逐步细化到「这台主机这个漏洞怎么修」。

#### 3.15.5 主机概览与运维报告
- **单机/多机巡检报告**：按需或定时生成主机健康度报告（资源、进程、登录、安全扫描），AI 撰写摘要与改进建议。

#### 3.15.6 权限与安全约束
- **数据脱敏**：仅应用创建表单快照在送模型前做脱敏（`redactFormForLLM`：环境变量值、疑似凭证的 compose 行、凭据保险库引用均遮蔽）；其他 AI 调用（诊断、对话、转命令）不做脱敏。
- **不自动高危操作**：AI 仅给建议/草稿，高危命令、删除、重启等一律需人工二次确认。
- **调用链路可追溯**：每次调用随响应返回 CallTrace（步骤、token 用量、耗时），前端展示；不持久化，诊断类调用按 §7 豁免不记操作审计。

### 3.16 按需运维隧道（kubectl port-forward 式）

> 解决「临时打开某台主机/某个应用的某端口做运维调试」场景：不要求在主机、交换机或安全组上开任何面向公网/内网的监听端口，由运维本机发起、经既有 Agent 反向回连通道中继、进程退出即关闭的按需隧道。

- **数据通路**：`运维本机 127.0.0.1:<本地端口> → watchmanctl → 控制端运维隧道端口（默认 :9443，TLS+用户 JWT）→ rpc.Coordinator 隧道腿 → 目标主机 Agent 的既有 gRPC 长连接（复用 TunnelOpen/TunnelData/TunnelClose 帧）→ 目标主机上的目标端口`。目标主机**零新开口**；无伴生容器、无安全组改动。
- **三端口物理隔离（铁律）**：
  - **面板端口**（默认 18789）：仅承载 Web 控制台与 REST 控制面（登录、查应用、取 CLI 信息），**不流任何业务字节**；
  - **Agent 回连端口**（默认 9090）：被管主机出站长连接，隧道腿帧复用其上（`ServerMessage.tunnel_open` field 17 / `tunnel_data` field 18 / `tunnel_close` field 19 与 `AgentMessage.tunnel_data` field 11 / `tunnel_close` field 12）；
  - **运维隧道数据面端口**：新启动参数 `-opgrpc`（**默认关闭**，启用时**强制 TLS**，无 `-tls-cert/-tls-key` 时拒绝明文启动），仅服务 `OperatorService`（一条 bidi 流代理一条本地 TCP 连接，首帧强制 `OperatorOpen`，回 `OperatorOpenAck{ok,error,conn_id}`，随后 `OperatorData` 双向传输/`OperatorClose` 拆除）。
- **watchmanctl CLI**（`cmd/watchmanctl`，独立二进制，随 Release 发布 linux amd64/arm64、windows amd64、darwin amd64/arm64 共 5 个形态）：
  - `watchmanctl login --server https://<面板>:18789 [--insecure]`：交互输入用户名/密码换取面板 JWT，落盘 `~/.watchmanctl.json`（写入后强制 `Chmod 0600`，已存在文件同样收紧）；`ls`/`close`/`tunnel` 对已用 `--insecure` 登录的配置在输出前打印一次明文告警；
  - `watchmanctl tunnel --app <appID> --port <端口> [--listen [ip:]port]`：应用定向模式，本地随机或指定端口转发到应用暴露端口（服务端按 `app.Ports[].Host` 白名单校验，`bind_scope=mesh` 时上游自动解析为主机组网 IP，否则 `127.0.0.1`）；
  - `watchmanctl tunnel --host <hostID或主机名> --target 127.0.0.1:<端口> [--listen ...]`：主机模式，`--target` 任意内网地址仅 admin 可用且记高危审计（防网络跳板滥用），operator 仅允许回环目标；
  - `watchmanctl ls` / `watchmanctl close <connID>` / `watchmanctl version`；
  - 每次启动隧道**实时**调隧道 client-info 接口（见 API.md「按需运维隧道」）取数据面端点（不缓存，防面板漂移；`enabled` 反映数据面监听器真实状态——`-opgrpc` 未配置证书或监听失败时服务端 fail-closed 上报未启用；`endpoint` 推导链走面板对外地址统一解析：绑定的面板域名 → 请求 Host（未绑定域名即用访问 IP），IPv6 字面量去重围括号后 `JoinHostPort` 保证 `[::1]:9443` 形态）；断流语义对齐 kubectl——不自动重连，干净退出（隧道是会话态工具），代理首帧 15 秒 ack 看门狗超时即取消整条流（per-stream ctx，防 `stream.Recv` 永久阻塞）。HTTP/2 流控窗口增大（流 4MB / 连接 16MB，两端对称），TLS 启用会话恢复（`ClientSessionCache`）。
- **Web 控制面入口**：应用详情页「端口映射」每行端口带「隧道」按钮、主机详情组网页工具区带「临时隧道」按钮，打开共享弹层（`web/src/components/tunnels/OpsTunnelModal.vue`）：展示可复制的 `watchmanctl login`（以 `window.location.origin` 为面板地址）与 `watchmanctl tunnel` 命令、5 平台 CLI 下载链接（GitHub Release 直链）、当前用户活动隧道列表及逐项关闭；数据面未启用时给出管理员开启 `-opgrpc` 的引导。
- **安全边界**：角色仅限 admin/operator（viewer 拒绝并记审计）；分组可见性按 `groups.CanAccessGroup` 实时校验；开腿鉴权**每次 open 实时重查**（不缓存）；`target_port` 强制 1~65535（应用模式白名单之前先过界值）；目标存在性对外不透露——应用不存在/主机不存在/跨分组无权访问统一回 `目标不存在或无权访问`（消除存在性预言机；鉴权顺序修正：`resolveTarget` 在应用/主机解析成功后、任何端口白名单与目标地址校验之前先做分组校验——此前跨分组应用 + 非法端口会先报白名单错误，泄露存在性）；**错误分类**：策略拒绝（角色、分组、端口白名单、并发腿数超限）→ `PermissionDenied` + `op_tunnel_deny`（ResultBlocked）；基础设施失败（Agent 下线、腿建立失败）→ `Unavailable` + `op_tunnel_open`（ResultFailed），两者绝不混记；`OperatorOpenAck` 发送失败时拆除腿并补记一条成对的 `op_tunnel_close`，保证 open/close 审计配平。审计动作 `op_tunnel_open`（app 模式 medium，任意 target_host 的 host 模式 high）、`op_tunnel_close`（low）、`op_tunnel_deny`（ResultBlocked）。
- **限额与回收**：每用户并发隧道腿 ≤ 8（`maxLegsPerOperator`），单 Agent 流式腿 ≤ 64；两个上限在 `Coordinator.OpenLeg` 内**同一把互斥锁下完成计数+插入**（并发开腿无 TOCTOU 窗口），超限返回哨兵错误 `ErrOwnerLegsExceeded`/`ErrAgentLegsExceeded`（`errors.Is` 可辨，归为策略拒绝类审计）；每腿空闲 15 分钟或存活 8 小时由 `Coordinator.StartReaper` 自动回收；Agent 断连时 `CloseByAgent` 连带清扫其孤儿流腿；慢消费流腿按既有策略丢弃（`toSock` 满即弃腿）。

---

## 4. 非功能需求

| 维度 | 要求 |
| --- | --- |
| 可用性 | 自部署、不依赖任何第三方 SaaS；单机即可跑，支持数据备份/迁移。 |
| 部署 | 控制端单二进制部署；数据存 JSON/JSONL 文件（见 B.3）。 |
| 兼容性 | Agent 兼容 Linux（常见发行版）/ Windows，arm64/amd64。 |
| 性能 | 资源监控每 15 秒采集一次；历史数据保留 7 天。 |
| 安全 | Agent ↔ 控制端全链路加密（TLS/WSS）；token 鉴权；终端/文件等高危操作需鉴权与审计。 |
| 可扩展 | 告警 Webhook 通知、扫描规则集可扩展。 |
| 数据自主 | 所有主机信息、监控数据、审计日志均落本地存储，可导出/备份。 |
| AI 接入 | 通过统一适配层接入，兼容 OpenAI 协议；支持第三方与本地模型；AI 调用可关、可降级、可追溯（CallTrace）；应用创建表单上送前脱敏。 |

---

## 5. 对比原产品的自研增补点

原 SaaS 停服即全失，自研需额外补齐以下能力，避免重蹈覆辙：数据自主可控、离线可用、操作审计、会话回放、高危命令管控、部署可移植——具体交付见 §6.1 核心交付能力。

---

## 6. 系统能力边界与交付范围

系统分为核心基础交付能力（开箱即用的一体化自托管能力）与未来扩展能力（按需对接与生态联动）。

### 6.1 核心交付能力（自托管完整闭环）
- **主机接入与生命周期**：控制端 + 跨平台 Agent 基础架构（主动出站回连、鉴权、心跳）；Linux/Windows 一键绑定；主机列表、实时状态探活、分组管理。
- **监控与网络质量**：资源监控（CPU/内存/网络/磁盘实时吞吐与历史时序曲线）；电信/联通/移动三网 TCP 质量探测；存储挂载点监控；自定义阈值告警（Webhook）与静默防抖。
- **系统状态与审计**：进程清单（支持结束进程）、网络监听端口、系统用户账号与登录历史；全生命周期操作审计日志与终端 asciicast v2 录像审计。
- **在线终端（Web Terminal）**：免密/口令/缺省登录行为；多标签管理、终端主题切换；多角色终端分享（观看/控制模式）；Windows PowerShell/CMD 深度兼容；会话恢复与 60s 断线优雅宽限期。
- **文件管理**：文件与目录的浏览、创建、移动、复制、删除、文本预览与编辑；大文件分片流式上传下载与进度展示。
- **批量与常用命令**：自定义常用命令库管理；多主机命令/脚本批量推送与实时结果聚合。
- **Docker 运行时管理**：容器状态观测、生命周期启停、实时日志、容器终端、纳管状态识别；镜像列表与未使用清理、镜像加速源配置；一键安装 Docker。
- **应用中心（统一部署入口）**：应用模板、单镜像、Docker Compose、Git 四来源部署；GitHub App 自动化集成与 Webhook 联动；系统托管伴生反代 Nginx、多域名自动证书匹配与就地签发；集成 4 层 TCP 端口转发（socat companion）；数据卷全生命周期直传 S3 备份、恢复与应用跨主机安全迁移。
- **动态组网与按需运维隧道**：Tailscale / Headscale 异地组网打通；无需外网端口的按需 gRPC 运维代理隧道（CLI 直连目标端口）。
- **统一设置与多角色权限**：系统设置中心统一存储与点分命名空间；多用户隔离与分组授权；宝塔式安全入口保护与面板域名/证书防失联。
- **AI 智能运维引擎（可选插拔）**：兼容 OpenAI 协议的统一适配层；智能终端助手（自然语言转命令、命令解释与三层高危拦截）；应用创建智能草稿生成与事实探测校验；AI 会话诊断与故障排查。
- **快照备份与系统安全**：主机快照备份调度、S3 远程存储归档；安全基线、入侵痕迹与漏洞扫描。

---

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
| 9 | sysinfo_q（SysInfoQuery） | 系统状态查询：process/port/user/login/osinfo/kill/cleanup/firewall/firewall_allow/firewall_deny/firewall_delete |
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

### B.6.1 控制端自托管部署架构（Go 单二进制 + systemd，对标 1Panel / 宝塔）

控制端为单个静态编译的 Go 二进制文件（`watchman-server`），Web 控制台前端产物在构建阶段经 `go:embed` 完整嵌入二进制（`server/web/embed.go`）。控制端启动后直接通过内置 HTTP 引擎提供 Web 页面（含 SPA 路由兜底）、RESTful API 与 WebSocket 终端/文件流，**无需任何外部 Nginx 或独立前端反代容器**。

- **默认监听端口**：
  - `HTTP / Web 控制台`：`:18789`（通过 `-http :18789` 指定，采用冷门高位端口，默认不触碰宿主机 80/443/8080 等常用 Web 业务端口）。端口也可在「系统设置 → 面板域名与证书」里直接改（`security.panel_http_port`，`0` = 跟随 `-http`）：保存时先 bind 新端口、设置写盘成功后原子替换监听 socket，立即生效、无需改 systemd unit 或重启；启动时保存值优先于 `-http`，保存端口在启动时 bind 失败则回退 `-http` 并把实际端口写回设置（避免面板失联、下次重启重试死端口）。
  - `gRPC 被控端长连接`：`:9090`（通过 `-grpc :9090` 指定，所有被纳管 Agent 均主动出站回连该端口）。
  - `标准端口`：面板**不监听** `:80`/`:443`（宝塔模式：面板只跑主端口，`:80`/`:443` 归应用反代容器独占；面板域名只是管理面地址，访问须带主端口，如 `https://域名:18789`）。绑定域名后仍自动启用严格域名限制（仅该域名与回环可达），对外地址为 `scheme://域名:主端口`（scheme 跟面板 SSL，主端口动态监听器在端口内直接终结 TLS）。**强制 HTTPS 只在目标端口真能提供 TLS 时才跳转**：目标为显式端口时（即主监听端口）正常 301；目标无端口（即 `:443`）时仅当主监听端口本身就是 `:443` 才跳转，否则降级继续用 HTTP 提供面板并限流记一条 Warn。
  - `TLS / HTTPS`：支持 `-http-tls` 配合 `-tls-cert` 与 `-tls-key` 启用控制端 HTTPS 与加密 gRPC 通道。
- **文件与目录布局**：
  - 安装根目录：`/opt/watchman`
  - 程序文件：`/opt/watchman/bin/watchman-server`、`/opt/watchman/bin/watchman-agent-*`
  - 快捷方式：`/usr/local/bin/watchman-server` → `/opt/watchman/bin/watchman-server`（安装脚本创建，卸载时移除；`-reset-*` 救援开关直接用 `watchman-server` 调用）
  - 数据目录：`/opt/watchman/data`（存储用户凭据 `users.json`、设置中心 `settings.json`、终端会话与录像 `sessions/`、发布清单 `manifest.json` 等）
  - 密钥环境文件：`/opt/watchman/watchman.env`（`WATCHMAN_JWT_KEY` 与 `WATCHMAN_VAULT_PASS`，权限 `0600`，重装与平滑升级时持久化复用）
- **Systemd 托管规范**：
  - 控制端服务：`/etc/systemd/system/watchman-server.service`（自动加载 `watchman.env`，`Restart=always`，`RestartSec=3`）；
  - 本机自纳管 Agent：`/etc/systemd/system/watchman-agent.service`（安装时自动向控制端注册并纳管控制机自身，复用 `agent-state.json` 凭据，防止重复注册）。

### B.6.2 一键安装部署与自动升级（install.sh / quick_start.sh）

提供对标 1Panel 的单行命令极简引导与全功能安装脚本：

- **一键引导安装（推荐，自动获取 master 分支最新脚本）**：
  ```bash
  bash -c "$(curl -sSL https://raw.githubusercontent.com/lizhixu/workbench/master/deploy/quick_start.sh)"
  ```
  可追加参数（原样透传给 `install.sh`）：
  ```bash
  bash -c "$(curl -sSL https://raw.githubusercontent.com/lizhixu/workbench/master/deploy/quick_start.sh)" -- --port 18789
  ```

- **直接使用主安装脚本**：
  ```bash
  curl -fsSL https://raw.githubusercontent.com/lizhixu/workbench/master/deploy/install.sh | bash
  ```

- **命令行参数清单（`deploy/install.sh`）**：
  - `--version <tag>`：精确锁定官方 Release 版本（如 `--version v1.2.3`，优先级最高）；
  - `--port <port>`：自定义 Web 控制台端口（默认 `18789`）；安装后仍可在面板「系统设置 → 面板域名与证书」里直接改（保存值优先于 unit 里的 `-http`）；`install.sh` 升级时在未显式传 `--port` 的情况下会从 `<data>/settings.json` 读 `security.panel_http_port` 用于健康检查与 API 探测（与 unit 兜底值不一致时按保存值探活），显式 `--port` 仍最高优先；
  - `--mirror <url>`（或环境变量 `GITHUB_MIRROR`）：指定 GitHub 下载加速镜像（如 `https://ghproxy.example.com`）；
  - `--base-url <url>`：完全自定义归档下载源（源结构须满足 `{base}/{tag}/watchman-dist-{tag}-linux-{arch}.tar.gz`）；
  - `--repo <owner/repo>`：指定 GitHub 仓库（默认 `lizhixu/workbench`）；
  - `--force`：强制重新下载并覆盖安装当前版本；
  - `--force-new-keys`：检测到已有数据目录但缺失 `watchman.env` 时，确认强制生成新密钥；
  - `--uninstall`：停止并注销 systemd 服务，删除二进制程序（保留 `/opt/watchman/data` 与密钥）；
  - `--uninstall --purge`：完全卸载并彻底清除所有数据。

- **版本解析与升级策略**：
  - **版本来源唯一真相**：见头部维护约定第 3 条与 §B.6.5；发布包与升级清单必须 100% 来源于 Git tag 触发 GitHub Actions 产出的官方 Release（如 `v1.2.3` / `v1.2.3-beta.1`）以及由 CI 生成的 `manifest.json`；
  - **正式版与测试版通道**：默认跟踪 GitHub `/releases/latest`（自动排除 pre-release）。测试版改由面板开关控制——在「系统设置 → 系统升级」中开启「加入测试计划」（`system.join_beta_program`），`install.sh` 升级时读取该开关，若开启则取 release 列表前 20 项按 semver 取最大版本（含 pre-release）；
  - **安装升级幂等性**：重跑脚本即为平滑升级，同版本默认跳过，保留数据目录与密钥；升级时自动停旧服务、替换二进制、复用凭据并热启动。
  - **控制端在线检查与一键在线自升级（Web 自升级）**：
    - **在线 Release 探测引擎（`server/internal/release/checker.go`）**：控制端后台主动对接 GitHub Releases API，依据用户统一设置 `system.join_beta_program` 自动选择通道（开启测试计划时拉取前 20 个 Release，用 `CompareVersions` 取最大版本，包括 pre-release——GitHub 列表不保证按时间排序，禁止取首项；关闭时拉取 `/releases/latest` 正式稳定版）；内置 5 分钟内存自愈缓存防止触发 GitHub API 频控，支持强制刷新 `force=true`；
    - **Semver 规范多段语义比对（`CompareVersions`）**：严格兼容标准 Release 与 Pre-release 优先级，支持 `v0.1.0-beta.6` < `v0.1.0-beta.7` 等带点的先行版本比对、数值段比对及生产版优先于预发布版判定；
    - **全自动防篡改原子升级管线（`server/internal/release/updater.go`）**：
      1. 流式下载对应架构的官方发布包 `watchman-dist-${tag}-${os}-${arch}.tar.gz` 与 `CHECKSUMS.txt`；
      2. 校验 SHA-256 哈希值与官方指纹完全一致，确保传输未被篡改；
      3. 解压并提取 `watchman-server`、`manifest.json` 与新版 Agent 二进制；
      4. 备份当前二进制为 `.bak.<timestamp>` 并以 `0755` 权限原子替换运行文件；
      5. 自动同步更新 `/opt/watchman/manifest.json` 与 `/opt/watchman/bin/` 目录，使随后的 Agent 批量升级权威基准即时对齐；
      6. 向全网在线 Agent 广播下发 120 秒维护预告信令（`reg.BroadcastMaintenance("server_restart", 120)`），自动进入维护免告警期；
      7. 后台延迟 1 秒触发平滑重载：优先执行 `systemctl --no-block restart watchman-server`（systemd 在 TimeoutStopSec 后会 SIGKILL 兜底，重启一定能发生；非 systemd 部署或 unit 改名时回退为自发 `os.Interrupt`），前端 3~5 秒后平滑重连刷新。注意：曾用纯自发 SIGINT 方案，因旧二进制关闭路径里 `gs.GracefulStop()` 被 agent 长连接永久阻塞（sync.Cond.Wait），进程不退出、systemd 不重启，面板直接挂掉——自此重启/升级一律走 systemctl 优先路径。
    - **响应式前端通知流（`useSystemUpdateStore`）**：顶栏设置图标徽标红点、侧边栏导航「NEW」高亮角标与「系统升级」页签顶部醒目横幅全联动，支持折叠查看官方 Release Notes（变更说明），一键直达在线自升级。
  - **架构演进说明**：全面移除外置 Nginx 依赖（控制端内嵌前端 `server/web` 自提供），旧版静态目录与 `cmd/deploy/` SSH 部署工具已彻底下线；`install.sh` 在升级时自动检测并清理旧版残留的 nginx 站点配置，避免历史 `auth_request` 指向已下线端点引发静态页 404。

### B.6.3 被控端 Agent 一键绑定与自纳管

控制端对外提供动态安装脚本服务，无需向被控端传输静态脚本文件：

- **控制台生成一键安装命令**：
  在控制台主机列表点击「添加主机」，控制端通过主机注册接口（见 API.md「主机」）签发一次性 `enroll_token`（默认 24h 有效期），并生成跨平台绑定命令：
  - **Linux 主机**：
    ```bash
    curl -kfsSL 'http://<server-ip>:18789/install?token=<enroll_token>' | sudo bash
    ```
  - **Windows 主机（PowerShell）**：
    ```powershell
    irm 'http://<server-ip>:18789/install?os_type=windows&token=<enroll_token>' | iex
    ```

- **Agent 安装流程（`server/internal/install/install.go`）**：
  1. 安装脚本自动识别目标主机的 OS（Linux / Windows）与架构（amd64 / arm64）；
  2. 从控制端公开接口（见 API.md「安装与下载」）下载对应架构的 `watchman-agent` 二进制；
  3. 服务持久化注册：
     - Linux：安装至 `/opt/watchman/watchman-agent`，注册 `watchman-agent.service` systemd 服务并开机自启；
     - Windows：安装至 `C:\Program Files\Watchman\watchman-agent.exe`，注册名为 `WatchmanAgent` 的计划任务开机启动。**计划任务不直接拉起 agent 二进制，而是运行同目录的看门狗包装脚本 `watchman-agent-watchdog.ps1`**：看门狗每 10 秒轮询 `watchman-agent` 进程，缺失就以隐藏窗口重新拉起。原因是 Agent 在线自升级完成后以 `os.Exit(0)` 退出，Windows 任务计划把「退出码 0」当作成功动作，`RestartOnFailure` 失败重启不会触发；直接挂二进制的任务在升级退出后不会被再次拉起，面板表现为「升级后直接离线」。看门狗同时覆盖升级重启、进程崩溃与开机自启；拼进看门狗单引号字符串的值一律把 `'` 转义为 `''`；看门狗拉起前用 `Test-Path` 判断 `state.json`，Agent 已注册后不再传 `-enroll`；看门狗 `.ps1` 写出后用 `icacls` 去继承并仅授权 SYSTEM 与 Administrators（按 SID，兼容本地化系统）；架构检测同时看 `PROCESSOR_ARCHITECTURE` 与 `PROCESSOR_ARCHITEW6432`（32 位 PowerShell 跑在 ARM64 上时前者为 x86）；卸载时先停任务（停掉运行中的看门狗）、再注销任务，并按命令行特征停掉残留的看门狗 powershell 进程与 agent 进程，再清理目录。
  4. 携带参数启动：`-server <server-ip:9090> -token <enroll_token> [-upgrade-pubkey <pubkey>]`；其中 `-server` 地址默认由面板对外地址推导（面板域名或访问 IP）+ `:9090`，面板域名走 Cloudflare 等不转发 9090 的代理时新 Agent 连不上控制面、注册失败（安装时表现为反复 `open stream` 超时重试）；系统设置 `agent.grpc_host`（系统设置 → 安装部署，仅管理员）可指定直连地址（如 `direct.example.com`，裸主机名默认 `:9090`），安装脚本即用它生成 `-server` 参数，保存即时生效、无需重启；安装脚本启动后还会对该地址做 5 秒 TCP 连通性预检，不通只打印 WARNING、不中断安装（Agent 本身仍会继续重试）。Agent 启动时有效回连地址 = 已持久化的重定向（非空时）> `-server` 旗标；改 `-server` 旗标或重装后重定向自动清除（见 §3.1.1）。
  5. Agent 首次向控制端 gRPC 端口发起 `RegisterRequest` 换取长期凭证 `auth_token` 并持久化到 `agent-state.json`，随后立即清空 `enroll_token` 进入稳定心跳和监控上报状态。

### B.6.4 控制端命令行参数与运行时配置清单

#### 1. 控制端启动参数（CLI Flags）

| 参数 (Flag) | 默认值 | 对应环境变量 | 说明 |
| --- | --- | --- | --- |
| `-http` | `:18080` (安装脚本设 `:18789`) | `HTTP_PORT` | HTTP 服务监听地址（Web 页面、REST API 与 WS 网关） |
| `-grpc` | `:9090` | — | gRPC 服务监听地址（供 Agent 主动回连） |
| `-opgrpc` | `""`（关闭） | — | 按需运维隧道数据面 gRPC 监听地址（§3.16，watchmanctl 数据面，建议 `:9443`）；默认零新开口，启用时强制 TLS——无 `-tls-cert`/`-tls-key` 时拒绝以明文启动该端口 |
| `-data` | `./data` (安装部署为 `/opt/watchman/data`) | `DATA_DIR` | 持久化数据目录（存储用户、会话、录像、统一设置、证书等） |
| `-jwt-key` | 首次生成并持久化 | `WATCHMAN_JWT_KEY` | JWT 鉴权签名密钥；首次从 CLI 初始化 `data/server-secrets.json`（0600），此后该文件优先，随备份迁移 |
| `-vault-pass` | 首次生成并持久化 | `WATCHMAN_VAULT_PASS` | 凭据加密与 Agent 升级签名根密钥；首次从 CLI 初始化 `data/server-secrets.json`，此后该文件优先，错误密钥拒绝启动 |
| `-manifest` | `/opt/watchman/manifest.json` | — | 官方 Release 清单文件路径，Agent 目标版本与 SHA-256 唯一权威基准 |
| `-public-url` | 空 | — | 已废弃并被忽略：仅保留参数使旧服务单元仍能启动，传入时打警告。面板对外地址的唯一配置来源是系统设置中绑定的 `security.panel_domain`；旧版本只配过 `server.public_url` 的部署在加载配置时自动迁移为该域名 |
| `-ws-origins` | 空 | — | 允许连接 WebSocket 的额外浏览器 Origin 白名单（逗号分隔，`*` 禁用校验） |
| `-tls-cert` | 空 | — | gRPC 与 HTTPS 服务端 TLS 证书路径 |
| `-tls-key` | 空 | — | gRPC 与 HTTPS 服务端 TLS 私钥路径 |
| `-http-tls` | `false` | — | 是否在 `-http` 端口上直接启用 HTTPS（须与 `-tls-cert`/`-tls-key` 成对配置） |
| `-reset-secure-entry` | `false` | — | 应急工具开关：关闭安全入口（置 `security.secure_entry_enabled=false`）后退出 |
| `-reset-panel-ssl` | `false` | — | 应急工具开关：关闭面板 SSL 与强制 HTTPS 重定向（置 `security.panel_ssl_enabled=false` 与 `security.panel_force_https=false`）后退出 |
| `-reset-panel-domain` | `false` | — | 应急工具开关：解绑面板绑定域名（置 `security.panel_domain=""`；绑定即自动严格，解绑后恢复 IP 访问）后退出 |

> 三个 `-reset-*` 救援开关直接改写 `settings.json` 后退出，不会影响正在运行的进程，须重启 watchman-server 服务后才生效。

#### 2. 系统与用户统一设置（`settings.json`）

系统配置采用点分命名空间注册表统一校验，分 `system`（管理员全局）与 `user`（当前用户独立）双作用域，秘密（AI Key / Git Token）存放于加密 Vault。

**面板对外地址统一解析（唯一链路）**：凡是需要把面板地址交给外部对象的地方——Agent 一键安装命令、Agent 升级与二进制下载 URL、GitHub App Manifest（`url` / `hook_attributes.url` / `redirect_url`）与状态接口 `webhook_url`、逐仓 Git webhook 地址、卷备份恢复回调、组网 CLI 的 `endpoint`、版本接口的 `public_url`（见 API.md「系统备份 / 恢复 / 升级」）——统一调用 `settings.BaseURL` / `settings.RequestBaseURL`，**禁止任何模块自建 fallback 链**。配置来源只有一个——绑定的 `security.panel_domain`：

1. 绑定 `security.panel_domain` 时：地址恒为 `<scheme>://域名:主端口`（scheme 跟面板 SSL，主端口取面板实际服务状态 `settings.ServingState`，由主进程经 `SetServingStateProvider` 注入，`settings` 不直接 import 面板安全层以免循环依赖；未接线时只按设置推导，返回不带端口的 `scheme://域名`）；本次请求本身是 https、强制 HTTPS 开启、反代透传 `X-Forwarded-Proto: https` 均不改变该结果。返回 `configured=true`；
2. 未绑定域名时：取请求的 `scheme://Host`（`https` 仅由直连 TLS 判定，`X-Forwarded-Proto` 永不信任——面板默认就是最外层服务，不为前面再套一层 nginx 反代做设计），**按访问 IP 走**，返回 `configured=false`。

第 2 种是「浏览器怎么进来的就怎么用」的猜测，调用方可按安全策略拒绝——卷备份恢复回调只接受绑定域名推导出的地址（客户端可控的 `Host` 不能决定 Agent 往哪上传），未绑定域名时 400 引导绑定；GitHub App 创建页对它弹 warning。**面板默认最外层**：不为面板前面再套一层 nginx 反代做设计，`X-Forwarded-Proto` 在对外地址解析中永不信任；同一原则适用于强制 HTTPS 跳转判断（`panelsec.HTTPSMiddleware` 只认直连 TLS，防头伪造绕过跳转）与安装脚本的 `serverURL`（`install.installScript` 只认直连 TLS，防头伪造给 Agent 一个面板并不服务的 https 下载地址；`?server=` 显式覆盖保留，那是操作员明确指定的地址、不是推导），以及审计 IP（`audit.RequestInfo` 只认连接 `RemoteAddr`，不再取 `X-Real-IP` / `X-Forwarded-For` 写入审计日志——该字段仅作日志，不参与鉴权）；主服务启动顺序上服务状态 provider 先于主监听 Serve 就绪，首个请求即看到真实服务状态；如需对外 https，须开启面板 SSL、让主端口实际提供 TLS。**升级兼容**：旧版本只配置过 `server.public_url` 的部署无需任何操作——控制端加载 `settings.json` 时把其中的主机名一次性迁移为 `security.panel_domain` 并删除旧键（该键已不在注册表中；仅接受主机名，IP 无法作为域名、非标准端口一并丢弃，均打警告）；`-public-url` 启动参数保留但被忽略（见启动参数表），避免旧服务单元启动失败。

| 配置键 (Key) | 作用域 | 默认值 | 校验与说明 |
| --- | --- | --- | --- |
| `server.timezone` | `system` | `""` | 面板时区（IANA 名称，如 `Asia/Shanghai`；空 = 跟随服务器系统时区，`time.LoadLocation` 校验）。语义见 §3.12「面板时区」。 |
| `security.panel_domain` | `system` | `""` | 面板绑定域名（主机名格式，如 `panel.example.com`），同时是**面板对外地址的唯一配置来源**（推导规则见「面板对外地址统一解析」）；绑定后自动启用严格域名限制；面板只监听主端口，访问须带主端口（如 `https://域名:18789`）；**变更该值会在同一次原子写入中清除面板 SSL / 强制 HTTPS / 证书绑定（`ssl_mode` 复位 `cert_center`、`ssl_cert_id` 与 custom PEM 清空）**，同值（含仅大小写差异）重写不清除 |
| `security.panel_ssl_enabled` | `system` | `false` | 面板 SSL / HTTPS 总开关（通过端口级协议动态嗅探实现零停机热重载） |
| `security.panel_ssl_mode` | `system` | `"cert_center"` | 证书来源模式（`cert_center` 从证书中心选取 / `custom` 自定义 PEM 证书与私钥） |
| `security.panel_ssl_cert_id` | `system` | `""` | 证书中心证书 ID（`cert_center` 模式下选取） |
| `security.panel_ssl_cert_pem` | `system` | `""` | 自定义证书 PEM 内容（含完整证书链） |
| `security.panel_ssl_key_pem` | `system` | `""` | 自定义私钥 PEM 内容 |
| `security.panel_force_https` | `system` | `false` | 强制 HTTPS 访问（未加密 HTTP 自动 301 重定向至 HTTPS） |
| `certs.auto_renew_days` | `system` | `30` | 证书自动续期提前天数（1~90，短期证书按有效期 1/3 自适应收紧，取较小者） |
| `certs.expiry_reminder_days` | `system` | `30` | 手动证书到期提醒提前天数（1~90；手动签发/手动上传的证书到期前经告警中心提醒一次） |
| `system.join_beta_program` | `system` | `false` | 加入测试计划：开启后 `install.sh` 与批量升级将跟踪预发布版本（pre-release） |
| `security.secure_entry_enabled` | `system` | `false` | 宝塔式安全入口总开关：开启后非秘密路径一律返回 404 |
| `security.secure_entry_path` | `system` | `"entry"` | 安全入口秘密路径（6~64 位 URL 安全字符） |
| `navigation.default_host_tab` | `user` | `"overview"` | 进入主机详情时的默认页签（overview / metrics / system / docker / terminal / files / network 等） |
| `appearance.theme_mode` | `user` | `"dark"` | 外观主题模式（light / dark / auto） |
| `appearance.show_tips` | `user` | `true` | 是否展示页面功能提示语（开关说明类 `.tip-hint` 段落） |
| `terminal.theme` | `user` | `"default"` | 在线终端主题方案 |
| `terminal.default_shell` | `user` | `"bash"` | 默认登录 Shell（bash / sh / powershell / cmd） |
| `terminal.font_size` | `user` | `14` | 终端字号（10~32） |
| `terminal.scrollback` | `user` | `5000` | 终端回滚缓冲区最大行数（1000~50000） |
| `files.default_path` | `user` | `""` | 文件管理器默认进入路径（必须为绝对路径，空则按操作系统默认） |

### B.6.5 发版流程与 Release 管线（GitHub Actions + tag 驱动）

> 本节是**发版 tag 规则的唯一权威事实源**：tag 命名、附注正文结构、本地门禁、CI 发布与红线全部以此为准。§B.6.6 只定义提交信息规范与 changelog 生成工具；§7 第 4 条仅为评审检查要点，不再重复细节。

**版本唯一真相源**：版本完全由官方 Release 提供，严禁任何自行决定或拼接版本的行为。`internal/version` 的 `Version`/`Commit`/`BuildTime` 由构建时 ldflags 注入（见 `Makefile` 的 `LDFLAGS`）；`Get()` 取值优先级：ldflags 注入 > `debug.ReadBuildInfo()`（`go install` 装 tagged commit 时工具链自带）> `0.1.0-dev` 占位。任何本地部署、发布脚本或测试工具严禁擅自使用 commit hash 等拼接伪版本（如 `0.1.0-<hash>`）；未打 tag 的工作区一律视为开发态，升级管线权威基准必须来自官方 GitHub Releases 发布的 tarball 与 CI 生成的 `manifest.json`。

#### 1. tag 命名与类型

- **命名严格匹配 semver + `v` 前缀**：`v1.2.3` 为正式版；`v1.3.0-beta.1` / `v1.3.0-rc.1`（带 `-` 后缀）由 CI 自动标记为 pre-release。禁止 `v1.2`、`v1.2.3.4`、`v1.2.3+build`、`latest`、日期版本、commit hash 拼接。
- **必须是附注 tag（annotated），严禁轻量 tag（事故根因）**：`git tag v1.2.3` 这类轻量 tag 在 `git tag -l --format='%(contents)'` 下会**静默退化为指向 commit 的 message**，而 CI 只判断附注是否非空，于是发出去的 Release 正文变成「最近一条提交的描述」，该版本其余变更全部丢失，`--generate-notes` 兜底也因正文非空而永不触发。历史遗留的轻量 tag：`v0.0.0-ci-test`、`v0.1.0-beta.2`、`v0.1.0-beta.5`、`v0.1.0-beta.6`（已发布 Release 不可变，保留原样，仅作已知异常记录）。
- **版本号递增**：预发布序列在 `-beta.N` / `-rc.N` 上递增 N（从 1 开始，不跳号、不复用）；正式版按 §B.6.6 的 type→版本位映射决定 MINOR/PATCH（0.x 阶段 MAJOR 固定 0，破坏性变更升 MINOR）；已发布编号永不复用（见第 5 节红线）。

#### 2. 附注 tag 正文规范（强制）

tag 正文就是 GitHub Release 正文（CI 原样输出，不做二次编辑），必须同时包含以下三部分：

1. **首行**：`release: <tag>`，与 tag 名完全一致；
2. **总述**：空行后一段话，概括本版本主题与用户可感知的变化，不是提交列表的复述；
3. **分段清单**：按固定顺序使用 `### Breaking Changes` / `### Added` / `### Changed` / `### Fixed` / `### Security`，空段省略；每段至少一条 `- ` 条目，条目以 `**scope**` 前缀（scope 词表见 §B.6.6），细节可缩进两空格续行。

```markdown
release: v1.2.3

本次版本以主机升级体验为主：主机列表与详情页清晰区分「已是最新」与「可升级」，Agent 升级失败原因即时可见。

### Changed
- **hosts+upgrade** 主机详情页与主机列表清晰区分「已是最新」与「可升级」状态
  最新版操作按钮平滑切换为「重装」；系统升级页面状态机去除多余加载动画。

### Fixed
- **upgrade** 修复 Agent 升级遇到错误（如二进制占位）时状态机未即时释放的问题
```

硬性要求：

- 严禁裸 tag、空附注、单句附注，或直接把一条提交信息当版本说明；
- **只有 `- ` 列表而没有分段标题同样不合规**：必须按上列五种标题分段枚举（门禁强制检查）；
- **`git tag -a` 必须带 `--cleanup=verbatim`**：默认的 `--cleanup=strip` 会把 `#` 开头的行当注释删除，导致 `### Added` 等分段标题在附注里静默消失（`-m` 与 `-F` 两种写法都受影响；仅编辑器模式默认 `whitespace` 会保留）。这是「附注只有条目、没有分段」的机制性根因，历史事故；
- 正文只写用户可感知的变化：`docs` / `test` / `build` / `ci` / `chore` 不进清单（`changelog.sh` 自动过滤），内部重构与纯格式化不写；
- 破坏性变更单独置顶 `### Breaking Changes`，并同步决定版本位（§B.6.6）；
- GitHub Release notes 与 tag 正文保持一致，确保版本迭代历史 100% 透明可溯。

#### 3. 标准发版流程

```bash
# 0. 确认工作区干净、CI 绿、版本号已按第 1 节规则确定
TAG=v0.2.0-beta.1

# 1. 生成 changelog 并人工过一遍（删内部条目、补总述、按第 2 节校正分段）
VERSION=$TAG bash scripts/changelog.sh "$(git describe --tags --abbrev=0)" > "notes-$TAG.md"
#    有 make 的机器：make changelog SINCE=$(git describe --tags --abbrev=0) VERSION=$TAG > "notes-$TAG.md"

# 2. 打附注 tag（-F 读文件，首行即 subject）
#    必须带 --cleanup=verbatim：git tag 默认 --cleanup=strip 会把以 '#' 开头的
#    行当注释静默删除，### Added/Changed/Fixed 等分段标题会全部消失（历史事故）。
git tag -a "$TAG" -F "notes-$TAG.md" --cleanup=verbatim

# 3. 本地门禁：命名 / 附注类型 / 附注完整性 / 分段结构
bash scripts/verify-tag.sh "$TAG"        # 等价：make tag-check TAG=$TAG

# 4. 推送触发 CI（校验失败就不要推）
git push origin "$TAG"
```

`notes-*.md` 已加入 `.gitignore`，避免发版临时文件误入提交。Linux/macOS 首次克隆后若钩子提示无执行权限，执行 `chmod +x scripts/*.sh .githooks/commit-msg`。

#### 4. 本地门禁与 CI

- **发版前必须本地校验**：`make tag-check TAG=v0.2.0-beta.1`（等价于 `bash scripts/verify-tag.sh`）。校验四类：① 命名严格匹配 semver；② 对象类型必须是 `tag`（非 `commit`，远端 `refs/tags/<tag>^{}` peeled 行为权威，仅未推送时看本地 `git cat-file`）；③ 附注完整（非空、≥3 行、首行不等于指向 commit 的 subject）；④ 附注结构合规（首行 `release: <tag>`、含受支持的 `### ` 分段标题与至少一条 `- ` 条目）。CI 在 `Verify release tag` 步骤执行同一脚本，不通过直接中止发布。
- **CI 必须拉取 tag 对象（二次事故）**：`actions/checkout@v4` 的 `fetch-tags` 默认为 `false`，即使 `fetch-depth: 0` 也不保证本地有 `refs/tags/<tag>`。缺少该 ref 时 `git cat-file -t` 会报 `Not a valid object name`、`git tag -l --format='%(contents)'` 返回空，校验会误判为轻量 tag 并使 Release 正文退化为自动生成。因此 checkout 必须显式配置 `fetch-tags: true`；`verify-tag.sh` 也会在 ref 缺失时先尝试从 origin 拉取，仍缺失则明确报「本地不存在 refs/tags/...」而不是误报轻量 tag。排查时不要只看「对象类型 unknown」就断定 tag 打错了，先确认 ref 是否存在。
- **Release 正文不回退自动生成**：CI 读取附注正文原样作为 Release notes；附注为空直接失败，禁止回退 `--generate-notes`（会把问题掩盖成「最近一条提交」式正文）。

#### 5. 红线与修复路径

- **已发布 Release 的 tag 不可删除、不可移动、不可重打**；CI 失败时修复后打**下一个编号**，不复用同号 tag。
- **未发布 Release 的 tag 允许修正**：本地尚未推送的，直接 `git tag -d <tag>` 后按第 2 节重写正文并重新 `git tag -a`；已推送但 CI 尚未创建 Release 的，可删除远端 tag（`git push origin :refs/tags/<tag>`）后重打；Release 一旦创建，即进入不可变红线，只能发下一条编号。
- 历史遗留的轻量 tag 与本规范上线前的单句附注 tag 保留原样，仅记录为已知异常，不做追溯修改。

#### 6. 发布管线与产物
- 构建矩阵：server（linux amd64/arm64）+ agent（linux amd64/arm64、windows amd64/arm64）+ watchmanctl（linux amd64/arm64、windows amd64、darwin amd64/arm64），全部 `CGO_ENABLED=0` 静态编译。
- **发布产物规范（双轨发布体系：独立单二进制 + 完整安装包）**：
  每次发布直出以下完整资产列表，满足直接运行与自动化安装双重需求：
  1. **直接可执行的独立二进制（无须解压，下载即用）**：
     - `watchman-server-linux-amd64`：Linux x86_64 控制端独立程序（内嵌 Web 控制台）
     - `watchman-server-linux-arm64`：Linux ARM64 控制端独立程序（内嵌 Web 控制台）
     - `watchman-agent-linux-amd64`：Linux x86_64 被管端 Agent 独立程序
     - `watchman-agent-linux-arm64`：Linux ARM64 被管端 Agent 独立程序
     - `watchman-agent-windows-amd64.exe`：Windows x86_64 被管端可执行程序
     - `watchman-agent-windows-arm64.exe`：Windows ARM64 被管端可执行程序
     - `watchmanctl-linux-amd64` / `watchmanctl-linux-arm64`：Linux 运维 CLI（§3.16 按需运维隧道客户端）
     - `watchmanctl-windows-amd64.exe`：Windows x86_64 运维 CLI
     - `watchmanctl-darwin-amd64` / `watchmanctl-darwin-arm64`：macOS（Intel / Apple Silicon）运维 CLI
  2. **完整套件安装包（供 install.sh 脚本与系统化一键部署）**：
     - `watchman-dist-${TAG}-linux-amd64.tar.gz`（内含控制端、各平台 agent 二进制、`install.sh` 与 `manifest.json`）
     - `watchman-dist-${TAG}-linux-arm64.tar.gz`
  3. **权威元数据与安全校验**：
     - `manifest.json`：官方发布清单，记录版本号、Commit 与各平台 Agent 二进制权威 SHA-256
     - `CHECKSUMS.txt`：包含上述所有独立单二进制、归档包与清单文件的全局 SHA-256 校验和
- `manifest.json`：`{version, commit, build_time, agents: {"linux/amd64": {file, sha256}, "linux/arm64": {file, sha256}, "windows/amd64": {file, sha256}, "windows/arm64": {file, sha256}, ...}}`。已落地：控制端启动时读 `-manifest`（默认 `/opt/watchman/manifest.json`，由 install.sh 部署），作为 agent 升级的版本/sha256 基准，替代 server 自身构建版本，解除"最新 = 控制端自己"的闭环；无 manifest 时（dev）回退到 `CurrentAgentVersion`。单台/批量升级的版本判定、sha256（优先 manifest，其次 `install.AgentBinarySha256`）、签名、下载 URL 全部走这套基准。版本接口（见 API.md「系统备份 / 恢复 / 升级」）返回 server 构建信息 + `agent_target_version` + `agent_manifest` + `upgrade_pubkey` + `public_url`。
- 控制端单二进制按需自动拉取 Agent 机制：若控制端脱离 `/opt/watchman` 作为独立二进制运行（本地缺少 agent 二进制），在被纳管主机请求下载 Agent 时，控制端自适应依据当前 Release 版本自动从 GitHub Releases 官方下载对应 Agent 并缓存至 `data/bin/`，确保跨机器一键安装命令平滑打通。
- 版本通道：`stable`（默认，GitHub `/releases/latest`，自动排除 pre-release）、`beta`（releases API 列表第一条，含 pre-release）、`--version` 精确锁定（优先级最高）。
- 手动触发：workflow_dispatch 必须填写**已存在**的发版 tag（`v1.2.3` 或 `v1.2.3-beta.N`）：先校验命名与 `refs/tags/<tag>` 存在并通过 `scripts/verify-tag.sh`，再检出该 tag 构建，否则直接失败；无默认值、不做版本补全或拼接，非 tag 版本不可能写入 `manifest.json`。手动触发只构建打包、上传 artifacts，不创建 Release（重建既有 tag 产物用）。

### B.6.6 提交规范（Conventional Commits）与变更日志生成

Release 正文的**唯一数据源是本仓库的提交历史**：打版本 tag 时用 `scripts/changelog.sh` 把「上一个 tag..HEAD」之间的全部提交按 type 聚合成分段清单，写入附注 tag 正文，CI 原样输出到 GitHub Release。因此提交信息的规范性直接决定 Release notes 的完整性——**写坏的提交不会被人工补回，直接表现为该版本变更缺失**。tag 命名、附注正文结构与发版流程见 §B.6.5。

- **格式**：`<type>(<scope>): <subject>`，后接可选 body 与 footer。
- **type 白名单与去向映射**（其余一律视为不合规）：

| type | 含义 | changelog 段 | 版本位 |
| --- | --- | --- | --- |
| `feat` | 新功能、新页面、新接口 | Added | MINOR |
| `fix` | 缺陷修复 | Fixed | PATCH |
| `security` | 安全修复（越权、注入、验签、敏感信息泄露） | Security | PATCH（严重升 MINOR） |
| `perf` | 性能优化 | Changed | PATCH |
| `style` | **UI/视觉调整**（用户可见） | Changed | PATCH |
| `refactor` | 重构，对外行为不变 | Changed | PATCH |
| `revert` | 回滚 | Fixed | 视原提交 |
| `chore(format)` | 纯格式化、重命名 | 不进 | 无 |
| `docs` / `test` / `build` / `ci` / `chore` | 文档、测试、构建、流水线、杂务 | 不进 | 无 |

- **scope 固定词表**（不自创，避免 changelog 分组碎片化）：`agent` `server` `proto` `web` `apps` `hosts` `metrics` `cert` `terminal` `files` `docker` `ai` `upgrade` `settings` `auth` `audit` `tunnel` `registry` `deps` `ci`；同一功能跨层用 `+` 连接，如 `feat(apps+web)`。
- **subject**：中文陈述句、≤50 字、不加结尾句号、写「做了什么」而非「改了哪个文件」。
- **破坏性变更**：`feat(apps)!: ...` 或 footer 写 `BREAKING CHANGE: <影响面>`；changelog 中单独成段并置顶，同时决定版本位走 MAJOR（0.x 阶段走 MINOR）。
- **body**：只写动机与影响面，不复述 diff；footer 可写 `Refs:` / `Closes #123`。
- **禁止**：`update` / `修改` / `修复一下` / `wip` / 无 type 的裸描述进 master；一个提交混多个不相关模块；纯格式化夹带在功能提交里（必须单独 `chore(format)`）。

**工具链（三件均已落地）**：

1. `make hooks`：`git config core.hooksPath .githooks`，启用 `.githooks/commit-msg` 校验 type/scope/格式/subject 长度与句号。钩子随仓库版本化，换机器执行一次即可；**禁止 `--no-verify` 绕过**。
2. `make changelog SINCE=v0.1.0-beta.24 VERSION=v0.2.0-beta.1`：输出带 `release:` 首行的五段式（Breaking Changes / Added / Changed / Fixed / Security）markdown，空段自动省略；`docs/test/build/ci/chore` 自动过滤，不合规提交原样落入 Changed 段（能看到，但应在源头修掉）。**这是附注 tag 正文的生成器，不是最终成品**：必须按 §B.6.5 第 2 节人工校正（补总述、删内部条目、补 `**scope**` 前缀）。
3. `make tag-check TAG=v0.2.0-beta.1`：发版门禁，见 §B.6.5 第 4 节。

**发版流程**：完整步骤（changelog 生成 → 附注 tag → 本地门禁 → 推送）与红线见 §B.6.5 第 3、5 节，此处不再重复。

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

---

## 7. 自动 Code Review 与代码质量校验规范

为了确保 AI 开发助手产出的代码稳定可靠、零语法/编译错误，所有代码生成与变更操作必须严格遵守以下自动 Review 机制：

1. **零错误防线 (Zero-Error Defense)**：
   - **前端 (Vue 3 / TypeScript)**：任何 `.vue`、`.ts` 文件修改后，必须验证组件与 Icon 组件导入正确、Vue template 结构完整无断句错误、全量去除废弃字符（如 Emoji 表情符号），且符合 TypeScript 类型约束。
   - **后端 (Go)**：修改 Go 代码后必须进行 `go vet` / `go build` 校验，确保导出的函数、结构体字段、Protobuf IDL 接口声明与实现完全一致。

2. **修改前精准对齐 (Precise Match Verification)**：
   - 使用 `Edit` 工具前必须先完整读取目标代码段落，确保 `old_string` 与文件原文逐字逐行完全匹配，防止产生不匹配报错或损坏文件内容。

3. **修改后自动 Review 流程**：
   - **编译/构建检查**：代码编写完成后，自动执行前端与后端构建测试，验证没有打破既有功能。
   - **功能与视觉对齐**：修改完毕后进行自动化与人工视觉 Review，确保 UI 布局契合长亭百川云/牧云控制台风格规范。
   - **不做等价语法改写**：Review 时不要提、更不要顺手做「A 写法换成 B 写法」这类语义相同、没有实际收益的改动（`1+2` 改成 `2+1`、`a == b` 换 `b == a`、等价的 if / 循环 / 类型写法互换）。只有修真实缺陷、可读性明显提升或性能 / 安全有实质变化才动，否则保持原写法，别制造 diff 噪音。

4. **版本权威性与唯一来源准则 (Release-Driven Authority)**：
   - **版本完全由官方 Release 提供**：见头部维护约定第 3 条与 §B.6.5；未经 tag 发布的代码版本一律为开发环境占位（`0.1.0-dev`），线上与测试环境的升级验证必须且只能来源于官方 Release 产物与由 CI 生成的 `manifest.json`，确保版本链路 100% 可追溯。
   - **打 tag 必须按 §B.6.5 执行**：附注 tag（严禁裸 tag / 轻量 tag）、首行 `release: <tag>`、总述 + `### Added/Changed/Fixed/Security` 分段枚举、本地 `make tag-check` 门禁，逐项要求与完整发版流程见 §B.6.5（唯一权威事实源），提交信息规范见 §B.6.6。

5. **操作审计全覆盖 (Audit Coverage)**：
   - **所有改变系统/主机状态的写操作必须记审计**：凡是 `POST/PUT/PATCH/DELETE` 且会产生状态变更的 API（创建/更新/删除配置、启停/部署/回滚应用、签发/续期证书、文件增删改、执行命令、绑定解绑域名、授权变更、删除会话录像等），必须有一条审计记录（谁、何时、做了什么、目标对象、结果、风险等级）。
   - **实现方式**：优先走 `server/internal/api/router.go` 的 `auditMutation()` 中间件——在 `deriveMutationAction` 里为新路由添加规则（action 名、targetType、targetParam、risk、desc）；中间件覆盖不到的单个 handler（如异步任务启动、证据删除）用 `h.recordAudit(...)` 显式记录。中间件的 detail 只能是规则表里的固定文案；handler 若需要把实际目标写进去（例如合并签发要列出源证书 ID），在返回前 `c.Set("audit_detail", "...")`，中间件优先采用它、否则回退 `rule.desc`。
   - **新增写路由必须同步加规则**：`deriveMutationAction` 的规则表是审计覆盖的唯一事实来源；新增任何写操作路由时，必须同时在规则表里加一条，并在 `server/internal/api/audit_coverage_test.go` 的 `TestDeriveMutationActionCoverage` 里加一条用例锁住它。Review 时发现写路由无规则 = 缺陷。
   - **审计文案必须全中文、面向操作而非接口**：审计列表「操作」列与「详情」列对用户必须是中文自然语言——规则的 `desc` 就是详情列展示内容，必须是「部署应用」「续期证书」这类操作描述，**严禁写 `POST /api/v1/apps/:id/deploy` 这类方法+路由原文**（中间件仅在 desc 缺失时兜底）；显式埋点的 detail 同样逐条写中文描述。测试 `TestDeriveMutationActionCoverage` 对全规则表断言 desc 非空，新增规则漏写 desc 会直接测试失败。
   - **操作列中文标签的唯一事实来源**是 `web/src/api/audit.ts` 的 `actionLabels`（action → 中文）、`actionTypeLabels`（`update`/`install`/`join`/`leave` 等短码按 `action:target_type` 精确匹配，如 `update:system` = 上传控制端二进制、`join:network_node` = 加入异地组网）、`targetTypeLabels`（目标类型）、`riskLabels`/`resultLabels`（风险/结果）；`AuditList.vue` 只消费这些映射，**新增 action 码必须同步补标签**，未登记的动作回落展示原始码（Review 时看到英文 action = 漏登记）。
   - **豁免**：纯读（GET）、诊断/分析类（AI diagnose、部署诊断）、机器对机器回调（Agent enroll、应用 webhook 回调）不记审计；失败请求（HTTP >= 400）由中间件自动跳过，显式埋点自行决定。
   - **风险分级**：删除/恢复/签发/授权变更/流量切换类记 `high`；常规增改记 `medium`；登出、连通性测试、告警确认等记 `low`。
   - **CSV 导出口径**：审计导出接口（见 API.md「审计」）导出原始 action 码与字段值（机器消费用），不做中文翻译；中文展示只发生在面板 UI 层。

---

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

1. `AppShell` 的 `RouterView` 用 `KeepAlive` 包裹，`include` 取「仍在页签栏里的视图组件名 + 当前路由的视图名」：

   ```vue
   <RouterView v-slot="{ Component, route: r }">
     <KeepAlive :include="keepAliveInclude">
       <component :is="Component" :key="cacheKeyOf(r)" />
     </KeepAlive>
   </RouterView>
   ```

   必须并上当前路由的视图名：主机详情这类页签是在组件挂载后的异步 `load()` 里才注册的，首屏渲染时 `include` 里还没有它，Vue 会给这次 vnode 打上「不缓存」标记，之后再改 `include` 也救不回来。

2. **每个路由组件必须用 `defineOptions({ name: 'Xxx' })` 声明稳定组件名**，同时在路由表写 `meta.viewName`，两者保持一致。`KeepAlive` 的 `include` 按组件名匹配，`<script setup>` 推断出的 `__name` 在生产构建里可能被压掉，不显式声明缓存就会静默失效。页签可能由 `HostList`、`AlertList` 等处打开而没传 `viewName`，`AppShell` 会按 `route.meta.viewName` 统一回填。

3. **缓存键要带路由参数**。同一个组件在不同参数下必须各自缓存，否则从主机 A 的详情切到主机 B，B 会复用 A 的实例并显示上一台主机的数据：

   ```ts
   function cacheKeyOf(r: RouteLocationNormalizedLoaded): string {
     const id = r.params.id
     return typeof id === 'string' && id ? `${r.name as string}:${id}` : (r.name as string) || r.path
   }
   ```

4. **页签关闭即释放缓存**。`cachedViews` 由页签列表推导，页签一关组件名从 `include` 消失，`KeepAlive` 随即卸载实例并触发 `onUnmounted`——终端断连、定时器清理、图表 dispose 都依赖这一步。不要在页签之外另建缓存清单，两份状态一定会漂移。

5. **页内子页签要写进页签的 `path`**。主机详情的「文件管理 / 资源监控 / 在线终端」是 `?tab=` query，点顶部页签回来时走的是 `tab.path`；不带 query 就会退回默认子页签，正在用的终端随之被卸载。切换子页签时用 `openTab` 把带 query 的完整路径回写到页签上（见 `HostDetail.vue` 的 `rememberSubTab`）。

6. **组件被缓存后仍会收到路由 watch 通知**，那时 `route` 已经指向别的页面。所有依赖 `route.query` / `route.params` 的 watch 都要先确认自己仍是当前路由（`if (route.name !== 'host-detail') return`），否则会把状态重置成默认值。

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
