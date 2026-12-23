# 账号与后台图片任务存储

本次对齐 `basketikun/chatgpt2api` 的结构化账号、按行更新、数据库生图槽、Web 尺寸 metadata、后台任务独立执行。保留 Nexora 的账号组、代理组、注册凭据、额度窗口、取消、部分成功和退款规则。

## 自动迁移

升级前按原有方式备份 SQLite 文件或 PostgreSQL 数据库。启动时在事务中执行：

1. 将原 `app_accounts` 中的账号 JSON 迁入 `app_account_records`，赋予稳定数字 `id`。凭据、状态、额度、统计等分别存列；`mailbox`、`fp`、`limits_progress` 和可变类型 `expires_at` 单独存 JSON。核对后将旧行和旧文档保存在归档表中，迁移标记保证不会再次导入覆盖新数据。
2. 先完成历史图片任务 base64 提取，再将 `image_tasks.json` 迁入 `app_image_tasks`。主键为 `(owner_id,id)`，结果存入 `app_image_task_results`，按 `(owner_id,task_id,position)` 唯一。历史 `data` 列迁移后不再存放图片结果。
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
- 上游明确提示图片额度耗尽时，立即将可用额度置零，后台单独请求 `conversation/init` 核对 `image_gen`。普通 429 只触发临时限流，保留余额。恢复时间优先采用 `Retry-After`，其次按会话时区解析“明天 18:04”等提示或相对时长，无法解析时暂定 5 分钟。
- `remaining=0` 是额度快照，正常账号仍为 `active`，调度层暂停分配，不增加失败次数，不触发自动移除。实际限流期间，核对到正数也只更新余额，不提前解除冷却或修改生图、上传、成功冷却时间。到期后重新核对。已在拒绝后确认过余额的账号不会重复触发即时核对。
- 未入池的 `pending_registrations` 使用独立的 `pending`、`banned`，不计入上述五种号池状态。

号池、概览中心和健康接口只合计正常账号的已知剩余额度。缺少 `image_gen` 时保留历史记录，旧额度不计入合计。号池 `summary.pendingQuota` 和概览 `unknown_quota`、健康接口 `unknown` 均统计正常且额度未知的有限额账号数。`unlimited` 单列正常的 Pro 和 ProLite 账号（忽略套餐大小写，排除已确认零余额的账号），健康接口 `uncounted_quota` 是这两类未计入数字合计的账号总数。点击号池的额度未知提示可直接筛选对应账号。

## 导入和进度

`POST /api/accounts/import` 默认同步执行，响应直接包含最终统计。加 `?async=1` 后，入库即返回 HTTP 202 和 `progress_id`、`total`，后台继续刷新。`?preview=1` 只预览，不创建任务。整批没有有效记录时，正式导入返回 HTTP 400。

号池页面使用 `?async=1&stream=1`。入库后立即返回 HTTP 202，响应类型为 `application/x-ndjson`，每行是一个进度对象。首行包含 `progress_id`、`total` 和 `signup_tokens`，运行期间每 3 秒更新，末行 `done: true` 携带最终统计。页面显示一次汇总后收起进度。连接断开后后台继续执行，重新打开页面时可按原 ID 查询运行中的任务。

- `total` 等于去重后的有效记录数加无效记录数。无效记录从任务开始就计入 `processed` 和 `failed`；重复记录单独计入 `import.duplicates`。前端预览和提交保留相同的记录顺序，无法解析的行只提交空对象，不发送该行原文。
- `processed = refreshed + quota_unknown + failed`。`refreshed` 只计已确认的数值（含零），`quota_unknown` 表示请求成功但未取得有效的 `image_gen.remaining`。额度未知仍可完成邮箱核验和同邮箱合并。同步响应、异步进度和流式末行使用同一统计口径。
- 预览的 `format_errors` 表示令牌、邮箱或状态格式错误，`identity_conflicts` 表示邮箱声明冲突，两项合计为 `summary.invalid`，正式导入跳过这些行。`unidentified_email`（兼容字段 `unknown`）是需要远程识别邮箱的有效记录子集，不重复计入无效数。预览不访问上游。
- 来源优先采用明确的 Web / Codex 设置。自动模式按记录或令牌的 `client_id` 辅助识别；未识别时新账号默认 Web，同邮箱更新保留已有来源。
- **解析 Token → 邮箱去重 → 正常入库 → 刷新额度**。本地解析访问令牌和 ID 令牌，补齐邮箱、工作区、用户 ID 和套餐。记录和令牌中的邮箱不一致时，该条记为无效。邮箱去除首尾空格、忽略大小写；批内同邮箱以最后一条的凭据为准，未提供的字段从前面的记录补齐。
- 账号 JSON 文件支持 `refresh_token` 和 `refreshToken`，依次查找顶层、`credentials`（或 `credential`）、`tokens`、`auth`，同层优先非空的 `refresh_token`。同邮箱以批内最后一个非空字符串 RT 为准，即使 AT 不变也可替换。未提供 RT 时保留原值，重复导入相同 RT 不清除失效标记。预览的 `summary.rt_provided` 是去重后提供 RT 的有效记录数；进度和结果的 `import.rt_written` 统计首次入库事务中新增或替换的 RT 数，不含后台续期，也不表示 RT 已通过验证。
- 导入优先使用记录中的 `account_id` 或 `chatgpt_account_id`。自动推断的值不覆盖同邮箱已选的工作区。手动刷新资料时也可从 `/accounts/check` 返回的默认工作区补齐空值。Web 与 Codex 构造请求时读取账号记录的 `account_id`，缺少时省略该请求头，不使用本地数字主键。
- 已知邮箱的新账号默认以 `active` 入库，未提供额度时先显示「额度未知」。同邮箱更新凭据并保留账号 ID、使用统计和未提供的配置，已有的禁用、封号限制继续生效。`import.added`、`import.merged` 统计已提交的新增、合并记录，额度刷新失败不回滚凭据。
- 已知邮箱跳过 `/me`，在已入库的导入任务中请求 `/backend-api/conversation/init`，成功后补查 `/accounts/check` 的所选工作区套餐，必要时续期授权。套餐查询只请求一次，最多 3 秒。已有工作区时仅采用匹配的结果；未选择工作区时优先默认工作区，其次为已订阅的工作区。超时、失败、工作区不匹配时保留原套餐，不影响入库和额度统计。明确零额度暂停分配，缺少有效 `image_gen` 时标为额度未知，临时网络故障只记录刷新失败。明确授权失效或封号按账号状态规则处理。刷新期间账号已更新或删除重建时，旧结果不能覆盖新记录。
- 修复结束时按原账号 ID 复查号池记录。仍待导入核验的账号需先核对邮箱、更新额度。核验未通过或最终状态不属于「正常」「限流」时计入失败；通过核验但 RT 缺失、失效或待复查时计入「部分修复」，不会计入失败记录。其余计入成功；沿用已保存的 RT 时，日志会说明本次是否刷新成功。`done = success + partial + fail`。修复期间分页接口返回 `repair_running: true`，号池页据此更新列表和统计。
- 「待修复」使用 `stats.pending_repair_count`，按账号合并异常、注册待接续、凭据待补全、注册或修复后仍缺 RT、RT 明确失效等原因。普通 AT 导入不因未提供 RT 而进入待修复。仅剩 RT 问题时本地核对，补录新 RT 后自动移除该原因。号池 `health=rt_missing_or_invalid` 按 RT 实际状态筛选，包含从未提供过 RT 的账号；`health=rt_retry` 可查看刷新未确认的账号。网络故障、限流等不视为撤销。紧凑列表仅返回 `has_refresh_token` 和可选的 `refresh_token_issue`（`missing` / `invalid` / `retry`），不返回 RT 原文。
- 仅当记录和令牌都没有提供邮箱时，先创建隔离记录，后台查询账号资料识别邮箱，识别前不参与调度。相同来源、相同内容的重试复用原记录（忽略上传文件名）。识别出邮箱后清除临时标记，按邮箱合并，保留目标账号的 ID、调用统计及额度窗口；导入收尾仅清理本次成功且未被后续修复更新的记录。
- 在号池选择「未识别邮箱」，可按卡片或列表中的 ID 单独删除历史记录。管理员接口为 `DELETE /api/accounts/unidentified/{id}`。已识别邮箱、记录已删除或正在占用生图槽时返回 HTTP 409，刷新列表后再核对。其他账号仍使用邮箱管理。
- `GET /api/accounts/refresh/progress/{progress_id}` 仅能查询运行中的导入，返回完整失败计数及前 100 条失败摘要。导入成功或失败后，立即删除内存和 `app_import_progress` 中的进度，查询返回 HTTP 404。需要最终统计时使用同步或流式响应。手动刷新账号的结果仍可查询 10 分钟。
- 运行中每 5 秒或每处理 100 条更新一次临时进度。更新失败会再试两次，仍失败则停止处理并清理进度，已入库的账号需另行核对。服务启动和运行期间清理旧版已结束的记录和超过 1 分钟未更新的任务；任务中断后，迟到的成功和失败结果都不能写回账号。
- 每个服务实例的导入和手动刷新共用 64 个运行名额，任务结束即释放。新版首次启动时自动删除旧的导入历史表 `app_import_jobs` 和失败明细表 `app_import_failures`，不影响已入库账号。
- 全量和选中刷新在排队时记录账号 ID 与邮箱。执行前再次核对，避免刷新同邮箱新建的账号。
- 账号接口拒绝当前授权，且 OAuth 续期明确返回 HTTP 400 或 401 `invalid_client` 时，账号转为「异常」，额度清零，刷新失败原因显示「OAuth 客户端认证失败（invalid_client）」。仅预刷新失败但当前授权仍可用时继续正常核验；超时、429 和服务端暂时不可用不会因此将账号转为异常。

## 额度和资料刷新

- 后台默认每 5 分钟巡检，每页 100 条。优先核对未检查、恢复到期、缺少额度及失败重试的账号。稳定正余额每 6 小时检查一次，未知额度从 5 分钟递增退避至 1 小时，零额度有未来重置时间时等待到期。RT 满 72 小时按最久未换发排序，每轮合计最多 3 个；AT 临期续期独立处理。
- 定时扫描只读取判断刷新时机、发起请求和校验并发变动所需的字段。到期后只调用 `/backend-api/conversation/init` 核对额度，必要时单独续期授权。额度刷新保留邮箱、账号类型、默认模型与优惠信息。
- 手动刷新、未识别邮箱的导入和账号修复继续读取用户资料、图片额度与套餐。若手动刷新或生图结算已改变账号状态、额度或使用次数，较早发起的额度检查结果会被丢弃。
- 导入和账号刷新遇到授权错误时，导入结果和号池的「刷新失败」会标明失败环节（账号资料、图片额度、套餐或令牌刷新）、HTTP 状态码和已识别的错误码。诊断信息不保存响应正文、请求参数或令牌。

## 账号时间

账号卡片显示 `created_at`、`updated_at` 和 `restore_at`，按浏览器本地时区展示；创建时间可按单日或日期范围筛选，结束日期包含当天全部时间。

`updated_at` 随账号状态、凭据、额度、调用统计等实际变更写入；保存相同内容、调整列表顺序和释放并发槽不会改变它。领取生图槽时会同时记录最近使用和更新时间。导入新账号可保留提供的更新时间，未提供时记录本次保存时间；已有账号的更新使用本地实际写入时间。启动自动为旧表补充该列；历史记录没有可靠更新时间时保持空值并显示 `—`，不会用升级时间填充。

## 生图并发

- `image_account_concurrency` 控制每个上游身份的并发，默认 3。启动时自动回填 `app_account_records.image_identity`，依次使用令牌中的 `chatgpt_account_id`、账号 ID、用户 ID、规范化邮箱或凭据摘要确定分组。数据库存储派生摘要。Web 与 Codex 记录可以共享同一身份，管理记录仍按邮箱独立保存。
- 同一身份在 `active` 和 `limited` 记录中取最小已知余额，最多同时分配 `min(并发上限, 剩余额度)` 个任务。全部未知时只按并发上限分配。每个在途任务预留 1 次，成功时扣减，失败或取消时释放。列表、概览及健康统计中的余额和可用并发按身份去重，账号总数及状态仍按记录统计。
- 选号与健康统计一起排除已知过期的访问令牌。启动时分批回填 `app_account_records.access_expires_unix`，新增或修改凭据时同步更新；优先读取令牌的 `exp`，缺失则解析 `expires_at`，未知保留为 0。令牌到期不会修改账号状态，更新凭据后按新期限判断。
- 在符合状态、套餐、来源和并发要求的账号中，优先按上游身份轮询已知正额度的候选，额度未知的作为候补。两档各有独立游标。首次优先选登录凭据，随后从上次选中的 `image_identity` 之后继续查找，到末尾后回绕。同一身份有多条凭据时优先使用非 signup 凭据。已确认零额度的账号需先刷新恢复。
- 调度使用专用索引和精简字段，跳过密码、邮箱配置和完整额度记录。没有空位时用 `EXISTS` 判断是否仍有符合条件的候选。
- 在同一事务里锁定候选账号、增加 `image_inflight` 并写入独立租约。PostgreSQL 使用 `FOR UPDATE SKIP LOCKED` 并在取得身份事务锁后复核容量，SQLite 使用立即写事务。`app_image_account_leases.admitted` 标识是否已放行，升级前的有效租约及关闭预检时的新租约均按已放行处理。
- 无符合条件的账号时返回额度或账号错误。并发已满时按 Web 文生图、Web 上传及 Codex 套餐分别排队，同队按先进先出分配。代理出口按代理组排队。首次申请出口需要等待时，先释放账号租约；拿到出口后立即复核原账号，账号已忙、身份或绑定变化时归还出口再选号。请求取消或超时后自动出队。多实例共享数据库租约，各自维护排队顺序和轮询游标。
- `image_batch_concurrency` 默认 3（范围 1–4），限制单次请求同时生成的张数。每张图单独申请身份槽位，按原序交付结果，填 1 可串行执行。
- `image_result_timeout_secs` 默认 300 秒（范围 1–86400），每张图从申请账号到下载成图共用一个截止时间，包括排队、预检、上传、换号、SSE、轮询、原结果恢复。`image_queue_timeout_secs` 默认 0（范围 0–86400），正数额外限制该张图累计等待账号及代理的时间。Web SSE 单次 HTTP 请求限时 300 秒。上传与流结束后的轮询分别受 `image_upload_timeout_secs` 和 `image_poll_timeout_secs` 限制，默认各 300 秒，均不超过剩余总时间。最早到达的时限生效，取消会提前结束等待。
- `image_account_retries` 是生图自动重试开关，正数开启（默认 2），0 关闭。每次生图请求只读取一次开关。关闭时每张图最多检查一个候选，失败不换号、不切换出口，也不重试参考图 DNS、首页、上传 PUT、上传确认或会话准备。首次远程预检由 `image_account_remote_preflight` 单独控制。已提交任务的原结果查询和下载恢复仍可执行。
- `image_candidate_limit` 默认 20（范围 1–100），每轮计入首个候选。开启自动重试后，账号预检失败时可继续在该轮内选号。正式换号重试会开启新一轮，但仍排除这张图已试过的身份。升级时若未配置新字段，显式配置过的 `image_preflight_retries` 按原值加 1 换算；旧配置仅指定 `image_account_retries: 0` 时保留只检查一个候选的行为。
- 开启自动重试后，只有确认可安全重试的错误才允许换号。明确拒绝访问或无法分类的错误直接停止。已确认未调用工具的空回复和纯生图参数各最多换号重试 3 次。连接超时最多重试 1 次，上传限流 4 次，TLS、初始化、会话准备、授权失效、生图限流、上游暂不可用各 2 次。每张图按错误类型独立累计，交替报错不会清零。提交状态不明、已提交等待结果、已生成但下载失败时不换号重发，优先恢复原会话或原文件。
- 每个服务实例的 Web 生图首页全局只缓存一份公开资源，只保存校验过的脚本地址和构建标识，脚本地址合计不超过 64 KiB。从成功解析时起最多复用 10 分钟，命中不延长有效期。上游 `max-age`、`s-maxage` 指定更短有效期时，扣除响应已有年龄后提前过期；两者均未指定时检查 `Expires`。不同账号和令牌的并发请求可等待同一次刷新，各自使用独立的取消信号；刷新者取消后，其余请求可以接手。不会共享 Cookie、令牌、会话或原始 HTML。失败响应、未取得脚本、读取不完整、私有、禁止缓存或按 Cookie、Authorization、设备、会话或账号 ID 区分的响应、带查询参数或不可信来源的脚本都不进入缓存。
- Web 生图初始化的 `GET /` 与同站 API 共用认证头，按当前账号设置 `Authorization`、设备和会话 ID，账号记录中有 `account_id` 时也一并发送。首页保留网页导航请求头；文本首页、签名上传和第三方资源下载不继承这组认证头。首页 401、403 不作为账号失效依据，收到后立即停止首页请求，不因该响应换号或提交生图。403 即使返回 HTML 或带 `Retry-After` 也不重试；响应内容仅用于区分普通拒绝、明确拦截和认证失败。开启自动重试后，503 等临时故障可重试首页 GET，含首次最多 3 次。正式提交不使用该重试规则。
- 无论是否开启重试，首页、预检、会话校验、申请上传地址、确认上传、准备会话或正式提交收到 HTML 403 或明确拒绝访问时，停止本次请求所有未提交的图片，包括排队和准备中的任务。已提交的图片继续获取原结果，其他请求独立处理。管理日志用 `image_failure_step` 记录步骤，`image_access_blocked` 表示明确拦截，`image_access_denied` 表示明确拒绝权限或其他非 HTML 首页 403。原因不明的 HTML 403 归入通用 `upstream_error`，失败明细保留 HTTP 403 和步骤，不保存页面正文。结构化的账号认证、上传限流、对象存储 PUT 及下载错误按各自规则处理。
- 这两类实际拒绝都会取消尚未完成的并行预检，保留已同步的额度。被联动取消的图片不记失败。只给实际收到拒绝的账号记一次 `fail` 和 `window_fail`，更新最后使用时间和脱敏错误，归还并发槽位，不扣减额度、不改变账号状态或 `consecutive_failures`。普通 HTML 403 直接失败，不触发出口冷却。仅明确拦截会使当前代理出口在本服务实例冷却 60 秒，直连除外。冷却期间再次分到该出口或等待同一首页请求的同出口调用记录 `image_access_cooldown`，不另记账号失败，也不延长冷却。生图接口统一返回 HTTP 502、`upstream_error` 和「图片生成失败，请稍后重试」。
- `image_timing` 中的 `bootstrap_requests` 是实际首页 GET 次数（含重试），`bootstrap_cache_hits` 包含直接命中和等待后命中，`bootstrap_shared_waits` 是加入刷新等待的次数。`bootstrap_retries` 记录原步骤重试次数。`bootstrap_shared_wait_ms`、`bootstrap_backoff_ms` 分别为共享等待和重试等待时间，均包含在 `bootstrap_ms` 内，不重复累计。
- 开启自动重试后，确认同一文件上传、准备同一轮会话时，对 HTTP 502/503/504 和临时连接故障在原步骤最多重试 2 次，共用原截止时间。退避约 250/500 毫秒并附加少量随机延迟；若 `Retry-After` 超过 3 秒或时间不足则停止。此处用尽重试后不会再触发整轮换号。申请上传地址和正式提交生图不使用此重试。
- 管理日志 `image_attempt_failures` 按失败出现的顺序记录图序号、选号轮次、本地账号 ID、失败环节、提交状态与脱敏原因，最多 128 条并保留最后一次。`image_timing.submission_attempts` 统计正式提交尝试，`setup_retries` 和 `setup_backoff_ms` 统计确认上传和准备会话时原步骤重试次数与累计等待，后者已包含在对应阶段内。
- 普通文字、空回复和纯参数计入对应账号的失败次数，不扣账号余额、不改变状态、不增加连续失败次数。明确内容拒绝仅记录诊断。换号后重新上传该身份的参考图，同一请求内可复用 WebP 编码。
- 本实例按是否需要 Codex、指定套餐和是否需要 Web 上传缓存无候选结果，最长 1 秒，最多 32 组。并发已满、带本次排除名单或数据库出错时不写缓存。账号更新和任务结算会使本地缓存失效。
- `image_account_remote_preflight` 默认 `true`。关闭后只跳过生图前的三项远程检查，保留本地并发和余额检查、后台刷新。开启时，取得账号和代理出口后，并行请求 `GET /backend-api/me`、`POST /backend-api/conversation/init` 和 `GET /backend-api/accounts/check/v4-2023-04-27`，预检总时限 10 秒。前两项必须成功，开启自动重试时，预检自身超时可在 `image_candidate_limit` 范围内继续选号。客户端取消、请求自身到期或已提交的生图超时不会触发这条重试规则。
- 仅在同一请求内，连续 3 个不同上游身份的预检均明确返回 `invalid_client`，且 `client_id` 和 HTTP 状态（400 或 401）相同时，按疑似客户端故障停止换号。未记录 `client_id` 的账号归入同一个未知组。预检成功、普通令牌失效、身份验证、封禁或其他错误均会打断连续记录。按预检完成顺序判断，不取消正在执行的生图，也不影响其他请求。
- 套餐查询 `/accounts/check` 最多等 3 秒。仅此接口超时、网络故障、响应无法解析或返回 404、408、5xx 时，其他两项通过即可继续。明确的认证拒绝、封禁和限流仍生效。授权失效、`invalid_client` 和需要身份验证的账号保留为 `abnormal`，明确停用的账号保留为 `banned`。明确拒绝授权或确认零额度时取消其余请求，当前账号不会上传参考图或提交生图。
- Web 路径在预检开始时即加载当前账号的首页、在本机转换首批参考图。身份、额度通过且首页就绪后，并行校验会话和申请上传地址。套餐结果未定时只发送申请地址所需的自动文件名、大小和尺寸等元数据。明确拒绝时取消准备工作，不发送图片内容或提示词。预检放行后才执行 PUT；等待放行不占用单张图的上传时限。同一生图子任务串行执行各参考图的申请、PUT 和确认，下一张可提前转码；上传失败后不再申请后续参考图。会话校验和上传任一失败都会取消另一项，不提交对话。Codex 路径仍在预检后启动。
- 预检明确返回 `image_gen.remaining` 时，同步同一身份可用记录的余额、确认时间和重置时间。确认零余额时记录 0 并暂停分配，不新增 `limited` 状态，不计生图失败，也不重复请求额度接口。没有明确数值、预检期间已有更新时保留现有余额。事务中按 ID 顺序锁定同一身份的记录，再复核会话、有效租约和已放行数。例如 3 个任务已领槽，预检发现只剩 1 次，则最多放行 1 个；被拦下的任务不增加账号失败次数。
- 文件申请和上传确认接口的上传限流只设置 `image_upload_cooldown_until_ms`，不影响文生图或无需 Web 上传的请求。恢复时间优先采用 `Retry-After`，没有有效提示时默认 5 分钟。对象存储 PUT 错误不触发账号限流。对外上传限流为 HTTP 429、`image_upload_rate_limited`；生图限流沿用账号的 `limited` 状态。
- 结果等待和结果轮询超时后，同一身份按连续超时次数冷却，每次增加 15 分钟，最多 120 分钟。预检、上传、下载和排队超时不增加次数。成功结算清除超时计数及对应冷却，保留上传冷却。`image_success_cooldown_secs` 为成功后暂停分配新任务的秒数，范围 0–86400，默认 0。新设置对后续成功结算生效，已有冷却按原截止时间结束。
- `/api/accounts/health` 返回当前实例 `queued`，包含等待账号 `account_queued`、等待出口 `proxy_queued` 和后台待执行 `task_queued`。`free_slots` 表示普通生图可用的账号并发数，`used_slots` 为数据库中有效租约数。`proxy_queue_yields` 记录首次等待出口时归还账号槽位的次数。
- 调用日志 `image_timing.account_queue_ms` 和 `proxy_queue_ms` 分别记录两段耗时，`queue_ms` 保留为两者之和。
- `account_preflight_ms` 记录预检总耗时。`preflight_me_ms`、`preflight_init_ms`、`preflight_check_ms` 分别记录三个接口的累计耗时；`preflight_plan_tail_ms` 记录身份和额度检查结束后仍在等待套餐的时间，其中一部分可与会话校验和申请地址重叠。以上明细不重复计入总耗时。`preflight_retries` 统计每张图首次之后的预检次数，`account_switches` 统计实际换号次数，`preflight_timeouts` 和 `preflight_check_skipped` 分别记录必要预检超时和套餐查询降级次数。
- `image_candidates_checked` 统计累计检查的候选数；`preflight_switches`、`generation_switches` 分别统计因预检失败和生图失败而实际换号的次数。`retry_*`、`retry_exhausted_*` 记录各类正式重试和上限耗尽次数。`preflight_failures` 统计失败的预检轮次。同一请求的相同参考图只编码一次，跨换号、多张输出复用编码结果，不复用上传地址或文件 ID；请求结束时取消并等待剩余编码退出。
- `preflight_disabled`、`preflight_quota_synced`、`preflight_quota_stale`、`preflight_local_denials` 分别统计跳过预检、同步余额、忽略过期结果和本地放行检查被拒的次数。`image_upload_limited`、`image_timeout_cooldowns`、`image_no_candidate_cache_hits` 分别统计上传限流、结果超时冷却和无候选缓存命中。
- 内部 `image_pool_error`：`image_preflight_failed`（预检不可重试）、`image_account_unavailable`（没有符合条件的候选）、`image_retry_exhausted`（候选或分类重试次数耗尽）、`image_preflight_auth_repeated`（连续相同客户端认证错误）。`image_failure_stage` 区分调度阶段 `selection`、`preflight`、`generation` 及上游执行阶段 `before_submit`、`submitted`、`download`。预检有明确响应时记录原因、HTTP 状态和接口路径，不写响应正文。单张图总时限耗尽使用 `image_result_timeout`。
- 释放以租约 ID 和账号 ID 定位，不受令牌轮换影响；重复释放无副作用。槽的租约有效期为 3 分钟，执行期间每分钟续期。租约失效或持续无法续期时取消执行，过期槽在后续领取时回收。其他数据库连接启动不会清空现有槽。
- 生图成功后，服务在同一事务内核对租约，按账号当前值更新成功次数、额度和限流状态，并释放并发槽。相同租约只结算一次。写入失败会回滚整个事务，最多尝试 3 次。持续失败时记录日志，已生成的图片仍然返回，未释放的槽由租约过期机制回收。
- 同一轮返回多个不同的候选 ID 时，仍按一张结算，提交事务后异步核对实际余额。核对只查询额度，不重复生图。若余额比刚结算的已知值高，暂时保留本地值，交给定时巡检确认。其他任务仍占用该账号、已有新快照或状态发生变化时跳过过时结果。`quota_rechecks_queued` 表示核对已入队，`quota_rechecks_deferred` 表示队列已满，改由巡检核对。
- 失败或取消只释放槽，失败状态另行记录。普通账号保存不能覆盖 `image_inflight`。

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

## 参考图上传与成图保存前压缩

「设置 → 生图对象存储」提供两个独立开关。保存后对后续保存和上传生效，已有文件不会自动重新处理。

| 开关 | 配置项 | 开启后的行为 |
| --- | --- | --- |
| 参考图上传前压缩 | `image_storage.compress_reference_before_upload` | 单张静态 JPEG、PNG 的长边超过 2048 px 或文件超过 3 MiB 时，上传到 ChatGPT Web 前尝试转为 WebP（质量 85，原分辨率）。两项均未超过时直接上传原图。所有保存模式均可使用。 |
| 成图保存前压缩 | `image_storage.compress_generated_before_upload` | 仅本机模式在后台压缩 PNG。远端模式在上传 R2 或 WebDAV 前压缩，包括直传、双存后台同步和手动同步历史图片。 |

两项都只在文件变小时使用压缩结果。关闭任一项，该阶段即使用原图。即使未启用对象存储，两个开关也可独立设置。开启成图压缩时，缺少 `pngquant`、输出损坏、尺寸变化或文件未变小都不会将原 PNG 上传到远端。非 PNG 成图不走这一步。

参考图转码按文件内容的 SHA-256 合并进程内正在进行的相同工作，完成即移除。各请求独立计时和取消，共享范围仅限编码结果，不共享上传地址、账号或文件 ID。

- 仅本机：开启压缩的 PNG 写入原图、索引和持久化任务后即可返回。后台压缩成功后在同目录原子替换文件，更新索引大小，地址不变。接口中的 Base64 是原图，之后下载的字节可能不同。压缩失败时保留原图。
- 仅 R2 或仅 WebDAV：Web 候选图完整解码后即可预压缩。确认候选归属并结束读流后，先释放账号和代理，再等剩余压缩工作。确认成图与压缩都成功后才上传；配置了公开前缀时，上传成功后返回远端直链。未走预下载时在保存阶段压缩。压缩失败按保存失败处理。
- 双存：本机始终保留原图。后台任务按入队时的压缩开关处理远端副本，失败时退避重试。手动同步历史图片按当次设置处理，不能压缩的 PNG 计入 `failed`。

两个新配置项各自优先于旧的 `image_storage.compress_before_upload`。缺少某项时沿用旧值，旧值也缺失时默认开启。下次保存设置时只写入两个新字段。

## 生图请求与文件名

生图、编辑和后台图片任务的请求 ID 由服务器生成。聊天和 Responses 接口在识别出生图请求后也使用同一规则。`X-Request-Id`、`X-Oneapi-Request-Id` 和调用日志的 `request_id` 一致。`client_task_id` 仍用于任务去重，不参与文件命名。

新调用日志直接以 `request_id` 作为 `app_logs.id` 和计时键。同一请求内的多图、换号和重试共用一条调用日志，参考图下载失败也使用响应头中的请求 ID。已有日志按原记录 ID 恢复、删除，日志详情不再返回 `call_id`。

| 字段 | 示例 |
| --- | --- |
| `request_id` | `202612181423193357cd6f90e667c8f5cdd072ef` |
| `image_id` | `task_202612181423193357cd6f90e667c8f5cdd072ef-1` |
| `rel` | `task_202612181423193357cd6f90e667c8f5cdd072ef-1.png` |
| `r2_key` | `images/task_202612181423193357cd6f90e667c8f5cdd072ef-1.png` |

`request_id` 由服务器收到请求时的本地时间（14 位）和 26 位随机小写十六进制字符组成。`task_` 是图片 ID 和文件名的前缀，不属于请求 ID。多图按原请求位置从 1 编号，部分失败时保留空缺；扩展名按文件内容确定。本机和 WebDAV 直接使用 `rel`，R2 在前面加上配置的对象前缀（默认 `images`）。后台同步和重试复用同一文件名。

启动时为 `app_image_index` 增加 `request_id` 普通索引和 `image_id` 唯一索引，均只索引非空值。`rel` 仍是路径主键。历史图片保留原路径、对象键和链接，缺少可核实关联的旧记录两项 ID 留空。可通过 `GET /api/images?request_id=...` 查询一次请求的所有可见成图，`GET /api/me/images?request_id=...` 仅返回本人作品。

## 图片归属和提示词

管理员在「日志管理」切换列表视图和图片视图。列表按请求分页，图片按文件分页，可输入请求 ID 或文件名查找。日志详情可进入关联图片，图片卡片在调用日志仍存在时可跳回对应日志。

- `app_logs` 的调用记录在 `payload.detail.request_text` 中保存生图请求的完整原始提示词，多图共用一份。日志列表和搜索索引仅使用前 500 个字符。`GET /api/logs` 的 `detail.urls` 根据当前页请求和图片存储位置批量生成，不写回数据库。
- `app_image_index` 每张图片一行，记录 `owner_id`、`is_edit`、`created_at`、路径和存储位置。同步请求保存图片时一并写入归属；异步任务在成功或部分成功结算时确认归属。个人作品、删除权限和画廊发布均读取索引。图生图作品发布时不公开编辑提示词。
- `GET /api/images` 和 `GET /api/me/images` 仅在非空 `request_id` 和生成者都一致时返回对应 `prompt`，并标记 `has_log=true`。手动删除调用日志后，图片和归属保留，`prompt` 为空、`has_log=false`。删除图片会清理相应文件、对象、标签、同步任务和索引，保留调用日志。

新版首次启动删除 `app_image_metadata`，不导入旧归属、编辑标记或提示词。原图片文件和存储索引保留，旧图按未归属处理，不再出现在原用户的「我的作品」中。已有画廊条目和旧归档保持独立。

### 自动清理

「设置 → 日志 → 日志保留天数」是唯一的保留期限配置（`log_retention_days`，范围 0–36500）。`0` 表示永久保留。正整数 N 表示保留最近 N 个自然日，包含今天。服务启动后及每小时按服务器时区计算同一个截止日，分批清理截止日之前的日志和已结束的图片任务，并按文件修改时间清理本地图片。进行中的请求和任务、待同步图片会跳过。

公共画廊和「我的作品」适用同一期限。只有本地副本时，文件过期后同步删除索引、标签和画廊条目。已有 R2 或 WebDAV 副本时，只清理本地文件，保留索引和发布记录；关联日志过期后，作品不再返回该日志的提示词。

## 双存模式的后台同步

`both` 和 `r2_both` 先把原图写到 `data/images/`，再用同一个事务写入 `app_image_index` 和 `app_image_sync_jobs`。接口返回本机 `/images/` 地址，部署时需要让调用方能访问该路径。`base_url` 为空时使用请求 Host 和协议，反向代理可通过 `X-Forwarded-Proto` 指定协议。仅 WebDAV 或仅 R2 模式仍在上传完成后返回。

每个进程最多同时同步两张图。后台从本机读取原图，按「成图保存前压缩」设置处理 PNG，上传完成后更新索引并删除任务。失败后从 15 秒开始退避，最长间隔一小时。正常退出会释放被中断的任务，异常退出后未完成的租约最多保留 3 分钟。可以通过 `app_image_sync_jobs` 中的 `attempts` 和 `next_at` 检查尝试次数及下次可领取时间，时间单位为 Unix 秒。

任务保存目标摘要和压缩选择，不保存密钥。旧版无压缩标记的任务按当前设置执行。修改存储桶或目录会暂停旧目标的任务，恢复原配置后续传。仅本机压缩任务使用独立的 `local-png` 标记，即使切换模式也只处理本机文件。清理本地副本和手动同步会跳过队列中的图片，主动删除图片会移除对应任务。迁移数据库时需同时迁移 `data/images/`，多实例部署需共享该目录。


## 数据库升级和监控

启动时按顺序执行 `app_migrations` 记录的迁移。每个新步骤在同一事务中提交结构、数据和标记，PostgreSQL 使用事务级 advisory lock 串行执行。已成功的步骤允许重启跳过。升级时需挂载原有 `data/images/`，首次建立图片目录索引会扫描一次本地旧图，保留已有 WebDAV 和 R2 对象信息。后续请求从索引分页，文件由服务正常写入、同步和清理。

| 迁移标记 | 数据变化 |
| --- | --- |
| `auth_key_columns_v1` | 按用户存储密钥哈希、状态、额度、用量和重置周期。非空哈希唯一，冲突时回滚该步骤并报告用户 ID。原有管理员主密钥仍由环境变量提供。 |
| `chat_conversations_v1` | 每条会话独立保存，按归属和更新时间索引。服务端保存账号 ID，接口不输出上游令牌。无归属的历史会话归管理员管理。 |
| `image_catalog_v1` | 补录本地图片并迁移 `app_image_tags`。缺失本地文件且没有远端副本时，`listed=false`，不参加列表和计数。保留元数据和待同步任务，服务重新写入或同步成功后恢复显示。 |
| `gallery_rows_v1` | 迁移到 `app_gallery`，按创建时间与 ID 排序，支持游标翻页。 |
| `log_metrics_v1` | 分批回填 `request_id`、`duration_ms`、`error_code`，请求 ID 和错误码支持精确匹配。 |
| `image_task_results_v1` | 按用户、任务和顺序存储结果，任务与结果同事务更新，删除任务时级联删除。 |
| `legacy_archive_v1` | 确认前置版本后，将旧 `app_accounts` 和已迁移的六类文档逐行核对并转存。 |
| `drop_image_metadata_v1` | 删除原图片元数据表，不回填旧记录。 |

归档包含 `accounts.json`、`auth_keys.json`、`image_tasks.json`、`chat_conversations.json`、`image_tags.json` 和 `gallery.json`。`register.json`、提示词库等仍在使用的文档留在 `app_documents`。归档保留原文，数据库占用空间可能暂时增加。可只读核对数量。

```sql
SELECT source, COUNT(*) AS archived_rows FROM app_legacy_archive GROUP BY source;
SELECT name FROM app_migrations ORDER BY name;
```

需要回退旧程序时，先停止写入，恢复升级前同一时间点的数据库、图片目录和配置，再启动对应版本。归档仅保存旧结构的历史数据，后续新增或修改的数据由新表持有。

### 查询接口

- `GET /api/images` 与 `GET /api/me/images` 接受 `page`、`page_size`、`request_id`、`start_date`、`end_date` 和重复的 `tag`。多个标签取交集，结束日期包含当天。默认每页 30 张，最多 200 张。响应含 `items`、`page`、`page_size`、`total`、`has_more`。管理员端另支持 `owner`、`__admin__` 和 `__unowned__`，传 `paths_only=true` 可获取匹配路径快照。批量删除只提交用户已确认的 `paths`。
- `GET /api/chat/conversations?summary=true` 查询摘要，`GET /api/chat/conversations/{id}` 读取消息。未指定 `summary` 时仍返回完整会话。写入使用 ID 和归属校验，删除只处理已授权的目标记录。
- 聊天页面先保存本地会话，再将 `conversation_local_id` 传给 `/api/chat/stream`。流结束后只给当前用户的已有记录写入上游关联。响应不包含账号 ID 和令牌，已删除的会话不会因关联操作重新创建。
- `GET /api/gallery/feed` 默认每页 20 条，最多 100 条。下一页传入上次返回的 `next_cursor`。同一发布者重复发布同一图片会返回已有记录，隐藏状态由管理员管理。
- `GET /api/logs?request_id=...` 和 `GET /api/logs?error_code=...` 精确查询，可同时筛选日期、状态和模型。`q` 保留模糊搜索。`ids_only` 与游标分页采用相同条件。

### 连接与耗时

| 环境变量 | 默认值 | 含义 |
| --- | ---: | --- |
| `CHATGPT2API_DB_MAX_OPEN` | 10 | PostgreSQL 最大连接数，1 至 1000 |
| `CHATGPT2API_DB_MAX_IDLE` | 2 | 最大空闲连接数，不超过最大连接数 |
| `CHATGPT2API_DB_LIFETIME_SECONDS` | 3600 | 连接寿命，0 取消限制 |
| `CHATGPT2API_DB_IDLE_SECONDS` | 300 | 空闲寿命，0 取消限制 |
| `CHATGPT2API_DB_SLOW_MS` | 500 | 慢操作记录阈值，0 关闭慢操作日志 |

SQLite 保持单连接、WAL、外键检查和 5 秒繁忙等待。`GET /api/system/status` 仅管理员可用。`performance.db_wait_count` 和 `db_wait_ms` 是当前进程累计等待连接池的次数与时间。`db_waiting_locks` 和 `db_oldest_lock_wait_ms` 是 PostgreSQL 当前数据库的锁等待快照，取不到时 `db_lock_stats_available` 为 `false`。`db_operations`、`db_operation_total_ms`、`db_operation_max_ms`、`slow_db_operations` 统计当前进程存储实例已观测的操作，PostgreSQL 记录语句执行，SQLite 记录主要业务查询。慢操作日志只写操作类型和耗时。
