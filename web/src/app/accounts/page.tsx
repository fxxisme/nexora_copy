"use client";

import { useEffect, useMemo, useRef, useState } from "react";
import {
  Ban,
  CheckCircle2,
  ChevronLeft,
  ChevronRight,
  CircleAlert,
  CircleOff,
  Copy,
  Download,
  Eye,
  EyeOff,
  LayoutGrid,
  KeyRound,
  LoaderCircle,
  MoreHorizontal,
  Pencil,
  RefreshCw,
  Rows3,
  Search,
  Trash2,
  UserRound,
  UsersRound,
} from "lucide-react";
import { toast } from "sonner";

import { DateRangeFilter } from "@/components/date-range-filter";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import {
  accountRepairStartedKey,
  deleteAccounts,
  deleteUnidentifiedAccount,
  fetchAccountGroups,
  fetchAccountRefreshProgress,
  fetchAccounts,
  fetchSelectedAccounts,
  type AccountStats,
  fetchAccountEmails,
  fetchAccountPage,
  type AccountPage,
  fetchAccountMFACode,
  fetchModels,
  fetchProxyGroups,
  startAccountRefresh,
  updateAccount,
  updateAccountsGroup,
  updateAccountsStatus,
  type Account,
  type AccountGroup,
  type AccountImportStream,
  type AccountRefreshProgress,
  type AccountStatus,
  type AccountStatusReason,
  type Model,
  type ProxyGroup,
} from "@/lib/api";
import { useAccountHealth, quotaDisplay } from "@/lib/use-account-health";
import { useAuthGuard } from "@/lib/use-auth-guard";
import { cn } from "@/lib/utils";

import { AccountImportDialog } from "./components/account-import-dialog";
import { AccountGroupsDialog } from "./components/account-groups-dialog";

function emailKey(email: string | null | undefined) {
  return email?.trim().toLowerCase() ?? "";
}

const accountStatusLabels: Record<AccountStatus, string> = {
  active: "正常", limited: "限流", abnormal: "异常", banned: "封号", disabled: "禁用",
};

const accountReasonLabels: Record<AccountStatusReason, string> = {
  account_deactivated: "账号已停用",
  identity_verification: "身份验证未完成",
  authorization_invalid: "授权失效",
  invalid_client: "OAuth 客户端认证失败（invalid_client）",
  image_quota_exhausted: "图片额度耗尽",
  rate_limited: "请求受限",
  model_unavailable: "默认对话模型不可用",
};

const accountStatusOptions: { label: string; value: AccountStatus | "all" }[] = [
  { label: "默认状态", value: "all" },
  ...(Object.keys(accountStatusLabels) as AccountStatus[]).map((value) => ({ value, label: accountStatusLabels[value] })),
];

const trialFilterOptions = [
  { label: "全部优惠", value: "all" },
  { label: "有优惠资格", value: "offer" },
  { label: "Team 优惠资格", value: "team-offer" },
  { label: "一个月免费", value: "eligible" },
  { label: "折扣券", value: "discount" },
  { label: "无优惠", value: "not-eligible" },
  { label: "已订阅", value: "subscribed" },
  { label: "未判定", value: "unknown" },
] as const;

const metricCards = [
  { key: "total", label: "账户总数", color: "text-stone-900", icon: UserRound },
  { key: "active", label: "正常账户", color: "text-emerald-600", icon: CheckCircle2 },
  { key: "limited", label: "限流账户", color: "text-orange-500", icon: CircleAlert },
  { key: "abnormal", label: "异常账户", color: "text-rose-500", icon: CircleOff },
  { key: "banned", label: "封号账户", color: "text-red-700", icon: Ban },
  { key: "disabled", label: "禁用账户", color: "text-stone-500", icon: Ban },
  { key: "quota", label: "剩余额度", color: "text-blue-500", icon: RefreshCw },
] as const;

function AccountHealth({ account, view }: { account: Account; view: "card" | "table" }) {
  const reason = account.status_reason && accountReasonLabels[account.status_reason];
  const refreshError = account.last_refresh_error !== reason && account.last_refresh_error;
  const lastError = account.last_error !== reason && account.last_error !== refreshError && account.last_error;
  if (view === "card" && !reason && !refreshError && !lastError) {
    return null;
  }

  return (
    <div className="mt-2 space-y-0.5 whitespace-normal break-words text-xs leading-5 tabular-nums text-muted-foreground">
      {reason && <div className="font-medium text-foreground">状态原因：{reason}</div>}
      {view === "table" && <div>最近刷新：{account.last_refresh_at ? formatDateTime(account.last_refresh_at) : "—"}</div>}
      {refreshError && <div className="text-amber-600">刷新失败：{refreshError}</div>}
      {view === "table" && <div>最近成功：{account.last_success_at ? formatDateTime(account.last_success_at) : "—"}</div>}
      {lastError && (
        <div>最近错误：{lastError} <span className="inline-block">{formatDateTime(account.last_error_at)}</span></div>
      )}
    </div>
  );
}

function isConfirmedZero(account: Account) {
  return account.quota === 0 && !account.image_quota_unknown && !!account.quota_confirmed_at;
}

function isUnlimitedImageQuotaAccount(account: Account) {
  const type = account.type?.toLowerCase();
  return (type === "pro" || type === "prolite") && !isConfirmedZero(account);
}

function imageQuotaUnknown(account: Account) {
  return Boolean(account.image_quota_unknown);
}

function formatCompact(value: number) {
  if (value >= 1000) {
    return `${(value / 1000).toFixed(1)}k`;
  }
  return String(value);
}

function formatQuota(account: Account) {
  if (isConfirmedZero(account) && account.status === "active") return "0 · 暂停分配";
  if (isUnlimitedImageQuotaAccount(account)) {
    return "∞";
  }
  if (imageQuotaUnknown(account)) {
    return account.last_confirmed_quota == null ? "未知" : `未知 · 上次确认剩 ${account.last_confirmed_quota} 张`;
  }
  return String(Math.max(0, account.quota));
}

function formatRestoreAt(value?: string | null) {
  if (!value) {
    return { absolute: "—", relative: "" };
  }

  const date = new Date(value);
  if (Number.isNaN(date.getTime())) {
    return { absolute: value, relative: "" };
  }

  const diffMs = Math.max(0, date.getTime() - Date.now());
  const totalHours = Math.ceil(diffMs / (1000 * 60 * 60));
  const days = Math.floor(totalHours / 24);
  const hours = totalHours % 24;
  const relative = diffMs > 0 ? `剩余 ${days}d ${hours}h` : "已到恢复时间";

  const pad = (num: number) => String(num).padStart(2, "0");
  const absolute = `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())} ${pad(
    date.getHours(),
  )}:${pad(date.getMinutes())}:${pad(date.getSeconds())}`;

  return { absolute, relative };
}

function formatDateTime(value?: string | null) {
  if (!value) return "—";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  const pad = (num: number) => String(num).padStart(2, "0");
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())} ${pad(date.getHours())}:${pad(date.getMinutes())}`;
}

function canCopyMFACode(account: Account) {
  return account.mfa_status === "pending" || (account.mfa_status === "enabled" && Boolean(account.mfa_secret?.trim()));
}

function formatAccountCredentials(account: Account) {
  return `${account.email ?? ""}----${account.password ?? ""}----${account.mfa_secret ?? ""}`;
}

function downloadAccounts(accounts: Account[], format: "txt" | "json" | "credentials") {
  const content = format === "json"
    ? JSON.stringify(accounts, null, 2)
    : accounts.map((account) => format === "credentials" ? formatAccountCredentials(account) : account.access_token).join("\n") + "\n";
  const blob = new Blob([content], { type: format === "json" ? "application/json" : "text/plain;charset=utf-8" });
  const url = URL.createObjectURL(blob);
  const link = document.createElement("a");
  link.href = url;
  link.download = format === "credentials" ? `account-credentials-${Date.now()}.txt` : `accounts-${Date.now()}.${format}`;
  link.click();
  URL.revokeObjectURL(url);
}

function displayAccountType(account: Account) {
  return account.type || "Free";
}

function displayAccountSource(account: Account) {
  return String(account.source_type || "web").toLowerCase() === "codex" ? "Codex" : "Web";
}

function proxyAssignmentLabel(assignment: string, groups: ProxyGroup[]) {
  if (!assignment) return "默认出口";
  if (assignment === "direct") return "直连";
  if (assignment.startsWith("group:")) {
    const groupID = assignment.slice(6);
    return groups.find((group) => group.id === groupID)?.name ?? "代理组已移除";
  }
  return "自定义代理";
}

function accountProxyLabel(account: Account, groups: ProxyGroup[], accountGroups: AccountGroup[]) {
  const group = accountGroups.find((item) => item.id === account.group_id);
  const assignment = account.proxy?.trim() || (group?.enabled ? group.proxy : "");
  const label = proxyAssignmentLabel(assignment ?? "", groups);
  return group ? `${group.name} · ${label}` : account.group_id ? `账号组已移除 · ${label}` : label;
}

function RefreshTokenBadge({ account }: { account: Account }) {
  const saved = account.has_refresh_token;
  if (saved == null) return null;
  const invalid = saved && account.refresh_token_issue === "invalid";
  const retry = saved && account.refresh_token_issue === "retry";
  const label = !saved ? "RT 缺失" : invalid ? "RT 已失效" : retry ? "RT 待复查" : "RT 已保存";
  return (
    <Badge
      variant="outline"
      className={cn("rounded-md font-medium", !saved || invalid || retry
        ? "border-amber-200 bg-amber-50 text-amber-800"
        : "border-emerald-200 bg-emerald-50 text-emerald-700")}
      title={!saved || invalid ? `${label}，修复任务会自动尝试重新授权；无可用登录方式时需本人授权` : retry
        ? "上次刷新未确认，保留原令牌等待复查"
        : "已保存刷新令牌，未校验当前有效性"}
    >
      {label}
    </Badge>
  );
}

function TrialBadge({ account }: { account: Account }) {
  if (!account.trial_state) return null;
  const label = account.trial_promo_label || (account.trial_state === "unknown" ? "优惠未判定" : account.trial_state === "subscribed" ? "已订阅" : "无优惠");
  return (
    <Badge
      variant="outline"
      title={account.trial_checked_at ? `优惠检查：${formatDateTime(account.trial_checked_at)}` : undefined}
      className={cn(
        "rounded-md font-medium",
        account.trial_state === "eligible" && "border-emerald-200 bg-emerald-50 text-emerald-700",
        account.trial_state === "discount" && "border-amber-200 bg-amber-50 text-amber-700",
        account.trial_state === "unknown" && "text-muted-foreground",
      )}
    >
      {label}
    </Badge>
  );
}

const TYPE_BADGE_CLASS: Record<string, string> = {
  Free: "border-stone-200 bg-stone-50 text-stone-700",
  Plus: "border-blue-200 bg-blue-50 text-blue-700",
  pro: "border-violet-200 bg-violet-50 text-violet-700",
  prolite: "border-emerald-200 bg-emerald-50 text-emerald-700",
};

const SOURCE_BADGE_CLASS: Record<"Web" | "Codex", string> = {
  Web: "border-stone-200 bg-stone-50 text-stone-600",
  Codex: "border-cyan-200 bg-cyan-50 text-cyan-700",
};

const STATUS_BADGE_CLASS: Record<AccountStatus, string> = {
  active: "border-emerald-200 bg-emerald-50 text-emerald-700",
  limited: "border-amber-200 bg-amber-50 text-amber-700",
  abnormal: "border-rose-200 bg-rose-50 text-rose-700",
  banned: "border-red-300 bg-red-100 text-red-800",
  disabled: "border-stone-200 bg-stone-100 text-stone-600",
};

function quotaReferenceBaseline(account: Account) {
  const baseline = account.image_quota_baseline;
  return typeof baseline === "number" && Number.isFinite(baseline) && baseline >= 0
    ? Math.max(baseline, account.quota)
    : Math.max(0, account.quota);
}

function accountWindowStats(account: Account, now: number) {
  if (!account.window_started_at) return null;
  const resetAt = account.window_reset_at ? Date.parse(account.window_reset_at) : NaN;
  if (Number.isFinite(resetAt) && now >= resetAt) {
    return { success: 0, fail: 0 };
  }
  return { success: Math.max(0, account.window_success ?? 0), fail: Math.max(0, account.window_fail ?? 0) };
}

function PillProgress({ percent, segments = 15 }: { percent: number; segments?: number }) {
  const clamped = Math.max(0, Math.min(100, percent));
  const filled = Math.round((clamped / 100) * segments);
  return (
    <div className="flex gap-[3px]" role="progressbar" aria-label="参考剩余额度" aria-valuemin={0} aria-valuemax={100} aria-valuenow={clamped}>
      {Array.from({ length: segments }).map((_, i) => (
        <span key={i} className={cn("h-2 flex-1 rounded-full transition-colors", i < filled ? "bg-emerald-500" : "bg-amber-400/75")} />
      ))}
    </div>
  );
}

function HealthPills({
  success,
  fail,
  segments = 14,
}: {
  success: number;
  fail: number;
  segments?: number;
}) {
  const total = success + fail;
  const successCount = total > 0 ? Math.round((success / total) * segments) : 0;
  const failCount = total > 0 ? segments - successCount : 0;
  const idleCount = total > 0 ? 0 : segments;
  return (
    <div className="flex gap-[3px]" aria-label={`成功 ${success} / 失败 ${fail}`}>
      {Array.from({ length: successCount }).map((_, i) => (
        <span key={`s${i}`} className="h-1.5 flex-1 rounded-full bg-emerald-500/85" />
      ))}
      {Array.from({ length: failCount }).map((_, i) => (
        <span key={`f${i}`} className="h-1.5 flex-1 rounded-full bg-rose-500/80" />
      ))}
      {Array.from({ length: idleCount }).map((_, i) => (
        <span key={`i${i}`} className="h-1.5 flex-1 rounded-full bg-secondary" />
      ))}
    </div>
  );
}

function AccountCard({
  account,
  statsNow,
  proxyLabel,
  selected,
  onSelectChange,
  onEdit,
  onRefresh,
  onToggleStatus,
  onDelete,
  onCopyCredentials,
  onCopyMFACode,
  isRefreshing,
  isDeleting,
  isUpdating,
}: {
  account: Account;
  statsNow: number;
  proxyLabel: string;
  selected: boolean;
  onSelectChange: (v: boolean) => void;
  onEdit: () => void;
  onRefresh: () => void;
  onToggleStatus: () => void;
  onDelete: () => void;
  onCopyCredentials: () => void;
  onCopyMFACode: () => void;
  isRefreshing: boolean;
  isDeleting: boolean;
  isUpdating: boolean;
}) {
  const typeName = displayAccountType(account);
  const sourceName = displayAccountSource(account);
  const typeAvatar = (typeName[0] || "?").toUpperCase();
  const isUnlimited = isUnlimitedImageQuotaAccount(account);
  const isUnknown = imageQuotaUnknown(account);
  const maxQuota = quotaReferenceBaseline(account);
  const remainingPct = isUnlimited ? 100 : isUnknown || maxQuota === 0 ? 0 : Math.max(0, Math.min(100, Math.round((account.quota / maxQuota) * 100)));
  const windowStats = accountWindowStats(account, statsNow);

  return (
    <div
      className={cn(
        "group flex flex-col rounded-lg border border-border bg-card p-4 transition hover:border-primary/40",
        selected && "border-primary/60 ring-1 ring-primary/20",
      )}
    >
      <div className="flex items-center gap-3">
        <Checkbox
          disabled={!emailKey(account.email)}
          checked={selected}
          onCheckedChange={(c) => onSelectChange(Boolean(c))}
        />
        <div className="grid size-9 shrink-0 place-items-center rounded-full bg-gradient-to-br from-primary/25 to-primary/5 text-sm font-semibold text-primary">
          {typeAvatar}
        </div>
        <div className="flex flex-1 flex-wrap items-center gap-1.5">
          <Badge
            variant="outline"
            className={cn("rounded-md font-medium", TYPE_BADGE_CLASS[typeName] ?? TYPE_BADGE_CLASS.Free)}
          >
            {typeName}
          </Badge>
          <Badge
            variant="outline"
            className={cn("rounded-md font-medium", SOURCE_BADGE_CLASS[sourceName])}
          >
            {sourceName}
          </Badge>
          <Badge
            variant="outline"
            className={cn("rounded-md font-medium", STATUS_BADGE_CLASS[account.status])}
          >
            {accountStatusLabels[account.status]}
          </Badge>
          <TrialBadge account={account} />
          {account.is_signup_token ? <Badge variant="outline">注册令牌</Badge> : null}
          {account.mfa_status ? (
            <Badge variant="outline" title={account.mfa_status === "pending" ? "验证码确认尚未成功" : undefined}>
              2FA {account.mfa_status === "enabled" ? "已启用" : account.mfa_status === "pending" ? "待确认" : "失败"}
            </Badge>
          ) : null}
          <RefreshTokenBadge account={account} />
        </div>
      </div>

      <div className="mt-3 truncate text-[15px] font-semibold text-foreground" title={account.email ?? ""}>
        {account.email || `未识别邮箱 #${account.id}`}
      </div>

      <dl className="mt-2 space-y-1 text-xs text-muted-foreground">
        {[
          { label: "创建时间", value: account.created_at },
          { label: "更新时间", value: account.updated_at },
          { label: "恢复时间", value: account.restore_at },
        ].map(({ label, value }) => (
          <div key={label} className="flex items-center gap-2">
            <dt className="shrink-0">{label}:</dt>
            <dd className="font-data tabular-nums">
              {value ? <time dateTime={value}>{formatDateTime(value)}</time> : "—"}
            </dd>
          </div>
        ))}
      </dl>
      <AccountHealth account={account} view="card" />

      <div className="mt-1.5 flex flex-wrap items-center gap-x-3 gap-y-1 text-[11px] text-muted-foreground">
        <span>出口：{proxyLabel}</span>
        <button type="button" onClick={onCopyCredentials} title="复制账号----密码----2FA 密钥" className="inline-flex items-center gap-1 hover:text-foreground">
          <Copy className="size-3" /> 账号凭据
        </button>
        {canCopyMFACode(account) ? (
          <button type="button" onClick={onCopyMFACode} title="复制当前 2FA 验证码" className="inline-flex items-center gap-1 hover:text-foreground">
            <KeyRound className="size-3" /> 验证码
          </button>
        ) : null}
      </div>

      <div className="mt-2.5 flex items-center gap-3 text-xs" title="当前额度窗口内的调用统计">
        <span className="inline-flex items-center gap-1">
          <span className="size-1.5 rounded-full bg-emerald-500" />
          <span className="text-muted-foreground">成功</span>
          <span className="font-data tabular-nums font-semibold text-emerald-600">{windowStats?.success ?? "—"}</span>
        </span>
        <span className="inline-flex items-center gap-1">
          <span className="size-1.5 rounded-full bg-rose-500" />
          <span className="text-muted-foreground">失败</span>
          <span className="font-data tabular-nums font-semibold text-rose-500">{windowStats?.fail ?? "—"}</span>
        </span>
      </div>

      <div className="mt-3 space-y-1.5">
        <div className="font-data text-[10px] font-semibold tracking-[0.18em] uppercase text-muted-foreground" title="按当前额度窗口内的成功和失败次数计算">
          健康状态
        </div>
        <HealthPills success={windowStats?.success ?? 0} fail={windowStats?.fail ?? 0} />
      </div>

      <div className="mt-3 space-y-1.5">
        <div className="flex items-baseline justify-between">
          <span className="font-data text-[10px] font-semibold tracking-[0.18em] uppercase text-muted-foreground">
            剩余额度
          </span>
          <span className="font-data tabular-nums text-xs">
            {isUnlimited ? (
              <span className="font-semibold text-emerald-600">∞</span>
            ) : isConfirmedZero(account) ? (
              <span title="已确认图片额度为零，暂不分配生图任务" className="text-muted-foreground">{formatQuota(account)}</span>
            ) : isUnknown ? (
              <span className="text-muted-foreground" title={account.quota_confirmed_at ? formatDateTime(account.quota_confirmed_at) : undefined}>{formatQuota(account)}</span>
            ) : (
              <span title="参考百分比：以同一重置窗口内读取到的最高剩余次数为基准；上游未提供真实总额度。">
                <span className="font-semibold text-foreground">{remainingPct}%</span>
                <span className="mx-1 text-muted-foreground">·</span>
                <span className="text-muted-foreground">{account.quota}/{maxQuota}</span>
              </span>
            )}
          </span>
        </div>
        {!isUnknown || isUnlimited ? <PillProgress percent={remainingPct} /> : null}
      </div>

      <div className="mt-4 flex items-center gap-0.5 border-t border-border/60 pt-2.5 text-muted-foreground">
        <button
          type="button"
          className="cursor-pointer rounded-md p-1.5 transition hover:bg-secondary hover:text-foreground disabled:opacity-50"
          onClick={onEdit}
          disabled={isUpdating || !emailKey(account.email)}
          title="编辑账号"
        >
          <Pencil className="size-4" />
        </button>
        <button
          type="button"
          className="cursor-pointer rounded-md p-1.5 transition hover:bg-secondary hover:text-foreground disabled:opacity-50"
          onClick={onRefresh}
          disabled={isRefreshing || !emailKey(account.email)}
          title="刷新额度"
        >
          <RefreshCw className={cn("size-4", isRefreshing && "animate-spin")} />
        </button>
        <button
          type="button"
          className="cursor-pointer rounded-md p-1.5 transition hover:bg-secondary hover:text-foreground disabled:opacity-50"
          onClick={onToggleStatus}
          disabled={isUpdating || !emailKey(account.email)}
          title={account.status === "disabled" ? "启用账号" : "禁用账号"}
          aria-label={account.status === "disabled" ? "启用账号" : "禁用账号"}
        >
          {account.status === "disabled" ? <CheckCircle2 className="size-4" /> : <Ban className="size-4" />}
        </button>
        <button
          type="button"
          className="ml-auto cursor-pointer rounded-md p-1.5 transition hover:bg-rose-50 hover:text-rose-500 disabled:opacity-50"
          onClick={onDelete}
          disabled={isDeleting || (!emailKey(account.email) && !account.id)}
          title="删除"
        >
          <Trash2 className="size-4" />
        </button>
      </div>
    </div>
  );
}

function AccountsPageContent() {
  const didLoadRef = useRef(false);
  const accountsLoadVersionRef = useRef(0);
  const [statsNow, setStatsNow] = useState(() => Date.now());
  useEffect(() => {
    const timer = window.setInterval(() => setStatsNow(Date.now()), 30_000);
    return () => window.clearInterval(timer);
  }, []);
  const [availableModels, setAvailableModels] = useState<Model[]>([]);
  const [isLoadingModels, setIsLoadingModels] = useState(true);
  const [modelsError, setModelsError] = useState("");
  const [selectedIds, setSelectedIds] = useState<string[]>([]);
  const selectionVersion = useRef(0);
  const [selecting, setSelecting] = useState(false);
  const selectedSet = useMemo(() => new Set(selectedIds), [selectedIds]);
  const cancelPendingSelection = () => {
    selectionVersion.current++;
    setSelecting(false);
  };
  const [query, setQuery] = useState("");
  const [typeFilter, setTypeFilter] = useState("all");
  const [statusFilter, setStatusFilter] = useState<AccountStatus | "all">("all");
  const [healthFilter, setHealthFilter] = useState("all");
  const [trialFilter, setTrialFilter] = useState<(typeof trialFilterOptions)[number]["value"]>("all");
  const [groupFilter, setGroupFilter] = useState("all");
  const [createdStartDate, setCreatedStartDate] = useState("");
  const [createdEndDate, setCreatedEndDate] = useState("");
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState("10");
  const [editingAccount, setEditingAccount] = useState<Account | null>(null);
  const [editStatus, setEditStatus] = useState<AccountStatus>("active");
  const [proxyGroups, setProxyGroups] = useState<ProxyGroup[]>([]);
  const [accountGroups, setAccountGroups] = useState<AccountGroup[]>([]);
  const [editAccountGroupID, setEditAccountGroupID] = useState("");
  const [editPassword, setEditPassword] = useState("");
  const [editMFASecret, setEditMFASecret] = useState("");
  const [showEditPassword, setShowEditPassword] = useState(false);
  const [showEditMFASecret, setShowEditMFASecret] = useState(false);
  const [editProxyMode, setEditProxyMode] = useState<"inherit" | "direct" | "group" | "custom">("inherit");
  const [editProxyGroupID, setEditProxyGroupID] = useState("");
  const [editProxyURL, setEditProxyURL] = useState("");
  const [isLoading, setIsLoading] = useState(true);
  const health = useAccountHealth();
  const [result, setResult] = useState<AccountPage & { queryKey: string; statsAt: number }>();
  const [failedQuery, setFailedQuery] = useState<string>();
  const statsCache = useRef<{ fetchedAt: number; data: AccountStats } | null>(null);
  const repairSync = useRef<{ running: boolean; failures: number; timer?: number }>({ running: false, failures: 0 });
  const filters = useMemo(() => {
    const end = createdEndDate || createdStartDate;
    const until = end ? new Date(`${end}T00:00:00`) : undefined;
    until?.setDate(until.getDate() + 1);
    return {
      page, page_size: Number(pageSize), type: typeFilter, status: statusFilter,
      trial: trialFilter, health: healthFilter, group_id: groupFilter, q: query.trim(),
      from_ms: createdStartDate ? new Date(`${createdStartDate}T00:00:00`).getTime() : undefined,
      until_ms: until?.getTime(),
    };
  }, [page, pageSize, typeFilter, statusFilter, healthFilter, trialFilter, groupFilter, query, createdStartDate, createdEndDate]);
  const latestFilters = useRef(filters);
  const queryKey = JSON.stringify(filters);
  const currentResult = result?.queryKey === queryKey ? result : undefined;
  const accounts = currentResult?.items ?? [];
  const failed = failedQuery === queryKey;
  const waiting = !currentResult && !failed;
  const [isRefreshing, setIsRefreshing] = useState(false);
  const [refreshProgress, setRefreshProgress] = useState<AccountRefreshProgress | null>(null);
  const [activeRefreshId, setActiveRefreshId] = useState<string | null>(null);
  const importStreamRef = useRef<AccountImportStream | null>(null);
  const [isDeleting, setIsDeleting] = useState(false);
  const [isUpdating, setIsUpdating] = useState(false);
  const [isBatchUpdating, setIsBatchUpdating] = useState(false);
  const [groupMenuOpen, setGroupMenuOpen] = useState(false);
  const [viewMode, setViewMode] = useState<"list" | "grid">("list");
  // 进度条最小显示时长：即便接口几十 ms 就返回，进度条也至少撑过一次完整滑动，
  // 避免出现"按钮 disabled 闪一下、进度条一闪而过"的视觉抖动。
  const [showProgress, setShowProgress] = useState(false);

  const copyMFACode = async (account: Account) => {
    if (!emailKey(account.email)) { toast.error("账号缺少邮箱，请重新导入以补全邮箱"); return; }
    try {
      const result = await fetchAccountMFACode(emailKey(account.email));
      await navigator.clipboard.writeText(result.code);
      toast.success(`2FA 验证码已复制，${result.expires_in} 秒后更新`);
    } catch {
      toast.error("获取 2FA 验证码失败");
    }
  };

  const copyCredentials = async (account: Account) => {
    try {
      await navigator.clipboard.writeText(formatAccountCredentials(account));
      toast.success("账号凭据已复制");
    } catch {
      toast.error("账号凭据复制失败，请检查浏览器剪贴板权限");
    }
  };

  // 持久化视图偏好
  useEffect(() => {
    const saved = window.localStorage.getItem("accounts.viewMode");
    if (saved === "list" || saved === "grid") {
      setViewMode(saved);
    } else if (window.matchMedia("(max-width: 639px)").matches) {
      setViewMode("grid");
    }
  }, []);

  useEffect(() => {
    const savedId = window.sessionStorage.getItem("accounts.importProgressId") ?? window.sessionStorage.getItem("accounts.refreshProgressId");
    if (savedId) {
      setActiveRefreshId(savedId);
      setIsRefreshing(true);
    }
  }, []);

  useEffect(() => {
    if (!activeRefreshId) return;
    let stopped = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const isImport = window.sessionStorage.getItem("accounts.importProgressId") === activeRefreshId;
    const stream = importStreamRef.current?.initial.progress_id === activeRefreshId ? importStreamRef.current : null;
    const finish = (progress: AccountRefreshProgress | null) => {
      const quotaSummary = `额度已确认 ${progress?.refreshed ?? 0} 个，额度未知 ${progress?.quota_unknown ?? 0} 个`;
      window.sessionStorage.removeItem("accounts.importProgressId");
      window.sessionStorage.removeItem("accounts.refreshProgressId");
      importStreamRef.current = null;
      setRefreshProgress(progress?.import ? null : progress);
      setActiveRefreshId(null);
      setIsRefreshing(false);
      void loadAccounts(true, true);
      if (!progress) {
        if (isImport) toast.info("导入进度已清理，请查看号池结果");
        else toast.error("任务进度已失效，请核对号池中的账号状态");
      } else if (progress.import) {
        const result = progress.import;
        const rtSummary = result.rt_provided != null && result.rt_written != null
          ? `提供 RT ${result.rt_provided} 个，新增或替换 RT ${result.rt_written} 个，`
          : "";
        const summary = `新增 ${result.added} 个，合并 ${result.merged} 个，${rtSummary}${quotaSummary}，刷新失败 ${progress.failed - result.invalid} 个${result.invalid ? `，无效记录 ${result.invalid} 条` : ""}`;
        if (result.error) toast.error(result.error);
        else if (progress.failed) toast.warning(summary);
        else if (progress.quota_unknown) toast.info(summary);
        else toast.success(summary);
      } else if (progress.failed > 0) {
        toast.error(`${quotaSummary}，失败 ${progress.failed} 个`);
      } else if (progress.quota_unknown) {
        toast.info(quotaSummary);
      } else {
        toast.success(quotaSummary);
      }
    };
    const poll = async () => {
      try {
        const progress = await fetchAccountRefreshProgress(activeRefreshId);
        if (stopped) return;
        if (progress.done) return finish(progress);
        setRefreshProgress(progress);
        timer = setTimeout(() => void poll(), 3000);
      } catch (error) {
        if (stopped) return;
        if (error instanceof Error && error.message === "progress not found") return finish(null);
        timer = setTimeout(() => void poll(), 5000);
      }
    };
    const watch = async () => {
      if (stream) {
        try {
          for await (const progress of stream.updates) {
            if (stopped) return;
            if (progress.done) return finish(progress);
            setRefreshProgress(progress);
          }
        } catch {
          // The import continues on the server. Resume by ID without resubmitting.
        }
      }
      if (!stopped) void poll();
    };
    void watch();
    return () => {
      stopped = true;
      if (timer) clearTimeout(timer);
      if (stream) void stream.updates.return(undefined).catch(() => {});
    };
  }, [activeRefreshId]);

  const loadAccounts = async (silent = false, reportError = false, reuseStats = false) => {
    const version = ++accountsLoadVersionRef.current;
    const sync = repairSync.current;
    window.clearTimeout(sync.timer);
    if (!reuseStats || sync.running) statsCache.current = null;
    if (!silent) {
      setIsLoading(true);
    }
    const requested = latestFilters.current;
    setFailedQuery(undefined);
    try {
      const cache = statsCache.current;
      const fresh = cache && Date.now() - cache.fetchedAt < 30_000 ? cache : undefined;
      const cached = fresh?.data;
      const statsAt = fresh?.fetchedAt ?? Date.now();
      const data = await fetchAccountPage(requested, cached);
      if (version !== accountsLoadVersionRef.current) return;
      sync.running = Boolean(data.repair_running);
      sync.failures = 0;
      if (sync.running) {
        statsCache.current = null;
      } else if (!cached) {
        const { summary, groups, types } = data;
        statsCache.current = { fetchedAt: statsAt, data: { summary, groups, types } };
      }
      setResult({ ...data, statsAt, queryKey: JSON.stringify({ ...requested, page: data.page }) });
      if (requested.page !== data.page) setPage(data.page);
    } catch (error) {
      if (version !== accountsLoadVersionRef.current) return;
      if (sync.running && ++sync.failures < 3 && silent && !reportError) return;
      setFailedQuery(JSON.stringify(requested));
      const message = error instanceof Error ? error.message : "加载账户失败";
      if (!silent || reportError) toast.error(`加载账户列表失败：${message}`);
    } finally {
      if (version === accountsLoadVersionRef.current) {
        setIsLoading(false);
        if (sync.running && sync.failures < 3 && !document.hidden) {
          sync.timer = window.setTimeout(() => {
            if (!document.hidden) void loadAccounts(true);
          }, sync.failures ? 5000 : 3000);
        }
      }
    }
  };

  const loadModels = async () => {
    setIsLoadingModels(true);
    setModelsError("");
    try {
      const data = await fetchModels();
      setAvailableModels(Array.isArray(data.data) ? data.data.filter((model) => Boolean(model.id)) : []);
    } catch (error) {
      setModelsError(error instanceof Error ? error.message : "加载模型列表失败");
    } finally {
      setIsLoadingModels(false);
    }
  };

  const copyModel = async (model: string) => {
    try {
      await navigator.clipboard.writeText(model);
      toast.success("模型名已复制");
    } catch {
      toast.error("复制模型名失败");
    }
  };

  // 进度条状态机：任一操作中立刻显示，操作结束后再保留 1.2s 让滑动动画走完一程，
  // 避免缓存命中（几十毫秒返回）时进度条一闪而过。
  useEffect(() => {
    const isActive = isLoading || isRefreshing || isDeleting;
    if (isActive) {
      setShowProgress(true);
      return;
    }
    const timer = setTimeout(() => setShowProgress(false), 1200);
    return () => clearTimeout(timer);
  }, [isLoading, isRefreshing, isDeleting]);

  useEffect(() => {
    if (didLoadRef.current) {
      return;
    }
    didLoadRef.current = true;
    void loadModels();
  }, []);

  useEffect(() => {
    const delay = latestFilters.current.q === filters.q ? 0 : 250;
    latestFilters.current = filters;
    cancelPendingSelection();
    const timer = window.setTimeout(() => void loadAccounts(false, false, true), delay);
    return () => {
      window.clearTimeout(timer);
      window.clearTimeout(repairSync.current.timer);
      accountsLoadVersionRef.current++;
    };
  }, [filters]);

  useEffect(() => {
    let timer: number | undefined;
    const refreshVisible = () => {
      window.clearTimeout(timer);
      if (!document.hidden) timer = window.setTimeout(() => void loadAccounts(true, true), 0);
    };
    const onStorage = (event: StorageEvent) => {
      if (event.key !== accountRepairStartedKey) return;
      repairSync.current.running = true;
      repairSync.current.failures = 0;
      refreshVisible();
    };
    window.addEventListener("storage", onStorage);
    window.addEventListener("focus", refreshVisible);
    document.addEventListener("visibilitychange", refreshVisible);
    return () => {
      window.clearTimeout(timer);
      window.removeEventListener("storage", onStorage);
      window.removeEventListener("focus", refreshVisible);
      document.removeEventListener("visibilitychange", refreshVisible);
    };
  }, []);

  useEffect(() => {
    void fetchProxyGroups().then((data) => setProxyGroups(data.groups)).catch(() => toast.error("加载代理组失败"));
    void fetchAccountGroups().then((data) => setAccountGroups(data.groups)).catch(() => toast.error("加载账号组失败"));
  }, []);

  const total = currentResult?.total ?? 0;
  const pageCount = Math.max(1, Math.ceil(total / Number(pageSize)));
  const safePage = currentResult?.page ?? 1;
  const startIndex = (safePage - 1) * Number(pageSize);
  const currentRows = accounts;
  const allCurrentSelected = currentRows.some((row) => emailKey(row.email)) && currentRows.filter((row) => emailKey(row.email)).every((row) => selectedSet.has(emailKey(row.email)));
  const stats = result?.summary ?? {total:0, active:0, limited:0, abnormal:0, banned:0, disabled:0, quota:0, pendingQuota:0, unlimited:0};
  const live = health.updatedAt > (result?.statsAt ?? 0) ? health.stats : undefined;
  const unknown = live?.unknown ?? stats.pendingQuota;
  const unlimited = live?.unlimited ?? stats.unlimited;
  const summary = { ...stats, quota: quotaDisplay(live?.remaining_quota ?? result?.summary.quota, live?.active ?? stats.active, unknown, unlimited) };
  const showUnknownQuota = () => {
    statsCache.current = null;
    setQuery("");
    setTypeFilter("all");
    setGroupFilter("all");
    setTrialFilter("all");
    setCreatedStartDate("");
    setCreatedEndDate("");
    setStatusFilter("active");
    setHealthFilter("unknown");
    setPage(1);
    if (statusFilter === "active" && healthFilter === "unknown" && page === 1 && !query && typeFilter === "all" && groupFilter === "all" && trialFilter === "all" && !createdStartDate && !createdEndDate) void loadAccounts(true);
  };
  const accountTypeOptions = [{label:"全部类型",value:"all"}, ...(result?.types ?? []).map(value => ({label:value,value}))];
  const selectedEmails = selecting ? [] : selectedIds;
  const selectAll = async (filtered: boolean) => {
    const version = ++selectionVersion.current;
    setSelecting(true);
    try {
      const { emails } = await fetchAccountEmails(filtered ? filters : undefined);
      if (version !== selectionVersion.current || filters !== latestFilters.current) return;
      setSelectedIds(prev => filtered ? Array.from(new Set([...prev, ...emails])) : emails);
    } catch {
      if (version === selectionVersion.current) toast.error("获取账号列表失败");
    } finally {
      if (version === selectionVersion.current) setSelecting(false);
    }
  };
  const exportRows = async (selected: boolean, format: "txt" | "json" | "credentials") => {
    try {
      if (selected && !selectedEmails.length) return;
      const { items } = await (selected ? fetchSelectedAccounts(selectedEmails) : fetchAccounts());
      if (!items.length) {
        toast.error("没有可导出的账号");
        return;
      }
      downloadAccounts(items, format);
    } catch { toast.error("导出账号失败"); }
  };

  const paginationItems = useMemo(() => {
    const items: (number | "...")[] = [];
    const start = Math.max(1, safePage - 1);
    const end = Math.min(pageCount, safePage + 1);

    if (start > 1) items.push(1);
    if (start > 2) items.push("...");
    for (let current = start; current <= end; current += 1) items.push(current);
    if (end < pageCount - 1) items.push("...");
    if (end < pageCount) items.push(pageCount);

    return items;
  }, [pageCount, safePage]);

  const handleDeleteEmails = async (emails: string[], unidentifiedID?: number) => {
    if (emails.length === 0 && !unidentifiedID) {
      toast.error("请先选择要删除的账户");
      return;
    }

    setIsDeleting(true);
    try {
      const data = unidentifiedID ? await deleteUnidentifiedAccount(unidentifiedID) : await deleteAccounts(emails);
      cancelPendingSelection();
      const removed = new Set(emails);
      setSelectedIds(prev => prev.filter(id => !removed.has(id)));
      await loadAccounts(true, true);
      toast.success(`删除 ${data.removed ?? 0} 个账户`);
    } catch (error) {
      const message = error instanceof Error ? error.message : "删除账户失败";
      toast.error(message);
    } finally {
      setIsDeleting(false);
    }
  };

  const deleteRow = (account: Account) => {
    const email = emailKey(account.email);
    return email ? handleDeleteEmails([email]) : handleDeleteEmails([], account.id);
  };

  const handleRefreshAccounts = async (emails?: string[]) => {
    if (emails && emails.length === 0) {
      toast.error("没有需要刷新的账户");
      return;
    }

    setIsRefreshing(true);
    setRefreshProgress(null);
    try {
      // An empty selection asks the server to select all eligible accounts
      // using current persisted statuses instead of the page's cached list.
      const started = await startAccountRefresh(emails ?? []);
      window.sessionStorage.setItem("accounts.refreshProgressId", started.progress_id);
      setActiveRefreshId(started.progress_id);
    } catch (error) {
      const message = error instanceof Error ? error.message : "刷新账户失败";
      toast.error(message);
      setIsRefreshing(false);
    }
  };

  const openEditDialog = (account: Account) => {
    if (!emailKey(account.email)) { toast.error("账号缺少邮箱，请重新导入以补全邮箱"); return; }
    setEditingAccount(account);
    setEditStatus(account.status);
    setEditAccountGroupID(account.group_id ?? "");
    setEditPassword("");
    setEditMFASecret("");
    setShowEditPassword(false);
    setShowEditMFASecret(false);
    const assignment = account.proxy?.trim() ?? "";
    setEditProxyMode(!assignment ? "inherit" : assignment === "direct" ? "direct" : assignment.startsWith("group:") ? "group" : "custom");
    setEditProxyGroupID(assignment.startsWith("group:") ? assignment.slice(6) : "");
    setEditProxyURL(assignment && assignment !== "direct" && !assignment.startsWith("group:") ? assignment : "");
  };

  const closeAccountEditor = () => {
    setEditMFASecret("");
    setEditPassword("");
    setEditingAccount(null);
  };

  const copySetupKey = async () => {
    const key = editMFASecret.trim();
    if (!key) return;
    try {
      await navigator.clipboard.writeText(key);
      toast.success("设置密钥已复制，请存入密码管理器");
    } catch {
      toast.error("复制失败，请检查剪贴板权限");
    }
  };

  const handleUpdateAccount = async () => {
    if (!editingAccount) {
      return;
    }

    if (editProxyMode === "group" && !editProxyGroupID) {
      toast.error("请选择代理组");
      return;
    }
    if (editProxyMode === "custom" && !editProxyURL.trim()) {
      toast.error("请填写代理地址");
      return;
    }
    const proxy = editProxyMode === "inherit" ? "" : editProxyMode === "direct" ? "direct" : editProxyMode === "group" ? `group:${editProxyGroupID}` : editProxyURL.trim();
    setIsUpdating(true);
    try {
      const data = await updateAccount(emailKey(editingAccount.email), {
        status: editStatus,
        group_id: editAccountGroupID,
        proxy,
        ...(editPassword !== "" ? { password: editPassword } : {}),
        ...(editMFASecret.trim() !== "" ? { mfa_secret: editMFASecret.trim() } : {}),
      });
      await loadAccounts(true, true);
      closeAccountEditor();
      if (editMFASecret.trim()) {
        const saved = data.item;
        if (saved?.mfa_secret?.trim()) toast.success("号池已保存设置密钥，本次保存未验证激活状态");
        else toast.warning("账号已更新，未确认设置密钥已保存");
      } else toast.success("账号信息已更新");
    } catch (error) {
      const message = error instanceof Error ? error.message : "更新账号失败";
      toast.error(message);
    } finally {
      setIsUpdating(false);
    }
  };

  const handleUpdateStatuses = async (emails: string[], status: "active" | "disabled") => {
    if (emails.length === 0) return;
    setIsBatchUpdating(true);
    try {
      const data = await updateAccountsStatus(emails, status);
      await loadAccounts(true, true);
      toast.success(`${status === "active" ? "启用" : "禁用"} ${data.updated} 个账号`);
    } catch (error) {
      toast.error(error instanceof Error ? error.message : "更新账号状态失败");
    } finally {
      setIsBatchUpdating(false);
    }
  };

  const handleAssignGroup = async (groupID: string) => {
    if (selectedEmails.length === 0) return;
    setIsBatchUpdating(true);
    try {
      const data = await updateAccountsGroup(selectedEmails, groupID);
      await loadAccounts(true, true);
      setGroupMenuOpen(false);
      toast.success(`已更新 ${data.updated} 个账号的分组`);
    } catch (error) {
      toast.error(error instanceof Error ? error.message : "批量分组失败");
    } finally {
      setIsBatchUpdating(false);
    }
  };

  const selectRows = (rows: Account[], checked: boolean) => {
    cancelPendingSelection();
    const emails = rows.map((row) => emailKey(row.email)).filter(Boolean);
    setSelectedIds((prev) => checked ? Array.from(new Set([...prev, ...emails])) : prev.filter((id) => !emails.includes(id)));
  };
  const toggleSelectAll = (checked: boolean) => selectRows(currentRows, checked);

  return (
    <>
      {/* 顶部进度条：任一刷新/删除操作期间显示，并保证至少滑过一程，
          避免缓存命中时一闪而过。1.5px 高度 + 主色渐变胶囊滑动。 */}
      {showProgress ? (
        <div
          aria-hidden
          className="pointer-events-none fixed inset-x-0 top-0 z-50 h-[3px] overflow-hidden bg-stone-100/40"
        >
          <div
            className="animate-top-progress absolute top-0 left-0 h-full w-1/3 rounded-full"
            style={{
              background:
                "linear-gradient(90deg, transparent 0%, oklch(0.55 0.18 258 / 0.95) 50%, transparent 100%)",
            }}
          />
        </div>
      ) : null}

      <section className="mt-4 border-b border-border pb-4 sm:mt-5">
        <h1 className="text-xl font-semibold">号池管理</h1>
      </section>

      {refreshProgress ? (
        <section className="space-y-2 py-2" aria-live="polite">
          <div className="flex flex-wrap items-center justify-between gap-2 text-sm">
            <span className="font-medium text-foreground">
              {refreshProgress.import
                ? refreshProgress.processed === refreshProgress.total ? "正在汇总导入结果" : "已入库，正在后台刷新额度和套餐"
                : refreshProgress.done ? "账号刷新完成" : "正在刷新账号"}
            </span>
            <span className="font-data tabular-nums text-muted-foreground">
              {refreshProgress.processed}/{refreshProgress.total} · 额度已确认 {refreshProgress.refreshed} · 额度未知 {refreshProgress.quota_unknown ?? 0} · 失败 {refreshProgress.failed}
            </span>
          </div>
          {refreshProgress.import && (
            <div className="text-xs text-muted-foreground">
              本批有效 {refreshProgress.total - (refreshProgress.import.invalid ?? 0)}
              {" · "}已有 {refreshProgress.import.existing} · 批内去重 {refreshProgress.import.duplicates}
              {!!refreshProgress.import.invalid && ` · 无效 ${refreshProgress.import.invalid}`}
            </div>
          )}
          <div className="h-1.5 overflow-hidden rounded-full bg-stone-200" role="progressbar" aria-valuenow={refreshProgress.processed} aria-valuemin={0} aria-valuemax={refreshProgress.total}>
            <div className="h-full bg-emerald-600 transition-all" style={{ width: `${refreshProgress.total ? (refreshProgress.processed / refreshProgress.total) * 100 : 0}%` }} />
          </div>
          {refreshProgress.errors.length > 0 ? (
            <details className="text-sm text-rose-700">
              <summary className="cursor-pointer">
                失败账号（{refreshProgress.failed}）
                {refreshProgress.failed > refreshProgress.errors.length && ` · 仅显示前 ${refreshProgress.errors.length} 条`}
              </summary>
              <ul className="mt-2 max-h-48 space-y-1 overflow-y-auto">
                {refreshProgress.errors.map((item, index) => (
                  <li key={`${item.account}-${index}`} className="break-words">
                    {item.account}: {item.error}
                  </li>
                ))}
              </ul>
            </details>
          ) : null}
        </section>
      ) : null}

      <Dialog open={Boolean(editingAccount)} onOpenChange={(open) => { if (!open) closeAccountEditor(); }}>
        <DialogContent showCloseButton={false} className="max-h-[85vh] overflow-y-auto rounded-2xl p-6">
          <DialogHeader className="gap-2">
            <DialogTitle>编辑账户</DialogTitle>
            <DialogDescription className="text-sm leading-6">
              修改账号状态、上游出口和登录凭据。
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-4">
            <div className="space-y-2">
              <label htmlFor="account-login-password" className="text-sm font-medium text-stone-700">登录密码</label>
              <div className="relative">
                <Input id="account-login-password" type={showEditPassword ? "text" : "password"} value={editPassword} onChange={(event) => setEditPassword(event.target.value)} placeholder={editingAccount?.password ? "已保存，留空不修改" : "输入登录密码"} autoComplete="new-password" className="pr-10" />
                <button
                  type="button"
                  className="absolute inset-y-0 right-0 inline-flex w-10 items-center justify-center rounded-r-md text-muted-foreground transition hover:text-foreground"
                  onClick={() => setShowEditPassword((visible) => !visible)}
                  aria-label={showEditPassword ? "隐藏登录密码" : "显示登录密码"}
                  title={showEditPassword ? "隐藏登录密码" : "显示登录密码"}
                >
                  {showEditPassword ? <EyeOff className="size-4" /> : <Eye className="size-4" />}
                </button>
              </div>
            </div>
            <div className="space-y-2">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <label htmlFor="account-mfa-secret" className="text-sm font-medium text-stone-700">2FA 设置密钥</label>
                <Button type="button" size="sm" variant="outline" disabled={!editMFASecret.trim()} onClick={copySetupKey}>
                  <Copy className="size-3.5" />复制设置密钥
                </Button>
              </div>
              <div className="relative">
                <Input id="account-mfa-secret" type={showEditMFASecret ? "text" : "password"} value={editMFASecret} onChange={(event) => setEditMFASecret(event.target.value)} placeholder={editingAccount?.mfa_secret ? "已保存，留空不修改" : "输入验证器密钥"} autoComplete="off" spellCheck={false} className="pr-10" />
                <button
                  type="button"
                  className="absolute inset-y-0 right-0 inline-flex w-10 items-center justify-center rounded-r-md text-muted-foreground transition hover:text-foreground"
                  onClick={() => setShowEditMFASecret((visible) => !visible)}
                  aria-label={showEditMFASecret ? "隐藏 2FA 密钥" : "显示 2FA 密钥"}
                  title={showEditMFASecret ? "隐藏 2FA 密钥" : "显示 2FA 密钥"}
                >
                  {showEditMFASecret ? <EyeOff className="size-4" /> : <Eye className="size-4" />}
                </button>
              </div>
              <div className="flex flex-wrap gap-2 text-xs" role="status">
                <Badge variant="outline">{editMFASecret.trim() ? "新密钥未保存" : editingAccount?.mfa_secret?.trim() ? "号池已保存密钥" : "号池未保存密钥"}</Badge>
                <Badge variant="outline">{editMFASecret.trim() ? "新密钥未验证" : editingAccount?.mfa_status === "enabled" ? "号池标记已启用" : editingAccount?.mfa_status === "failed" ? "激活失败" : "激活待确认"}</Badge>
              </div>
              <p className="text-xs text-muted-foreground">首次绑定时可复制本次输入的密钥备份。请在账号安全设置中完成激活后再保存。</p>
            </div>
            <div className="space-y-2">
              <label className="text-sm font-medium text-stone-700">账号组</label>
              <Select value={editAccountGroupID || "none"} onValueChange={(value) => setEditAccountGroupID(value === "none" ? "" : value)}>
                <SelectTrigger className="h-11 rounded-md border-stone-200 bg-white"><SelectValue /></SelectTrigger>
                <SelectContent>
                  <SelectItem value="none">未分组</SelectItem>
                  {accountGroups.map((group) => <SelectItem key={group.id} value={group.id}>{group.name}{!group.enabled ? "（已停用）" : ""}</SelectItem>)}
                </SelectContent>
              </Select>
            </div>
            <div className="space-y-2">
              <label className="text-sm font-medium text-stone-700">状态</label>
              <Select value={editStatus} onValueChange={(value) => setEditStatus(value as AccountStatus)}>
                <SelectTrigger className="h-11 rounded-xl border-stone-200 bg-white">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {accountStatusOptions
                    .filter((option) => option.value !== "all")
                    .map((option) => (
                      <SelectItem key={option.value} value={option.value}>
                        {option.label}
                      </SelectItem>
                    ))}
                </SelectContent>
              </Select>
            </div>
            <div className="space-y-2">
              <label className="text-sm font-medium text-stone-700">上游出口</label>
              <Select value={editProxyMode} onValueChange={(value) => setEditProxyMode(value as typeof editProxyMode)}>
                <SelectTrigger className="h-11 rounded-md border-stone-200 bg-white"><SelectValue /></SelectTrigger>
                <SelectContent>
                  <SelectItem value="inherit">继承账号组或默认出口</SelectItem>
                  <SelectItem value="direct">直连</SelectItem>
                  <SelectItem value="group">代理组</SelectItem>
                  <SelectItem value="custom">自定义代理</SelectItem>
                </SelectContent>
              </Select>
              {editProxyMode === "group" ? (
                <Select value={editProxyGroupID} onValueChange={setEditProxyGroupID}>
                  <SelectTrigger className="h-11 rounded-md border-stone-200 bg-white"><SelectValue placeholder="选择代理组" /></SelectTrigger>
                  <SelectContent>
                    {proxyGroups.map((group) => <SelectItem key={group.id} value={group.id} disabled={!group.enabled || !group.nodes.some((node) => node.enabled)}>{group.name}</SelectItem>)}
                  </SelectContent>
                </Select>
              ) : null}
              {editProxyMode === "custom" ? <Input value={editProxyURL} onChange={(event) => setEditProxyURL(event.target.value)} placeholder="http://user:pass@host:port" autoComplete="off" /> : null}
            </div>
          </div>
          <DialogFooter className="pt-2">
            <Button
              variant="secondary"
              className="h-10 rounded-xl bg-stone-100 px-5 text-stone-700 hover:bg-stone-200"
              onClick={closeAccountEditor}
              disabled={isUpdating || !emailKey(editingAccount?.email)}
            >
              取消
            </Button>
            <Button
              className="h-10 rounded-xl bg-stone-950 px-5 text-white hover:bg-stone-800"
              onClick={() => void handleUpdateAccount()}
              disabled={isUpdating || !emailKey(editingAccount?.email)}
            >
              {isUpdating ? <LoaderCircle className="size-4 animate-spin" /> : null}
              保存修改
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <section className="border-b border-border py-3" aria-label="账号概览">
        <div className="grid grid-cols-2 gap-x-4 gap-y-3 sm:grid-cols-3 xl:grid-cols-7">
          {metricCards.map((item) => {
            const Icon = item.icon;
            const value = summary[item.key];
            return (
              <div key={item.key} className="min-w-0 border-l border-border pl-3 sm:pl-4">
                <div className="flex items-center gap-1.5 text-xs text-muted-foreground">
                  <Icon className={cn("size-3.5 shrink-0", item.color)} />
                  <span>{item.key === "quota" && unknown && !unlimited ? "已知剩余额度" : item.label}</span>
                </div>
                <div className={cn("mt-1 font-data text-xl font-semibold tabular-nums", item.color)}>
                  {typeof value === "number" ? formatCompact(value) : value}
                </div>
                {item.key === "quota" && unknown > 0 ? (
                  <button type="button" onClick={showUnknownQuota} className="mt-1 cursor-pointer text-xs text-muted-foreground underline-offset-2 hover:text-foreground hover:underline" title="查看正常账号中额度未知的账号，这些账号未计入剩余额度">
                    {unknown} 个正常账号额度未知
                  </button>
                ) : null}
              </div>
            );
          })}
        </div>
      </section>

      <section className="border-b border-border py-4" aria-label="系统可用模型">
        <div className="mb-3 flex items-center gap-2">
          <h2 className="text-sm font-medium">系统可用模型 <span className="text-muted-foreground">({availableModels.length})</span></h2>
          <Button variant="ghost" size="icon" className="size-7 rounded-md" onClick={() => void loadModels()} disabled={isLoadingModels} title="刷新模型列表" aria-label="刷新模型列表">
            <RefreshCw className={cn("size-3.5", isLoadingModels && "animate-spin")} />
          </Button>
        </div>
        {availableModels.length > 0 ? (
          <div className="flex flex-wrap gap-2">
            {availableModels.map((model) => (
              <button key={model.id} type="button" onClick={() => void copyModel(model.id)} title={`点击复制 ${model.id}`} className="inline-flex max-w-full items-center gap-1.5 rounded-md border border-border bg-background px-2.5 py-1 text-xs text-foreground transition hover:bg-secondary">
                <Copy className="size-3 shrink-0 text-muted-foreground" />
                <span className="break-all text-left">{model.id}</span>
              </button>
            ))}
          </div>
        ) : (
          <p className="text-sm text-muted-foreground">{isLoadingModels ? "正在加载模型列表..." : modelsError || "当前暂无可用模型"}</p>
        )}
      </section>

      <section className="pt-4">
        {healthFilter === "rt_retry" && (
          <p className="mb-3 text-sm text-amber-700">上次刷新未确认，原 RT 已保留，等待后续刷新复查。</p>
        )}
        <div className="flex flex-wrap items-center gap-2">
            <div className="relative min-w-[220px] flex-1 sm:max-w-sm">
              <Search className="pointer-events-none absolute top-1/2 left-3 size-4 -translate-y-1/2 text-stone-400" />
              <Input
                value={query}
                onChange={(event) => {
                  setQuery(event.target.value);
                  setPage(1);
                }}
                placeholder="邮箱、ID、套餐或完整 Token"
                aria-label="搜索账号"
                className="h-9 rounded-md border-border bg-background pl-10"
              />
            </div>
            <Select
              value={typeFilter}
              onValueChange={(value) => {
                setTypeFilter(value);
                setPage(1);
              }}
            >
              <SelectTrigger aria-label="筛选账号套餐" className="h-9 w-[130px] rounded-md border-border bg-background">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {accountTypeOptions.map((option) => (
                  <SelectItem key={option.value} value={option.value}>
                    {option.label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <Select
              value={statusFilter}
              onValueChange={(value) => {
                setStatusFilter(value as AccountStatus | "all");
                setPage(1);
              }}
            >
              <SelectTrigger aria-label="筛选账号状态" className="h-9 w-[130px] rounded-md border-border bg-background">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {accountStatusOptions.map((option) => (
                  <SelectItem key={option.value} value={option.value}>
                    {option.label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <Select value={healthFilter} onValueChange={(value) => { setHealthFilter(value); setPage(1); }}>
              <SelectTrigger aria-label="筛选健康状态" className="h-9 w-[148px] rounded-md"><SelectValue /></SelectTrigger>
              <SelectContent>
                <SelectItem value="all">全部健康状态</SelectItem>
                <SelectItem value="failed">连续失败 ≥ 2 次</SelectItem>
                <SelectItem value="refresh">刷新失败</SelectItem>
                <SelectItem value="rt_missing_or_invalid">RT 缺失或失效</SelectItem>
                <SelectItem value="rt_retry">RT 待复查</SelectItem>
                <SelectItem value="unknown">额度未知</SelectItem>
                <SelectItem value="unidentified">未识别邮箱</SelectItem>
              </SelectContent>
            </Select>
            <Select
              value={trialFilter}
              onValueChange={(value) => {
                setTrialFilter(value as (typeof trialFilterOptions)[number]["value"]);
                setPage(1);
              }}
            >
              <SelectTrigger aria-label="筛选优惠资格" className="h-9 w-[145px] rounded-md border-border bg-background">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {trialFilterOptions.map((option) => (
                  <SelectItem key={option.value} value={option.value}>{option.label}</SelectItem>
                ))}
              </SelectContent>
            </Select>
            <Select value={groupFilter} onValueChange={(value) => { setGroupFilter(value); setPage(1); }}>
              <SelectTrigger aria-label="筛选账号组" className="h-9 w-[140px] rounded-md border-border bg-background"><SelectValue /></SelectTrigger>
              <SelectContent>
                <SelectItem value="all">全部账号组</SelectItem>
                <SelectItem value="none">未分组</SelectItem>
                {accountGroups.map((group) => <SelectItem key={group.id} value={group.id}>{group.name}</SelectItem>)}
              </SelectContent>
            </Select>
            <DateRangeFilter
              startDate={createdStartDate}
              endDate={createdEndDate}
              onChange={(startDate, endDate) => {
                setCreatedStartDate(startDate);
                setCreatedEndDate(endDate);
                setPage(1);
              }}
              placeholder="创建时间"
              className="w-auto"
              triggerClassName="h-9 rounded-md border-border bg-background text-foreground"
            />
            {createdStartDate || createdEndDate ? (
              <Button
                variant="ghost"
                size="sm"
                className="h-9"
                onClick={() => {
                  setCreatedStartDate("");
                  setCreatedEndDate("");
                  setPage(1);
                }}
              >
                清除日期
              </Button>
            ) : null}
            <div className="inline-flex h-9 shrink-0 items-center rounded-md border border-border bg-secondary/40 p-1 sm:ml-auto">
              <button
                type="button"
                aria-pressed={viewMode === "grid"}
                aria-label="卡片视图"
                className={cn(
                  "inline-flex size-7 cursor-pointer items-center justify-center rounded-sm transition",
                  viewMode === "grid"
                    ? "bg-background text-foreground shadow-sm"
                    : "text-muted-foreground hover:text-foreground",
                )}
                onClick={() => {
                  setViewMode("grid");
                  window.localStorage.setItem("accounts.viewMode", "grid");
                }}
                title="卡片视图"
              >
                <LayoutGrid className="size-4" />
              </button>
              <button
                type="button"
                aria-pressed={viewMode === "list"}
                aria-label="列表视图"
                className={cn(
                  "inline-flex size-7 cursor-pointer items-center justify-center rounded-sm transition",
                  viewMode === "list"
                    ? "bg-background text-foreground shadow-sm"
                    : "text-muted-foreground hover:text-foreground",
                )}
                onClick={() => {
                  setViewMode("list");
                  window.localStorage.setItem("accounts.viewMode", "list");
                }}
                title="列表视图"
              >
                <Rows3 className="size-4" />
              </button>
            </div>
        </div>

        <div className="mt-3 flex flex-wrap items-center gap-2 border-t border-border py-3">
          <AccountImportDialog
            disabled={showProgress}
            onImported={(progressId, stream) => {
              if (progressId) {
                setIsRefreshing(true);
                importStreamRef.current = stream ?? null;
                setRefreshProgress(stream?.initial ?? null);
                setActiveRefreshId(progressId);
                window.sessionStorage.setItem("accounts.importProgressId", progressId);
              }
              cancelPendingSelection();
              setSelectedIds([]);
              statsCache.current = null;
              if (page === 1) void loadAccounts(true, true);
              else setPage(1);
            }}
          />
          <AccountGroupsDialog groups={accountGroups} proxyGroups={proxyGroups} counts={result?.groups ?? {}} onChanged={async () => { await loadAccounts(true, true); const data = await fetchAccountGroups(); setAccountGroups(data.groups); }} />
          <Popover open={groupMenuOpen} onOpenChange={setGroupMenuOpen}>
            <PopoverTrigger asChild>
              <Button variant="outline" className="h-9 rounded-md" disabled={selectedEmails.length === 0 || isBatchUpdating}><UsersRound className="size-4" />分组选中</Button>
            </PopoverTrigger>
            <PopoverContent align="start" className="w-48 rounded-md border-border p-1">
              <button type="button" onClick={() => void handleAssignGroup("")} className="w-full rounded-sm px-3 py-2 text-left text-sm hover:bg-secondary">移出账号组</button>
              {accountGroups.map((group) => <button key={group.id} type="button" onClick={() => void handleAssignGroup(group.id)} className="w-full rounded-sm px-3 py-2 text-left text-sm hover:bg-secondary">{group.name}{!group.enabled ? "（已停用）" : ""}</button>)}
            </PopoverContent>
          </Popover>
          <Popover>
            <PopoverTrigger asChild>
              <Button variant="outline" className="h-9 rounded-md" disabled={summary.total === 0}>
                <Download className="size-4" />
                导出
              </Button>
            </PopoverTrigger>
            <PopoverContent align="start" className="w-64 rounded-md border-border p-1">
              {([
                ["选中账号 · Token TXT", true, "txt"],
                ["选中账号 · 邮箱----密码----2FA", true, "credentials"],
                ["选中账号 · 完整 JSON", true, "json"],
                ["全部账号 · Token TXT", false, "txt"],
                ["全部账号 · 邮箱----密码----2FA", false, "credentials"],
                ["全部账号 · 完整 JSON", false, "json"],
              ] as const).map(([label, selected, format]) => (
                <button key={label} type="button" disabled={selected && selectedEmails.length === 0} onClick={() => void exportRows(selected, format)} className="w-full rounded-sm px-3 py-2 text-left text-sm hover:bg-secondary disabled:opacity-40">
                  {label}
                </button>
              ))}
            </PopoverContent>
          </Popover>
          <Button variant="outline" className="h-9 rounded-md" onClick={() => void handleRefreshAccounts(selectedEmails)} disabled={selectedEmails.length === 0 || isRefreshing}>
            {isRefreshing ? <LoaderCircle className="size-4 animate-spin" /> : <RefreshCw className="size-4" />}
            刷新选中
          </Button>
          <Button variant="outline" className="h-9 rounded-md" title="刷新全部账号，跳过异常和封号账号" onClick={() => void handleRefreshAccounts()} disabled={showProgress || summary.total === summary.abnormal + summary.banned}>
            <RefreshCw className="size-4" />
            刷新全部
          </Button>
          <Popover>
            <PopoverTrigger asChild>
              <Button variant="outline" className="h-9 rounded-md" disabled={summary.total === 0}>
                <MoreHorizontal className="size-4" />
                批量处理
              </Button>
            </PopoverTrigger>
            <PopoverContent align="start" className="w-56 rounded-md border-border p-1">
              <button type="button" onClick={() => void selectAll(false)} className="w-full rounded-sm px-3 py-2 text-left text-sm hover:bg-secondary">全选账号</button>
              <button type="button" onClick={() => void selectAll(true)} className="w-full rounded-sm px-3 py-2 text-left text-sm hover:bg-secondary">全选筛选结果</button>
              <button type="button" disabled={!selecting && selectedIds.length === 0} onClick={() => { cancelPendingSelection(); setSelectedIds([]); }} className="w-full rounded-sm px-3 py-2 text-left text-sm hover:bg-secondary disabled:opacity-40">取消选择</button>
              <div className="my-1 border-t border-border" />
              <button type="button" disabled={selectedEmails.length === 0 || isBatchUpdating} onClick={() => void handleUpdateStatuses(selectedEmails, "active")} className="w-full rounded-sm px-3 py-2 text-left text-sm hover:bg-secondary disabled:opacity-40">批量启用</button>
              <button type="button" disabled={selectedEmails.length === 0 || isBatchUpdating} onClick={() => void handleUpdateStatuses(selectedEmails, "disabled")} className="w-full rounded-sm px-3 py-2 text-left text-sm hover:bg-secondary disabled:opacity-40">批量禁用</button>
              <button type="button" disabled={selectedEmails.length === 0 || isDeleting} onClick={() => void handleDeleteEmails(selectedEmails)} className="w-full rounded-sm px-3 py-2 text-left text-sm text-rose-600 hover:bg-rose-50 disabled:opacity-40">删除选中</button>
            </PopoverContent>
          </Popover>
          {selecting ? (
            <span role="status" className="inline-flex items-center gap-1 text-xs text-muted-foreground">
              <LoaderCircle className="size-3 animate-spin" />正在选择
            </span>
          ) : selectedIds.length > 0 ? <span className="text-xs font-medium text-muted-foreground">已选 {selectedIds.length}</span> : null}
          {viewMode === "grid" ? (
            <label className="inline-flex cursor-pointer items-center gap-2 text-xs text-muted-foreground sm:ml-auto">
              <Checkbox checked={allCurrentSelected} onCheckedChange={(checked) => toggleSelectAll(Boolean(checked))} />
              全选本页
            </label>
          ) : null}
          <Button variant="ghost" size="icon" className="ml-auto size-9 rounded-md" onClick={() => void loadAccounts()} disabled={showProgress} title="刷新列表" aria-label="刷新列表">
            <RefreshCw className="size-4" />
          </Button>
        </div>

        {failed ? (
          <div role="alert" className="flex items-center justify-center gap-2 border-t border-border py-10 text-sm">
            账户列表加载失败
            <Button variant="outline" size="sm" onClick={() => void loadAccounts()}><RefreshCw className="size-4" />重试</Button>
          </div>
        ) : waiting ? (
          <div className="flex items-center justify-center gap-2 border-t border-border py-14 text-sm text-muted-foreground">
            <LoaderCircle className="size-4 animate-spin" />
            正在加载账户
          </div>
        ) : null}

        <div
          className={cn(
            "border-t border-border",
            waiting || failed ? "hidden" : "",
          )}
        >
          <div>
            {viewMode === "list" ? (
              <div className="overflow-x-auto">
              <table className="w-full min-w-[920px] text-left">
                <thead className="border-b border-border bg-secondary/40 text-[12px] font-medium text-muted-foreground">
                  <tr>
                    <th className="w-12 px-4 py-2.5">
                      <Checkbox
                        checked={allCurrentSelected}
                        onCheckedChange={(checked) => toggleSelectAll(Boolean(checked))}
                      />
                    </th>
                    <th className="w-36 px-4 py-2.5 font-medium">类型</th>
                    <th className="w-24 px-4 py-2.5 font-medium">状态</th>
                    <th className="w-56 px-4 py-2.5 font-medium">账号信息</th>
                    <th className="w-24 px-4 py-2.5 font-medium">额度</th>
                    <th className="w-40 px-4 py-2.5 font-medium">恢复时间</th>
                    <th className="w-36 px-4 py-2.5 font-medium">注册时间</th>
                    <th className="w-18 px-4 py-2.5 font-medium" title="当前额度窗口内的调用成功次数">成功</th>
                    <th className="w-18 px-4 py-2.5 font-medium" title="当前额度窗口内的失败次数">失败</th>
                    <th className="w-24 px-4 py-2.5 font-medium">操作</th>
                  </tr>
                </thead>
                <tbody>
                  {currentRows.map((account, index) => {
                    const windowStats = accountWindowStats(account, statsNow);
                    return (
                      <tr
                        key={account.id ?? (emailKey(account.email) || `unresolved:${index}`)}
                        className="border-b border-border/60 text-sm text-foreground/80 transition-colors even:bg-secondary/30 hover:bg-secondary/60"
                      >
                        <td className="px-4 py-3">
                          <Checkbox
                            disabled={!emailKey(account.email)}
                            checked={selectedSet.has(emailKey(account.email))}
                            onCheckedChange={(checked) => selectRows([account], Boolean(checked))}
                          />
                        </td>
                        <td className="px-4 py-3">
                          <div className="flex flex-wrap gap-1.5">
                            <Badge variant="secondary" className="rounded-md bg-secondary font-data text-[11px] font-medium text-foreground/80">
                              {displayAccountType(account)}
                            </Badge>
                            <Badge
                              variant="outline"
                              className={cn("rounded-md font-data text-[11px] font-medium", SOURCE_BADGE_CLASS[displayAccountSource(account)])}
                            >
                              {displayAccountSource(account)}
                            </Badge>
                            {account.is_signup_token ? <Badge variant="outline">注册令牌</Badge> : null}
                            <TrialBadge account={account} />
                          </div>
                        </td>
                        <td className="px-4 py-3">
                          <span className="inline-flex items-center gap-2">
                            <span
                              className={cn(
                                "size-2 rounded-full ring-[3px]",
                                account.status === "active" && "bg-emerald-500 ring-emerald-500/15",
                                account.status === "limited" && "bg-amber-500 ring-amber-500/15",
                                account.status === "abnormal" && "bg-rose-500 ring-rose-500/15",
                                account.status === "banned" && "bg-red-700 ring-red-700/15",
                                account.status === "disabled" && "bg-stone-400 ring-stone-400/15",
                              )}
                            />
                            <span className="text-sm font-medium text-foreground">{accountStatusLabels[account.status]}</span>
                          </span>
                        </td>
                        <td className="px-4 py-3">
                          <div className="font-data text-[12px] leading-5 text-muted-foreground">{account.email || `未识别邮箱 #${account.id}`}</div>
                          <AccountHealth account={account} view="table" />
                          <div className="mt-1 text-[11px] text-muted-foreground">出口：{accountProxyLabel(account, proxyGroups, accountGroups)}</div>
                          <button
                            type="button"
                            title="复制账号----密码----2FA 密钥"
                            aria-label="账号凭据"
                            onClick={() => void copyCredentials(account)}
                            className="mt-1 inline-flex items-center gap-1 text-xs text-muted-foreground hover:text-foreground"
                          >
                            <Copy className="size-3.5" /> 账号凭据
                          </button>
                          <div className="mt-1 flex flex-wrap items-center gap-2 text-xs text-muted-foreground empty:hidden">
                            {account.mfa_status ? (
                              <span className="inline-flex items-center gap-2">
                                2FA {account.mfa_status === "enabled" ? "已启用" : account.mfa_status === "pending" ? "待确认" : "失败"}
                                {canCopyMFACode(account) ? (
                                  <button
                                    type="button"
                                    title="复制当前 2FA 验证码"
                                    aria-label="复制当前 2FA 验证码"
                                    onClick={() => void copyMFACode(account)}
                                    className="cursor-pointer hover:text-foreground"
                                  >
                                    <KeyRound className="size-3.5" />
                                  </button>
                                ) : null}
                              </span>
                            ) : null}
                            <RefreshTokenBadge account={account} />
                          </div>
                        </td>
                        <td className="px-4 py-3">
                          <span className="font-data tabular-nums text-sm font-semibold text-foreground">
                            {formatQuota(account)}
                          </span>
                        </td>
                        <td className="px-4 py-3 text-xs leading-5 text-muted-foreground">
                          {(() => {
                            const restore = formatRestoreAt(account.restore_at);
                            return (
                              <div className="space-y-0.5">
                                {restore.relative ? <div className="font-medium text-foreground">{restore.relative}</div> : null}
                                <div className="font-data">{restore.absolute}</div>
                              </div>
                            );
                          })()}
                        </td>
                        <td className="px-4 py-3 font-data text-xs leading-5 text-muted-foreground">
                          {formatDateTime(account.created_at)}
                        </td>
                        <td className="px-4 py-3 font-data tabular-nums text-emerald-600">{windowStats?.success ?? "—"}</td>
                        <td className="px-4 py-3 font-data tabular-nums text-rose-500">{windowStats?.fail ?? "—"}</td>
                        <td className="px-4 py-3">
                          <div className="flex items-center gap-0.5 text-muted-foreground">
                            <button
                              type="button"
                              title="编辑账号"
                              aria-label="编辑账号"
                              className="cursor-pointer rounded-md p-1.5 transition hover:bg-secondary hover:text-foreground"
                              onClick={() => openEditDialog(account)}
                              disabled={isUpdating || !emailKey(account.email)}
                            >
                              <Pencil className="size-4" />
                            </button>
                            <button
                              type="button"
                              title="刷新账号信息和额度"
                              aria-label="刷新账号信息和额度"
                              className="cursor-pointer rounded-md p-1.5 transition hover:bg-secondary hover:text-foreground"
                              onClick={() => void handleRefreshAccounts([emailKey(account.email)])}
                              disabled={isRefreshing || !emailKey(account.email)}
                            >
                              <RefreshCw className={cn("size-4", isRefreshing ? "animate-spin" : "")} />
                            </button>
                            <button
                              type="button"
                              title={account.status === "disabled" ? "启用账号" : "禁用账号"}
                              aria-label={account.status === "disabled" ? "启用账号" : "禁用账号"}
                              className="cursor-pointer rounded-md p-1.5 transition hover:bg-secondary hover:text-foreground"
                              onClick={() => void handleUpdateStatuses([emailKey(account.email)], account.status === "disabled" ? "active" : "disabled")}
                              disabled={isBatchUpdating || !emailKey(account.email)}
                            >
                              {account.status === "disabled" ? <CheckCircle2 className="size-4" /> : <Ban className="size-4" />}
                            </button>
                            <button
                              type="button"
                              title="删除账号"
                              aria-label="删除账号"
                              className="cursor-pointer rounded-md p-1.5 transition hover:bg-rose-50 hover:text-rose-500"
                              onClick={() => void deleteRow(account)}
                              disabled={isDeleting || (!emailKey(account.email) && !account.id)}
                            >
                              <Trash2 className="size-4" />
                            </button>
                          </div>
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
            ) : (
              <div className="grid gap-3 p-4 sm:grid-cols-2 xl:grid-cols-5">
                {currentRows.map((account, index) => {
                  return <AccountCard
                    key={account.id ?? (emailKey(account.email) || `unresolved:${index}`)}
                    account={account}
                    statsNow={statsNow}
                    proxyLabel={accountProxyLabel(account, proxyGroups, accountGroups)}
                    selected={selectedSet.has(emailKey(account.email))}
                    onSelectChange={(checked) => selectRows([account], checked)}
                    onEdit={() => openEditDialog(account)}
                    onRefresh={() => void handleRefreshAccounts([emailKey(account.email)])}
                    onToggleStatus={() => void handleUpdateStatuses([emailKey(account.email)], account.status === "disabled" ? "active" : "disabled")}
                    onDelete={() => void deleteRow(account)}
                    onCopyCredentials={() => void copyCredentials(account)}
                    onCopyMFACode={() => void copyMFACode(account)}
                    isRefreshing={isRefreshing}
                    isDeleting={isDeleting}
                    isUpdating={isUpdating}
                  />;
                })}
              </div>
            )}

            {!isLoading && currentRows.length === 0 ? (
              <div className="flex flex-col items-center justify-center gap-3 px-6 py-14 text-center">
                <div className="rounded-xl bg-stone-100 p-3 text-stone-500">
                  <Search className="size-5" />
                </div>
                <div className="space-y-1">
                  <p className="text-sm font-medium text-stone-700">没有匹配的账户</p>
                  <p className="text-sm text-stone-500">调整筛选条件或搜索关键字后重试。</p>
                </div>
              </div>
            ) : null}

            <div className="border-t border-stone-100 px-4 py-4">
              <div className="flex items-center justify-center gap-3 overflow-x-auto whitespace-nowrap">
                <div className="shrink-0 text-sm text-stone-500">
                显示第 {total === 0 ? 0 : startIndex + 1} -{" "}
                {Math.min(startIndex + Number(pageSize), total)} 条，共{" "}
                {total} 条
                </div>

                <span className="shrink-0 text-sm leading-none text-stone-500">
                  {safePage} / {pageCount} 页
                </span>
                <Select
                  value={pageSize}
                  onValueChange={(value) => {
                    setPageSize(value);
                    setPage(1);
                  }}
                >
                  <SelectTrigger className="h-10 w-[108px] shrink-0 rounded-lg border-stone-200 bg-white text-sm leading-none">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="10">10 / 页</SelectItem>
                    <SelectItem value="20">20 / 页</SelectItem>
                    <SelectItem value="50">50 / 页</SelectItem>
                    <SelectItem value="100">100 / 页</SelectItem>
                  </SelectContent>
                </Select>
                <Button
                  variant="outline"
                  size="icon"
                  className="size-10 shrink-0 rounded-lg border-stone-200 bg-white"
                  disabled={safePage <= 1}
                  onClick={() => setPage((prev) => Math.max(1, prev - 1))}
                >
                  <ChevronLeft className="size-4" />
                </Button>
                {paginationItems.map((item, index) =>
                  item === "..." ? (
                    <span key={`ellipsis-${index}`} className="px-1 text-sm text-stone-400">
                      ...
                    </span>
                  ) : (
                    <Button
                      key={item}
                      variant={item === safePage ? "default" : "outline"}
                      className={cn(
                        "h-10 min-w-10 shrink-0 rounded-lg px-3",
                        item === safePage
                          ? "bg-stone-950 text-white hover:bg-stone-800"
                          : "border-stone-200 bg-white text-stone-700",
                      )}
                      onClick={() => setPage(item)}
                    >
                      {item}
                    </Button>
                  ),
                )}
                <Button
                  variant="outline"
                  size="icon"
                  className="size-10 shrink-0 rounded-lg border-stone-200 bg-white"
                  disabled={safePage >= pageCount}
                  onClick={() => setPage((prev) => Math.min(pageCount, prev + 1))}
                >
                  <ChevronRight className="size-4" />
                </Button>
              </div>
            </div>
          </div>
        </div>
      </section>
    </>
  );
}

export default function AccountsPage() {
  const { isCheckingAuth, session } = useAuthGuard(["admin"]);

  if (isCheckingAuth || !session || session.role !== "admin") {
    return (
      <div className="flex min-h-[40vh] items-center justify-center">
        <LoaderCircle className="size-5 animate-spin text-stone-400" />
      </div>
    );
  }

  return <AccountsPageContent />;
}
