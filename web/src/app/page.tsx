"use client";

import { useEffect, useMemo, useState } from "react";
import { Activity, AlertCircle, CheckCircle2, Coins, Layers, LoaderCircle, Users } from "lucide-react";

import { fetchAccountHealth, fetchDashboard, type AccountHealthStats, type DashboardRange, type DashboardResponse } from "@/lib/api";
import { useAuthGuard } from "@/lib/use-auth-guard";

const ranges: DashboardRange[] = ["24h", "7d", "30d"];
const rangeLabels: Record<DashboardRange, string> = { "24h": "24小时", "7d": "7天", "30d": "30天" };
const modelColors = ["#5488f4", "#55cfa4", "#f5b91d", "#249d9b", "#a78bda"];

function RangeSwitch({ value, onChange }: { value: DashboardRange; onChange: (value: DashboardRange) => void }) {
  return <div role="group" aria-label="时间范围" className="flex shrink-0 rounded-md border border-border bg-secondary/50 p-1">
    {ranges.map((range) => <button key={range} type="button" onClick={() => onChange(range)} aria-pressed={value === range} className={`h-8 rounded px-3 text-xs font-medium transition-colors ${value === range ? "bg-card text-foreground shadow-sm" : "text-muted-foreground hover:text-foreground"}`}>{rangeLabels[range]}</button>)}
  </div>;
}

function useDashboardRange(range: DashboardRange, enabled: boolean) {
  const [data, setData] = useState<DashboardResponse | null>(null);
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(true);
  useEffect(() => {
    if (!enabled) return;
    let active = true;
    setLoading(true);
    setError("");
    setData(null);
    void fetchDashboard(range).then((result) => {
      if (active) setData(result);
    }).catch((cause: unknown) => {
      if (active) setError(cause instanceof Error ? cause.message : "概览加载失败");
    }).finally(() => {
      if (active) setLoading(false);
    });
    return () => { active = false; };
  }, [range, enabled]);
  return { data, error, loading };
}

function axisLabel(time: string, range: DashboardRange) {
  return range === "24h" ? `${time.slice(11)}:00` : time.slice(5);
}

function ChartPanel({ title, range, onRangeChange, loading, error, children }: {
  title: string;
  range: DashboardRange;
  onRangeChange: (value: DashboardRange) => void;
  loading: boolean;
  error: string;
  children: React.ReactNode;
}) {
  return <section className="rounded-md border border-border bg-card p-4 sm:p-5">
    <div className="flex flex-wrap items-center justify-between gap-3 border-b border-border pb-4">
      <h2 className="text-sm font-semibold">{title}</h2>
      <RangeSwitch value={range} onChange={onRangeChange} />
    </div>
    {loading ? <div className="flex h-[300px] items-center justify-center"><LoaderCircle className="size-5 animate-spin text-muted-foreground" /></div>
      : error ? <div className="flex h-[300px] items-center justify-center text-sm text-destructive">{error}</div>
      : children}
  </section>;
}

function ModelChart({ data }: { data: DashboardResponse }) {
  const totals = useMemo(() => {
    const result: Record<string, number> = {};
    for (const bucket of data.buckets) for (const [model, count] of Object.entries(bucket.models)) result[model] = (result[model] || 0) + count;
    return Object.entries(result).sort((a, b) => b[1] - a[1]);
  }, [data]);
  const models = totals.slice(0, 4).map(([model]) => model);
  if (totals.length > 4) models.push("其他模型");
  const max = Math.max(1, ...data.buckets.map((bucket) => Object.values(bucket.models).reduce((sum, count) => sum + count, 0)));
  const allEmpty = totals.length === 0;
  return <div className="pt-4">
    <div className="flex min-h-8 flex-wrap justify-end gap-x-4 gap-y-1 text-xs text-muted-foreground">
      {models.map((model, index) => <span key={model} className="inline-flex items-center gap-1.5"><span className="size-2.5 rounded-sm" style={{ backgroundColor: modelColors[index] }} />{model}</span>)}
    </div>
    {allEmpty ? <div className="flex h-[252px] items-center justify-center text-sm text-muted-foreground">该时段暂无调用记录</div> :
      <div className="overflow-x-auto pb-1">
        <div className="flex h-[252px] min-w-[640px] gap-1.5 border-b border-border pt-4">
          {data.buckets.map((bucket, index) => {
            const other = Object.entries(bucket.models).filter(([model]) => !models.includes(model)).reduce((sum, [, count]) => sum + count, 0);
            const counts = models.map((model) => model === "其他模型" ? other : bucket.models[model] || 0);
            const total = counts.reduce((sum, count) => sum + count, 0);
            return <div key={bucket.time} className="flex min-w-0 flex-1 flex-col items-center justify-end" title={`${bucket.time} · ${total} 次`}>
              <div className="flex w-full max-w-10 flex-col-reverse overflow-hidden rounded-t-sm" style={{ height: `${Math.max(0, total / max * 200)}px` }}>
                {counts.map((count, colorIndex) => count > 0 && <div key={models[colorIndex]} style={{ height: `${count / total * 100}%`, backgroundColor: modelColors[colorIndex] }} />)}
              </div>
              <span className="mt-2 h-6 whitespace-nowrap text-[10px] text-muted-foreground">{index % (data.range === "24h" ? 3 : data.range === "30d" ? 5 : 1) === 0 ? axisLabel(bucket.time, data.range) : ""}</span>
            </div>;
          })}
        </div>
      </div>}
  </div>;
}

function CallsChart({ data }: { data: DashboardResponse }) {
  const success = data.buckets.reduce((sum, bucket) => sum + bucket.success, 0);
  const failed = data.buckets.reduce((sum, bucket) => sum + bucket.failed, 0);
  const max = Math.max(1, ...data.buckets.map((bucket) => Math.max(bucket.success, bucket.failed)));
  return <div className="pt-4">
    <div className="flex min-h-8 justify-end gap-4 text-xs text-muted-foreground">
      <span className="flex items-center gap-1.5"><span className="size-2.5 rounded-sm bg-teal-500" />成功 {success}</span>
      <span className="flex items-center gap-1.5"><span className="size-2.5 rounded-sm bg-rose-500" />失败 {failed}</span>
    </div>
    {success + failed === 0 ? <div className="flex h-[252px] items-center justify-center text-sm text-muted-foreground">该时段暂无调用记录</div> :
      <div className="overflow-x-auto pb-1">
        <div className="flex h-[252px] min-w-[640px] gap-1.5 border-b border-border pt-4">
          {data.buckets.map((bucket, index) => <div key={bucket.time} className="flex min-w-0 flex-1 flex-col items-center justify-end" title={`${bucket.time} · 成功 ${bucket.success} / 失败 ${bucket.failed}`}>
            <div className="flex h-[200px] w-full max-w-10 items-end justify-center gap-0.5">
              <div className="w-1/2 rounded-t-sm bg-teal-500" style={{ height: `${bucket.success / max * 100}%` }} />
              <div className="w-1/2 rounded-t-sm bg-rose-500" style={{ height: `${bucket.failed / max * 100}%` }} />
            </div>
            <span className="mt-2 h-6 whitespace-nowrap text-[10px] text-muted-foreground">{index % (data.range === "24h" ? 3 : data.range === "30d" ? 5 : 1) === 0 ? axisLabel(bucket.time, data.range) : ""}</span>
          </div>)}
        </div>
      </div>}
  </div>;
}

function PoolHealth({ accounts }: { accounts?: DashboardResponse["accounts"] }) {
  const [stats, setStats] = useState<AccountHealthStats>();
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    let stopped = false;
    let busy = false;
    const update = async () => {
      if (document.hidden || busy) return;
      busy = true;
      try {
        const data = await fetchAccountHealth();
        if (!stopped) { setStats(data); setFailed(false); }
      } catch {
        if (!stopped) { setStats(undefined); setFailed(true); }
      } finally {
        busy = false;
      }
    };
    void update();
    const timer = window.setInterval(update, 15000);
    document.addEventListener("visibilitychange", update);
    return () => {
      stopped = true;
      window.clearInterval(timer);
      document.removeEventListener("visibilitychange", update);
    };
  }, []);
  const total = stats?.total ?? accounts?.total;
  const uncounted = stats?.uncounted_quota ?? accounts?.unknown_quota;
  const remaining = stats?.remaining_quota ?? accounts?.remaining_quota;
  const metrics = [
    ["可用账号 / 总数", stats ? `${stats.available.toLocaleString()} / ${total?.toLocaleString() ?? "—"}` : "—", "符合普通生图条件且仍有空闲槽位的账号 / 全部账号", Users, "bg-sky-100 text-sky-700"],
    [uncounted ? "已知剩余额度" : "剩余图片额度", uncounted && uncounted === total ? "—" : remaining, "全池已知图片额度，不含额度未知及不限额账号", Coins, "bg-cyan-100 text-cyan-700"],
    ["使用中账号", stats?.in_use, "正在占用生图槽位的账号", Activity, "bg-indigo-100 text-indigo-700"],
    ["空闲并发槽位", stats?.free_slots, "普通生图当前可用的并发数", Layers, "bg-teal-100 text-teal-700"],
    ["今日生图成功率", stats?.completed ? `${(stats.success * 100 / stats.completed).toFixed(1)}%` : "—",
      `今日生图和编辑请求：${stats?.success ?? 0} / ${stats?.completed ?? 0}，部分成功计为成功`, CheckCircle2, "bg-emerald-100 text-emerald-700"],
    ["刷新失败", stats?.refresh_failed, "最近一次刷新失败的账号", AlertCircle, "bg-rose-100 text-rose-700"],
  ] as const;
  return (
    <section aria-label="号池实时状态">
      {failed && <p role="status" className="mb-2 text-xs text-amber-600">统计暂不可用</p>}
      <dl className="grid grid-cols-2 gap-3 md:grid-cols-3 xl:grid-cols-6">
        {metrics.map(([label, value, title, Icon, tone]) => (
          <div key={label} title={title} className="min-h-[110px] min-w-0 rounded-md border border-border bg-card p-3 sm:p-4">
            <dt className="flex min-h-9 items-start justify-between gap-1 text-xs text-muted-foreground">
              <span>{label}</span>
              <span className={`grid size-8 shrink-0 place-items-center rounded-full sm:size-9 ${tone}`}>
                <Icon aria-hidden="true" className="size-4" />
              </span>
            </dt>
            <dd className="mt-2 break-words text-xl font-semibold tabular-nums sm:text-2xl">
              {typeof value === "number" ? value.toLocaleString() : value ?? "—"}
            </dd>
          </div>
        ))}
      </dl>
    </section>
  );
}

export default function HomePage() {
  const { session, isCheckingAuth } = useAuthGuard(["admin"]);
  const [modelRange, setModelRange] = useState<DashboardRange>("30d");
  const [callsRange, setCallsRange] = useState<DashboardRange>("24h");
  const model = useDashboardRange(modelRange, !!session && session.role === "admin");
  const calls = useDashboardRange(callsRange, !!session && session.role === "admin");
  const accounts = model.data?.accounts;

  if (isCheckingAuth || !session || session.role !== "admin") return <div className="flex min-h-[40vh] items-center justify-center"><LoaderCircle className="size-5 animate-spin text-muted-foreground" /></div>;

  return <div className="space-y-5 py-6 sm:py-8">
    <PoolHealth accounts={accounts} />
    <ChartPanel title="模型请求分布" range={modelRange} onRangeChange={setModelRange} loading={model.loading} error={model.error}>
      {model.data && <ModelChart data={model.data} />}
    </ChartPanel>
    <ChartPanel title="调用趋势" range={callsRange} onRangeChange={setCallsRange} loading={calls.loading} error={calls.error}>
      {calls.data && <CallsChart data={calls.data} />}
    </ChartPanel>
  </div>;
}
