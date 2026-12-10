> 所属总纲：[AGENTS.md](../../AGENTS.md) | 范围：功能需求（§3.1–§3.6、§3.8–§3.16）与非功能/交付范围（§4–§6）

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

> 本节篇幅较大，独立拆至 [features-apps.md](./features-apps.md)。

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
- **控制端系统状态与核心服务状态**（系统设置 → 系统状态，经 `GET /api/v1/system/health`）：纯内存只读聚合控制端总览（在线/总主机数、版本、运行环境 `os/arch`、启动时间 `started_at`、运行时长 `uptime_seconds`）与 10 个核心服务/后台引擎/扩展集成的实时运行状态（`http` Web 控制台与 API、`agent_grpc` Agent 接入服务、`operator_grpc` 运维隧道服务、`metrics` 资源监控采集、`alert` 告警监控引擎、`auto_healer` 应用健康检查与自愈、`cert_hub` SSL 证书中心、`scheduler` 定时备份与快照调度、`ai` AI 诊断引擎、`network` 异地组网控制面），状态分为 `running` / `disabled` / `degraded`（如面板已开启 SSL 但正式证书无效、存在失败证书、或开启定时备份且最近一次调度报错时标为 `degraded`）。接口完全基于进程内内存状态组装，不触发外部网络探测，且严禁返回 AI Key、组网 AuthKey 或安全入口路径等敏感凭据。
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

