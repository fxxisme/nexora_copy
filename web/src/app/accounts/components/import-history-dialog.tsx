"use client";

import { useEffect, useState } from "react";
import {
  ArrowLeft,
  ChevronLeft,
  ChevronRight,
  History,
  RefreshCw,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import {
  importFailures,
  importHistory,
  type ImportHistoryRow,
} from "@/lib/api";

export function ImportHistoryDialog() {
  const [open, setOpen] = useState(false);
  const [job, setJob] = useState("");
  const [page, setPage] = useState(1);
  const [detail, setDetail] = useState(1);
  const [version, setVersion] = useState(0);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState(false);
  const [more, setMore] = useState(false);
  const [rows, setRows] = useState<
    Array<ImportHistoryRow | { account: string; error: string }>
  >([]);
  useEffect(() => {
    if (!open) return;
    let stopped = false;
    setLoading(true);
    setError(false);
    const query = job ? importFailures(job, detail) : importHistory(page);
    query
      .then((data) => {
        if (stopped) return;
        setRows(data.items);
        setMore(data.more);
      })
      .catch(() => {
        if (!stopped) setError(true);
      })
      .finally(() => {
        if (!stopped) setLoading(false);
      });
    return () => {
      stopped = true;
    };
  }, [open, job, page, detail, version]);
  const index = job ? detail : page;
  const go = job ? setDetail : setPage;
  return (
    <Dialog open={open} onOpenChange={setOpen}>
      <Button
        variant="outline"
        className="h-9 rounded-md"
        onClick={() => {
          setPage(1);
          setJob("");
          setOpen(true);
        }}
      >
        <History className="size-4" />
        导入历史
      </Button>
      <DialogContent className="max-h-[85dvh] gap-3 sm:max-w-xl">
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            {job && (
              <Button
                size="icon"
                variant="ghost"
                title="返回历史"
                onClick={() => setJob("")}
              >
                <ArrowLeft />
              </Button>
            )}
            {job ? "失败明细" : "导入历史"}
            <Button
              size="icon"
              variant="ghost"
              title="刷新"
              disabled={loading}
              onClick={() => setVersion((v) => v + 1)}
            >
              <RefreshCw className={loading ? "animate-spin" : ""} />
            </Button>
          </DialogTitle>
        </DialogHeader>
        <div
          className="max-h-[55dvh] divide-y overflow-y-auto text-sm"
          key={`${job}:${index}`}
        >
          {loading
            ? "加载中…"
            : error
              ? "读取失败，请刷新重试"
              : !rows.length
                ? "暂无记录"
                : rows.map((row, i) =>
                    "account" in row ? (
                      <div key={i} className="break-all py-2">
                        {row.account} · {row.error}
                      </div>
                    ) : (
                      <div key={row.progress_id} className="space-y-1 py-3">
                        <div className="flex flex-wrap justify-between gap-1 font-medium">
                          <span>{new Date(row.started).toLocaleString()}</span>
                          <span>
                            {row.import?.error
                              ? "未完成"
                              : row.done
                                ? "已完成"
                                : "处理中"}{" "}
                            · {Math.ceil((row.updated - row.started) / 1000)} 秒
                          </span>
                        </div>
                        <div className="flex flex-wrap items-center gap-x-3 text-muted-foreground">
                          <span>
                            进度 {row.processed}/{row.total}
                          </span>
                          <span>新增 {row.import?.added}</span>
                          <span>成功 {row.refreshed}</span>
                          {row.failed > 0 && (
                            <button
                              className="text-destructive underline"
                              onClick={() => {
                                setDetail(1);
                                setJob(row.progress_id);
                              }}
                            >
                              失败 {row.failed}，查看明细
                            </button>
                          )}
                        </div>
                        {row.import?.error && (
                          <p className="text-destructive">{row.import.error}</p>
                        )}
                      </div>
                    ),
                  )}
        </div>
        <div className="flex items-center justify-end gap-3 text-sm">
          <Button
            size="icon"
            variant="outline"
            title="上一页"
            disabled={loading || index === 1}
            onClick={() => go(index - 1)}
          >
            <ChevronLeft />
          </Button>
          第 {index} 页
          <Button
            size="icon"
            variant="outline"
            title="下一页"
            disabled={loading || error || !more}
            onClick={() => go(index + 1)}
          >
            <ChevronRight />
          </Button>
        </div>
      </DialogContent>
    </Dialog>
  );
}
