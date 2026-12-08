# CrossLink 首次 Docker 部署问题记录(实测全流程)

> **修复状态(2026-12-08 第四轮:install.sh 交互修复)**:install.sh 的 init
> 环节曾整屏空白无提示——`docker run -t` 把容器 stderr 并入客户端 stdout 流,
> `init -out - > .env` 的重定向把全部提示语吞进 .env(实测确认:.env 内容为五
> 行提示 + 报错)。修复:挂载工作目录 + `init -out /host/.env` 直接写文件,
> `--user ${SUDO_UID:-$(id -u)}` 保证文件属主。已用伪 TTY 端到端验证:提示上屏、
> .env 规范、交互输入的 admin 密码可登录。
> 连带新发现 P11(已修,2026-12-08):重跑 init 换 DB 密码后,旧 pgdata 卷仍是旧密码
> 初始化的库 → gateway SASL 认证失败重启循环。注意"删光容器和镜像"清不掉卷
> (postgres 密码在卷里,需 `down -v` / `docker volume rm`)。修复:① postgres.go 在
> 28P01 错误上附加 hint(卷沿用旧密码 / down -v 重建);② install.sh 在 init 提问前
> 检测已有卷并预警"输入原安装的 DB 密码"。均已实测验证。

> **修复状态(2026-12-07 第二轮)**:P5/P6/P7/P8/E1/E7 已修复并在服务器完成
> 全新安装验证(build → init → up 一次成功,init 生成的密码可登录,种子用户名
> `admin`,`/openapi.json` 返回 JSON,`deepseek-chat` 模型可用,Demo 模式走 `.env`
> 开关)。P1/P3/P4(网络类)的根治(预构建镜像)与 P9(demo key 自动生成)、
> P10(文档)待后续批次。README/部署文档快速开始已改为 init + prod compose 流程。
> 验证过程中新发现并已修复:compose 需 `--env-file .env` 显式指定仓库根目录的
> `.env`(默认只在 compose 文件所在目录找);`docker compose build` 会被
> `${VAR:?}` 插值卡住(改为文档用普通 `docker build`)。

- **日期**:2026-12-07
- **测试环境**:腾讯云 Ubuntu 24.04,2C/1.6G RAM + 1.9G swap/50G 盘,Docker 27.5.1 + Compose v2.32.4(云镜像预装,`daemon.json` 已配腾讯 registry mirror)
- **用户画像**:第一次部署 CrossLink 的国内用户,严格按 README「快速开始」操作,不用 UI 只按文档走
- **仓库版本**:GitHub main @ `59ccbb8`
- **每条记录**:现象 → 原因 → 用户被迫的绕法 → 建议方案

**结论先行**:从 clone 到第一个成功请求,实际耗时约 **65 分钟、5 个阻断级问题、3 次容器崩溃重启**。README 承诺的"一条命令启动"在这台国内机器上**零步可走通**,每一步都需要用户自行摸索绕法。

---

## 一、阻断级问题(不解决就无法完成首次部署)

### P1. `git clone` GitHub 直接失败

- **现象**:`git clone https://github.com/HotRiceNoodles/CrossLink.git` 两次均在 ~90 秒后报
  `fatal: unable to access ... GnuTLS recv error (-110)`。`curl -I` 能通,真实传输被掐断。
- **用户绕法**:自行找加速镜像。实测 `gh-proxy.com` 可用;`ghproxy.net`、`ghfast.top` 失败。
- **建议**:README「国内网络」章节给出镜像 clone 命令;或提供 gitee 镜像 / release tarball。

### P2. `docker compose up` 无 docker 组权限

- **现象**:非 root 用户立即报 `permission denied ... /var/run/docker.sock`。
- **建议**:文档补一句 `sudo usermod -aG docker $USER`;或安装脚本处理。

### P3. dev 变体(README 默认路径)`go mod download` 无限挂起

- **现象**:`docker-compose.dev.yaml` 构建卡在 `RUN go mod download` ≥5 分钟无输出、无报错。
- **原因**:`deployments/docker/Dockerfile` 未设 `GOPROXY`,默认 `proxy.golang.org` 国内完全不通(实测超时);`goproxy.cn` 0.04s 可达。
- **用户损失**:新手以为是正常编译,平均浪费 10 分钟才能想到换 cn 变体。
- **建议**:所有 Dockerfile 统一 `ENV GOPROXY=https://goproxy.cn,direct`(对海外无损害,direct 兜底);或至少快速失败。

### P4. CN 变体前端构建仍直接 clone GitHub(可靠性风险)

- **现象**:`Dockerfile.frontend.cn` 只换 npm registry,**第 4-5 行仍 `git clone https://github.com/...`**。本次实测容器内 clone 成功了(宿主机失败),说明封锁是概率性的——比确定性失败更难排查。
- **建议**:build arg 支持 `FRONTEND_REPO_URL` 注入;或前端 dist 走 release 附件,免构建期访问 GitHub。

### P5. 种子供应商 `${DEEPSEEK_API_KEY}` 无处注入、错误信息误导

- **现象**:compose 不透传该变量、文档未提。用户不 export 时密钥以字面量 `${DEEPSEEK_API_KEY}` 发给上游,返回
  `provider auth failed: Authentication Fails (auth header format should be Bearer sk-...)` —— 用户会去纠结密钥"格式",而不是意识到根本没配置。
- **建议**:启动时检测未展开的 `${...}` 并告警;compose 透传;管理台 Providers 页面标注"密钥未配置"。

### P6. README 示例的模型名不存在

- **现象**:`/v1/models` 实际只有 `claude-sonnet-4-20250514`(种子映射名)。README 快速开始两个示例都用 `deepseek-chat`,直接照抄报错。
- **建议**:文档示例改用种子实际暴露的模型名,或种子里同时注册 `deepseek-chat`。

### P7. gateway 三连崩溃:逐个暴露的 fail-closed 检查

按时间顺序,每次重启才看到下一个错误,像剥洋葱:

1. `insecure default admin password detected` → 退出。**且 compose 的 gateway 服务没有 `environment:` 段**,用户在宿主机 `export CL_ADMIN_PASSWORD` 传不进容器,config.yaml 又是 COPY 进镜像的(改了要重建)。
2. 注入密码后 → `insecure default gateway auth_key detected` → 退出。
3. 注入 auth_key 后 → `settle journal mkdir data: permission denied` → 退出。**容器以非 root 运行,`/app/data` 无卷挂载且属 root,现有 compose 文件在任何机器上都起不来。**
- **用户绕法**:写 override 文件注入 3 个环境变量 + bind mount 数据目录(新手几乎不可能独立完成)。
- **建议**(关键):
  - fail-closed 检查**合并为启动前一次性校验报告**;
  - compose 增加 `env_file: .env` 和 `volumes: - gateway-data:/app/data`;
  - 或首启自动生成随机密码打印一次(优于拒绝启动)。

### P8. 安全检查与实际状态自相矛盾(严重)

- **现象**:容器因"默认弱密码"拒绝启动,但种子用户在检查杀死进程前**已用 `admin123` 写库**;之后设置 `CL_ADMIN_PASSWORD` **不会更新已存在用户**。
- **后果**:走完整个"修复"流程后,真实密码依然是文档里从未写过的默认值 `admin123`。fail-closed 既没挡住部署,也没挡住弱密码。
- **附加异常**:配置 `admin.username: admin`,库里种出来的用户名却是 `crosslink`(来源未查明,`ensureAdminUser` 用的是 `cfg.Username`)。文档无处提及此用户名,UI/API 用户无法得知该用什么登录。
- **建议**:种子逻辑与 fail-closed 检查统一顺序(先校验后种子);`CL_ADMIN_PASSWORD` 变更应作用于种子用户;用户名来源问题需排查。

### P9. Demo 模式与 README 描述不符

- **现象**:README 说 `demo.enabled: true` 即有"内置 Demo Key",实际报 `demo.enabled is true but demo.api_key is empty` 拒绝启动。
- **绕法**:再注入 `CL_DEMO_API_KEY`。
- **建议**:demo 模式本为零成本体验,应默认自动生成 key 并打印/展示在 `/demo` 页。

### P10. 管理端 API 的隐性约定(CLI/API 用户视角)

- 改密后旧 token 立即失效(合理但需重新登录);写操作强制 `X-Requested-With: XMLHttpRequest`(CSRF),报错只说 missing header,文档未提。
- 改密端点是 `/admin/api/auth/change-forced-password`,字段为 `current_password/new_password/confirm_password`(试错 3 次才对)。

## 二、体验级问题

| # | 问题 | 说明 |
|---|------|------|
| E1 | `/openapi.json` 被 SPA fallback 吞掉 | README 宣称"开箱即用",compose 部署下 nginx `try_files` 返回 index.html,永远到不了 gateway |
| E2 | 每次启动刷 `ERROR` 级噪音 | `license verification unavailable`(社区版正常态)、`record not found`(GORM 预期查询)都以 ERROR 级输出,淹没有效错误 |
| E3 | `failed to seed prompt templates ... no such file` | WARN,但说明镜像内容不完整 |
| E4 | 构建耗时 ~8 分钟(2C/1.6G + swap) | **没有预构建镜像可用**,每个用户都要完整编译 Go + 前端 |
| E5 | 无 `.env` 样例 | compose 不读 `.env`,所有配置只能改镜像内文件或写 override |
| E6 | `git rev-parse` 在构建中失效 | `.dockerignore` 排除 `.git`,版本 commit 信息为空(次要) |
| E7 | gateway 服务无 restart 策略(dev/cn 变体) | 崩溃后不自动拉起,排障更混乱 |

## 三、完整时间线(实测)

| 时刻(约) | 事件 | 累计 |
|---|---|---|
| 0:00 | clone 失败 ×2 | 3 min |
| 0:03 | 找到镜像 clone 成功 | 5 min |
| 0:05 | 权限错误,改 sudo | 6 min |
| 0:06 | dev 变体卡 go mod download | 16 min |
| 0:16 | 换 cn 变体重新构建 | 24 min |
| 0:24 | 容器起,gateway 崩溃(admin 密码) | 26 min |
| 0:28 | 崩溃(auth_key) | 30 min |
| 0:32 | 崩溃(settle journal 权限) | 34 min |
| 0:36 | 全部容器 Up | 38 min |
| 0:40 | 登录受挫(用户名/密码均不符文档) | 46 min |
| 0:48 | 强制改密 + token 失效 + CSRF 头 | 54 min |
| 0:56 | 建 Key 成功;首请求失败(P5/P6) | 60 min |
| 1:02 | 开 Demo 模式又崩(P9),补 key 后跑通 | **65 min** |

## 四、方案建议(下一步统一讨论)

**核心判断:慢的根源不是单一 bug,而是三件事——没有预构建产物、配置注入通道缺失、文档与环境现实脱节。**

1. **发布预构建镜像(提速最大的一项)**
   - CI 推送到 GHCR,国内同步(阿里云 ACR / 腾讯 TCR 个人版免费);
   - compose 默认 `image:` 直接 pull,`build:` 仅作 fallback;
   - 预期效果:8 分钟构建 → 1 分钟内拉起,且彻底绕开 P3/P4(Go/npm/GitHub 网络问题全部消失)。
2. **官方 `install.sh` / `crosslink init` 作为主入口**
   - 检测/安装 docker、处理用户组;
   - 生成随机密钥写入 `.env`(项目里已有 `internal/install` 完整实现,compose 路径却没用上!);
   - 自动选 cn/默认变体、配 registry mirror;
   - `curl -fsSL ... | bash` 一条命令到登录页。
3. **修 compose 骨架**:`env_file: .env`、gateway 数据卷、restart 策略、demo 开关、透传 `DEEPSEEK_API_KEY` 等常用变量。
4. **fail-closed 检查合并**:启动前一次性校验并列出全部问题 + 给出每项的精确修复命令。
5. **种子/引导一致性**:修复 P8(密码不生效、用户名来源)、P6(示例模型名)、P9(demo key)。
6. **README 国内章节**:clone 镜像、registry mirror、常见崩溃码对照表。

## 附:本次实测的最终可用配置

`/tmp/override.yaml`(叠加在 `docker-compose.cn.yaml` 上):

```yaml
services:
  gateway:
    environment:
      CL_ADMIN_PASSWORD: "Test-Cl-2026-Pass"      # 实际不生效,见 P8
      CL_GATEWAY_AUTH_KEY: "test-gw-auth-key-2026"
      CL_DEMO_ENABLED: "true"
      CL_DEMO_API_KEY: "cl-demo0123456789abcdef0123456789abcdef0123456"
    volumes:
      - /home/ubuntu/cl-data:/app/data             # 见 P7-3
```

实际登录凭据:`crosslink` / `admin123`(首次登录强制改密)。Demo 请求验证:
`curl -X POST http://localhost/v1/chat/completions -H "Authorization: Bearer cl-demo..." -d '{"model":"mock-sonnet","messages":[...]}'` ✅
