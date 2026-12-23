"use client";

import dynamic from "next/dynamic";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { ChartNoAxesColumn, ChevronLeft, ChevronRight, ImageIcon, List, LoaderCircle, RefreshCw, Search, Trash2 } from "lucide-react";
import { toast } from "sonner";

import { DateRangeFilter } from "@/components/date-range-filter";
import { ImageLightbox } from "@/components/image-lightbox";
import { ImageThumbnail } from "@/components/image-thumbnail";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import { Checkbox } from "@/components/ui/checkbox";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { deleteSystemLogs, fetchImageTimingStats, fetchSystemLogIds, fetchSystemLogs, type ImageTimingStats, type SystemLog } from "@/lib/api";
import { useAuthGuard } from "@/lib/use-auth-guard";

const ImageView = dynamic(() => import("./image-view"), {
  loading: () => <div className="flex justify-center py-12"><LoaderCircle className="size-5 animate-spin text-stone-400" /></div>,
});

const LogType = {
  Call: "call",
  Account: "account",
} as const;

const typeLabels: Record<string, string> = {
  [LogType.Call]: "调用日志",
  [LogType.Account]: "账号管理日志",
};

function getTokenName({ detail }: SystemLog) {
  for (const name of [detail?.name, detail?.key_name]) {
    if (typeof name === "string" && name.trim()) return name.trim();
  }
  return detail?.subject_id === "admin" || detail?.subject_id === "__admin__" ? "管理员" : "-";
}

function formatDuration(item: SystemLog) {
  const value = item.detail?.duration_ms;
  return typeof value === "number" ? `${(value / 1000).toFixed(2)} s` : "-";
}

const imageStages = [
  ["input_ms", "读取参考图"], ["account_queue_ms", "等待账号"], ["proxy_queue_ms", "等待代理出口"], ["queue_ms", "等待账号及出口"],
  ["account_preflight_ms", "账号预检"], ["bootstrap_ms", "初始化"],
  ["requirements_ms", "会话校验"], ["webp_ms", "参考图转 WebP"], ["upload_ms", "上传参考图"],
  ["prepare_ms", "准备会话"], ["submit_ms", "提交请求"], ["sse_ms", "等待 SSE"],
  ["poll_ms", "流结束后查询"], ["prefetch_wait_ms", "等待在途预取"], ["resolve_ms", "解析下载地址"], ["download_ms", "下载成图"],
  ["validate_ms", "校验候选图"], ["png_precompress_ms", "成图 PNG 预压缩"], ["store_ms", "保存成图"],
  ["result_ms", "编码及用量估算"],
  ["codex_ms", "Codex 生图"], ["other_ms", "其他处理"],
] as const;

type ImageStageDetail = { label: string; fields: [string, string][] };
const putDetails: ImageStageDetail = {
  label: "PUT 明细",
  fields: [
    ["upload_put_acquire_ms", "其他连接等待"], ["upload_put_dns_ms", "DNS"], ["upload_put_tcp_ms", "TCP"],
    ["upload_put_tls_ms", "TLS"], ["upload_put_write_ms", "发送文件"], ["upload_put_response_ms", "等待响应头"],
    ["upload_put_drain_ms", "读取响应体"], ["upload_put_backoff_ms", "重试等待"],
  ],
};
const sseIntervals: ImageStageDetail = {
  label: "流内等待",
  fields: [
    ["sse_after_image_ms", "指针出现至停止读流"], ["sse_second_image_delta_ms", "首个至第二个候选"],
    ["sse_after_assistant_end_ms", "助手报告结束至停止读流"],
    ["sse_max_gap_ms", "最长无事件间隔"], ["sse_max_gap_start_ms", "间隔起点（距响应头）"], ["sse_max_read_ms", "最长单次读取"],
  ],
};
const sseDownloads: ImageStageDetail = {
  label: "并行取图",
  fields: [["sse_prefetch_overlap_ms", "与 SSE 重叠"], ["sse_after_prefetch_ms", "预下载完成至停止读流"], ["sse_prefetch_wait_ms", "流结束后等待"]],
};

const imageStageDetails: Record<string, ImageStageDetail> = {
  bootstrap_ms: {
    label: "初始化明细",
    fields: [["bootstrap_shared_wait_ms", "等待共享首页刷新"], ["bootstrap_backoff_ms", "首页重试等待"]],
  },
  account_preflight_ms: {
    label: "并行明细",
    fields: [
      ["preflight_me_ms", "/me"], ["preflight_init_ms", "/conversation/init"], ["preflight_check_ms", "/accounts/check"],
      ["preflight_plan_tail_ms", "身份和额度检查后等待套餐"],
    ],
  },
  webp_ms: {
    label: "转码明细",
    fields: [
      ["webp_queue_ms", "等待转码"], ["webp_decode_ms", "解码"], ["webp_encode_ms", "编码"],
      ["webp_shared_wait_ms", "等待相同参考图"],
    ],
  },
  upload_ms: {
    label: "上传明细",
    fields: [
      ["upload_allocate_ms", "申请地址"], ["upload_allocate_overlap_ms", "其中与预检重叠"],
      ["upload_plan_wait_ms", "等待套餐放行"], ["upload_put_ms", "PUT 合计"], ["upload_confirm_ms", "确认上传"],
    ],
  },
  submit_ms: {
    label: "提交明细",
    fields: [["submit_connect_ms", "准备及获取连接"], ["submit_write_ms", "发送请求"], ["submit_response_ms", "等待响应头"]],
  },
  sse_ms: {
    label: "从收到响应头起",
    fields: [
      ["sse_first_event_ms", "首条事件"], ["sse_first_tool_ms", "首次工具信号"], ["sse_first_image_ms", "首个图片指针"],
    ],
  },
  poll_ms: {
    label: "轮询明细",
    fields: [["poll_conversation_ms", "查询会话"], ["poll_tasks_ms", "核对任务列表"], ["poll_wait_ms", "间隔及退避等待"]],
  },
  download_ms: {
    label: "下载明细",
    fields: [["download_headers_ms", "等待响应头"], ["download_body_ms", "接收图片"]],
  },
  png_precompress_ms: {
    label: "预压缩明细",
    fields: [
      ["png_compress_queue_ms", "等待压缩"], ["png_compress_ms", "PNG 压缩"],
      ["png_sse_overlap_ms", "与 SSE 重叠"], ["png_after_sse_ms", "停止读流后剩余"],
    ],
  },
  store_ms: {
    label: "保存明细",
    fields: [
      ["store_compress_queue_ms", "等待压缩"], ["store_compress_ms", "PNG 压缩"],
      ["store_write_ms", "本机写盘"], ["store_remote_ms", "远端上传"],
      ["store_index_ms", "数据库索引"],
    ],
  },
};

const imageRetryLabels = {
  connection_timeout: "连接超时", tls: "TLS", prepare: "会话准备", unavailable: "上游不可用",
  empty_turn: "空回复", tool_parameters: "仅返回生图参数", technical: "上游技术故障",
  upload_limit: "上传限流", bootstrap: "初始化", authorization: "授权失败", rate_limit: "生图限流", other: "其他错误",
};

const sseSkipLabels = {
  user_mismatch: "输入消息不符", conversation_changed: "会话变更", message_changed: "切换到另一条消息",
  unlinked_assistant: "无法确认助手回复与成图的关联", assistant_status: "关联助手消息未确认成功", assistant_end: "关联助手消息未结束轮次",
  target_mismatch: "事件指向其他消息", node_changed: "当前分支变更", structure_changed: "消息结构变更",
  task_changed: "工具任务类型变更", multiple_pointers: "出现多个图片指针", conflict: "流信息冲突或另有附件",
  interrupted: "流中断", stream_ended: "流已先结束", unbound_pointer: "未关联到成图消息",
  missing_id: "成图消息缺少 ID", missing_status: "成图消息未确认成功", missing_end_turn: "成图消息未确认轮次结束",
  mismatch: "候选与下载记录不符",
};

const imageCounters = [
  ["attempts", "上游尝试"], ["submission_attempts", "正式提交尝试"],
  ["bootstrap_requests", "首页实际请求"], ["bootstrap_cache_hits", "首页缓存命中"], ["bootstrap_shared_waits", "等待共享首页刷新"],
  ["bootstrap_miss_absent", "首页无缓存记录"], ["bootstrap_miss_expired", "首页缓存已过期"],
  ["bootstrap_miss_unshared", "共享刷新结果不可复用"], ["bootstrap_cache_disabled", "未启用首页缓存"],
  ["bootstrap_cache_stores", "首页写入缓存"], ["bootstrap_fetch_failed", "首页刷新失败"],
  ["bootstrap_skip_vary", "未缓存：响应随身份变化"], ["bootstrap_skip_private", "未缓存：私有响应"],
  ["bootstrap_skip_no_store", "未缓存：禁止存储"], ["bootstrap_skip_no_cache", "未缓存：要求重新验证"],
  ["bootstrap_skip_stale", "未缓存：有效期已耗尽"], ["bootstrap_skip_invalid_ttl", "未缓存：有效期无效"],
  ["bootstrap_skip_no_scripts", "未缓存：未找到脚本"], ["bootstrap_skip_incomplete", "未缓存：首页不完整或过大"],
  ["bootstrap_skip_resources", "未缓存：资源不可复用"],
  ["bootstrap_version_match", "首页与客户端版本一致"], ["bootstrap_version_mismatch", "首页与客户端版本不一致"],
  ["bootstrap_version_unknown", "首页版本信息不足"],
  ["bootstrap_retries", "首页原地重试"], ["setup_retries", "确认上传或准备会话重试"],
  ["account_switches", "换号合计"], ["preflight_switches", "预检失败换号"], ["generation_switches", "生图失败换号"],
  ["image_candidates_checked", "已检查候选"], ["account_recently_verified", "选中近期验证账号"], ["preflight_retries", "追加预检"], ["preflight_failures", "预检失败"],
  ...Object.entries(imageRetryLabels).map(([key, label]) => [`retry_${key}`, `${label}重试`] as const),
  ["image_account_unavailable", "无可用候选"], ["image_retry_exhausted", "重试次数耗尽"],
  ["image_preflight_auth_repeated", "连续客户端认证异常，已停止换号"],
  ["preflight_disabled", "远程预检已关闭"], ["preflight_quota_synced", "预检额度同步"],
  ["preflight_quota_stale", "忽略过期额度"], ["preflight_local_denials", "预检后额度不足或限流"],
  ["image_upload_limited", "参考图上传限流"],
  ["image_timeout_cooldowns", "生图超时冷却"], ["image_no_candidate_cache_hits", "无候选缓存命中"],
  ["account_preflight_auth_failures", "预检授权失败"], ["preflight_timeouts", "必要预检超时"], ["preflight_check_skipped", "套餐查询降级"],
  ["quota_rechecks_queued", "额度核对已排队"], ["quota_rechecks_deferred", "额度核对转巡检"],
  ["webp_encodes", "WebP 编码"], ["webp_reused", "复用 WebP"], ["webp_within_limits", "参考图未超阈值，使用原图"],
  ["upload_put_retries", "PUT 重试"], ["upload_put_conn_reused", "PUT 复用连接"], ["upload_put_tls_resumed", "PUT 恢复 TLS 会话"],
  ["upload_put_stalls", "PUT 停滞"], ["upload_put_stall_acquire", "获取连接停滞"], ["upload_put_stall_dns", "DNS 停滞"],
  ["upload_put_stall_tcp", "TCP 停滞"], ["upload_put_stall_tls", "TLS 停滞"], ["upload_put_stall_write", "发送停滞"],
  ["upload_put_stall_response", "等待响应停滞"], ["submit_conn_reused", "提交复用连接"], ["sse_events", "SSE 事件"],
  ["sse_direct_hits", "SSE 直取成功"], ["sse_resolve_fallbacks", "地址未就绪转轮询"],
  ["sse_recoveries", "断流后查询原会话"], ["download_url_refreshes", "重新获取成图地址"],
  ["sse_pending_reply", "进度提示后查询原会话"],
  ["proxy_queue_yields", "等待出口时归还账号槽位"],
  ["sse_prefetch_starts", "SSE 并行取图"], ["sse_prefetch_hits", "复用并行下载"],
  ["sse_final_signals", "成图完成信号"], ["sse_early_returns", "确认成图后提前停止读流"],
  ["sse_linked_assistant_returns", "其中由关联助手消息确认"], ["sse_sideband_other_id", "辅助事件引用其他消息"],
  ["sse_target_mismatch_patch", "补丁目标冲突"], ["sse_target_mismatch_snapshot", "完整消息 ID 冲突"],
  ["sse_target_mismatch_event", "其他事件 ID 冲突"],
  ["sse_before_asset_edits", "成图前的普通消息更新"], ["sse_metadata_merges", "追加辅助元数据"],
  ["sse_structure_identity", "消息或作者变更"], ["sse_structure_metadata", "成图相关元数据变更"],
  ["sse_structure_content", "消息内容结构变更"], ["sse_structure_parent", "父消息或接收方变更"],
  ["sse_structure_assistant_part", "助手内容片段变更"], ["sse_structure_asset_part", "成图片段变更"],
  ["sse_structure_op_append", "结构操作：追加"], ["sse_structure_op_add", "结构操作：新增"],
  ["sse_structure_op_replace", "结构操作：替换"], ["sse_structure_op_remove", "结构操作：移除"],
  ["sse_structure_op_other", "结构操作：其他"],
  ["sse_assistant_parent_linked", "助手父消息匹配"], ["sse_assistant_parent_missing", "缺少父消息关联"],
  ["sse_assistant_parent_conflict", "助手父消息不符"], ["sse_assistant_parent_other", "已关联但非普通文本回复"],
  ["sse_asset_finished", "成图消息报告成功"], ["sse_asset_end_turn", "成图消息报告轮次结束"],
  ["sse_assistant_end_after_asset", "后续助手消息报告轮次结束"],
  ...Object.entries(sseSkipLabels).map(([key, label]) => [`sse_final_skip_${key}`, `未提前结束：${label}`] as const),
  ["sse_prefetch_errors", "并行取图失败"], ["sse_prefetch_discarded", "丢弃未确认候选"],
  ["poll_requests", "流结束后查询次数"], ["candidates", "候选资源 ID"],
  ["poll_mapping", "会话节点树"], ["poll_messages", "会话消息列表"], ["poll_no_messages", "会话暂无消息"],
  ["poll_blocked", "会话拒绝生成"], ["poll_quota", "收到额度提示"], ["poll_pending_download", "成图地址待就绪"],
  ["poll_technical", "确认上游技术故障"], ["poll_rate", "收到频率限制提示"],
  ["poll_found", "轮询取得成图标识"], ["poll_errors", "会话查询失败"], ["poll_invalid_response", "会话响应异常"],
  ["poll_async", "存在异步任务标记"], ["poll_unfinished", "消息未完成"], ["poll_not_terminal", "未确认最终回复"],
  ["poll_no_anchor", "无法定位当前分支"], ["poll_wrong_turn", "与本次请求不符"], ["poll_pending_asset", "存在未确认的图片"],
  ["poll_task_checks", "核对异步任务"], ["poll_task_present", "仍有关联任务"], ["poll_task_errors", "任务查询失败"],
  ["poll_tasks_incomplete", "任务列表不完整"], ["poll_confirming", "等待确认回复稳定"], ["poll_tool_failed", "确认生图工具报错"],
  ["poll_final_text", "轮询确认仅有文字"], ["poll_final_empty", "轮询确认空回复"],
  ["no_tool_turns", "未调用生图工具"], ["no_tool_retries", "未调用后补试"],
  // Older records may contain counters from the retired in-stream probes.
  ["probes", "后台查询"],
  ["probe_not_found", "会话暂不可见"], ["probe_no_result", "无标准成图"], ["probe_multiple", "查到多个候选"],
  ["probe_in_progress", "仍在生成"], ["probe_no_output", "未出现结果"], ["probe_filtered", "非标准候选"],
  ["probe_filter_status", "缺少成功状态"], ["probe_filter_task", "生图标记缺失或不符"], ["probe_filter_format", "输出格式不符"],
  ["probe_filter_end_turn", "助手轮次未结束"], ["probe_filter_unstructured", "无结构化图片指针"],
  ["probe_filtered_match", "过滤候选出现在最终结果"], ["probe_filtered_changed", "过滤候选未出现在最终结果"],
  ["probe_unconfirmed", "轮次未确认"], ["probe_no_anchor", "未定位当前分支"], ["probe_errors", "后台查询失败"],
  ["prefetch_unmarked", "无标记预取"], ["prefetch_unmarked_hits", "无标记预取复用"],
  ["prefetch_joins", "等待同图下载"], ["prefetch_join_timeouts", "等待预取超时"],
  ["prefetch_download_errors", "预取下载失败"], ["prefetch_conflicts", "预取与流不符"],
  ["early_returns", "提前返回"], ["prefetch_hits", "复用预取"],
] as const;

const attemptStages: Record<string, string> = {
  input: "读取参考图", connection: "建立连接", preflight: "账号预检", preflight_me: "预检身份",
  preflight_plan: "预检套餐", preflight_quota: "预检额度", bootstrap: "初始化", requirements: "会话校验",
  upload: "上传参考图", upload_allocate: "申请上传地址", upload_put: "上传文件", upload_confirm: "确认上传",
  prepare: "准备会话", submit: "提交生图", submitted: "等待结果", not_invoked: "核对工具调用",
  before_submit: "生图准备", download: "下载成图", generation: "生图", failed_turn: "核对原会话",
};
const attemptPhases: Record<string, string> = {
  before_submit: "未提交", rejected: "提交被拒绝", unconfirmed: "提交结果未确认",
  submitted: "已提交", not_invoked: "未调用生图工具", failed_turn: "已确认失败且无关联任务", download: "已取得成图标识", unknown: "提交状态未知",
};

const replyLabels: Record<string, string> = {
  upstream_image_task_error: "仅返回文字",
  upstream_image_tool_failed: "生图工具执行失败",
  upstream_image_technical_error: "上游技术故障",
  image_tool_not_invoked: "未调用生图工具",
  insufficient_quota: "图片额度不足",
  rate_limit_exceeded: "生图频率受限",
  content_policy_violation: "内容政策拒绝",
};

function imageReplySummary(item: SystemLog | null) {
  const detail = item?.detail;
  if (!detail || detail.status !== "failed") return null;
  const timing = (detail.image_timing ?? {}) as Record<string, unknown>;
  const code = detail.error_code === "upstream_image_task_error" && Number(timing.poll_tool_failed) > 0
    ? "upstream_image_tool_failed" : String(detail.error_code ?? "");
  if (!Object.hasOwn(replyLabels, code)) return null;
  const original = typeof detail.upstream_message === "string" ? detail.upstream_message.trim() : "";
  const text = original.replace(/\s+/g, " ");
  const preview = Array.from(text.slice(0, 320)).slice(0, 160).join("");
  const reason = detail.image_pool_error === "image_account_unavailable" ? "没有其他可用账号，已停止重试。"
    : detail.image_pool_error === "image_retry_exhausted" && code === "upstream_image_technical_error" ? "已用完 2 次技术故障重试。"
    : detail.image_pool_error === "image_retry_exhausted" ? "已达到本类错误的重试上限。"
    : detail.image_pool_error === "image_preflight_failed" ? "预检未通过，未提交生图请求。"
    : code === "upstream_image_technical_error" ? (Number(timing.technical_retry_disabled) > 0 ? "自动重试已关闭。" : "本次提交结果不确定，未重复提交。")
    : code === "upstream_image_tool_failed" ? "工具已报错，确认无关联任务后停止，未重复提交。"
    : code === "upstream_image_task_error" ? "未取得成图，普通文字回复不触发重试。"
    : code === "image_tool_not_invoked" ? "回复为空或仅包含生图参数，本轮未取得成图。"
    : code === "insufficient_quota" ? "上游额度不足，已停止本次请求。"
    : code === "rate_limit_exceeded" ? "请求过于频繁，请稍后再试。"
    : "上游拒绝了本次内容，请调整提示词或参考图。";
  return { label: replyLabels[code], reason, preview: preview + (text.length > preview.length ? "…" : ""), original };
}

function ImageReplyNotice({ item }: { item: SystemLog | null }) {
  const reply = imageReplySummary(item);
  if (!reply) return null;
  return (
    <section className="space-y-2 rounded-xl border border-amber-200 bg-amber-50 px-4 py-3 text-sm text-amber-950">
      <h3 className="font-semibold">{reply.label}</h3>
      <p>停止原因：{reply.reason}</p>
      {reply.preview && <p className="break-words text-stone-700">上游回复：{reply.preview}</p>}
      {reply.preview !== reply.original && (
        <details className="text-xs text-stone-600">
          <summary className="cursor-pointer">查看完整回复</summary>
          <p className="mt-2 max-h-56 overflow-auto break-words whitespace-pre-wrap">{reply.original}</p>
        </details>
      )}
    </section>
  );
}

function ImageAttemptFailures({ entries, timing }: { entries: unknown; timing: Record<string, unknown> }) {
  if (!Array.isArray(entries) || !entries.length) return null;
  return (
    <div className="mt-4 border-t border-stone-100 pt-3 text-xs text-stone-600">
      <div className="mb-2 flex flex-wrap justify-between gap-2">
        <span className="font-medium text-stone-800">失败明细</span>
        {typeof timing.setup_backoff_ms === "number" && <span>确认上传和准备会话累计重试等待 {timing.setup_backoff_ms} ms</span>}
      </div>
      <ol className="max-h-64 space-y-1.5 overflow-y-auto">
        {entries.map((entry, index) => (
          <li key={index} className="flex flex-wrap items-center gap-x-3 gap-y-1 rounded-md bg-stone-50 px-2 py-2">
            <span className="tabular-nums">图 {entry.output} · 第 {entry.attempt} 次选号{entry.account_id ? ` · 账号 #${entry.account_id}` : ""}</span>
            <span>{attemptStages[entry.stage] ?? entry.stage} · {attemptPhases[entry.phase] ?? entry.phase}</span>
            <span className="font-medium text-amber-800">{entry.http_status ? `HTTP ${entry.http_status} · ` : ""}{entry.reason}</span>
            {entry.retry && <span>{entry.retry === "step" ? "原步骤重试" : "更换出口"}</span>}
          </li>
        ))}
      </ol>
      {typeof timing.attempt_failures_omitted === "number" && <p className="mt-1">中间省略 {timing.attempt_failures_omitted} 条，已保留最后一次失败。</p>}
    </div>
  );
}

function ImageTiming({ item }: { item: SystemLog | null }) {
  const raw = item?.detail?.image_timing;
  if (!raw || typeof raw !== "object") return null;
  const timing = raw as Record<string, unknown>;
  const lastPoll = imageCounters.find(([key]) => key === item?.detail?.image_poll_last_state)?.[1];
  const poolError = item?.detail?.image_pool_error;
  const failedStep = String(item?.detail?.image_failure_step ?? "");
  const setupStage = attemptStages[failedStep] ?? "生图准备";
  const exhausted = Object.entries(imageRetryLabels)
    .filter(([key]) => Number(timing[`retry_exhausted_${key}`]) > 0)
    .map(([, label]) => label).join("、");
  const stopReason = imageReplySummary(item) ? null
    : poolError === "image_preflight_auth_repeated" ? "连续 3 个不同身份出现相同客户端认证错误，疑似客户端配置故障，已停止换号。"
    : poolError === "image_account_unavailable" ? "没有其他符合条件的账号。"
    : poolError === "image_preflight_failed" ? "账号预检失败，本轮未提交生图请求。"
    : poolError === "image_retry_exhausted" ? (item?.detail?.image_failure_stage === "preflight" ? "本轮已达到选号检查上限。" : `已达到${exhausted || "该类生图错误"}的重试上限。`)
    : item?.detail?.error_code === "image_access_blocked" ? `${setupStage}时上游明确拦截访问（HTTP 403），本次未提交生图请求。`
    : item?.detail?.error_code === "image_access_denied" ? `${setupStage}时上游拒绝访问（HTTP 403），本次未提交生图请求。`
    : item?.detail?.error_code === "image_access_cooldown" ? "该代理出口处于 60 秒冷却期，本次未提交生图请求，未增加账号失败次数。"
    : item?.detail?.error_code === "image_poll_timeout" && Number(timing.poll_requests) > 0 && timing.poll_errors === timing.poll_requests ? "查询原会话超时，所有会话查询均失败，未重复提交。"
    : item?.detail?.error_code === "image_poll_timeout" ? "查询生图结果超时，未取得可用成图，未重复提交。"
    : item?.detail?.error_code === "no_image_generated" ? "没有取得成图，未重复提交。"
    : item?.detail?.image_failure_stage === "not_invoked" ? "已确认上游未调用生图工具。"
    : item?.detail?.image_failure_stage === "download" ? "已取得成图标识，取图失败，未重新生成。"
    : item?.detail?.image_failure_stage === "submitted" ? "请求已发出，未取得最终结果，已停止重复提交。"
    : item?.detail?.image_failure_stage === "before_submit" ? "生图请求尚未提交或被上游明确拒绝。"
    : null;
  const stages = imageStages.flatMap(([key, label]) => {
    if (key === "queue_ms" && ("account_queue_ms" in timing || "proxy_queue_ms" in timing)) return [];
    const ms = timing[key];
    const details = [imageStageDetails[key]];
    if (key === "upload_ms") details.push(putDetails);
    if (key === "sse_ms") details.push(sseIntervals, sseDownloads);
    return typeof ms === "number" && Number.isFinite(ms) && ms >= 0 ? [{ key, label, ms, details }] : [];
  });
  if (!stages.length) return null;
  const longest = Math.max(1, ...stages.map(({ ms }) => ms));
  const total = item?.detail?.duration_ms;
  const sum = stages.reduce((elapsed, stage) => elapsed + stage.ms, 0);
  const overlap = timing.overlap_ms;
  const seconds = (ms: number) => `${(ms / 1000).toFixed(3)} s`;
  return (
    <section className="rounded-xl border border-stone-200 bg-white p-4 text-sm">
      <div className="mb-4 flex flex-wrap items-center justify-between gap-2">
        <h3 className="font-semibold text-stone-800">生图耗时</h3>
        {typeof timing.web_setup_ms === "number" && (
          <span className="text-xs text-stone-500" title="从启动预检到会话校验、参考图上传完成，按每次尝试累计，已扣除内部重叠">
            Web 准备耗时 {seconds(timing.web_setup_ms)}
          </span>
        )}
        <span className="text-stone-500">总耗时 {typeof total === "number" ? seconds(total) : "-"}</span>
      </div>
      <div className="space-y-2.5">
        {stages.map(({ key, label, ms, details }) => (
          <div key={key} className="grid grid-cols-[7rem_1fr_5rem] items-center gap-x-2 gap-y-1 text-xs text-stone-600">
            <span>{label}</span>
            <div className="h-1.5 overflow-hidden rounded-full bg-stone-100" aria-hidden="true">
              <div className={`h-full rounded-full ${ms === longest ? "bg-amber-500" : "bg-stone-400"}`} style={{ width: `${(ms / longest) * 100}%` }} />
            </div>
            <span className="text-right tabular-nums">{ms < 1000 ? `${ms} ms` : seconds(ms)}</span>
            {details.map((group) => group?.fields.some(([field]) => typeof timing[field] === "number") && (
              <div key={group.label} className="col-span-3 flex flex-wrap gap-x-4 gap-y-1 rounded-md bg-stone-50 px-2 py-1.5 text-stone-500">
                <span>{group.label}</span>
                {group.fields.map(([field, name]) => {
                  const elapsed = timing[field];
                  return typeof elapsed === "number" ? <span className="tabular-nums" key={field}>{name} {elapsed < 1000 ? `${elapsed} ms` : seconds(elapsed)}</span> : null;
                })}
              </div>
            ))}
          </div>
        ))}
      </div>
      <ImageAttemptFailures entries={item?.detail?.image_attempt_failures} timing={timing} />
      {stopReason && <p className="mt-3 text-sm text-amber-800">{stopReason}</p>}
      {lastPoll && <p className="mt-2 text-xs text-stone-600">最后一次轮询：{lastPoll}</p>}
      {(typeof timing.bootstrap_ttl_ms === "number" || typeof timing.bootstrap_remaining_ms === "number") && (
        <div className="mt-3 flex flex-wrap gap-x-4 gap-y-1 text-xs text-stone-600" title="多次观察取最短值，不计入处理耗时">
          {typeof timing.bootstrap_ttl_ms === "number" && <span>首页缓存写入有效期 {seconds(timing.bootstrap_ttl_ms)}</span>}
          {typeof timing.bootstrap_remaining_ms === "number" && <span>命中时剩余有效期 {seconds(timing.bootstrap_remaining_ms)}</span>}
        </div>
      )}
      <div className="mt-4 flex flex-wrap gap-x-4 gap-y-1 border-t border-stone-100 pt-3 text-xs text-stone-600">
        {imageCounters.map(([key, label]) => typeof timing[key] === "number" ? <span key={key}>{label} {String(timing[key])}</span> : null)}
      </div>
      <p className="mt-2 text-xs text-stone-500">
        {typeof overlap === "number"
          ? `阶段合计 ${seconds(sum)}，扣除并发重叠 ${seconds(overlap)} 后为 ${seconds(sum - overlap)}。`
          : `旧日志阶段合计 ${seconds(sum)}${typeof total === "number" && total > sum ? `，比总耗时少 ${seconds(total - sum)}` : ""}。旧日志未区分并发重叠和未计时的处理。`}
      </p>
    </section>
  );
}

function getUrls(item: SystemLog | null) {
  const urls = item?.detail?.urls;
  return Array.isArray(urls) ? urls.filter((url): url is string => typeof url === "string") : [];
}

function getStatus(item: SystemLog) {
  const status = item.detail?.status;
  if (status === "success") return "成功";
  if (status === "partial_success") return "部分成功";
  if (status === "failed") return "失败";
  if (status === "started") return "进行中";
  return "-";
}

function getStatusVariant(item: SystemLog): "success" | "warning" | "danger" | "secondary" {
  const status = item.detail?.status;
  if (status === "success") return "success";
  if (status === "partial_success") return "warning";
  if (status === "failed") return "danger";
  return "secondary";
}

type LogsQuery = {
  type: string;
  startDate: string;
  endDate: string;
  requestId: string;
  page: number;
};

const distributionStages = [
  ["duration_ms", "总耗时"], ["web_setup_ms", "Web 准备"],
  ...imageStages,
  ["sse_first_tool_ms", "SSE 至首次工具信号"], ["sse_first_image_ms", "SSE 至首张图片指针"],
  ["store_compress_ms", "保存时压缩"], ["store_remote_ms", "远端上传"],
] as const;

function metricTime(ms: number) {
  return ms < 1000 ? `${ms} ms` : `${(ms / 1000).toFixed(3)} s`;
}

function TimingSummary({ stats }: { stats: ImageTimingStats }) {
  const lookups = stats.cache_hits + stats.cache_misses;
  const ttl = stats.stages.bootstrap_ttl_ms;
  const rows = distributionStages.flatMap(([key, label]) => {
    const stage = stats.stages[key];
    return stage ? [{ key, label, ...stage }] : [];
  });
  const maxP95 = Math.max(1, ...rows.map((row) => row.p95_ms));
  if (!stats.requests) return <p className="py-10 text-center text-sm text-stone-500">所选范围内没有带生图耗时的已结束调用。</p>;
  return (
    <div className="space-y-4">
      <p className="text-xs text-stone-500">
        {stats.truncated ? "最近 " : "共 "}{stats.scanned} 条已结束调用中，{stats.requests} 条有生图耗时。仅统计实际执行的阶段，含重试与多图累计耗时。
      </p>
      <dl className="grid grid-cols-2 gap-3 rounded-xl bg-stone-50 p-4 text-xs text-stone-500 sm:grid-cols-4">
        <div><dt>首页缓存命中率</dt><dd className="mt-1 font-medium text-stone-900">{lookups ? `${(100 * stats.cache_hits / lookups).toFixed(1)}% · ${stats.cache_hits}/${lookups}` : "—"}</dd></div>
        <div><dt>写入首页缓存</dt><dd className="mt-1 font-medium text-stone-900">{lookups ? `${stats.cache_stores} 次` : "—"}</dd></div>
        <div><dt>写入有效期 P50</dt><dd className="mt-1 font-medium text-stone-900">{ttl ? metricTime(ttl.p50_ms) : "—"}</dd></div>
        <div><dt>版本不一致 / 可比对</dt><dd className={`mt-1 font-medium ${stats.version_mismatches ? "text-amber-700" : "text-stone-900"}`}>{stats.versions_checked ? `${stats.version_mismatches} / ${stats.versions_checked}` : "—"}</dd></div>
      </dl>
      <Table className="text-xs tabular-nums">
        <TableHeader>
          <TableRow>
            <TableHead>阶段</TableHead>
            <TableHead className="text-right">样本数</TableHead>
            <TableHead className="text-right">P50</TableHead>
            <TableHead className="text-right">P95</TableHead>
            <TableHead className="hidden w-1/4 sm:table-cell">P95 对比</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {rows.map((row) => (
            <TableRow key={row.key} className={row.key === "duration_ms" ? "font-semibold" : ""}>
              <TableCell>{row.label}</TableCell>
              <TableCell className="text-right text-stone-500">{row.samples}</TableCell>
              <TableCell className="text-right">{metricTime(row.p50_ms)}</TableCell>
              <TableCell className="text-right">{metricTime(row.p95_ms)}</TableCell>
              <TableCell className="hidden sm:table-cell">
                <div className="h-1.5 rounded-full bg-stone-100" aria-hidden="true">
                  <div className="h-full rounded-full bg-stone-500" style={{ width: `${100 * row.p95_ms / maxP95}%` }} />
                </div>
              </TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </div>
  );
}

function ImageTimingDialog({ startDate, endDate, requestId }: LogsQuery) {
  const [open, setOpen] = useState(false);
  const [status, setStatus] = useState("all");
  const [stats, setStats] = useState<ImageTimingStats | null>(null);
  const [error, setError] = useState("");
  useEffect(() => {
    if (!open) return;
    let active = true;
    setError("");
    setStats(null);
    void fetchImageTimingStats({ type: LogType.Call, start_date: startDate, end_date: endDate, q: requestId }, status)
      .then((data) => {
        if (!data.stages) throw new Error("当前服务暂不支持生图耗时统计");
        if (active) setStats(data);
      })
      .catch((err: unknown) => {
        if (active) setError(err instanceof Error ? err.message : "读取统计失败");
      });
    return () => { active = false; };
  }, [open, startDate, endDate, requestId, status]);
  return (
    <Dialog open={open} onOpenChange={setOpen}>
      <Button variant="outline" className="h-10 rounded-xl border-stone-200 bg-white" onClick={() => setOpen(true)}>
        <ChartNoAxesColumn className="size-4" /> 生图耗时统计
      </Button>
      <DialogContent className="flex max-h-[88vh] w-[min(94vw,760px)] flex-col overflow-hidden p-0">
        <DialogHeader className="shrink-0 border-b border-stone-100 px-5 py-4">
          <div className="flex flex-wrap items-center justify-between gap-2 pr-8">
            <DialogTitle>生图耗时统计</DialogTitle>
            <Select value={status} onValueChange={setStatus}>
              <SelectTrigger aria-label="调用状态" className="h-8 w-32"><SelectValue /></SelectTrigger>
              <SelectContent>
                <SelectItem value="all">全部状态</SelectItem>
                <SelectItem value="success">成功</SelectItem>
                <SelectItem value="partial_success">部分成功</SelectItem>
                <SelectItem value="failed">失败</SelectItem>
              </SelectContent>
            </Select>
          </div>
          <DialogDescription>按当前筛选条件跨页统计。P50 是中位耗时，95% 的样本耗时不超过 P95。</DialogDescription>
        </DialogHeader>
        <div className="min-h-0 overflow-y-auto p-5">
          {error ? <p className="text-sm text-rose-700">{error}</p> : stats ? <TimingSummary stats={stats} /> : <LoaderCircle className="mx-auto my-10 size-5 animate-spin" />}
        </div>
      </DialogContent>
    </Dialog>
  );
}

function LogsContent({ initialRequestId, onOpenImages }: { initialRequestId: string; onOpenImages: (id: string) => void }) {
  const [items, setItems] = useState<SystemLog[]>([]);
  const [total, setTotal] = useState(0);
  const [query, setQuery] = useState<LogsQuery>({
    type: LogType.Call, startDate: "", endDate: "", requestId: initialRequestId, page: 1,
  });
  const { type, startDate, endDate, requestId, page } = query;
  const [requestIdInput, setRequestIdInput] = useState(initialRequestId);
  const [detailLog, setDetailLog] = useState<SystemLog | null>(null);
  const [detailOpen, setDetailOpen] = useState(false);
  const [lightboxIndex, setLightboxIndex] = useState(0);
  const [lightboxOpen, setLightboxOpen] = useState(false);
  const [isLoading, setIsLoading] = useState(true);
  const [isDeleting, setIsDeleting] = useState(false);
  const [isSelectingAll, setIsSelectingAll] = useState(false);
  const [selectedIds, setSelectedIds] = useState<string[]>([]);
  const [deletingIds, setDeletingIds] = useState<string[]>([]);
  const loadRequestRef = useRef(0);
  const windowRef = useRef<{ filter: string; page: number; first?: string; last?: string; total: number } | null>(null);
  const selectionRequestRef = useRef(0);
  const detailUrls = getUrls(detailLog);
  const detailRequestId = detailLog?.detail?.request_id;
  const detailImages = detailUrls.map((url, index) => ({ id: `${index}`, src: url }));
  const isCallLog = type === LogType.Call;
  const pageSize = 10;
  const pageCount = Math.max(1, Math.ceil(total / pageSize));
  const safePage = Math.min(page, pageCount);
  const currentRows = items;
  const selectedSet = useMemo(() => new Set(selectedIds), [selectedIds]);
  const currentPageSelected = currentRows.length > 0 && currentRows.every((item) => selectedSet.has(item.id));
  const allSelected = total > 0 && selectedIds.length === total && currentPageSelected;
  const cancelPendingRequests = useCallback(() => {
    ++loadRequestRef.current;
    ++selectionRequestRef.current;
  }, []);

  const loadLogs = useCallback(async (silent = false) => {
    const requestSeq = ++loadRequestRef.current;
    if (!silent) setIsLoading(true);
    try {
      const filter = JSON.stringify([type, startDate, endDate, requestId]);
      const last = windowRef.current;
      const delta = last?.filter === filter ? page - last.page : 0;
      const cursor = delta === 1 ? last?.last : delta === -1 ? last?.first : undefined;
      const data = await fetchSystemLogs({ type, start_date: startDate, end_date: endDate, q: requestId, page, page_size: pageSize, cursor, direction: cursor ? (delta < 0 ? "prev" : "next") : undefined });
      if (requestSeq !== loadRequestRef.current) return;
      if (data.total < 0 && last) data.total = last.total;
      windowRef.current = { filter, page: data.page, first: data.first_seq, last: data.last_seq, total: data.total };
      setItems(data.items);
      setTotal(data.total);
      if (data.page !== page) setQuery((current) => ({ ...current, page: data.page }));
    } catch (error) {
      if (requestSeq === loadRequestRef.current && !silent) toast.error(error instanceof Error ? error.message : "加载日志失败");
    } finally {
      if (requestSeq === loadRequestRef.current) setIsLoading(false);
    }
  }, [type, startDate, endDate, requestId, page]);

  const changeFilters = (filters: Partial<Omit<LogsQuery, "page">>) => {
    windowRef.current = null;
    if (
      page === 1 &&
      (filters.type ?? type) === type &&
      (filters.startDate ?? startDate) === startDate &&
      (filters.endDate ?? endDate) === endDate &&
      (filters.requestId ?? requestId) === requestId
    ) {
      void loadLogs();
      return;
    }
    cancelPendingRequests();
    setIsSelectingAll(false);
    setSelectedIds([]);
    setQuery((current) => ({ ...current, ...filters, page: 1 }));
  };

  const searchLogs = () => {
    const value = requestIdInput.trim();
    setRequestIdInput(value);
    changeFilters({ requestId: value });
  };

  const clearFilters = () => {
    setRequestIdInput("");
    changeFilters({ startDate: "", endDate: "", requestId: "" });
  };

  const openDetail = (item: SystemLog) => {
    setDetailLog(item);
    setDetailOpen(true);
  };

  const openLogImage = (item: SystemLog, index: number) => {
    setDetailLog(item);
    setLightboxIndex(index);
    setLightboxOpen(true);
  };

  const toggleIds = (ids: string[], checked: boolean) => {
    setSelectedIds((current) => checked ? Array.from(new Set([...current, ...ids])) : current.filter((id) => !ids.includes(id)));
  };

  const toggleAllResults = async (checked: boolean) => {
    const requestSeq = ++selectionRequestRef.current;
    if (!checked) {
      setSelectedIds([]);
      setIsSelectingAll(false);
      return;
    }
    setIsSelectingAll(true);
    try {
      const data = await fetchSystemLogIds({ type, start_date: startDate, end_date: endDate, q: requestId });
      if (requestSeq === selectionRequestRef.current) setSelectedIds(Array.from(new Set(data.ids)));
    } catch (error) {
      if (requestSeq === selectionRequestRef.current) toast.error(error instanceof Error ? error.message : "选择日志失败");
    } finally {
      if (requestSeq === selectionRequestRef.current) setIsSelectingAll(false);
    }
  };

  const confirmDelete = async () => {
    const ids = deletingIds;
    if (ids.length === 0) return;
    setIsDeleting(true);
    try {
      const data = await deleteSystemLogs(ids);
      windowRef.current = null;
      toast.success(`已删除 ${data.removed} 条日志`);
      setDeletingIds([]);
      setSelectedIds((current) => current.filter((id) => !ids.includes(id)));
      if (detailLog && ids.includes(detailLog.id)) {
        setDetailOpen(false);
        setDetailLog(null);
      }
      await loadLogs();
    } catch (error) {
      toast.error(error instanceof Error ? error.message : "删除日志失败");
    } finally {
      setIsDeleting(false);
    }
  };

  useEffect(() => {
    void loadLogs();
    return cancelPendingRequests;
  }, [loadLogs, cancelPendingRequests]);

  return (
    <section className="space-y-5">
      <div className="flex flex-wrap gap-2">
        <Select value={type} onValueChange={(value) => changeFilters({ type: value })} disabled={isDeleting}>
          <SelectTrigger className="h-10 w-[150px] rounded-xl border-stone-200 bg-white"><SelectValue /></SelectTrigger>
          <SelectContent>
            <SelectItem value={LogType.Call}>调用日志</SelectItem>
            <SelectItem value={LogType.Account}>账号管理日志</SelectItem>
          </SelectContent>
        </Select>
        <DateRangeFilter startDate={startDate} endDate={endDate} onChange={(start, end) => changeFilters({ startDate: start, endDate: end })} />
        <Input
          type="search"
          aria-label="请求 ID"
          placeholder="搜索请求 ID 或图片文件名"
          value={requestIdInput}
          onChange={(event) => setRequestIdInput(event.target.value)}
          onKeyDown={(event) => {
            if (event.key === "Enter" && !event.nativeEvent.isComposing && !isLoading && !isDeleting) {
              event.preventDefault();
              searchLogs();
            }
          }}
          disabled={isDeleting}
          className="h-10 w-full rounded-xl border-stone-200 bg-white px-3 sm:w-[280px]"
        />
        <Button variant="outline" onClick={clearFilters} className="h-10 rounded-xl border-stone-200 bg-white px-4 text-stone-700">
          清除筛选条件
        </Button>
        <Button onClick={searchLogs} disabled={isLoading || isDeleting} className="h-10 rounded-xl bg-stone-950 px-4 text-white hover:bg-stone-800">
          {isLoading ? <LoaderCircle className="size-4 animate-spin" /> : <Search className="size-4" />}
          查询
        </Button>
        {isCallLog && <ImageTimingDialog {...query} />}
      </div>

      <Card className="overflow-hidden rounded-2xl border-white/80 bg-white/90 shadow-sm">
        <CardContent className="p-0">
          <div className="flex flex-wrap items-center justify-between gap-3 border-b border-stone-100 px-5 py-4">
            <div className="flex flex-wrap items-center gap-3 text-sm text-stone-600">
              <span>共 {total} 条</span>
              <label className="flex items-center gap-2">
                <Checkbox checked={currentPageSelected} onCheckedChange={(checked) => toggleIds(currentRows.map((item) => item.id), Boolean(checked))} disabled={isLoading || isDeleting || isSelectingAll} />
                本页全选
              </label>
              <label className="flex items-center gap-2">
                <Checkbox checked={allSelected} onCheckedChange={(checked) => void toggleAllResults(Boolean(checked))} disabled={isLoading || isDeleting || isSelectingAll || total === 0} />
                {isSelectingAll ? "正在全选…" : "全选结果"}
              </label>
              {selectedIds.length > 0 ? <span>已选 {selectedIds.length} 条</span> : null}
            </div>
            <div className="flex items-center gap-2">
              <Button variant="ghost" className="h-8 rounded-lg px-3 text-stone-500" onClick={() => void loadLogs()} disabled={isLoading}>
                <RefreshCw className={`size-4 ${isLoading ? "animate-spin" : ""}`} />
                刷新
              </Button>
              <button type="button" className="text-sm text-stone-500 hover:text-stone-900 disabled:text-stone-300" onClick={() => setSelectedIds([])} disabled={selectedIds.length === 0 || isDeleting || isSelectingAll}>
                取消选择
              </button>
              <Button variant="outline" className="h-8 rounded-lg border-rose-200 bg-white px-3 text-rose-600 hover:bg-rose-50" onClick={() => setDeletingIds([...selectedIds])} disabled={selectedIds.length === 0 || isDeleting || isSelectingAll || isLoading}>
                <Trash2 className="size-4" />
                删除所选
              </Button>
            </div>
          </div>
          <div className="overflow-x-auto">
            <Table className="min-w-[900px]">
              <TableHeader>
                <TableRow>
                  <TableHead className="w-12"></TableHead>
                  <TableHead>时间</TableHead>
                  <TableHead>类型</TableHead>
                  {isCallLog ? <TableHead>令牌名称</TableHead> : null}
                  {isCallLog ? <TableHead>调用耗时</TableHead> : null}
                  {isCallLog ? <TableHead>状态</TableHead> : null}
                  {isCallLog ? <TableHead className="w-36">图片</TableHead> : null}
                  <TableHead>简述</TableHead>
                  <TableHead className="w-40">操作</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {currentRows.map((item) => {
                  const urls = getUrls(item);
                  const reply = isCallLog ? imageReplySummary(item) : null;
                  return (
                    <TableRow key={item.id} className="text-stone-600">
                      <TableCell>
                        <Checkbox checked={selectedSet.has(item.id)} onCheckedChange={(checked) => toggleIds([item.id], Boolean(checked))} disabled={isLoading || isDeleting || isSelectingAll} />
                      </TableCell>
                      <TableCell className="whitespace-nowrap">{item.time}</TableCell>
                      <TableCell><Badge variant="secondary" className="rounded-md">{typeLabels[item.type] || item.type}</Badge></TableCell>
                      {isCallLog ? <TableCell>{getTokenName(item)}</TableCell> : null}
                      {isCallLog ? <TableCell>{formatDuration(item)}</TableCell> : null}
                      {isCallLog ? (
                        <TableCell>
                          <Badge variant={getStatusVariant(item)} className="rounded-md">
                            {getStatus(item)}
                          </Badge>
                        </TableCell>
                      ) : null}
                      {isCallLog ? (
                        <TableCell>
                          {urls.length ? (
                            <div className="flex items-center gap-1.5">
                              {urls.slice(0, 3).map((url, imageIndex) => (
                                <button
                                  key={`${url}-${imageIndex}`}
                                  type="button"
                                  className="relative size-9 overflow-hidden rounded-lg border border-stone-200 bg-stone-100"
                                  onClick={() => openLogImage(item, imageIndex)}
                                  title="预览图片"
                                >
                                  <ImageThumbnail src={url} className="h-full w-full" />
                                </button>
                              ))}
                              {urls.length > 3 ? <span className="text-xs text-stone-400">+{urls.length - 3}</span> : null}
                            </div>
                          ) : (
                            <span className="inline-flex items-center gap-1 text-xs text-stone-400">
                              <ImageIcon className="size-3.5" />
                              -
                            </span>
                          )}
                        </TableCell>
                      ) : null}
                      <TableCell className="max-w-[420px] truncate text-stone-500">
                        {item.summary || "-"}
                        {reply && <>
                          <span className="text-amber-800"> · {reply.label}</span>
                          <p className="mt-1 truncate text-xs" title={reply.reason}>{reply.reason}</p>
                          {reply.preview && <p className="truncate text-xs text-stone-500" title={reply.preview}>{reply.preview}</p>}
                        </>}
                      </TableCell>
                      <TableCell>
                        <div className="flex items-center gap-1">
                          <Button variant="ghost" className="h-8 rounded-lg px-3 text-stone-600" onClick={() => openDetail(item)}>
                            查看详情
                          </Button>
                          <Button variant="ghost" className="h-8 rounded-lg px-3 text-rose-600 hover:bg-rose-50 hover:text-rose-700" onClick={() => setDeletingIds([item.id])} disabled={isLoading || isDeleting}>
                            删除
                          </Button>
                        </div>
                      </TableCell>
                    </TableRow>
                  );
                })}
              </TableBody>
            </Table>
          </div>
          <div className="flex items-center justify-end gap-2 border-t border-stone-100 px-4 py-3 text-sm text-stone-500">
            <span>第 {safePage} / {pageCount} 页，共 {total} 条</span>
            <Button variant="outline" size="icon" aria-label="上一页" className="size-9 rounded-lg border-stone-200 bg-white" disabled={safePage <= 1 || isLoading || isDeleting || isSelectingAll} onClick={() => setQuery((current) => ({ ...current, page: Math.max(1, current.page - 1) }))}>
              <ChevronLeft className="size-4" />
            </Button>
            <Button variant="outline" size="icon" aria-label="下一页" className="size-9 rounded-lg border-stone-200 bg-white" disabled={safePage >= pageCount || isLoading || isDeleting || isSelectingAll} onClick={() => setQuery((current) => ({ ...current, page: Math.min(pageCount, current.page + 1) }))}>
              <ChevronRight className="size-4" />
            </Button>
          </div>
          {!isLoading && items.length === 0 ? <div className="px-6 py-14 text-center text-sm text-stone-500">没有找到日志</div> : null}
        </CardContent>
      </Card>
      <Dialog open={detailOpen} onOpenChange={setDetailOpen}>
        <DialogContent className="flex h-[min(88vh,860px)] w-[min(92vw,920px)] flex-col overflow-hidden rounded-2xl p-0">
          <DialogHeader className="shrink-0 border-b border-stone-100 px-6 py-5">
            <DialogTitle>日志详情</DialogTitle>
          </DialogHeader>
          <div className="flex-1 overflow-y-auto px-6 py-5">
            <div className="space-y-4">
              {detailUrls.length > 0 && typeof detailRequestId === "string" && detailRequestId ? (
                <Button variant="outline" className="rounded-xl" onClick={() => onOpenImages(detailRequestId)}>
                  <ImageIcon className="size-4" /> 查看关联图片（{detailUrls.length}）
                </Button>
              ) : null}
              <ImageReplyNotice item={detailLog} />
              <ImageTiming item={detailLog} />
              <div className="grid gap-3 rounded-xl border border-stone-200 bg-white p-4 text-sm text-stone-600 md:grid-cols-2">
                {Object.entries(detailLog?.detail || {})
                  .filter(([key, value]) => key !== "urls" && key !== "image_poll_last_state" && key !== "upstream_message" && typeof value !== "object")
                  .map(([key, value]) => (
                    <div key={key} className="flex items-start justify-between gap-4">
                      <span className="text-stone-400">{key}</span>
                      <span className="text-right font-medium break-all text-stone-700">{String(value)}</span>
                    </div>
                  ))}
              </div>
              {detailUrls.length ? (
                <div className="grid gap-3 sm:grid-cols-2 md:grid-cols-3">
                  {detailUrls.map((url, index) => (
                    <button
                      key={url}
                      type="button"
                      className="aspect-square overflow-hidden rounded-xl border border-stone-200 bg-stone-100"
                      onClick={() => {
                        setLightboxIndex(index);
                        setLightboxOpen(true);
                      }}
                    >
                      <img src={url} alt="" className="h-full w-full object-cover" />
                    </button>
                  ))}
                </div>
              ) : null}
              <pre className="max-h-[72vh] overflow-auto rounded-xl border border-stone-200 bg-stone-50 p-4 text-xs leading-6 text-stone-700">
                {JSON.stringify(detailLog?.detail || {}, null, 2)}
              </pre>
            </div>
          </div>
        </DialogContent>
      </Dialog>
      <ImageLightbox
        images={detailImages}
        currentIndex={lightboxIndex}
        open={lightboxOpen}
        onOpenChange={setLightboxOpen}
        onIndexChange={setLightboxIndex}
      />
      <Dialog open={deletingIds.length > 0} onOpenChange={(open) => (!open && !isDeleting ? setDeletingIds([]) : null)}>
        <DialogContent showCloseButton={false} className="rounded-2xl p-6">
          <DialogHeader className="gap-2">
            <DialogTitle>{deletingIds.length === 1 ? "删除日志" : "删除所选日志"}</DialogTitle>
            <DialogDescription className="text-sm leading-6">
              确认删除 {deletingIds.length} 条日志吗？{isCallLog ? "对应的提示词将一并删除，已生成的图片会保留。" : "删除后无法恢复。"}
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" className="rounded-xl" onClick={() => setDeletingIds([])} disabled={isDeleting}>
              取消
            </Button>
            <Button className="rounded-xl bg-rose-600 text-white hover:bg-rose-700" onClick={() => void confirmDelete()} disabled={isDeleting || deletingIds.length === 0}>
              {isDeleting ? <LoaderCircle className="size-4 animate-spin" /> : null}
              确认删除
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </section>
  );
}

export default function LogsPage() {
  const { isCheckingAuth, session } = useAuthGuard(["admin"]);
  const [view, setView] = useState<"logs" | "images">("logs");
  const [requestId, setRequestId] = useState("");
  const switchView = (next: "logs" | "images", id = "") => {
    if (view === next) return;
    setRequestId(id);
    setView(next);
  };
  if (isCheckingAuth || !session || session.role !== "admin") {
    return <div className="flex min-h-[40vh] items-center justify-center"><LoaderCircle className="size-5 animate-spin text-stone-400" /></div>;
  }
  return (
    <div className="mt-4 space-y-5 sm:mt-6">
      <div className="flex flex-wrap items-end justify-between gap-3">
        <div className="space-y-1">
          <div className="text-xs font-semibold tracking-[0.18em] text-stone-500 uppercase">Logs</div>
          <h1 className="text-2xl font-semibold tracking-tight">日志管理</h1>
        </div>
        <div role="group" aria-label="日志视图" className="inline-flex gap-1 rounded-xl border border-stone-200 bg-stone-100 p-1">
          {([["logs", "列表视图", List], ["images", "图片视图", ImageIcon]] as const).map(([key, label, Icon]) => (
            <button
              key={key}
              type="button"
              aria-pressed={view === key}
              onClick={() => switchView(key)}
              className={`inline-flex items-center gap-2 rounded-lg px-3 py-2 text-sm font-medium transition ${view === key ? "bg-white text-stone-950 shadow-sm" : "text-stone-500 hover:text-stone-900"}`}
            >
              <Icon className="size-4" />{label}
            </button>
          ))}
        </div>
      </div>
      {view === "logs" ? (
        <LogsContent initialRequestId={requestId} onOpenImages={(id) => switchView("images", id)} />
      ) : (
        <ImageView initialRequestId={requestId} onOpenLog={(id) => switchView("logs", id)} />
      )}
    </div>
  );
}
