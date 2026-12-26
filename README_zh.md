<div align="center">

<img src="imgs/crosslink.svg" alt="CrossLink" width="100%">

[English](README.md) · [中文](README_zh.md) · [한국어](README_ko.md) · [العربية](README_ar.md)

[![CI](https://github.com/HotRiceNoodles/CrossLink/actions/workflows/ci.yml/badge.svg)](https://github.com/HotRiceNoodles/CrossLink/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/HotRiceNoodles/CrossLink)](https://github.com/HotRiceNoodles/CrossLink/releases)
[![Go](https://img.shields.io/badge/Go-1.26.2%2B-00ADD8?logo=go&logoColor=white)](go.mod)
[![License](https://img.shields.io/badge/License-Apache_2.0-blue)](LICENSE)

# CrossLink · 自托管 AI 网关

用现有的 OpenAI 或 Anthropic SDK 调用不同供应商的模型。CrossLink 负责协议转换和故障转移，你可以在同一个后台管理 API 密钥、用量和 MCP 工具权限。

**[快速开始](#快速开始) · [本地 Demo](#本地-demo) · [接入真实模型](#接入真实模型) · [SDK 迁移](#sdk-迁移) · [Agent 客户端](#agent-客户端适配清单) · [文档](docs/README.md)**

</div>

<table align="center">
  <tr>
    <td align="center"><sub>项目赞助商</sub><br><a href="https://geekhoner.com/"><strong>GEEKHONER</strong></a></td>
    <td>通过一个兼容 OpenAI 的 API 接入 GPT、Claude、Gemini 和 DeepSeek。</td>
  </tr>
</table>

## 为什么选择 CrossLink

| 你想做什么 | CrossLink 如何处理 |
|---|---|
| 用 Anthropic SDK 调用 DeepSeek | 在 OpenAI Chat Completions 和 Anthropic Messages 之间双向转换，包括流式输出和工具调用。 |
| 上游限流时继续服务 | 为同一个模型配置多个供应商。临时限流和额度耗尽采用不同的冷却策略，客户端可以从响应头查看切换结果。 |
| 让不同团队使用不同工具 | 按密钥、团队或角色设置 MCP 工具白名单和黑名单，保留调用记录。 |
| 防止误发密钥 | 为模型配置内容护栏，检测请求中的凭据，按规则拦截、脱敏或记录。 |
| 了解费用和延迟来自哪里 | 在管理后台查看请求量、Token 消耗、费用、首 Token 延迟和错误率。 |

支持 OpenAI、Anthropic、Azure OpenAI、DeepSeek、通义千问、Ollama 和其他兼容 OpenAI 的服务。

<p align="center">
  <img src="imgs/Dashboard_zh.png" alt="CrossLink 管理后台的用量、费用和延迟概览" width="840">
</p>

## 快速开始

在本机 Linux 终端准备好 Git、Bash、curl、Docker Engine 23+ 和 Docker Compose v2。确认 `docker info` 可用且 **80 端口空闲**。Compose 会一起启动 PostgreSQL 和 Redis。

```bash
git clone https://github.com/HotRiceNoodles/CrossLink.git
cd CrossLink
bash scripts/install.sh
curl -fsS http://localhost/health
```

安装时选择默认的 `docker`，设置数据库和 Redis 密码，管理员密码留空可自动生成。看到 `{"status":"ok"}` 表示网关已就绪。打开 [管理后台](http://localhost)，首次登录使用 `admin` 和仓库根目录 `.env` 中的 `ADMIN_PASSWORD`，按提示修改密码。

> 妥善备份 `.env`，其中的 `ENCRYPTION_KEY` 丢失后无法恢复。默认入口使用 HTTP 并发布到主机的 80 端口。请在受信任的环境中试用，对外开放前配置 [HTTPS](docs/deployment.md#reverse-proxy)。

**下面两条路径任选其一**，然后在同一个 Bash 终端[发起第一次请求](#发起第一次请求)。以下命令都在仓库根目录执行。

### 本地 Demo

没有供应商密钥也能试用。在全新安装上执行一次以下命令，用 OpenSSL 生成仅允许访问 `mock-gpt4` 和 `mock-sonnet` 的 Demo 密钥。模拟请求经过网关，不调用付费上游。

```bash
export CROSSLINK_MODEL=mock-gpt4
demo_token=$(openssl rand -hex 24) &&
export CROSSLINK_API_KEY="cl-demo-$demo_token" &&
printf '\nDEMO_ENABLED=true\nDEMO_API_KEY=%s\n' "$CROSSLINK_API_KEY" >> .env &&
docker compose --env-file .env -f deployments/docker-compose.prod.yaml up -d --wait
```

如果 `.env` 已有这两项，请沿用已有配置，避免重复追加。服务就绪后直接[发送请求](#发起第一次请求)，也可打开 [Demo 页面](http://localhost/demo)。

### 接入真实模型

1. 登录 [管理后台](http://localhost)，进入 **供应商管理**。
2. 新增或编辑一个供应商。例如，选择 `OpenAI Compatible`，将 DeepSeek 的 API 地址设为 `https://api.deepseek.com/v1`，填入供应商签发的密钥并启用。
3. 在该供应商下新增模型。**模型名称**填 `team-chat`，这是应用调用的名称。**供应商模型**填账号可用的上游模型 ID，例如 `deepseek-chat`。保存并启用模型。
4. 进入 **API 密钥**，创建网关密钥并复制。若限制了模型和协议，请允许 `team-chat` 和 OpenAI。要试用下方两个 SDK，请同时允许 Anthropic。

<details>
<summary>查看后台的模型映射表单</summary>

![查看后台的模型映射表单](imgs/Provider_zh.png)

</details>

在终端运行以下命令，提示时粘贴刚创建的**网关密钥**，输入时不会回显。供应商密钥只填在后台。真实请求可能产生费用。

```bash
export CROSSLINK_MODEL=team-chat
export CROSSLINK_API_KEY
read -rs -p 'CrossLink API key: ' CROSSLINK_API_KEY && echo
```

### 发起第一次请求

```bash
curl -sS http://localhost/v1/chat/completions \
  -H "Authorization: Bearer $CROSSLINK_API_KEY" \
  -H 'Content-Type: application/json' \
  --data-binary @- <<JSON
{
  "model": "$CROSSLINK_MODEL",
  "messages": [{"role": "user", "content": "Hello!"}]
}
JSON
```

成功时，JSON 的 `choices[0].message.content` 中会有回复。使用 Demo 时，默认内容如下。

```text
[Mock] Model: mock-gpt4. Received 1 messages. This is a simulated response.
```

<details>
<summary>没有收到回复？按现象排查</summary>

- **无法连接**：确认端口 80 没有被占用，检查下方服务状态和日志，再请求 `/health`。
- **401 或 403**：确认当前终端已设置网关密钥，且密钥允许所选模型和协议。
- **找不到模型或上游报错**：检查 `CROSSLINK_MODEL` 是否与后台的模型名称一致，再核对供应商模型 ID、密钥和余额。
- **登录失败**：`ADMIN_PASSWORD` 仅用于初始化。改密后以数据库为准，修改 `.env` 不会重置密码。
- **大请求返回 413**：模型 API（`/v1/`）单个请求上限为 10 MB，其他端点为 50 MB。如果 413 在后台完全查不到记录，说明请求在到达网关之前就被前置的反向代理拒绝了：把它的 `client_max_body_size` 调到不低于网关的上限（nginx 默认只有 1 MB）。

```bash
docker compose --env-file .env -f deployments/docker-compose.prod.yaml ps
docker compose --env-file .env -f deployments/docker-compose.prod.yaml logs --tail=80 gateway
```

</details>

## SDK 迁移

两个示例都复用上一步的环境变量。试着用 Anthropic SDK 请求映射到 DeepSeek 的 `team-chat`，观察同一个模型如何用两种协议返回结果。

| API | `base_url` | HTTP |
|---|---|---|
| OpenAI Chat Completions | `http://localhost/v1` | `POST /v1/chat/completions` |
| OpenAI Responses | `http://localhost/v1` | `POST /v1/responses` |
| Anthropic Messages | `http://localhost` | `POST /v1/messages` |

<details>
<summary>OpenAI · Python</summary>

```bash
python -m pip install openai
```

```python
import os
from openai import OpenAI

client = OpenAI(base_url="http://localhost/v1", api_key=os.environ["CROSSLINK_API_KEY"])
response = client.chat.completions.create(
    model=os.environ["CROSSLINK_MODEL"],
    messages=[{"role": "user", "content": "Hello!"}],
)
print(response.choices[0].message.content)
```

</details>

<details>
<summary>Anthropic · Python</summary>

```bash
python -m pip install anthropic
```

```python
import os
from anthropic import Anthropic

client = Anthropic(base_url="http://localhost", api_key=os.environ["CROSSLINK_API_KEY"])
response = client.messages.create(
    model=os.environ["CROSSLINK_MODEL"],
    max_tokens=256,
    messages=[{"role": "user", "content": "Hello!"}],
)
print(response.content[0].text)
```

</details>

**迁移已有应用**时，先把应用原有的模型名映射到上游，再切换 `base_url`。如需保留客户端密钥，可在后台批量导入现有密钥（每次最多 100 条），限制可用模型和协议。先验证一条请求，再逐步切换流量。

## Agent 客户端适配清单

**13 款客户端全部通过适配测试。**

表中的“三协议”指 OpenAI Chat Completions、OpenAI Responses 和 Anthropic Messages。

| 序号 | 客户端 | 形态 / 定位 | 协议范围 | 适配结果 |
|---:|---|---|---|:---:|
| 1 | Codex | 开发工具 | OpenAI 协议 | 通过 |
| 2 | Claude Code | 终端 CLI | Anthropic | 通过 |
| 3 | OpenClaw | 个人 AI 助理 | 三协议 | 通过 |
| 4 | OpenCode | 终端 CLI | 三协议 | 通过 |
| 5 | AnythingLLM | RAG 客户端 | OpenAI 兼容 | 通过 |
| 6 | ZCode | 客户端 | 三协议 | 通过 |
| 7 | WorkBuddy | 客户端 | OpenAI 兼容 | 通过 |
| 8 | Trae | AI IDE | 三协议 | 通过 |
| 9 | OpenDesign | 客户端 | OpenAI + Anthropic | 通过 |
| 10 | AutoClaw | 客户端 | 三协议 | 通过 |
| 11 | Cherry Studio | 通用 AI GUI | 三协议 | 通过 |
| 12 | Dify | AI 应用编排平台 | OpenAI 兼容 | 通过 |
| 13 | n8n | 工作流编排平台 | 三协议 | 通过 |

## 深入了解

- [路由与容灾](docs/routing-and-failover.md) · 比较加权随机、轮询、最低延迟、最低成本等策略，使用 `x-crosslink-fallback-*` 响应头排查切换。
- [模型映射](docs/model-mapping.md) · 为应用保留稳定的模型名，在网关侧切换或增加上游。
- [MCP 网关](docs/mcp-gateway.md) · 注册服务、发现工具、配置调用权限和审计。
- [API 参考](docs/api-reference.md) · 查看请求格式、错误码及[本机 OpenAPI 定义](http://localhost/openapi.json)。
- [部署与配置](docs/deployment.md) · 手动安装、国内镜像、源码构建（Go 1.26.2+）、国密及多实例部署。另见[架构设计](docs/architecture.md)和[更新日志](CHANGELOG.md)。

<details>
<summary>查看 MCP 管理后台和网关架构图</summary>

![MCP](imgs/MCP_zh.png)

![CrossLink](imgs/Architecture_zh.png)

</details>

## 性能

在 2 vCPU、1.6 GB 内存的云主机上，调优后的 Nginx 配置在 **3,000 个并发流式用户**下测得 100% 成功率，5,000 个用户时降至 97.9%。这里统计的是同时连接的用户数，不能直接换算为每秒请求数。

<details>
<summary>查看两组配置和资源峰值</summary>

真实部署实测(2026-12,2 vCPU / 1.6 GB 云主机,Docker Compose 全家桶:
gateway + nginx + PostgreSQL + Redis):

**基线配置**(nginx `worker_connections=1024`):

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

</details>

## 升级

一条脚本即可更新已有安装：后端变更前先备份配置，切换镜像后等待健康检查，
新版本起不来时自动换回上一个版本：

| 命令 | 用途 |
|---|---|
| `bash scripts/upgrade.sh --check` | 上游有没有新提交？（不做任何改动） |
| `bash scripts/upgrade.sh --status` | 当前运行的版本与记录 |
| `bash scripts/upgrade.sh` | 前端 + 后端 |
| `bash scripts/upgrade.sh --frontend` | 仅管理后台 |
| `bash scripts/upgrade.sh --backend` | 仅网关 |
| `bash scripts/upgrade.sh --rollback` | 回到升级前的版本 |
| `bash scripts/upgrade.sh --recover-env` | 从运行中的容器重建损坏的 `.env` |

<details>
<summary>查看退出码、备份策略和回滚说明</summary>

- **先检查：** `--check` 用约一秒比较已部署的提交与上游最新提交，不构建任何东西。
  退出码：`0` 已是最新，`10` 有更新，`2` 无法判断。没有新版本时直接运行升级会立即
  返回——不构建、不重启。
- **脚本自己拉取代码。** 本地构建编译的是磁盘上的代码，所以代码落后于上游时，脚本会
  先把它快进到新提交——不用手动 `git pull`。只做快进，且只在检出干净时进行：如果你
  有本地修改、自己的提交或处于游离 HEAD，脚本会停下（退出码 `3`），这些留给你处理。
  升级失败、恢复上一个镜像时，代码也会一并退回。设置 `CROSSLINK_NO_FETCH=1` 可保持
  检出不动。
- **其它一律不变。** 升级只替换镜像——密码、API Key、`.env` 和数据卷都保持原样。
- **先校验 `.env`。** 它是整个安装里唯一无法再生的文件（丢了 `ENCRYPTION_KEY`，
  已存的供应商密钥就解不开）。因此每条命令都会先确认它完整、密钥格式正确，不通过
  就拒绝执行，不做任何改动。如果是误编辑或写入中断造成的损坏，用 `--recover-env`
  从运行中的容器重建——容器里还保留着最后一次正确的值，重建过程不会把它们打印出来。
- **中断时间：** 前端切换时连接会短暂中断。后端是单副本，重启期间有短暂不可用
  （在途流会先排空）。如果新版本未能就绪，会自动恢复上一个镜像，并把失败的启动
  日志保存到 `backups/`，事后可以查看原因。
- **备份**在后端切换前写入 `backups/`（保留最近 5 份），因为新版本启动时可能执行
  数据库迁移。备份包含所有表的结构，以及全部配置表的数据（用户、供应商、Key、
  规则），但不包含 `usage_logs` 这类高增长表的数据——所以无论网关跑了多少流量，
  备份的耗时和大小都不变。恢复它能找回配置；历史数据请另行安排完整备份。
  `CROSSLINK_BACKUP_MODE=full` 改为完整备份，`CROSSLINK_NO_BACKUP=1` 跳过备份。
- **一台机器只装一套。** 两套安装会共用镜像标签，互相切换对方的镜像；脚本检测到
  这种情况会拒绝执行。

国内网络默认使用 CN 版 Dockerfile 构建镜像（预配置 Go/npm 国内镜像）；
`CROSSLINK_CN=0` 改用标准版。

同时内置：生产就绪的 Nginx 配置（TLS、安全头、SSE 流式支持）位于
`deployments/nginx/`，Caddyfile 提供 HTTPS 自动签发，systemd unit 用于裸机部署，
国密（SM2/SM3/SM4）专用部署含 GmSSL/Nginx + TLCP 位于 `deployments/gm/`。

→ 全部部署方式与多实例扩展说明见 [部署文档](docs/deployment.md)。

</details>

## 路线图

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

感谢 **[GEEKHONER](https://geekhoner.com/)** 赞助 CrossLink。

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
