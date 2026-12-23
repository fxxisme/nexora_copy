import { httpRequest, request } from "@/lib/request";
import { readImportProgress } from "@/lib/account-import";
import webConfig from "@/constants/common-env";
import { getStoredAuthKey } from "@/store/auth";

export type AccountType = string;
export type AccountStatus = "active" | "limited" | "abnormal" | "banned" | "disabled";
export type AccountStatusReason =
  | "account_deactivated" | "identity_verification" | "authorization_invalid"
  | "invalid_client" | "image_quota_exhausted" | "rate_limited" | "model_unavailable";
export type ImageModel =
  | "gpt-image-2"
  | "gpt-image-2.5"
  | "gpt-image-2.5-flare"
  | "gpt-image-2.5-sunburst"
  | "gpt-image-2.6-sunburst"
  | "gpt-image-2.6-flare"
  | "codex-gpt-image-2"
  | `${string}-codex-gpt-image-2`;

export type PromptLibraryItem = {
  id: string;
  source_id: string;
  source_name: string;
  title: string;
  prompt: string;
  description: string;
  preview: string;
  link: string;
  author: string;
  category: string;
  sub_category: string;
  tags: string[];
  reference_image_urls: string[];
  image_mode: "" | "generate" | "edit";
  image_model: string;
  image_size: string;
  image_count: number | null;
  created_at: string;
};

export type PromptLibrarySource = {
  id: string;
  name: string;
  url: string;
  homepage: string;
  enabled: boolean;
  built_in: boolean;
  sort_order: number;
  prompt_count: number;
  cached: boolean;
  sync_state: "disabled" | "pending" | "synced" | "cached" | "failed";
  sync_label: string;
  sync_message: string;
  sync_tone: "muted" | "success" | "warning" | "danger";
  last_sync_at: string;
  last_error: string;
  last_fetch_ms: number | null;
};

export type PromptLibraryView = {
  schema_version: 1;
  generated_at: string;
  revision: string;
  registry_revision: string;
  registry_generated_at: string;
  synced: boolean;
  prompt_count: number;
  source_count: number;
  enabled_source_count: number;
  cached_source_count: number;
  source_error_count: number;
  sync_summary: {
    status: "success" | "partial" | "failed";
    tone: "success" | "warning" | "danger";
    total: number;
    succeeded: number;
    failed: number;
    message: string;
  };
  source_errors: Array<{ id: string; name: string; error: string }>;
  items: PromptLibraryItem[];
  sources: PromptLibrarySource[];
};

export async function fetchPromptLibrary() {
  return httpRequest<PromptLibraryView>("/api/prompts");
}

export async function refreshPromptSources(sourceId?: string) {
  const path = sourceId
    ? `/api/admin/prompt-sources/${encodeURIComponent(sourceId)}/refresh`
    : "/api/admin/prompt-sources/refresh";
  return httpRequest<PromptLibraryView>(path, { method: "POST" });
}

export async function updatePromptSource(sourceId: string, enabled: boolean) {
  return httpRequest<PromptLibraryView>(`/api/admin/prompt-sources/${encodeURIComponent(sourceId)}`, {
    method: "POST",
    body: { enabled },
  });
}
export type AuthRole = "admin" | "user";
export type AccountTier = "free" | "premium";
export type AccountSourceType = "web" | "codex";

export type Account = {
  id?: number;
  image_inflight?: number;
  access_token: string;
  group_id?: string;
  proxy?: string;
  type: AccountType;
  source_type?: AccountSourceType;
  export_type?: string;
  is_signup_token?: boolean;
  status: AccountStatus;
  status_reason?: AccountStatusReason;
  quota: number;
  initial_quota?: number;
  image_quota_baseline?: number | null;
  image_quota_unknown?: boolean;
  quota_confirmed_at?: string;
  last_confirmed_quota?: number;
  trial_state?: "eligible" | "discount" | "subscribed" | "not-eligible" | "unknown";
  trial_promo_id?: string;
  trial_promo_label?: string;
  trial_checked_at?: string;
  email?: string | null;
  mfa_status?: "enabled" | "pending" | "failed";
  mfa_secret?: string | null;
  user_id?: string | null;
  limits_progress?: Array<{
    feature_name?: string;
    remaining?: number;
    reset_after?: string;
  }>;
  default_model_slug?: string | null;
  restore_at?: string | null;
  success: number;
  fail: number;
  window_success?: number;
  window_fail?: number;
  window_started_at?: string;
  window_reset_at?: string;
  last_used_at?: string | null;
  last_refresh_at?: string;
  last_refresh_error?: string;
  last_success_at?: string;
  consecutive_failures?: number;
  last_error?: string;
  last_error_at?: string;
  mailbox?: Record<string, unknown> | null;
  password?: string | null;
  password_status?: "confirmed" | "unverified";
  registration_completed?: boolean;
  refresh_token?: string | null;
  has_refresh_token?: boolean;
  refresh_token_issue?: "missing" | "invalid" | "retry";
  id_token?: string | null;
  created_at?: string | null;
  updated_at?: string | null;
};

export type AccountImportRecord = Record<string, unknown> & {
  access_token?: string;
  accessToken?: string;
  source_type?: AccountSourceType;
};

export type PendingRegisterAccount = {
  email: string;
  status: "pending" | "banned";
  state: string;
  updated_at: string;
  password_saved: boolean;
  password_status?: "confirmed" | "unverified";
  recovery_status?: "pending" | "account_deactivated" | "identity_verification" | "registration_disallowed" | "mfa_secret_missing";
  recovery_hint?: string;
};

type AccountListResponse = {
  items: Account[];
  pending_registrations?: PendingRegisterAccount[];
};

export type Model = {
  id: string;
};

export type ModelListResponse = {
  object: "list";
  data: Model[];
};

type AccountMutationResponse = {
  progress_id?: string;
  total?: number;
  items: Account[];
  pending_registrations?: PendingRegisterAccount[];
  added?: number;
  skipped?: number;
  duplicates?: number;
  merged?: number;
  removed?: number;
  refreshed?: number;
  quota_unknown?: number;
  signup_tokens?: number;
  errors?: Array<{ access_token: string; error: string }>;
};

type AccountRefreshResponse = {
  items: Account[];
  refreshed: number;
  quota_unknown: number;
  failed: number;
  processed: number;
  errors: Array<{ email: string; error: string }>;
};

export type AccountRefreshProgress = {
  import?: {
    added: number;
    existing: number;
    duplicates: number;
    invalid: number;
    merged: number;
    rt_provided?: number;
    rt_written?: number;
    error?: string;
  };
  progress_id: string;
  total: number;
  processed: number;
  refreshed: number;
  partial?: number;
  partial_items?: Array<{ account: string; error: string; code: "rt_missing" | "rt_invalid" | "rt_retry" }>;
  quota_unknown: number;
  failed: number;
  done: boolean;
  errors: Array<{ account: string; error: string; code?: "invalid_format" | "identity_conflict" }>;
};

type AccountUpdateResponse = {
  item: Account;
  items: Account[];
};

export type SettingsConfig = {
  proxy: string;
  base_url?: string;
  global_system_prompt?: string;
  sensitive_words?: string[];
  ai_review?: {
    enabled?: boolean;
    base_url?: string;
    api_key?: string;
    model?: string;
    prompt?: string;
  };
  refresh_account_interval_minute?: number | string;
  log_retention_days?: number | string;
  image_account_remote_preflight?: boolean;
  image_success_cooldown_secs?: number | string;
  image_candidate_limit?: number | string;
  image_account_retries?: number | string;
  image_queue_timeout_secs?: number | string;
  image_result_timeout_secs?: number | string;
  image_batch_concurrency?: number | string;
  image_poll_timeout_secs?: number | string;
  image_upload_timeout_secs?: number | string;
  image_poll_interval_secs?: number | string;
  image_poll_initial_wait_secs?: number | string;
  image_account_concurrency?: number | string;
  image_storage?: ImageStorageSettings;
  auto_remove_invalid_accounts?: boolean;
  auto_remove_rate_limited_accounts?: boolean;
  log_levels?: string[];
  backup?: BackupSettings;
  backup_state?: BackupState;
  [key: string]: unknown;
};

export type ImageStorageSettings = {
  enabled: boolean;
  compress_reference_before_upload?: boolean;
  compress_generated_before_upload?: boolean;
  /** @deprecated Older servers returned a single switch for both uploads. */
  compress_before_upload?: boolean;
  mode: "local" | "webdav" | "both" | "r2" | "r2_both";
  webdav_url: string;
  webdav_username: string;
  webdav_password: string;
  webdav_root_path: string;
  public_base_url: string;
  r2_endpoint: string;
  r2_bucket: string;
  r2_access_key_id: string;
  r2_secret_access_key: string;
  r2_prefix: string;
  r2_public_url: string;
};

export type BackupInclude = {
  config: boolean;
  register: boolean;
  cpa: boolean;
  sub2api: boolean;
  logs: boolean;
  image_tasks: boolean;
  accounts_snapshot: boolean;
  auth_keys_snapshot: boolean;
  chat_conversations_snapshot: boolean;
  images: boolean;
};

export type BackupSettings = {
  enabled: boolean;
  provider: "cloudflare_r2" | string;
  account_id: string;
  access_key_id: string;
  secret_access_key: string;
  bucket: string;
  prefix: string;
  interval_minutes: number | string;
  rotation_keep: number | string;
  encrypt: boolean;
  passphrase: string;
  include: BackupInclude;
};

export type BackupState = {
  running: boolean;
  last_started_at?: string | null;
  last_finished_at?: string | null;
  last_status?: string;
  last_error?: string | null;
  last_object_key?: string | null;
};

export type BackupItem = {
  key: string;
  name: string;
  size: number;
  updated_at?: string | null;
  encrypted: boolean;
};

export type BackupDetail = {
  key: string;
  name: string;
  encrypted: boolean;
  created_at?: string | null;
  trigger?: string | null;
  app_version?: string | null;
  storage_backend?: Record<string, unknown> | null;
  files: Array<{
    name: string;
    exists: boolean;
    content_type?: string;
    size: number;
    sha256?: string;
  }>;
  snapshots: Array<{
    name: string;
    count: number;
  }>;
};

export type ManagedImage = {
  rel: string;
  request_id?: string;
  has_log?: boolean;
  image_id?: string;
  path?: string;
  name: string;
  date: string;
  size: number;
  url: string;
  thumbnail_url?: string;
  created_at: string;
  width?: number;
  height?: number;
  tags?: string[];
  owner_id?: string;
  // 后端在 list_images 里打的标记：true 表示该 owner_id 落在 admin 集合里。
  // 前端用它把 badge 显示成"管理员"，避免暴露具体 admin 密钥 id。
  is_admin_owner?: boolean;
  // 来自对应调用日志的原始提示词；日志清理后为空。
  // 给"我的作品"页一键复用 / 发布画廊用；为空时前端弹窗手填。
  prompt?: string;
};

export type ImageOwner = {
  id: string;
  name: string;
  deleted: boolean;
  count: number;
};

export type SystemLog = {
  id: string;
  time: string;
  type: "call" | "account" | string;
  summary?: string;
  detail?: Record<string, unknown>;
  [key: string]: unknown;
};

export type DashboardRange = "24h" | "7d" | "30d";
export type DashboardResponse = {
  accounts: {
    total: number;
    statuses: Record<AccountStatus, number>;
    remaining_quota: number;
    unknown_quota: number;
    unlimited: number;
  };
  range: DashboardRange;
  buckets: Array<{ time: string; success: number; failed: number; models: Record<string, number> }>;
};

export async function fetchDashboard(range: DashboardRange) {
  const result = await httpRequest<DashboardResponse>(`/api/dashboard?range=${range}`);
  if (!result || !Array.isArray(result.buckets) || !result.accounts || !result.accounts.statuses) {
    throw new Error("概览接口尚未生效，请重启 Go 服务");
  }
  return result;
}

export type ImageResponse = {
  created: number;
  data: Array<{ b64_json?: string; url?: string; revised_prompt?: string }>;
};

export type ImageTask = {
  id: string;
  status: "pending" | "queued" | "running" | "success" | "partial_success" | "error" | "canceled";
  terminal?: boolean;
  mode: "generate" | "edit";
  model?: ImageModel;
  size?: string;
  resolution?: string;
  quality?: string;
  stage_code?: string;
  stage_label?: string;
  requested_count?: number;
  succeeded_count?: number;
  failed_count?: number;
  pending_count?: number;
  duration_ms?: number;
  elapsed_ms?: number;
  created_at: string;
  updated_at: string;
  data?: Array<{ b64_json?: string; url?: string; image_rel?: string; revised_prompt?: string }>;
  error?: string;
};

type ImageTaskListResponse = {
  items: ImageTask[];
  missing_ids: string[];
};

type ImageTaskCancelResponse = {
  canceled: string[];
  skipped: string[];
  missing_ids: string[];
};

export type LoginResponse = {
  ok: boolean;
  version: string;
  role: AuthRole;
  subject_id: string;
  name: string;
  account_tier?: AccountTier;
  can_use_paid_image_accounts?: boolean;
  can_use_high_resolution?: boolean;
};

export type UserKey = {
  id: string;
  name: string;
  role: "user";
  enabled: boolean;
  created_at: string | null;
  last_used_at: string | null;
  account_tier: AccountTier;
  can_use_paid_image_accounts?: boolean;
  can_use_high_resolution?: boolean;
  // 后端是否仍持有原文密钥；老数据只存 key_hash 时为 false，前端据此切到"重置后回显"流程。
  key_visible: boolean;
  image_daily_quota: number;
  image_daily_used: number;
  image_daily_unlimited: boolean;
  image_daily_remaining: number | null;
  image_monthly_quota: number;
  image_monthly_used: number;
  image_monthly_unlimited: boolean;
  image_monthly_remaining: number | null;
  image_total_quota: number;
  image_total_used: number;
  image_total_unlimited: boolean;
  image_total_remaining: number | null;
  chat_daily_quota: number;
  chat_daily_used: number;
  chat_daily_unlimited: boolean;
  chat_daily_remaining: number | null;
  chat_monthly_quota: number;
  chat_monthly_used: number;
  chat_monthly_unlimited: boolean;
  chat_monthly_remaining: number | null;
  chat_total_quota: number;
  chat_total_used: number;
  chat_total_unlimited: boolean;
  chat_total_remaining: number | null;
};

export type AuthIdentity = {
  id: string;
  name: string;
  role: AuthRole;
  account_tier?: AccountTier;
  can_use_paid_image_accounts?: boolean;
  can_use_high_resolution?: boolean;
  image_daily_quota: number;
  image_daily_used: number;
  image_daily_unlimited: boolean;
  image_daily_remaining: number | null;
  image_monthly_quota: number;
  image_monthly_used: number;
  image_monthly_unlimited: boolean;
  image_monthly_remaining: number | null;
  image_total_quota: number;
  image_total_used: number;
  image_total_unlimited: boolean;
  image_total_remaining: number | null;
  chat_daily_quota: number;
  chat_daily_used: number;
  chat_daily_unlimited: boolean;
  chat_daily_remaining: number | null;
  chat_monthly_quota: number;
  chat_monthly_used: number;
  chat_monthly_unlimited: boolean;
  chat_monthly_remaining: number | null;
  chat_total_quota: number;
  chat_total_used: number;
  chat_total_unlimited: boolean;
  chat_total_remaining: number | null;
};

export type RegisterConfig = {
  enabled: boolean;
  mail: {
    request_timeout: number;
    wait_timeout: number;
    wait_interval: number;
    api_use_register_proxy: boolean;
    providers: Array<Record<string, unknown>>;
  };
  proxy: string;
  proxy_api?: {
    enabled: boolean;
    mode?: "api" | "session" | "rotating";
    url: string;
    protocol: string;
    template?: string;
  };
  total: number;
  threads: number;
  mode: "total" | "quota" | "available";
  target_quota: number;
  target_available: number;
  check_interval: number;
  fixed_password: string;
  stats: {
    job_id?: string;
    job_kind?: string;
    success: number;
    partial?: number;
    repair_total?: number;
    fail: number;
    done: number;
    running: number;
    queued?: number;
    pending_repair_count?: number;
    threads: number;
    elapsed_seconds?: number;
    avg_seconds?: number;
    success_rate?: number;
    current_quota?: number;
    current_available?: number;
    started_at?: string;
    updated_at?: string;
    finished_at?: string;
  };
  logs?: Array<{
    time: string;
    text: string;
    level: string;
  }>;
  failures?: Array<{
    time: string;
    job_id: string;
    task: number;
    reason: string;
  }>;
  pending_passwords?: Array<{
    email: string;
    password: string;
    password_status?: "confirmed" | "unverified";
    mfa_secret?: string;
    mfa_status?: "enabled" | "pending" | "failed";
    state: string;
    updated_at: string;
  }>;
  recovery_emails?: Array<{
    email: string;
    step: string;
    updated_at: string;
  }>;
};

export async function login(authKey: string) {
  const normalizedAuthKey = String(authKey || "").trim();
  return httpRequest<LoginResponse>("/auth/login", {
    method: "POST",
    body: {},
    headers: {
      Authorization: `Bearer ${normalizedAuthKey}`,
    },
    redirectOnUnauthorized: false,
  });
}

export async function fetchAccounts() {
  return httpRequest<AccountListResponse>("/api/accounts");
}

export type AccountHealthStats = {
  total: number; active: number; unlimited: number; remaining_quota: number; uncounted_quota: number;
  available: number; in_use: number; free_slots: number; used_slots: number; unknown: number;
  queued: number; account_queued: number; proxy_queued: number; task_queued: number;
  refresh_failed: number; success: number; completed: number;
};

export function fetchAccountHealth() {
  return httpRequest<AccountHealthStats>("/api/accounts/health");
}

export function fetchSelectedAccounts(emails: string[]) {
  return httpRequest<{ items: Account[] }>("/api/accounts/selected", {
    method: "POST", body: { emails },
  });
}

export type AccountQuery = {
  health?: string;
  page: number; page_size: number; status: AccountStatus | "all"; type: string; group_id: string;
  trial: string; q: string; from_ms?: number; until_ms?: number;
};
export type AccountPage = {
  items: Account[]; page: number; page_size: number; total: number;
  repair_running?: boolean;
  groups: Record<string, number>; types: string[];
  summary: Record<"total" | "active" | "limited" | "abnormal" | "banned" | "disabled" | "quota" | "pendingQuota" | "unlimited", number>;
};
export type AccountStats = Pick<AccountPage, "summary" | "groups" | "types">;
export async function fetchAccountPage(body: AccountQuery, cached?: AccountStats): Promise<AccountPage> {
  if (!cached) return httpRequest<AccountPage>("/api/accounts/query", { method: "POST", body: { ...body, compact: true } });
  const page = await httpRequest<Omit<AccountPage, keyof AccountStats>>("/api/accounts/query", {
    method: "POST", body: { ...body, compact: true, skip_stats: true },
  });
  return { ...cached, ...page };
}
export function fetchAccountEmails(filters?: AccountQuery) {
  return httpRequest<{ emails: string[] }>("/api/accounts/query", {
    method: "POST", body: { ...filters, emails_only: true, all_statuses: !filters },
  });
}

export async function fetchModels() {
  return httpRequest<ModelListResponse>("/v1/models");
}

export async function fetchAccountMFACode(email: string) {
  return httpRequest<{ code: string; expires_in: number }>("/api/accounts/mfa/code", {
    method: "POST",
    body: { email },
  });
}

export function previewAccounts(tokens: string[], sourceType?: AccountSourceType, accountRecords: AccountImportRecord[] = []) {
  return httpRequest<{
    summary: NonNullable<AccountRefreshProgress["import"]>;
    unknown: number;
    unidentified_email: number;
    format_errors: number;
    identity_conflicts: number;
    errors: AccountRefreshProgress["errors"];
  }>("/api/accounts/import?preview=1", {
    method: "POST", body: { tokens, source_type: sourceType, account_records: accountRecords },
  });
}

export type AccountImportStream = {
  initial: AccountRefreshProgress;
  updates: AsyncGenerator<AccountRefreshProgress>;
};

export async function createAccounts(tokens: string[], sourceType?: AccountSourceType, accountRecords: AccountImportRecord[] = []): Promise<AccountMutationResponse & { stream?: AccountImportStream }> {
  const response = await request.post<ReadableStream<Uint8Array>>(
    "/api/accounts/import?compact=1&async=1&stream=1",
    { tokens, source_type: sourceType, account_records: accountRecords },
    { adapter: "fetch", responseType: "stream" },
  );
  if (!response.data) throw new Error("未收到导入进度");
  // Servers predating streamed progress respond with a single JSON object.
  if (!String(response.headers["content-type"]).includes("application/x-ndjson")) {
    return new Response(response.data).json();
  }
  const updates = readImportProgress(response.data);
  const first = await updates.next();
  if (first.done) throw new Error("未收到导入进度");
  const initial = first.value;
  return {
    progress_id: initial.progress_id, total: initial.total, signup_tokens: initial.signup_tokens,
    items: [], stream: { initial, updates },
  };
}

export type OAuthLoginStartResponse = {
  session_id: string;
  authorize_url: string;
  expires_in: string;
  redirect_uri_prefix: string;
};

export async function startOAuthLogin(emailHint?: string) {
  return httpRequest<OAuthLoginStartResponse>("/api/accounts/oauth/start", {
    method: "POST",
    body: { email_hint: emailHint ?? "" },
  });
}

export async function finishOAuthLogin(sessionId: string, callback: string) {
  return httpRequest<AccountMutationResponse>("/api/accounts/oauth/finish", {
    method: "POST",
    body: { session_id: sessionId, callback },
  });
}

export async function deleteAccounts(emails: string[]) {
  return httpRequest<AccountMutationResponse>("/api/accounts?compact=1", {
    method: "DELETE",
    body: { emails },
  });
}

export function deleteUnidentifiedAccount(id: number) {
  return httpRequest<{ removed: number }>(`/api/accounts/unidentified/${id}`, { method: "DELETE" });
}

export async function refreshAccounts(emails: string[]) {
  return httpRequest<AccountRefreshResponse>("/api/accounts/refresh", {
    method: "POST",
    body: { emails },
  });
}

export async function startAccountRefresh(emails: string[]) {
  return httpRequest<{ progress_id: string; total: number }>("/api/accounts/refresh/start", {
    method: "POST",
    body: { emails },
  });
}

export async function fetchAccountRefreshProgress(progressId: string) {
  return httpRequest<AccountRefreshProgress>(`/api/accounts/refresh/progress/${encodeURIComponent(progressId)}`);
}

export type CodexAuthCredential = {
  email: string;
  password: string;
  mfa_secret: string;
  proxy?: string;
  name?: string;
};

export type CodexAuthBatchItem = {
  index: number;
  email: string;
  name?: string;
  status: "queued" | "success" | "failed";
  error?: string;
};

export type CodexAuthBatchProgress = {
  progress_id: string;
  total: number;
  processed: number;
  succeeded: number;
  failed: number;
  done: boolean;
  items: CodexAuthBatchItem[];
};

export async function startCodexAuthBatch(accounts: CodexAuthCredential[], concurrency = 3, mode: "codex" | "web" = "codex") {
  return httpRequest<{ progress_id: string; total: number }>("/api/codex-auth/batch/start", {
    method: "POST",
    body: { accounts, concurrency, mode },
  });
}

export async function fetchCodexAuthBatchProgress(progressId: string) {
  return httpRequest<CodexAuthBatchProgress>(`/api/codex-auth/batch/${encodeURIComponent(progressId)}`);
}

export async function importWebAuthBatch(progressId: string) {
  return httpRequest<{ added: number; updated: number; total: number }>(`/api/codex-auth/batch/${encodeURIComponent(progressId)}/import`, {
    method: "POST",
  });
}

export function getCodexAuthBatchExportUrl(progressId: string) {
  return `/api/codex-auth/batch/${encodeURIComponent(progressId)}/export`;
}

export async function updateAccount(
  email: string,
  updates: {
    type?: AccountType;
    status?: AccountStatus;
    quota?: number;
    proxy?: string;
    group_id?: string;
    password?: string;
    mfa_secret?: string;
  },
) {
  return httpRequest<AccountUpdateResponse>("/api/accounts/update?compact=1", {
    method: "POST",
    body: {
      email,
      ...updates,
    },
  });
}

export async function updateAccountsGroup(emails: string[], groupID: string) {
  return httpRequest<{ updated: number; items: Account[] }>("/api/accounts/update?compact=1", {
    method: "POST",
    body: { emails, group_id: groupID },
  });
}

export type AccountGroup = {
  id: string;
  name: string;
  proxy: string;
  enabled: boolean;
  created_at: string;
  updated_at: string;
};

export async function fetchAccountGroups() {
  return httpRequest<{ groups: AccountGroup[] }>("/api/account-groups");
}

export async function saveAccountGroup(payload: { id?: string; name: string; proxy: string; enabled: boolean }) {
  return httpRequest<{ group: AccountGroup }>("/api/account-groups", { method: "POST", body: payload });
}

export async function deleteAccountGroup(id: string) {
  return httpRequest<{ deleted_id: string }>(`/api/account-groups/${encodeURIComponent(id)}`, { method: "DELETE" });
}

export async function updateAccountsStatus(emails: string[], status: "active" | "disabled") {
  return httpRequest<{ updated: number; items: Account[] }>("/api/accounts/update?compact=1", {
    method: "POST",
    body: { emails, status },
  });
}

export async function generateImage(prompt: string, model?: ImageModel, size?: string, resolution?: string, quality?: string) {
  return httpRequest<ImageResponse>(
    "/v1/images/generations",
    {
      method: "POST",
      body: {
        prompt,
        ...(model ? { model } : {}),
        ...(size ? { size } : {}),
        ...(resolution ? { resolution } : {}),
        ...(quality ? { quality } : {}),
        n: 1,
        response_format: "b64_json",
      },
    },
  );
}

export async function editImage(files: File | File[], prompt: string, model?: ImageModel, size?: string, resolution?: string, quality?: string) {
  const formData = new FormData();
  const uploadFiles = Array.isArray(files) ? files : [files];

  uploadFiles.forEach((file) => {
    formData.append("image", file);
  });
  formData.append("prompt", prompt);
  if (model) {
    formData.append("model", model);
  }
  if (size) {
    formData.append("size", size);
  }
  if (resolution) {
    formData.append("resolution", resolution);
  }
  if (quality) {
    formData.append("quality", quality);
  }
  formData.append("n", "1");

  return httpRequest<ImageResponse>(
    "/v1/images/edits",
    {
      method: "POST",
      body: formData,
    },
  );
}

export async function createImageGenerationTask(
  clientTaskId: string,
  prompt: string,
  model?: ImageModel,
  size?: string,
  resolution?: string,
  quality?: string,
  signal?: AbortSignal,
) {
  return httpRequest<ImageTask>("/api/image-tasks/generations", {
    method: "POST",
    signal,
    timeout: 30_000,
    body: {
      client_task_id: clientTaskId,
      prompt,
      ...(model ? { model } : {}),
      ...(size ? { size } : {}),
      ...(resolution ? { resolution } : {}),
      ...(quality ? { quality } : {}),
    },
  });
}

export async function createImageEditTask(
  clientTaskId: string,
  files: File | File[],
  prompt: string,
  model?: ImageModel,
  size?: string,
  resolution?: string,
  quality?: string,
  signal?: AbortSignal,
) {
  const formData = new FormData();
  const uploadFiles = Array.isArray(files) ? files : [files];

  uploadFiles.forEach((file) => {
    formData.append("image", file);
  });
  formData.append("client_task_id", clientTaskId);
  formData.append("prompt", prompt);
  if (model) {
    formData.append("model", model);
  }
  if (size) {
    formData.append("size", size);
  }
  if (resolution) {
    formData.append("resolution", resolution);
  }
  if (quality) {
    formData.append("quality", quality);
  }

  return httpRequest<ImageTask>("/api/image-tasks/edits", {
    method: "POST",
    body: formData,
    signal,
    timeout: 120_000,
  });
}

export async function fetchImageTasks(ids: string[], signal?: AbortSignal) {
  const params = new URLSearchParams();
  if (ids.length > 0) {
    params.set("ids", ids.join(","));
  }
  return httpRequest<ImageTaskListResponse>(`/api/image-tasks${params.toString() ? `?${params.toString()}` : ""}`, {
    signal,
    timeout: 15_000,
  });
}

export async function cancelImageTasks(ids: string[]) {
  return httpRequest<ImageTaskCancelResponse>("/api/image-tasks/cancel", {
    method: "POST",
    body: { ids },
    timeout: 15_000,
  });
}

export async function fetchSettingsConfig() {
  return httpRequest<{ config: SettingsConfig }>("/api/settings");
}

export async function updateSettingsConfig(settings: SettingsConfig) {
  return httpRequest<{ config: SettingsConfig }>("/api/settings", {
    method: "POST",
    body: settings,
  });
}

export async function testImageStorage(settings: ImageStorageSettings) {
  return httpRequest<{ result: { ok: boolean; error?: string } }>("/api/image-storage/test", {
    method: "POST",
    body: settings,
  });
}

export async function syncImageStorage() {
  return httpRequest<{ result: { uploaded: number; skipped: number; failed: number; thumbnails_uploaded?: number; thumbnails_failed?: number } }>("/api/image-storage/sync", {
    method: "POST",
    body: {},
  });
}

export async function testBackupConnection() {
  return httpRequest<{ result: { ok: boolean; status: number } }>("/api/backup/test", {
    method: "POST",
    body: {},
  });
}

export async function fetchBackups() {
  return httpRequest<{ items: BackupItem[]; state: BackupState; settings: BackupSettings }>("/api/backups");
}

export async function runBackupNow() {
  return httpRequest<{ result: { key: string; size: number; encrypted: boolean } }>("/api/backups/run", {
    method: "POST",
    body: {},
  });
}

export async function deleteBackup(key: string) {
  return httpRequest<{ ok: boolean }>("/api/backups/delete", {
    method: "POST",
    body: { key },
  });
}

export async function fetchBackupDetail(key: string) {
  const params = new URLSearchParams();
  params.set("key", key);
  return httpRequest<{ item: BackupDetail }>(`/api/backups/detail?${params.toString()}`);
}

export function getBackupDownloadUrl(key: string) {
  const params = new URLSearchParams();
  params.set("key", key);
  return `/api/backups/download?${params.toString()}`;
}

type ImageFilters = { start_date?: string; end_date?: string; owner?: string; tags?: string[]; request_id?: string };
type ImagePage = { items: ManagedImage[]; total: number; page: number; page_size: number; has_more: boolean };

function imageParams(filters: ImageFilters & { page?: number; page_size?: number }) {
  const params = new URLSearchParams();
  if (filters.start_date) params.set("start_date", filters.start_date);
  if (filters.end_date) params.set("end_date", filters.end_date);
  if (filters.owner) params.set("owner", filters.owner);
  if (filters.request_id) params.set("request_id", filters.request_id);
  if (filters.page) params.set("page", String(filters.page));
  if (filters.page_size) params.set("page_size", String(filters.page_size));
  for (const tag of filters.tags ?? []) params.append("tag", tag);
  return params;
}

export function fetchManagedImages(filters: ImageFilters & { page: number; page_size: number }) {
  return httpRequest<ImagePage>(`/api/images?${imageParams(filters)}`);
}

export function fetchMatchingImagePaths(filters: ImageFilters) {
  const params = imageParams(filters);
  params.set("paths_only", "true");
  return httpRequest<{ paths: string[] }>(`/api/images?${params}`);
}

export function fetchMyWorks(filters: { start_date?: string; end_date?: string; page?: number; page_size?: number } = {}) {
  return httpRequest<ImagePage>(`/api/me/images?${imageParams(filters)}`);
}

export async function fetchImageOwners() {
  return httpRequest<{ items: ImageOwner[] }>("/api/images/owners");
}

export async function deleteManagedImages(body: { paths?: string[]; start_date?: string; end_date?: string; owner?: string; all_matching?: boolean }) {
  return httpRequest<{ removed: number }>("/api/images/delete", { method: "POST", body });
}

export async function downloadImages(paths: string[]) {
  const response = await request.post("/api/images/download", { paths }, { responseType: "blob" });
  const blob = response.data as Blob;
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = "images.zip";
  document.body.appendChild(a);
  a.click();
  document.body.removeChild(a);
  URL.revokeObjectURL(url);
}

export async function downloadSingleImage(path: string) {
  const response = await request.get(`/api/images/download/${path}`, { responseType: "blob" });
  const blob = response.data as Blob;
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = path.split("/").pop() || "image.png";
  document.body.appendChild(a);
  a.click();
  document.body.removeChild(a);
  URL.revokeObjectURL(url);
}

export async function fetchImageTags() {
  return httpRequest<{ tags: string[] }>("/api/images/tags");
}

export async function setImageTags(path: string, tags: string[]) {
  return httpRequest<{ ok: boolean; tags: string[] }>("/api/images/tags", {
    method: "POST",
    body: { path, tags },
  });
}

export async function deleteImageTag(tag: string) {
  return httpRequest<{ ok: boolean; removed_from: number }>(`/api/images/tags/${encodeURIComponent(tag)}`, {
    method: "DELETE",
  });
}

export type SystemLogFilters = { type?: string; start_date?: string; end_date?: string; q?: string; request_id?: string; error_code?: string };

export function imageRequestIdFromSearch(search: string) {
  const imageRequest = search.match(/(?:^|\/)(?:task_)?(\d{14}[a-f0-9]{26})(?:-[1-9]\d*(?:\.(?:png|jpe?g|webp|gif))?)?(?:[?#].*)?$/);
  return imageRequest?.[1];
}

function logParams(filters: SystemLogFilters) {
  const params = new URLSearchParams();
  if (filters.type) params.set("type", filters.type);
  if (filters.start_date) params.set("start_date", filters.start_date);
  if (filters.end_date) params.set("end_date", filters.end_date);
  if (filters.error_code) params.set("error_code", filters.error_code);
  const search = filters.q?.trim() ?? "";
  const imageRequest = imageRequestIdFromSearch(search);
  if (filters.request_id) params.set("request_id", filters.request_id);
  else if (imageRequest) params.set("request_id", imageRequest);
  else if (/^[a-f0-9]{32}$/.test(search)) params.set("request_id", search);
  else if (search) params.set("q", search);
  return params;
}

export async function fetchSystemLogs(filters: SystemLogFilters & { page?: number; page_size?: number; cursor?: string; direction?: "prev" | "next" }) {
  const params = logParams(filters);
  if (filters.page) params.set("page", String(filters.page));
  if (filters.page_size) params.set("page_size", String(filters.page_size));
  if (filters.cursor) params.set("cursor", filters.cursor);
  if (filters.direction) params.set("direction", filters.direction);
  return httpRequest<{ items: SystemLog[]; total: number; page: number; page_size: number; first_seq?: string; last_seq?: string }>(`/api/logs${params.toString() ? `?${params.toString()}` : ""}`);
}

export async function fetchSystemLogIds(filters: SystemLogFilters) {
  const params = logParams(filters);
  params.set("ids_only", "true");
  return httpRequest<{ ids: string[] }>(`/api/logs?${params.toString()}`);
}

export type ImageTimingStats = {
  scanned: number;
  requests: number;
  truncated: boolean;
  stages: Record<string, { samples: number; p50_ms: number; p95_ms: number }>;
  cache_hits: number;
  cache_misses: number;
  cache_stores: number;
  version_mismatches: number;
  versions_checked: number;
};

export async function fetchImageTimingStats(filters: SystemLogFilters, status: string) {
  const params = logParams(filters);
  params.set("image_timing_stats", "true");
  if (status !== "all") params.set("status", status);
  return httpRequest<ImageTimingStats>(`/api/logs?${params.toString()}`);
}

export async function deleteSystemLogs(ids: string[]) {
  return httpRequest<{ removed: number }>("/api/logs/delete", {
    method: "POST",
    body: { ids },
  });
}

export async function fetchUserKeys() {
  return httpRequest<{ items: UserKey[] }>("/api/auth/users");
}

export async function fetchMyIdentity(signal?: AbortSignal) {
  return httpRequest<{ identity: AuthIdentity }>("/api/auth/me", { signal, timeout: 15_000 });
}

export type UserKeyCreatePayload = {
  name?: string;
  key?: string;
  account_tier?: AccountTier;
  image_daily_quota?: number;
  image_daily_unlimited?: boolean;
  image_monthly_quota?: number;
  image_monthly_unlimited?: boolean;
  image_total_quota?: number;
  image_total_unlimited?: boolean;
  chat_daily_quota?: number;
  chat_daily_unlimited?: boolean;
  chat_monthly_quota?: number;
  chat_monthly_unlimited?: boolean;
  chat_total_quota?: number;
  chat_total_unlimited?: boolean;
};

export type UserKeyUpdatePayload = {
  enabled?: boolean;
  name?: string;
  key?: string;
  account_tier?: AccountTier;
  image_daily_quota?: number;
  image_daily_unlimited?: boolean;
  image_monthly_quota?: number;
  image_monthly_unlimited?: boolean;
  image_total_quota?: number;
  image_total_unlimited?: boolean;
  chat_daily_quota?: number;
  chat_daily_unlimited?: boolean;
  chat_monthly_quota?: number;
  chat_monthly_unlimited?: boolean;
  chat_total_quota?: number;
  chat_total_unlimited?: boolean;
  reset_image_daily_used?: boolean;
  reset_image_monthly_used?: boolean;
  reset_image_total_used?: boolean;
  reset_chat_daily_used?: boolean;
  reset_chat_monthly_used?: boolean;
  reset_chat_total_used?: boolean;
};

export async function createUserKey(payload: UserKeyCreatePayload) {
  return httpRequest<{ item: UserKey; key: string; items: UserKey[] }>("/api/auth/users", {
    method: "POST",
    body: {
      name: payload.name ?? "",
      ...(payload.key ? { key: payload.key } : {}),
      account_tier: payload.account_tier ?? "free",
      image_daily_quota: Math.max(0, Number(payload.image_daily_quota ?? 0) || 0),
      image_daily_unlimited: payload.image_daily_unlimited ?? true,
      image_monthly_quota: Math.max(0, Number(payload.image_monthly_quota ?? 0) || 0),
      image_monthly_unlimited: payload.image_monthly_unlimited ?? true,
      image_total_quota: Math.max(0, Number(payload.image_total_quota ?? 0) || 0),
      image_total_unlimited: Boolean(payload.image_total_unlimited),
      chat_daily_quota: Math.max(0, Number(payload.chat_daily_quota ?? 0) || 0),
      chat_daily_unlimited: payload.chat_daily_unlimited ?? true,
      chat_monthly_quota: Math.max(0, Number(payload.chat_monthly_quota ?? 0) || 0),
      chat_monthly_unlimited: payload.chat_monthly_unlimited ?? true,
      chat_total_quota: Math.max(0, Number(payload.chat_total_quota ?? 0) || 0),
      chat_total_unlimited: payload.chat_total_unlimited ?? true,
    },
  });
}

export async function updateUserKey(keyId: string, updates: UserKeyUpdatePayload) {
  return httpRequest<{ item: UserKey; items: UserKey[] }>(`/api/auth/users/${keyId}`, {
    method: "POST",
    body: updates,
  });
}

export async function deleteUserKey(keyId: string) {
  return httpRequest<{ items: UserKey[] }>(`/api/auth/users/${keyId}`, {
    method: "DELETE",
  });
}

export async function fetchUserKeyPlaintext(keyId: string) {
  return httpRequest<{ key: string; key_visible: boolean }>(`/api/auth/users/${keyId}/key`);
}

export async function regenerateUserKey(keyId: string, customKey?: string) {
  return httpRequest<{ item: UserKey; key: string; items: UserKey[] }>(
    `/api/auth/users/${keyId}/regenerate`,
    { method: "POST", body: { key: customKey ?? "" } },
  );
}

export async function fetchRegisterConfig() {
  return httpRequest<{ register: RegisterConfig }>("/api/register");
}

export async function updateRegisterConfig(updates: Partial<RegisterConfig>) {
  return httpRequest<{ register: RegisterConfig }>("/api/register", {
    method: "POST",
    body: updates,
  });
}

export async function startRegister() {
  return httpRequest<{ register: RegisterConfig }>("/api/register/start", { method: "POST" });
}

export async function stopRegister() {
  return httpRequest<{ register: RegisterConfig }>("/api/register/stop", { method: "POST" });
}

export async function resetRegister() {
  return httpRequest<{ register: RegisterConfig }>("/api/register/reset", { method: "POST" });
}

export const accountRepairStartedKey = "accounts.repairStartedAt";

export async function startRegisterRepair() {
  const data = await httpRequest<{ register: RegisterConfig }>("/api/register/repair", { method: "POST" });
  try {
    window.localStorage.setItem(accountRepairStartedKey, String(Date.now()));
  } catch {
    // Other tabs also check on focus when browser storage is unavailable.
  }
  return data;
}

// ── CPA (CLIProxyAPI) ──────────────────────────────────────────────

export type CPAPool = {
  id: string;
  name: string;
  base_url: string;
  import_job?: CPAImportJob | null;
};

export type CPARemoteFile = {
  name: string;
  email: string;
};

export type CPAImportJob = {
  job_id: string;
  status: "pending" | "running" | "completed" | "failed";
  created_at: string;
  updated_at: string;
  total: number;
  completed: number;
  added: number;
  skipped: number;
  refreshed: number;
  failed: number;
  errors: Array<{ name: string; error: string }>;
};

export async function fetchCPAPools() {
  return httpRequest<{ pools: CPAPool[] }>("/api/cpa/pools");
}

export async function createCPAPool(pool: { name: string; base_url: string; secret_key: string }) {
  return httpRequest<{ pool: CPAPool; pools: CPAPool[] }>("/api/cpa/pools", {
    method: "POST",
    body: pool,
  });
}

export async function updateCPAPool(
  poolId: string,
  updates: { name?: string; base_url?: string; secret_key?: string },
) {
  return httpRequest<{ pool: CPAPool; pools: CPAPool[] }>(`/api/cpa/pools/${poolId}`, {
    method: "POST",
    body: updates,
  });
}

export async function deleteCPAPool(poolId: string) {
  return httpRequest<{ pools: CPAPool[] }>(`/api/cpa/pools/${poolId}`, {
    method: "DELETE",
  });
}

export async function fetchCPAPoolFiles(poolId: string) {
  return httpRequest<{ pool_id: string; files: CPARemoteFile[] }>(`/api/cpa/pools/${poolId}/files`);
}

export async function startCPAImport(poolId: string, names: string[]) {
  return httpRequest<{ import_job: CPAImportJob | null }>(`/api/cpa/pools/${poolId}/import`, {
    method: "POST",
    body: { names },
  });
}

export async function fetchCPAPoolImportJob(poolId: string) {
  return httpRequest<{ import_job: CPAImportJob | null }>(`/api/cpa/pools/${poolId}/import`);
}

// ── Sub2API ────────────────────────────────────────────────────────

export type Sub2APIServer = {
  id: string;
  name: string;
  base_url: string;
  email: string;
  has_api_key: boolean;
  group_id: string;
  import_job?: CPAImportJob | null;
};

export type Sub2APIRemoteAccount = {
  id: string;
  name: string;
  email: string;
  plan_type: string;
  status: string;
  expires_at: string;
  has_refresh_token: boolean;
};

export type Sub2APIRemoteGroup = {
  id: string;
  name: string;
  description: string;
  platform: string;
  status: string;
  account_count: number;
  active_account_count: number;
};

export async function fetchSub2APIServers() {
  return httpRequest<{ servers: Sub2APIServer[] }>("/api/sub2api/servers");
}

export async function createSub2APIServer(server: {
  name: string;
  base_url: string;
  email: string;
  password: string;
  api_key: string;
  group_id: string;
}) {
  return httpRequest<{ server: Sub2APIServer; servers: Sub2APIServer[] }>("/api/sub2api/servers", {
    method: "POST",
    body: server,
  });
}

export async function updateSub2APIServer(
  serverId: string,
  updates: {
    name?: string;
    base_url?: string;
    email?: string;
    password?: string;
    api_key?: string;
    group_id?: string;
  },
) {
  return httpRequest<{ server: Sub2APIServer; servers: Sub2APIServer[] }>(`/api/sub2api/servers/${serverId}`, {
    method: "POST",
    body: updates,
  });
}

export async function fetchSub2APIServerGroups(serverId: string) {
  return httpRequest<{ server_id: string; groups: Sub2APIRemoteGroup[] }>(
    `/api/sub2api/servers/${serverId}/groups`,
  );
}

export async function deleteSub2APIServer(serverId: string) {
  return httpRequest<{ servers: Sub2APIServer[] }>(`/api/sub2api/servers/${serverId}`, {
    method: "DELETE",
  });
}

export async function fetchSub2APIServerAccounts(serverId: string) {
  return httpRequest<{ server_id: string; accounts: Sub2APIRemoteAccount[] }>(
    `/api/sub2api/servers/${serverId}/accounts`,
  );
}

export async function startSub2APIImport(serverId: string, accountIds: string[]) {
  return httpRequest<{ import_job: CPAImportJob | null }>(`/api/sub2api/servers/${serverId}/import`, {
    method: "POST",
    body: { account_ids: accountIds },
  });
}

export async function fetchSub2APIImportJob(serverId: string) {
  return httpRequest<{ import_job: CPAImportJob | null }>(`/api/sub2api/servers/${serverId}/import`);
}

// ── Upstream proxy ────────────────────────────────────────────────

export type ProxySettings = {
  enabled: boolean;
  url: string;
};

export type ProxyTestResult = {
  ok: boolean;
  status: number;
  latency_ms: number;
  error: string | null;
};

export type ProxyNode = {
  id: string;
  name: string;
  url: string;
  enabled: boolean;
  image_concurrency_limit: number;
  notes: string;
  health: { state: "unknown" | "healthy" | "unhealthy"; checked_at?: string; latency_ms?: number; error?: string };
  success_count: number;
  fail_count: number;
};

export type ProxyNodeImportResult = {
  nodes: Array<{ url: string; image_concurrency_limit: number }>;
  added_count: number;
  duplicate_count: number;
  invalid_count: number;
  invalid_items: Array<{ line: number; raw: string; reason: string }>;
};

export type ProxyGroup = {
  id: string;
  name: string;
  strategy: "request_random" | "time_window" | "round_robin";
  rotation_interval_minutes: number;
  enabled: boolean;
  notes: string;
  nodes: ProxyNode[];
  health: { state: "unknown" | "healthy" | "unhealthy" };
};

export type ProxyReference = { mode: "direct" | "group" | "custom"; group_id: string; url: string };
export type ProxyView = {
  schema_version: number;
  generated_at: string;
  default_reference: ProxyReference;
  fallback_reference: ProxyReference | null;
  groups: ProxyGroup[];
};

export async function fetchProxy() {
  return httpRequest<{ proxy: ProxySettings }>("/api/proxy");
}

export async function updateProxy(updates: { enabled?: boolean; url?: string }) {
  return httpRequest<{ proxy: ProxySettings }>("/api/proxy", {
    method: "POST",
    body: updates,
  });
}

export async function testProxy(url?: string) {
  return httpRequest<{ result: ProxyTestResult }>("/api/proxy/test", {
    method: "POST",
    body: { url: url ?? "" },
  });
}

export async function fetchProxyGroups() {
  return httpRequest<{ groups: ProxyGroup[] }>("/api/proxy/groups");
}

export async function fetchProxyView() {
  return httpRequest<ProxyView>("/api/proxy/view");
}

export async function saveProxyDefaults(payload: { default_reference: ProxyReference; fallback_reference: ProxyReference | null }) {
  return httpRequest<{ default_reference: ProxyReference; fallback_reference: ProxyReference | null }>("/api/proxy/defaults", { method: "POST", body: payload });
}

export async function saveProxyGroup(payload: {
  id?: string;
  name: string;
  strategy: ProxyGroup["strategy"];
  rotation_interval_minutes: number;
  enabled: boolean;
  notes?: string;
  nodes: Array<{ id?: string; name?: string; url: string; enabled?: boolean; image_concurrency_limit?: number; notes?: string }>;
}) {
  return httpRequest<{ group: ProxyGroup }>("/api/proxy/groups", { method: "POST", body: payload });
}

export async function deleteProxyGroup(id: string) {
  return httpRequest<{ deleted_id: string }>(`/api/proxy/groups/${encodeURIComponent(id)}`, { method: "DELETE" });
}

export async function testProxyGroup(payload: { id?: string; node_id?: string; url?: string }) {
  return httpRequest<{
    summary: { status: "success" | "partial" | "failed"; total: number; succeeded: number; failed: number; message: string };
    results: Array<{ node_id: string; result: ProxyTestResult }>;
  }>("/api/proxy/groups/test", { method: "POST", body: payload });
}

export async function importProxyNodes(payload: { residential?: boolean; text: string; existing_urls: string[] }) {
  return httpRequest<ProxyNodeImportResult>("/api/proxy/nodes/import", { method: "POST", body: payload });
}

export type RegisterMihomoOptions = { controller: string; secret: string; config_path: string; group: string; port_start: number };
export function readRegisterMihomoGroups(options: RegisterMihomoOptions) {
  return httpRequest<{ groups: Array<{ name: string; nodes: number; members: number }>; controller: string; config_path: string }>("/api/register/mihomo/groups", { method: "POST", body: options });
}
export function applyRegisterMihomo(options: RegisterMihomoOptions) {
  return httpRequest<{ group: ProxyGroup; proxy: string }>("/api/register/mihomo/apply", { method: "POST", body: options });
}

/* ───────── 公共画廊 ───────── */

export type GalleryItem = {
  id: string;
  url: string;
  image_rel: string;
  prompt: string;
  model: string;
  size: string;
  width: number;
  height: number;
  publisher_name: string;
  created_at: number;
  status: "visible" | "hidden" | string;
  /**
   * 图生图标记。后端在 publish 时检测 image_edits set，命中就强制把 prompt
   * 落空并置 is_edit=true。前端据此把 prompt 区换成"提示词依赖参考图"提示卡，
   * 避免别人复制了一段对参考图的修改指令以为能复现，结果完全跑偏。
   */
  is_edit?: boolean;
  /**
   * 后端 _public_view 派生：当前请求者是否就是这条画廊的发布者。
   * 用于在画廊详情里给「我的发布」额外暴露撤回入口；admin 不依赖这个字段，
   * 走自己那套 hide/unhide/permanent delete 流程。
   * 后端只在 viewer_id 非空且与 publisher_id 一致时才置 true，绝不暴露 publisher_id 本身。
   */
  is_mine?: boolean;
};

export type GalleryFeedResponse = {
  items: GalleryItem[];
  next_cursor: string;
};

export async function fetchGalleryFeed(opts: {
  cursor?: string | null;
  limit?: number;
  includeHidden?: boolean;
}) {
  const params = new URLSearchParams();
  if (opts.cursor) params.set("cursor", opts.cursor);
  params.set("limit", String(opts.limit ?? 24));
  if (opts.includeHidden) params.set("include_hidden", "true");
  return httpRequest<GalleryFeedResponse>(`/api/gallery/feed?${params.toString()}`);
}

export async function fetchGalleryItem(id: string) {
  return httpRequest<{ item: GalleryItem }>(`/api/gallery/items/${id}`);
}

export async function publishGalleryItem(body: {
  image_rel: string;
  prompt: string;
  model?: string;
  size?: string;
  width?: number;
  height?: number;
}) {
  return httpRequest<{ item: GalleryItem }>("/api/gallery/publish", {
    method: "POST",
    body,
  });
}

/**
 * 批量查"哪些 rel 发过画廊"。给"我的作品"页 / 管理员日志图片视图 reload 时
 * 一次播种 publishStates，否则刷新后角标会丢（state 是前端 Map，重 mount 即清空）。
 *
 * 后端只返回查到记录的 rel，未发布的 rel 不在 items key 里。
 *
 * admin 调用时后端自动按 check_any_publisher=True 跨用户查询，并在每条记录
 * 附带 publisher_name；普通 user 查到的永远是自己发的，publisher_name 也会填。
 */
export async function getMyPublishedBatch(image_rels: string[]) {
  return httpRequest<{
    items: Record<
      string,
      { published: boolean; id: string; status: string; publisher_name?: string }
    >;
  }>("/api/gallery/published/batch", {
    method: "POST",
    body: { image_rels },
  });
}

export async function unpublishGalleryItem(id: string) {
  return httpRequest<{ ok: boolean }>(`/api/gallery/items/${id}`, {
    method: "DELETE",
  });
}

export async function hideGalleryItem(id: string) {
  return httpRequest<{ ok: boolean }>(`/api/gallery/items/${id}/hide`, {
    method: "POST",
  });
}

export async function unhideGalleryItem(id: string) {
  return httpRequest<{ ok: boolean }>(`/api/gallery/items/${id}/unhide`, {
    method: "POST",
  });
}

export type ChatStreamMessage = { role: "user" | "assistant" | "system"; content: string | Array<Record<string, unknown>> };
export type ChatPersistedMessage = { role: "user" | "assistant" | "system"; content: string };
export type ChatAccountType = string;
export type ChatAccountTypeItem = ChatAccountType | { type?: string; label?: string };

export type ChatStreamEvent =
  | { type: "conversation.id"; conversation_id: string; upstream_conversation_id?: string; message_id?: string; current_node?: string }
  | { type: "delta"; text: string; conversation_id?: string; upstream_conversation_id?: string; message_id?: string; current_node?: string }
  | { type: "done"; conversation_id?: string; upstream_conversation_id?: string; message_id?: string; current_node?: string }
  | { type: "error"; message: string };

export type ChatConversation = {
  id: string;
  title: string;
  messages: ChatPersistedMessage[];
  upstream_conversation_id: string;
  created_at: string | number;
  updated_at: string | number;
};

export async function listChatConversations() {
  return httpRequest<{ items: Omit<ChatConversation, "messages">[] }>("/api/chat/conversations?summary=true");
}

export function fetchChatConversation(id: string) {
  return httpRequest<{ item: ChatConversation }>(`/api/chat/conversations/${encodeURIComponent(id)}`);
}

export async function fetchChatAccountTypes() {
  return httpRequest<{ items: ChatAccountTypeItem[] }>("/api/chat/account-types");
}

export async function saveChatConversation(payload: {
  id?: string;
  title?: string;
  messages: ChatPersistedMessage[];
  upstream_conversation_id?: string;
}) {
  return httpRequest<{ item: ChatConversation }>("/api/chat/conversations", {
    method: "POST",
    body: {
      ...(payload.id ? { id: payload.id } : {}),
      title: payload.title ?? "",
      messages: payload.messages,
      ...(payload.upstream_conversation_id ? { upstream_conversation_id: payload.upstream_conversation_id } : {}),
    },
  });
}

export async function deleteChatConversation(conversationId: string) {
  return httpRequest<{ ok: boolean }>(`/api/chat/conversations/${encodeURIComponent(conversationId)}`, {
    method: "DELETE",
  });
}

/**
 * /api/chat/stream 直读：fetch + ReadableStream 解 SSE。
 * 不走 axios 是因为 axios 默认全量缓冲，没法做流式增量渲染。
 * 调用方拿到 AsyncIterable<ChatStreamEvent>，按事件类型自己派发。
 * abortSignal 透传：用户按"停止生成"时上层 controller.abort() 即可。
 */
function normalizeChatStreamEvent(payload: unknown): ChatStreamEvent | null {
  if (!payload || typeof payload !== "object") return null;
  const item = payload as Record<string, unknown>;
  const type = String(item.type || "");
  const conversationId = typeof item.conversation_id === "string" ? item.conversation_id : undefined;
  const upstreamConversationId = typeof item.upstream_conversation_id === "string" ? item.upstream_conversation_id : undefined;
  const messageId = typeof item.message_id === "string" ? item.message_id : undefined;
  const currentNode = typeof item.current_node === "string" ? item.current_node : undefined;

  if (type === "conversation.id") {
    return { type: "conversation.id", conversation_id: conversationId || upstreamConversationId || "", upstream_conversation_id: upstreamConversationId, message_id: messageId, current_node: currentNode };
  }
  if (type === "delta" || type === "conversation.delta") {
    const text = typeof item.delta === "string" ? item.delta : typeof item.text === "string" ? item.text : "";
    return { type: "delta", text, conversation_id: conversationId, upstream_conversation_id: upstreamConversationId, message_id: messageId, current_node: currentNode };
  }
  if (type === "done" || type === "conversation.done") {
    return { type: "done", conversation_id: conversationId, upstream_conversation_id: upstreamConversationId, message_id: messageId, current_node: currentNode };
  }
  if (type === "error" || type === "conversation.error") {
    const message = typeof item.message === "string" ? item.message : typeof item.error === "string" ? item.error : "对话失败";
    return { type: "error", message };
  }
  return null;
}

export async function* streamChat(
  body: {
    model: string;
    messages: ChatStreamMessage[];
    size?: string;
    resolution?: string;
    conversation_id?: string;
    conversation_local_id?: string;
    force_switch_account?: boolean;
    account_type?: ChatAccountType;
  },
  abortSignal?: AbortSignal,
): AsyncGenerator<ChatStreamEvent, void, void> {
  const authKey = await getStoredAuthKey();
  const baseUrl = webConfig.apiUrl.replace(/\/$/, "");
  const response = await fetch(`${baseUrl}/api/chat/stream`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      ...(authKey ? { Authorization: `Bearer ${authKey}` } : {}),
    },
    body: JSON.stringify(body),
    signal: abortSignal,
  });
  if (!response.ok || !response.body) {
    let message = `请求失败 (${response.status})`;
    try {
      const payload = await response.json();
      const detail = payload?.detail ?? payload?.error ?? payload?.message;
      if (typeof detail === "string" && detail.trim()) message = detail;
      else if (detail && typeof detail === "object" && typeof detail.error === "string") message = detail.error;
    } catch {
      // 非 JSON 错误体走默认 message
    }
    throw new Error(message);
  }
  const reader = response.body.getReader();
  const decoder = new TextDecoder("utf-8");
  let buffer = "";
  try {
    while (true) {
      const { value, done } = await reader.read();
      if (done) break;
      buffer += decoder.decode(value, { stream: true });
      // SSE 用空行分帧；data: 行可能跨 chunk 到达，所以攒到双换行再切。
      let separator = buffer.indexOf("\n\n");
      while (separator >= 0) {
        const frame = buffer.slice(0, separator);
        buffer = buffer.slice(separator + 2);
        const dataLine = frame.split("\n").find((line) => line.startsWith("data:"));
        if (dataLine) {
          const raw = dataLine.slice(5).trim();
          if (raw) {
            try {
              const event = normalizeChatStreamEvent(JSON.parse(raw));
              if (event) yield event;
            } catch {
              // 异常 payload 跳过即可，正常流不会落到这里
            }
          }
        }
        separator = buffer.indexOf("\n\n");
      }
    }
  } finally {
    try { reader.releaseLock(); } catch { /* noop */ }
  }
}
