# Go 迁移说明

本仓库已加入 Go 后端实现，入口为 `cmd/server/main.go`，默认监听 `:3000`，Docker 内监听 `:80`。

## 本次迁移范围

- 部署参数统一由 `.env` 或启动环境提供，管理员密钥使用 `CHATGPT2API_AUTH_KEY`；`config.json` 仅保存管理页面维护的应用设置。旧 JSON 密钥首次启动时迁移到 `.env`，后续设置保存不修改 `.env` 或回写密钥。`start.sh` 和 `make run` 默认沿用部署配置，只有明确的启动参数覆盖对应值。Docker 应用设置保存在持久化目录 `data/config.json`。
- 保留 `web/` Next.js 前端，生产环境由 Go 后端直接服务 `web_dist/`。
- 默认使用 SQLite，支持通过 PostgreSQL `DATABASE_URL` 切换数据库。
- 旧业务 JSON 文件首次启动时导入数据库，原件保留作备份；生成图片默认存放在 `data/images/`，可在系统设置中改为 WebDAV、Cloudflare R2 或双份保存。图片索引保存在数据库表 `app_image_index`。升级时会逐条导入并核对旧 `data/image_index.json`，事务提交后移除该文件。
- 管理端的图片网格移至「日志管理 → 图片视图」。图片归属和编辑标志存入 `app_image_index`，通过请求 ID 和生成者关联 `app_logs` 的提示词。首次启动删除 `app_image_metadata`，不回填旧数据。旧图片保留存储索引，按未归属处理。手动删除日志会移除关联提示词，保留图片。
- 日志、已结束的图片任务和所有本地图片统一使用 `log_retention_days`。原先独立的图片保留期限和两项保护设置会在启动时移除。`0` 为永久保留；正数按服务器自然日（含今天）清理，画廊和个人作品也适用。仅有本地副本的图片到期后会从作品和画廊中移除。待同步文件暂时跳过，远端对象不自动删除。
- 源码构建最低要求 Go 1.27。开启「参考图上传前压缩」时，ChatGPT Web 仅对长边超过 2048 px 或文件超过 3 MiB 的静态 JPEG 和 PNG 尝试用内置的纯 Go 编码器转为质量 85 的 WebP。仅使用尺寸相同且体积更小的结果。带 EXIF 或 ICC 配置、动画图和转码失败的图片均保留原图。独立发布包和 Docker 镜像均无需额外安装 `cwebp` 或 `libwebp`。
- 开启「成图保存前压缩」时，仅本机模式在 PNG 写入磁盘前执行 `pngquant --quality=65-85 --speed=6 --skip-if-larger`。远端存储在上传 WebDAV/R2 前执行压缩，包括后台同步和历史图片同步。双存模式的本机副本保留原图。发布包不内置 `pngquant`，如需压缩成图，请在服务运行环境安装并用 `pngquant --version` 确认可用。压缩不可用、失败或文件未变小时保留原图。
- 两个开关独立保存，缺失的配置项沿用旧的 `image_storage.compress_before_upload`，无旧值时默认开启。仅本机模式也会应用成图压缩设置，若需始终保存原图，请关闭「成图保存前压缩」。
- 注册任务、邮箱 provider、异常账号修复、密码登录、邮箱验证码登录和账号 2FA 已统一接入注册模块；注册或修复成功后账号与密码、2FA 状态存入数据库。启动前需在管理面板配置可用的邮箱 provider。账号修复入口为 `POST /api/register/repair`；账号管理只保留异常/封号统计和 Token 刷新。
- 2FA 的 `/enroll` 明确返回 HTTP 401 时，使用原任务代理和已确认密码重新授权一次，核对同邮箱并保存新令牌后重试一次；激活请求失败不触发此重试，也不重复注册。未携带明确令牌失效错误码的单独 MFA 401 不直接将正常账号判为异常。
- 2FA 密钥与激活 `session_id` 在激活前保存至 `app_documents`，按邮箱隔离，激活中断后接续原会话。历史记录只有密钥时先通过密码登录和原密钥核对是否已启用；登录没有验证原密钥时，再读取 `/backend-api/accounts/mfa_info`。仅明确返回 `mfa_enabled=false` 且 `factors.totp=[]` 时允许重新申请完整激活会话；状态未知、请求失败或存在 TOTP 时保留原密钥。激活完成或删除账号会清除对应私有会话；无需新增 SQL 表或迁移。
- 移除 Cloudflare R2 备份真实逻辑，备份接口返回 disabled/空列表。
- 保留管理面板核心端点：账号、用户密钥、设置、日志、图片、画廊、图片任务、聊天会话。
- 保留 OpenAI/Anthropic 兼容端点：`/v1/models`、`/v1/images/*`、`/v1/chat/completions`、`/v1/responses`、`/v1/messages`。

## 重要说明

当前 Go 版本已经接入真实 ChatGPT Web 上游链路：

- `/v1/images/generations` 通过账号池 access_token 调用 ChatGPT Web 图片生成；
- `/v1/images/edits` 会先上传参考图，再调用 ChatGPT Web 图片链路；
- `/v1/chat/completions`、`/v1/responses`、`/v1/messages` 会通过 ChatGPT Web SSE 文本链路返回；
- `/api/chat/stream` 使用同一条真实文本 SSE 链路；
- `/api/accounts/refresh` 会调用 `/backend-api/me` 刷新账号基础信息。

上游 HTTP 客户端支持两种模式：

- 默认：纯 Go `github.com/bogdanfinn/tls-client`，默认 `Chrome_146` profile，不使用 C/C++、curl 或 CGO。
- 完全一致模式：外部 `curl-impersonate` 子进程，由 Go 通过 `exec.Command` 启动，不使用 CGO。

环境变量：

- `CHATGPT2API_UPSTREAM_TRANSPORT=tls-client` 默认纯 Go 模式
- `CHATGPT2API_UPSTREAM_TRANSPORT=curl-impersonate` 使用外部 curl-impersonate
- `CHATGPT2API_CURL_IMPERSONATE_BIN=/path/to/curl_edge101` 指定二进制
- `CHATGPT2API_TLS_PROFILE=chrome_146|chrome_133|chrome_120|...` 仅 tls-client 模式有效
- `CHATGPT2API_USER_AGENT=<自定义 UA>`

如果上游触发 Arkose，Go 版会返回真实上游错误；Arkose token 求解仍未内置。

## 本地运行

```bash
go test ./...
make run
```

然后访问：

- Web：`http://localhost:3000`
- API：`http://localhost:3000/v1`

## 构建前端

```bash
make web
make run
```

## Docker

```bash
docker build -t nexora .
docker run --rm -p 3000:80 -v "$PWD/data:/app/data" -e CHATGPT2API_AUTH_KEY='replace-with-your-key' nexora
```

镜像不包含本地 `config.json`。也可以挂载配置文件到 `/app/config.json`；`/app/data` 需对容器内 `app` 用户可写。完整的升级和备份步骤见 [README 部署说明](README.md#部署与升级)。

## 数据库存储

- SQLite：默认 `data/chatgpt2api.db`，可通过 `DATABASE_URL=sqlite:///绝对路径/chatgpt2api.db` 指定位置。
- PostgreSQL：`DATABASE_URL=postgresql://user:password@host:5432/dbname`。
- 旧 `data/*.json` 业务数据和 `logs.jsonl` 在数据库首次初始化时自动导入；导入失败会阻止启动。保留旧文件以便核对和备份。
- 旧版 Go SQL 数据库中以整份文档保存的账号和用户密钥会在启动时迁入独立记录表；升级时先停止旧服务进程。
