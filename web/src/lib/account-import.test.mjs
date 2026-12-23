import assert from "node:assert/strict";
import { test } from "node:test";
import { normalizeAccountImportRecord, parseAccountImportJSON, readImportProgress } from "./account-import.ts";

test("streamed import reads a split UTF-8 message and final result in the same chunk", async () => {
  const first = { progress_id: "job", done: false, errors: [{ error: "无效记录" }] };
  const last = { progress_id: "job", done: true, failed: 1 };
  const bytes = new TextEncoder().encode(`${JSON.stringify(first)}\n${JSON.stringify(last)}\n`);
  const split = bytes.findIndex(value => value > 127) + 1;
  let cancelled = false;
  const body = new ReadableStream({
    start(controller) {
      controller.enqueue(bytes.slice(0, split));
      controller.enqueue(bytes.slice(split));
    },
    cancel() { cancelled = true; },
  });
  assert.deepEqual(await Array.fromAsync(readImportProgress(body)), [first, last]);
  assert.equal(cancelled, true);
  assert.equal(body.locked, false);
});

test("a disconnected import stream never invents a completion", async () => {
  const first = { progress_id: "job", done: false };
  const body = new Response(`${JSON.stringify(first)}\n`).body;
  assert.deepEqual(await Array.fromAsync(readImportProgress(body)), [first]);
  assert.equal(body.locked, false);
});

test("preview and import keep invalid row numbers without rejected data", () => {
  const result = parseAccountImportJSON([
    { accessToken: "first" }, { password: "do-not-submit" }, { credentials: { token: "third" } }, null,
  ], "batch.json");
  assert.equal(result.rejected, 2);
  assert.deepEqual(result.rows, [result.records[0], {}, result.records[1], {}]);
  assert.deepEqual(result.rows.map(row => row.access_token), ["first", undefined, "third", undefined]);
});

test("standalone Web export array preserves credentials and source", () => {
  const input = [{ auth_mode: "web", email: "web@example.com", password: "fixture-password", mfa_secret: "FIXTURESECRET", tokens: { access_token: "at", refresh_token: "rt", id_token: "id" }, credentials: { access_token: "at", client_id: "web-client", chatgpt_user_id: "user-1", expires_at: "2026-12-01T00:00:00Z" } }];
  const { records, rejected } = parseAccountImportJSON(input, "codex-sub2api.json");
  assert.equal(records.length, 1);
  assert.equal(rejected, 0);
  const record = records[0];
  for (const [key, value] of Object.entries({ access_token: "at", refresh_token: "rt", id_token: "id", client_id: "web-client", source_type: "web", password: "fixture-password", mfa_secret: "FIXTURESECRET", user_id: "user-1" })) {
    assert.equal(record[key], value);
  }
  assert.equal(input[0].access_token, undefined);
});

test("flat CPA, credentials-only Codex and wrapped arrays remain supported", () => {
  const { records, rejected } = parseAccountImportJSON({ accounts: [{ accessToken: "flat", type: "codex" }, { credentials: { access_token: "nested", auth_mode: "codex", password: "pw", mfa_secret: "secret" } }, {}, null, "invalid"] }, "accounts.json");
  assert.deepEqual(records.map(record => record.access_token), ["flat", "nested"]);
  assert.equal(records[1].source_type, "codex");
  assert.equal(records[1].password, "pw");
  assert.equal(records[1].mfa_secret, "secret");
  assert.equal(rejected, 3);
  assert.equal(parseAccountImportJSON({ access_token: "single", refresh_token: "refresh" }, "cpa.json").records[0].refresh_token, "refresh");
});

test("Sub2API data envelope and credentials.token are supported", () => {
  const { records, rejected } = parseAccountImportJSON({
    data: {
      type: "sub2api-data",
      accounts: [{ name: "sub2api@example.com", type: "oauth", credentials: { token: "sub2api-at", refresh_token: "sub2api-rt" } }],
    },
  }, "sub2api.json");
  assert.equal(rejected, 0);
  assert.equal(records.length, 1);
  assert.equal(records[0].access_token, "sub2api-at");
  assert.equal(records[0].refresh_token, "sub2api-rt");
  assert.equal(records[0].email, "sub2api@example.com");
});

test("file import normalizes explicit RT fields without borrowing mailbox credentials", () => {
  const { rows, rejected } = parseAccountImportJSON([
    { accessToken: "at", refreshToken: " new ", tokens: { refresh_token: "older" } },
    { credentials: { accessToken: "at", refreshToken: "nested" } },
    { access_token: "at", refresh_token: "canonical", refreshToken: "alias" },
    { access_token: "at", refresh_token: " ", auth: { refreshToken: "fallback" } },
    { access_token: "at", refresh_token: false, mailbox: { refresh_token: "mail-only" } },
    { access_token: "at", refresh_token: null, has_refresh_token: true },
  ], "accounts.json");
  assert.equal(rejected, 0);
  assert.deepEqual(rows.map(r => r.refresh_token), ["new", "nested", "canonical", "fallback", undefined, undefined]);
});

test("top-level fields take precedence and remote assignments stay nested", () => {
  const record = normalizeAccountImportRecord({ access_token: "top", source_type: "web", auth_mode: "codex", email: "top@example.com", credentials: { access_token: "nested", group_id: "remote-group", proxy: "remote-proxy", email: "nested@example.com" }, tokens: { refresh_token: "rt" } });
  assert.equal(record.access_token, "top");
  assert.equal(record.source_type, "web");
  assert.equal(record.email, "top@example.com");
  assert.equal(record.refresh_token, "rt");
  assert.equal(record.group_id, undefined);
  assert.equal(record.proxy, undefined);
  for (const value of [null, [], {}, "bad", 3, { access_token: 123 }]) assert.equal(normalizeAccountImportRecord(value), null);
});
