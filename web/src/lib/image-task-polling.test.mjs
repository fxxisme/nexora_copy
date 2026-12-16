import assert from "node:assert/strict";
import { test } from "node:test";
import { setImmediate } from "node:timers/promises";
import { pollImageTasks } from "./image-task-polling.ts";

function fixture(t) {
  t.mock.timers.enable({ apis: ["setTimeout", "Date"] });
  const controller = new AbortController();
  const pending = new Set(["task"]);
  const submissions = [];
  const options = {
    signal: controller.signal,
    isNew: false,
    pending: () => [...pending],
    query: async () => ({ items: [], missing_ids: [] }),
    apply: async (tasks) => tasks.forEach(({ id }) => pending.delete(id)),
    submit: async (ids) => submissions.push(ids),
    markMissing: async (ids) => ids.forEach((id) => pending.delete(id)),
  };
  const tick = async (ms) => {
    await setImmediate();
    t.mock.timers.tick(ms);
    await setImmediate();
  };
  return { options, controller, pending, submissions, tick };
}

test("lost responses pause after six failures; reconnect queries without submitting", async (t) => {
  const { options, pending, submissions, tick } = fixture(t);
  let queries = 0;
  options.query = async () => { queries++; throw new Error("offline"); };
  const result = pollImageTasks(options);
  for (const delay of [4000, 8000, 16000, 30000, 30000]) await tick(delay);
  assert.equal(await result, "paused");
  assert.equal(queries, 6);
  assert.equal(pending.size, 1);
  options.query = async () => ({ items: [{ id: "task" }], missing_ids: [] });
  assert.equal(await pollImageTasks(options), "done");
  assert.deepEqual(submissions, []);
});

test("only explicitly missing IDs are resubmitted, at most three times", async (t) => {
  const { options, pending, submissions, tick } = fixture(t);
  pending.add("existing");
  options.query = async () => ({ items: [{ id: "existing" }], missing_ids: ["task", "unrelated"] });
  const result = pollImageTasks(options);
  for (let i = 0; i < 3; i++) await tick(3000);
  assert.equal(await result, "done");
  assert.deepEqual(submissions, [["task"], ["task"], ["task"]]);
  assert.equal(pending.size, 0);
});

test("unmount interrupts a pending timer and prevents another query", async (t) => {
  const { options, controller, submissions, tick } = fixture(t);
  let queries = 0;
  options.isNew = true;
  options.query = async () => { queries++; return { items: [], missing_ids: [] }; };
  const result = pollImageTasks(options);
  await setImmediate();
  controller.abort();
  await assert.rejects(result, { name: "AbortError" });
  await tick(30_000);
  assert.equal(queries, 0);
  assert.deepEqual(submissions, [["task"]]);
});

test("a late response after deletion cannot apply results or trigger a new submission", async (t) => {
  const { options, controller, pending, submissions } = fixture(t);
  const request = Promise.withResolvers();
  options.query = () => request.promise;
  const result = pollImageTasks(options);
  controller.abort();
  request.resolve({ items: [{ id: "task" }], missing_ids: ["task"] });
  await assert.rejects(result, { name: "AbortError" });
  assert.equal(pending.size, 1);
  assert.deepEqual(submissions, []);
});

test("a server reporting running indefinitely also pauses", async (t) => {
  const { options, pending, tick } = fixture(t);
  const result = pollImageTasks(options);
  await tick(30 * 60_000);
  assert.equal(await result, "paused");
  assert.equal(pending.size, 1);
});

test("deadline interrupts an in-flight upload without changing the task ID", async (t) => {
  const { options, pending, tick } = fixture(t);
  options.isNew = true;
  options.submit = (_, signal) => new Promise((_, reject) => {
    signal.addEventListener("abort", () => reject(signal.reason), { once: true });
  });
  const result = pollImageTasks(options);
  await tick(30 * 60_000);
  assert.equal(await result, "paused");
  assert.deepEqual([...pending], ["task"]);
});
