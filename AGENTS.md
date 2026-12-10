# 自研云堡垒机 / 主机管理助手 需求文档

> 参考对象：长亭百川云「牧云·主机管理助手 / 云堡垒机」
> 参考来源：<https://rivers.chaitin.cn/product/co1som8hp38s73e07jog> 及其官方文档 /docs/zh/cloudwalker/{intro,function,start}
> 背景：原 SaaS 服务说停就停、不提供服务，数据与可用性不可控，故自研一套可自部署的等价系统，核心目标是「自己掌控、永久可用、不依赖第三方 SaaS」。
>
> **必读 + 维护约定**：
> 1. 本文档为**项目总纲与常驻工程红线入口**（含 §1–§2、§7 代码质量校验与分册索引），详细需求、架构、部署发版与可靠性规范拆置于 [docs/spec/*.md](./docs/spec/)。**每次会话/每次任务开工前必须先读本文档，并按任务涉及模块必读对应的 docs/spec/*.md 分册**（以及 API.md 接口契约、DESIGN.md §9 前端页面布局与组件规范）。开工前先读、改代码时对照，不得凭印象或惯例行事；与文档冲突时以文档为准，若文档确实过时则先更新对应分册再改代码。
> 2. **文档分工与唯一事实源边界**：
>    - 本文档与 [docs/spec/*.md](./docs/spec/) 共同构成系统功能需求、业务架构、通信协议（gRPC/WebSocket；REST 契约见 API.md）、数据模型、安全与审计边界、以及底层系统可靠性（长连接维护握手、终端会话持久化、RPC 锁纪律等）的**唯一权威事实源**。
>    - DESIGN.md 是前端 Web 控制台页面布局、视觉设计令牌（Design Tokens）、UI/UX 交互规范、组件选用与封装、CSS/SCSS 样式类名以及前端架构的**唯一权威事实源**（特别是 DESIGN.md 第 9 节「前端页面布局与组件开发规范」）。
>    - API.md 是控制端 REST API 契约（方法、路径、权限、关键入参与返回）的**唯一权威事实源**，按资源分组的表格呈现。接口改动先改 API.md，再在 docs/spec/ 对应功能章节补行为说明；本文档及分册不重复罗列接口清单。
>    - **严禁在本需求体系（AGENTS.md 与 docs/spec/*.md）中堆砌纯前端 CSS 类名、内边距度量、表单像素间距、按钮圆角等纯 UI 视觉实现细节**；凡涉及前端页面设计、布局结构、组件规范或交互美学的改动，必须完整维护并同步更新 DESIGN.md。涉及协议字段、数据模型与后端工程规则的，必须在 docs/spec/ 对应章节补齐；接口契约只写进 API.md，需求文档只保留指向它的引用与行为说明。
> 3. **版本唯一真相源**：**版本完全由官方 Release 提供，严禁任何自行决定或拼凑版本的行为**。系统版本、安装包与升级清单必须 100% 来源于 Git tag 触发 GitHub Actions 产出的官方 Release（形如 `v1.2.3` / `v1.2.3-beta.1`）及 CI 生成的 `manifest.json`；严禁在任何环境部署或升级流程中私自捏造/拼接版本号（如 `0.1.0-<hash>`）。
> 4. **正文与章节标题不得出现「更新时间」式日期标注**：不要写 `（YYYY-MM-DD）`、`（YYYY-MM-DD 修复）`、`（YYYY-MM-DD 起）`、`（YYYY-MM-DD 加固）`、`落地日期：YYYY-MM-DD`、`调研日期：YYYY-MM-DD`、`已于 YYYY-MM-DD …` 这类变更时间戳（此处用 `YYYY-MM-DD` 占位，正文也不写具体日期）。本文档描述的是**当前事实**，不是变更流水：需要交代来历时用「此前 / 早前 / 旧实现」等相对表述，新增章节不带日期后缀（写 `§8.13 xxx`，不写 `§8.13 xxx（YYYY-MM-DD）`）。时间字段本身的格式、时区与接口时间参数按 §8.14（及 DESIGN.md §9.15）记录，不受此条限制。

---

## 文档分册索引（按任务按需必读）

| 章节范围 | 文档位置 | 何时必读 |
| --- | --- | --- |
| §1–§2 产品定位与总体架构 | 本文档（下文） | 所有任务必读 |
| §3.1–§3.6、§3.8–§3.16、§4–§6 | [docs/spec/features-core.md](./docs/spec/features-core.md) | 涉及主机管理、监控、系统状态、Docker、终端、文件、命令、组网、安全扫描、告警、设置、权限/认证、AI、运维隧道、非功能与交付范围时必读 |
| §3.7 应用中心（统一部署入口） | [docs/spec/features-apps.md](./docs/spec/features-apps.md) | 涉及应用创建/升级/接管、GitHub App、反代与证书中心、ACME 签发、数据卷备份与跨机迁移时必读 |
| §A.1–§A.8、§B.1–§B.5、§B.7.1–§B.7.5 | [docs/spec/architecture.md](./docs/spec/architecture.md) | 涉及技术选型、目录结构、gRPC 协议、数据模型、终端通路、后端架构补充时必读 |
| §B.6.1–§B.6.6 部署、配置与发版 | [docs/spec/deploy-release.md](./docs/spec/deploy-release.md) | 涉及自托管部署、一键安装/升级、命令行参数、GitHub Actions 发版、打 tag、Conventional Commits 时必读 |
| §7 自动 Code Review 与质量/审计规范 | 本文档（下文） | 所有涉及代码修改与 Review 的任务必读 |
| §8.1–§8.16 前端工程与会话可靠性规范 | [docs/spec/reliability.md](./docs/spec/reliability.md) | 涉及前端布局/表格/KeepAlive/表单交互、终端断线重连、维护握手、异地组网约定、RPC Hub 锁纪律、时间与时区时必读 |
| 控制端 REST API 契约 | [API.md](./API.md) | 涉及新增、修改或对接控制端 HTTP/WS 接口时必读 |
| 前端页面布局与组件设计规范 | [DESIGN.md](./DESIGN.md) | 涉及前端页面样式、组件规范、设计令牌、交互细节时必读 |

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

## 8. 前端工程与会话可靠性规范（分册索引）

> 完整规范（§8.1–§8.16）见 [docs/spec/reliability.md](./docs/spec/reliability.md)；纯前端 UI/UX 与样式细节见 [DESIGN.md](./DESIGN.md) §9。

- **前端布局与组件**：§8.1 页面留白与布局间距体系、§8.2 大数据表格（整页高度自适应 + 表头分页固定）、§8.3 滚动容器约定（含 §8.3.1 NSelect 空值约定）、§8.4 页签工作区与 KeepAlive、§8.8 组件选用与页面布局进阶规范、§8.9 顶部 Workspace 多页签拖拽排序、§8.11 外部 Markdown 渲染、§8.12 AI 助手页输入框、§8.13 关闭 feedback 表单间距、§8.14 时间字段/时区/时间范围过滤、§8.15 登录页规范、§8.16 敏感表单禁用自动填充。
- **会话与长连接可靠性**：§8.5 终端会话的断线与重连、§8.6 维护握手与告警防抖规范、§8.7 异地组网（Tailscale/Headscale）实现约定、§8.10 RPC Hub 生命周期与锁纪律。
