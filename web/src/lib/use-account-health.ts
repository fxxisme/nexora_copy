"use client";

import { useEffect, useState } from "react";
import { fetchAccountHealth, type AccountHealthStats } from "@/lib/api";

export function quotaDisplay(remaining: number | undefined, active: number | undefined, unknown: number, unlimited: number) {
  if (remaining == null || active == null) return "—";
  if (unlimited > 0) return "∞";
  if (unknown > 0 && active === unknown) return "—";
  return remaining.toLocaleString();
}

export function queueBreakdown(stats?: AccountHealthStats) {
  return stats?.queued == null ? "排队统计暂不可用" : `当前实例 · 等待账号 ${stats.account_queued} · 等待代理出口 ${stats.proxy_queued} · 后台待执行 ${stats.task_queued}`;
}

export function useAccountHealth() {
  const [stats, setStats] = useState<AccountHealthStats>();
  const [updatedAt, setUpdatedAt] = useState(0);
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    let stopped = false;
    let busy = false;
    const update = async () => {
      if (document.hidden || busy) return;
      busy = true;
      try {
        const started = Date.now();
        const data = await fetchAccountHealth();
        if (!stopped) { setStats(data); setUpdatedAt(started); setFailed(false); }
      } catch {
        if (!stopped) { setStats(undefined); setFailed(true); }
      } finally {
        busy = false;
      }
    };
    void update();
    const timer = window.setInterval(update, 5000);
    document.addEventListener("visibilitychange", update);
    return () => {
      stopped = true;
      window.clearInterval(timer);
      document.removeEventListener("visibilitychange", update);
    };
  }, []);
  return { stats, failed, updatedAt };
}
