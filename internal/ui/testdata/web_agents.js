"use strict";
// Run the embedded projection against synthetic page snapshots, without a browser
// or pollers. The Playwright suite exercises the same rows in real viewports.
const assert = require("node:assert/strict");
const vm = require("node:vm");
const js = require("node:fs").readFileSync(0, "utf8");
class Node {
  addEventListener() {}
  append() {}
  getContext() {}
  setAttribute() {}
}
const dashboard = {
  Node, setInterval() {}, ResizeObserver: class {},
  document: { createElement: () => new Node(), getElementById: () => new Node(), addEventListener() {} },
};
vm.runInNewContext(js.slice(0, js.indexOf("  // ---- Input")) + `
  Object.assign(globalThis, { S, agentIndex, newAgentView, agentRows, hiddenLinks, depChains, rowRange, resizedTop });
})();`, dashboard);
const { S, agentIndex, newAgentView, agentRows, hiddenLinks, depChains, rowRange, resizedTop } = dashboard;
const ids = rows => Array.from(rows, row => row.id);
const created = "2026-01-01T00:00:00Z";
const agents = [
  { id: "lead", title: "Collector", executing: true },
  { id: "worker", parent: "lead", display_state: "failed", failed: true, attention: "failed", node: "builder", role: "audit" },
  { id: "reader", optional_ref: ["worker"], display_state: "queued" },
  { id: "sink", from: ["reader"], ref: ["worker"], display_state: "blocked" },
].map(a => ({ created, attempts: [], ...a }));
const groups = [
  { id: "track:CI", agents: [] },
  { id: "parent:lead", parent: "track:CI", agents: ["lead", "worker"] },
  { id: "state:queued", agents: ["reader"] },
  { id: "state:blocked", agents: ["sink"] },
];
const page = S.page = { agents, groups };
const view = newAgentView();
const rows = sel => agentRows(page, view, sel, false).rows;
assert.deepEqual(ids(rows("lead")), [":track:CI", ":parent:lead", "lead", "worker", ":state:queued", ":state:blocked"]);
view.reveal = false;
view.expanded.set("track:CI", false);
assert.deepEqual(ids(rows("lead")), [":track:CI", ":state:queued", ":state:blocked"]);

// Filters expose nested matches without changing the normal expansion state.
// Attention navigation temporarily includes one otherwise hidden agent.
view.query = "BuIlD";
view.state = "failed";
assert.deepEqual(ids(rows("lead")), [":track:CI", ":parent:lead", "worker"]);
view.reveal = true;
assert.deepEqual(ids(rows("sink")), [":track:CI", ":parent:lead", "worker", ":state:blocked", "sink"]);
assert.equal(view.bypass, "sink");
assert.equal(view.state, "failed");
assert.equal(view.query, "BuIlD");
view.reveal = false;
view.bypass = view.query = view.state = "";
assert.equal(rows("sink")[0].open, false);
view.grouped = false;
assert.deepEqual(ids(rows("lead")), ids(agents));
assert.deepEqual(ids(agentRows(page, view, "lead", true).rows), ["worker", "lead", "reader", "sink"]);
assert.deepEqual(ids(agents), ["lead", "worker", "reader", "sink"]);

// Mounted links and hidden neighbors account for each dependency exactly once.
const index = agentIndex(page);
assert.equal(index, agentIndex(page));
const outside = hiddenLinks(index, "worker", new Set(["sink", "worker"]));
assert.deepEqual([...outside.dependents], ["reader"]);
assert.deepEqual([...depChains("reader").up], ["reader", "worker"]);
assert.deepEqual([...depChains("reader").down], ["reader", "sink"]);
const next = { ...page, agents: agents.map(a => ({ ...a, optional_ref: [] })) };
assert.deepEqual([...agentIndex(next).consumers.get("worker")], ["sink"]);

// Include both partially visible rows and clamp overscan at either boundary,
// including a scroll below the final row into the hardware track.
for (const size of [41, 46, 64, 148]) {
  const count = 5000, height = 791;
  for (const top of [0, 1, size - 1, 12001, count * size - height, (count + 100) * size]) {
    const [first, end] = rowRange(top, height, size, count);
    assert.ok(0 <= first && first <= end && end <= count);
    assert.ok(end - first <= Math.ceil(height / size) + 13);
    assert.ok(first <= Math.floor(top / size));
    assert.ok(end >= Math.min(count, Math.ceil((top + height) / size)));
  }
}

// Direct members that follow a delegated team must keep their jump numbers.
const mixed = { agents, groups: [
  { id: "track:CI", agents: ["reader", "sink"] },
  { id: "parent:lead", parent: "track:CI", agents: ["lead", "worker"] },
] };
const result = agentRows(mixed, newAgentView(), "worker", false);
assert.deepEqual([...result.order], ids(agents));
assert.deepEqual(ids(result.rows), [":track:CI", ":parent:lead", ...ids(agents)]);
const viewport = { top: 10.5 * 64, size: 64, height: 640, rows: Array(2000) };
assert.equal(resizedTop(viewport, 148, 520), 10.5 * 148);
viewport.top = 2000 * 64 - 640;
assert.equal(resizedTop(viewport, 148, 520), 2000 * 148 - 520);
