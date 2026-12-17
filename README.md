<h1 align="center">
  <img src="assets/logo.png" alt="Nexora" width="72" height="72" />
  <br />
  Nexora
</h1>

<p align="center">Nexora 是一个自托管的 ChatGPT Web API 转发服务。它通过 ChatGPT 网页端账号调用上游能力，并向外提供 OpenAI 兼容接口、Anthropic 兼容接口、在线画图工作台、账号池管理、图片管理、日志审计和 Web 管理面板。</p>

> [!WARNING]
> 免责声明：
>
> 本项目基于对 ChatGPT 网页端相关接口的技术研究实现，面向个人学习、技术研究和技术交流场景。本项目不面向商业服务场景，作者不提供商业使用支持。
>
> - 使用者不得将本项目用于破坏市场秩序、恶意竞争、套利、刷量、账号滥用或绕过平台限制。
> - 使用者不得将本项目用于生成、传播或协助生成违法、暴力、色情、未成年人相关内容，或用于诈骗、欺诈、骚扰等非法或不当用途。
> - 使用本项目可能导致账号被限制、临时封禁或永久封禁。
> - 使用者应自行承担全部风险和法律责任。
> - 使用本项目即表示你已理解并同意本免责声明。

> [!IMPORTANT]
> 请不要使用重要账号、常用账号或高价值账号进行测试。上游接口、风控策略、模型权限和额度规则可能随时变化，本项目不保证长期可用。

## 项目定位

Nexora 的目标是把 ChatGPT 网页端能力封装成可自托管的 API 服务，适合下列场景：

- 需要把 ChatGPT 网页端文本能力接入 OpenAI 兼容客户端。
- 需要通过 API 调用 ChatGPT 网页端图片生成和图片编辑能力。
- 需要集中管理多个 ChatGPT 账号、额度、限流状态和失败状态。
- 需要一个带权限控制的在线画图工作台。
- 需要在服务器端缓存、管理、下载和清理生成图片。
- 需要查看每次请求的完整处理链路和上游请求过程。

本项目是 Go 后端实现，后端入口为 `cmd/server/main.go`，前端静态产物由 Go 服务直接托管。

## 核心能力

### OpenAI 兼容接口

- `GET /v1/models`
- `POST /v1/chat/completions`
- `POST /v1/responses`
- `POST /v1/images/generations`
- `POST /v1/images/edits`

### Anthropic 兼容接口

- `POST /v1/messages`

### ChatGPT Web 上游能力

- 文本对话 SSE 流式转发。
- ChatGPT 网页端图片生成。
- ChatGPT 网页端图片编辑。
- 普通 1K 图片生成路线。
- Codex 高清图片生成路线，支持 2K 和 4K 规格。
- ChatGPT Web 图生图会下载 `image_url` 或读取上传的参考图。每次编辑最多并行下载 3 张，Web 路径最多并行处理 2 张参考图的转码和上传，按输入顺序用 `file-service://<file_id>` 在对话中引用。开启压缩时，静态 JPEG、PNG 会尝试以质量 85 转为 WebP，保持原始分辨率，仅在文件变小时使用。此质量值与生图请求的 `quality` 参数无关。
- 参考图转码使用内置的纯 Go 编码器 `github.com/kolesa-team/go-webp/v2`，独立部署和 Docker 均无需安装 `cwebp` 或 `libwebp`。每进程最多同时转码 2 张，编码器内部可并行计算。字节完全相同且同时处理的参考图共用一次转码，完成即移除，每次上传独立进行。单张排队、等待复用和转码共用 10 秒超时。超过 1600 万像素、任一边超过 16383 像素、带 EXIF 或 ICC 配置、动画图、已有 WebP 以及转码失败的图片均按原图上传。跟踪日志中可搜索 `reference webp` 查看压缩结果。普通聊天和 Codex 生图不执行此转码。
- 对话触发图片工具后解析并下载最终图片。
- Sentinel proof token、Turnstile token、SO token、Conduit token 和 trace id 请求头处理。
- 账号指纹复用，包括 `user-agent`、`oai-device-id`、`oai-session-id`、`sec-ch-ua` 等字段。
- 403 HTML 拦截识别和未输出前换号重试。
- 无输出错误时自动换号重试，避免拼接半截响应。

### 工具调用支持

- `/v1/chat/completions` 支持 OpenAI tools 格式，并返回标准 `tool_calls` / `finish_reason=tool_calls`。
- `/v1/messages` 支持将工具调用转换为 Anthropic `tool_use` 内容块。
- `/v1/responses` 支持输出 `function_call` item；流式模式会发送 `response.function_call_arguments.*` 生命周期事件。
- 推荐上游模型使用 canonical XML 工具块，长文本、代码和路径建议放入 CDATA：

  ```xml
  <tool_calls>
    <invoke name="read_file">
      <parameter name="path"><![CDATA[README.md]]></parameter>
    </invoke>
  </tool_calls>
  ```

- 兼容旧版 JSON `{"tool_calls":[...]}` 和旧 XML 工具标记。
- 会剥离上游工具 XML / JSON 标记，避免把 `<tool_calls>` 等内部标记直接显示给客户端。
- 会忽略 Markdown 代码块和 inline code span 中的工具调用示例，减少误触发。
- 支持 `tool_choice=none`、`required` 和强制函数名；不满足 required / forced 约束时返回协议级错误。

### 多模态输入

- 支持 OpenAI 风格图片输入。
- 支持 ChatGPT 文件上传链路中的图片上传、确认上传、图片指针引用。
- 支持 `input_file` / `file` 内容块的本地文本提取。
- 支持 TXT、Markdown 和轻量 PDF 文本提取。
- 含图片的 PDF 不做 OCR，会返回友好错误。

### 在线画图工作台

- 内置 Web 管理面板和在线画图页面。
- 支持文生图。
- 支持图生图。
- 支持多图参考编辑。
- 支持 `gpt-image-2` 和 `codex-gpt-image-2`。
- 支持 `1:1`、`16:9`、`9:16`、`4:3`、`3:4` 画幅。
- 支持 1K、2K、4K 清晰度。
- 支持图片任务、历史记录、图片归属和下载。
- 生图输入区提供提示词库，可搜索、筛选、预览并选用提示词；管理员可启停和刷新词源。
- 提示词库内置离线快照，远端刷新失败时继续使用已有缓存；刷新请求使用系统选定的代理出口。

### 账号池管理

- 支持直接导入 ChatGPT `access_token`。
- 支持导入带账号元数据的 JSON 记录。
- 支持账号类型、状态、额度、恢复时间和失败次数管理。
- 支持账号轮询选择。
- 支持图片账号并发控制。
- 支持普通账号和 Plus / Team / Pro 账号分层使用。
- 支持 Token 失效识别。
- 支持限流识别和恢复时间记录。
- 支持失败账号标记。
- 支持按账号类型筛选文本请求。

账号 `status` 在数据库、API 和 JSON 导出中统一使用 `active`（正常）、`limited`（限流）、`abnormal`（异常）、`banned`（封号）、`disabled`（禁用）。页面显示中文。升级后首次启动自动迁移旧库；调用方需改用英文值，中文和数字状态均会被拒绝。筛选示例：`GET /api/accounts?status=abnormal`。具体规则见[账号状态与迁移](docs/account-image-storage.md#账号状态)。

账号管理以邮箱作为稳定标识，去除首尾空白并忽略大小写。单条编辑和 2FA 验证码使用 `{"email":"user@example.com"}`；删除、批量状态/分组和刷新使用 `{"emails":["user@example.com"]}`。密码登录、邮箱验证码登录、2FA 登录和账号修复统一由注册模块处理，入口为 `POST /api/register/repair`。管理接口拒绝 `access_token`、`access_tokens` 和 `tokens` 作为选择条件。导入和投递接收接口接收 Token 凭据，访问上游时仍使用账号当前凭据。

刷新接口的空对象或 `{"emails":[]}` 表示刷新全部可刷新账号，跳过异常、封号和缺少邮箱的记录。注册修复会从注册配置中统一选择已入池异常账号和注册待接续记录。删除会在同一事务内清理该邮箱的号池记录、待接续记录和未入池密码记录；封号不包含在异常修复范围内。正在注册或修复中的账号会保留当前状态，等待注册页任务结束后再处理。

`nexora-auth` 的“投递目标”可填写本服务的 `http://127.0.0.1:3000/api/accounts/sends`（跨服务器时替换为号池服务可达地址），认证方式选择 Bearer，认证密钥填写本服务的管理员密钥。发送端自动携带 `X-Nexora-Event: registration.completed` 和 `Idempotency-Key`，单条和多条均使用同一个 `POST /api/accounts/sends` 接口，请求体为 1–100 项的账号数组，每项使用 `registrationId/email/password/mfaSecret/accessToken/refreshToken/sourceType` 格式，必填项为 `registrationId`、`email` 和 `accessToken`。有令牌即可按邮箱更新或新增并记为注册完成；密码、2FA 尚未补齐时仍可入池并保留凭据补全状态。传入的密码及 2FA 按发送端已确认的凭据保存，缺失字段不会清除号池已有值。重复投递及令牌更换不会为同一邮箱新增账号；已有分组、代理、额度和调用统计保留。整组通过校验后一次保存；单条请求的幂等键为注册 ID，多条为排序后注册 ID JSON 数组的 `sha256:` 摘要。接收确认仅表示账号已持久化，额度可随后在号池刷新；响应不返回账号凭据或整个号池列表。本地对接需要在 `nexora-auth` 的 `.env` 设置 `NEXORA_AUTH_ALLOW_PRIVATE_DESTINATIONS=true` 并重启该服务。发送端保存并启用目标后，新注册成功的账号自动投递，已有成功账号可在其号池点击“投递”。

### 权限和配额

- 支持通过 `CHATGPT2API_AUTH_KEY` 配置全局管理员密钥。
- 支持用户级密钥。
- 支持 admin / user 权限区分。
- 支持普通用户和高级用户等级。
- 支持图片日额度、月额度、总额度。
- 支持聊天日额度、月额度、总额度。
- 普通用户可限制为 1K 图片和 free 账号池。
- 高级用户可使用 Plus / Team / Pro 账号池和高清图片能力。

### 日志和可视化链路追踪

日志管理支持输入请求 ID 后回车或点击“查询”，可与类型、日期筛选组合使用。页面显示筛选后的真实总数，每页查询 10 条，支持查看超过 200 条的历史日志。“本页全选”仅选择当前页，“全选结果”选择当前筛选下的全部日志；翻页保留搜索条件和选择，变更筛选会清除选择。

终端会打印同一个 trace id 下的完整处理链路，便于排查请求失败原因。

每次 HTTP 请求都会生成独立的 Nexora 请求 ID，通过响应头 `X-Request-Id` 和 `X-Oneapi-Request-Id` 返回，成功、失败和流式响应均携带。NewAPI 可从 `X-Oneapi-Request-Id` 记录“上游请求 ID”；该 ID 与 Nexora 终端 trace 及调用日志详情中的 `request_id` 对应，可通过日志接口的 `q` 参数查询。客户端传入的请求 ID 单独记录在终端，不替代 Nexora 的请求 ID。

可看到的步骤包括：

- 客户端请求进入。
- 选择文本账号或图片账号。
- bootstrap ChatGPT 首页。
- 获取 Sentinel chat requirements。
- 计算 legacy proof input。
- 是否携带 proof、turnstile、SO token。
- 上传图片 metadata 请求。
- object storage PUT 上传。
- 标记文件 uploaded。
- 转换消息格式。
- 请求 `/backend-api/conversation`。
- SSE 开始、事件数量和结束。
- 图片任务 prepare。
- 图片任务 start。
- 轮询图片 tool records。
- 解析下载 URL。
- 下载生成图片。
- 失败后换号重试。
- 最终成功或失败。

敏感信息会脱敏，包括：

- `Authorization`
- access token
- refresh token
- id token
- cookie
- password
- secret
- `OAI-Device-Id`
- `OAI-Session-Id`
- 上传 URL query

关闭终端链路追踪：

```bash
CHATGPT2API_TRACE=0 ./start.sh --port 3000
```

也可以使用：

```bash
CHATGPT2API_NETWORK_TRACE=0 ./start.sh --port 3000
```

### 图片管理和画廊

- 服务端缓存生成图片。
- 可在系统设置中选择仅本机、WebDAV、Cloudflare R2 或本机加远端双份保存生成图片；提供连接测试和历史图片同步。R2 需填写 S3 Endpoint、Bucket、Access Key ID 和 Secret Access Key；公开访问前缀可留空，由服务端读取私有 Bucket。
- 生成 PNG 上传 WebDAV/R2 前使用 `pngquant --quality=65-85 --speed=6 --skip-if-larger` 压缩，历史图片同步也执行此步骤。每个服务进程最多同时运行 2 个 `pngquant` 子进程，子进程设置 `OMP_NUM_THREADS=1`、`OMP_THREAD_LIMIT=1` 和 `RAYON_NUM_THREADS=1` 限制量化线程数；输出写入临时文件，结束后自动清理。等待和压缩合计最多 30 秒。URL、Base64 与新保存的图片使用同一份数据。服务运行环境需在 `PATH` 中提供 `pngquant`（可用 `pngquant --version` 检查）；不可用、压缩失败或文件未变小时保留原图，并在跟踪日志中记录跳过原因。发布包不内置 `pngquant`。
- 支持图片浏览和下载。
- 支持图片归属记录。
- 支持提示词记录。
- 支持标签管理。
- 支持按日期清理旧图片的本地副本；已同步到 WebDAV 的图片仍可由 `/images/` 回读。
- 支持保护画廊图片和用户图片，避免被自动清理。
- 支持公共画廊发布、撤回、查看和批量查询发布状态。

### 存储

默认使用 SQLite，数据库文件为 `data/chatgpt2api.db`。设置 `DATABASE_URL=postgresql://user:password@host:5432/dbname` 可切换到 PostgreSQL。SQLite 自定义路径使用 `DATABASE_URL=sqlite:///绝对路径/数据库文件.db`。旧的 `STORAGE_BACKEND=postgres` 仍可配合连接串使用；JSON 和 Git 后端不再支持。

Go 服务启动时会自动读取当前目录的 `.env`，例如 `DATABASE_URL=postgresql:///nexora?host=/tmp`；数据库迁移命令也会读取该文件。已有的进程环境变量优先于 `.env`。`start.sh` 的 `--port`、`--curl` 和 `--tls` 仍由脚本控制。`.env` 已被 Git 忽略；修改后需重新启动服务才会生效。

Docker 使用 PostgreSQL 18 时，先在项目根目录创建 `.env`：

```dotenv
POSTGRES_DB=nexora
POSTGRES_USER=nexora
POSTGRES_PASSWORD=change_this_password
```

然后启动 PostgreSQL 覆盖配置：

```bash
docker compose -f docker-compose.yml -f docker-compose.postgres.yml up -d --build
```

应用会等待 PostgreSQL 健康检查通过后启动，数据库数据保存在 Docker volume `nexora-postgres-data`。已有 SQLite 数据不会自动复制到 PostgreSQL。迁移时先停止写入 SQLite 的服务，备份 `data/`，用 `sqlite3 data/chatgpt2api.db '.backup /tmp/nexora.db'` 制作一致性快照，再在**空的** PostgreSQL 数据库上运行：

```bash
DATABASE_URL='postgresql://user:password@host:5432/nexora' \
  go run ./cmd/migrate-store -sqlite /tmp/nexora.db
```

命令会复制全部 `app_*` 表，在提交事务前逐表比对行数和内容摘要，并保留源 SQLite 文件。图片文件仍在 `data/images/`，切换服务时必须继续提供相同的 `data/` 目录；根目录 `config.json` 也需保留。若迁移期间 SQLite 服务继续写入，应在停写后重新制作快照并迁移到新的空库，不能直接使用旧副本切换。

首次启动时，服务会将 `data/` 下已有的账号、密钥、任务、画廊、注册状态和 `logs.jsonl` 导入数据库；旧文件原样保留作为备份。数据库已初始化后不会再次导入。图片文件继续存放在 `data/images/`，启动配置仍使用根目录的 `config.json`。不再支持 JSON 或 Git 作为业务存储后端。

账号与用户密钥在数据库中分别存为独立记录。旧版 Go SQL 数据库中整份集合文档会在启动时一次性迁入记录表；迁移失败会阻止启动，原文档保留供排查。升级前应停止旧服务进程，避免新旧版本同时写入同一数据库。

## 模型说明

文本接口的 `model` 字段会尽量透传给 ChatGPT 上游。实际可用模型取决于账号权限和上游当前开放状态。

图片接口推荐使用以下模型名：

| 模型 | 用途 |
|---|---|
| `gpt-image-2` | 普通图片生成和图片编辑 |
| `codex-gpt-image-2` | Codex 高清图片生成路线，适合 2K / 4K |

图片参数：

| 参数 | 支持值 |
|---|---|
| `size` | `1:1`、`16:9`、`9:16`、`4:3`、`3:4` |
| `resolution` | `1k`、`2k`、`4k` |
| `quality` | `auto`、`low`、`medium`、`high` |

`resolution=2k` 或 `resolution=4k` 会优先走 Codex 高清路线，需要可用的 Plus / Team / Pro 账号。
`quality` 与 `resolution` 是两个独立参数：`resolution` 控制目标分辨率，`quality` 控制生成质量偏好。当前 ChatGPT Web 上游没有独立的 quality 字段，Nexora 会将质量偏好转换为生成指令后发送；默认值为 `auto`。

## 快速开始

### 一键安装或更新

无需下载整个仓库，直接运行 GitHub 托管的安装脚本。脚本会从 GitHub Release 下载最新版本并安装到 `./nexora-install`：

```bash
curl -fsSL https://raw.githubusercontent.com/zoreAI/nexora/main/scripts/install_latest.sh | bash
```

指定安装目录：

```bash
curl -fsSL https://raw.githubusercontent.com/zoreAI/nexora/main/scripts/install_latest.sh | bash -s -- --dir /opt/nexora
```

如果没有可用 Release 包，也可以从最新源码构建安装：

```bash
curl -fsSL https://raw.githubusercontent.com/zoreAI/nexora/main/scripts/install_latest.sh | bash -s -- --from-source --web
```

已下载仓库源码时，也可以直接运行本地脚本：

```bash
bash scripts/install_latest.sh
```

脚本会保留已安装目录中的 `.env`、`config.json` 和 `data/`。首次安装只需复制 `.env.example` 为 `.env`，填写 `CHATGPT2API_AUTH_KEY`，使用 PostgreSQL 时同时填写 `DATABASE_URL`，再按提示运行。应用设置使用默认值，后续在管理页面修改并自动保存到 `config.json`：

```bash
cd ./nexora-install
./start.sh --port 3000
```

### 使用发布包运行

```bash
tar -xzf nexora-v1.3.3-linux-amd64.tar.gz
cd nexora-v1.3.3-linux-amd64
cp .env.example .env
# 编辑 .env，填写管理员密钥及数据库连接
./start.sh --port 3000
```

`config.json` 可不提供，程序使用默认应用设置；管理页面保存设置时会自动创建。发布包中的 `config.example.json` 仅作应用设置示例，不含管理员密钥。升级时沿用已有 `.env`。发布包附带 `.env.example`，本机实际 `.env` 不进入发布包。

访问地址：

- Web 面板：`http://localhost:3000`
- API 地址：`http://localhost:3000/v1`

### 使用 Docker 运行

```bash
docker build -t nexora .
docker run --rm \
  -p 3000:80 \
  -v "$PWD/data:/app/data" \
  -e CHATGPT2API_AUTH_KEY='replace-with-your-key' \
  nexora
```

镜像不包含本地 `.env` 或 `config.json`。部署参数通过环境变量传入，应用设置自动写入持久化目录 `/app/data/config.json`；绑定的 `data/` 目录需要允许容器内非 root 用户写入。使用 `docker-compose.yml` 时只需准备 `.env`，再运行 `docker compose up -d --build`。容器内部固定监听 `80`，宿主机映射端口为 `3000`。

旧 Compose 部署曾单独挂载根目录 `config.json`。升级前执行 `mkdir -p data`，并在 `data/config.json` 尚不存在时将旧文件复制进去，保留原有应用设置；之后由 `data/` 卷统一持久化，不再单独绑定 JSON 文件。

## 部署与升级

源码部署需要 Go 1.27 或更高版本（以 `go.mod` 为准）和 Node.js 22。首次部署复制 `.env.example` 为 `.env` 并填写 `CHATGPT2API_AUTH_KEY`，然后执行：

```bash
make web
go test ./...
./start.sh --build --port 3000
```

使用发布包时，解压后按上文创建 `config.json`，直接运行 `./start.sh --port 3000`；发布包已包含后端二进制和 `web_dist/`，无需在目标机器安装 Go 或 Node.js。

升级前先停止旧进程。在安装目录中备份运行数据和配置：

```bash
backup_dir="../nexora-backup-$(date +%Y%m%d-%H%M%S)"
mkdir -p "$backup_dir"
cp -a data "$backup_dir/"
if [ -f config.json ]; then cp -a config.json "$backup_dir/"; fi
if [ -f .env ]; then cp -a .env "$backup_dir/"; fi
```

SQLite 的数据库及其 WAL 文件都在 `data/` 中；账号密码、2FA 密钥、邮箱 provider 配置和注册状态也保存在数据库。不要让新旧版本同时写入同一个数据库。更新程序和前端后重新启动，访问 `http://localhost:3000/` 确认页面正常，再在管理面板检查账号池与注册配置。升级失败时先停止新进程，恢复旧程序和前端，再恢复同一份备份中的 `data/`、`config.json` 与 `.env`，最后启动旧版本。

注册中断的记录会在注册页作为待接续异常记录处理。注册页的“账号修复”统一接管密码登录、邮箱验证码登录、密码补设、2FA 登录和 2FA 激活，不再把这些流程分散到号池页面。注册控制台按上游当前步骤接续：进入设置密码页时才提交候选密码，进入邮箱验证页时读取原邮箱验证码，再补完资料并保存 token。若 Platform 接续返回 `registration_disallowed`，会使用同一邮箱、候选密码及代理，从 ChatGPT Web 建立独立授权并按实际页面完成注册；这一步需要本机 Chrome/Chromium。验证码登录成功本身不会确认密码，只有注册、密码验证或密码设置接口明确接受后才确认。若密码尚未确认，会检查添加密码资格，通过浏览器完成邮箱验证并补设或重置密码，然后启用并保存 2FA，全部完成后才转为正常。没有候选密码时会生成并保存一个，供接续使用。浏览器密码设置及 Web 接续支持带账密的 HTTP/SOCKS5 代理：服务端自动建立仅监听 127.0.0.1 的 HTTP 转发，由 Go 完成远程代理认证，Chrome 使用不含凭据的本地地址。配置了系统代理时继续经过系统代理到住宅网关；同一任务复用原会话，切换代理或结束任务时关闭旧转发。任何步骤失败都会保留已取得的 token、候选密码及异常状态供注册页下次修复；邮箱保留供接续。无 token 的记录不参与聊天、生图账号调度。

注册与修复浏览器按完整主机名分流：仅 `chatgpt.com`、`auth.openai.com`、`sentinel.openai.com`、`platform.openai.com`、`api.openai.com` 使用当前任务的代理链路。其他域名直连，包括非名单域名的静态资源和统计请求，且不继承 `HTTP_PROXY` / `HTTPS_PROXY`。HTTP 请求和 HTTPS CONNECT 隧道使用相同规则；不使用子域通配或字符串包含匹配。名单内请求代理失败时直接报错。

已入池且仍有注册待接续记录的账号，先通过 `/backend-api/me` 校验现有 Token 和邮箱。会话校验的每次请求（含读取响应正文）最多等待 45 秒，临时连接故障最多尝试 3 次；每次尝试使用独立期限，并受整个修复任务的取消和总超时约束。住宅代理模式重试时切换独占出口，代理组沿用协调器的故障切换；不会嵌套放大重试次数。会话有效时直接补全密码与 2FA，减少重复登录和发码；Token 失效时再重新授权，身份不匹配或网络故障时保留原记录，单纯超时不触发重新登录或发码。Platform 取码期间邮箱接口正常但一直返回无新验证码时，可回退至正常的 ChatGPT Web 浏览器授权；已有此类失败记录的未入池账号会直接使用该浏览器分支。邮箱服务故障、取消、限流及封号不会触发无验证码回退。密码重置授权若进入密码登录页，会沿页面的“忘记密码”入口处理邮箱表单或确认页。旧版待修复记录只要已有非空登录令牌，启动时会按邮箱自动补记 `registration_completed=true`；仅因密码或 2FA 未补齐而处于异常的账号恢复为正常并显示在号池，补全记录继续保留。已封号、禁用或已有令牌无效、身份验证错误的账号保留原状态。迁移后若令牌失效，后续启动不会将其重新恢复为正常。接口明确返回 `account_deactivated` 时保存为封号。已成功保存的密码、Token 和 2FA 状态不会因后续步骤失败而丢弃。

未登录浏览器的密码重置使用普通登录页的“忘记密码”流程，避免混用已登录账号的 `post_login_password_reset` 授权。密码接口成功后立即保存确认状态；普通重置完成页 `reset_password_success` 不会自动返回 ChatGPT，程序会再使用保存密码及已有 2FA 登录获取令牌。`password_already_used` 本身不能证明当前密码正确，仍需实际密码登录成功才确认。上游要求 `/verify-your-identity` 时直接记录需手动身份验证，保留原记录，不作为缺少 callback 重复提交资料。

未入池记录由注册页统一显示具体处理状态：需要身份验证、ChatGPT Web 明确拒绝注册，或仍可接续。整批账号修复会跳过前两类并记录数量，避免重复发码和提交资料；邮箱、候选密码及错误详情继续保留。管理员在官方页面处理后，从注册页再次启动账号修复，或导入已完成的账号。仅有此前 Platform 拒绝的诊断不会被当作 Web 最终拒绝。注册修复入口为 `/api/register/repair`；旧的 `/api/register/repair-abnormal` 仅作为兼容别名。号池页面不再提供异常账号修复、密码登录或补设 2FA 操作。

待接续邮箱和未入池密码记录统一由注册页管理，按邮箱合并并持久化。号池只展示已入池账号及异常、封号统计；异常账号数量和封号数量仍可在号池查看，Token 刷新也保留在号池。封号使用独立状态，不参与注册页账号修复。

“注册账号”页面顶部统一提供“批量授权”入口，在弹窗内选择 Web（普通网页登录）或 Codex（OAuth 授权）。任务运行期间锁定模式，完成后可切换；两种模式分别保留本页的任务结果。账号管理页保留导入、导出和账号维护入口。Web 模式在任务结束且有成功账号后提供“一键添加到本系统”，连同密码、2FA 密钥和新令牌一起写入号池；邮箱不区分大小写，已有账号更新原记录并保留分组、代理和调用统计，重复添加不会创建重复账号。完成后显示新增、更新数量，返回账号管理页即可查看。两种授权任务仍独立于注册与异常修复，均可下载 Sub2API JSON；未主动添加的结果只在内存中保留 30 分钟，服务重启后失效。

批量 Web / Codex 授权下载的 JSON 包含成功账号输入的 `password`、`mfa_secret` 和授权得到的 Token。Web 文件名为 `web-sub2api.json`，Codex 为 `codex-sub2api-时间戳.json`，时间戳使用下载时的 Unix 毫秒值；密码及 2FA 仅在主动下载或添加账号时使用，进度接口不返回。号池“导入账号 JSON 文件”同时支持 CPA 单对象、账号数组及 `accounts` 包装数组，识别顶层或 `credentials` / `tokens` 内的凭据，按 `auth_mode` 区分 Web 和 Codex。旧导出文件缺失密码或 2FA 时保留号池已有值，不从 Token 推测或补造；旧文件不会自动补入此前未导出的字段。

Codex 批量授权使用 Codex client ID、`/oauth/authorize`、`/oauth/token` 和 `http://127.0.0.1:1455/auth/callback`，授权及兑换共用同一组 client、回调地址和 PKCE。回调地址用于取得授权码，服务端直接兑换，不需要在服务器另开 1455 端口。Codex token 请求使用表单编码；若兑换返回 `invalid_grant`、连接中断或结果不完整，重新发起授权获取新授权码，不自动重复提交原授权码。

Codex 授权验证通过后，按上游返回的工作区列表选择：存在 Team／组织工作区时优先选择组织工作区；多个组织按列表顺序选择第一个有效工作区；只有个人工作区时才选择个人。通过 `/api/accounts/workspace/select` 取得所选工作区的授权码后再兑换令牌，选择失败会报告错误。兑换后核对令牌的工作区 ID；导出中的账号 ID 和套餐优先读取 ID token 的实际声明，不将个人令牌标记为 Team。

注册成功以取得 `access_token` 并成功保存到号池为准，成功数在令牌保存后立即增加，不等待密码与 2FA。随后继续尝试补设密码和激活 2FA；补全失败或取消不增加注册失败数，也不丢弃已保存令牌。新注册和已取得令牌的历史待修复账号均保存 `registration_completed=true`，其正常登录态不因密码或 2FA 尚未补齐而改为异常，令牌可用于调用；凭据待补全标记单独保留，待修复数量包含这些已注册、待补全的账号；后续修复先校验已有令牌，令牌有效则直接补全。修复任务自身仍按补全结果报告成功或未完成，不将“令牌已保存”误报为全部凭据已经补齐。

新注册和异常修复共用验证码注册后的收尾流程：授权直接进入 `/email-verification` 而没有密码页时，先保存候选密码及原邮箱信息，完成邮箱验证和账号资料，再检查添加密码资格、补设或重置密码，最后启用并保存 2FA。有 `/create-account/password` 页面时仍在该步骤提交注册密码。验证码登录成功本身不代表密码已设置；补密码失败会保留已获得的 Token 和候选密码，2FA 失败会保留已生效的密码，供异常修复继续处理。

注册或接续修复成功后保留注册邮箱，供后续接收邮件；账号及密码、Token、2FA 密钥正常保存到号池。

2FA 登记接口返回密钥后、激活成功前，账号仍处于待修复状态。导入或编辑账号时，只有密码已确认、2FA 状态为 `enabled` 且密钥已保存，才会清除待接续标记；单有待激活密钥不会清除修复记录。

手动导入的邮箱若仍有注册待接续记录，且密码或 2FA 尚未完整保存，会保留为“异常”，继续出现在注册页账号修复范围中；启动时也会校正此类旧记录。没有注册待接续记录的旧正常账号不受此规则影响。同一密码已成功设置时，重复导入或编辑不会丢失该结果；更换密码或显式导入 `password_status` 时按新值处理。仅标记 2FA 已启用却缺少密钥的待修复账号，需要手动补录原密钥。

浏览器接续和密码设置按独立方法执行，每个步骤都会记录开始、完成或失败及耗时。主要步骤为 `authorize`（建立授权）、`submit_email`（提交邮箱）、`register_password` / `verify_password`（注册或验证密码）、`wait_email_code`（取码）、`validate_email_code`（校验验证码）、`email_code_navigation`（验证后的跳转）、`create_profile`（完善资料）、`set_password`（补设或重置密码）、`read_session`（读取同邮箱登录会话）。验证码、密码和资料提交会检查相应接口的响应；日志仅保留 HTTP 状态、错误码和下一步类型/路径，不保存响应正文、验证码或授权回调参数。页面检测忽略隐藏或禁用控件，提交按钮限定在当前控件的表单内；验证码已由页面自动提交时不再主动点击。等码一分钟仍无结果时可通过页面重发一次；服务器明确返回验证码错误或过期时，也可重新发码并校验一次，其他错误不会套用此重试。已入池账号的直接授权若因旧会话或缺少 callback code 失败，会清理一次授权 Cookie 后重试；仍无法取得会话时，只有保存了邮箱和密码的账号才回退到浏览器登录，成功后沿用原账号记录继续设置 2FA，不会新建重复账号。上游返回 `account_deactivated` 的账号统一记为封号并退出可修复队列。

修复单个账号的总超时按三轮验证码等待加六分钟授权、资料和 2FA 处理时间计算，取启用 provider 中最长的等待配置；例如等待验证码配置为 180 秒时，总预算为 15 分钟，每轮等码仍独立限时 180 秒。iCloud 取码日志显示请求次数、`no_code` 次数及最近接口结果，`no_code` 表示接口尚未返回本轮验证码，不能据此统计整个收件箱的邮件数量。

添加或重置密码时，还会检查浏览器发送响应的账号邮箱和 `email_otp_verification` 步骤；仅收到 HTTP 200 不会直接进入空等。首轮最多等码 60 秒，超时后遵守页面按钮的冷却状态，最多点击一次“重新发送”，校验新响应后更新邮件时间边界并等待新验证码。发送接口接受请求不等于邮件已投递，重发仍无验证码时会保留异常账号及已取得的凭据。

注册页的注册和账号修复均使用注册配置中的线程数作为并发上限。不同账号可同时登录和设置 2FA，同一邮箱会去重并保持互斥。注册页“线程”显示正在处理的数量与配置上限；停止修复后不再提交待处理账号，等待已运行任务退出。

旧版 `data/*.json` 和 `logs.jsonl` 只会在新数据库首次初始化时导入；导入失败会阻止启动，旧文件仍保留。使用 PostgreSQL 时先备份数据库，再升级程序，`DATABASE_URL` 必须指向预期实例。Docker 部署需持续挂载 `/app/data`；容器内服务监听 `:80`，示例映射到宿主机 `3000` 端口。

### 本地开发运行

要求 Go 版本与 `go.mod` 一致。

```bash
go test ./...
make run
```

构建前端静态产物：

```bash
make web
make run
```

### 打包发布

```bash
scripts/package_release.sh
```

或：

```bash
make package
```

如需重新构建前端后再打包：

```bash
make package-web
```

`curl-impersonate` 的原始压缩包保存在根目录的 `public/`，解压缓存保存在 `public/curl-impersonate/<版本>/<系统>-<架构>/`。也可以预先把对应的 `.tar.gz` 放进 `public/`，打包时会直接复用。后续打包只复制完整的解压缓存；解压缓存不完整时先用本地压缩包恢复，没有可用压缩包时再下载。各版本和目标架构的依赖独立保存。

也可以先下载打包依赖，再执行打包：

```bash
make package-deps
make package
```

默认准备 Linux x86_64 依赖，其他目标同样通过 `TARGET_OS` 和 `TARGET_ARCH` 选择。GitHub Actions 发布流程也复用该缓存。

手动打包支持以下目标：

| 目标 | 环境变量 |
|---|---|
| Linux x86_64 | `TARGET_OS=linux TARGET_ARCH=amd64` |
| Linux ARM64 | `TARGET_OS=linux TARGET_ARCH=arm64` |
| macOS x86_64 | `TARGET_OS=darwin TARGET_ARCH=amd64` |

每个发布包都会包含：

- 对应目标的主程序 `bin/nexora`，通过根目录的 `start.sh` 启动。
- 已构建的前端静态文件 `web_dist/`。
- 对应目标可用的 `curl-impersonate` 二进制目录 `data/bin/curl-impersonate/`。
- 环境配置模板 `.env.example`，用于部署时填写数据库连接等配置。

打包目录和压缩包名称会读取根目录的 `VERSION`，格式为 `nexora-v<版本号>-<系统>-<架构>`。例如 `VERSION` 为 `1.3.3` 时，发布目录为：

```text
nexora-v1.3.3-linux-amd64/
├── bin/
│   └── nexora
├── web_dist/
├── data/
│   └── bin/
│       └── curl-impersonate/
├── start.sh
├── config.example.json
├── .env.example
├── GO_MIGRATION.md
├── LICENSE
└── VERSION
```

主程序只保留 `bin/nexora` 一份。解压后可运行 `./start.sh --port 3000`，也可直接执行 `bin/nexora` 的绝对路径。程序会根据发布目录中的 `bin/` 布局自动定位根目录，从该目录读取 `.env`、`config.json`、`web_dist/` 并写入 `data/`，无需依赖面板设置的工作目录。直接执行二进制时，通过环境变量 `CHATGPT2API_ADDR=:3000` 设置监听端口；启动日志会显示实际使用的根目录。`go run ./cmd/server` 继续使用当前工作目录。

发布包会生成到：

```text
release/nexora-v1.3.3-linux-amd64.tar.gz
```

## 配置

配置分为两个独立职责：

| 位置 | 职责 | 修改方式 |
| --- | --- | --- |
| `.env` 或启动环境 | 管理员密钥、监听地址、数据库连接、任务 worker/队列、上游传输方式等部署参数 | 部署时填写，修改后重启 |
| `config.json` | 代理、单账号图片并发、额度刷新间隔、图片存储与保留等应用设置 | 在管理页面维护，支持的设置保存后生效 |

同一部署参数不再从 JSON 读取，管理页面拒绝写入部署参数，也不会把环境变量或管理员密钥保存回 JSON。进程环境变量优先于 `.env`；`start.sh --port`、`--curl` 和 `--tls` 只在明确指定时覆盖对应项，不再用脚本默认值覆盖 `.env`。

旧版 `config.json` 中的 `auth-key` 在首次升级启动时处理：已有环境密钥时使用环境密钥并清除旧字段；否则先把原密钥安全写入 `.env`（保留原文件内容，权限 `0600`），再移除 JSON 旧字段。迁移失败会保留原记录并报错，迁移成功后的普通启动和后台设置保存都不修改 `.env`。配置只读导致旧字段无法清理时会记录日志，运行时仍只采用部署密钥并忽略 JSON 旧值。

直接部署的应用设置位于根目录 `config.json`；Docker 镜像通过链接写入持久化目录 `data/config.json`。

常用字段：

```json
{
  "proxy": "",
  "base_url": "",
  "refresh_account_interval_minute": 5,
  "image_retention_days": 15,
  "image_account_retries": 2,
  "image_upload_timeout_secs": 300,
  "image_poll_timeout_secs": 300,
  "image_poll_interval_secs": 4,
  "image_poll_initial_wait_secs": 0,
  "image_account_concurrency": 3,
  "auto_remove_rate_limited_accounts": false,
  "auto_remove_invalid_accounts": false,
  "cleanup_protect_gallery": true,
  "cleanup_protect_user_images": true,
  "global_system_prompt": ""
}
```

### 账号额度自动刷新

`refresh_account_interval_minute` 控制后台扫描间隔，默认 5 分钟。启动时立即扫描，每批最多读取 100 个账号。间隔从本轮开始时计算，若本轮用时超过间隔，结束后立即开始下一轮。设置页修改间隔后动态生效。

| 账号情况 | 检查时机 |
| --- | --- |
| 正常，包括额度未知或刚刷新过的账号 | 每轮检查全部 |
| 限流 | 到达重置时间后检查，缺少重置时间时每轮检查。上游拒绝后待核对的图片额度优先检查，失败后退避重试 |
| 异常、封号、禁用、待核验导入或没有 access token | 不参与额度自动刷新 |

有 RT 的正常和限流账号还会独立检查令牌。距上次成功换发满 72 小时，或 AT 距到期不足 24 小时（含）时，在巡检中换发一次。AT 到期时间优先读取 JWT `exp`，其次读取 `expires_at`，支持秒、毫秒时间戳及 RFC3339。若能从 `iat` 或上次成功换发时间确定 AT 总有效期不超过 24 小时，改在最后 20% 的有效期内刷新，提前量至少 5 分钟且不超过总有效期的一半。普通额度检查不会推迟 RT 保活。

额度以真实上游响应为准，不在零点直接补满。后台刷新最多并发 8 个账号，与手动刷新共用并发限制。手动和后台刷新只查询账号信息、额度，并在需要时使用 `refresh_token` 续期；不会在令牌失效后自动使用密码、2FA 或邮箱验证码重新登录。普通网络错误或临时续期故障保留当前额度，后续扫描重试；确认令牌失效且无法续期时记录异常，需在注册页手动执行账号修复。刷新期间账号已被使用、状态变更或凭据更新时，会放弃过时的结果。

刷新账号的 `/backend-api/me` 和账号方案 GET 请求遇到 EOF、连接重置或单次连接超时，会在原代理上最多尝试 3 次（含首次请求），重试间隔为 1、2 秒，并遵守账号刷新总超时。HTTP 401、403、429 等响应不套用网络重试。添加密码资格检查和密码浏览器启动也采用有限网络重试；注册配置启用了动态住宅代理或代理组时，可在重试前更新当前任务的代理。浏览器重试仅限授权前的打开阶段，`net::ERR_SOCKS_CONNECTION_FAILED` 也按连接失败处理，在动态代理模式下切换独占出口后重试；密码或验证码提交后的失败不会重放整个流程。

“刷新全部”发送空邮箱列表，由后端按当前持久化状态选择账号并跳过异常和封号，避免页面缓存的旧状态误选账号；管理 API 在未指定账号时也采用此规则。“刷新选中”和单账号刷新仍按指定邮箱执行。封号使用独立统计和筛选，不计入异常列表。注册页的账号修复仅处理可修复的异常账号和注册待接续记录。

号池卡片、列表的成功/失败次数，以及健康状态条，统一使用当前额度窗口内的调用统计。窗口边界采用上游额度重置时间，新窗口重新计数；临时限流产生的本地恢复时间不替代已记录的窗口边界。API 的 `window_success`、`window_fail` 是窗口统计，`window_started_at`、`window_reset_at` 标记统计范围；原 `success`、`fail` 保留历史累计语义。旧账号从升级后首次统计开始计数，历史累计次数不会直接计入当前窗口；没有上游重置时间时保留本轮统计，取得窗口边界后再按实际时间切换。

定时任务按需核对图片额度，常规检查只请求一次额度接口。手动刷新和导入核验还会检查用户资料与套餐。账号修复恢复正常后，如果尚未更新额度，会在报告完成前核对一次余额，临时失败时由后续巡检补查。单次生图出现多张候选时，按一张结算后异步核对上游余额。

额度刷新读取 `/backend-api/conversation/init` 的 `limits_progress`，使用 `image_gen.remaining` 更新剩余次数，使用 `reset_after` 更新重置时间。顶部剩余额度根据刷新后的正常账号重新汇总。卡片按剩余比例显示，例如 `100% · 5/5`。上游未返回单个账号的总额度，分母 `image_quota_baseline` 是同一重置窗口内读取到的最高剩余次数，悬停说明此参考口径。首次检查或重置窗口变化时重新建立基准，额度未知时清除基准，刷新失败时保留原值。旧账号尚未建立基准时暂用当前剩余次数，不再使用历史字段 `initial_quota` 或按套餐固定的 25/50。该百分比不代表上游实际已用比例，重置时间也不代表确认恢复到历史最高额度。

升级时需重建并重启后端，使新逻辑生效；首次扫描会为旧账号补充额度检查时间，不需要手工修改数据库。已有配置值会继续保留，例如原来设为 `60`，仍按 60 分钟扫描；要使用更短间隔，请改为 `5`。

### 注册使用 Mihomo 分组

注册页展开配置，在“注册代理”下点击“从 Mihomo 选择分组”。填写控制 API 地址及密钥后点击“读取分组”，选择任意分组并“保存并用于注册”。本机 Clash Verge 可留空自动识别；`http://127.0.0.1:7897` 是代理入口，不能用于读取分组，控制 API 应使用 Mihomo 的 `external-controller` 地址或 `unix:///socket/path`。

此功能要求 Mihomo 与 Nexora 同机运行，且 Nexora 能读取其运行 YAML 配置；非 Clash Verge 用户在高级配置中指定运行配置路径。Docker 部署必须确保两者共享网络命名空间，并挂载运行配置及控制 socket；仅填写宿主机的 `127.0.0.1` 不会连接到容器外的代理。

分组内的具体节点参与轮询，子分组入口、直连及拒绝节点跳过。Nexora 为每个节点向现有核心加载一个注册专用监听端口（默认从 `18001` 开始），每个注册任务选一次并固定出口；不另启动核心，不切换系统代理或 Nexora 默认/备用代理。保存会加载当前运行配置并保留控制 API 中的端口、模式、TUN 状态及原有选择；原配置文件不改写。注册或修复仍在运行时不能切换分组。起始端口冲突时可在高级配置中修改。

选择保存在 Nexora 数据库，后续启动注册前会重新读取所选分组并恢复注册出口，因此核心或服务重启后无需手动启动额外进程。订阅节点变化会在下一次启动注册时同步。Mihomo 由用户原有的 Clash/Mihomo 服务运行；Nexora 不负责启动它。部署此功能后需重建前端并重启后端。

注册页的账号修复使用注册页配置的代理池：每个账号选一次节点，登录、令牌续期、接续注册和补设 2FA 共用该出口；2FA 遇到网络故障时仍可切换健康节点重试。注册控制台会显示 `修复代理节点[节点ID]`。未配置注册代理时，已入池账号沿用账号及全局代理配置，待接续账号使用直连。修复不会覆盖账号保存的代理配置。修复前会检查 Mihomo 注册出口，核心重启导致端口失效时自动恢复。号池页面只负责刷新 Token，不再发起账号修复。

注册和异常账号修复从代理组选择节点或切换节点重试时，自动跳过名称含 `香港`、`台湾`、`HK`、`TW`、`不代理`、`官网` 的条目（英文不区分大小写，同时识别繁体、香港/台湾英文全名及旗帜）。过滤后无可用节点会报错，不会回退到被过滤条目；普通聊天、生图仍按各自代理配置选择。该规则按名称判断，不检测公网 IP 所属地区；自定义代理 URL 无节点名称，无法按此规则判断。

代理协议和端口需按供应商提供的信息填写，不能仅修改 `http://` 为 `socks5://`。SOCKS5 端口返回 HTTP 响应时会提示协议不匹配。代理建立 CONNECT 隧道时返回的 `403`、`407` 会分别提示检查代理权限/IP 白名单/套餐限制或代理用户名密码，不再当作 OpenAI 的 HTTP 响应；遇到这些明确的代理故障时，同一请求不会再通过另一种传输重复连接。供应商的 IP 限制需要在其后台处理。

curl 使用 SOCKS5 代理时自动按 `socks5h://` 连接，由代理解析目标域名，避免本机 DNS 污染或 fake-IP 导致住宅网关连接错误地址。配置中仍可填写 `socks5://`；系统代理到住宅网关的链路及 TLS 证书校验保持启用。

### 动态住宅代理提取 API

1024proxy 的账密网关也可以使用“账密动态会话”：复制供应商生成的代理 URL，将用户名里 `sid-` 后的标识替换为 `{session}`，例如 `http://用户名-region-US-sid-{session}-t-10:密码@us.1024proxy.io:3000`。每个注册或修复任务会生成独立会话标识，任务内复用同一代理 URL，无需调用提取 API。供应商决定实际分配的公网 IP 及会话有效期，不能保证不同标识一定分配不同 IP。配置保存为 `proxy_api: {enabled: true, mode: "session", template: "..."}`；普通提取 API 使用 `mode: "api"`，旧配置未填写 mode 时也按 API 处理。

也可选择“账密轮换 IP”，填写供应商 Rotating IP 的完整账密地址，例如 `socks5://用户名-region-US:密码@us.1024proxy.io:3000`，保存为 `proxy_api: {enabled: true, mode: "rotating", template: "..."}`。此模式保留原始账密，不插入 `sid`、`t` 或 `{session}`，不调用提取 API，不领取 Sticky 独占租约。仍使用“系统代理 → 住宅网关 → 上游”链路，浏览器通过本地认证转发接入；网络重试重建当前任务连接。公网出口由供应商为新连接分配，任务中可能更换，也不保证不同任务的出口不重复。

注册页展开配置，将“注册代理”选择为“动态住宅代理 API”，粘贴供应商后台生成的完整提取链接，并按其端口选择 HTTP/SOCKS5 默认协议。API 模式按提取链接中的 `num` 或 `count` 决定每批数量，不覆盖该参数；未填写时沿用供应商默认值，填写时必须是正整数。`white.1024proxy.com` 请求自动启用 Sticky：保留已有 `time=1..120`（分钟），未填写时使用 `time=120`。其他供应商的 URL、签名、鉴权、地区和 Sticky 参数原样发送，不添加或修改 `time`；请在供应商后台选择 Sticky。缓存有效期按 `sessTime`（正整数分钟）处理，未提供时保守使用 5 分钟。保存的原始链接不被改写。无需先复制大量节点到代理池。

- 配置通过 `/api/register` 的 `proxy_api: {enabled, url, protocol}` 保存，包含在现有注册配置持久化中，不需要新增数据库表。启用时优先于原有固定代理/代理组，关闭后恢复原配置。
- 注册和修复共用进程内的 Sticky 代理缓存：每批按 API 链接的 `num` 或 `count` 请求，按供应商实际返回数量入缓存，耗尽或过期后再提取；并发领取只允许一个批量提取请求，不限制供应商域名。接受每行一个地址、完整代理 URL、JSON 数组及 `data`/`list`/`proxies` 内的全部地址，响应上限 8 MiB。
- 缓存候选按需检测，通过与任务相同的“系统代理 → 住宅网关”线路连续建立两个新连接获取公网 IP。两次出口不一致、无有效公网 IP、与其他注册/修复任务的在用出口重复时，跳过该候选。同一网关 IP 的不同端口不能当作出口不同的证明。单次领取最多检查 12 个候选、最多补充 3 批，失败时保留当前进度，不共享出口或回退直连。
- 每个任务独占一个真实出口；登录、添加密码、2FA 沿用同一个租约。任务结束或取消后释放占用，已消费或失败的候选不放回缓存。缓存、占用和去重记录不落库，服务重启后重新提取；隔离范围是当前服务进程。有效期从提取请求开始保守计时，剩余不足 30 秒的缓存项丢弃；任务的租约即将过期时，在下一次请求发送前更换为新的独占出口。出口稳定以供应商遵守 Sticky 有效期为前提，双次检测只验证领取时的状态。
- 注册请求遇到明确的 Cloudflare 挑战页面或 `cf-mitigated: challenge` 时，从缓存领取并校验新的独占出口，更新该任务的连接后重试当前请求，每个注册会话最多切换 2 次，保留已有授权状态和邮箱记录。普通 HTTP 403、账号封禁和代理 CONNECT 拒绝不会触发此切换。
- API 提取使用已配置的全局代理。注册/修复会话通过“全局代理 → 住宅网关 → 上游”连接，Go、curl 和添加/重置密码、Web 接续的无头浏览器使用相同的本地转发入口，切换住宅节点后浏览器启动会重新读取当前入口，保留全局代理这一跳。会话日志显示不含凭据的代理地址。`num` 或 `count` 大于 1 的提取请求最多 60 秒（单条或未填写数量时为 12 秒）；网络连接失败、读取中断及临时 HTTP 408/500/502/503/504 最多尝试 5 次，重试分别等待 1、2、3、4 秒，并显示任务重试进度。取消任务会中断请求和重试等待。白名单拒绝、鉴权失败、HTTP 429 和返回格式错误直接报错；白名单错误显示供应商识别到的出口 IP。提取失败不会回退直连或静态注册代理，日志不输出提取链接和代理凭据。
- 注册与修复请求遇到连接故障时，最多尝试 3 次（含首次请求）：Sticky 独占模式的每次安全重试都会领取不同出口，并排除本任务此前用过的出口。新出口检测并建立传输成功后才释放旧占用；失败时保留旧租约和已有进度。每个会话的网络故障切换最多 2 次，保留原邮箱、Cookie、已保存密码和授权进度；代理组仍由原有协调流程切换并记录健康状态。GET 可重试临时连接错误，POST 仅在确认请求尚未写入连接时重试；密码、验证码或资料可能已经提交的错误保留接续状态，不重放整段流程。明确的 HTTP 拒绝不触发这类网络重试，嵌套调用也不会将 3 次尝试放大为 9 次。提取连接错误会显示 DNS、超时、连接重置等分类。
- 动态模式不启动 Mihomo 节点准备或分波调度，沿用当前连续 worker 模式。API 模式日志分别显示住宅网关地址与检测到的真实出口 IP，重试通过同一个分配池领取替代出口。账密会话模式仍由供应商分配出口，不提供 API 模式的实际出口独占保证。

后台图片任务按进程限制并发，默认同时执行 8 个、最多再排队 256 个，分别通过 `CHATGPT2API_IMAGE_TASK_MAX_RUNNING` 和 `CHATGPT2API_IMAGE_TASK_MAX_QUEUED` 调整。队列满时新任务返回 HTTP 503 和 `Retry-After: 3`，不扣额度；同一用户重复提交 `client_task_id` 仍返回已有任务。实际生图还受 `image_account_concurrency` 和代理并发限制。取消、失败、部分成功和服务重启按已保存的扣费记录结算，取消后迟到的结果不会重复结算。

账号的身份、凭据、状态、额度、窗口计数和生图并发槽使用结构化数据库列；令牌刷新保留稳定账号 ID，单账号更新只修改对应行。生图从有空位的账号中优先选择已确认有余额的账号，额度未知的账号作为候补。生图槽通过数据库租约跨连接协调，成功扣额和释放并发槽在同一事务提交，同一租约只结算一次。运行期间每分钟续租，异常中断后租约最多保留 3 分钟，不会因另一个实例启动而清空正在使用的槽。Web 生图尺寸通过用户消息中的 `image_generation_settings.aspect_ratio` 传递，像素尺寸匹配最接近的 `1:1`、`4:3`、`3:4`、`16:9` 或 `9:16`；实际像素由上游决定。

迁移步骤和并发、结算规则见 [账号与后台图片任务存储](docs/account-image-storage.md)。

图片相关超时说明：

- 账号和代理出口分别按先进先出排队。生图请求没有独立排队时限或统一总时限，客户端断开或取消任务会停止等待。无符合条件的账号时直接返回错误。
- `image_account_retries` 控制每张图片遇到可重试错误后最多更换多少次账号，默认 `2`，即含首次在内最多尝试 3 个不同账号。设置为 `0` 关闭换号。
- 生图前并行核对身份、额度和套餐。身份和额度共用 10 秒预检时限，预检超时可在换号预算内重试。套餐查询最多等待 3 秒，临时不可用时由前两项决定能否继续。Web 生图同时加载公开首页，并按设置在本机转换参考图。身份、额度通过且首页就绪后，即可并行校验会话和申请上传地址。预检放行后才发送图片；会话校验和全部上传确认都成功才提交生图。日志管理的「Web 准备耗时」已扣除这些步骤之间的重叠。
- `image_upload_timeout_secs` 控制每张参考图的上传总时限，默认 `300` 秒，涵盖申请地址、上传、重试等待和确认，等待套餐放行不占用该时限。文件 PUT 最多尝试 3 次，连续无进展的阈值依次为 5、10、20 秒。传输持续推进时不会因超过该阈值而重传。日志管理可查看 DNS、TCP、TLS、连接复用、文件发送、等待响应头及停滞次数。
- Web SSE 单次 HTTP 请求限时 300 秒。`image_poll_timeout_secs` 单独控制流结束后查询成图的时间，默认 `300` 秒，包含首次等待。
- `image_poll_interval_secs`：流结束后，首次查询未拿到可用图片时，继续查询原会话的间隔，默认 `4` 秒。
- Web 生图收到会话 ID 和有效的结构化成图指针后，立即并行解析地址、下载并校验第一张候选图。SSE 期间不查询会话。正常收到 `[DONE]` 后核对会话、最终图片和工具状态，匹配时复用已完成或仍在进行的下载。日志管理展示与 SSE 重叠的时间和流结束后的等待时间。
- `image_poll_initial_wait_secs`：首次查询原会话前的等待时间，默认 `0` 秒（立即查询）。缺少有效 ID、流中断需要核实结果，或地址仍未就绪时，才按此设置等待。流结束后的地址解析和轮询共用 `image_poll_timeout_secs`，回退不重置计时。

### 环境变量

| 变量 | 说明 |
|---|---|
| `CHATGPT2API_AUTH_KEY` | 必填的管理员密钥，仅从启动环境或 `.env` 获取 |
| `CHATGPT2API_ADDR` | 服务监听地址，例如 `:3000` |
| `DATABASE_URL` | PostgreSQL 连接串，或 `sqlite:///绝对路径/数据库文件.db`；不设置时使用 `data/chatgpt2api.db` |
| `STORAGE_BACKEND` | 可选 `sqlite` 或 `postgres`；设置 `DATABASE_URL` 时会按 URL 自动选择 |
| `CHATGPT2API_UPSTREAM_TRANSPORT` | 上游传输方式，支持 `tls-client`、`curl-impersonate` |
| `CHATGPT2API_CURL_IMPERSONATE_BIN` | 指定 `curl-impersonate` 二进制路径 |
| `CHATGPT2API_CURL_IMPERSONATE_URL` | 指定 `curl-impersonate` 下载地址 |
| `CHATGPT2API_TLS_PROFILE` | 指定 tls-client 指纹 profile |
| `CHATGPT2API_SENTINEL_MODE` | 默认 `goja`，仅需 Go 进程；可选 `browser` 或试验性 `node` |
| `CHATGPT2API_CHROME_BIN` | `browser` 模式使用的 Chrome/Chromium 可执行文件 |
| `CHATGPT2API_NODE_BIN` | `node` 模式使用的 Node.js 可执行文件 |
| `CHATGPT2API_UPSTREAM_TIMEZONE` | 指定上游请求和求解器共同使用的 IANA 时区，默认取系统时区 |
| `CHATGPT2API_USER_AGENT` | 覆盖默认 User-Agent |
| `CHATGPT2API_SEC_CH_UA` | 覆盖默认 `Sec-Ch-Ua` |
| `CHATGPT2API_TRACE` | 设置为 `0`、`false`、`off`、`no`、`quiet` 可关闭终端链路追踪 |
| `CHATGPT2API_NETWORK_TRACE` | 同样用于关闭终端链路追踪 |

Sentinel 需要 Turnstile token 时，默认由 Go 进程内的 Goja 执行挑战 VM；无需 Chrome、Node.js、`sentinel_solver` 或 `18080`。设置 `CHATGPT2API_SENTINEL_MODE=browser` 可改用本机 Chrome/Chromium，设置 `CHATGPT2API_SENTINEL_MODE=node` 可试验 Node.js 22 求解。上游请求与求解器应使用一致的时区和代理出口。

## 上游传输模式

默认使用 Go 内置 tls-client 模式。

也可以使用外部 `curl-impersonate`：

```bash
CHATGPT2API_UPSTREAM_TRANSPORT=curl-impersonate \
CHATGPT2API_CURL_IMPERSONATE_BIN=/path/to/curl_edge101 \
./start.sh --port 3000
```

发布包会包含对应目标的 `curl-impersonate` 二进制目录：

```text
data/bin/curl-impersonate/
```

如果目标包内没有 `curl_edge101`，请使用 `data/bin/curl-impersonate/` 中存在的 `curl_*` 启动脚本或 `curl-impersonate` 可执行文件。

## API 使用

所有 AI 接口都需要鉴权：

```http
Authorization: Bearer <auth-key>
```

### GET /v1/models

```bash
curl http://localhost:3000/v1/models \
  -H "Authorization: Bearer <auth-key>"
```

### POST /v1/chat/completions

非流式文本请求：

```bash
curl http://localhost:3000/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer <auth-key>" \
  -d '{
    "model": "gpt-5",
    "messages": [
      {"role": "user", "content": "写一段简短的项目介绍"}
    ]
  }'
```

流式文本请求：

```bash
curl http://localhost:3000/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer <auth-key>" \
  -d '{
    "model": "gpt-5",
    "stream": true,
    "messages": [
      {"role": "user", "content": "用三点说明这个项目"}
    ]
  }'
```

带工具请求：

```bash
curl http://localhost:3000/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer <auth-key>" \
  -d '{
    "model": "gpt-5",
    "messages": [
      {"role": "user", "content": "查询天气并返回摘要"}
    ],
    "tools": [
      {
        "type": "function",
        "function": {
          "name": "get_weather",
          "description": "查询城市天气",
          "parameters": {
            "type": "object",
            "properties": {
              "city": {"type": "string"}
            },
            "required": ["city"]
          }
        }
      }
    ]
  }'
```

### POST /v1/responses

```bash
curl http://localhost:3000/v1/responses \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer <auth-key>" \
  -d '{
    "model": "gpt-5",
    "input": "用一句话介绍 Nexora"
  }'
```

### POST /v1/messages

```bash
curl http://localhost:3000/v1/messages \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer <auth-key>" \
  -H "anthropic-version: 2023-06-01" \
  -d '{
    "model": "gpt-5",
    "max_tokens": 512,
    "messages": [
      {"role": "user", "content": "解释这个项目的作用"}
    ]
  }'
```

### POST /v1/images/generations

```bash
curl http://localhost:3000/v1/images/generations \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer <auth-key>" \
  -d '{
    "model": "gpt-image-2",
    "prompt": "一只漂浮在太空里的猫，电影感，细节丰富",
    "n": 1,
    "size": "1:1",
    "resolution": "1k",
    "quality": "high",
    "response_format": "b64_json"
  }'
```

### POST /v1/images/edits

```bash
curl http://localhost:3000/v1/images/edits \
  -H "Authorization: Bearer <auth-key>" \
  -F "model=gpt-image-2" \
  -F "prompt=把这张图改成赛博朋克夜景风格" \
  -F "n=1" \
  -F "size=9:16" \
  -F "resolution=1k" \
  -F "quality=high" \
  -F "image=@./input.png"
```

`/v1/images/generations` 和 `/v1/images/edits` 的响应包含 `created`、`data` 和标准图片用量结构的 `usage`（`input_tokens`、`input_tokens_details`、`output_tokens`、`output_tokens_details`、`total_tokens`）。上游提供 token 用量时优先使用上游数值。上游未提供时，响应顶层另带 `usage_estimated=true`、`usage_estimation_method=chatgpt2api_patch_proxy` 和 `usage_text_tokenizer=o200k_base`；本地使用 `o200k_base` 计算发送的提示词，参考 chatgpt2api 的 32px patch 规则计算输入图和实际输出图。输出按当前上游使用的 `quality=auto` 估算。该估算并非 GPT Image 模型的实际计费 token。若文本编码失败，`usage_text_tokenizer=character_fallback` 表示采用字符数回退。多图响应汇总各张图片的用量；流式生成在每个 `image.generation.result` 事件附带对应 `usage` 和估算标记。

`/v1/images/edits` 在生图前下载参考图。下载失败时接口返回 HTTP 400，`error.message` 固定为「参考图下载失败」，不扣图片额度，不申请生图账号。响应示例：

```json
{"error":{"message":"参考图下载失败","type":"invalid_request_error","param":"image_url","code":"image_url_fetch_failed"}}
```

可用响应头 `X-Request-Id` 在调用日志中查看失败的参考图序号（从 1 开始）或 `markup`，以及源站状态码或网络错误原因。错误消息和调用日志不包含参考图链接或签名参数。

同一次编辑中的多张参考图和 `markup` 若使用相同域名，会复用本次请求已校验的公网地址。DNS 首次解析最多等待 2 秒；遇到超时、临时错误或空结果，等 200 毫秒后再解析一次，最多等待 6 秒。请求取消、域名不存在或解析到非公网地址时不会重试。该重试只发生在 DNS 阶段，不会重放图片下载或生图请求。

DNS 失败时调用日志另有 `dns_reason`、`dns_attempts`、`dns_duration_ms`。`timeout` 表示解析超时，`temporary_failure` 表示解析服务临时故障，`not_found` 表示未找到域名或地址记录，`empty_response` 表示无地址，`lookup_failed` 表示其他解析错误。`request_canceled` 和 `request_deadline` 表示请求本身已取消或超时。`dns_duration_ms` 包含该域名解析的重试等待时间，`duration_ms` 则包含此前的请求解析、排队和其他参考图下载时间。

图片编辑输入解析失败和生图执行失败使用 `error.message`、`error.type`、`error.param` 和 `error.code`：

| HTTP | `error.type` | `error.code` | 含义 |
|---|---|---|---|
| 400 | `invalid_request_error` | `image_url_fetch_failed` | 图生图参考图或标注图下载失败，如源站拒绝、超时、空响应；`param` 为 `image_url` 或 `markup` |
| 400 | `invalid_request_error` | `invalid_image_url` | 图生图链接校验失败，如地址非公网、内容不是图片或单图过大 |
| 400 | `invalid_request_error` | `invalid_image_input` | 图生图请求解析或标注处理失败，如缺少参考图、Base64 无效或标注尺寸不匹配 |
| 400 | `invalid_request_error` | `content_policy_violation` | 内容拒绝或只返回普通文字；上游仅返回对话文字时统一提示“非常抱歉，生成的图片可能违反了关于与第三方内容相似性的防护限制。如果你认为此判断有误，请重试或修改提示语。” |
| 422 | `invalid_request_error` | `upstream_prepare_rejected` | 上游会话准备请求返回 400/422；提示减少参考图或稍后重试，不换号重试 |
| 429 | `insufficient_quota` | `insufficient_quota` | 号池没有可用图片额度，或换号后仍然额度不足；提示 `no available image quota` |
| 502 | `server_error` | `image_tool_not_invoked` | 上游明确未调用生图工具，补试一次后仍为空结果或只返回生图参数。提示“上游未调用生图工具，请稍后重试” |
| 502 | `server_error` | `upstream_error` | 其他上游错误及超时；默认保留原始错误，包含上游接口路径或响应正文时统一提示 `The image generation request failed. Please try again later.` |

`error.param` 默认为 `null`。生图超时返回 HTTP 502，`error.code` 标明超时阶段，例如 `image_generation_timeout`、`image_poll_timeout`，阶段未知时为 `upstream_error`。顶层 `message` 和 `error.message` 均为“网关超时，请稍后重试”；`context deadline exceeded`、网络超时等底层错误仅保留在日志中。其他错误消息中包含 `backend-api/`、`status=`、`body=`、`chatgpt.com` 或 `upstreamhttperror` 时采用通用英文提示；422 始终提示 `The upstream rejected the conversation preparation request. Try again with fewer reference images, or retry later.`。

流式 `image.generation.message` 事件携带同样的 `error` 对象，并保留原有顶层 `message`；流已开始后通过事件传递错误，HTTP 状态不再变更。文生图入口参数校验、本地敏感词检查、鉴权和本系统用户额度不足仍使用 `detail.error`（分别为 400、400、401、402）；单个上游账号额度不足仍先尝试其他账号。

只有对话文字、没有图片的失败不向用户返回上游对话正文；调用失败日志的 `upstream_message` 字段保留原文供排查。此类失败不换号重试、不影响账号状态，并退还失败张数对应的本系统预扣额度。

Web 文生图和图生图会在每张图的请求中明确要求调用生图工具并直接返回一张成图。内部指令不写入 `revised_prompt`，也不计入本地用量估算。当 SSE 正常结束、明确未调用工具且没有生图任务迹象时，后端跳过结果轮询。仅在回复为空或只含生图参数 JSON 时，使用同一账号和已上传的参考图补试一次。普通对话、内容拒绝和额度提示不触发这次补试。日志的 `image_timing.no_tool_turns` 记录未调用工具的次数，`no_tool_retries` 记录补试次数。

图片模型支持 `gpt-image-2.6-sunburst` 和 `gpt-image-2.6-flare`。走 ChatGPT Web 时，`gpt-image-2` 和各版本模型名均原样发送。指定版本模型时，`2k` / `4k` 作为提示词中的尺寸要求发送，不会切换到 Codex，实际尺寸由上游决定；`gpt-image-2` 的高分辨率请求仍使用原有 Codex 路径。

生成 GIF 时，在提示词中说明动画内容、时长和循环方式。若上游返回当前轮次的 GIF 附件，接口会下载真实 GIF，按 `.gif` 保存并返回其 URL 或原始 `b64_json`；不会用静态预览图代替下载失败的 GIF。本地、WebDAV 和 R2 均保留原始动画。模型可能无法按要求生成动画，不能仅凭提示词保证输出格式。

```bash
curl http://localhost:3000/v1/images/generations \
  -H "Authorization: Bearer <auth-key>" \
  -H "Content-Type: application/json" \
  -d '{"model":"gpt-image-2.6-sunburst","prompt":"生成红球上下弹跳的 GIF 动画，2 秒，无限循环，提供 GIF 下载文件","n":1,"response_format":"url"}'
```

### 聊天接口上传图片

`/v1/chat/completions` 支持 OpenAI 风格图片输入：

```bash
curl http://localhost:3000/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer <auth-key>" \
  -d '{
    "model": "gpt-5",
    "messages": [
      {
        "role": "user",
        "content": [
          {"type": "text", "text": "描述这张图片"},
          {
            "type": "image_url",
            "image_url": {
              "url": "data:image/png;base64,<base64>"
            }
          }
        ]
      }
    ]
  }'
```

## Web 管理面板

Web 面板包含以下页面和能力：

- 登录和用户鉴权。
- 账号池管理。
- 用户密钥管理。
- 在线画图。
- 图片任务。
- 图片管理。
- 图片标签。
- 公共画廊。
- 日志查询。
- 系统设置。
- 代理测试。
- 存储信息。

## 安卓客户端

项目可配合安卓客户端 Draw 使用。安卓客户端通过本项目后端完成文生图、图生图、画廊、作品管理等操作。

安卓客户端为独立 APK 发布，本仓库不包含其源码。后端 API 完全开放，可参考 `docs/android-integration.md` 自行实现客户端。

兼容性：

| 项 | 要求 |
|---|---|
| Android 最低版本 | 8.0，API 26 |
| 后端接口 | 需要支持 `/v1/images/*`、`/api/gallery/*`、`/api/me/images` |
| 网络 | 建议生产环境使用 HTTPS 反向代理 |

## 截图

号池管理：

![accounts](assets/accounts.png)

在线画图：

![image-studio](assets/image-studio.png)

日志管理：

![logs](assets/logs.png)

图片管理：

![image-manager](assets/image-manager.png)

## 已禁用或未包含的能力

当前 Go 后端不包含以下能力：

- 注册机真实逻辑。
- Cloudflare R2 自动备份真实逻辑。
- SQLite、PostgreSQL、Git 存储后端。
- CPA 远程导入真实同步。
- sub2api 远程导入真实同步。
- 非图片文件上传到 ChatGPT 网页端的真实文件协议。
- PDF 图片 OCR。
- Arkose token 自动求解。

相关接口会尽量返回 disabled 状态或保留兼容结构，避免前端页面崩溃。

## 常见问题

### 返回 401 或 Token 失效

说明账号 access token 可能已失效。请刷新或重新导入账号。

### 返回 429 或额度限制

说明上游账号触发限流或额度不足。系统会标记账号状态，并在恢复时间后重新尝试。

### 第二天账号额度仍未更新

先确认运行的是包含额度自动刷新修复的后端，并检查设置页的账号刷新间隔。额度按上游重置时间恢复，不保证当地时间零点刷新。等待一轮扫描，或在号池手动刷新对应账号；后台日志中的 `[account-quota-watcher]` 会显示检查数量及成功、失败数量。若刷新失败，检查该账号的令牌和代理；已转为异常的账号需先在注册页执行账号修复。

### 返回 403 HTML

说明请求可能触发上游风控。系统会识别该类错误，并在没有输出内容前尝试换号重试。仍然失败时，请检查账号质量、代理质量和账号指纹配置。

### 返回 upstream requires arkose token

说明上游要求 Arkose 校验。本项目当前不内置 Arkose token 求解。

### 上传图片后返回 422

新版已修复普通聊天图片消息格式。`multimodal_text.parts` 中的文字部分会作为字符串发送，图片部分作为 `image_asset_pointer` 对象发送。

## 安全建议

- 不要暴露未加鉴权的服务到公网。
- 生产环境建议使用 HTTPS 反向代理。
- 不要使用重要账号。
- 不要在日志、Issue、截图中公开 token、cookie、账号邮箱和代理地址。
- 建议为不同用户创建不同用户密钥，并配置额度。

## 开发命令

```bash
go test ./...
gofmt -w internal/app cmd/server
make run
make web
make package
make package-web
```

## 目录结构

```text
cmd/server/main.go                 服务入口
internal/app/server.go             HTTP 服务和路由
internal/app/v1.go                 OpenAI / Anthropic 兼容接口
internal/app/upstream.go           ChatGPT Web 上游协议
internal/app/codex.go              Codex 图片路线
internal/app/text_stream_retry.go  文本流换号重试
internal/app/image_pool.go         图片账号池和重试
internal/app/turnstile.go          Turnstile token 本地求解
internal/app/trace_log.go          终端链路追踪日志
internal/app/accounts.go           账号导入和刷新
internal/app/account_pool.go       账号选择和并发控制
internal/app/store.go              SQLite / PostgreSQL 存储与旧文件导入
web/                               前端源码
web_dist/                          前端构建产物
scripts/package_release.sh         发布打包脚本
data/                              运行数据目录
```

## 致谢与上游项目

本项目向以下项目和维护者致谢：

- [RemotePinee/ChatGPT2API](https://github.com/RemotePinee/ChatGPT2API)：本项目的主要致敬项目，也是前端实现的重要来源。
- [basketikun/chatgpt2api](https://github.com/basketikun/chatgpt2api)：ChatGPT2API 项目的上上游来源。

## 许可证

本项目使用 GNU Affero General Public License v3.0，完整文本见 `LICENSE`。

本项目包含或改写了上游 MIT 许可项目的代码、前端实现或设计思路。MIT 许可证允许在 AGPL v3 项目中再分发，但必须保留上游版权声明和许可声明。相关声明见 `THIRD_PARTY_NOTICES.md`。

## 友情链接

- [LINUX DO - 新的理想型社区](https://linux.do/)
