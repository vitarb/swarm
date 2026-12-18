"use strict";
const assert = require("node:assert/strict");
const vm = require("node:vm");
const js = require("node:fs").readFileSync(0, "utf8");
const setup = js.slice(0, js.indexOf("  // ---- Input")) +
  "Object.assign(globalThis, { S, disconnected, syncInsights }); })();";

// Use the dashboard's real defaults and selection logic with a virtual clock.
class Node {
  classList = { contains: () => false };
  addEventListener() {}
  setAttribute() {}
  getContext() {}
  append() {}
}
function viewer() {
  let now = 0, timer;
  const posts = [], elements = {};
  const $ = id => elements[id] ??= new Node();
  const document = { getElementById: $, createElement: () => new Node(), addEventListener() {} };
  const ctx = {
    document, Node, AbortController, AbortSignal, ResizeObserver: class {}, setInterval() {},
    Date: { now: () => now },
    setTimeout(fn, delay) {
      assert.ok(!timer && delay > 0);
      return timer = { at: now + delay, fn };
    },
    clearTimeout(id) { if (timer === id) timer = undefined; },
    fetch(url, opts) {
      assert.equal(opts.method, "POST");
      assert.equal(opts.mode, "same-origin");
      assert.equal(opts.redirect, "error");
      assert.equal(opts.body, undefined);
      assert.equal(opts.signal.aborted, false);
      posts.push({ url, at: now, signal: opts.signal });
      return Promise.resolve();
    },
  };
  vm.runInNewContext(setup, ctx);
  const { S, syncInsights: sync } = ctx;
  assert.equal(S.insights, false);
  S.runId = "r1";
  S.nodes = [{ inference: [{ summary: true, supports_history: true }] }];
  S.page = { run: { id: "r1", status: "open", title: "Measure" }, summary_pending: 1,
    agents: [{ id: "a", title: "Measure" }, { id: "b", title: "Validate" }] };
  function tick(ms) {
    const end = now + ms;
    while (timer && timer.at <= end) {
      const { at, fn } = timer;
      timer = undefined;
      now = at;
      fn();
    }
    now = end;
  }
  sync();
  assert.ok(!timer);
  S.insights = true;
  sync();
  return { S, $, document, posts, sync, tick, disconnected: ctx.disconnected, idle: () => assert.ok(!timer) };
}

// Frequent updates must neither postpone the first request nor evade cooldown.
{
  const { S, posts, sync, tick, idle } = viewer();
  for (let i = 0; i < 30; i++) {
    tick(100);
    S.page.summary_pending++;
    sync();
  }
  tick(18500);
  assert.deepEqual(posts.map(p => [p.url, p.at]), [
    ["/v1/runs/r1/title", 500], ["/v1/runs/r1/summary", 1500], ["/v1/runs/r1/summary", 21500],
  ]);
  S.page.run.generated_title = { text: "Find peak load" };
  delete S.page.summary_pending;
  sync();
  idle();
}

// The first agent can supply an implicit goal without a useful model input.
for (const [goal, other, eligible] of [["a", "Validate", true], ["Measure", "Validate", false], ["a", "Measure", false]]) {
  const { S, posts, sync, tick, idle } = viewer();
  S.page.run.title = goal;
  S.page.agents = [{ id: "a", title: "a" }, { id: "b", title: "Measure" }, { id: "c", title: other }];
  delete S.page.summary_pending;
  sync();
  tick(90000);
  assert.deepEqual(posts.map(p => p.url), eligible ? ["/v1/runs/r1/title"] : []);
  idle();
}

// A worker may become available on settlement. Both hints get one final retry.
{
  const { S, posts, sync, tick, idle } = viewer();
  tick(2000);
  for (const a of S.page.agents) a.settled = true;
  sync();
  tick(90000);
  sync();
  assert.deepEqual(posts.map(p => p.at), [500, 1500, 2500, 3500, 23500, 33250]);
  idle();
}

for (const block of [
  ({ S }) => S.insights = false, ({ S }) => S.scrub = true, ({ S }) => S.view = "nodes",
  ({ S }) => S.filter = "repo", ({ S }) => S.missing = true, ({ S }) => S.page.run.status = "closed",
  ({ S }) => S.nodes = [], ({ S }) => S.nodes[0].inference[0].summary = false,
  ({ S }) => S.nodesStale = true, ({ disconnected }) => disconnected.add("run"),
  ({ document }) => document.hidden = true, ({ $ }) => $("app").classList.contains = () => true,
  ({ document }) => document.activeElement = { closest: sel => sel === "#rail" },
  ...["progress", "evidence", "display", "shortcuts", "fault"].map(key => ({ $ }) => $(key).open = true),
]) {
  const v = viewer();
  v.tick(400);
  block(v);
  v.sync();
  v.tick(90000);
  assert.deepEqual(v.posts, []);
  v.idle();
}

{
  const { S, posts, sync, tick, idle, document } = viewer();
  tick(400);
  S.runId = "r2"; // A pending callback must check selection even before repaint.
  tick(2000);
  assert.deepEqual(posts, []);
  document.activeElement = { closest: sel => sel === "#rail" || sel === ".card.on" };
  S.page.run.id = S.runId;
  S.filter = "measure"; // the operator opened a matching run from search
  sync();
  tick(500);
  assert.deepEqual(posts.map(p => p.url), ["/v1/runs/r2/title"]);
  S.insights = false;
  sync();
  assert.ok(posts[0].signal.aborted);
  idle();
}
{
  const { S, posts, sync, tick, idle } = viewer();
  S.page.run.title = "Lead's goal";
  S.nodes[0].inference[0].supports_history = false;
  sync();
  tick(90000);
  assert.deepEqual(posts, []);
  idle();
}
