"use strict";
const assert = require("node:assert/strict");
const vm = require("node:vm");
const js = require("node:fs").readFileSync(0, "utf8");

// Exercise the embedded disclosure, keyboard handling and source links without
// starting the pollers. The tree accepts text and nodes, never HTML.
class Node {
  constructor(tag) {
    this.tag = tag; this.children = []; this.dataset = {}; this.style = {};
    this.classList = new Set();
    this.classList.contains = value => this.classList.has(value);
    this.classList.remove = value => this.classList.delete(value);
    this.classList.toggle = (value, on) => (on ?? !this.classList.has(value)) ? this.classList.add(value) : this.classList.delete(value);
    this.clientHeight = 90; this.offsetHeight = 30;
  }
  set innerHTML(_) { assert.fail("unexpected HTML"); }
  set textContent(value) { this.children = [value]; }
  get textContent() { return this.children.map(n => n.textContent ?? n).join(""); }
  get tagName() { return this.tag.toUpperCase(); }
  get firstElementChild() { return this.children[0] || null; }
  get lastElementChild() { return this.children.at(-1) || null; }
  get lastChild() { return this.lastElementChild; }
  querySelector(sel) {
    if (sel === ".pill") return this.firstElementChild?.firstElementChild || null;
    return null;
  }
  getContext() {}
  focus() { document.activeElement = this; }
  scrollIntoView() { this.revealed = true; }
  closest(selector) { return selector.split(/, */).includes(this.tag) ? this : null; }
  showModal() { this.open = true; elements[this.id] = this; }
  close() { this.open = false; this.onclose?.(); }
  remove() { document.body.children = document.body.children.filter(c => c !== this); delete elements[this.id]; }
  contains(n) { return n === this || this.children.some(c => c instanceof Node && c.contains(n)); }
  addEventListener(type, fn) { this[type === "close" ? "onclose" : type] = fn; }
  setAttribute(name, value) { this[name] = value; }
  append(...nodes) { this.children.push(...nodes); }
  replaceChildren(...nodes) { this.children = nodes; }
}
const progress = new Node("details"), milestones = new Node("ol");
progress.append(new Node("summary"), milestones);
const elements = { progress, milestones, resume: new Node("button") };
elements.resume.hidden = true;
const document = {
  body: new Node("body"), createDocumentFragment: () => new Node("fragment"), addEventListener() {}, createElement: tag => new Node(tag),
  getElementById: id => elements[id] ??= new Node(id),
};
const history = { pushState(_state, _title, url) { this.url = url; } };
const dashboard = {
  document, Node, AbortController, ResizeObserver: class {}, setInterval() {},
  window: new Node("window"), URLSearchParams, location: { pathname: "/", search: "" }, history,
  HTMLElement: Node, Element: Node, HTMLInputElement: class {}, HTMLTextAreaElement: class {}, HTMLSelectElement: class {},
};
const setup = js.slice(0, js.indexOf('  document.documentElement.dataset.theme = store.get('));
vm.runInNewContext(setup + `
  renderAll = renderProgress;
  openAgent = (agent, tab, source) => { globalThis.opened = { agent, tab, source }; };
  fetchText = async (url, cap, signal) => {
    globalThis.request = { url, cap, signal };
    if (globalThis.defer) return new Promise(resolve => { globalThis.defer = false; globalThis.finish = resolve; });
    return { text: "stored " + url };
  };
  Object.assign(globalThis, { S, renderProgress, sourceButton, prose, logRow, diffView, updateMessages, runTitle, milestoneTag, citation, historyKey, returnToHistory, historyPreview, historyRefresh });
  Object.assign(globalThis, { openAction, pickTab, tabsFor, tabSource, loadTab });
})();`, dashboard);
const { S, renderProgress, sourceButton } = dashboard;
const toggle = open => { progress.open = open; progress.toggle({ target: progress }); };
function key(target, key, handled = true) {
  let consumed = false;
  dashboard.window.keydown({ target, key, preventDefault() { consumed = true; } });
  assert.equal(consumed, handled, key);
}
const summary = progress.firstElementChild;
S.runId = "r1";
S.runs = [{ id: S.runId, active: true }];
const result = "a".repeat(64), log = "b".repeat(64);
S.page = {
  agents: [{ id: "a", result, attempt: "a1", attempts: [{ id: "old" }, { id: "a1" }],
    patch: { sha: "e".repeat(64) }, checks: [{ name: "build", log }] }],
  messages: [{ id: "msg1", body: "Question" }],
};
renderProgress();
assert.equal(progress.hidden, true);
const t = "2026-12-16T10:00:00Z";
const source = { agent: "a", attempt: "a1", result };
const untrusted = "<img src=x onerror=alert(1)>";
S.page.history = [
  { kind: "check", seq: 9, t, text: "a passed build", sources: [{ agent: "a", check: "build", log }] },
  { kind: "insight", seq: 8, t, text: untrusted, sources: [source], model: "model", node: "n1" },
  { kind: "done", seq: 8, t, text: "a finished", sources: [source] },
];
renderProgress();
assert.equal(progress.hidden, false);
assert.equal(progress.open, false);
assert.match(summary.textContent, /✦ Insight/);
S.page.waits = [{ kind: "wait", text: "a needs input" }];
renderProgress();
assert.match(summary.textContent, /1 waiting.*a needs input/);
S.page.waits = [];
S.page.history[0].sources.push(source);
renderProgress();
assert.match(summary.textContent, /✦ Insight/); // Same result, now grouped with its own check.
S.page.history[0].sources[1] = { ...source, attempt: "a2" };
renderProgress();
assert.match(summary.textContent, /a passed build/); // A check grouped with a newer result wins.
S.page.history[0].sources.pop();
renderProgress();
toggle(true);
assert.equal(S.follow, false);
assert.equal(elements.resume.hidden, false);
assert.equal(history.url, "/?run=r1");
const [check, insight, done] = milestones.children;
assert.ok(insight.textContent.includes(untrusted));
assert.match(insight.textContent, /Generated by model on n1/);
assert.doesNotMatch(done.textContent, /✦|Generated/);
const button = insight.lastElementChild.firstElementChild;
S.order = ["a", "b"];
const initialRequest = dashboard.request;
renderProgress();
assert.equal(dashboard.request, initialRequest);
key(summary, "ArrowDown");
assert.equal(document.activeElement, insight);
assert.equal(initialRequest.signal.aborted, true);
key(milestones, "ArrowUp");
key(button, "j");
key(insight, "k");
assert.equal(document.activeElement, check);
key(milestones, "PageDown");
assert.equal(document.activeElement, done);
key(done, "PageUp");
assert.equal(document.activeElement, check);
key(summary, "Enter", false);
key(button, "Enter", false);
key(button, "Tab", false);
assert.equal(S.sel, "");

async function readSource(link, digest, retry) {
  dashboard.request = null;
  const reading = link.click();
  const dialog = document.body.lastElementChild;
  assert.equal(dashboard.request?.url, "/v1/artifacts/" + digest);
  assert.ok(dashboard.request.cap > 0);
  retry();
  renderProgress();
  await reading;
  assert.equal(dialog.open, true);
  assert.ok(dialog.textContent.includes("stored /v1/artifacts/" + digest));
  assert.equal(dashboard.opened, undefined);
  dialog.close();
}

async function verifyHistory() {
  await readSource(button, result, () => { S.page.agents[0].result = "c".repeat(64); });
  await readSource(check.lastElementChild.firstElementChild, log, () => { S.page.agents[0].checks[0].log = "d".repeat(64); });

  // The same agent can have two pending checks. Polling must not replace
  // the row a reader selected, even when the original event ages out.
  S.page.waits = ["build", "test"].map(check => ({ kind: "wait", text: check + " waiting", sources: [{ agent: "a", check }] }));
  S.page.history = [{ kind: "question", seq: 10, t, text: "Scope?" }];
  renderProgress();
  assert.equal(milestones.children[1], insight);
  assert.equal(insight.lastElementChild.firstElementChild, button);
  assert.match(summary.textContent, /update/i);
  assert.match(summary.textContent, /1 new/);
  key(insight, "Home");
  assert.equal(document.activeElement, milestones.firstElementChild);
  assert.match(milestones.textContent, /build waiting.*test waiting.*Scope\?/);
  toggle(false);
  assert.match(summary.textContent, /2 waiting.*build waiting/);
  toggle(true);
  assert.equal(milestones.children.length, 3);
  assert.match(milestones.textContent, /build waiting.*test waiting.*Scope\?/);

  for (const [tab, attrs, kind] of [
    ["log", { attempt: "old" }], ["checks", { check: "build" }],
    ["messages", { message_id: "msg1" }], ["diff", { result }, "applied"],
  ]) {
    const evidence = { agent: "a", ...attrs };
    sourceButton(evidence, kind).click();
    assert.equal(dashboard.opened.tab, tab);
    assert.equal(dashboard.opened.agent, "a");
    assert.equal(dashboard.opened.source, evidence);
  }
  const prevDrawer = dashboard.opened;
  for (const [s, kind] of [
    [{ attempt: "old" }, "applied"], [{ attempt: "gone" }, "lost"], [{ check: "build", attempt: "missing" }, "failed"],
  ]) {
    await sourceButton({ agent: "a", ...s }, kind).click();
    assert.equal(dashboard.opened, prevDrawer);
    assert.match(elements.evidence.textContent, /No output was recorded/);
    elements.evidence.close();
  }
  dashboard.request = null;
  await sourceButton({ agent: "a", result: "../../other" }).click();
  assert.equal(dashboard.request, null);
  document.body.lastElementChild.close();
  S.page.messages = [{ id: "m1", body: untrusted }];
  await sourceButton({ agent: "lead", message_id: "m1" }).click();
  assert.ok(document.body.lastElementChild.textContent.includes(untrusted));
  document.body.lastElementChild.close();

  // An old response must never win a source switch, even if abort raced
  // the transport. Opening and closing the evidence keeps the row in view.
  S.page.waits = [];
  S.page.history = [{ kind: "handoff", seq: 11, t, text: "a to b",
    sources: [source, { agent: "a", message_id: "m1" }, { agent: "a", attempt: "old" }] }];
  dashboard.defer = true;
  dashboard.historyRefresh.click();
  const original = dashboard.request;
  assert.equal(original.url, "/v1/artifacts/" + result);
  assert.ok(original.cap > 0 && original.cap < 256 * 1024);
  const row = milestones.firstElementChild;
  key(row, "ArrowRight");
  assert.equal(original.signal.aborted, true);
  dashboard.finish({ text: "stale result" });
  await new Promise(setImmediate);
  assert.equal(dashboard.historyPreview.textContent, untrusted);
  key(row, "ArrowRight");
  key(row, "Enter");
  assert.equal(dashboard.opened.tab, "log");
  assert.equal(dashboard.opened.source.attempt, "old");
  S.drawer = true;
  assert.equal(dashboard.historyKey({ key: "Escape", target: row }), false);
  S.drawer = false;
  assert.equal(dashboard.returnToHistory(), true);
  assert.equal(document.activeElement, row);
  key(row, "ArrowRight");
  const inlineRequest = dashboard.request;
  key(row, "Enter");
  assert.equal(elements.evidence.open, true);
  assert.equal(dashboard.request, inlineRequest);
  key(row, "Escape", false); // browser dismisses the topmost dialog
  elements.evidence.close();
  assert.equal(document.activeElement, row);
  key(row, "ArrowLeft");
  dashboard.defer = true;
  key(row, "ArrowRight");
  const activeRead = dashboard.request;
  dashboard.finish({ text: "short preview", cut: true });
  key(row, "Enter");
  await new Promise(setImmediate);
  assert.equal(dashboard.request.url, activeRead.url);
  assert.ok(dashboard.request.cap > activeRead.cap);
  assert.ok(elements.evidence.textContent.includes("stored " + activeRead.url));
  elements.evidence.close();
  assert.equal(dashboard.request.signal.aborted, true);
  key(row, "Escape");
  assert.equal(activeRead.signal.aborted, true);
  assert.equal(progress.open, false);
  assert.equal(document.activeElement, elements.main);
  key(summary, "h");
  assert.equal(progress.open, true);
  const beforeNodes = dashboard.request;
  S.view = "nodes";
  renderProgress();
  assert.equal(progress.hidden, true);
  assert.equal(beforeNodes.signal.aborted, true);
  S.view = "list";
  renderProgress();
  assert.equal(progress.open, true);
  elements.resume.click();
  assert.equal(S.follow, true);
  assert.equal(progress.open, false);
  toggle(true);
  S.runId = "r2";
  renderProgress();
  assert.equal(progress.open, false);
  assert.equal(milestones.children.length, 0);
}
async function verifyGate() {
  const gate = { id: "draft", attempts: [], ready_gate: true, gate_prompt: "5".repeat(64), spec_rev: 8,
    why: "Gate ready · rev 8 by lead:editor · Inspect `swarm inspect r2/draft prompt` then release with `swarm update r2/draft --release --expected-rev 8`" };
  S.page = { agents: [gate], attention: [{ agent: gate.id, kind: "gate", text: "edited by lead:editor · rev 8" }] };
  dashboard.openAction(S.page.attention[0]);
  assert.equal(dashboard.opened.tab, "gate");
  assert.equal(dashboard.pickTab(gate, dashboard.tabsFor(gate)), "gate");
  assert.notEqual(dashboard.tabSource(gate, "gate"), dashboard.tabSource({ ...gate, spec_rev: 9 }, "gate"));
  S.scrub = false;
  const panel = new Node("div"), ctl = new AbortController();
  await dashboard.loadTab("gate", gate, panel, ctl.signal);
  assert.match(panel.textContent, /lead:editor/);
  assert.match(panel.textContent, /--release --expected-rev 8/);
  assert.ok(panel.textContent.includes("stored /v1/artifacts/" + gate.gate_prompt));
  S.scrub = true;
  dashboard.request = null;
  const hidden = new Node("div");
  await dashboard.loadTab("gate", gate, hidden, ctl.signal);
  assert.equal(dashboard.request, null);
  assert.ok(!hidden.textContent.includes(gate.gate_prompt));
}
verifyHistory().then(verifyGate).catch(e => { console.error(e); process.exitCode = 1; });

S.scrub = true;
assert.equal(dashboard.prose("- Built\n  /home/alice/private/shell.go").textContent, "Built shell.go");
S.scrub = false;
const table = dashboard.prose("| Scope | Seconds |\n| --- | ---: |\n| **Fleet** | **159** |\n\nTail");
assert.equal(table.firstElementChild.firstElementChild.tag, "table");
assert.ok(table.textContent.includes("Fleet159Tail"));
const data = table.firstElementChild.firstElementChild.lastElementChild.firstElementChild;
assert.equal(data.lastElementChild.style.textAlign, "right");

// The same words keep their formatting across history, logs and the inbox.
// Literal commands, unmatched delimiters and agent-supplied HTML stay text.
{
  const quote = "> **Key** *finding* <em>raw</em>\n~~~go\nreturn 42\n~~~";
  const result = dashboard.logRow({ kind: "result", summary: quote }, 0);
  const rendered = result.lastElementChild.lastElementChild;
  assert.equal(rendered.firstElementChild.tag, "blockquote");
  assert.equal(rendered.firstElementChild.textContent, "Key finding <em>raw</em>");
  assert.equal(rendered.lastElementChild.firstElementChild.className, "keyword");
  assert.equal(rendered.lastElementChild.textContent, "return 42");
  const command = dashboard.logRow({ kind: "tool_start", summary: quote }, 0);
  assert.equal(command.lastElementChild.textContent, quote);
  assert.equal(dashboard.prose("**unfinished").textContent, "**unfinished");
  assert.equal(dashboard.prose("x * y * z").textContent, "x * y * z");
  const inbox = new Node("div"), page = S.page;
  S.page = {
    run: { status: "open" },
    agents: [{ id: "writer", state: "done" }, { id: "worker", state: "running" }],
    messages: [
      { id: "n1", from: "writer", to: "lead", kind: "note", body: quote },
      { id: "q1", from: "lead", to: "writer", kind: "question", body: "Ready?" },
      { id: "q2", from: "lead", to: "worker", kind: "question", body: "Status?" },
    ],
  };
  dashboard.updateMessages({ id: "writer" }, inbox);
  assert.equal(inbox.firstElementChild.lastElementChild.textContent, rendered.textContent);
  // Lead -> settled recipient question is no longer marked open.
  assert.equal(inbox.children[1].firstElementChild.firstElementChild.textContent, "unanswered");
  const workerInbox = new Node("div");
  dashboard.updateMessages({ id: "worker" }, workerInbox);
  assert.equal(workerInbox.firstElementChild.firstElementChild.firstElementChild.textContent, "open question");
  // Nested 4-backtick code fences stay intact and do not close on inner triple backticks.
  const nested = dashboard.prose("````md\n```go\nreturn 1\n```\n````\nAfter");
  assert.equal(nested.children.length, 2);
  assert.match(nested.firstElementChild.textContent, /```go/);
  assert.equal(nested.children[1].textContent, "After");
  // Timed-out failure milestone gets warn tone; start/lost/retry with attempt cite log.
  assert.match(dashboard.milestoneTag({ kind: "failed", text: "a timed out" }).className, /\bwarn\b/);
  assert.match(dashboard.milestoneTag({ kind: "finding", text: "a: found quirk" }).textContent, /Finding/);
  assert.match(dashboard.milestoneTag({ kind: "warning", text: "a: broke check" }).textContent, /Warning/);
  assert.match(dashboard.milestoneTag({ kind: "decision", text: "lead: freeze API" }).textContent, /Decision/);
  assert.equal(dashboard.citation({ agent: "a", attempt: "a1", result }, "start").tab, "log");
  assert.equal(dashboard.citation({ agent: "a", attempt: "a1", result }, "lost").tab, "log");
  S.page = page;
  const patch = dashboard.diffView("diff --git a/x b/x\n@@ -1 +1 @@\n-return 0\n+return 42");
  const changed = patch.firstElementChild.lastElementChild.lastElementChild;
  assert.equal(changed.className, "add");
  assert.equal(changed.textContent, "+return 42");
  assert.ok(changed.children.some(c => c.className === "keyword"));
}
assert.equal(dashboard.runTitle({ title: "Task", generated_title: { text: "Run purpose" } }), "✦ Run purpose");
assert.equal(dashboard.runTitle({ title: "Task" }), "Task");
