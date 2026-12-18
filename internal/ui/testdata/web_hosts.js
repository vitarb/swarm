"use strict";
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const source = fs.readFileSync(path.join(__dirname, "../assets/hosts.js"), "utf8");

// Run the view in isolation without real timers, browser APIs or a server. Keep
// controls and literal children so tests can inspect and activate them.
function h(tag, props, ...children) {
  return {
    tag, ...props, children,
    append(...kids) { children.push(...kids); },
    replaceChildren(...kids) { children.splice(0, children.length, ...kids); },
    get firstElementChild() { return children[0]; },
  };
}
const words = n => Array.isArray(n) ? n.map(words).join(" ").replace(/\s+/g, " ")
  : n?.children ? words(n.children) : n == null || n === false ? "" : String(n);
const S = { view: "timeline", sel: "worker", hostOnly: true };
let repaint;
const view = {
  setTimeout: (fn, delay) => repaint = { fn, delay },
  clearTimeout: timer => { assert.equal(timer, repaint); repaint = null; },
  S, h, disconnected: new Set(), fill: (el, ...kids) => el.replaceChildren(...kids), dot: () => null,
  splitModelEffort: m => ({ name: m.model.split("/").at(-1) }),
  mib: n => n + " MiB", mibPairShort: (a, b) => a + "/" + b,
  fmtCores: String, pct: n => n * 100 + "%", T: Date.parse, when: String,
  openHosts: only => { S.hostOnly = only; S.view = "nodes"; },
  openAgent: (id, tab, target) => { view.opened = { id, tab, target }; },
  $: () => ({ querySelector: () => null }), renderRun: () => view.nodesView(),
};
vm.runInNewContext(source + `
  Object.assign(globalThis, { syncHosts, runNodes, clusterTotals, hostModel,
    requestLine, gpuLine, renderRunHosts, nodesView, hostKey, cursor: () => hostCursor });
`, view);

const worker = { id: "worker", node: "alpha", executing: true, harness: "pi", model: "work" };
const other = { id: "other", node: "beta", executing: false, checks: [{ node: "check", name: "test" }] };
S.page = { run: { id: "r", status: "open" }, agents: [other, worker] };
const alpha = {
  id: "alpha", state: "ready", attempts: 4, waiting: 1, info: { max_tasks: 4, cpu: 4, memory_mib: 4096 },
  reserved_cpu: 3, reserved_mib: 3000, host: {
    cpu_cores: 8, cpu_used_cores: 1, mem_used_mib: 4000, mem_total_mib: 8000,
    gpus: [{ index: 0, name: "card", utilization: 0, mem_used_mib: 120, mem_total_mib: 512 }],
  },
  inference: [
    { model: "pi/summary", summary: true, state: "ready", busy: 0, slots: 16 },
    { model: "pi/work", state: "ready", busy: 2, slots: 2, queued: 1 },
  ],
};
const check = { id: "check", state: "draining", attempts: 1, info: { max_tasks: 0, cpu: 16 },
  reserved_cpu: 9, host: { mem_used_mib: 500, mem_total_mib: 1000 } };
const beta = { id: "beta", state: "ready", info: { problems: ["unhealthy"] }, attempts: 2,
  host: { cpu_cores: 4, cpu_used_cores: 2 }, reserved_mib: 100 };
const offline = { ...alpha, id: "offline", state: "offline", attempts: 99 };
S.nodes = [offline, beta, alpha];
view.syncHosts(0);
const ids = () => Array.from(view.runNodes(), n => n.id);
assert.deepEqual(ids(), ["alpha", "check"]);
assert.equal(view.runNodes()[1].state, "awaiting reading");
assert.equal(view.clusterTotals(view.runNodes()).slots, "—");
S.nodes.push(check);
let totals = view.clusterTotals(S.nodes);
assert.equal(totals.online, 3);
assert.equal(totals.waiting, 1);
assert.equal(totals.slots, "6/7");
assert.equal(totals.cpuReporting, 2);
assert.equal(totals.cpuUsed, 3);
assert.equal(totals.cpuTotal, 12);
assert.equal(totals.cpuRsv, 12);
assert.equal(totals.memReporting, 2);
assert.equal(totals.memUsed, 4500);
assert.equal(totals.memTotal, 9000);
assert.equal(totals.memRsv, 3100);
assert.equal(view.clusterTotals([offline]).slots, "—");
assert.equal(view.clusterTotals([{ ...alpha, info: { max_tasks: 0 } }]).slots, "3/∞");
const updatingTotals = view.clusterTotals([{ ...alpha, updating: true, attempts: 1, waiting: 0, info: { max_tasks: 4, version: "old" } }]);
assert.equal(updatingTotals.updating, 1);
assert.equal(updatingTotals.ready, 0);
assert.equal(updatingTotals.freeSlots, 0);
assert.equal(updatingTotals.tone, "warn");
const outdatedNode = { ...alpha, id: "outdated", outdated: true, info: { ...alpha.info, os: "linux", arch: "arm64", version: "v1" } };
S.nodes = [outdatedNode];
S.hostOnly = false;
assert.match(words(view.nodesView()), /v1 \(outdated\)/);
S.nodes = [offline, beta, alpha, check];
S.hostOnly = true;

assert.equal(view.hostModel(alpha, true).model, "pi/work");
assert.equal(view.hostModel(alpha, false).model, "pi/summary");
assert.match(words(view.requestLine(view.hostModel(alpha, true))), /2\/2 requests · 1 queued/);
alpha.inference.push({ model: "alt/work", state: "loading" });
assert.equal(view.hostModel(alpha, true).state, "unknown");
worker.model = "alt/work";
assert.equal(view.hostModel(alpha, true).state, "loading");
worker.model = "pi/work";
assert.match(words(view.requestLine({ model: "pi/test", state: "ready", busy: -1, slots: 2 })), /\?\/2 requests/);
assert.match(view.requestLine({ model: "pi/off", state: "offline" }).class, /host-model-off/);
assert.match(words(view.gpuLine({ index: 1 })), /—.*VRAM —/);

const box = h("div");
view.renderRunHosts(box);
assert.match(words(box), /alpha.*CPU 13%.*RAM 50%.*GPU 0.*0%.*VRAM 120\/512 MiB.*2\/2 requests.*check/);
assert.doesNotMatch(words(box), /beta|summary/);
box.firstElementChild.onclick();
assert.equal(S.view, "nodes");
assert.equal(S.hostOnly, true);
assert.match(words(view.nodesView()), /1\/2 hosts reporting/);
assert.doesNotMatch(words(view.nodesView()), /beta/);
assert.equal(view.cursor(), "alpha");
assert.ok(view.hostKey("ArrowDown"));
assert.equal(view.cursor(), "check");
assert.ok(view.hostKey("Home"));
assert.equal(view.cursor(), "alpha");
S.hostOnly = false;
const fleetTree = view.nodesView();
assert.match(words(fleetTree), /beta/);
assert.match(words(fleetTree), /2\/3 hosts reporting/);
// "This run" entry in hostDetail is a clickable button opening that agent.
function findButtons(n, out = []) {
  if (!n || typeof n !== "object") return out;
  if (Array.isArray(n)) { for (const c of n) findButtons(c, out); return out; }
  if (n.tag === "button" && n.class === "link mono") out.push(n);
  if (Array.isArray(n.children)) for (const c of n.children) findButtons(c, out);
  return out;
}
const runButtons = findButtons(fleetTree);
assert.equal(runButtons.length, 1);
assert.equal(words(runButtons[0]), "worker");
runButtons[0].onclick();
assert.equal(view.opened.id, "worker");
S.nodesStale = true;
assert.doesNotMatch(words(view.nodesView()), /alpha|card|2\/2 requests/);
S.view = "timeline";
view.renderRunHosts(box);
assert.match(words(box), /Stale/);
assert.doesNotMatch(words(box), /alpha|card|2\/2 requests/);
S.nodesStale = false;

worker.executing = false;
view.syncHosts(10);
assert.equal(repaint.delay, 3000);
view.syncHosts(3009);
assert.equal(repaint.delay, 1);
assert.deepEqual(ids(), ["alpha", "check"]);
view.syncHosts(3010);
assert.equal(repaint, null);
assert.deepEqual(ids(), ["check"]);
worker.executing = true;
view.syncHosts(3020);
assert.deepEqual(ids(), ["alpha", "check"]);
// A lost watch must expire even if node polling still works, and
// a reconnect without a new event must restore active placements.
view.disconnected.add("run");
view.syncHosts(3021);
assert.deepEqual(ids(), ["alpha", "check"]);
view.syncHosts(6021);
assert.deepEqual(ids(), []);
view.disconnected.clear();
view.syncHosts(6022);
assert.deepEqual(ids(), ["alpha", "check"]);
worker.settled = other.settled = true;
view.syncHosts(6023);
view.renderRunHosts(box);
assert.equal(box.hidden, true);
assert.deepEqual(ids(), []);
worker.settled = other.settled = false;
view.syncHosts(6100);
S.page = { run: { id: "another", status: "open" }, agents: [{ id: "pending" }] };
view.syncHosts(6101);
assert.deepEqual(ids(), []);

// Aliased Pi agent resolves live request occupancy via resolved_model, and hostDetail
// surfaces non-zero priority and configured aliases cleanly.
const aliased = { id: "aliased", node: "alpha", executing: true, harness: "pi", model: "qwen4", resolved_model: "pi/work" };
S.page = { run: { id: "r2", status: "open" }, agents: [aliased] };
S.sel = "aliased";
assert.equal(view.hostModel(alpha, true).model, "pi/work");
const prioNode = {
  ...alpha,
  id: "prio",
  info: {
    ...alpha.info,
    os: "linux",
    arch: "amd64",
    priority: 10,
    harnesses: { pi: { installed: true, ready: true, aliases: { qwen4: "pi/work" } } },
  },
};
S.nodes = [prioNode];
S.hostOnly = false;
S.view = "nodes";
const prioText = words(view.nodesView());
assert.match(prioText, /priority 10/);
assert.match(prioText, /Aliases.*qwen4 → work/);
