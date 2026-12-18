"use strict";
const assert = require("node:assert/strict");
const vm = require("node:vm");
const js = require("node:fs").readFileSync(0, "utf8");

// Load the actual views and JSONL reader, stopping before input and polling.
class Node {
  constructor() { this.children = []; this.style = {}; this.dataset = {}; this.classList = { toggle() {} }; }
  get textContent() { return this.children.map(c => c.textContent ?? c).join(""); }
  set textContent(text) { this.children = [text]; }
  get firstElementChild() { return this.children[0] || null; }
  get firstChild() { return this.children[0] || null; }
  get lastChild() { return this.children.at(-1) || null; }
  get nextElementSibling() { return this.parentNode.children[this.parentNode.children.indexOf(this) + 1] || null; }
  set innerHTML(_) { assert.fail("markup interpreted"); }
  setAttribute(name, value) { this[name] = value; }
  getContext() {}
  addEventListener() {}
  contains() { return false; }
  append(...nodes) { this.children.push(...nodes); }
  replaceChildren(...nodes) { this.children = nodes; }
  remove() { this.parentNode.children.splice(this.parentNode.children.indexOf(this), 1); this.parentNode = null; }
  insertBefore(node, next) {
    if (node.parentNode) node.remove();
    this.children.splice(next ? this.children.indexOf(next) : this.children.length, 0, node);
    node.parentNode = this;
  }
}
class Observer { observe() {} unobserve() {} disconnect() {} }
const document = { addEventListener() {}, removeEventListener() {}, getElementById: () => new Node(), createElement: () => new Node() };
const requests = [];
let stream;
const dashboard = {
  document, Node, TextDecoder, AbortController, AbortSignal, ResizeObserver: Observer, IntersectionObserver: Observer,
  getSelection: () => null, setInterval() {}, clearTimeout, setTimeout,
  async fetch(url) {
    const query = new URL(url, "http://localhost").searchParams;
    assert.equal(query.has("wait"), false);
    const offset = Number(query.get("offset"));
    requests.push(offset);
    const data = stream.subarray(offset);
    return { ok: true, headers: { get: () => stream.length }, arrayBuffer: async () => data };
  },
};
const setup = js.slice(0, js.indexOf("  // ---- Input"));
vm.runInNewContext(setup + `
  chooseAgent = id => { S.sel = id; };
  Object.assign(globalThis, { S, liveLayout, liveSource, liveCode, liveView, readLiveTail, readCheckTail, paintLiveTile, stepLive, toggleLiveFocus,
    newest, visibleRuns, runStatus, elapsed, spans, tokenText, tokenHint, cachedInputPct, renderBrief, prepare, displayText,
    fetchTailText, checkState, updateChecks, checkPolls,
    pumpLive, stopLive, usePanel: p => livePanel = p });
})();`, dashboard);
const { S, liveLayout, liveSource, liveCode, readLiveTail } = dashboard;
// The operator can rank and filter runs without moving Follow or losing
// selection. A missing usage report sorts after a measured zero.
{
  const active = { id: "work", status: "open", active: true, agent_count: 3 };
  const waiting = { id: "wait", status: "open", active: true, agent_count: 3, token_reported: true };
  const done = { id: "done", session: "Audit", status: "open", agent_count: 6,
    token_reported: true, tokens: 2000, token_partial: true };
  const old = { ...done, id: "old", status: "closed" };
  const list = [active, waiting, done, old];
  const ids = () => Array.from(dashboard.visibleRuns(), r => r.id);
  S.runs = list;
  S.runId = done.id;
  assert.equal(S.view, "live");
  assert.deepEqual(ids(), ["work", "wait", "done"]);
  S.sort = "tokens";
  assert.deepEqual(ids(), ["done", "wait", "work"]);
  assert.equal(dashboard.tokenText(waiting), "0");
  assert.equal(dashboard.tokenText(active), "—");
  assert.equal(dashboard.tokenText(done), "2.0k*");
  S.scope = "all";
  S.sort = "agents";
  assert.deepEqual(ids(), ["done", "old", "work", "wait"]);
  S.filter = "AUDIO";
  assert.deepEqual(ids(), []);
  S.filter = "audit";
  assert.deepEqual(ids(), ["done", "old"]);
  assert.equal(dashboard.newest(), active.id);
  assert.equal(S.runId, done.id);
  assert.equal(list[0], active);
  S.runs = [old, done];
  assert.equal(dashboard.newest(), done.id);
  S.scope = "open"; S.sort = "activity"; S.runs = null; S.runId = ""; S.filter = "";
}

{
  const started = "2026-06-08T12:00:00Z";
  const p = { run: { created: started }, agents: [
    { id: "wait", display_state: "waiting" },
    { id: "build", executing: true },
  ] };
  assert.equal(dashboard.runStatus(p)[1], "1 running");
  const startedAttempt = { id: "job", created: started, started };
  // An agent can ask the lead before the node reports it has paused.
  const asking = { attempts: [startedAttempt], display_state: "question" };
  const blocked = dashboard.spans(asking, Date.parse(started) + 5000).at(-1);
  assert.equal(blocked.cls, "waiting");
  assert.match(blocked.tip, /question/);
  p.agents[1] = { display_state: "checking" };
  assert.equal(dashboard.runStatus(p)[1], "checking");
  p.attention = [{ kind: "unapplied", agent: "other" }];
  assert.equal(dashboard.runStatus(p)[1], "checking");
  p.agents = [{ settled: true, attempts: [{ id: "a1", finished: "2026-06-08T12:00:47Z" }] }];
  assert.equal(dashboard.runStatus(p)[1], "Ready for review");
  assert.equal(dashboard.elapsed(p), "47s");
  // Active checks tick the run clock, and finished checks preserve final duration (no backwards jump).
  p.agents = [{ settled: false, state: "done", display_state: "checking", attempts: [{ id: "a1", finished: "2026-06-08T12:00:47Z" }],
    checks: [{ name: "test", state: "running", attempt: "ck1", started: "2026-06-08T12:00:50Z" }] }];
  S.skew = Date.parse("2026-06-08T12:01:20Z") - Date.now();
  assert.equal(dashboard.elapsed(p), "1m 20s");
  p.agents[0].settled = true;
  p.agents[0].checks[0].state = "done";
  p.agents[0].checks[0].finished = "2026-06-08T12:01:30Z";
  assert.equal(dashboard.elapsed(p), "1m 30s");
  S.skew = 0;
  // A lost attempt that later finished and won renders its outcome rather than staying lost.
  const lateWin = { attempts: [{ id: "a1", created: started, started, lost: true, lost_at: "2026-06-08T12:00:20Z", finished: "2026-06-08T12:00:40Z", outcome: "done" }] };
  assert.equal(dashboard.spans(lateWin, Date.parse(started) + 50000).at(-1).cls, "done");
  // Token hint exposes total processed tokens, breakdown, and cached input %.
  const piUsage = { tokens: 67739, token_reported: true, usage: { input_tokens: 9042, output_tokens: 5919, cache_read_tokens: 52778 } };
  assert.equal(dashboard.cachedInputPct(piUsage.usage), 85);
  assert.match(dashboard.tokenHint(piUsage), /67,739 total processed tokens/);
  assert.match(dashboard.tokenHint(piUsage), /85% cached input/);
  // Live check without finalized artifact log streams via outputStream.
  const checking = { id: "ck-agent", display_state: "checking", checks: [{ name: "test", state: "running", attempt: "ck1" }] };
  const ckSrc = liveSource(checking);
  assert.equal(ckSrc.tab, "checks");
  assert.equal(ckSrc.outputStream, "ck1");
  assert.equal(ckSrc.active, true);
  // renderBrief renders insights even without waits, plus waits and non-executing selection context.
  const briefBox = new Node();
  S.sel = "blocked-1";
  dashboard.renderBrief({
    run: { id: "r1", title: "Goal", created: started },
    agents: [
      { id: "run-1", title: "Build", executing: true, display_state: "running" },
      { id: "blocked-1", title: "Verify", executing: false, display_state: "blocked", why: "waiting on run-1" },
    ],
    waits: [],
    history: [{ kind: "insight", seq: 1, t: started, text: "Build is nearly done", model: "qwen4", node: "n1" }],
  }, briefBox);
  assert.equal(briefBox.hidden, false);
  assert.match(briefBox.textContent, /✦ Build is nearly done/);
  assert.match(briefBox.textContent, /blocked-1.*waiting on run-1.*Open →/);
  S.scrub = true;
  p.run.generated_title = { text: "Private goal" };
  p.history = [{ kind: "start", text: "on alpha.dev" }, { kind: "insight", text: "private" }];
  p.agents[0].attempts[0].node = "alpha.dev";
  p.run.members = [{ id: "reviewer", checkout: "peer:/srv/customer/data" }];
  p.agents[0].applied_in = [{ by: "lead:reviewer", checkout: "earlier-peer:/data/private/project" }];
  dashboard.prepare(p, "/ui/runs/one");
  assert.equal(p.run.members[0].checkout, undefined);
  assert.equal(p.agents[0].applied_in[0].checkout, undefined);
  assert.equal(p.agents[0].applied_in[0].by, "lead:reviewer");
  assert.equal(p.run.generated_title, undefined);
  assert.equal(p.history.length, 1);
  assert.equal(dashboard.displayText("on Alpha.dev, /home/user/private/main.go"), "on node-1, main.go");
  assert.equal(dashboard.displayText("on alphaXdev"), "on alphaXdev");
  const cards = [{ generated_title: { text: "secret" }, title: "Task" }];
  dashboard.prepare(cards, "/ui/runs");
  assert.equal(cards[0].generated_title, undefined);
  S.scrub = false;
}

const agents = Array.from({ length: 7 }, (_, i) => ({ id: "worker" + i, display_state: "running", executing: true, attempt: "a" + i }));
agents.splice(1, 0, { id: "waiting", executing: false, questions: [{ id: "m1", body: "ready?" }] });
const wide = liveLayout(agents, "worker0", 820, 690, false);
assert.equal(wide.visible.length, 6);
assert.ok(wide.visible.every(a => a.executing));
const panel = { layout: wide };
dashboard.usePanel(panel);
assert.ok(dashboard.stepLive(1));
assert.equal(S.sel, "worker6");
panel.layout = liveLayout(agents, S.sel, 820, 690, false);
assert.equal(panel.layout.visible.length, 1);
assert.ok(dashboard.stepLive(1));
assert.equal(S.sel, "worker0");
assert.equal(liveLayout(agents, "worker4", 320, 690, false).visible[0].id, "worker4");
assert.equal(liveLayout(agents, "worker3", 620, 520, false).visible.length, 4);
const done = { id: "done", result: "answer", settled: true };
assert.equal(liveLayout([agents[1], done], "done", 820, 690, false).visible[0], done);
assert.equal(liveSource(done).digest, "answer");
assert.equal(liveSource(agents[1]).question.id, "m1");
const checks = [{ name: "lint", state: "done" }, { name: "build", state: "failed", log: "error" }];
assert.equal(liveSource({ ...done, checks, display_state: "check_failed" }).digest, "error");
const raw = "const tag = '<img onerror=bad>'; // example";
assert.equal(liveCode("x.js", raw).textContent, "x.js" + raw);
S.scrub = true;
assert.equal(liveCode("/home/operator/x.js", "const p = '/work/private/file';").textContent, "x.jsconst p = 'file';");
S.scrub = false;

// Repeated watch updates preserve the tile, while a retry drops the stream.
dashboard.usePanel(null);
S.sel = agents[0].id;
const box = Object.assign(new Node(), { clientWidth: 820, clientHeight: 690 });
const page = { run: { id: "run" }, agents };
dashboard.liveView(page, box);
const grid = box.firstElementChild.children[1];
const tile = grid.children[1], feed = tile.feed;
assert.equal(grid.children.length, 6);
assert.equal(tile.number.textContent, "3"); // the waiting second agent still owns 2
dashboard.liveView(page, box);
assert.equal(grid.children[1], tile);
assert.equal(tile.feed, feed);
agents[2].attempt = "retry";
dashboard.liveView(page, box);
assert.notEqual(tile.feed, feed);
assert.equal(tile.feed.stream, "retry");
assert.ok(dashboard.toggleLiveFocus());
dashboard.liveView(page, box);
assert.equal(grid.children.length, 1);
dashboard.stopLive();
assert.equal(box.children.length, 0);
dashboard.liveView(page, box);
assert.equal(box.firstElementChild.children[1].children.length, 1);
dashboard.liveView({ ...page, run: { id: "other" } }, box);
assert.equal(box.firstElementChild.children[1].children.length, 6);
dashboard.stopLive();

// The host view narrows the same board to executing agents on one machine.
// Keep run-level numbers and tail positions as hardware samples arrive.
agents[0].node = "left";
agents[1].node = "right"; // waiting
agents[2].node = "right";
const hostPage = { ...page, run: { id: "multi" } };
dashboard.liveView(hostPage, box, "right");
const hostGrid = box.firstElementChild.children[1];
assert.equal(hostGrid.children.length, 1);
assert.equal(hostGrid.firstElementChild.number.textContent, "3");
const tail = hostGrid.firstElementChild.feed;
assert.equal(tail.stream, "retry");
dashboard.liveView(hostPage, box, "right");
assert.equal(hostGrid.firstElementChild.feed, tail);
dashboard.liveView(hostPage, box, "left");
assert.equal(hostGrid.firstElementChild.number.textContent, "1");
dashboard.liveView(hostPage, box, "absent");
assert.equal(box.hidden, true);
assert.equal(box.children.length, 0);

async function verifyTails() {
  // Seek over a large prefix and then split both JSON and a multibyte glyph.
  const record = JSON.stringify({ kind: "tool_start", summary: "writing", file: "demo.go", code: "界" }) + "\n";
  stream = Buffer.from("x".repeat(150000) + "\n" + record);
  const complete = stream;
  stream = complete.subarray(0, complete.indexOf("界") + 1);
  const f = { active: true, stream: "a1", events: [], tools: 0 };
  await readLiveTail(f);
  assert.ok(requests[1] >= stream.length - 65537);
  assert.equal(f.events.length, 0);
  const resume = stream.length;
  stream = complete;
  await readLiveTail(f);
  assert.equal(requests[2], resume);
  assert.equal(f.edit.code, "界");
  assert.equal(f.tools, 1);
  stream = Buffer.concat([stream, Buffer.from(record.repeat(40))]);
  await readLiveTail(f);
  assert.equal(f.tools, 41);
  assert.equal(f.events.length, 1);

  // paintLiveTile preserves the exact mounted .live-code node across log event updates (keeping scroll).
  const codeTile = {
    agent: { id: "w1", title: "Build", display_state: "running", executing: true },
    feed: { edit: { file: "main.go", code: "func main() {}" }, events: [{ time: "12:00:01", summary: "step 1" }], tools: 1, changed: true },
    titleEl: new Node(), state: new Node(), metrics: new Node(), model: new Node(), action: new Node(), body: new Node(),
  };
  dashboard.paintLiveTile(codeTile);
  const firstSnippet = codeTile.feed.mountedSnippet;
  assert.ok(firstSnippet);
  codeTile.feed.events.push({ time: "12:00:02", summary: "step 2" });
  codeTile.feed.changed = true;
  dashboard.paintLiveTile(codeTile);
  assert.equal(codeTile.feed.mountedSnippet, firstSnippet);
  assert.equal(codeTile.body.firstElementChild, firstSnippet);

  // readCheckTail streams live check output chunks by byte offset and scrubs
  // hostnames even when split across two streamed responses.
  stream = Buffer.from("=== RUN TestA\n");
  const cf = { active: true, outputStream: "ck1" };
  await dashboard.readCheckTail(cf);
  assert.equal(cf.output, "=== RUN TestA\n");
  stream = Buffer.from("=== RUN TestA\n--- PASS: TestA\n");
  await dashboard.readCheckTail(cf);
  assert.equal(cf.output, "=== RUN TestA\n--- PASS: TestA\n");

  S.scrub = true;
  dashboard.prepare([{ id: "secretbox" }], "/v1/nodes");
  stream = Buffer.from("host: secr");
  const sf = { active: true, outputStream: "ck2" };
  await dashboard.readCheckTail(sf);
  stream = Buffer.from("host: secretbox ok\n");
  await dashboard.readCheckTail(sf);
  assert.ok(!sf.output.includes("secretbox"), "split-chunk hostname leaked: " + sf.output);
  assert.match(sf.output, /node-\d+ ok/);
  S.scrub = false;

  // Terminal check state takes precedence over historical lost flag.
  assert.equal(dashboard.checkState({ state: "done", lost: true }), "done");
  assert.equal(dashboard.checkState({ state: "running", reconnecting: true }), "reconnecting");

  // fetchTailText reads suffix Range bytes and trims partial leading line.
  dashboard.fetch = async (url, options) => {
    assert.equal(options.headers.Range, "bytes=-32");
    return {
      ok: true, status: 206,
      headers: { get: k => k === "Content-Range" ? "bytes 100-131/132" : null },
      arrayBuffer: async () => Buffer.from("partial\nFAIL TestTailEnd\n"),
    };
  };
  const tailRes = await dashboard.fetchTailText("/v1/artifacts/abc", 32);
  assert.equal(tailRes.cut, true);
  assert.equal(tailRes.tail, true);
  assert.equal(tailRes.text, "FAIL TestTailEnd\n");

  // Expanding 6 concurrent running checks bounds in-flight polls to <= 2 (never saturates HTTP/1).
  let maxInFlight = 0, curInFlight = 0;
  const resolvers = [];
  dashboard.fetch = () => new Promise(resolve => {
    curInFlight++;
    if (curInFlight > maxInFlight) maxInFlight = curInFlight;
    resolvers.push(resolve);
  });
  const ckBox = new Node();
  const ckCtl = new AbortController();
  const sixChecks = Array.from({ length: 6 }, (_, i) => ({ name: "ck" + i, state: "running", attempt: "att" + i }));
  // Give mock nodes isConnected=true so pumpChecks keeps them active.
  const origCreate = document.createElement;
  document.createElement = () => Object.assign(new Node(), { isConnected: true });
  dashboard.updateChecks({ checks: sixChecks }, ckBox, ckCtl.signal);
  document.createElement = origCreate;
  assert.ok(maxInFlight <= 2 && maxInFlight > 0, `expected 1..2 bounded check polls, got ${maxInFlight}`);
  ckCtl.abort();
  for (const job of [...dashboard.checkPolls.jobs]) { job.ctl?.abort(); dashboard.checkPolls.jobs.delete(job); }
  dashboard.checkPolls.pending = 0;

  S.sel = done.id;
  dashboard.liveView({ run: page.run, agents: [{ ...done, display_state: "done" }] }, box);
  const preview = box.firstElementChild.children[1].firstElementChild;
  preview.isConnected = preview.inView = true;
  dashboard.fetch = async (url, options) => {
    assert.equal(url, "/v1/artifacts/answer");
    assert.match(options.headers.Range, /^bytes=0-\d+$/);
    return { ok: true, headers: { get: () => null }, arrayBuffer: async () => Buffer.from("## Report\n\n**All clear**") };
  };
  dashboard.pumpLive();
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(preview.body.firstElementChild.className, "prose");
  assert.equal(preview.body.textContent, "ReportAll clear");
  assert.ok(preview.feed.done);
  dashboard.stopLive();

  const children = wide.visible.map((a, i) => ({
    isConnected: true, inView: i !== 0, feed: { ...liveSource(a), next: 0, tools: 0, events: [] },
  }));
  const observer = { disconnect() {} };
  const pane = { pending: 0, grid: { children }, box: { replaceChildren() {} }, resize: observer, visibility: observer };
  dashboard.usePanel(pane);
  dashboard.fetch = (_url, opts) => new Promise((_, reject) => {
    opts.signal.addEventListener("abort", () => reject(opts.signal.reason));
  });
  dashboard.pumpLive();
  assert.equal(pane.pending, 2);
  assert.equal(children[0].feed.ctl, undefined);
  const signal = children[1].feed.ctl.signal;
  document.hidden = true;
  dashboard.pumpLive();
  assert.ok(signal.aborted);
  dashboard.stopLive();
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(pane.pending, 0);
  assert.equal(dashboard.stepLive(1), false);
}
verifyTails().catch(e => { console.error(e); process.exitCode = 1; });
