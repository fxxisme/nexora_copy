import type { AccountImportRecord, AccountRefreshProgress } from "./api";

export async function* readImportProgress(body: ReadableStream<Uint8Array>) {
  const reader = body.getReader();
  const decoder = new TextDecoder();
  let buffer = "";
  try {
    while (true) {
      const { value, done } = await reader.read();
      buffer += decoder.decode(value, { stream: !done });
      const lines = buffer.split("\n");
      buffer = done ? "" : lines.pop() ?? "";
      for (const line of lines) {
        if (!line.trim()) continue;
        const progress = JSON.parse(line) as AccountRefreshProgress & { signup_tokens?: number };
        if (!progress.progress_id || typeof progress.done !== "boolean") throw new Error("导入进度格式错误");
        yield progress;
        if (progress.done) return;
      }
      if (done) return;
    }
  } finally {
    await reader.cancel().catch(() => {});
    reader.releaseLock();
  }
}

function object(value: unknown): Record<string, unknown> | null {
  return value !== null && typeof value === "object" && !Array.isArray(value)
    ? value as Record<string, unknown>
    : null;
}

export function normalizeAccountImportRecord(value: unknown): AccountImportRecord | null {
  const record = object(value);
  if (!record) return null;

  // Preserve normal CPA/Nexora fields; only flatten credential fields from
  // Sub2API exports. Never treat remote groups or proxies as local assignments.
  const result: AccountImportRecord = { ...record };
  const credentials = object(record.credentials) ?? object(record.credential);
  const tokens = object(record.tokens);
  const auth = object(record.auth);
  delete result.refresh_token;
  const fields = ["access_token", "refresh_token", "id_token", "email", "client_id", "expires_at", "chatgpt_account_id", "chatgpt_user_id", "plan_type", "auth_mode", "password", "mfa_secret", "password_status", "mfa_status"];
  for (const key of fields) {
    const alias = key === "access_token" ? "accessToken" : key === "refresh_token" ? "refreshToken" : undefined;
    const value = [
      record[key],
      alias && record[alias],
      key === "access_token" ? record.token : undefined,
      credentials?.[key],
      alias && credentials?.[alias],
      tokens?.[key],
      alias && tokens?.[alias],
      auth?.[key],
      alias && auth?.[alias],
      key === "access_token" ? credentials?.token : undefined,
      key === "access_token" ? tokens?.token : undefined,
      key === "access_token" ? auth?.token : undefined,
    ]
      .find(item => typeof item === "string" && item.trim());
    if (typeof value === "string") result[key] = value.trim();
  }
  if (typeof result.access_token !== "string" || !result.access_token.trim()) return null;
  // Omit the source when it must be inferred from the token by the server.
  delete result.source_type;
  for (const field of [record.source_type, result.auth_mode]) {
    const source = typeof field === "string" ? field.trim().toLowerCase() : undefined;
    if (source === "web" || source === "codex") {
      result.source_type = source;
      break;
    }
  }
  if (!result.user_id && result.chatgpt_user_id) result.user_id = result.chatgpt_user_id;
  if (!result.email && typeof result.name === "string" && result.name.includes("@")) {
    result.email = result.name.trim();
  }
  return result;
}

export function parseAccountImportJSON(value: unknown, fileName: string) {
  const payload = object(value);
  const data = object(payload?.data);
  const items = Array.isArray(value)
    ? value
    : Array.isArray(payload?.accounts)
      ? payload.accounts
      : Array.isArray(data?.accounts)
        ? data.accounts
        : [value];
  const records: AccountImportRecord[] = [];
  const rows: AccountImportRecord[] = [];
  let rejected = 0;
  for (const item of items) {
    const record = normalizeAccountImportRecord(item);
    if (record) {
      const row = { ...record, cpa_file_name: fileName };
      records.push(row);
      rows.push(row);
    } else {
      // Preserve the original position for server validation without sending
      // the contents of a rejected record.
      rows.push({});
      rejected++;
    }
  }
  return { records, rows, rejected };
}
