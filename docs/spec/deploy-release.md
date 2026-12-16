> 所属总纲：[AGENTS.md](../../AGENTS.md) | 范围：§B.6 部署、配置、发版流程（§B.6.5）与提交规范（§B.6.6）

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
     - Windows：安装至 `C:\Program Files\Watchman\watchman-agent.exe`，注册名为 `WatchmanAgent` 的计划任务开机启动。**计划任务不直接拉起 agent 二进制，而是运行同目录的看门狗包装脚本 `watchman-agent-watchdog.ps1`**：看门狗每 10 秒轮询 `watchman-agent` 进程，缺失就以隐藏窗口重新拉起。原因是 Agent 在线自升级完成后以 `os.Exit(0)` 退出，Windows 任务计划把「退出码 0」当作成功动作，`RestartOnFailure` 失败重启不会触发；直接挂二进制的任务在升级退出后不会被再次拉起，面板表现为「升级后直接离线」。看门狗同时覆盖升级重启、进程崩溃与开机自启；每次拉起 agent 前从注册表机器级环境变量（`HKLM\SYSTEM\CurrentControlSet\Control\Session Manager\Environment`）刷新 `Path` 与 `DOCKER_HOST`，因为计划任务进程继承的是调度器启动时的旧环境，开机后新装或新加入 PATH 的 docker CLI 不会自动出现在 agent 进程环境里；拼进看门狗单引号字符串的值一律把 `'` 转义为 `''`；看门狗拉起前用 `Test-Path` 判断 `state.json`，Agent 已注册后不再传 `-enroll`；看门狗 `.ps1` 写出后用 `icacls` 去继承并仅授权 SYSTEM 与 Administrators（按 SID，兼容本地化系统）；架构检测同时看 `PROCESSOR_ARCHITECTURE` 与 `PROCESSOR_ARCHITEW6432`（32 位 PowerShell 跑在 ARM64 上时前者为 x86）；卸载时先停任务（停掉运行中的看门狗）、再注销任务，并按命令行特征停掉残留的看门狗 powershell 进程与 agent 进程，再清理目录。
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
| `security.panel_extra_domains` | `system` | `""` | 面板附加域名（逗号分隔，最多 20 个纯域名，用于 Cloudflare 优选/别名访问与 SNI 证书匹配）；需先绑定主域名，对外地址仍锚定主域名；解绑主域名或执行 `-reset-panel-domain` 时一并清空 |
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

