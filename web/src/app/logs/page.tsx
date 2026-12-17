"use client";

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { ChevronLeft, ChevronRight, ImageIcon, LoaderCircle, RefreshCw, Search, Trash2 } from "lucide-react";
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
import { deleteSystemLogs, fetchSystemLogIds, fetchSystemLogs, type SystemLog } from "@/lib/api";
import { useAuthGuard } from "@/lib/use-auth-guard";

const LogType = {
  Call: "call",
  Account: "account",
} as const;

const typeLabels: Record<string, string> = {
  [LogType.Call]: "调用日志",
  [LogType.Account]: "账号管理日志",
};

function getDetailText(item: SystemLog, key: string) {
  const value = item.detail?.[key];
  return typeof value === "string" || typeof value === "number" ? String(value) : "-";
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
  ["validate_ms", "校验候选图"], ["store_ms", "保存成图"], ["metadata_ms", "归属与提示词"], ["result_ms", "编码及用量估算"],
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
  fields: [["sse_after_image_ms", "指针出现至流结束"], ["sse_max_gap_ms", "最长无事件间隔"]],
};
const sseDownloads: ImageStageDetail = {
  label: "并行取图",
  fields: [["sse_prefetch_overlap_ms", "与 SSE 重叠"], ["sse_prefetch_wait_ms", "流结束后等待"]],
};

const imageStageDetails: Record<string, ImageStageDetail> = {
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
  download_ms: {
    label: "下载明细",
    fields: [["download_headers_ms", "等待响应头"], ["download_body_ms", "接收图片"]],
  },
  store_ms: {
    label: "保存明细",
    fields: [
      ["store_compress_queue_ms", "等待压缩"], ["store_compress_ms", "PNG 压缩"],
      ["store_write_ms", "本机写盘"], ["store_remote_ms", "远端上传"],
      ["store_index_ms", "数据库索引"], ["store_cleanup_ms", "过期清理"],
    ],
  },
};

const imageCounters = [
  ["attempts", "上游尝试"], ["account_switches", "换号"], ["preflight_retries", "重复预检"],
  ["account_preflight_auth_failures", "预检授权失败"], ["preflight_timeouts", "必要预检超时"], ["preflight_check_skipped", "套餐查询降级"],
  ["quota_rechecks_queued", "额度核对已排队"], ["quota_rechecks_deferred", "额度核对转巡检"],
  ["webp_encodes", "WebP 编码"], ["webp_reused", "复用 WebP"],
  ["upload_put_retries", "PUT 重试"], ["upload_put_conn_reused", "PUT 复用连接"], ["upload_put_tls_resumed", "PUT 恢复 TLS 会话"],
  ["upload_put_stalls", "PUT 停滞"], ["upload_put_stall_acquire", "获取连接停滞"], ["upload_put_stall_dns", "DNS 停滞"],
  ["upload_put_stall_tcp", "TCP 停滞"], ["upload_put_stall_tls", "TLS 停滞"], ["upload_put_stall_write", "发送停滞"],
  ["upload_put_stall_response", "等待响应停滞"], ["submit_conn_reused", "提交复用连接"], ["sse_events", "SSE 事件"],
  ["sse_direct_hits", "SSE 直取成功"], ["sse_resolve_fallbacks", "地址未就绪转轮询"],
  ["sse_prefetch_starts", "SSE 并行取图"], ["sse_prefetch_hits", "复用并行下载"],
  ["sse_prefetch_errors", "并行取图失败"], ["sse_prefetch_discarded", "丢弃未确认候选"],
  ["poll_requests", "流结束后查询次数"], ["candidates", "候选图片"],
  ["no_tool_turns", "未调用生图工具"], ["no_tool_retries", "未调用后补试"], ["metadata_errors", "元数据写入失败"],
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

function ImageTiming({ item }: { item: SystemLog | null }) {
  const raw = item?.detail?.image_timing;
  if (!raw || typeof raw !== "object") return null;
  const timing = raw as Record<string, unknown>;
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

// 模块级缓存：路由切换会让 LogsContent 重新挂载，
// 不缓存的话每次切回都会从 items=[] / isLoading=true 起跳，
// 表格高度从 0 撑到 N 行，体感"跳一下"。
type LogsQuery = {
  type: string;
  startDate: string;
  endDate: string;
  requestId: string;
  page: number;
};
type LogsCache = LogsQuery & { items: SystemLog[]; total: number };
let cachedLogs: LogsCache | null = null;

function LogsContent() {
  // 命中缓存时直接拿来当初始 state；filter 也按上次结果回填，
  // 避免切回 logs 页 type/startDate/endDate 重置后立即触发一次空查询。
  const [items, setItems] = useState<SystemLog[]>(() => cachedLogs?.items ?? []);
  const [total, setTotal] = useState(() => cachedLogs?.total ?? 0);
  const [query, setQuery] = useState<LogsQuery>(() => ({
    type: cachedLogs?.type ?? LogType.Call,
    startDate: cachedLogs?.startDate ?? "",
    endDate: cachedLogs?.endDate ?? "",
    requestId: cachedLogs?.requestId ?? "",
    page: cachedLogs?.page ?? 1,
  }));
  const { type, startDate, endDate, requestId, page } = query;
  const [requestIdInput, setRequestIdInput] = useState(() => cachedLogs?.requestId ?? "");
  const [detailLog, setDetailLog] = useState<SystemLog | null>(null);
  const [detailOpen, setDetailOpen] = useState(false);
  const [lightboxIndex, setLightboxIndex] = useState(0);
  const [lightboxOpen, setLightboxOpen] = useState(false);
  const [isLoading, setIsLoading] = useState(() => cachedLogs === null);
  const [isDeleting, setIsDeleting] = useState(false);
  const [isSelectingAll, setIsSelectingAll] = useState(false);
  const [selectedIds, setSelectedIds] = useState<string[]>([]);
  const [deletingIds, setDeletingIds] = useState<string[]>([]);
  const loadRequestRef = useRef(0);
  const windowRef = useRef<{ filter: string; page: number; first?: string; last?: string; total: number } | null>(null);
  const selectionRequestRef = useRef(0);
  const detailUrls = getUrls(detailLog);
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
      cachedLogs = { items: data.items, total: data.total, type, startDate, endDate, requestId, page: data.page };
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

  // 首次挂载且缓存命中（filter 与缓存一致）→ 静默刷新，
  // 不让表格塌缩成空再撑回；之后用户改 filter / 删除后调用都正常 spinner。
  const isFirstRunRef = useRef(true);
  useEffect(() => {
    const isFirst = isFirstRunRef.current;
    isFirstRunRef.current = false;
    const cacheMatches =
      !!cachedLogs &&
      cachedLogs.type === type &&
      cachedLogs.startDate === startDate &&
      cachedLogs.endDate === endDate &&
      cachedLogs.requestId === requestId &&
      cachedLogs.page === page;
    void loadLogs(isFirst && cacheMatches);
    return cancelPendingRequests;
  }, [loadLogs, cancelPendingRequests, type, startDate, endDate, requestId, page]);

  return (
    <section className="mt-4 space-y-5 sm:mt-6">
      <div className="flex flex-col gap-4 lg:flex-row lg:items-end lg:justify-between">
        <div className="space-y-1">
          <div className="text-xs font-semibold tracking-[0.18em] text-stone-500 uppercase">Logs</div>
          <h1 className="text-2xl font-semibold tracking-tight">日志管理</h1>
        </div>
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
            placeholder="搜索请求 ID"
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
        </div>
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
                  return (
                    <TableRow key={item.id} className="text-stone-600">
                      <TableCell>
                        <Checkbox checked={selectedSet.has(item.id)} onCheckedChange={(checked) => toggleIds([item.id], Boolean(checked))} disabled={isLoading || isDeleting || isSelectingAll} />
                      </TableCell>
                      <TableCell className="whitespace-nowrap">{item.time}</TableCell>
                      <TableCell><Badge variant="secondary" className="rounded-md">{typeLabels[item.type] || item.type}</Badge></TableCell>
                      {isCallLog ? <TableCell>{getDetailText(item, "key_name")}</TableCell> : null}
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
                      <TableCell className="max-w-[420px] truncate text-stone-500">{item.summary || "-"}</TableCell>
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
              <ImageTiming item={detailLog} />
              <div className="grid gap-3 rounded-xl border border-stone-200 bg-white p-4 text-sm text-stone-600 md:grid-cols-2">
                {Object.entries(detailLog?.detail || {})
                  .filter(([key, value]) => key !== "urls" && typeof value !== "object")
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
              确认删除 {deletingIds.length} 条日志吗？删除后无法恢复。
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
  if (isCheckingAuth || !session || session.role !== "admin") {
    return <div className="flex min-h-[40vh] items-center justify-center"><LoaderCircle className="size-5 animate-spin text-stone-400" /></div>;
  }
  return <LogsContent />;
}
