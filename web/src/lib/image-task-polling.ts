import type { ImageTask } from "./api";

function waitForPoll(ms: number, signal: AbortSignal) {
  signal.throwIfAborted();
  return new Promise<void>((resolve, reject) => {
    const timer = setTimeout(() => {
      signal.removeEventListener("abort", abort);
      resolve();
    }, ms);
    function abort() {
      clearTimeout(timer);
      reject(signal.reason);
    }
    signal.addEventListener("abort", abort, { once: true });
  });
}

type ImagePollOptions = {
  signal: AbortSignal;
  isNew: boolean;
  pending: () => string[];
  query: (ids: string[], signal: AbortSignal) => Promise<{ items: ImageTask[]; missing_ids: string[] }>;
  apply: (tasks: ImageTask[]) => Promise<void>;
  submit: (ids: string[], signal: AbortSignal) => Promise<void>;
  markMissing: (ids: Set<string>) => Promise<void>;
};

// A failed query tells us nothing about acceptance. Only an explicit missing
// response permits another submission, always with the original task ID.
export async function pollImageTasks(options: ImagePollOptions) {
  const timeout = new AbortController();
  const timer = setTimeout(() => timeout.abort(), 30 * 60_000);
  const signal = AbortSignal.any([options.signal, timeout.signal]);
  try {
    return await runPoll({ ...options, signal });
  } catch (error) {
    if (timeout.signal.aborted && !options.signal.aborted) return "paused";
    throw error;
  } finally {
    clearTimeout(timer);
  }
}

async function runPoll(options: ImagePollOptions) {
  const { signal, pending, query, apply, submit, markMissing } = options;
  const attempts = new Map<string, number>();
  const submitMissing = async (ids: string[]) => {
    const exhausted = new Set(ids.filter((id) => (attempts.get(id) ?? 0) >= 3));
    if (exhausted.size) await markMissing(exhausted);
    signal.throwIfAborted();
    const retry = ids.filter((id) => !exhausted.has(id));
    if (retry.length === 0) return;
    for (const id of retry) attempts.set(id, (attempts.get(id) ?? 0) + 1);
    await submit(retry, signal);
  };

  signal.throwIfAborted();
  if (options.isNew) await submitMissing(pending());
  let failures = 0;
  let delay = options.isNew ? 3000 : 0;
  while (pending().length > 0) {
    signal.throwIfAborted();
    if (delay) await waitForPoll(delay, signal);
    signal.throwIfAborted();
    const ids = pending();
    if (!ids.length) break;
    let result: Awaited<ReturnType<typeof query>>;
    try {
      result = await query(ids, signal);
    } catch {
      signal.throwIfAborted();
      if (++failures >= 6) return "paused";
      delay = Math.min(30_000, 2000 * 2 ** failures);
      continue;
    }
    signal.throwIfAborted();
    failures = 0;
    delay = 2000;
    if (result.items.length) await apply(result.items);
    signal.throwIfAborted();
    if (result.missing_ids.length) {
      const missing = new Set(result.missing_ids);
      await submitMissing(pending().filter((id) => missing.has(id)));
      delay = 3000;
    }
  }
  return "done";
}
