"use client";

import { useRouter } from "next/navigation";
import { useRef, useState, type ChangeEvent } from "react";
import {
  ArrowLeft,
  Bot,
  ExternalLink,
  FileJson,
  FileText,
  Files,
  KeyRound,
  LoaderCircle,
  LogIn,
  ServerCog,
  Upload,
  Copy,
} from "lucide-react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Textarea } from "@/components/ui/textarea";
import { createAccounts, finishOAuthLogin, previewAccounts, startOAuthLogin, type AccountImportRecord, type AccountImportStream, type AccountSourceType, type OAuthLoginStartResponse } from "@/lib/api";
import { parseAccountImportJSON } from "@/lib/account-import";
import { cn } from "@/lib/utils";

type ImportMethod = "menu" | "token" | "session" | "cpa" | "oauth";

type ImportSelection = {
  tokens: string[];
  source?: AccountSourceType;
  records?: AccountImportRecord[];
  successText?: string;
};

type AccountImportDialogProps = {
  disabled?: boolean;
  onImported: (progressId?: string, stream?: AccountImportStream) => void;
};

type PendingCpaImport = {
  records: AccountImportRecord[];
  parsedFileCount: number;
  errorCount: number;
};

const sessionUrl = "https://chatgpt.com/api/auth/session";

function splitTokens(value: string) {
  return value
    .split(/\r?\n/)
    .map((item) => item.trim())
    .filter(Boolean);
}

function getSessionAccessToken(value: unknown) {
  const token = (value as { accessToken?: unknown })?.accessToken;
  return typeof token === "string" ? token.trim() : "";
}

function getCpaAccessToken(value: unknown) {
  const payload = value as { access_token?: unknown; accessToken?: unknown };
  const token = payload?.access_token ?? payload?.accessToken;
  return typeof token === "string" ? token.trim() : "";
}

function readFileAsText(file: File) {
  return new Promise<string>((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => resolve(typeof reader.result === "string" ? reader.result : "");
    reader.onerror = () => reject(reader.error ?? new Error(`读取文件失败: ${file.name}`));
    reader.readAsText(file);
  });
}

function MethodCard({
  title,
  description,
  icon: Icon,
  onClick,
}: {
  title: string;
  description: string;
  icon: typeof KeyRound;
  onClick: () => void;
}) {
  return (
    <button
      type="button"
      onClick={onClick}
      className="w-full rounded-2xl border border-stone-200 bg-white p-0 text-left transition hover:border-stone-300 hover:bg-stone-50"
    >
      <Card className="rounded-2xl border-0 bg-transparent shadow-none">
        <CardContent className="flex items-start gap-4 p-4">
          <div className="rounded-xl bg-stone-100 p-3 text-stone-700">
            <Icon className="size-5" />
          </div>
          <div className="space-y-1">
            <div className="text-sm font-semibold text-stone-900">{title}</div>
            <div className="text-sm leading-6 text-stone-500">{description}</div>
          </div>
        </CardContent>
      </Card>
    </button>
  );
}

export function AccountImportDialog({ disabled, onImported }: AccountImportDialogProps) {
  const router = useRouter();
  const [open, setOpen] = useState(false);
  const [method, setMethod] = useState<ImportMethod>("menu");
  const [tokenInput, setTokenInput] = useState("");
  const [sessionInput, setSessionInput] = useState("");
  const [sourceType, setSourceType] = useState<AccountSourceType>();
  const [isSubmitting, setIsSubmitting] = useState(false);
  const [pendingCpaImport, setPendingCpaImport] = useState<PendingCpaImport | null>(null);
  const [confirmOpen, setConfirmOpen] = useState(false);
  const [preview, setPreview] = useState<(ImportSelection & { data: Awaited<ReturnType<typeof previewAccounts>> }) | null>(null);
  const [oauthEmailHint, setOauthEmailHint] = useState("");
  const [oauthSession, setOauthSession] = useState<OAuthLoginStartResponse | null>(null);
  const [oauthCallbackInput, setOauthCallbackInput] = useState("");
  const [oauthStarting, setOauthStarting] = useState(false);

  const txtInputRef = useRef<HTMLInputElement | null>(null);
  const cpaInputRef = useRef<HTMLInputElement | null>(null);

  const resetState = () => {
    setMethod("menu");
    setTokenInput("");
    setSessionInput("");
    setSourceType(undefined);
    setPendingCpaImport(null);
    setConfirmOpen(false);
    setPreview(null);
    setOauthEmailHint("");
    setOauthSession(null);
    setOauthCallbackInput("");
    setOauthStarting(false);
  };

  const handleOpenChange = (nextOpen: boolean) => {
    setOpen(nextOpen);
    if (!nextOpen) {
      resetState();
    }
  };

  const submitTokens = async (
    { tokens, source, records = [], successText }: ImportSelection,
    confirmed = false,
  ) => {
    const normalizedTokens = tokens.map((item) => item.trim()).filter(Boolean);
    if (normalizedTokens.length === 0 && !records.some(getCpaAccessToken)) {
      toast.error("请先提供至少一个可用 Token");
      return;
    }

    setIsSubmitting(true);
    try {
      if (!confirmed) {
        const data = await previewAccounts(normalizedTokens, source, records);
        setPreview({ data, tokens: normalizedTokens, source, records, successText });
        setConfirmOpen(true);
        return;
      }
      const data = await createAccounts(normalizedTokens, source, records);
      onImported(data.progress_id, data.stream);
      setOpen(false);
      resetState();

      const signupCount = data.signup_tokens ?? 0;
      if (data.progress_id) {
        toast.success(`已接收 ${data.total} 条记录，正在后台刷新额度和套餐${signupCount ? `，其中 ${signupCount} 个带注册阶段标记` : ""}`);
        return;
      }
      const mergedNote = data.merged ? `，同邮箱合并 ${data.merged} 个` : "";
      const duplicateNote = data.duplicates ? `，批内去重 ${data.duplicates} 条` : "";
      const existingNote = data.skipped ? `，已有账号 ${data.skipped} 个` : "";
      const summary = `${successText ?? "导入完成"}，新增 ${data.added ?? 0} 个${existingNote}${duplicateNote}${mergedNote}，额度已确认 ${data.refreshed ?? 0} 个，额度未知 ${data.quota_unknown ?? 0} 个`;
      const signupNote = signupCount > 0 ? `，其中 ${signupCount} 个带注册阶段标记` : "";
      if ((data.errors?.length ?? 0) > 0) {
        const firstError = data.errors?.[0]?.error;
        toast.error(
          `${summary}${signupNote}，处理失败 ${data.errors?.length ?? 0} 条${firstError ? `，首个错误：${firstError}` : ""}`,
        );
      } else if (signupCount > 0) {
        toast.warning(`${summary}${signupNote}`);
      } else {
        toast.success(summary);
      }
    } catch (error) {
      const message = error instanceof Error ? error.message : "导入账户失败";
      toast.error(message);
    } finally {
      setIsSubmitting(false);
    }
  };

  const handleImportTokenText = async () => {
    await submitTokens({ tokens: splitTokens(tokenInput), source: sourceType, successText: "Access Token 导入完成" });
  };

  const handleTxtSelected = async (event: ChangeEvent<HTMLInputElement>) => {
    const file = event.target.files?.[0];
    event.target.value = "";

    if (!file) {
      return;
    }

    try {
      const content = await readFileAsText(file);
      const tokens = splitTokens(content);

      if (tokens.length === 0) {
        toast.error("TXT 文件里没有读取到有效 Token");
        return;
      }

      setTokenInput((prev) => {
        const next = [...splitTokens(prev), ...tokens];
        return next.join("\n");
      });
      toast.success(`已从 ${file.name} 读取 ${tokens.length} 个 Token`);
    } catch (error) {
      const message = error instanceof Error ? error.message : "读取 TXT 文件失败";
      toast.error(message);
    }
  };

  const handleImportSessionJson = async () => {
    if (!sessionInput.trim()) {
      toast.error("请先粘贴完整 Session JSON");
      return;
    }

    try {
      const payload = JSON.parse(sessionInput) as unknown;
      const token = getSessionAccessToken(payload);

      if (!token) {
        toast.error("未从 Session JSON 中提取到 accessToken");
        return;
      }

      await submitTokens({ tokens: [token], source: "web", successText: "Session JSON 导入完成" });
    } catch (error) {
      const message = error instanceof Error ? error.message : "Session JSON 解析失败";
      toast.error(message);
    }
  };

  const handleStartOAuth = async () => {
    setOauthStarting(true);
    try {
      const data = await startOAuthLogin(oauthEmailHint.trim());
      setOauthSession(data);
      setOauthCallbackInput("");
      window.open(data.authorize_url, "_blank", "noopener,noreferrer");
      toast.success("已打开 OpenAI 授权页面，请登录后复制 callback URL 回来");
    } catch (error) {
      toast.error(error instanceof Error ? error.message : "OAuth 起始失败");
    } finally {
      setOauthStarting(false);
    }
  };

  const handleFinishOAuth = async () => {
    if (!oauthSession || !oauthCallbackInput.trim()) {
      toast.error("请先获取授权会话并粘贴 callback URL 或 code");
      return;
    }
    setIsSubmitting(true);
    try {
      const data = await finishOAuthLogin(oauthSession.session_id, oauthCallbackInput.trim());
      onImported();
      setOpen(false);
      resetState();
      if ((data.errors?.length ?? 0) > 0) {
        toast.warning(`OAuth 登录完成，新增 ${data.added ?? 0} 个，刷新失败 ${data.errors?.length ?? 0} 个`);
      } else {
        toast.success(`OAuth 登录完成，新增 ${data.added ?? 0} 个，跳过重复项 ${data.skipped ?? 0} 个`);
      }
    } catch (error) {
      toast.error(error instanceof Error ? error.message : "OAuth 换 Token 失败");
    } finally {
      setIsSubmitting(false);
    }
  };

  const handleCopyAuthorizeUrl = async () => {
    if (!oauthSession) return;
    try {
      await navigator.clipboard.writeText(oauthSession.authorize_url);
      toast.success("授权 URL 已复制到剪贴板");
    } catch {
      toast.error("复制失败，请手动选择并复制授权 URL");
    }
  };

  const handleCpaSelected = async (event: ChangeEvent<HTMLInputElement>) => {
    const files = Array.from(event.target.files ?? []);
    event.target.value = "";

    if (files.length === 0) {
      return;
    }

    try {
      const results = await Promise.all(
        files.map(async (file) => {
          const raw = await readFileAsText(file);
          const parsed = JSON.parse(raw) as unknown;
          return parseAccountImportJSON(parsed, file.name);
        }),
      );

      const records = results.flatMap((item) => item.rows);
      const parsedFileCount = results.reduce((count, item) => count + item.records.length, 0);
      const errorCount = results.reduce((count, item) => count + item.rejected, 0);

      if (parsedFileCount === 0) {
        toast.error("这些 JSON 文件里没有读取到可用 access_token");
        return;
      }

      setPendingCpaImport({
        records,
        parsedFileCount,
        errorCount,
      });
      await submitTokens({ tokens: [], records });
    } catch (error) {
      const message = error instanceof Error ? error.message : "读取账号 JSON 文件失败";
      toast.error(message);
    }
  };

  const renderMethodBody = () => {
    if (method === "oauth") {
      return (
        <div className="space-y-4">
          <button
            type="button"
            onClick={() => setMethod("menu")}
            className="inline-flex items-center gap-1 text-sm text-stone-500 transition hover:text-stone-800 dark:hover:text-stone-200"
          >
            <ArrowLeft className="size-4" />
            返回导入方式
          </button>
          <div className="rounded-2xl border border-border bg-muted/40 p-4 text-sm leading-6 text-muted-foreground">
            生成授权链接后，在新标签页登录 ChatGPT；登录完成后复制 callback URL，回到这里完成导入。系统会保存 refresh token 并自动续期。
          </div>
          <div className="space-y-2">
            <label className="text-sm font-medium text-foreground">邮箱（可选预填）</label>
            <input
              type="email"
              value={oauthEmailHint}
              onChange={(event) => setOauthEmailHint(event.target.value)}
              disabled={Boolean(oauthSession) || oauthStarting}
              placeholder="you@example.com"
              className="w-full rounded-xl border border-border bg-card px-3 py-2 text-sm text-foreground outline-none focus:border-primary"
            />
          </div>
          {!oauthSession ? (
            <Button type="button" onClick={() => void handleStartOAuth()} disabled={oauthStarting}>
              {oauthStarting ? <LoaderCircle className="size-4 animate-spin" /> : <ExternalLink className="size-4" />}
              打开授权页面
            </Button>
          ) : (
            <div className="space-y-3">
              <div className="break-all rounded-xl border border-border bg-muted/30 p-3 font-mono text-xs text-foreground">{oauthSession.authorize_url}</div>
              <div className="flex flex-wrap gap-2">
                <Button type="button" variant="outline" onClick={() => void handleCopyAuthorizeUrl()}>
                  <Copy className="size-4" />复制授权 URL
                </Button>
                <Button type="button" variant="outline" onClick={() => window.open(oauthSession.authorize_url, "_blank", "noopener,noreferrer")}>
                  <ExternalLink className="size-4" />再次打开
                </Button>
                <Button type="button" variant="outline" onClick={() => { setOauthSession(null); setOauthCallbackInput(""); }}>
                  重新生成
                </Button>
              </div>
              <div className="space-y-2">
                <label className="text-sm font-medium text-foreground">粘贴 callback URL（或仅 code）</label>
                <Textarea
                  value={oauthCallbackInput}
                  onChange={(event) => setOauthCallbackInput(event.target.value)}
                  placeholder="https://platform.openai.com/auth/callback?code=...&state=..."
                  className="min-h-24 resize-none rounded-xl border-border font-mono text-xs"
                />
              </div>
            </div>
          )}
        </div>
      );
    }
    if (method === "token") {
      const tokenCount = splitTokens(tokenInput).length;

      return (
        <div className="space-y-4">
          <div className="flex items-center justify-between">
            <button
              type="button"
              onClick={() => setMethod("menu")}
              className="inline-flex items-center gap-1 text-sm text-stone-500 transition hover:text-stone-800"
            >
              <ArrowLeft className="size-4" />
              返回导入方式
            </button>
            <span className="text-xs text-stone-400">当前识别 {tokenCount} 个 Token</span>
          </div>
          <div className="space-y-2">
            <label className="text-sm font-medium text-stone-700">Access Token 列表</label>
            <Textarea
              placeholder="每行一个 Access Token..."
              value={tokenInput}
              onChange={(event) => setTokenInput(event.target.value)}
              className="min-h-56 resize-none rounded-xl border-stone-200"
            />
          </div>
          <div className="grid grid-cols-1 gap-2 sm:grid-cols-3">
            {([
              { value: undefined, label: "自动识别", desc: "按令牌判断，默认 Web" },
              { value: "web", label: "Web", desc: "普通 ChatGPT Web 画图" },
              { value: "codex", label: "Codex", desc: "Codex Responses 高分辨率" },
            ] as const).map((item) => {
              const active = sourceType === item.value;
              return (
                <button
                  key={item.label}
                  type="button"
                  aria-pressed={active}
                  onClick={() => setSourceType(item.value)}
                  className={cn(
                    "rounded-xl border p-3 text-left transition",
                    active
                      ? "border-stone-900 bg-stone-950 text-white"
                      : "border-stone-200 bg-white text-stone-700 hover:border-stone-300",
                  )}
                >
                  <div className="flex items-center gap-2 text-sm font-semibold">
                    {item.value === "codex" ? <Bot className="size-4" /> : <KeyRound className="size-4" />}
                    {item.label}
                  </div>
                  <div className={cn("mt-1 text-xs", active ? "text-white/65" : "text-stone-500")}>
                    {item.desc}
                  </div>
                </button>
              );
            })}
          </div>
          <div className="rounded-2xl border border-dashed border-stone-200 bg-stone-50 p-4">
            <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
              <div className="space-y-1">
                <div className="text-sm font-medium text-stone-800">从 TXT 文件导入</div>
                <div className="text-sm leading-6 text-stone-500">支持 `.txt`，文件内容也是一行一个 Token。</div>
              </div>
              <Button
                type="button"
                variant="outline"
                className="rounded-xl border-stone-200 bg-white"
                onClick={() => txtInputRef.current?.click()}
                disabled={isSubmitting}
              >
                <FileText className="size-4" />
                选择 TXT
              </Button>
            </div>
          </div>
          <input
            ref={txtInputRef}
            type="file"
            accept=".txt,text/plain"
            className="hidden"
            onChange={(event) => void handleTxtSelected(event)}
          />
        </div>
      );
    }

    if (method === "session") {
      return (
        <div className="space-y-4">
          <button
            type="button"
            onClick={() => setMethod("menu")}
            className="inline-flex items-center gap-1 text-sm text-stone-500 transition hover:text-stone-800"
          >
            <ArrowLeft className="size-4" />
            返回导入方式
          </button>
          <div className="rounded-2xl border border-stone-200 bg-stone-50 p-4 text-sm leading-6 text-stone-600">
            打开
            {" "}
            <a
              href={sessionUrl}
              target="_blank"
              rel="noreferrer"
              className="inline-flex items-center gap-1 font-medium text-stone-900 underline underline-offset-4"
            >
              {sessionUrl}
              <ExternalLink className="size-3.5" />
            </a>
            ，复制页面返回的完整 JSON，系统会自动提取其中的 `accessToken` 导入。
          </div>
          <div className="rounded-2xl border border-amber-200 bg-amber-50 p-4 text-sm leading-6 text-amber-900">
            <div className="font-medium">风险提示</div>
            <div>
              不要使用自己的大号，尽量使用不常用的小号进行导入，避免出现封号风险。本项目不承担任何封号风险责任。
            </div>
          </div>
          <div className="space-y-2">
            <label className="text-sm font-medium text-stone-700">Session JSON</label>
            <Textarea
              placeholder='粘贴完整 JSON，例如包含 "accessToken" 的对象...'
              value={sessionInput}
              onChange={(event) => setSessionInput(event.target.value)}
              className="min-h-56 resize-none rounded-xl border-stone-200 font-mono text-xs"
            />
          </div>
        </div>
      );
    }

    if (method === "cpa") {
      return (
        <div className="space-y-4">
          <button
            type="button"
            onClick={() => setMethod("menu")}
            className="inline-flex items-center gap-1 text-sm text-stone-500 transition hover:text-stone-800"
          >
            <ArrowLeft className="size-4" />
            返回导入方式
          </button>
          <div className="rounded-2xl border border-dashed border-stone-200 bg-stone-50 p-5">
            <div className="space-y-2">
              <div className="text-sm font-medium text-stone-800">选择账号 JSON 文件</div>
              <div className="text-sm leading-6 text-stone-500">
                支持 CPA 单账号对象、Sub2API 账号数组及本系统网页授权导出。自动识别 Web / Codex，保留 Token 等凭据；已有邮箱更新原账号。
              </div>
            </div>
            <Button
              type="button"
              className="mt-4 rounded-xl bg-stone-950 text-white hover:bg-stone-800"
              onClick={() => cpaInputRef.current?.click()}
              disabled={isSubmitting}
            >
              <Files className="size-4" />
              选择多个 JSON 文件
            </Button>
          </div>
          <input
            ref={cpaInputRef}
            type="file"
            accept=".json,application/json"
            multiple
            className="hidden"
            onChange={(event) => void handleCpaSelected(event)}
          />
          {pendingCpaImport ? (
            <div className="rounded-2xl border border-stone-200 bg-white p-4 text-sm leading-6 text-stone-600">
              最近一次读取到 {pendingCpaImport.parsedFileCount} 个 Token
              {pendingCpaImport.errorCount > 0 ? `，另有 ${pendingCpaImport.errorCount} 条记录未提取成功` : ""}。
            </div>
          ) : null}
        </div>
      );
    }

    return (
      <div className="space-y-3">
        <MethodCard
          title="OAuth 登录已有账号（自动刷新）"
          description="用浏览器登录自己的 ChatGPT 账号并粘贴 callback URL，自动导入 refresh token。"
          icon={LogIn}
          onClick={() => setMethod("oauth")}
        />
        <MethodCard
          title="导入 Access Token"
          description="支持直接粘贴，一行一个；也支持从 TXT 文件读取，一行一个。"
          icon={KeyRound}
          onClick={() => setMethod("token")}
        />
        <MethodCard
          title="导入 Session JSON"
          description="从 chatgpt.com 的 session 接口复制完整 JSON，自动提取 accessToken。"
          icon={FileJson}
          onClick={() => setMethod("session")}
        />
        <MethodCard
          title="导入账号 JSON 文件"
          description="支持 CPA、Sub2API 及网页授权导出，可一次选择多个 JSON 文件。"
          icon={Files}
          onClick={() => setMethod("cpa")}
        />
        <MethodCard
          title="从远程 CPA 服务器导入"
          description="前往设置页面配置远程 CPA 服务器后再执行导入。"
          icon={Files}
          onClick={() => {
            setOpen(false);
            resetState();
            router.push("/settings");
          }}
        />
        <MethodCard
          title="从 Sub2API 服务器导入"
          description="前往设置页面配置 Sub2API 服务器，再选择其中的 OpenAI 账号导入。"
          icon={ServerCog}
          onClick={() => {
            setOpen(false);
            resetState();
            router.push("/settings");
          }}
        />
      </div>
    );
  };

  const footerDisabled = disabled || isSubmitting;

  return (
    <>
      <Dialog open={open} onOpenChange={handleOpenChange}>
        <Button
          className="h-9 rounded-md bg-stone-950 px-4 text-white hover:bg-stone-800"
          onClick={() => setOpen(true)}
          disabled={disabled}
        >
          <Upload className="size-4" />
          导入
        </Button>
        <DialogContent showCloseButton={false} className="rounded-2xl p-6">
          <DialogHeader className="gap-2">
            <DialogTitle>
              {method === "menu"
                ? "导入账户"
                : method === "token"
                  ? "导入 Access Token"
                  : method === "session"
                    ? "导入 Session JSON"
                    : method === "oauth"
                      ? "OAuth 登录已有账号"
                      : "导入账号 JSON"}
            </DialogTitle>
            <DialogDescription className="text-sm leading-6">
              {method === "menu"
                ? "选择一种导入方式。导入成功后会自动拉取邮箱、类型和额度。"
                : method === "token"
                  ? "支持手动粘贴或从 TXT 文件导入，一行一个 Token。"
                  : method === "session"
                    ? "粘贴完整 Session JSON，系统会自动提取 accessToken。"
                    : method === "oauth"
                      ? "在浏览器登录后粘贴 callback URL，完成 OAuth Token 导入。"
                      : "支持一次读取多个本地 JSON 文件，并在提交前做数量确认。"}
            </DialogDescription>
          </DialogHeader>

          {renderMethodBody()}

          <DialogFooter className="pt-2">
            <Button
              variant="secondary"
              className="h-10 rounded-xl bg-stone-100 px-5 text-stone-700 hover:bg-stone-200"
              onClick={() => setOpen(false)}
              disabled={footerDisabled}
            >
              取消
            </Button>
            {method === "token" ? (
              <Button
                className="h-10 rounded-xl bg-stone-950 px-5 text-white hover:bg-stone-800"
                onClick={() => void handleImportTokenText()}
                disabled={footerDisabled}
              >
                {isSubmitting ? <LoaderCircle className="size-4 animate-spin" /> : null}
                导入 Token
              </Button>
            ) : null}
            {method === "session" ? (
              <Button
                className="h-10 rounded-xl bg-stone-950 px-5 text-white hover:bg-stone-800"
                onClick={() => void handleImportSessionJson()}
                disabled={footerDisabled}
              >
                {isSubmitting ? <LoaderCircle className="size-4 animate-spin" /> : null}
                导入 JSON
              </Button>
            ) : null}
            {method === "cpa" ? (
              <Button
                className={cn(
                  "h-10 rounded-xl bg-stone-950 px-5 text-white hover:bg-stone-800",
                  !pendingCpaImport ? "hidden" : "",
                )}
                onClick={() => void submitTokens({ tokens: [], records: pendingCpaImport?.records })}
                disabled={footerDisabled || !pendingCpaImport}
              >
                查看导入确认
              </Button>
            ) : null}
            {method === "oauth" ? (
              <Button
                className="h-10 rounded-xl bg-stone-950 px-5 text-white hover:bg-stone-800"
                onClick={() => void handleFinishOAuth()}
                disabled={footerDisabled || !oauthSession || !oauthCallbackInput.trim()}
              >
                {isSubmitting ? <LoaderCircle className="size-4 animate-spin" /> : null}
                完成导入
              </Button>
            ) : null}
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={confirmOpen} onOpenChange={setConfirmOpen}>
        <DialogContent className="rounded-2xl p-6">
          <DialogHeader className="gap-2">
            <DialogTitle>确认导入账号</DialogTitle>
            <DialogDescription className="text-sm leading-6">
              {preview && (
                <>
                  <span className="block">预计新增 {preview.data.summary.added} · 已有 {preview.data.summary.existing} · 批内重复 {preview.data.summary.duplicates}</span>
                  {method === "cpa" && preview.data.summary.rt_provided != null && (
                    <span className="block">
                      提供 RT {preview.data.summary.rt_provided} · 未提供 {preview.data.summary.added + preview.data.summary.existing - preview.data.summary.rt_provided}（保留已有 RT）
                    </span>
                  )}
                  <span className="block">格式错误 {preview.data.format_errors ?? preview.data.summary.invalid} · 邮箱冲突 {preview.data.identity_conflicts ?? 0}（跳过）</span>
                  <span className="block">未识别邮箱 {preview.data.unidentified_email ?? preview.data.unknown}（导入后核验，核验前不参与调度）</span>
                </>
              )}
              {preview?.data.errors?.map((row,i)=><span key={i} className="block text-destructive">{row.account}：{row.error}</span>)}
            </DialogDescription>
          </DialogHeader>
          <DialogFooter className="pt-2">
            <Button
              variant="secondary"
              className="h-10 rounded-xl bg-stone-100 px-5 text-stone-700 hover:bg-stone-200"
              onClick={() => setConfirmOpen(false)}
              disabled={isSubmitting}
            >
              返回
            </Button>
            <Button
              className="h-10 rounded-xl bg-stone-950 px-5 text-white hover:bg-stone-800"
              onClick={() => { if (preview) void submitTokens(preview, true); }}
              disabled={isSubmitting || !preview || preview.data.summary.added+preview.data.summary.existing===0}
            >
              {isSubmitting ? <LoaderCircle className="size-4 animate-spin" /> : null}
              确认导入有效账号
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </>
  );
}
