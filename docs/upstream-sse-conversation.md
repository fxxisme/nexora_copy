# 上游 Conversation SSE 协议说明

Conversation SSE 是上游对话链路的流式返回协议。每条 SSE `data:` 通常是一段 JSON payload，也可能是协议标记或结束标记。客户端需要按顺序消费这些 payload，维护当前会话状态、文本内容、工具调用状态和图片结果指针。

## 基本形态

常见 payload 示例：

```text
"v1"
{"type":"resume_conversation_token",...}
{"p":"","o":"add","v":{...}}
{"v":{...}}
{"p":"/message/content/parts/0","o":"append","v":"..."}
{"type":"server_ste_metadata","metadata":{...}}
[DONE]
```

处理建议：

| payload | 含义 | 处理方式 |
|:--|:--|:--|
| `"v1"` | 协议版本标记 | 可记录，通常不影响业务 |
| `[DONE]` | 当前 SSE 流结束 | 停止继续读取 |
| JSON object | 事件、消息或 patch | 按字段更新会话状态 |
| JSON string | 短文本 patch 或协议标记 | 结合上下文处理 |
| 非 JSON 内容 | 原始内容 | 保留为 raw 事件，避免中断流 |

## 常用字段

| 字段 | 说明 |
|:--|:--|
| `type` | 上游事件类型，如 `resume_conversation_token`、`input_message`、`message_marker`、`title_generation`、`server_ste_metadata` |
| `conversation_id` | 当前会话 ID，可从多个事件中获得 |
| `p` | patch 路径，例如 `/message/content/parts/0` |
| `o` | patch 操作，例如 `add`、`append`、`replace`、`patch` |
| `v` | patch 值，可能是字符串、数组，也可能包含完整 message |
| `c` | 消息序号或游标，常见于 add 类事件 |
| `message.id` | 消息 ID |
| `message.author.role` | 消息角色，常见 `system`、`user`、`assistant`、`tool` |
| `message.content.content_type` | 内容类型，如 `text`、`multimodal_text`、`model_editable_context` |
| `message.content.parts` | 内容片段，可能包含文本、图片指针或多模态对象 |
| `message.status` | 消息状态，如 `in_progress`、`finished_successfully` |
| `message.end_turn` | 是否结束当前轮次 |
| `metadata.tool_invoked` | 本轮是否调用工具 |
| `metadata.turn_use_case` | 本轮用途，如 `text`、`multimodal` |
| `metadata.async_task_type` | 异步工具任务类型，图片生成通常为 `image_gen` |

## 会话启动事件

上游通常会先返回恢复令牌或会话令牌：

```json
{
  "type": "resume_conversation_token",
  "kind": "topic",
  "token": "...",
  "conversation_id": "..."
}
```

这个事件主要用于标识会话和恢复上下文。业务层通常只需要保存 `conversation_id`，`token` 不应该暴露给下游用户。

## 消息 add 场景

完整消息可能通过 `add` 或带 `v.message` 的事件出现：

```json
{
  "p": "",
  "o": "add",
  "v": {
    "message": {
      "author": {"role": "assistant"},
      "content": {"content_type": "text", "parts": [""]},
      "status": "in_progress"
    },
    "conversation_id": "..."
  },
  "c": 3
}
```

此类事件常用于创建一条新消息。若消息角色为 `assistant`，后续文本通常会通过 patch 继续追加。

## 文本增量场景

文本输出通常由多条 patch 组成：

```json
{"p":"/message/content/parts/0","o":"append","v":"Hello"}
{"v":" world"}
{"p":"","o":"patch","v":[
  {"p":"/message/content/parts/0","o":"append","v":"!"},
  {"p":"/message/status","o":"replace","v":"finished_successfully"},
  {"p":"/message/end_turn","o":"replace","v":true}
]}
```

处理要点：

| 形态 | 含义 |
|:--|:--|
| `p == "/message/content/parts/0"` 且 `o == "append"` | 向当前文本追加内容 |
| `o == "replace"` | 用新值替换目标字段 |
| `o == "patch"` 且 `v` 是数组 | 批量 patch，需要按数组顺序处理 |
| 只有 `v` 且 `v` 是字符串 | 可能是省略路径的文本增量，应结合当前文本流处理 |

## 输入消息场景

用户输入会以 `input_message` 或普通 `user` message 出现。图片编辑请求会包含用户上传的参考图：

```json
{
  "type": "input_message",
  "input_message": {
    "author": {"role": "user"},
    "content": {
      "content_type": "multimodal_text",
      "parts": [
        {"asset_pointer": "file-service://file_input"},
        "编辑提示词"
      ]
    }
  },
  "conversation_id": "..."
}
```

Web 生图的 `prepare` 仅包含会话参数及附件提示，不携带 `partial_query` 或 `messages`。每个子任务仅在正式消息中发送提示词，明确要求调用生图工具并直接返回一张图片。内部指令仅发往上游。请求多张时仍由 `n` 控制子任务数。

Web 图生图在并行预检身份、额度和套餐时，同时加载首页公开资源（每个服务实例全局一份，最长 10 分钟；未命中时用当前账号的认证信息请求，不共享认证头、Cookie 或原始 HTML），并按压缩开关在本机转换首批最多两张参考图。身份和额度通过且首页就绪后，会话校验与申请上传地址并行执行。同一子任务的参考图按输入顺序串行上传：上一张完成申请、PUT 和确认后，下一张才能申请地址。允许提前在本机转码下一张；单张上传失败或请求取消时不再开始后续上传。申请地址仅发送自动文件名、大小、用途和宽高。若套餐随后拒绝，取消准备工作，不发送图片内容或提示词。预检放行后才执行文件 PUT；会话校验和上传任一失败都会取消另一项。即使没有参考图，也要等预检放行且会话校验成功后才准备并提交对话。

对话准备请求用 `attachment_mime_types` 传实际上传的 MIME（去重、排序）。仅有 1～2 个不同的上传 ID 时附带 `prepare_image_upload_ids`，更多图片时省略这个字段，正式消息仍按原顺序带齐所有参考图。`metadata.attachments` 中使用 `mime_type`、`source: "local"`，上游提供时也带上 `library_file_id`。

每张图从申请账号到下载成图共用 `image_result_timeout_secs`，默认 300 秒。预检、上传、换号、SSE、轮询和下载都不会重置截止时间。上游提交结果不确定时不重发请求；断流且已有会话 ID 时，丢弃未经最终确认的候选，只查询原会话。

Web 生图在 SSE 期间不查询会话详情，也没有按时间或静默间隔触发的探测。收到会话 ID 和首个有效的结构化图片指针后，最多启动一次并行取图，只请求该文件或附件的下载地址和图片内容。读流期间保留已收到的用量、工具状态和拒绝信息。SSE 单次 HTTP 请求最多 300 秒，且受剩余总时间限制。调用方取消请求后，同时停止读流和取图。

1. 排除输入图片、占位符、预览与明确标为非生成的资源。除明确的 `image_gen` 消息外，也识别没有任务类型但在 `multimodal_text` 中包含结构化图片指针的工具消息，以及图片内容补丁。普通文本里的 ID 不触发并行下载。
2. 并行取图从启动起限时 10 秒，最多读取 32 MiB，单边不超过 16384 像素，总像素不超过 4096²。完整解码通过后保留原始字节。只有当前会话的唯一有效候选与已校验图片一致、且已确认轮次完成时才提前停止读流。若先收到终态，下载完成时即可唤醒读流，无需等待下一条事件。提前结束时使用已收到的用量，缺少用量时沿用现有估算。其他情况等 `[DONE]` 后复核，复用结果或等待同一次下载完成。会话或候选变更时丢弃旧图，拦截和拒绝优先，GIF 附件优先于静态图。
3. 若流结束前地址或文件尚未发布，结束后重新解析该候选。并行取图超过限制或解码失败时回到常规下载路径；发现过损坏图片的候选重新下载后仍须通过解码。缺少有效 ID、流中断需核实候选、地址短暂重试后仍返回 404 或无下载地址时，按 `image_poll_initial_wait_secs` 等待后查询原会话，默认 `0` 秒。优先采用当前分支的结果；会话尚未同步且没有拦截或额度错误时，可再次解析待发布的候选。不会因此重新提交生图。
4. 首次查询后仍无结果或地址尚未就绪时，按 `image_poll_interval_secs` 继续查询，默认 `4` 秒。查询会话遇到 404、429、5xx 或网络错误会退避并考虑 `Retry-After`。外部签名地址在下载时返回 401、403、404 或 410，按原文件或附件 ID 重新解析一次地址，不会触发重新生图。
5. 从流结束起，解析地址和结果轮询共用 `image_poll_timeout_secs`（默认 300 秒），回退和重试均不重置计时。已取得地址的常规下载受传输层超时和单张图总时限约束。

提前停止读流支持两种终态，状态和轮次标记均可由完整消息或对应消息的补丁提供：

- 带 ID 的成图消息同时给出 `status: "finished_successfully"` 和 `end_turn: true`。
- 带 ID 的成图工具消息已成功，紧随其后的助手文本消息有独立 ID，并且消息或 `metadata` 中的 `parent_id` / `parent_message_id` 明确指向该工具消息。此助手消息也必须成功且 `end_turn: true`。缺少父消息、关联冲突、切换分支或出现其他候选时继续等流结束。

不修改消息的已知辅助事件（如 `message_marker`）可以引用其他消息 ID，它们本身不能确认终态。完整消息事件外层的 `message_id` 与该事件的 `v.message.id` 核对；增量补丁则与当前消息 ID 核对。指向其他消息的补丁、未知事件的 ID 冲突仍会阻止提前交付。

首次出现图片前，非成图消息对内容和元数据的普通更新不影响后续独立的成图消息。绑定候选后，向 `/message/metadata` 追加不涉及图片、任务或消息归属的辅助字段（如用量、引用）不改变终态判定。替换元数据、修改成图片段或变更父消息仍会阻止提前返回。元数据补丁中的拦截或拒绝依然生效；候选被标记为预览或非生成结果时，丢弃预取并在流结束后复核原会话。

每个 Web 生图子任务使用独立会话，只交付一张可用图片。先尝试文件，再尝试会话附件；当前候选失败才尝试下一张。多张请求仍按 `n` 分配子任务。调用日志 `detail.image_timing` 中，`sse_ms` 表示收到响应头至流结束的时间，`poll_ms` 只统计流结束后查询会话及其等待，`resolve_ms` 统计地址解析，`download_ms` 统计下载。

`sse_first_event_ms`、`sse_first_tool_ms`、`sse_first_image_ms` 分别记录从开始读取 SSE 到首条事件、首次工具信号、首个非输入图片指针的时间。图片指针不代表成图已经确认。`sse_after_image_ms` 记录该指针出现至结束读取的时间。未观察到对应信号时不写该项。`sse_events` 不计编码标记 `"v1"` 和 `[DONE]`。

`sse_max_gap_ms` 包括首条事件前和末条事件后的等待，`sse_max_gap_start_ms` 是最长间隔起点相对该流响应头的偏移。`sse_max_read_ms` 是读取 SSE 响应体时单次 `Read` 的最长耗时。注释心跳或分段到达的帧可以让读取返回，却不产生完整事件。两项都很长时，仅凭客户端计时仍不能区分上游计算、网络与代理缓冲。多轮或多图时，最长间隔和最长读取分别取最大值，间隔起点跟随最长间隔，其余耗时按流累计。所有流内明细均不重复计入总耗时。

| 字段 | 含义 |
|:--|:--|
| `sse_direct_hits` | SSE 给出的 ID 直接取图成功的次数，跳过会话查询 |
| `sse_recoveries` / `download_url_refreshes` | 断流后尝试恢复原会话的次数 / 下载地址失效后再次解析的次数 |
| `sse_prefetch_starts` / `sse_prefetch_hits` | 根据 SSE 指针启动并行取图的次数 / 最终复用成功的次数，含等待在途下载后复用 |
| `sse_prefetch_errors` / `sse_prefetch_discarded` | 匹配的候选提前取图失败次数 / 因候选变更、拦截或无法确认等原因丢弃的次数 |
| `sse_prefetch_overlap_ms` | 成功复用的取图工作与 SSE 重叠的时间，含解析、下载和校验，不重复计入总耗时 |
| `sse_after_prefetch_ms` | 成功复用时，从完整解码通过到停止读流的时间，若下载更晚完成则为 0。这是实际等待，并非估算的节省时间 |
| `sse_final_signals` / `sse_early_returns` | 观察到可信成图终态的次数 / 校验通过后提前停止读流的次数；每个流最多各计一次 |
| `sse_final_skip_*` | 已启动并行取图但未提前返回的流，每条只记一个原因。优先记录首次否决条件，如 `multiple_pointers`（多个指针）、`message_changed`（消息切换）、`target_mismatch`（事件指向其他消息）；否则记录结束时缺失的条件，如 `missing_status`、`missing_end_turn` 或 `unbound_pointer`。`stream_ended` 表示已识别终态，但流在提前返回前结束 |
| `sse_asset_finished` / `sse_asset_end_turn` / `sse_assistant_end_after_asset` | 未提前返回时，分别记录是否观察到带图片指针的成图消息报告成功、报告轮次结束、或后续无图片指针的助手消息报告轮次结束。不能仅凭先后顺序确认关联 |
| `sse_linked_assistant_returns` / `sse_sideband_other_id` | 由直接关联的助手消息确认并提前返回的次数（含在 `sse_early_returns` 内）/ 观察到辅助事件引用其他消息 ID 的流数 |
| `sse_target_mismatch_patch` / `sse_target_mismatch_snapshot` / `sse_target_mismatch_event` | 当首个否决原因为 `target_mismatch` 时，区分目标不一致的补丁、完整消息或其他事件，不记录原始消息 ID |
| `sse_before_asset_edits` / `sse_metadata_merges` | 观察到成图前普通消息更新 / 成图后追加辅助元数据的流数，每类每条流最多记一次 |
| `sse_structure_*` / `sse_structure_op_*` | 首次不安全结构变更涉及的字段类别及操作（`add`、`append`、`replace`、`remove`、`other`），不记录原始路径或内容 |
| `sse_assistant_parent_*` | 已成功的成图消息切换至助手消息时，区分父消息匹配（`linked`）、关联缺失（`missing`）、关联冲突（`conflict`）及回复类型不符（`other`）。即使已因其他条件放弃提前返回，也会单独记录 |
| `sse_after_assistant_end_ms` | 成图指针出现后，首次观察到后续助手消息报告轮次结束，至停止读流的时间。即使未确认关联也记录该间隔，不代表实际节省的时间 |
| `sse_final_skip_unlinked_assistant` / `sse_final_skip_assistant_status` / `sse_final_skip_assistant_end` | 无法确认助手消息与成图的关联 / 已关联但助手消息缺少成功状态 / 已关联但助手消息缺少轮次结束标记 |
| `sse_second_image_delta_ms` | 首个候选出现到流中首次同时有两个不同资源 ID 的间隔，单位毫秒。同一 ID 的两种地址不重复计数，0 表示间隔不足 1 毫秒 |
| `sse_prefetch_wait_ms` | 流结束后仍需等待该次并行取图的时间，已完成时为 0，不重复计入总耗时 |
| `sse_resolve_fallbacks` | SSE 已给出 ID，但地址尚未就绪，转为查询原会话的次数 |
| `poll_requests` | 流结束后发出的会话查询请求数，包含重试，不含解析下载地址 |
| `poll_conversation_ms` / `poll_tasks_ms` / `poll_wait_ms` | 查询会话、核对任务列表、等待下次查询（含首次等待及错误退避）的累计时间，均包含在 `poll_ms` 内 |
| `poll_errors` / `poll_invalid_response` / `poll_found` | 会话查询或解码失败、会话响应异常、查到候选成图标识的次数 |
| `poll_async` / `poll_unfinished` / `poll_not_terminal` | 存在异步标记、消息尚未完成、无法确认最终回复的次数。工具信号本身不能证明任务仍在执行 |
| `poll_no_anchor` / `poll_wrong_turn` / `poll_pending_asset` | 无法定位分支、与提交的用户消息不符、存在预览或未确认图片的次数 |
| `poll_task_checks` / `poll_task_present` / `poll_task_errors` / `poll_tasks_incomplete` | 核对任务列表的次数，以及其中有关联任务、查询失败或结果不完整的次数 |
| `poll_confirming` / `poll_final_text` / `poll_final_empty` / `poll_tool_failed` | 等待回复稳定、确认文字回复、确认空回复、确认生图工具明确失败的次数 |
| `candidates` | 最终候选资源 ID 数，文件与附件按 ID 去重。首选可用就会停止下载，因此该数字不代表实际下载或交付的图片数 |

开启参考图压缩后，仅当静态 JPEG、PNG 长边超过 2048 px 或文件超过 3 MiB 时才尝试 WebP 转码，保留原分辨率。`webp_within_limits` 统计两项均未超过而直接使用原图的次数，这些图片不计入 `webp_ms`。`webp_ms` 包含参考图转码总耗时。`webp_queue_ms`、`webp_decode_ms`、`webp_encode_ms` 和 `webp_shared_wait_ms` 分别记录等待转码槽、解码、编码和等待相同参考图的时间，不重复计入阶段合计。`webp_encodes` 统计实际编码尝试，`webp_reused` 统计复用成功的次数。

`web_setup_ms` 记录每次 Web 准备从启动预检到会话校验和上传完成（或失败退出）的实际耗时。它包含首页、转码等并行步骤，排除输入、排队和后续 `prepare_ms`。多次尝试或多张成图按次累计，作为明细展示，不再加到阶段合计中。`preflight_plan_tail_ms` 表示身份和额度检查结束后等待套餐的时间。

`upload_ms` 包含申请上传地址 `upload_allocate_ms`、地址就绪后等待套餐放行 `upload_plan_wait_ms`、传输文件及重试等待 `upload_put_ms`、确认上传 `upload_confirm_ms`。`upload_allocate_overlap_ms` 是申请地址与预检重叠的时间，已经包含在申请耗时内。等待放行不占用 `image_upload_timeout_secs`；放行后只使用扣除申请耗时后的剩余预算，调用方取消或到期仍立即生效。`upload_put_retries` 只统计重新发送文件的次数。多张参考图按各自耗时累计。

关闭生图自动重试（`image_account_retries: 0`）时，文件 PUT 只发送一次。开启时最多尝试 3 次，连续无进展的阈值依次为 5、10、20 秒。连接阶段推进、HTTP 传输层读取到非空请求体数据、完成写入都会更新进展；读取请求体不代表远端已收到这些字节。停滞或可重试错误只重发同一地址的完整文件，退避 300、600 毫秒，并遵守更长的 `Retry-After`。所有尝试共用单张参考图的上传总时限。收到成功状态后，最多再用 1 秒读取 8 KiB 响应体以便复用连接；读取中断不会触发重传。

`upload_put_dns_ms`、`upload_put_tcp_ms`、`upload_put_tls_ms` 分别记录解析、建连、握手，`upload_put_acquire_ms` 记录其余连接等待。`upload_put_write_ms` 是获取连接至写完请求的时间，`upload_put_response_ms` 是写完至收到响应头的时间。`upload_put_drain_ms` 和 `upload_put_backoff_ms` 分别记录读取响应体和退避。复用连接时可能没有 DNS、TCP、TLS 明细。`upload_put_conn_reused` 统计复用现有连接的次数；`upload_put_tls_resumed` 统计新连接成功恢复 TLS 会话的次数，取决于存储端是否支持。`upload_put_stalls` 和 `upload_put_stall_<阶段>` 分别统计总停滞次数和各阶段停滞次数。这些耗时明细均已包含在 `upload_put_ms` 内。

`submit_ms` 从构造正式会话请求算到收到 SSE 响应头（失败时算到返回错误）。支持连接跟踪的传输层会记录准备及获取连接 `submit_connect_ms`、写入请求 `submit_write_ms`、写完后等待响应 `submit_response_ms`，以及复用连接次数 `submit_conn_reused`。缺少对应传输事件时不推算明细。

`download_ms` 的明细是等待下载响应头 `download_headers_ms`、接收图片 `download_body_ms`；重试退避只计入父阶段。上传、提交、下载的明细均不重复计入阶段合计。

仅 WebDAV/R2 开启成图压缩时，预下载完整解码后即可在本地预压缩 PNG。`png_precompress_ms` 是独立阶段，包含 `png_compress_queue_ms` 和 `png_compress_ms`。复用时 `png_sse_overlap_ms` 和 `png_after_sse_ms` 分别表示与读流重叠的部分和停止读流后剩余的处理时间，均为明细。未选用的候选不会上传。选中的图片先压缩再上传一次，上传成功后才返回地址。

`store_ms` 记录保存成图的总耗时。其明细包括未预压缩时的等待压缩槽 `store_compress_queue_ms`、执行 PNG 压缩 `store_compress_ms`、本机写盘 `store_write_ms`、远端直传 `store_remote_ms`和数据库索引 `store_index_ms`。过期清理由后台定时执行，不计入生图耗时。仅本机 PNG 压缩和双存模式的数据库耗时包含后台任务入队，后台处理不计入当前请求。未执行的步骤不记录。

同步生图时，归属和编辑标志随图片索引一起写入，计入 `store_index_ms`；异步任务在结算时确认归属。提示词由同一次请求共用调用日志。`result_ms` 记录结果编码、用量估算等处理。

多个子任务和准备工作可能并行执行。`overlap_ms` 表示阶段相加时重复计算的时间，`other_ms` 包含未分项的处理和毫秒取整差额。计算总耗时时，预检只计 `account_preflight_ms`，预压缩和保存分别计 `png_precompress_ms` 和 `store_ms`，排队只计账号和出口两项。所有阶段耗时之和（含 `other_ms`）减去 `overlap_ms` 等于 `duration_ms`。旧日志仅能对比已记录阶段之和与总耗时，无法按差额反推某个阶段的耗时。

Web 图生图用 `file-service://<file_id>` 提交参考图。上游可能在无角色的增量 patch 和工具消息中以 `file-service://` 或 `sediment://` 回显输入图。判断是否需要轮询前，以及每次轮询后，都要从两类资源中排除本次上传的文件 ID、对应的 `library_file_id` 和占位符 `file_upload`。只有输入图时继续等待成图。图片对象不拼入文本增量。

## 图片工具成功场景

图片生成或图片编辑成功时，上游一般会出现工具消息：

```json
{
  "v": {
    "message": {
      "author": {"role": "tool"},
      "content": {
        "content_type": "multimodal_text",
        "parts": [
          {"asset_pointer": "file-service://file_result"},
          {"asset_pointer": "sediment://file_result"}
        ]
      },
      "metadata": {"async_task_type": "image_gen"}
    }
  },
  "conversation_id": "..."
}
```

典型的工具输出满足以下条件：

| 条件 | 说明 |
|:--|:--|
| `message.author.role == "tool"` | 来源是工具消息 |
| `metadata.async_task_type == "image_gen"` | 工具任务是图片生成 |
| `asset_pointer` 为 `file-service://...` 或 `sediment://...` | 指向可解析图片资源 |

## 图片指针类型

| 指针 | 常见来源 | 说明 |
|:--|:--|:--|
| `file-service://file_xxx` | 提交的参考图、输入回显或图片工具输出 | 排除输入图后可通过文件下载接口解析 |
| `sediment://file_xxx` | 输入回显或图片工具输出 | 排除输入图后可通过会话附件下载接口解析 |
| `file_upload` | 上传过程占位 | 通常不应作为输出 |

`sediment://file_…` 作为一个完整指针解析，不能同时匹配成裸文件 ID。同一 ID 已成功解析时不再重复请求。缺少会话 ID 时，文件形式的指针可走文件下载接口；会话附件重试仍返回 404 时，`file_…` 也会尝试文件接口。

## 策略拒绝场景

当上游拒绝请求时，通常不会产生图片工具消息，而是返回普通 assistant 文本：

```text
I can't assist with that request. If you have another type of modification...
```

常见伴随事件：

```json
{"type":"title_generation","title":"Request Denied","conversation_id":"..."}
```

```json
{
  "type": "server_ste_metadata",
  "metadata": {
    "tool_invoked": false,
    "turn_use_case": "multimodal",
    "did_prompt_contain_image": true
  },
  "conversation_id": "..."
}
```

处理要点：

| 条件 | 行为 |
|:--|:--|
| 只有 assistant 文字 | 明确内容政策拒绝返回 400；其余普通文字返回 502，正文仅在调用日志中保留 |
| `tool_invoked == false` | 说明没有实际工具结果 |
| 没有 `role=tool` 且 `async_task_type=image_gen` 的消息 | 不应收集输出图片 |
| 用户输入消息里有图片指针 | 仍然只视为输入附件 |

## moderation 场景

部分请求可能返回 moderation 事件：

```json
{
  "type": "moderation",
  "moderation_response": {
    "blocked": true
  },
  "conversation_id": "..."
}
```

若 `blocked == true`，本轮按内容拒绝处理。对外仅返回通用提示，assistant 文本保留在管理日志中。

## marker 和 title 事件

上游会返回一些辅助事件：

```json
{"type":"message_marker","marker":"user_visible_token","event":"first"}
{"type":"message_marker","marker":"last_token","event":"last"}
{"type":"title_generation","title":"...","conversation_id":"..."}
```

这些事件通常用于前端展示、标题生成或流式状态标记，不代表实际文本内容或图片结果。

## metadata 事件

`server_ste_metadata` 用于描述本轮调度和工具状态：

```json
{
  "type": "server_ste_metadata",
  "metadata": {
    "tool_invoked": true,
    "turn_use_case": "multimodal",
    "model_slug": "i-mini-m",
    "did_prompt_contain_image": true
  }
}
```

常用判断：

| 字段 | 说明 |
|:--|:--|
| `tool_invoked == true` | 上游认为本轮调用过工具 |
| `tool_invoked == false` | 上游未调用工具，常见于拒绝或纯文本响应 |
| `turn_use_case == "text"` | 按文本响应处理 |
| `turn_use_case == "multimodal"` | 多模态请求，不代表一定有图片输出 |
| `did_prompt_contain_image == true` | 输入包含图片，不代表输出包含图片 |

## 结束后的结果判断

SSE 结束后可按以下顺序判断结果：

1. 明确拦截或拒绝时停止处理。优先处理当前轮次的 GIF 附件；静态成图先核对并行取图的候选，匹配则复用，否则按最终指针取图。
2. 收到 `[DONE]`、`tool_invoked=false` 且无输出指针时，先核对整条流的工具与任务信号。如果曾观察到工具调用、`turn_use_case="image gen"` 或任务正在执行，保留原会话并继续查询。流中断或事件损坏时也不触发未调用工具的补试。
3. 即使 `tool_invoked=false`，若回复提示图片仍在生成、渲染或排队，且有会话 ID，则优先查询原会话（`sse_pending_reply`）。确认没有工具、任务和成图信号时，空回复和只包含生图参数的 JSON（非空 `referenced_image_ids` 或尺寸 `size` 和张数 `n`）各最多重试 3 次。最终仍未调用工具返回 502 `image_tool_not_invoked`。普通文字不重试，返回 502 `upstream_image_task_error`。明确政策拒绝返回 400 `content_policy_violation`；频率限制和额度耗尽在日志中分别标为 `rate_limit_exceeded`、`insufficient_quota`，只有后者将账号图片额度清零。
4. 会话详情优先沿 `current_node` 回溯到本轮用户消息。仅有 `messages` 数组时，从末尾回溯到最近的用户消息，校验消息 ID、已提供的父子关系，再按相同的终态规则处理。明确属于其他请求的快照不能交付图片或确认失败；没有足够锚点的列表仍可提取成图，不能证明终态为空。过滤预览、未完成消息及上传的参考图。
5. 没有成图指针时，仅在本轮出现明确工具失败或已停止的助手回复，且没有异步任务、未完成消息或预览等冲突信号时，才核对 `/backend-api/tasks`。任务列表不完整、查询异常或仍有关联任务时重置确认时间，继续查询原会话，不重新提交。
6. 当前分支必须能回溯至本次提交的用户消息。若末条消息或最终助手回复的直接父消息是已完成的图片工具消息，带 `metadata.is_error=true` 和非空错误文本，并且任务列表确认无关联任务，记录 `upstream_image_tool_failed`，不重试、不触发生图超时冷却。仅出现过工具调用不能认定失败。
7. 普通最终文字或空回复，须连续至少两次确认无关联任务，且同一节点、版本和回复保持稳定：最终文字至少 9.5 秒，空回复至少 15 秒。已结束的同分支工具调用不阻止确认最终文字；空回复仍保留工具检查。确认空结果返回 502 `no_image_generated`。
8. 助手明确报告技术故障时记录 `upstream_image_technical_error`。只有 SSE 完整结束、没有冲突和成图指针，且已确认未调用工具（`not_invoked`）或本次请求对应的最终技术故障回复已通过第 7 步核实（`failed_turn`），才允许重试。开启自动重试时每张图最多补试 2 次，计入 `retry_technical`，不占用纯参数、空回复的重试次数。关闭时记录 `technical_retry_disabled`。技术故障及工具报错对外仍为 502 `upstream_image_task_error`，不返回上游原文。

### 生图耗时与首页诊断

- 管理员请求 `GET /api/logs?image_timing_stats=true`，沿用日志筛选条件，按日志序号取最近 1,000 条已结束调用。`scanned` 为读取数，`requests` 为其中记录了生图耗时的请求数，`truncated` 表示还有更早的记录。每个阶段独立取有值的非负样本，保留真实的 0，按升序第 `ceil(p × N)` 项计算 P50/P95。单次调用下多张图和重试按该阶段累计值统计，不要把不同阶段的分位数相加。
- `bootstrap_miss_absent`、`bootstrap_miss_expired`、`bootstrap_miss_unshared` 分别表示没有记录、记录过期、等待共享刷新后仍需独立请求。命中率只计有完整新指标的缓存查询，分母为命中与上述未命中次数之和，排除网络重试。`bootstrap_skip_*` 记录未写入缓存的原因。`bootstrap_ttl_ms` 为写入时有效期，`bootstrap_remaining_ms` 为命中剩余有效期，一次请求观察多次时各取最短值，不属于处理耗时。
- 实际读取首页时，用根元素的 `data-build`、`data-seq` 与客户端版本和构建号比较，记录 `bootstrap_version_match`、`bootstrap_version_mismatch` 或 `bootstrap_version_unknown`；不记录原始页面和属性值，不根据页面改写请求头。
- `poll_mapping`、`poll_messages`、`poll_no_messages` 记录会话响应结构次数，`detail.image_poll_last_state` 表示本次调用最后一次轮询的判断。未确定终态时继续沿用原会话和剩余超时预算。

## 私有区(PUA)标注清洗

上游正文里会嵌入用 U+E200..U+E203 包裹的内部标注，浏览器 UI 渲染成卡片或脚注，但作为 OpenAI 兼容 API 透传时这些字符不可见，留下的就是 `entity[...]`、`citeturn0search0` 这样的乱码。所有清洗集中在 `services/protocol/chatgpt_markup.py`，由 `iter_conversation_payloads` 在中央枢纽调用，chat completions / responses / anthropic / `/api/chat/stream` 各协议统一受益。

| 标注 | 形态 | 处理方式 |
|:--|:--|:--|
| 实体卡片 | `entity["song","爱丫爱丫","BY2歌曲"]` | 解析 JSON 数组，取第二项作为名称替换 |
| 搜索引用 | `citeturn0search2turn0search1` | 配合上游 `content_references` 元数据替换为 `[[N]](url)`；查不到链接则整段丢弃 |
| 孤立 PUA 字符 | 单独的 U+E200..U+E203 | 直接抹去 |

`content_references` 元数据通过递归扫描事件树捕获，无需额外网络请求。常见入口：

```json
{"v":{"message":{"metadata":{"content_references":[
  {"matched_text":"citeturn0search2",
   "items":[{"url":"https://example.com","title":"Example"}]}
]}}}}
```

**流式安全**：`ConversationState` 同时维护 raw `text` 与清洗后的 `clean_text`，每帧 patch 后只清洗"最后一个 `` 之前"的稳定前缀，未闭合的标记保留到下一帧再处理，避免半截标记泄露给客户端。`conversation.delta.delta` 字段恒为 clean 文本的增量。

## 视频引用卡片（前端渲染）

清洗后视频类引用以 `[[N]](https://www.youtube.com/watch?v=...)` 形式落在 markdown 里。OpenAI 兼容协议本身只走文本，**视频卡片是前端渲染层的事**，后端不变。

本项目自带的 web 前端（`web/src/app/chat/page.tsx`）通过 `ReactMarkdown` 的 `components.a` 钩子识别视频链接，命中时把 `<a>` 替换成 `VideoCard` 组件：

- 解析逻辑：`web/src/lib/video.ts` 的 `parseVideoUrl`，认 YouTube（`youtube.com/watch?v=`、`youtu.be/`、`/embed/`、`/shorts/`）和 Bilibili（`bilibili.com/video/BV...`、`/video/av...`、`b23.tv` 短链）。
- 缩略图：YouTube 从 video id 直接拼 `https://img.youtube.com/vi/{id}/hqdefault.jpg`；Bilibili 通过 `/api/video/metadata` 由后端解析封面和标题。
- 播放：点击切换为对应站点的 iframe，内联播放。
- 同消息内同 video id 去重：第一次出现渲染卡片，后续仍以普通链接呈现。
- 非视频链接（普通 URL）正常按 `<a>` 渲染，不受影响。

其它 API 客户端（Cherry Studio、Android Draw 等）拿到的还是原始 `[[N]](url)`，按各自 markdown 能力呈现，与后端解耦。

