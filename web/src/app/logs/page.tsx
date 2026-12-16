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
