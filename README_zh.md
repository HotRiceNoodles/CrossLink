<div align="center">

<img src="imgs/CrossLinkBanner_zh.png" alt="CrossLink 横幅">

<br/>

<img src="https://img.shields.io/badge/Go-1.22+-00ADD8?style=for-the-badge&logo=go" alt="Go 版本">
<img src="https://goreportcard.com/badge/github.com/HotRiceNoodles/CrossLink?style=for-the-badge" alt="Go Report Card">
<img src="https://img.shields.io/badge/License-Apache%202.0-blue?style=for-the-badge" alt="许可证">
<img src="https://img.shields.io/badge/PRs-Welcome-brightgreen?style=for-the-badge" alt="欢迎 PR">

<br/>

<img src="https://github.com/HotRiceNoodles/CrossLink/actions/workflows/ci.yml/badge.svg?style=for-the-badge" alt="CI">
<img src="https://img.shields.io/github/v/release/HotRiceNoodles/CrossLink?style=for-the-badge" alt="最新版本">
<img src="https://img.shields.io/github/stars/HotRiceNoodles/CrossLink?style=for-the-badge" alt="Stars">
<img src="https://img.shields.io/github/discussions/HotRiceNoodles/CrossLink?style=for-the-badge" alt="Discussions">

<br/>
<br/>

# CrossLink 搭桥

### 一个网关，调度全球最强模型，零厂商锁定

**OpenAI & Anthropic 兼容 LLM API 网关**

[English](README.md) | [中文](README_zh.md) | [العربية](README_ar.md) | [한국어](README_ko.md)

真·双向协议翻译、错误分类容灾、带 per-tool RBAC 的 MCP 网关、可插拔护栏、内置
管理后台——覆盖 OpenAI、Anthropic、Azure、DeepSeek、通义千问、Ollama 及任意
OpenAI 兼容供应商。

[快速开始](#快速开始) · [分钟级迁移](#分钟级迁移) · [为什么选择](#为什么选择-crosslink) · [核心亮点](#核心亮点) · [性能](#性能) · [文档](docs/README.md) · [赞助](#赞助)

</div>

---

## 快速开始

### 一条脚本，启动整个网关（Docker Compose）

```bash
git clone https://github.com/HotRiceNoodles/CrossLink.git
cd CrossLink
bash scripts/install.sh
```

脚本会完成环境检查、镜像构建/拉取、一次性初始化，并启动网关、管理后台、
PostgreSQL 和 Redis。启动完成后，所有服务统一入口：`http://localhost`
（端口 80）。

**前置要求**：Docker 与 Docker Compose（非 root 用户先 `sudo usermod -aG docker
$USER` 并重新登录，或命令前加 `sudo`）；或 Go 1.22+ 源码编译。Compose 之外
运行时才需要 PostgreSQL 14+（或 KingbaseES）与 Redis 7+。

> **数据库支持等级**：PostgreSQL 14+ 与 KingbaseES 为一级支持（迁移完整）。
> MySQL 和 SQLite 为**实验性**支持——迁移只到初始 schema，仅供评估使用。

> **还没有供应商 Key？** 开启零成本 Demo 模式（mock 供应商 + Demo Key 驱动
> 公开的 `/demo` 体验页）——见 [Demo 模式](#demo-模式)。

<p align="center">
  <img src="imgs/Dashboard_zh.png" alt="管理总览" width="720">
</p>
<p align="center"><em>管理总览：请求量、成本、Token 用量、延迟、错误率与模型分布一目了然。</em></p>

### 发起第一次请求

在管理后台（`http://localhost`）创建 API Key，然后：

```bash
curl http://localhost/v1/chat/completions \
  -H "Authorization: Bearer cl-your-api-key" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "deepseek-chat",
    "messages": [{"role": "user", "content": "你好！"}]
  }'
```

**OpenAI SDK（Python）**

```python
from openai import OpenAI

client = OpenAI(
    base_url="http://localhost/v1",
    api_key="cl-your-api-key"
)

response = client.chat.completions.create(
    model="deepseek-chat",
    messages=[{"role": "user", "content": "你好！"}]
)
print(response.choices[0].message.content)
```

**Anthropic SDK（Python）**——注意这里在 Anthropic 端点上用了 `deepseek-chat`：
CrossLink 在背后完成了 Anthropic → OpenAI → DeepSeek 的翻译链路。

```python
import anthropic

client = anthropic.Anthropic(
    base_url="http://localhost",
    api_key="cl-your-api-key"
)

message = client.messages.create(
    model="deepseek-chat",
    max_tokens=1024,
    messages=[{"role": "user", "content": "你好！"}]
)
print(message.content[0].text)
```

**Claude Code**——两个环境变量把 CLI 指向 CrossLink，之后所有路由模型都说
Anthropic 协议。无需 Anthropic 账号：DeepSeek、通义千问、Ollama、OpenAI 的
模型都能像原生 Claude 模型一样应答 `/v1/messages`。

```bash
export ANTHROPIC_BASE_URL=http://localhost
export ANTHROPIC_AUTH_TOKEN=cl-your-api-key
claude
```

### 其它启动方式

<details>
<summary><b>手动 Docker Compose 部署</b>——脚本替你做的那三步</summary>

首次部署先跑一次 `crosslink init`：交互式生成全部密钥（管理员密码、JWT
secret、加密主钥、gateway auth key）写入 `.env`，compose 会自动读取——网关
检测到默认凭据会拒绝启动，这一步不能省：

```bash
# 1. 构建 gateway 镜像
docker build -f deployments/docker/Dockerfile -t crosslink:local .

# 2. 一次性初始化：交互式问答，生成 .env 并打印密钥
docker run --rm -it -v "$(pwd)":/host crosslink:local init -out /host/.env

# 3. 启动全部服务（首次会构建前端）
docker compose --env-file .env -f deployments/docker-compose.prod.yaml up -d
```

**务必备份 `.env`**：里面的加密主钥（ENCRYPTION_KEY）**一旦丢失无法恢复**。

</details>

<details>
<summary><b>国内网络</b>——加速 clone 与 CN 版 Dockerfile</summary>

clone 走加速镜像
（`git clone https://gh-proxy.com/https://github.com/HotRiceNoodles/CrossLink.git`），
并使用 CN 版 Dockerfile 构建（预配置 Go/npm 国内镜像）：

```bash
docker build -f deployments/docker/Dockerfile.cn -t crosslink:local .
# 之后同上面第 2、3 步，第 3 步换用 CN 前端 Dockerfile：
export FRONTEND_DOCKERFILE=deployments/docker/Dockerfile.frontend.cn
docker compose --env-file .env -f deployments/docker-compose.prod.yaml up -d
```

若拉取基础镜像（`golang`、`node`、`postgres` 等）超时，先在
`/etc/docker/daemon.json` 配置 registry mirror。完整说明见
[部署文档](docs/deployment.md)。

</details>

<a id="demo-模式"></a>
<details>
<summary><b>Demo 模式</b>——零上游开销体验 CrossLink</summary>

Mock 供应商（模型 `mock-sonnet` / `mock-gpt4`）+ 内置 Demo Key，驱动公开的
`/demo` 体验页：

```bash
echo "DEMO_ENABLED=true" >> .env
docker compose --env-file .env -f deployments/docker-compose.prod.yaml up -d
```

Demo API Key 会自动生成并在启动日志中打印
（`docker compose logs gateway | grep 'demo api key'`）；也可在 `.env` 里
设置 `DEMO_API_KEY` 固定为自己的值。

</details>

<details>
<summary><b>开发者快速开始</b>——从当前检出直接构建</summary>

dev 变体直接从仓库检出构建、无需 `.env`——但网关仍需通过环境变量提供
真实凭据（见上文）：

```bash
docker compose -f deployments/docker-compose.dev.yaml up --build
```

</details>

<details>
<summary><b>源码编译</b></summary>

```bash
git clone https://github.com/HotRiceNoodles/CrossLink.git
cd CrossLink
cp configs/config.example.yaml configs/config.yaml
# 编辑 config.yaml，填入数据库和 Redis 连接信息
make build
./bin/crosslink
```

源码运行时网关监听 `:8080`——请把下文示例中的地址换成 `http://localhost:8080`。

</details>

---

## 分钟级迁移

上网关通常意味着重新签发一批密钥、改一遍所有客户端配置。CrossLink 不用：

- **现有密钥原样导入**——把现有的 OpenAI / Anthropic / Gemini / Azure 密钥粘贴
  到管理后台（批量导入，单次最多 100 条）；密钥字符串逐字节不变，不重签、
  不强制轮换
- **客户端只改一行**——把 `base_url` 指向 CrossLink 即可
- **天生可重跑**——对活跃、被禁用、已轮换的密钥全程查重，重跑导入向导
  永远不会制造混乱
- **旧平台想什么时候吊销就什么时候吊销**——每把导入密钥都记住了自己的
  厂商来源，切换完成后该去哪吊销一目了然；在此之前导入密钥永不被强制轮换
- **导入即收敛权限**——导入时可选按 Key 的模型白名单与协议限制（仅 OpenAI /
  仅 Anthropic），导入的密钥从一开始就不会权限过大

无论从裸密钥直连还是从其它网关迁移，路径都一样：把供应商密钥原样搬过来、
切换客户端 `base_url`，旧平台等方便时再清理。

---

## 为什么选择 CrossLink？

每家 LLM 供应商的 API 格式、认证方式、功能特性各不相同。
每接入一个新模型，就要重写一遍适配代码——既繁琐又容易出错，还让你被厂商牢牢锁死。

CrossLink 充当你应用与任意 LLM 供应商之间的**万能转接头**：

- **统一入口** — 你的代码只需对接一个 API，OpenAI 或 Anthropic 格式任选
- **任意供应商** — 请求被智能路由到 OpenAI、Anthropic、Azure、DeepSeek、通义千问、
  Ollama 或任何 OpenAI 兼容服务
- **真·双向翻译** — OpenAI、Anthropic、OpenAI Responses API 三者之间完整的流式
  SSE 转换，覆盖 Tool Use 与 Extended Thinking
- **按错误分类容灾** — 故障转移不是盲目重试。错误被分为持久性（配额/计费——一票
  出局、长冷却）与瞬时性（限流——阈值触发），重试只花在能成功的地方
- **路由可观测** — 每个响应都带 `x-crosslink-fallback-*` 头，路由统计 API 展示
  配置权重与实际流量的偏差，漂移一眼可见

**典型使用场景：**

- 把多家供应商统一到一个入口、一套客户端凭据之后
- 让 Anthropic 协议客户端（Claude Code、Anthropic SDK）跑任意模型——包括
  非 Anthropic 模型
- 从裸密钥或现有网关迁移，客户端零改动（[分钟级迁移](#分钟级迁移)）
- 用 per-tool RBAC 和审计日志集中管控 MCP 工具访问
- 完全离线 / 信创环境部署（国密算法，无外部验证码或遥测依赖）

**与典型 OpenAI 兼容网关的对比：**

| | CrossLink | 典型网关 |
|---|---|---|
| 流式翻译 OpenAI ↔ Anthropic ↔ Responses | ✅ 全方向，状态机实现 | 通常仅 OpenAI 格式进出 |
| 容灾 | 错误分类 + 熔断器 | 盲目重试 / 按 HTTP 状态码 |
| 带 per-tool RBAC 的 MCP 网关 | ✅ | 少见 |
| 用现有密钥迁移 | ✅ 原样导入，客户端只改 `base_url` | 重新签发网关密钥 |
| 国密（SM2/SM3/SM4）+ 可离线 | ✅ 含 HMAC-SM3 JWT | — |
| 内置管理后台 + Playground | ✅ | 视项目而定 |

---

## 核心亮点

- **双向流式翻译** — OpenAI ↔ Anthropic ↔ Responses API 三个方向，由真正的状态
  机实现（非请求级重写）。处理 thinking 块、流式 JSON 工具参数、token 计数。
  → [架构](docs/architecture.md)
- **零改动迁移** — 现有供应商密钥原样导入，客户端只改 `base_url`。
  → [分钟级迁移](#分钟级迁移)
- **错误分类容灾** — DB 规则表区分持久性 vs 瞬时性失败；半开单飞探测
  （half-open single-flight）防止供应商恢复时的惊群。→ [路由与容灾](docs/routing-and-failover.md)
- **带 per-tool RBAC 的 MCP 网关** — 传输抽象、singleflight 缓存的工具发现、
  加密凭据、按 Key/团队/角色的 allow/deny 名单。→ [MCP 网关](docs/mcp-gateway.md)
- **护栏即插件注册表** — 通过 `RegisterEngine` 接入任意引擎（正则、外部 API、
  未来 ML 引擎）。动作：block / log / mask。按模型配置，可 fail-open 或 fail-closed。
  → [架构](docs/architecture.md)
- **路由透明 + 自愈计数器** — `x-crosslink-fallback-*` 响应头、路由分布 API，
  加上按 (供应商, 模型) 基于 Redis Lua + TTL 心跳的并发/RPM 限制——进程崩溃
  不会让某个供应商永久卡在"忙碌"状态。
- **国密 + 可离线部署** — SM2/SM3/SM4 模式（含 HMAC-SM3 JWT 签名）与自托管滑块
  验证码。无 reCAPTCHA/hCaptcha 依赖——可完全离线部署，满足信创合规。
  → [部署](docs/deployment.md)

---

## 性能

真实部署实测(2026-12,2 vCPU / 1.6 GB 云主机,Docker Compose 全家桶:
gateway + nginx + PostgreSQL + Redis):

**默认配置**(nginx `worker_connections=1024`):

| 同时流式用户 | 成功率 | 网关资源峰值 |
|---|---|---|
| 500 | 100% | — |
| 800 | 100% | 单核 65% / 140MiB |
| 1000 | 98.7% | 瓶颈:nginx 连接数 |

**nginx 调优后**(`worker_connections=16384` + `backlog=8192`,网关限流 20000):

| 同时流式用户 | 成功率 | 网关资源峰值 |
|---|---|---|
| 2000 | 100% | — |
| 3000 | 100% | 单核 95% / 306MiB |
| 5000 | 97.9% | 瓶颈:网关认证层(Redis/DB 认证查询) |

\* 高并发档的时延含压测客户端(数千线程 + 公网)自身开销,仅作相对参考。

---

## 功能特性

### 核心网关

- **双协议** — 同时暴露 `/v1/chat/completions`（OpenAI）和 `/v1/messages`（Anthropic）
  端点，自动双向协议转换，含流式
- **多供应商** — 路由到 OpenAI、Anthropic、Azure OpenAI、DeepSeek、通义千问、Moonshot、
  Ollama 及任意 OpenAI 兼容供应商
- **智能路由** — 6 种策略：加权随机、轮询、最低延迟、最低成本、最空闲、金丝雀发布
- **自动容灾** — 多供应商故障转移链，配合熔断器、可配置重试策略（指数/固定/线性退避）
  和错误分类
- **响应缓存** — 基于 Redis 的缓存，按模型设置 TTL、gzip 压缩、按用户隔离缓存键
- **视频生成** — `POST /v1/videos` 提交任务、轮询状态、下载结果，与对话共用同一条容灾链
- **Prompt 模板** — 在 `/admin/api/templates` 维护模板目录；Key 持有者可通过
  `GET /v1/templates` 获取（含元数据与可直接复制的 curl 示例）

<p align="center">
  <img src="imgs/Provider_zh.png" alt="供应商与模型配置" width="720">
</p>
<p align="center"><em>供应商与模型配置：按模型设置权重、优先级、定价与路由策略。</em></p>

### 安全与管控

- **限流** — 按 API Key 设置 RPM/TPM 限制，全局并发控制（2000）
- **RBAC 权限** — 基于角色的访问控制，覆盖供应商、模型、API Key 和 MCP
- **预算执行** — 按 Key 和按团队的预算上限在网关侧强制执行，超支自动熔断（预算管理控制台为 Enterprise 功能）
- **内容防护** — 内置引擎（关键词过滤、长度限制、凭据泄露检测——启动时自动种子默认规则），配合可插拔的 `RegisterEngine` 注册表；支持 block / log / mask 动作、管理端 CRUD 与按模型配置
- **作用域 PAT** — 面向 CI / 机器接入的个人访问令牌，附带只读的用量、预算与健康 API
- **SSRF 防护** — 出站供应商请求在拨号与重定向两层做防护
- **国密支持** — 支持国际标准（SHA-256/RSA/AES）和国密算法（SM3/SM2/SM4）

### 可观测性

- **用量分析** — 每次请求自动记录 Token 用量、成本（含图像分层计价与按 Key 价格系数）、延迟、缓存命中率和故障转移/重试次数
- **Prometheus 指标** — 内置 metrics 端点
- **OpenTelemetry** — 分布式链路追踪
- **结构化日志** — 带请求上下文的 JSON 日志
- **内置 OpenAPI 文档** — 开箱即用提供 `/openapi.json`，可直接导入 Postman 或生成 SDK

### MCP 网关

- **Model Context Protocol** — HTTP/SSE 传输、工具发现与缓存、健康检查
- **权限管理** — 按主体（Key / 团队 / 角色）的工具访问控制
- **调用日志** — 完整的工具调用日志，按月分区，自动清理

<p align="center">
  <img src="imgs/MCP_zh.png" alt="MCP 服务管理" width="720">
</p>
<p align="center"><em>MCP 服务管理：注册表、传输类型（HTTP/SSE/stdio）、健康状态与按服务配置。</em></p>

### 运维管理

- **Vue 3 管理后台** — 内置 Web 管理界面，供应商、模型、Key、用量、MCP 一站式管理
  （[CrossLink-UI-Standard](https://github.com/HotRiceNoodles/CrossLink-UI-Standard)）
- **管理端 Playground** — 在后台直接测试对话、流式、图像生成、TTS / 转写、视频与
  Responses API，走的正是真实的容灾链路
- **零成本 Demo 模式** — 可选的 mock 供应商 + 内置 Demo Key，驱动公开的 `/demo`
  体验页，不产生任何上游开销
- **多实例部署** — Redis Pub/Sub 供应商注册同步、分布式轮询
- **优雅关闭** — 5 阶段排空：SSE 流排空 → HTTP 关闭 → Worker 刷盘 → 后台协程取消 →
  DB 清理
- **一键部署** — Docker Compose 一键启动网关、前端、PostgreSQL、Redis

---

## 架构

<p align="center">
  <img src="imgs/Architecture_zh.png" alt="CrossLink 架构" width="720">
</p>

```
客户端 → 认证/RBAC/限流 → 路由解析 → FallbackEngine → Provider 适配器 → 上游 LLM
```

请求流、流式翻译状态机、FallbackEngine 超时预算与 5 阶段优雅退出，详见
[架构文档](docs/architecture.md)。

---

## API

网关暴露 OpenAI 兼容端点（`/v1/chat/completions`、`/v1/models`）、Anthropic 兼容
端点（`/v1/messages`）、视频生成（`/v1/videos`）与 MCP 网关（`/mcp/:server`），
并开箱即用提供可导入的 OpenAPI 文档（`/openapi.json`）——可直接导入 Postman
或生成 SDK。完整 API 参考——含请求/响应结构、错误码与
`x-crosslink-fallback-*` 响应头——见 [docs/api-reference.md](docs/api-reference.md)。

---

## 配置

所有配置位于 `configs/config.yaml`（全部配置项见
[`configs/config.example.yaml`](configs/config.example.yaml)），每项均可通过 `CL_`
前缀的环境变量覆盖（如 `CL_DATABASE_HOST`、`CL_REDIS_PORT`）。核心项：

```yaml
database:            # PostgreSQL / KingbaseES
  host: localhost
  port: 5432
  user: crosslink
  password: crosslink
  dbname: crosslink

redis:
  host: localhost
  port: 6379

admin:
  username: admin
  password: changeme
  jwt_secret: "change-me-to-a-random-secret"

crypto:
  mode: standard    # standard (SHA-256/RSA/AES) 或 gm (SM3/SM2/SM4)
```

首次启动时从 `configs/providers.yaml` 加载供应商配置：

```yaml
providers:
  - name: deepseek
    adapter_type: openai_compatible
    base_url: https://api.deepseek.com/v1
    api_key: ${DEEPSEEK_API_KEY}
    models:
      - name: deepseek-chat
        provider_model: deepseek-chat
```

---

## 部署

首次部署走快速开始的 init 流程（见上文）；此后更新：

```bash
docker compose --env-file .env -f deployments/docker-compose.prod.yaml up -d --build   # 生产环境
```

国内网络构建时导出 `FRONTEND_DOCKERFILE=deployments/docker/Dockerfile.frontend.cn`
并用 `deployments/docker/Dockerfile.cn` 构建 gateway 镜像（Go/npm 国内镜像预配置）。

同时内置：生产就绪的 Nginx 配置（TLS、安全头、SSE 流式支持）位于
`deployments/nginx/`，Caddyfile 提供 HTTPS 自动签发，systemd unit 用于裸机部署，
国密（SM2/SM3/SM4）专用部署含 GmSSL/Nginx + TLCP 位于 `deployments/gm/`。

→ 全部部署方式与多实例扩展说明见 [部署文档](docs/deployment.md)。

---

## 文档

- [架构](docs/architecture.md) — 请求流、翻译器状态机、FallbackEngine
- [路由与容灾](docs/routing-and-failover.md) — 路由策略、熔断器、错误分类
- [MCP 网关](docs/mcp-gateway.md) — 传输、per-tool RBAC、加密凭据
- [API 参考](docs/api-reference.md) — 完整端点参考
- [部署](docs/deployment.md) — 全部部署变体
- [更新日志](CHANGELOG.md) — 版本发布历史

---

## 路线图

CrossLink 正在快速迭代，当前重点：

- [x] Provider guardrails 与健康感知路由
- [x] 路由分布可观测（`/admin/api/routing/stats`）
- [x] 自愈并发计数器（TTL 心跳）
- [x] OpenAI Responses API 翻译（流式 + 非流式）— 引擎与 Playground 入口在 Community；公开 `/v1/responses` 路由随商业版发布
- [x] 自托管滑块验证码（可离线部署）
- [x] 社区版护栏引擎（关键词 / 长度 / 凭据检测）+ 管理端 CRUD
- [x] 内置管理端 Playground（对话、图像、音频、视频、Responses）
- [x] 零成本 Demo 模式（mock 供应商 + 公开 `/demo` 页）
- [x] 内置 OpenAPI 文档（`/openapi.json`）
- [x] 零改动迁移：现有供应商密钥原样导入
- [ ] Provider guard 告警规则（Enterprise）— 进行中
- [ ] 扩展护栏引擎生态（ML 分类器）
- [ ] 多团队预算与审计（Enterprise）
- [ ] 跨实例配置包导出/导入（CLI）— 在 CrossLink 实例间整体迁移供应商/模型/规则集

有需求？来 [Discussion](https://github.com/HotRiceNoodles/CrossLink/discussions) 讨论，或
[提 feature request](https://github.com/HotRiceNoodles/CrossLink/issues/new/choose)。

---

## 社区与支持

- 💬 **提问与想法** — [GitHub Discussions](https://github.com/HotRiceNoodles/CrossLink/discussions)
- 🐛 **Bug 反馈** — [提交 issue](https://github.com/HotRiceNoodles/CrossLink/issues/new/choose)（用 bug-report 模板）
- 🔒 **安全漏洞** — 见 [SECURITY.md](SECURITY.md) 私密披露流程
- **行为准则** — 见 [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md)
- ⭐ **喜欢这个项目？** 给个 Star，帮助更多人发现 CrossLink。

---

## 参与贡献

欢迎所有形式的贡献——Bug 修复、新功能、文档完善、想法建议。

1. Fork 本仓库
2. 创建特性分支（`git checkout -b feature/my-feature`）
3. 提交变更（`git commit -m 'Add some feature'`）
4. 推送到分支（`git push origin feature/my-feature`）
5. 发起 Pull Request

详细指南请参阅 [CONTRIBUTING.md](CONTRIBUTING.md)。

### 开发

```bash
make build          # 编译（输出 bin/crosslink）
make run            # 运行
make test           # 运行测试
make lint           # 代码检查
make clean          # 清理构建产物
```

## 贡献者

感谢所有为 CrossLink 做出贡献的人！

<p align="center">
  <a href="https://github.com/HotRiceNoodles"><img src="https://github.com/HotRiceNoodles.png" width="80px" alt="HotRiceNoodles" style="border-radius:50%"/></a>
  &nbsp;&nbsp;
  <a href="https://github.com/jinghunsanzu"><img src="https://github.com/jinghunsanzu.png" width="80px" alt="jinghunsanzu" style="border-radius:50%"/></a>
  &nbsp;&nbsp;
  <a href="https://github.com/ahfkfdkhdkfka-afk"><img src="https://github.com/ahfkfdkhdkfka-afk.png" width="80px" alt="ahfkfdkhdkfka-afk" style="border-radius:50%"/></a>
  &nbsp;&nbsp;
  <a href="https://github.com/OldHunter0"><img src="https://github.com/OldHunter0.png" width="80px" alt="OldHunter0" style="border-radius:50%"/></a>
</p>

---

## 赞助

CrossLink 是一个独立、由志愿者维护的开源项目。赞助费用用于 CI 资源、公共 Demo
实例、文档多语言翻译与安全审计。

<p align="center">
  <a href="https://github.com/sponsors/HotRiceNoodles">
    <img src="https://img.shields.io/badge/赞助-%E2%9D%A4-ea4aaa?style=for-the-badge&logo=githubsponsors" alt="在 GitHub 赞助">
  </a>
</p>

**在生产环境使用 CrossLink？** 你的公司 Logo 可以展示在这里，并获得维护者的
优先支持。欢迎通过 [Discussions](https://github.com/HotRiceNoodles/CrossLink/discussions)
联系或直接赞助——所有赞助方都会列在本节。

---

## Star 趋势

<p align="center">
  <a href="https://star-history.com/#HotRiceNoodles/CrossLink&Date">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/svg?repos=HotRiceNoodles/CrossLink&type=Date&color=orange" />
      <img alt="Star History Chart" src="https://api.star-history.com/svg?repos=HotRiceNoodles/CrossLink&type=Date&color=orange" width="720" />
    </picture>
  </a>
</p>

---

## 安全

请参阅 [SECURITY.md](SECURITY.md) 了解安全政策和漏洞报告方式。

---

## 许可证

[Apache License 2.0](LICENSE)
