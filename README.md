<p align="center">
  <img src="./.github/logo.png" width="94" alt="林语" />
</p>

<h1 align="center">林语 · Linyu Server</h1>

<p align="center">林语的自托管服务端。桌面和移动客户端共用一套账号、会话、文件和通话服务。</p>

<p align="center">
  <a href="./go.mod"><img src="https://img.shields.io/badge/Go-1.26.5-087E9F?logo=go&amp;logoColor=white" alt="Go 1.26.5" /></a>
  <a href="./go.work"><img src="https://img.shields.io/badge/workspace-9%20submodules-2582F5" alt="Go 工作区中的 9 个子模块" /></a>
  <a href="./docker-compose.yml"><img src="https://img.shields.io/badge/Docker-Compose-2577CC?logo=docker&amp;logoColor=white" alt="Docker Compose" /></a>
  <a href="./LICENSE"><img src="https://img.shields.io/badge/license-Apache%202.0-516579" alt="Apache 2.0" /></a>
</p>

<p align="center">
  <a href="#快速开始">快速开始</a> ·
  <a href="#验证服务">验证服务</a> ·
  <a href="#docker-部署">Docker 部署</a> ·
  <a href="#模块导览">模块导览</a> ·
  <a href="https://github.com/linyu-im/linyu-client">桌面端</a> ·
  <a href="https://linyu.chat">官网</a>
</p>

## 运行方式

| 目标 | 从这里开始 |
| --- | --- |
| 在一台电脑上体验消息与文件收发 | 使用[本地配置](#快速开始)运行一个 Go 进程，数据保存在 `linyu/` 目录 |
| 和手机或其他电脑联调 | 先[验证服务](#验证服务)，再为所有设备配置能访问的网关和文件根地址 |
| 给团队部署 | 对照 [Docker 部署](#docker-部署)配置数据卷、数据库和反向代理，按需接入 LiveKit 等服务 |

```mermaid
flowchart LR
    C["桌面端 · 移动端"] -->|HTTP / WebSocket| G["林语网关"]
    G --> M["账号 · 联系人 · 聊天 · 过往"]
    G --> F["云盘 · 文件传输"]
    M --> D[("SQLite / MySQL")]
    F --> S[("本地文件 / OSS / S3")]
    C -. 音视频媒体 .-> L["LiveKit"]
    G -. 房间与令牌 .-> L
```

网关接收 HTTP 请求和 WebSocket 连接。客户端通过网关获取通话令牌，音视频流由客户端与 LiveKit 直接传输。只验证文字和文件收发时，无需部署 LiveKit。

## 快速开始

### 1. 获取源码

准备 [go.mod](./go.mod) 指定的 Go 1.26.5 或兼容的更新版本。从仓库根目录运行命令，保留 [go.work](./go.work) 和各子模块目录。

```sh
git clone https://github.com/linyu-im/linyu-server.git
cd linyu-server
mkdir linyu
```

### 2. 配置本地服务

把下面的内容保存为 `linyu/config.local.yml`，将 `jwt.secret` 的占位符替换为本机生成的随机密钥。这个目录已由 [.gitignore](./.gitignore) 忽略。完整字段见[配置模板](./assets/config/config.example.yml)，请勿将真实凭据写入模板。

```yaml
server:
  port: 9088
  route-prefix: /api
  node-id: 1
jwt:
  secret: "REPLACE_WITH_YOUR_OWN_RANDOM_SECRET"
  expire-hours: 24
rdb:
  type: sqlite
  sqlite:
    db-path: ./linyu/db
    db-name: linyu
cache:
  type: otter
  otter:
    capacity: 10000
event-bus:
  type: local
storage:
  type: local
  space-quota: 1073741824
  local:
    base-url: http://127.0.0.1:9088
    file-path: ./linyu/storage
vector:
  type: chromem
  chromem:
    path: ./linyu/chromem
```

这份配置使用本地 SQLite、内存缓存、进程内事件总线和本地向量存储。启动时会自动建表。文件保存在 `linyu/storage/`，每个账号的云盘配额为 1 GiB。

> [!IMPORTANT]
> **新账号注册需要邮箱验证码。** 这份配置没有启用邮件投递。要接收注册或找回密码邮件，请补充 [SMTP 配置](#配置与依赖)。仅在隔离的开发环境中，可在顶层添加 `email: { log-code: true }`，重启后点击「获取验证码」，从终端读取验证码。此时仍会尝试投递邮件，未配置 SMTP 时会记录发送失败。

### 3. 启动网关

```sh
go run . -config ./linyu/config.local.yml
```

首次运行会下载 Go 依赖。看到监听地址后，保留这个终端并打开另一个终端验证服务。若希望直接用 `go run .`，请先复制 `assets/config/config.example.yml` 为 `assets/config/config.yml`，填写独立的 `jwt.secret` 并按需修改配置。默认路径下的运行配置仅保存在本机。

> [!IMPORTANT]
> 从旧版升级前，请先在仓库外备份原来的 `assets/config/config.yml`。如果曾经使用过仓库中公开的密钥或密码，请在对应服务上轮换并更新本地配置。仅删除文件不会清除已有的 Git 历史。

> [!NOTE]
> 网关默认监听所有网络接口。`storage.local.base-url` 只决定文件链接的地址，不能限制谁可以连接网关。本地测试时请限制端口访问范围。

## 验证服务

用无需登录的 [LDAP 开关接口](./linyu-auth/pkg/api/login.go)检查网关。这个请求不会创建账号或发送邮件。

```sh
curl -X POST http://127.0.0.1:9088/api/auth/v1/login/enable/ldap
```

使用上面的配置时，预期返回 HTTP 200，响应中 `code` 为 `0`、`data` 为 `false`。这里的 `false` 表示 LDAP 未开启。此步骤仅验证 HTTP 路由，完整联调还应检查以下三项。

| 验证项 | 操作与预期结果 |
| --- | --- |
| 登录与消息 | 在[桌面端](https://github.com/linyu-im/linyu-client#连接自建服务)登录页打开「网络设置」，填入 `http://127.0.0.1:9088`。登录后保持会话打开，另一账号发来的消息应直接出现 |
| 手机与文件 | 在[移动端](https://linyu.chat/docs/mobile-development)登录页打开服务器设置，使用手机能访问的 HTTPS 域名。将 `storage.local.base-url` 改为同一可达地址并重启，再上传新图片，检查两端能否打开原图 |
| 通话 | 配置 LiveKit 后，用两台设备发起语音或视频通话，检查接听、双向媒体和挂断 |

客户端填写**服务根地址**，不要附加 `/api`。反向代理应保留 `/api` 路径，并允许 `/api/ws` 升级为 WebSocket。手机上的 `127.0.0.1` 指向手机本身。

## 配置与依赖

当前可选实现见[配置定义](./linyu-common/pkg/config/)。按使用场景选择依赖即可。

| 配置项 | 本地示例 | 扩展选项 |
| --- | --- | --- |
| `rdb.type` | `sqlite` | `mysql`，存储账号、会话和消息等关系数据 |
| `cache.type` | `otter` | `redis`，供多个进程共享缓存 |
| `event-bus.type` | `local` | `rocket`，使用 RocketMQ 传递事件 |
| `storage.type` | `local` | `oss` 或 `s3`，使用对象存储 |
| `vector.type` | `chromem` | `weaviate`，为 AI 记忆提供向量存储 |

### 接入外部服务

| 服务 | 需要配置的内容 |
| --- | --- |
| 邮箱验证码 | 在 `email` 下填写 `host`、`port`、`form-addr`、`username` 和 `password`。当前[邮件模块](./linyu-common/pkg/email/email_util.go)使用 `form-addr` 作为发件地址和 SMTP 登录账号 |
| 统一认证 | LDAP 和 Gitee OAuth 分别在 `auth.ldap` 和 `auth.gitee` 中配置 |
| 语音与视频 | 部署 LiveKit，在 `livekit` 下填写 `host`、`key` 和 `secret`，再将 `enabled` 设为 `true`。客户端也需能访问媒体服务 |
| AI 记忆 | AI 模块使用 Eino，嵌入模型设置见 `ai.embedding`。模型服务需要单独配置 |

## Docker 部署

[Dockerfile](./Dockerfile) 构建 Linux amd64 服务端镜像。[Compose 文件](./docker-compose.yml) 包含 MySQL、服务端、官网和 Caddy。只启动数据库与网关时，可以跳过官网镜像与 Caddy。

1. 复制 [.env.example](./.env.example) 为根目录下的 `.env`，设置 `MYSQL_ROOT_PASSWORD`，或通过环境变量传入。已有 MySQL 数据卷需要填写当前密码，修改变量不会重置数据库密码。
2. 将[配置模板](./assets/config/config.example.yml)复制到宿主机的 `/workspace/data/linyu-server/config/config.yml`，或调整 Compose 挂载路径。确保容器用户（UID 10001）能读取配置并写入 `/workspace/data/linyu-server/data`。填写独立的 JWT 密钥，关闭 `email.log-code`，留空 `email.fixed-code`。
3. 使用 MySQL 时将 `rdb.type` 设为 `mysql`，`rdb.mysql.host` 设为服务名 `mysql`，端口为 `3306`。在 YAML 中单独填写数据库名和有效的数据库账号、密码。服务端不会自动将 Compose 的环境变量填入 YAML。按需调整端口映射和文件根地址。
4. 在仓库根目录执行以下命令，待数据库健康检查通过后，按[验证服务](#验证服务)检查网关。

```sh
docker build -t linyu-server:latest .
docker compose up -d mysql server
docker compose ps
docker compose logs --tail 50 server
```

完整站点还需准备 `linyu-official:latest` 镜像，按自己的域名修改并挂载 [Caddyfile](./deploy/caddy/Caddyfile)。也可参考 [Nginx 配置](./deploy/nginx/conf.d/linyu.conf)。升级前请同时备份数据库和文件目录。

## 模块导览

入口文件是 [mian.go](./mian.go)。各模块通过 Go 工作区一起构建，默认由同一个进程加载。

| 模块 | 职责 |
| --- | --- |
| [linyu-gateway](./linyu-gateway/) | Gin 路由、身份校验和请求日志 |
| [linyu-auth](./linyu-auth/) | 注册、登录、密码重置、LDAP 与 OAuth |
| [linyu-basic-service](./linyu-basic-service/) | 联系人、群组、会话、消息、公告、过往 |
| [linyu-im](./linyu-im/) | WebSocket 连接、消息投递、回执与离线补拉 |
| [linyu-cloud-drive](./linyu-cloud-drive/) | 文件分类、分片上传、分享与回收站 |
| [linyu-voip-chat](./linyu-voip-chat/) | 通话信令、LiveKit 令牌和房间管理 |
| [linyu-application](./linyu-application/) | 应用中心的列表查询与关键词搜索 |
| [linyu-ai](./linyu-ai/) | Eino 模型编排、机器人与记忆检索 |
| [linyu-common](./linyu-common/) | 配置、数据库、缓存、存储、事件、邮件与多语言支持 |

## 开发与测试

在仓库根目录执行以下命令。使用完整模块路径可覆盖 [go.work](./go.work) 中的子模块，避免只测试根模块。

```sh
go test github.com/linyu-im/linyu-server/...
go build -o ./linyu/linyu-server .
```

如需自定义资源路径，启动时可用 `-locales` 和 `-email-templates` 指定[语言包](./assets/locales/)和[邮件模板](./assets/email_templates/)目录。

欢迎通过 [Issues](https://github.com/linyu-im/linyu-server/issues) 提交复现步骤、Go 版本和脱敏后的日志。提交 Pull Request 时，请说明涉及的模块、配置变化、数据迁移及测试结果。交流与联系可查看[林语社区](https://github.com/linyu-im/linyu-client#加入社区)。

---

## 开源说明

林语服务端采用 [Apache License 2.0](https://www.apache.org/licenses/LICENSE-2.0)。在遵守许可条款的前提下，你可以使用、修改、分发项目代码，也可以将其用于商业项目。完整条款见 [LICENSE](./LICENSE)。

分发源码或二进制文件及容器镜像时，请随附许可证副本，在修改过的文件中显著标明改动，并按协议要求保留相关版权、专利、商标和署名声明。如原作品带有 `NOTICE` 文件，请保留其中适用的署名信息。

第三方依赖、容器镜像、模型与外部服务适用各自的许可或服务条款。除说明项目来源等协议允许的情形外，代码许可不授予使用林语商标的权利。

---

## 免责声明

> [!CAUTION]
> 请仅将林语用于合法、合规的用途。请勿未经授权访问、收集或披露用户的账号资料、通信内容或存储文件。

### 1. 基本声明

林语服务端按「现状」提供。除适用法律另有要求或双方另有书面约定外，林语团队及贡献者不作明示或默示的保证。

### 2. 使用风险

服务可用性和数据完整性会受到部署环境、网络、存储与外部依赖的影响。升级或迁移前，请备份数据库、配置与文件，并验证备份能否恢复。

### 3. 责任限制

在适用法律允许的范围内，除另有书面约定外，林语团队及贡献者不对因使用或无法使用本软件造成的数据丢失、服务中断、业务损失或其他损害承担责任。具体范围见 [LICENSE 第 7、8 条](./LICENSE)。

### 4. 用户与运营者义务

部署和运营服务时，请遵守适用法律法规，向用户说明个人信息的用途、保存期限及删除方式。请按职责分配访问权限，并妥善保护密钥、日志、备份及第三方服务凭据。

### 5. 项目维护

林语团队可能更新功能、调整兼容范围或停止维护某个版本。自建服务升级前，请在独立环境验证数据迁移和客户端兼容性。

### 6. 开源贡献

提交代码、文档或素材前，请确认你有权提供这些内容。请勿在公开的 Issue、日志、截图或测试数据中包含真实密钥、用户数据或生产环境的配置。

### 7. 其他

本说明不改变 [Apache License 2.0](./LICENSE) 授予的权利或规定的义务。依法不能免除的责任仍由相关方承担。如本声明中的个别条款无效，其余条款在法律允许的范围内继续适用。
