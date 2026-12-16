# 账号与后台图片任务存储

本次对齐 `basketikun/chatgpt2api` 的结构化账号、按行更新、数据库生图槽、Web 尺寸 metadata、后台任务独立执行。保留 Nexora 的账号组、代理组、注册凭据、额度窗口、取消、部分成功和退款规则。

## 自动迁移

升级前按原有方式备份 SQLite 文件或 PostgreSQL 数据库。启动时在事务中执行：

1. 将原 `app_accounts` 中的账号 JSON 迁入 `app_account_records`，赋予稳定数字 `id`。凭据、状态、额度、统计等分别存列；`mailbox`、`fp`、`limits_progress` 和可变类型 `expires_at` 单独存 JSON。旧行和旧文档保留供迁移核对，迁移标记保证不会再次导入覆盖新数据。
2. 先完成历史图片任务 base64 提取，再将 `image_tasks.json` 迁入 `app_image_tasks`。主键为 `(owner_id,id)`，结果列表单独存在 `data` 列，查询和更新按行进行。
3. 添加账号槽租约表 `app_image_account_leases`、任务所属用户锁表 `app_image_task_owners` 及索引。
4. `account_status_codes_v1` 一次性转换账号状态、导入暂存状态和历史记录中的旧中文值，补充 `status_reason` 并重建调度索引。旧账号的空状态转为 `active`，无法识别的非空状态转为 `abnormal`。转换保留原 ID、额度、更新时间和租约。

迁移失败会中止启动。不会跳过解析失败的数据。首次升级邮箱唯一索引时，历史重复邮箱的原始行先归档到 `app_account_email_archive`，再合并账号并转移历史记录和生图租约。非空邮箱去除首尾空白、转小写后唯一。账号对外管理使用 `email` / `emails`，内部按数字 ID 关联。不同邮箱可以使用相同的 Token，不能据此合并或删除其他账号。

## 账号状态

`app_account_records.status`、账号接口及 JSON 导出共用以下英文值。`status_reason` 是可选的原因代码，手动设置状态时可以为空。

| `status` | 页面 | 自动判定时的 `status_reason` |
| --- | --- | --- |
| `active` | 正常 | 无 |
| `limited` | 限流 | `image_quota_exhausted`、`rate_limited` |
| `abnormal` | 异常 | `authorization_invalid`、`invalid_client`、`identity_verification`、`model_unavailable` |
| `banned` | 封号 | `account_deactivated` |
| `disabled` | 禁用 | 无，由管理员设置 |

- `POST /api/accounts/query` 和 `GET /api/accounts?status=limited` 使用相同的分页筛选规则。默认筛选（`all`）隐藏异常和封号；按具体状态筛选可查看对应账号。无查询参数的 `GET /api/accounts` 仍返回完整列表。`all` 仅用于筛选。
- `POST /api/accounts/update` 单条编辑传 `{"email":"user@example.com","status":"abnormal"}`；批量启停传 `{"emails":["user@example.com"],"status":"disabled"}`，批量只接受 `active` 或 `disabled`。中文、数字和未知值会被拒绝。导入省略状态时默认 `active`，显式传入非法状态的记录按无效行处理。
- 最后一张已确认的图片额度用完即转为限流；文本调用成功不会解除图片限流，额度未知也不会当作零。身份验证未完成时暂停自动修复，人工完成验证后可在号池编辑状态。普通 HTTP 403 不等于封号。
- 未入池的 `pending_registrations` 使用独立的 `pending`、`banned`，不计入上述五种号池状态。

## 导入和进度

`POST /api/accounts/import` 默认同步执行；加 `?async=1` 后，入库即返回 HTTP 202，后台继续刷新。两种方式都返回 `progress_id` 和 `total`，并在 `app_import_jobs` 记录历史。`?preview=1` 只预览，不创建任务。整批没有有效记录时，正式导入返回 HTTP 400。

- `total` 等于去重后的有效记录数加无效记录数。无效记录从任务开始就计入 `processed` 和 `failed`；重复记录单独计入 `import.duplicates`。前端预览和提交保留相同的记录顺序，无法解析的行只提交空对象，不发送该行原文。
- 新账号在邮箱核验通过前按「异常」隔离，已有的禁用、封号限制继续生效。未返回有效邮箱或邮箱不一致均记为失败，不能参与文本或生图调度。替换已有账号时先验证候选资料；失败保留原账号，核验期间账号已更新或被删除重建也不会被旧结果覆盖。
- 修复结束时按原账号 ID 复查号池记录。仍待导入核验的账号需先核对邮箱、更新额度，最终状态为「正常」或「限流」才计入成功。旧版已修复但仍待核验的账号可用「刷新选中」重新核验；「刷新全部」会跳过异常账号。修复期间分页接口返回 `repair_running: true`，号池页据此更新列表和统计。
- 只有 Token 的记录先分配独立 ID。未识别出邮箱时，相同来源、相同内容的重试复用原待核验记录（忽略上传文件名）。识别出邮箱后清除临时标记，按邮箱合并，保留目标账号的 ID、调用统计及额度窗口；导入收尾仅清理本次成功且未被后续修复更新的记录。
- 在号池选择「未识别邮箱」，可按卡片或列表中的 ID 单独删除历史记录。管理员接口为 `DELETE /api/accounts/unidentified/{id}`。已识别邮箱、记录已删除或正在占用生图槽时返回 HTTP 409，刷新列表后再核对。其他账号仍使用邮箱管理。
- `GET /api/accounts/refresh/progress/{progress_id}` 查询进度，最多附带 100 条失败摘要。`GET /api/accounts/import/history?page=1` 查询历史，加 `&id={progress_id}` 查询该任务的失败明细，每页 20 条。
- 每次最多写入 100 条失败明细，进度和明细在同一事务提交。任务每 5 秒保存心跳，结束时立即提交剩余明细。保存失败会再试两次，仍失败则停止处理，以数据库最近一次提交的计数和明细为准，已入库的账号需另行核对。服务启动和运行期间检查超过 1 分钟未更新的任务；任务中断后，迟到的成功和失败结果都不能写回账号。
- 每个服务实例的导入和手动刷新共用 64 个运行名额。已结束的任务释放名额，近期结果最多缓存 10 分钟，导入结果可从数据库继续查询。
- 全量和选中刷新在排队时记录账号 ID 与邮箱。执行前再次核对，避免刷新同邮箱新建的账号。
- 账号接口拒绝当前授权，且 OAuth 续期明确返回 HTTP 400 或 401 `invalid_client` 时，账号转为「异常」，额度清零，刷新失败原因显示「OAuth 客户端认证失败（invalid_client）」。仅预刷新失败但当前授权仍可用时继续正常核验；超时、429 和服务端暂时不可用不会因此将账号转为异常。

## 账号时间

账号卡片显示 `created_at`、`updated_at` 和 `restore_at`，按浏览器本地时区展示；创建时间可按单日或日期范围筛选，结束日期包含当天全部时间。

`updated_at` 随账号状态、凭据、额度、调用统计等实际变更写入；保存相同内容、调整列表顺序和释放并发槽不会改变它。领取生图槽时会同时记录最近使用和更新时间。导入新账号可保留提供的更新时间，未提供时记录本次保存时间；已有账号的更新使用本地实际写入时间。启动自动为旧表补充该列；历史记录没有可靠更新时间时保持空值并显示 `—`，不会用升级时间填充。

## 生图并发

- `image_account_concurrency` 控制每账号并发，默认 3。
- 从数据库筛选状态、已知额度、Codex 类型和套餐，优先非 signup 令牌，再按最近使用时间和 ID 选择。
- 在同一事务里锁定候选账号、增加 `image_inflight` 并写入独立租约。PostgreSQL 使用 `FOR UPDATE SKIP LOCKED`，SQLite 使用现有立即写事务。
- 没有符合条件的账号时返回额度/账号错误；有账号但槽满时等待，遵循请求取消和总超时。
- 释放以租约 ID 和账号 ID 定位，不受令牌轮换影响；重复释放无副作用。槽的有效期为当前请求总超时加 60 秒，过期槽在后续领取时回收。其他数据库连接启动不会清空现有槽。
- 账号更新不允许通过普通保存覆盖 `image_inflight`。请求成功或失败的账号状态变更在释放槽前完成。

## 后台图片任务

`/api/image-tasks/generations` 和 `/api/image-tasks/edits` 共用进程内的先进先出队列。管理员和普通用户共享容量，不设单独的用户上限。以下环境变量在服务启动时读取；未设置、非整数或小于 1 时使用默认值，超过上限时取上限。

| 环境变量 | 默认值 | 上限 | 用途 |
| --- | ---: | ---: | --- |
| `CHATGPT2API_IMAGE_TASK_MAX_RUNNING` | 8 | 256 | 同时执行的后台任务数，含等待账号槽的任务 |
| `CHATGPT2API_IMAGE_TASK_MAX_QUEUED` | 256 | 4096 | 额外等待执行的任务数 |

满载时，新任务返回 HTTP 503 和 `Retry-After: 3`，不创建任务、不扣额度。数据库仍按所属用户和 `client_task_id` 去重，即使满载也可查询或重复提交已有任务。`/api/system/status` 的 `image_task_runner` 返回 `accepted`（含正在接收和清理的任务）、`running`、`queued`、`max_running`、`max_queued`。同步 `/v1/images/*` 请求不经过这个后台队列。

图生图表单最多 16 张参考图、文件合计最多 100 MiB，整个请求体上限 108 MiB。排队时参考图暂存在数据目录下的私有临时目录，拿到账号槽后才读入内存；完成、取消及正常关闭时清除对应文件。调整队列容量时需预留临时文件空间。

实际图像请求仍受账号和代理槽限制。任务不受提交 HTTP 请求结束影响；取消、进程关闭、失败及部分成功保留原结算机制。取消会在同一事务内写入终态并退还已扣额度，迟到结果不能覆盖取消状态。服务重启对旧进行中任务结算并标为失败。

图片页每轮最多同时提交 4 个请求。离开页面时停止本地查询，已创建的后台任务继续执行。连续 6 次查询失败或轮询达到 30 分钟会暂停查询；点“重新连接”按原 ID 查询，只有服务端明确返回 `missing_ids` 才补交。主动删除生成结果或对话时会请求取消相关任务。

旧 `CHATGPT2API_IMAGE_TASK_WORKERS` 和 `CHATGPT2API_IMAGE_TASK_QUEUE_SIZE` 已废弃，留在部署环境中也不会生效，无需修改现有业务 `config.json`。

## Web 尺寸

Web 路径将像素尺寸或现有 UI 比例转换为最接近的 `1:1`、`4:3`、`3:4`、`16:9` 或 `9:16`，发送：

```json
{"image_generation_settings":{"aspect_ratio":"16:9","image_count":1}}
```

字段放在用户消息 metadata 中，每次请求生成一张。不会向提示词追加宽高比文字。保留现有质量及可选分辨率偏好，Codex 路径维持自己的尺寸参数。Web 的最终像素尺寸取决于上游。
