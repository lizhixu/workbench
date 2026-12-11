# 控制端 REST API

> 接口契约的唯一事实源。行为、流程与实现约束见 `AGENTS.md` 对应章节；前端布局与交互见 `DESIGN.md`。
>
> 基础路径 `/api/v1`（另有说明的除外）。表格只列契约（方法、路径、权限、关键入参与返回），不写流程细节。

## 通用约定

- **鉴权**：除 `POST /auth/login`、`POST /hosts/enroll` 与标注「公开」的端点外，均需 JWT。
- **分组权限**：按分组校验 `host_id` 的访问范围。
- **审计**：写操作记审计（规则见 `AGENTS.md` §7）。标注「免审计」的只读/诊断端点不记。
- **角色**：`admin` / `operator` / `viewer`。标注 `adminOnly` 的仅管理员；未标注的写操作一般为 admin + operator。
- **分页**：列表接口用 `?offset=&page_size=`（应用部署历史等个别接口用 `?page=`，见各表备注）。
- **错误**：非 2xx 返回 `{error}`；需要区分原因的接口另带结构化字段（如 `missing_domains`、`warnings`），见各表备注。

## 认证

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| POST | `/auth/login` | `{username, password}` → `{token}` |
| POST | `/auth/logout` | 登出 |
| GET | `/auth/me` | 当前登录用户 |

## 主机

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/hosts?group=&status=&q=` | 主机列表 |
| POST | `/hosts/enroll` | 生成 `enroll_token` + 安装命令（公开）。`install` = Linux 一键脚本，`install_win` = Windows 一键脚本 |
| GET | `/hosts/:id` | 主机详情 |
| DELETE | `/hosts/:id` | 删除主机（admin） |
| PUT | `/hosts/:id/group` | 改分组（admin；多分组传 `groups` 数组） |
| PUT | `/hosts/:id/tags` | 改标签（admin） |
| PUT | `/hosts/:id/billing` | 改计费信息（admin） |
| POST | `/hosts/:id/unbind` | 解绑主机 |
| POST | `/hosts/:id/upgrade` | 升级该台 Agent |
| POST | `/hosts/:id/traffic/correct` | 月流量手动校正（admin）。Agent 须在线，离线 503；旧版 Agent 静默忽略 |

## Docker

`POST /hosts/:id/docker/:op` 的 `op` 透传给 Agent，清单见 `AGENTS.md` §B.7.3。

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/hosts/:id/docker/ps` | 容器列表 |
| GET | `/hosts/:id/docker/images` | 镜像列表 |
| GET | `/hosts/:id/docker/all` | 容器 + 镜像一次往返 |
| GET | `/hosts/:id/docker/system-df` | 深度清理预览（`docker system df`） |
| GET | `/hosts/:id/docker/mirrors` | 取 Docker daemon `registry-mirrors` |
| PUT | `/hosts/:id/docker/mirrors` | 更新 `registry-mirrors` 并 reload daemon |
| POST | `/hosts/:id/docker/:op` | Body `{container, image, args_json?}`。写操作记审计，`rm` / `rmi` / `prune` 为 high risk；`pull` / `run` 下发超时 5 分钟 |
| POST | `/hosts/:id/docker/install-script` | 一键安装 Docker（服务端内置脚本，前端 630 秒超时）。可选体 `{source}`：`auto`（缺省，按主机注册地判定：境内走国内镜像、境外走官方脚本，判定不出退回镜像→官方）/ `official`（仅官方脚本，境外主机用）/ `mirror`（仅国内镜像）；取值走服务端白名单，非法返回 400 |
| POST | `/hosts/:id/system-cleanup` | 系统清理执行。hostWrite 角色，高危审计，5 分钟超时。`categories` 为 `apt_cache/journal/tmp_stale/logs_old`（`apt_cache` 按发行版执行 apt 或 dnf/yum 缓存清理），支持 Debian/Ubuntu 与 RHEL 系，其余系统由 Agent 返回不支持 |

## 系统状态

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/hosts/:id/sysinfo/:kind` | 系统状态。`kind` = `processes` / `ports` / `users` / `logins` / `cleanup`（清理预览）/ `firewall`（防火墙后端、状态与规则，Linux v1） |
| POST | `/hosts/:id/processes/:pid/kill` | 结束进程 |
| POST | `/hosts/:id/firewall/allow` | 放行防火墙端口。Body `{port, protocol?}`（`protocol` = `tcp`/`udp`，缺省 `tcp`）；9090 硬拒；hostWrite 角色，高危审计；重复放行幂等成功 |
| POST | `/hosts/:id/firewall/deny` | 拒绝防火墙端口。Body 同上；9090 硬拒；hostWrite 角色，高危审计；重复拒绝幂等成功 |
| POST | `/hosts/:id/firewall/delete` | 删除防火墙规则。Body `{port, protocol?}`，按端口/协议定位规则删除；hostWrite 角色，高危审计 |

## 监控与告警

> 角色口径：本节**读取**（GET 规则 / 事件 / Webhook / 场景订阅）所有登录角色可用；**所有写操作**（规则增删改、事件确认/删除/清空、Webhook 配置与测试、场景订阅更新）限 admin + operator。

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/hosts/:id/metrics?metric=&from=&to=&live=` | 监控指标 |
| GET | `/hosts/:id/metrics/history` | 监控历史 |
| GET | `/alerts/rules` | 告警规则列表 |
| POST | `/alerts/rules` | 创建告警规则（`type` 支持 `offline`/`online`/`cpu_high`/`mem_high`/`disk_high`/`anomaly`/`probe_latency_high`/`probe_loss_high`）；admin + operator |
| PUT/DELETE | `/alerts/rules/:id` | 告警规则修改 / 删除；admin + operator |
| GET | `/alerts/events` | 消息事件列表（支持可选 `?category=&severity=&status=` 过滤：先在完整事件列表上过滤，再截取最近 200 条，按时间正序返回；`status` 仅接受 `unread` / `resolved`，其他值返回 400；事件含 `category`/`event_type`/`resource_type`/`resource_id`/`resource_name`/`target_route`） |
| POST | `/alerts/events/:id/ack` | 确认单条告警事件；admin + operator |
| POST | `/alerts/events/ack-all` | 全部确认；admin + operator |
| DELETE | `/alerts/events/:id` | 删除告警事件；admin + operator |
| DELETE | `/alerts/events` | 清空告警事件（`?resolved_only=true`）；admin + operator |
| GET | `/alerts/webhook` | 告警 Webhook 配置（`secret` 恒以 `********` 掩码返回；非 admin/operator 角色返回的 `url` 仅保留 `scheme://host`，路径与 query 以 `********` 遮盖——钉钉 access_token、企业微信 key、飞书 hook 路径均等同凭据） |
| PUT | `/alerts/webhook` | 更新告警 Webhook 配置（`min_severity` 只接受 `""`/`info`/`warning`/`critical`，非法值 400）；admin + operator |
| POST | `/alerts/webhook/test` | 测试告警 Webhook；admin + operator |
| GET | `/alerts/scenarios` | 获取 7 大业务域通知场景订阅 |
| PUT | `/alerts/scenarios` | 更新通知场景订阅（`{scenarios: {[key]: {in_app, webhook}}, reset?: bool}`，记入审计）；`reset=true` 先清空全部覆盖值（恢复默认即 `{scenarios: {}, reset: true}`）；与内置默认相同的项不落库（删除该覆盖），只持久化差异项；`backup.restore_result` 的 critical 事件在读取覆盖值之后强制推送 Webhook；admin + operator |

## 安全扫描

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| POST | `/hosts/:id/scans` | 发起扫描 |
| GET | `/hosts/:id/scans/latest` | 最新扫描结果 |
| GET | `/scans` | 扫描报告列表 |
| GET | `/scans/:id` | 单条扫描报告 |

## 终端

数据走 WS，见文末 WebSocket 一节。

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| POST | `/hosts/:id/terminals` | 创建终端会话 → `{session_id, ws_url}` |
| POST | `/hosts/:id/terminals/:sid/share` | 终端会话分享 |
| GET | `/terminals/share/:token` | 分享信息（公开） |
| DELETE | `/terminals/:sid` | 关闭终端会话 |
| GET | `/sessions?host_id=&from=&to=` | 会话历史 + 录像 |
| GET | `/sessions/:id` | 单条会话 |
| GET | `/sessions/:id/recording` | 会话录像 |
| DELETE | `/sessions/:id` | 删除会话 |

## 文件

上传 / 下载走 WS（大文件分片 + 断点续传）。

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/hosts/:id/files?path=` | 列目录 |
| GET | `/hosts/:id/files/stat?path=` | 单文件 stat |
| GET | `/hosts/:id/files/download?path=` | 下载文件 |
| GET | `/hosts/:id/files/content?path=&offset=&length=` | 读文件内容（默认前 8KB，上限 1MB，只读） |
| POST | `/hosts/:id/files/mkdir` | 建目录 |
| POST | `/hosts/:id/files/move` | 移动 |
| POST | `/hosts/:id/files/copy` | 复制 |
| POST | `/hosts/:id/files/upload` | 上传文件 |
| DELETE | `/hosts/:id/files` | 删除文件 / 目录 |
| POST | `/hosts/:id/files/chmod` | `{path, mode}`，mode 0–07777 |
| POST | `/hosts/:id/files/compress` | `{path}` → `{archive, size}`，tar.gz，服务端等 120 秒 |

## 推送命令

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| POST | `/hosts/:id/exec` | 单台执行命令 |
| POST | `/hosts/batch-exec` | 批量执行命令。Body `{host_ids, command, shell, timeout_sec}`；`host_ids` 自动去重（空列表 400），整批共享截止时间 `timeout_sec + 30s`（缺省 120s、上限 900s），未回执主机返回 `error=timeout` 行 |
| GET/PUT | `/policy/command` | 命令执行策略 |
| GET | `/policy/command/audit` | 命令策略审计 |

## 分组 / 用户 / 常用命令

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/groups` | 分组列表 |
| GET | `/groups/:id` | 单个分组 |
| POST | `/groups` | 创建分组（admin） |
| PATCH | `/groups/:id` | 修改分组（admin） |
| DELETE | `/groups/:id` | 删除分组（admin） |
| GET | `/groups/:id/users` | 分组已授权用户 |
| POST | `/groups/:id/users` | 授权用户（admin） |
| DELETE | `/groups/:id/users/:username` | 取消用户授权（admin） |
| GET | `/me/groups` | 当前用户所属分组 |
| POST | `/users` | 创建用户 |
| PUT | `/users/:username/password` | 改密码（admin） |
| PUT | `/users/:username/role` | 改角色（admin） |
| POST | `/users/:username/reset-password` | 重置密码（admin） |
| DELETE | `/users/:username` | 删除用户（admin） |
| GET/POST/PATCH/DELETE | `/commands` | 常用命令库 |
| POST | `/commands/:id/use` | 使用常用命令 |

## 设置

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/me/settings` | 当前用户设置（`data` + `schema` + `stored_keys`），作用域 user |
| PUT | `/me/settings` | `{data: {key: value}}` 部分更新，原子校验；落盘失败不污染内存 |
| GET | `/settings` | 全局设置（admin），作用域 system；响应另含 `panel_http_port` = 面板当前实际监听端口 |
| PUT | `/settings` | `{data: {key: value}}` 部分更新（admin）。写 `security.panel_domain` 时支持同次携带证书原子绑定或自动匹配证书中心可用证书并启用 HTTPS；写 `security.panel_http_port`（0 = 跟随 `-http`，80/443 拒绝）时先 `net.Listen` 绑定新端口，成功才落库并原子热切换监听、失败返回 400 且不落库；响应带 `panel_http_port` = 切换后实际生效端口 |

键命名空间（点分）：`appearance.theme_mode`、`appearance.show_tips`、`terminal.theme`、`terminal.default_shell`、`terminal.font_family`、`terminal.font_size`、`terminal.cursor_blink`、`terminal.scrollback`、`navigation.default_host_tab`、`files.default_path`。

秘密（AI key / Git token 等）不进统一设置，留在各自专用存储。

## 审计

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/audit?user=&action=&from=&to=` | 审计日志查询 |
| GET | `/audit/export` | 导出审计日志 |

## AI

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET/PUT | `/ai/config` | AI provider / 模型 / 开关 / 限速。GET 中 `api_key` 恒为掩码哨兵 `********`；PUT 传哨兵 = 保留原密钥 |
| POST | `/ai/config/key` | 明文查看已保存的 AI API Key（adminOnly，审计 `ai_config_key_reveal` / high） |
| POST | `/ai/models` | 探测端点可用模型列表（OpenAI 兼容 `/models` / Ollama `/api/tags`；只读诊断、免审计；表单当前值可直接探测，未保存也可测；空值与密钥哨兵回落已保存配置；模型字段下拉选择或手动输入） |
| GET/POST | `/ai/chat` | 自然语言问答（tool calling；响应含 trace 调用步骤与 usage token 量） |
| POST | `/ai/nl2command` | 自然语言转命令（带 `host_id` 上下文） |
| POST | `/ai/app-draft` | 需求描述 → 创建应用表单草稿（服务端消毒，不创建；响应含事实补齐的 env / volumes 与 sources 参考来源、trace 调用步骤与 usage token 量） |
| POST | `/ai/app-chat` | 创建页对话辅助（携带表单快照，可返回 `form_patch` 草稿，patch 同样经事实补齐并带 sources、trace 调用步骤与 usage token 量） |
| POST | `/ai/analyze-exec` | 执行结果分析 |
| POST | `/ai/diagnose` | 诊断 |
| POST | `/ai/plan` | 运维计划 |
| POST | `/ai/scan-report` | 扫描报告解读 |
| POST | `/ai/scan-report/followup` | 扫描报告追问 |
| POST | `/ai/test` | 模型连通性测试 |
| POST | `/ai/ops-report` | 生成运维报告 |
| GET | `/ai/ops-reports` | 运维报告列表 |
| GET | `/ai/ops-reports/:id` | 单条运维报告 |

## 凭据保险库

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET/POST | `/vault/credentials` | 凭据列表 / 创建 |
| GET/PUT/DELETE | `/vault/credentials/:id` | 单条凭据读写 / 删除 |
| POST | `/vault/credentials/:id/secret` | 查看凭据密钥明文（仅管理员，高危审计 `vault_secret_reveal`；常规响应仍不回显密钥） |

## 应用中心

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/apps` | 应用列表（全部来源统一管理） |
| POST | `/apps` | 创建应用（创建即自动入队首轮部署；支持可选 `adopt_container` / `adopt_compose_project` 接管主机既有容器或 Compose 栈并在首轮部署安全切换与留存 `-prev` 快照）。`source_type=template` 时 `template_params` 先用与部署相同的 `ResolveTemplate` 校验，必填缺失 / `SERVER_URL` 非法 / DERP 地址非法返回 400 且不落库 |
| GET | `/apps/catalog` | 内置模板目录（声明式 Catalog） |
| GET | `/apps/:id` | 应用详情 |
| PUT | `/apps/:id` | 部分更新（PATCH 语义）：未提交的键保持原值，显式 `false` / `""` / `{}` 才清空。`host_id` / `source_type` / `container_name` 不可改；镜像地址仅 `image` 来源可改；Git 仓库/分支/凭据/构建配置与 `image` 的 `registry_vault_id`/`ci_repo`/`auto_deploy` 均可通过该接口更新。`template_params`（`{KEY: value}` 全量替换）仅 `template` 来源可传，保存前用与部署相同的 `ResolveTemplate` 校验（必填缺失 / server_url 非法 / DERP 地址非法返回 400），改完需重新部署生效；非 `template` 来源传入返回 400 |
| DELETE | `/apps/:id?purge=` | 删除应用（可选清除容器、镜像与 `/var/lib/watchman/apps/:id` 工作目录） |
| POST | `/apps/:id/deploy?force=` | 触发部署（`force=true` 支持终止在途任务并重新部署） |
| POST | `/apps/:id/upgrade` | 升级应用：先拉取最新镜像再重新部署（单条部署记录，`trigger=upgrade`；见 `AGENTS.md` §3.7「应用升级」） |
| POST | `/apps/:id/deployments/cancel` | 终止当前正在进行的部署任务 |
| POST | `/apps/:id/rollback` | 版本回滚（`git` 按 `commit_hash`、`raw_compose` 按 `compose_content`、`image` 按 `image_ref` 快照） |
| POST | `/apps/:id/stop` | 停止（Compose 应用整栈：`docker compose -f … -p watchman-<id> stop`，文件缺失/解析失败按 `com.docker.compose.project` label 回退） |
| POST | `/apps/:id/start` | 启动（Compose 应用同上，整栈 `start`） |
| POST | `/apps/:id/restart` | 重启（Compose 应用整栈 `restart`，只重启正在运行的服务；失败同样按 label 回退）。启停响应为 `{ok, output, stderr?, relay_warning?}`：`ok=false` 表示两条路径都失败，`stderr` 含 compose 与回退两段原因 |
| POST | `/apps/:id/migrate` | 跨主机迁移 `{target_host_id, migrate_volumes?, clean_source?}`；同步校验后 202 返回 Deployment（`trigger=migrate`），失败自动回滚源主机 |
| POST | `/apps/:id/migrate/precheck` | 只读预检 `{target_host_id}` → `{agent_online, docker_running, s3_ready, s3_bucket, volume_count, port_conflicts, warnings}`；读组、免审计，问题只以 `warnings` 上报 |
| GET | `/apps/:id/deployments` | 部署历史（分页；列表不含 `build_log`，正文走单条接口） |
| GET | `/apps/:id/deployments/:depID` | 单条部署记录。运行中时 `build_log` 叠加引擎内存缓冲（实时日志） |
| GET | `/apps/:id/triggers` | 应用最近推送 / CI 触发动态（最新 30 条，含 `triggered` / `skipped` / `rejected` 状态及具体跳过/拒绝原因；只读，免审计） |
| POST | `/apps/:id/deployments/:depID/diagnose` | AI 排障 |
| GET | `/apps/:id/status` | 应用状态（Compose 应用按项目 label 聚合多容器状态：`running` / `degraded` / `exited` / `missing`，从未部署映射为 `undeployed`；Windows 主机返回 `state=unknown` + `unsupported`，见 `AGENTS.md` §3.7） |
| GET | `/apps-status` | 全部应用状态批量快照 `{data: [AppStatus]}`，字段与 `/apps/:id/status` 完全一致（同一 `appStatusOf` 实现），服务端并发上限 8 台摊平；应用中心列表轮询用它，避免逐台串行请求堆叠。放在顶层而非 `/apps/status` 是因为与 `GET /apps/:id` 的通配段冲突 |
| PUT | `/apps/:id/proxy` | 绑定域名（全量替换；缺证书的域名先按 HTTP 生效，管理员可后台签发并自动升级 HTTPS，见下） |
| DELETE | `/apps/:id/proxy` | 解绑（同时清理应用主机与网关主机配置） |
| GET/POST | `/apps/webhook/:token` | 应用级通用 Webhook 触发器（token-in-path 或 `Authorization: Bearer <token>` 鉴权，安全入口豁免）：`git` 来源校验分支与 `watch_paths` 后触发构建（`trigger=webhook`）；`image` / `raw_compose` 来源支持 CI 触发镜像升级（免 `branch` 校验，可传 `{tag?, image?, actor?}` 仅允许同镜像仓库切换 tag，`trigger=ci` 或 `webhook`），全部结果写入应用触发动态 |
| POST | `/apps/:id/actions/setup` | 通过 GitHub App 一键写入 Actions Secrets（默认 `<前缀>WEBHOOK_URL` / `<前缀>WEBHOOK_TOKEN`，前缀见 `secret_prefix`，缺省 `WATCHMAN_`；admin 可选 `include_registry_secrets` 附带 `REGISTRY_USERNAME` / `REGISTRY_PASSWORD`）并提交工作流文件（默认 `.github/workflows/watchman-deploy.yml`，见 `workflow_path`）`{repo?, branch?, dockerfile?, workflow_path?, secret_prefix?, build_args?, write_secrets?, write_workflow?, overwrite_workflow?, include_registry_secrets?}`；`dockerfile` 为仓库相对路径（默认根目录 Dockerfile，生成的工作流在构建步骤写 `file:`），绝对路径或含 `..` 返回 400；`build_context` 为工作流构建步骤的 `context:`（仓库相对目录，缺省沿用应用自身的 `build_context`，仍为空时取 `.`），子目录 Dockerfile（如 `edge/Dockerfile`）必须同时给对应目录（`edge`），否则 Dockerfile 里相对自身目录的 `COPY` 会在 runner 上解析到仓库根并报 `"/scripts": not found`；绝对路径或含 `..`、反斜杠返回 400；`workflow_path` 必须位于 `.github/workflows/` 下且为 `.yml` / `.yaml` 单文件（禁空格、反斜杠、`..`、子目录），缺省上面的默认值，返回 409 时才该按此改名；`secret_prefix` 大写后须匹配 `^[A-Z][A-Z0-9_]{0,40}$` 且不得以 `GITHUB_` 开头，缺尾 `_` 自动补齐，缺省 `WATCHMAN_`——同仓库部署多个应用时各用各的前缀，否则后一个会覆盖前一个的 webhook 地址；`build_args` 为多行 `KEY=VALUE`（跳过空行与 `#` 注释，最多 50 条），写进工作流的 `with.build-args`，用于 Dockerfile 默认国内源、境外 runner 改官方源的场景；缺失 App 写权限返回 403 并附 `needs_permission_upgrade` / `missing_permissions` / `settings_url`；目标文件已存在且未传 `overwrite_workflow` 返回 409；高危审计 `app_actions_setup` |
| POST | `/apps/:id/headscale/preauthkey/apply` | 把生成（或粘贴）的预授权密钥写成组网全局预设 `{key}`：密钥须匹配 `^[A-Za-z0-9]{2,16}-auth-[A-Za-z0-9_-]{8,}$`（否则 400，与生成解析兜底规则一致，避免错误粘贴静默废掉「一键入网」），仅 `template_id=headscale` 可用（否则 400），组网存储未接线返回 503；成功返回 `{data: {auth_key_set: true, control_plane_url, app_server_url, server_url_match}}`——后两者按 host 比对组网控制面地址与本应用 `template_params.SERVER_URL`（scheme/端口差异不算不同，任一为空视为未知返回 `true`），不一致时**仍写入**并在 `server_url_match=false` 中如实回传，供前端提示「密钥由本应用签发、组网指向另一实例」；只改 `auth_key`、不动控制面地址，因此不触发控制面探测；高危审计 `app_headscale_preauthkey_apply` |
| POST | `/apps/inspect-image` | 镜像元数据免拉取只读探测 `{image, registry_vault_id?}` → Registry V2 / OCI 真实端口 / 环境变量 / 卷 / 启动命令；支持选填私有仓库 Vault 凭据（Basic / Bearer 令牌交换），探测失败返回 HTTP 200 `{data: null, error}` 防止代理网关拦截 502 |
| POST | `/apps/inspect-repo` | GitHub 仓库探测 `{repo_url, branch?, auth_vault_id?, build_context?}` → 目标/默认分支、Dockerfile / Compose / `.env.example` 解析（只读，按 `Vault > GitHub App 安装令牌 > 公开匿名` 取数，探测失败返回 HTTP 200 `{data: null, error}`） |
| POST | `/apps/inspect-container` | 主机既有 Docker 容器只读探测 `{host_id, container}`（仅 admin/operator，受频控，免审计，失败返回 HTTP 200 `{data: null, error}`）→ 联合 `docker inspect` + 本地 `docker image inspect` 对比剔除镜像固有 ENV 与默认 `Cmd`/`Entrypoint`/`WorkingDir`，识别内部挂载与外部 Compose 栈，按需推荐 `image` 或自动合成自包含 `compose_content`（绝对挂载路径 + `external: true` 命名卷/外部网络），并检测重复纳管 |
| POST | `/apps/:id/headscale/preauthkey` | 在 Headscale 模板应用容器里生成预授权密钥 `{user?, reusable?, expiry?}`，分三步在应用主机执行：① `users create <user>`（用户已存在视为成功）② `users list -o json` 按 name 精确匹配取 **数值用户 ID**（`preauthkeys create --user` 的 flag 是 uint64，不收名字；解析不到即 502，不猜 ID）③ `headscale preauthkeys create --user <id> [--reusable] --expiration <dur>`（缺省 `watchman` / 可复用 / `24h`；flag 是 `--expiration`，headscale 自身默认 1h/一次性故始终显式传值）；无 shell 的 distroless 镜像按 `docker inspect -f '{{.Path}}'` 取真实二进制（`/ko-app/headscale`）执行，容器不存在/未运行时输出可读原因而非 Docker 报错；用户名须匹配 `^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`、有效期仅 `1~5 位数字 + s/m/h/d`（`d` 在服务端换算成 `N*24h` 再下发——`--expiration` 是 Go duration，本身没有 `d` 单位，直接透传会被 CLI 拒绝），非法 400 且不执行命令；仅 `source_type=template` 且 `template_id=headscale` 可用（否则 400），Windows 主机 400，Agent 离线 503；返回 `{data: {key, user, user_id, reusable, expiry, container}}`（`expiry` 为实际下发的归一值，如请求 `7d` 返回 `168h`），密钥**只回显不落库**（是否写入组网预设由调用方决定）；命令非零退出或输出中解析不到 `hskey-auth-…` / `tskey-auth-…` 返回 502 并附输出摘要（stdout 与 stderr **分开解析**：`users list -o json` 只读 stdout，stderr 上的版本/弃用提示不会污染 JSON；密钥兜底解析也要求 token 含 `-auth-` 片段，绝不把日志行当密钥回显）；高危审计 `app_headscale_preauthkey` |

### 应用中心：域名绑定（`PUT /apps/:id/proxy`）

Body `{domains: [{domain, cert_id?, https?, force_https?}], mode: local|gateway, gateway_host_id?, upstream?, websocket?, auto_issue?, account_id?, challenge?, merge_cert_id?, separate_certs?}`（兼容旧单值 `domain` / `cert_id`）。

- **绑定不要求证书**：缺证书不再是错误，域名先按纯 HTTP（仅 80）生效，响应 200。
- `cert_id` 省略 / 空 = 服务端按域名自动匹配当前可用证书并在保存时物化具体 ID（`auto=true`）；没有可用证书则留空（该域名只渲染 80）。
- `https` 省略 / 开 = 启用 HTTPS（有证书渲染 443，无证书先 80）；`false` = 仅 HTTP，**不匹配也不签发**证书，`force_https` 一并忽略。
- `force_https` 省略 / 关 = 80 直接明文访问；开 = 80 跳转 https（仅在该域名渲染 443 块时生效）。
- `auto_issue: true` 且调用者角色为 admin 时，对启用 HTTPS 但无可用证书的域名，服务端**在响应返回后后台签发**，成功后自动把该批绑定重放为 443：
  - 未传 `merge_cert_id` 且未传 `separate_certs: true` 时，使用 `StartBindIssueTask` 新签一张多 SAN 证书（ID 由域名集合派生，同一批域名重试覆盖同一条记录）；
  - 传入 `separate_certs: true`（且无 `merge_cert_id`）且缺失域名 ≥2 时，为每个缺失域名分别调用 `StartBindIssueTask` 各自独立签发一张单域名证书（`task_ids` 记录全部任务），全部成功后自动升级为 443；
  - 传入 `merge_cert_id`（与 `separate_certs` 互斥，同时传入返回 400）时，将缺失域名并入该证书已有 SAN（去重并集 ≤ 100）后走 `StartReissueTaskWithForward` **原地扩签同一证书**：要求 `merge_cert_id` 必须是当前应用已绑定的可自动续签 ACME 证书（非手动上传/手动 DNS-01/IP 证书、非 pending/failed/renewing、合并后含通配符时拒 `http-01`），扩签期间原域名继续由旧材料提供 HTTPS（零中断），成功后自动回推所有服务主机并升级新域名至 443。
  - 签发参数 `account_id`（缺省优先沿用合并目标证书账户，否则取默认 ACME 账户）、`challenge`（`auto` / `http-01` / `dns-01`，`dns-01-manual` 拒绝）。非管理员或未开启则保持 HTTP。
- 响应 200 `{domains, mode, upstream, missing_domains, pending?, message?, warnings?}`；`missing_domains` 为"启用了 HTTPS 但当前没有可用证书"的域名清单，`pending` 为 `{domains, mode, gateway_host_id?, upstream?, account_id?, challenge?, merge_cert_id?, separate_certs?, task_id?, task_ids?, status: issuing|failed, error?, created_at, updated_at?, serving_host_id?}`，即已受理的后台签发意图（也持久化在应用 `proxy_pending` 里，供详情页展示与重试）。
- 显式 `cert_id` 仍严格校验存在性 / SAN 覆盖 / 材料（400 / 409）；显式过期证书仍允许保存。
- 同域名同模式重复保存复用同一个 pending，不重复下单；仅改动了该批域名之外的内容（例如无关的 websocket / upstream 保存）也保留原 intent，签发成功仍会自动升级；域名集 / 模式 / 网关 / upstream / `https` 有变则新请求取代旧 intent。
- `auto_issue` 的 `challenge`（未知值 / `dns-01-manual`）与显式不存在的 `account_id` 在落地前校验 → 400（不会出现"绑定成功了但签发没起来"的模糊结果）；未配置任何 ACME 账户不阻断绑定，按 HTTP 生效并在 `warnings` 说明。
- 解绑（`DELETE`）清空 `proxy_pending`，但已在跑的 ACME 订单无法中途取消，仍可能在该域名集合对应的证书记录上落最终结果。
- 绑定前自动保障系统托管反代容器（`ensureProxyNginx`，见 `AGENTS.md` §3.7）：Windows 主机 400；Docker 不可用 / 80–443 被占 / 镜像拉取失败 → 409 分类提示；其余保障失败 500 + 日志摘要。

### 应用中心：挂载卷备份

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/apps/:id/volumes` | 应用当前挂载卷清单。单容器取声明卷并补挂载点，Compose 取 Agent 在线动态发现；动态发现失败且静态解析无结果时返回错误而非空列表；每条含 `source_kind`（`dir` 目录 / `file` 单文件 bind / 空=未探测），供前端区分「宿主机目录 / 宿主机文件」；只读 |
| GET | `/apps/:id/volume-backups?volume=&offset=&page_size=` | 挂载卷备份归档列表（登录即可；含 `last_restore_at` / `status` / `error` 与 `s3:{ready, target_id, target_name, bucket}` 去向块） |
| POST | `/apps/:id/volume-backups` | 备份挂载卷。202 异步；见下 |
| GET | `/apps/:id/volume-backups/:archiveID/download` | 下载归档（只读、免审计；仅 success，302 到 15 分钟预签名 S3 GET，目标已删除 410） |
| POST | `/apps/:id/volume-backups/:archiveID/restore` | 恢复归档（仅 success；下载 S3 归档并校验 SHA256 后停机 → 安全副本 → 解压 →（重）启动） |
| DELETE | `/apps/:id/volume-backups/:archiveID` | 删除归档（含 S3 对象与宿主暂存 / 安全副本；running 归档 409） |
| POST | `/apps/:id/volume-backups/upload-scan` | 上传并识别备份文件（multipart 多 file，≤10 份，单份 2GB 上限；流式落盘时服务端算 SHA256，扫 tar 内容自动识别每份文件的目标挂载卷，返回识别 / 暂存结果供确认） |
| POST | `/apps/:id/volume-backups/upload-commit` | 确认配对并批量恢复。Body `{pairs: [{archive_id, specs[]}]}`，≤10 对，202 异步 |
| GET | `/volume-uploads/:token` | Agent 一次性下载上传文件（公开、无 JWT，token 即凭证；安全入口豁免） |

`POST /apps/:id/volume-backups` 的 Body：`{volumes?: string[], note?≤200 字, target_id?, consistency_mode?, retention?}`。

- 归档直传页内所选 S3 目标；`target_id` 省略时回落默认目标，两者皆无 400；未知 `target_id` 400。
- 仅已声明卷。`retention` 缺省 / 0 = 手动备份不裁剪，显式 1~100 才按窗口裁剪。
- 卷忙 / 部署中 409、Agent 离线 503。

## GitHub App

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/github-app/status` | App 配置与安装概览（`configured` / `app_id` / `slug` / `webhook_url` / `installations`（含 `permissions`） / `degraded_repos`（失去 App 覆盖的私有仓库：`full_name` / `reason` = `installation_removed` \| `repository_removed` / `removed_at`，供应用详情与代码源集成页提示重新安装或配置凭据） / `actions_permissions_required`） |
| GET | `/github-app/installations/repos` | 全部未暂停安装的仓库清单（App 令牌取数，按最新推送倒序，包含 `installation_id` / `account` / `account_type` / `full_name` / `private` / `description` / `default_branch` / `language` / `pushed_at`） |
| GET | `/github-app/repos/:owner/:repo/branches` | 仓库分支（App 令牌取数；不在安装范围 404） |
| POST | `/github-app/manifest` | 生成 Manifest（`name` 可空 → 自动生成唯一名；`state` 内存 15 分钟过期；申请 `contents:write`、`metadata:read`、`workflows:write`、`secrets:write`） |
| POST | `/github-app/manifest/exchange` | 验 `state` 后换 code 落盘（私钥可用性校验） |
| POST | `/github-app/config` | 手动填写 App ID / 私钥 / Webhook Secret（私钥可用性校验） |
| POST | `/github-app/installations/sync` | 同步安装与仓库清单 |
| DELETE | `/github-app` | 断开（清配置与安装） |
| POST | `/github-app/webhook` | 公开端点（HMAC-SHA256 验签、恒时比较、delivery 去重、body 4MB 上限；未配置 503；ping 200；仅 `refs/heads/` 分支推送触发，tag 跳过；按 `full_name` 匹配应用，`trigger=github-app`，触发与跳过结果均记入应用触发动态） |

## 按需运维隧道

控制面。数据面走 `-opgrpc` 端口的 OperatorService。

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| POST | `/hosts/:id/tunnels` | 在目标主机上开启隧道 |
| GET | `/hosts/:id/tunnels` | 该主机的隧道列表 |
| DELETE | `/hosts/:id/tunnels/:tid` | 关闭隧道 |
| GET | `/tunnels/client-info` | CLI 引导信息 `{enabled, endpoint, cli{各平台 Release 直链}}`；authed 读、免审计；`enabled` 反映数据面监听器真实状态（启动失败 fail-closed 置假） |
| GET | `/tunnels/mine` | 当前用户活动隧道腿（`conn_id` / 目标 / 建立时间 / 空闲秒）；authed 读、免审计 |
| DELETE | `/tunnels/mine/:id` | 强制关闭本人的隧道腿（服务层按用户名过滤，只能关自己的）；写组 + 审计 `op_tunnel_close` |

## 动态组网与网络拓扑

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET/PUT | `/network/config` | 组网配置（含 `netfilter_mode`: `auto\|on\|nodivert\|off`，默认 `auto`，非法值返回 400）；PUT 保存 Headscale 地址时先做格式校验与可达性探测（5 秒），不通返回 400 + `code: control_plane_unreachable`，传 `force=true` 可强制保存；地址变更后已入网在线节点标记需重新加入 |
| GET | `/network/control-plane/health` | 控制面健康探测（只读免审计）：`{server_url, reachable, is_headscale, latency_ms, checked_at, error}`；TCP 通 + 匿名指纹命中即确认是 Headscale——先 `GET /health`（免认证存活端点，与版本无关，要求 200 且响应 JSON 含 `databaseConnectivity` 或 `status: "Pass"` 特征，排除普通 200 `/health` 服务），未通过再退 `GET /key?v=<能力版本>`（Headscale 的 Noise 公钥端点，必须带 `v`：裸 GET 返回 400「capability version must be set」，漏带 `v` 会把真实 Headscale 误判为「不是 Headscale」），任一确认即 `is_headscale=true` |
| GET | `/network/nodes` | 组网节点列表（节点带 `server_url` / `needs_rejoin`：上次加入的登录服务器地址与控制面变更后是否需重新加入） |
| GET | `/network/nodes/:id` | 单个节点 |
| POST | `/network/nodes/:id/check` | 节点连通检查 |
| POST | `/network/nodes/:id/install` | 节点安装组网客户端（异步：立即返回 `202 {task_id, status:"running"}`，轮询任务接口取结果） |
| POST | `/network/nodes/:id/join` | 选中主机加入组网（可选 `netfilter_mode`，缺省继承全局配置；Linux 且为 `auto` 时入网前自动探测 `/etc/resolv.conf`、`/run/systemd/resolve/resolv.conf` 与主路由表是否使用 `100.64.0.0/10`，普通节点检测到冲突自动传 `--netfilter-mode=off`，子网广播/出口节点保持 `on` 并回告警，无冲突传 `on`；探测失败不传该旗标并在任务 `warning` 回「CGNAT 探测失败，未调整 netfilter 模式」；网关（`via`）落在该网段同样算冲突；Windows 主机（按 OS 判定）忽略该旗标；异步：立即返回 `202 {task_id, status:"running"}`，轮询任务接口取结果；成功回 `ip` / `previous_ip` / `ip_changed`；加入前先探测登录服务器可达性，不通直接 400 + `code: control_plane_unreachable`，不下发任务；加入失败时若输出含取控制密钥失败，detail 前附控制面不可达提示） |
| GET | `/network/nodes/:id/tasks/:taskId` | 组网任务状态（`{task_id, host_id, kind, status: running\|success\|failed, message, detail, warning, netfilter_mode, ip, previous_ip, ip_changed, duration_ms}`；只读免审计；结果保留 10 分钟） |
| POST | `/network/nodes/:id/leave` | 节点离开组网 |
| POST | `/network/nodes/:id/ping` | 节点间 ping |
| GET | `/network/nodes/:id/mesh-ip` | 只读实时探测主机组网 IP（live 优先、缓存兜底，返回 `source: live\|cache\|""`）；挂 authed 读分组、免审计 |

## 快照备份（任务 / S3 目标）

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET/POST | `/backups/jobs` | 备份任务列表 / 创建 |
| PUT/DELETE | `/backups/jobs/:id` | 备份任务修改 / 删除 |
| POST | `/backups/jobs/:id/run` | 立即执行备份任务 |
| GET | `/backups/jobs/:id/archives` | 任务归档历史 |
| POST | `/backups/jobs/:id/archives/:archiveID/restore` | 从归档恢复 |
| DELETE | `/backups/jobs/:id/archives/:archiveID` | 删除归档 |
| GET/POST | `/backups/s3-targets` | S3 存储目标列表 / 创建 |
| PUT/DELETE | `/backups/s3-targets/:id` | S3 目标修改 / 删除 |
| POST | `/backups/s3-targets/:id/test` | 测试 S3 目标连通 |

## 系统备份 / 恢复 / 升级

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/version` | 服务端版本（server 构建信息 + `agent_target_version` + `agent_manifest` + `upgrade_pubkey` + `public_url` + `timezone`） |
| POST | `/system/backup` | 导出 SQLite / 配置 / 录像打包 |
| POST | `/system/restore` | 从备份恢复（离线运维操作） |
| GET | `/system/backups` | 控制端备份列表 |
| GET | `/system/backups/:name/download` | 下载备份归档 |
| DELETE | `/system/backups/:name` | 删除控制端备份 |
| POST | `/system/backups/:name/restore` | 从指定备份恢复 |
| GET | `/system/health` | 控制端自检与核心服务状态。返回 `ok`、`agents`、`online_agents`、`version`、`agent_latest_version`、`os`、`arch`、`started_at`、`uptime_seconds` 与 `services[]`（`key`/`name`/`category`/`status`/`endpoint`/`detail`，纯内存非阻塞组装，不含密钥） |
| GET | `/system/check-update?force=&beta=` | 查询官方 Release 最新版本、更新日志与升级包（带通道与缓存） |
| POST | `/system/online-upgrade` | 控制端一键在线自升级（下载官方包、校验 SHA-256、原子替换、维护握手平滑重启） |
| POST | `/system/upgrade` | 离线上传 watchman-server 单二进制升级（multipart `file`，可带 `sha256`） |
| POST | `/system/upgrade-agents` | 批量升级 Agent |
| POST | `/system/restart` | 控制端平滑重启（广播维护预告，保护全网 Agent 零误报） |

控制端备份与恢复另有异步任务模式接口（见 `AGENTS.md` §3.12「控制端备份与恢复工程约定」）：

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/system/backups/status` | 备份 / 恢复任务阶段与终态（admin） |
| GET/PUT | `/system/backups/policy` | 定时备份策略（admin） |
| DELETE | `/system/restore/pending` | 取消待恢复任务（admin） |

## 证书中心

写操作 admin；读操作所有登录角色可见。

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/certs` | 已签发证书列表（每行带服务端派生字段 `source=acme\|manual_dns01\|manual_upload`、`account_name`、管理员备注 `remark`） |
| GET | `/certs/:id` | 单张证书 |
| GET | `/certs/presets` | ACME 机构预设目录地址 |
| GET | `/certs/cover?domain=<d>` | 覆盖探测（只读）：`{covered, usable, reason?, cert?{id, domains, source, account_name, not_after}}`。复用 `FindByDomain` 同源匹配（精确 SAN 或通配符覆盖子域名）；`usable` 仅当前可用证书为真，`reason` 说明过期 / 未生效 / 缺私钥；PEM 剥离；登录即可、免操作审计；非法 / 空 / 通配符域名 400 |
| GET | `/certs/:id/detail` | 证书详情（只读）：现场解析证书链 leaf（序列号 / SHA-256 指纹 / 密钥与签名算法 / 链张数）、用途反查（面板绑定 / 兜底、应用域名匹配）、`chain_pem` 仅公钥链 |
| GET | `/certs/:id/download` | 下载公钥链附件 `<主域名>.crt`（仅公钥链、不打包私钥；登录即可、只读免操作审计；浏览器导航下载走 `?token=` 查询参数惯例） |
| POST | `/certs/:id/key` | 查看私钥明文 `{data:{key_pem}}`（adminOnly + 审计 `cert_key_reveal` / high；常规响应一律剥离私钥，本端点是唯一显式出口） |
| POST | `/certs/accounts/:id/key` | 查看 ACME 账户 EAB HMAC Key 明文 `{data:{eab_hmac_key}}`（adminOnly + 审计 `cert_account_key_reveal` / high；常规响应只给掩码，本端点是唯一显式出口；账户未配置 EAB 返回 404） |
| POST | `/certs/issue` | ACME 签发 `{domains[], account_id?, challenge?, proxy_host_id?}`。异步，202 受理返回 `{ok:true, task_id, cert_id, message}`；`challenge`：`""` 自动 / `"http-01"` / `"dns-01"` / `"dns-01-manual"`，显式指定后不再自动回退；`proxy_host_id` 指定域名流量落地的服务主机（local=应用主机 / gateway=网关主机），http-01 签发期间在该主机临时下发 ACME 转发 vhost（`/.well-known/acme-challenge/` 反代回控制端、订单结束自动清理），使 CA 能按域名解析走到真实服务主机完成验证——应用绑定流程传入；未传时对已绑定域名自动按绑定关系解析服务主机，其余保持控制端本地 :80 应答 |
| POST | `/certs/merge` | 合并签发多张已有域名证书 `{source_cert_ids[], account_id?, challenge?, remark?}`（adminOnly + 高危审计 `cert_merge`）。要求 ≥2 张已签发、非 pending/failed/renewing 且不含 IP 的证书，去重并集 SAN 2~100（含通配符禁 `http-01`、不支持 `dns-01-manual`）；202 受理 `{ok, task_id, cert_id, domains, source_cert_ids, affected_apps, warnings?, data}`（`affected_apps` 为受理时按当前绑定预估，实际切换结果以后台任务日志为准）；签发成功后先自动把所有源证书关联的应用 `DomainBinding.CertID` 切换至新证书（同时更新匹配的 `proxy_pending` 引用）再触发 `RepushAppCerts` 批量推主机并 reload Nginx，**所有旧证书原样保留由管理员手动删除**；命中面板当前绑定证书时通过 `warnings` 提醒手动切换面板证书 |
| GET | `/certs/:id/log` | 证书执行日志（只读）：`{data:{id, running, status?, error?, log, updated_at}}`（`status` 为 `running\|success\|failed\|""`，失败时附带 `error`）。优先读续期中 liveLogs，无活跃任务回退读落盘 `<crt_id>.log`；登录即可、免操作审计 |
| GET | `/certs/tasks` | 签发任务列表（只读）：`{data: IssueTask[]}`（精简载荷，不含大文本 log；登录即可、免操作审计） |
| GET | `/certs/tasks/:taskID` | 签发任务状态与日志（只读）：`{data: IssueTask}`（含全量步骤日志，运行中叠加 live log；登录即可、免操作审计） |
| POST | `/certs/import` | 上传已有证书 `{cert_pem, key_pem}`（服务端校验 PEM 与私钥匹配，入库后进入已签发列表，不自动续期） |
| POST | `/certs/:id/renew` | 续期（ACME 重新签发，按记录存量验证方式；未存则自动）。返回 202 前同步完成前置守卫（pending/renewing 回 409、孤儿 IP 证书回 400）、置 `renewing=true` 并注册 liveLog；http-01 且域名已绑定应用时自动经服务主机转发 vhost 应答（见 `/certs/issue` 的 `proxy_host_id` 说明） |
| POST | `/certs/:id/reissue` | 按新配置重新签发 `{domains, account_id, challenge}`（异步任务 202；手动 DNS-01 返回 order 走两阶段确认；adminOnly + 审计 `cert_reissue` / high） |
| PUT | `/certs/:id/remark` | 编辑管理员备注 `{remark}`（≤200 字，仅元信息；adminOnly + 审计） |
| DELETE | `/certs/:id` | 删除证书 |
| GET | `/certs/config` | dns-mng 集成配置（自动 DNS-01 验证后端） |
| PUT | `/certs/config` | 更新 dns-mng 集成配置 |
| GET/POST | `/certs/accounts` | ACME 机构账户列表 / 创建 |
| GET/PUT/DELETE | `/certs/accounts/:id` | 单个 ACME 机构账户读写 / 删除 |

### 证书中心：手动 DNS-01（两阶段）

管理员自行添加 TXT 解析，不依赖 dns-mng。挑战验证策略与订单状态机见 `AGENTS.md` §B.7.2。

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| POST | `/certs/manual/:id/confirm` | `challenge="dns-01-manual"` 时 `/certs/issue` 同步创建 ACME 订单并返回待添加的 TXT 记录 `{id, identifiers[], records[{domain, host, type, value}], status, expires_at}`（200）；管理员在 DNS 服务商添加解析后调本接口通知 CA 开始验证（返回 202 前同步校验状态、置 `verifying` 并注册 liveLog，重复确认返回 409；轮询下条查询进度） |
| GET | `/certs/manual/:id` | 手动订单状态与 TXT 记录 `{status: awaiting_dns\|verifying\|done\|error, cert_id?, error?}` |
| DELETE | `/certs/manual/:id` | 取消待处理的手动订单（`verifying` 中不可取消；CA 侧订单自然过期） |

## 面板证书

宝塔式一键签发，admin。

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/system/panel-cert` | 面板证书状态（`ssl_enabled` / `panel_domain` / `panel_extra_domains` / `panel_domains` / `domain_certs`（各绑定域名的正式证书覆盖状态）/ `strict_domain`（`panel_domain != "" && ssl_enabled` 为 true）/ `ip_access_grace`（仅 `panel_domain != "" && !ssl_enabled` 时为 true）/ `fallback_tls` / `active` / `source` / `subject` / `issuer` / `dns_names` / `days_left` / `panel_http_port`） |
| POST | `/system/panel-cert/issue` | 启动异步签发 `{mode: domain\|ip, ip?, challenge?, account_id?}`（`account_id` 缺省自动选择：默认 ACME 账户，IP 申请遇 Google Trust Services 时自动改用 Let's Encrypt 等非 GTS 账户）。202 返回 job |
| GET | `/system/panel-cert/issue/:job_id` | 签发任务进度 `{status: running\|awaiting_dns\|done\|error, cert_id?, error?, pending_id?, dns_records?}` |
| POST | `/system/panel-cert/issue/:job_id/confirm` | 手动 DNS-01 任务：管理员添加 TXT 解析后通知 CA 开始验证（异步 202；成功自动绑定面板并启用 HTTPS） |
| DELETE | `/system/panel-cert/issue/:job_id` | 取消手动 DNS-01 签发任务（同时取消证书中心待处理订单） |
| GET | `/system/panel-cert/public-ip` | 检测服务器公网出口 IP |

## 安全入口

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/secure-entry/<路径>` | 校验通过后签发 HttpOnly cookie（`wm_secure_entry=<路径>.<HMAC>`）并 302 到 `/` |

## 安装与下载（公开）

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/install` | Linux 一键安装脚本 |
| GET | `/install_script` | 安装脚本（别名） |
| GET | `/host/install_script` | 主机安装脚本 |
| GET | `/agent/binary` | Agent 二进制下载 |

## WebSocket

| 端点 | 说明 |
| --- | --- |
| `WS /ws/terminal/:sid` | 终端 IO（浏览器 ↔ 控制端 ↔ Agent） |

> AI生成
