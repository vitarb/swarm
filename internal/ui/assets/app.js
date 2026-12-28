"use strict";
// Swarm watches one run, its visible log tails and the fleet. The only
// optional writes request display annotations, never changes to a run.
(() => {
  const $ = (id) => document.getElementById(id);
  const SVGNS = "http://www.w3.org/2000/svg";
  const KiB = 1024;
  const RESULT_CAP = 256 * KiB, DIFF_CAP = 512 * KiB, FILE_CAP = 128 * KiB, LOG_LINES = 3000;

  // ---- DOM helpers ----------------------------------------------------------

  function h(tag, props, ...kids) {
    const el = document.createElement(tag);
    for (const [k, v] of Object.entries(props || {})) {
      if (v == null || v === false) continue;
      if (k === "class") el.className = v;
      else if (k === "style") Object.assign(el.style, v);
      else if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
      else el.setAttribute(k, v === true ? "" : k === "title" || k === "aria-label" ? displayText(v) : v);
    }
    for (const c of kids.flat(Infinity)) {
      if (c != null && c !== false && c !== "") el.append(c instanceof Node ? c : displayText(c));
    }
    return el;
  }
  function sv(tag, attrs) {
    const el = document.createElementNS(SVGNS, tag);
    for (const [k, v] of Object.entries(attrs || {})) if (v != null) el.setAttribute(k, v);
    return el;
  }
  // fill and add skip empty children: DOM append would print "null".
  const kept = (kids) => kids.flat(Infinity).filter((c) => c != null && c !== false && c !== "").map(c => c instanceof Node ? c : displayText(c));
  const fill = (el, ...kids) => el.replaceChildren(...kept(kids));
  const add = (el, ...kids) => el.append(...kept(kids));
  const dot = (tone, extra) => h("span", { class: `dot ${tone || ""} ${extra || ""}` });

  // Update keyed siblings in order. Never detach an existing item just to
  // update it: a row may own keyboard focus or an open selector.
  function keyed(parent, items, create, update) {
    const old = new Map();
    for (const el of Array.from(parent.children)) {
      if (el.dataset.key) old.set(el.dataset.key, el);
      else el.remove();
    }
    let next = parent.firstElementChild;
    for (const [i, item] of items.entries()) {
      const el = old.get(item.id) || create(item);
      old.delete(item.id);
      if (el !== next) {
        if (el.isConnected && parent.moveBefore) parent.moveBefore(el, next);
        else {
          const focus = el.contains(document.activeElement) && document.activeElement;
          parent.insertBefore(el, next);
          if (focus) focus.focus({ preventScroll: true });
        }
      }
      if (!el.dataset.key) el.dataset.key = item.id;
      update(el, item, i);
      next = el.nextElementSibling;
    }
    for (const el of old.values()) el.remove();
  }
  function text(el, value) {
    value = displayText(value);
    if (el.textContent !== value) el.textContent = value;
  }

  // ---- Formatting -----------------------------------------------------------

  const T = (s) => (s ? Date.parse(s) : NaN);
  const now = () => Date.now() + S.skew;
  const abs = (t) => (isNaN(t) ? "" : new Date(t).toLocaleString());
  function dur(sec) {
    sec = Math.max(0, Math.floor(sec));
    if (sec < 60) return `${sec}s`;
    const m = Math.floor(sec / 60), s = sec % 60;
    if (m < 60) return `${m}m ${String(s).padStart(2, "0")}s`;
    const hr = Math.floor(m / 60);
    if (hr < 24) return `${hr}h ${String(m % 60).padStart(2, "0")}m`;
    return `${Math.floor(hr / 24)}d ${hr % 24}h`;
  }
  function ago(t) {
    if (isNaN(t)) return "";
    const s = (now() - t) / 1000;
    if (s < 10) return "just now";
    if (s < 60) return `${Math.round(s)}s ago`;
    if (s < 3600) return `${Math.round(s / 60)}m ago`;
    if (s < 86400) return `${Math.round(s / 3600)}h ago`;
    return `${Math.round(s / 86400)}d ago`;
  }
  const when = (t, cls) => h("span", { class: cls, title: abs(t) }, ago(t));
  function count(n) {
    if (n < 1000) return String(n);
    if (n < 999950) return (n / 1e3).toFixed(1) + "k";
    if (n < 999950000) return (n / 1e6).toFixed(1) + "M";
    return (n / 1e9).toFixed(1) + "B";
  }
  function usageBreakdown(u) {
    if (!u) return "";
    const parts = [];
    if (u.input_tokens) parts.push(`${u.input_tokens.toLocaleString()} uncached in`);
    const totalIn = (u.input_tokens || 0) + (u.cache_read_tokens || 0) + (u.cache_write_tokens || 0);
    if (u.cache_read_tokens) {
      const pct = totalIn > 0 ? Math.round((u.cache_read_tokens * 100) / totalIn) : 0;
      parts.push(`${u.cache_read_tokens.toLocaleString()} cache read (${pct}% cached input)`);
    }
    if (u.cache_write_tokens) parts.push(`${u.cache_write_tokens.toLocaleString()} cache write`);
    if (u.output_tokens) parts.push(`${u.output_tokens.toLocaleString()} out`);
    return parts.join(" · ");
  }
  function cachedInputPct(u) {
    if (!u || !u.cache_read_tokens) return null;
    const totalIn = (u.input_tokens || 0) + (u.cache_read_tokens || 0) + (u.cache_write_tokens || 0);
    return totalIn > 0 ? Math.round((u.cache_read_tokens * 100) / totalIn) : null;
  }
  const tokenText = a => a.token_reported || a.tokens ? count(a.tokens || 0) + (a.token_partial ? "*" : "") : "—";
  function tokenHint(a, run = false) {
    if (!a.token_reported && !a.tokens) return "Token usage was not reported";
    const what = run ? " across all agent attempts, including retries" : a.n ? " for attempt " + a.n : " for the deciding attempt";
    const detail = usageBreakdown(a.usage);
    return (a.tokens || 0).toLocaleString() + " total processed tokens" + what +
      (detail ? "\n" + detail : "") + (a.token_partial ? "\nPartial usage" : "");
  }
  const mib = (n) => (n >= 1024 ? `${(n / 1024).toFixed(1)} GiB` : `${Math.round(n)} MiB`);
  const mibShort = (n) => (n >= 10240 ? `${Math.round(n / 1024)}G` : n >= 1024 ? `${(n / 1024).toFixed(1).replace(/\.0$/, "")}G` : `${Math.round(n)}M`);
  function mibPairShort(u, t) {
    const a = mibShort(u), b = mibShort(t);
    return a.endsWith("G") && b.endsWith("G") ? `${a.slice(0, -1)}/${b}` : `${a}/${b}`;
  }
  const fmtCores = (n) => (Math.abs(n - Math.round(n)) < 0.05 ? String(Math.round(n)) : n.toFixed(1));
  const coresShort = (n) => (n >= 10 ? String(Math.round(n)) : n.toFixed(1).replace(/\.0$/, ""));
  function bytes(n) {
    if (n < KiB) return `${n} B`;
    if (n < KiB * KiB) return `${(n / KiB).toFixed(n < 10 * KiB ? 1 : 0)} KiB`;
    return mib(n / KiB / KiB);
  }
  const cpu = (s) => (s >= 3600 ? `${(s / 3600).toFixed(1)} h` : s >= 60 ? `${(s / 60).toFixed(1)} min` : `${s.toFixed(1)} s`);
  const stateWord = (s) => s.replace(/_/g, " ");
  function splitModelEffort(a) {
    const raw = (a.model || "").trim();
    const slash = raw.indexOf("/");
    const name = (slash >= 0 && slash < raw.length - 1 ? raw.slice(slash + 1) : raw) || "";
    const effort = (a.effort || "").trim();
    return { name, effort };
  }
  function shortModelEffort(a) {
    const { name, effort } = splitModelEffort(a);
    if (!name) return "";
    return effort ? `${name}:${effort}` : name;
  }

  // ---- Presentation of states (the states themselves come from the server) --

  const TONE = {
    running: "live", starting: "live", checking: "live", placed: "live",
    waiting: "wait", question: "wait", gate: "warn", held: "warn", queued: "warn", blocked: "warn", reconnecting: "warn",
    applied: "ok", review: "ok", done: "ok", failed: "bad", check_failed: "bad", lost: "bad",
    input_conflict: "bad", oom: "bad", timed_out: "warn",
  };
  const tone = a => a.accepted ? "ok" : (TONE[a.display_state] || "");
  const stateLabel = a => a.accepted ? `${stateWord(a.display_state || a.state)} (accepted)` : stateWord(a.display_state || a.state);
  function joinStateReason(state, reason) {
    if (!reason) return state || "";
    if (!state) return reason;
    const esc = state.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
    if (new RegExp(`^${esc}(?:[\\s:;,.]|$)`, "i").test(reason)) return reason;
    return `${state} · ${reason}`;
  }
  const ATTN = { fault: "bad", question: "ask", gate: "warn", failed: "bad", check: "bad", unapplied: "ok" };
  const ATTN_TAB = { question: "messages", gate: "gate", failed: "log", check: "checks", unapplied: "diff" };
  const ATTN_RANK = { fault: 0, question: 1, gate: 2, failed: 3, check: 4, unapplied: 5 };
  // ---- State ----------------------------------------------------------------

  const store = {
    get: (k, d) => { try { return localStorage.getItem("swarm-ui-" + k) || d; } catch { return d; } },
    set: (k, v) => { try { localStorage.setItem("swarm-ui-" + k, v); } catch { /* private mode */ } },
  };
  const S = {
    runs: null,                         // activity order from the server, independent of size sorting
    sort: store.get("order", "activity"),
    scrub: store.get("present", "") === "1",
    insights: store.get("insights", "") === "1",
    scope: store.get("scope", "open"),
    repoFilter: store.get("repo", ""),
    filter: "",
    runId: "",
    follow: true,                       // explicit selections are pinned until Follow
    page: null,                         // the selected run's payload
    missing: false,                     // the selected run no longer exists
    view: store.get("view", "live"),
    telemetry: store.get("telemetry", "auto"),
    tlWindow: "full",
    tlPaused: false,
    tlFrozenAt: 0,
    tlHwOpen: store.get("tl-hw", "1") !== "0",
    memberFilter: "",
    memberHover: "",
    hostOnly: false, nodesStale: false,
    sel: "", manualAgent: false,
    drawer: false,
    drawerWide: store.get("drawer-wide", "") === "1",
    tabPick: "", tabSticky: "", attempt: "", message: "", check: "",
    nodes: null,
    authExpired: false,
    skew: 0,                            // server clock minus ours
    order: [],                          // agent ids in the order the current view shows them
  };
  const runView = () => store.get("view", "live");
  function returnToRun() { if (S.view === "nodes") setView(runView()); }
  let axis = null;

  function agentById(id) { return S.page && agentIndex(S.page).byId.get(id); }
  function setURL(push = false, tab = S.tabPick) {
    const q = new URLSearchParams();
    if (!S.follow && S.runId) q.set("run", S.runId);
    if (S.drawer && S.sel) {
      q.set("agent", S.sel);
      if (tab) q.set("tab", tab);
      for (const k of ["attempt", "message", "check"]) if (S[k]) q.set(k, S[k]);
    }
    const url = location.pathname + (q.size ? "?" + q : "");
    if (url === location.pathname + location.search) return;
    if (push) history.pushState(null, "", url);
    else history.replaceState(null, "", url);
  }

  function restoreURL() {
    const q = new URLSearchParams(location.search);
    const run = q.get("run");
    S.view = runView();
    if (!run) { resumeFollow(); return; }
    S.follow = false;
    switchRun(run);
    S.sel = q.get("agent") || "";
    agentView.reveal = !!S.sel;
    S.manualAgent = !!S.sel;
    S.drawer = !!S.sel;
    for (const k of ["attempt", "message", "check"]) S[k] = q.get(k) || "";
    S.tabPick = q.get("tab") || (S.message ? "messages" : S.check ? "checks" : S.attempt ? "log" : "");
    S.tabSticky = "";
    jumpTarget = true;
    renderAll();
  }

  // ---- Network --------------------------------------------------------------

  function timedSignal(signal, ms) {
    const t = AbortSignal.timeout(ms);
    return signal ? AbortSignal.any([signal, t]) : t;
  }
  function markAuthExpired() {
    if (S.authExpired) return;
    S.authExpired = true;
    runCtl?.abort();
    stopLive();
    stopSpark();
    if (insightRun) {
      clearTimeout(insightRun.timer);
      insightRun.ctl.abort();
      insightRun = null;
    }
    for (const el of document.querySelectorAll(".conn")) {
      el.hidden = false;
      el.textContent = "Session expired · run swarm ui to reconnect";
    }
  }
  function checkAuth(status) {
    if (status === 401 || status === 403) {
      markAuthExpired();
      return true;
    }
    return false;
  }

  async function getJSON(url, signal, timeoutMs = 10000) {
    const r = await fetch(url, { signal: timedSignal(signal, timeoutMs), headers: { Accept: "application/json" } });
    if (!r.ok) {
      checkAuth(r.status);
      let msg = r.statusText;
      try { msg = (await r.json()).message || msg; } catch { /* not JSON */ }
      throw Object.assign(new Error(msg), { status: r.status });
    }
    return prepare(await r.json(), url);
  }
  // fetchText reads up to cap bytes of an artifact and says how big it is.
  async function fetchText(url, cap, signal) {
    const r = await fetch(url, { signal: timedSignal(signal, 15000), headers: { Range: `bytes=0-${cap - 1}` } });
    if (r.status === 416) return { text: "", binary: false, total: 0, cut: false }; // an empty artifact
    if (!r.ok) {
      checkAuth(r.status);
      throw Object.assign(new Error(r.statusText), { status: r.status });
    }
    const buf = new Uint8Array(await r.arrayBuffer());
    const range = r.headers.get("Content-Range");
    const total = range ? Number(range.split("/")[1]) : buf.length;
    return { text: displayText(new TextDecoder().decode(buf)), binary: buf.subarray(0, 8000).includes(0), total, cut: total > buf.length };
  }
  // fetchTailText reads the last cap bytes of an artifact (for check logs) so
  // large failures keep their trailing errors through completion.
  async function fetchTailText(url, cap, signal) {
    const r = await fetch(url, { signal: timedSignal(signal, 15000), headers: { Range: `bytes=-${cap}` } });
    if (r.status === 416) return { text: "", binary: false, total: 0, cut: false, tail: false };
    if (!r.ok) {
      checkAuth(r.status);
      throw Object.assign(new Error(r.statusText), { status: r.status });
    }
    const buf = new Uint8Array(await r.arrayBuffer());
    const range = r.headers.get("Content-Range");
    let total = buf.length, cut = false;
    if (r.status === 206 && range) {
      const m = /^bytes (\d+)-(\d+)\/(\d+)$/.exec(range.trim());
      if (m) { total = Number(m[3]); cut = Number(m[1]) > 0; }
    } else if (buf.length > cap) {
      total = buf.length;
      cut = true;
    }
    const slice = buf.length > cap ? buf.subarray(buf.length - cap) : buf;
    let decoded = new TextDecoder().decode(slice);
    if (cut) {
      const nl = decoded.indexOf("\n");
      if (nl >= 0 && nl + 1 < decoded.length) decoded = decoded.slice(nl + 1);
    }
    return { text: displayText(decoded), binary: slice.subarray(0, 8000).includes(0), total, cut, tail: cut };
  }
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const backoff = (n) => Math.min(15000, 1000 * 2 ** Math.min(n - 1, 4));
  function whenVisible() {
    if (!document.hidden) return Promise.resolve();
    return new Promise((r) => {
      const f = () => { if (!document.hidden) { document.removeEventListener("visibilitychange", f); r(); } };
      document.addEventListener("visibilitychange", f);
    });
  }
  const disconnected = new Set();
  function setConn(feed, ok) {
    if (S.authExpired) return;
    if (disconnected.has(feed) === !ok) return;
    if (ok) disconnected.delete(feed);
    else disconnected.add(feed);
    if (feed === "run") schedule(renderRun);
    for (const el of document.querySelectorAll(".conn")) {
      el.hidden = !disconnected.size;
      el.textContent = [...disconnected].join(", ") + " disconnected · retrying";
    }
  }

  async function railLoop() {
    let fails = 0;
    for (;;) {
      if (S.authExpired) return;
      await whenVisible();
      if (S.authExpired) return;
      try {
        S.runs = await getJSON("/ui/runs", null, 10000);
      } catch (e) {
        if (S.authExpired || checkAuth(e?.status)) return;
        setConn("runs", false);
        await sleep(backoff(++fails));
        continue;
      }
      fails = 0;
      setConn("runs", true);
      const pick = newest();
      // A native disclosure opens just before its toggle event pins the run.
      if (S.follow && S.view !== "nodes" && !$("progress").open && pick !== S.runId) selectRun(pick, false);
      else schedule(S.runId ? renderRail : renderAll);
      await sleep(4000);
    }
  }

  // The server gives executing work priority over checks, waits and queues.
  // Hold a just-finished run until new work starts, as in swarm top.
  const newest = () => (S.runs?.find(r => r.active) || S.runs?.find(r => r.id === S.runId) || S.runs?.[0])?.id || "";
  let runCtl = null;
  function switchRun(id) {
    if (id === S.runId && !S.missing) return;
    $("evidence")?.close();
    runCtl?.abort();
    setConn("run", true);
    S.runId = id;
    agentView = newAgentView();
    S.lastFault = false;
    S.page = null;
    S.missing = false;
    S.order = [];
    S.tlWindow = "full";
    S.tlPaused = false;
    S.tlFrozenAt = 0;
    S.memberFilter = "";
    S.memberHover = "";
    if (id) runLoop(id);
  }
  function selectRun(id, byUser) {
    if (byUser) {
      $("progress").open = false;
      $("app").classList.remove("rail-on");
      $("main").focus({ preventScroll: true });
      S.follow = false;
      if (S.view === "nodes") S.view = runView();
    }
    switchRun(id);
    S.sel = "";
    S.manualAgent = false;
    S.drawer = false;
    setURL(byUser);
    renderAll();
  }
  function resumeFollow(byUser = false) {
    $("progress").open = false;
    if (S.view === "nodes") S.view = runView();
    $("app").classList.remove("rail-on");
    if (byUser) $("main").focus({ preventScroll: true });
    S.follow = true;
    selectRun(newest(), false);
  }

  async function runLoop(id) {
    const ctl = (runCtl = new AbortController());
    let after = 0, fails = 0;
    while (!ctl.signal.aborted && !S.authExpired) {
      await whenVisible();
      if (ctl.signal.aborted || S.authExpired) return;
      const t0 = Date.now();
      let p;
      try {
        p = await getJSON(`/ui/runs/${encodeURIComponent(id)}?after=${after}&wait=25`, ctl.signal, 35000);
      } catch (e) {
        if (ctl.signal.aborted || S.authExpired || checkAuth(e?.status)) return;
        if (e.status === 404) { setConn("run", true); S.missing = true; S.page = null; schedule(renderRun); return; }
        setConn("run", false);
        await sleep(backoff(++fails));
        continue;
      }
      if (ctl.signal.aborted || S.authExpired) return;
      fails = 0;
      setConn("run", true);
      S.skew = Date.parse(p.now) - Date.now();
      if (!S.page) schedule(renderRail);
      const changed = !S.page || p.version !== after;
      after = p.version;
      // A focused tile follows the next worker when this one stops. Keep
      // deliberate selections of blocked rows and open drawers untouched.
      if (!p.groups && S.view === "live" && !S.drawer && S.manualAgent && agentById(S.sel)?.executing &&
          !p.agents.some(a => a.id === S.sel && a.executing)) S.manualAgent = false;
      S.page = p;
      if (changed) {
        schedule(renderRun);
        schedule(renderRail);
      } else if (Date.now() - t0 < 1000) await sleep(500);
    }
  }

  let nodesBusy = false;
  async function refreshNodes() {
    if (nodesBusy || S.authExpired) return true;
    nodesBusy = true;
    let ok = false;
    try {
      S.nodes = await getJSON("/v1/nodes", null, 10000);
      S.nodesStale = false;
      recordClientNodeSamples(S.nodes);
      setConn("nodes", true);
      syncInsights();
      ok = true;
    } catch (e) {
      if (!S.authExpired && !checkAuth(e?.status)) {
        S.nodesStale = true;
        setConn("nodes", false);
      }
    }
    finally {
      nodesBusy = false;
      schedule(renderClusterBox);
      schedule(renderTelemetryRail);
      if (S.view === "nodes") schedule(renderRun);
      else if (S.view === "timeline" && $("tlHw")) renderTimelineHardware($("tlHw"));
      else if ($("runHosts")) renderRunHosts($("runHosts"));
    }
    return ok;
  }
  async function nodesLoop() {
    let fails = 0;
    for (;;) {
      if (S.authExpired) return;
      await whenVisible();
      if (S.authExpired) return;
      const ok = await refreshNodes();
      if (S.authExpired) return;
      if (ok) {
        fails = 0;
        await sleep(5000);
      } else {
        await sleep(backoff(++fails));
      }
    }
  }

  // ---- Painting without losing a selection ----------------------------------

  const dirty = new Set();
  const painters = {};
  let selectedText = null;
  function paint(name, el, fn) {
    painters[name] = fn;
    if (selectedText && el.contains(selectedText)) { dirty.add(name); return; }
    fn();
  }
  document.addEventListener("selectionchange", () => {
    const s = getSelection();
    selectedText = s && !s.isCollapsed ? s.anchorNode : null;
    if (!dirty.size || selectedText) return;
    const names = [...dirty];
    dirty.clear();
    for (const n of names) painters[n]();
  });

  const pending = new Set();
  function schedule(render) {
    if (!pending.size) requestAnimationFrame(() => {
      const work = [...pending];
      pending.clear();
      for (const fn of work) fn();
    });
    pending.add(render);
  }

  function renderAll() {
    renderRail();
    renderClusterBox();
    renderRun();
  }

  function renderRun() {
    syncHosts();
    if (S.view === "nodes" && S.hostOnly && !runNodes().length) {
      returnToRun();
      return;
    }
    if (S.page && (!S.manualAgent || !agentById(S.sel))) {
      S.sel = S.page.default_agent || "";
      S.manualAgent = false;
    }
    syncInsights();
    $("resume").hidden = S.follow || S.view === "nodes";
    paint("head", $("head"), renderHead);
    paint("attn", $("attn"), renderAttn);
    paint("membersStrip", $("membersStrip"), renderMembers);
    paint("runMessages", $("runMessages"), renderRunMessages);
    paint("progress", $("progress"), renderProgress);
    paint("body", $("body"), renderBody);
    renderTelemetryRail();
    renderDrawer();
    renderKeys();
  }

  function openAction(it) {
    if (it.agent && agentById(it.agent)) openAgent(it.agent, ATTN_TAB[it.kind], it);
    else if (it.kind === "fault") {
      S.lastFault = true;
      text($("faultText"), S.page.run.fault);
      $("fault").showModal();
    }
  }
  function nextAction() {
    const items = S.page?.attention;
    if (!items?.length) return;
    const i = S.lastFault ? items.findIndex(it => it.kind === "fault") : S.drawer ? items.findIndex(it => it.agent === S.sel && ATTN_TAB[it.kind] === S.tabPick &&
      (it.message_id || "") === S.message && (it.check || "") === S.check) : -1;
    openAction(items[(i + 1) % items.length]);
  }

  function renderAttn() {
    const el = $("attn");
    if ($("fault").open && $("faultText").textContent !== displayText(S.page?.run.fault)) $("fault").close();
    const items = (S.page && S.page.attention) || [];
    const shown = S.page?.groups ? items.slice(0, window.innerWidth < 600 ? 1 : 3) : items;
    const sig = JSON.stringify([S.runId, S.view, items.length, shown]);
    if (el.signature === sig) return;
    el.signature = sig;
    el.hidden = S.view === "nodes" || !items.length;
    if (el.hidden) { el.replaceChildren(); return; }
    el.replaceChildren(h("span", { class: "eyebrow" }, "Needs you"), ...shown.map((it) => {
      const a = it.agent && agentById(it.agent);
      let text = it.text;
      if (it.kind === "unapplied" && a?.patch) text = `Review  +${a.patch.insertions} −${a.patch.deletions}`;
      if (it.kind === "question") text = `asks: ${text}`;
      return h("button", {
        type: "button", class: `attn-chip ${ATTN[it.kind] || "warn"}`, title: it.text,
        onclick: () => openAction(it),
      }, it.agent ? h("span", { class: "mono" }, it.agent) : h("span", { class: "mono" }, "run fault"), h("span", { class: "ell" }, text));
    }));
    if (shown.length < items.length) el.append(h("button", {
      type: "button", class: "btn", title: "Show all agents needing attention",
      onclick: () => {
        $("agentSearch").value = "";
        $("agentState").value = "attention";
        applyAgentFilters();
      },
    }, "+" + (items.length - shown.length)));
  }

  function formatRecipient(m) {
    const to = m.to || "";
    const rcpts = m.recipients || [];
    if ((to === "peers" || to === "leads" || to === "children") && rcpts.length) {
      return `${to} (${rcpts.join(", ")})`;
    }
    return to || rcpts.join(", ");
  }

  function isLeadActor(actor) {
    return actor === "lead" || (typeof actor === "string" && actor.startsWith("lead:"));
  }

  function leadMessagesOf(p) {
    return (p?.messages || []).filter((m) =>
      isLeadActor(m.from) && (m.to === "leads" || isLeadActor(m.to))
    );
  }

  // Replacing the chip under the pointer loses keyboard focus and can
  // trigger another mouseenter just after Escape clears the filter.
  function setMemberFilter(id) {
    S.memberFilter = id;
    S.memberHover = "";
    $("membersStrip").querySelector(".member-clear").hidden = !id;
    applyMemberFocus();
  }

  function renderMembers() {
    const el = $("membersStrip");
    if (!el) return;
    const ms = S.view === "nodes" ? [] : (S.page?.run?.members || []);
    const show = ms.length > 1 || ms.some((m) => m.focus || (m.scope && m.scope.length));
    const owners = show ? ownerMap(S.page) : new Map();
    const multi = show && multiLead(S.page);
    if (!multi || !owners.has(S.memberFilter)) S.memberFilter = "";
    const counts = ms.map(m => owners.get(m.id)?.count || 0);
    const sig = JSON.stringify([S.runId, S.view, show ? ms : [], counts, multi]);
    if (el.signature === sig) { applyMemberFocus(); return; }
    el.signature = sig;
    S.memberHover = "";
    el.hidden = !show;
    if (!show) { el.replaceChildren(); return; }
    fill(el,
      h("span", { class: "eyebrow" }, "Participants"),
      ms.map((m) => {
        const status = m.status || "active";
        const roleLabel = m.primary ? (status === "planning" ? "Lead · Planning" : "Lead")
          : status === "planning" ? "Planning" : "Peer";
        const own = owners.get(m.id);
        const cls = "member-chip" + (m.primary ? " primary" : status === "planning" ? " planning" : "") + (m.stale ? " stale" : "");
        const tipParts = [`${m.id} — ${roleLabel}`, `Status: ${status}`];
        if (own?.count) tipParts.push(`Orchestrating: ${own.count} ${own.count === 1 ? "agent" : "agents"}`);
        if (m.focus) tipParts.push(`Focus: ${m.focus}`);
        if (m.scope?.length) tipParts.push(`Scope: ${m.scope.join(", ")}`);
        if (m.checkout) tipParts.push(`Checkout: ${m.checkout}`);
        if (m.stale) tipParts.push("Stale (>15m idle)");
        if (multi) tipParts.push("Hover to highlight · click to filter");
        const style = own ? { "--owner-col": own.color } : null;
        const kids = [
          multi && own ? h("span", { class: "owner-dot", style: { background: own.color }, "aria-hidden": "true" }) : null,
          h("span", { class: "mono" }, m.id),
          h("span", { class: "member-role" }, roleLabel),
          multi && own?.count ? h("span", { class: "member-count", title: `${own.count} ${own.count === 1 ? "agent" : "agents"}` }, String(own.count)) : null,
          m.focus ? h("span", { class: "member-focus ell" }, displayText(m.focus)) : null,
          m.stale ? h("span", { class: "member-stale" }, "stale") : null,
        ];
        if (!multi) {
          return h("span", { class: cls, style, title: displayText(tipParts.join("\n")) }, kids);
        }
        return h("button", {
          type: "button",
          class: cls,
          style,
          "data-member": m.id,
          title: displayText(tipParts.join("\n")),
          onmouseenter: () => { S.memberHover = m.id; applyMemberFocus(); },
          onmouseleave: () => { if (S.memberHover === m.id) { S.memberHover = ""; applyMemberFocus(); } },
          onclick: () => setMemberFilter(S.memberFilter === m.id ? "" : m.id),
        }, kids);
      }),
      multi ? h("button", {
        type: "button",
        class: "link member-clear",
        hidden: !S.memberFilter,
        onclick: () => setMemberFilter(""),
      }, "Show all") : null
    );
    applyMemberFocus();
  }

  function renderRunMessages() {
    const el = $("runMessages");
    if (!el) return;
    const msgs = S.view === "nodes" ? [] : leadMessagesOf(S.page);
    const sig = JSON.stringify([S.runId, S.view, msgs.map((m) => m.id)]);
    if (el.signature === sig) return;
    el.signature = sig;
    el.hidden = !msgs.length;
    const body = $("runMessagesBody");
    if (!msgs.length) { body.replaceChildren(); return; }
    const last = msgs[msgs.length - 1];
    const sum = el.querySelector("summary");
    fill(sum,
      h("span", { class: "eyebrow" }, "Lead messages"),
      h("span", { class: "pill" }, String(msgs.length)),
      h("span", { class: "ell grow muted" }, `${last.from} → ${formatRecipient(last)}: ${(last.body || "").split("\n")[0]}`));
    body.replaceChildren(...msgs.map((m) =>
      h("div", { class: "msg", "data-message": m.id },
        h("div", { class: "msg-head" },
          h("span", { class: "pill" }, m.kind),
          h("span", { class: "who" }, m.from), "→", h("span", { class: "who" }, formatRecipient(m)),
          when(T(m.time))),
        prose(m.body || ""))));
  }

  function appliedTitle(a) {
    if (a.applied_in?.length) {
      return a.applied_in.map((r) => `Applied${r.by ? " by " + r.by : ""}${r.checkout ? " in " + r.checkout : ""}`).join("\n");
    }
    return "its patch is in the Lead's checkout";
  }

  function appliedText(a) {
    return a.applied_in?.length > 1 ? `applied ×${a.applied_in.length}` : "applied";
  }

  // ---- Main body ------------------------------------------------------------

  function renderBody() {
    const body = $("body");
    const live = S.view === "live" && S.page?.agents.length;
    const dense = !!S.page?.groups && S.view !== "nodes";
    body.classList.toggle("dense", dense);
    $("agentTools").hidden = !S.page || S.view === "nodes" || (!dense && !agentView.showSearch);
    if (!dense && viewport) { viewportSize.disconnect(); viewport = null; }
    body.classList.toggle("workspace", !!live);
    if (!S.page || S.view === "nodes" || S.view === "list") { axis = null; rulerSize.disconnect(); }
    S.order = [];
    if (S.view === "nodes") return renderNodes(body);
    if (!live) stopLive();
    if (!S.runId && S.runs && !S.runs.length) {
      body.replaceChildren(h("div", { class: "empty" },
        h("h2", null, "No runs yet"),
        h("p", null, "Start an agent from a repository with ", h("code", null, 'swarm spawn "task"'), ","),
        h("p", null, "or from a Lead session with the ", h("code", null, "spawn_agent"), " tool.")));
      return;
    }
    if (S.missing) { body.replaceChildren(h("div", { class: "empty" }, h("p", null, "This run no longer exists; it was pruned."))); return; }
    const p = S.page;
    if (!p) { body.replaceChildren(h("div", { class: "empty" }, h("p", { class: "muted" }, S.runs ? "Loading the run…" : "Connecting…"))); return; }
    if (!p.agents.length) { body.replaceChildren(h("div", { class: "empty" }, h("p", null, "No agents in this run yet."))); return; }
    const mode = live ? "live" : S.view === "list" ? "list" : "timeline";
    const model = agentRows(p, agentView, S.sel, mode === "list");
    S.order = model.order;
    updateAgentTools(p, model);
    const view = p.run.id + ":" + mode;
    if (body.dataset.view !== view || !body.querySelector(".stage, table")) {
      rulerSize.disconnect();
      body.replaceChildren();
      body.dataset.view = view;
      body.scrollTop = 0;
      if (S.manualAgent && S.order.includes(S.sel)) agentView.reveal = true;
      if (live) {
        body.append(h("aside", { class: "run-context", "aria-label": "Run overview" },
          h("section", { id: "miniTimeline", "aria-label": "Agent timeline" }),
          h("section", { id: "runBrief", "aria-label": "Run progress" }),
          h("div", { id: "runHosts" })), h("section", { id: "livePane", "aria-label": "Agent workspace" }));
      }
    }
    if (live) {
      timelineView(p, $("miniTimeline"), model);
      renderBrief(p, $("runBrief"));
      renderRunHosts($("runHosts"));
      liveView(p, $("livePane"), "", model.agents);
    } else if (mode === "list") listView(p, body, model);
    else timelineView(p, body, model);
    markSel();
  }

  function chooseAgent(id) {
    if (!agentById(id)) return;
    S.sel = id;
    S.manualAgent = true;
    S.follow = false;
    setURL();
    if (S.view === "nodes" || S.drawer) {
      agentView.reveal = true;
      renderRun();
      return;
    }
    $("resume").hidden = false;
    // Paging through an unchanged run only affects its selection and tiles.
    // A jump into a closed group or outside the filter needs new rows.
    if (S.view === "live" && livePanel?.page === S.page && !agentView.bypass && seekAgent(id)) {
      renderLive();
      renderBrief(S.page, $("runBrief"));
      markSel();
    } else {
      agentView.reveal = true;
      renderBody();
    }
    renderKeys();
  }

  function openHosts(only) {
    S.hostOnly = only && runNodes().length > 0;
    if (S.view !== "nodes") {
      S.restoreDrawer = S.drawer;
      S.drawer = false;
    }
    S.view = "nodes";
    $("app").classList.remove("rail-on");
    $("main").focus({ preventScroll: true });
    renderAll();
    refreshNodes();
  }

  function setView(v) {
    if (v === "nodes") {
      if (S.view === "nodes" && S.runId) returnToRun();
      else openHosts(true);
      return;
    }
    if (S.view === "nodes") S.drawer = !!S.restoreDrawer;
    S.view = v;
    $("app").classList.remove("rail-on");
    $("main").focus({ preventScroll: true });
    store.set("view", v);
    renderAll();
  }

  // ---- Time axis ------------------------------------------------------------

  // spans lists what an agent's row draws: a dotted line while it waits for
  // inputs, then per attempt a thin queued stretch and a bar while it runs.
  function spans(a, nowT, geometryOnly = false) {
    const out = [];
    if (!a.attempts.length) {
      if (!a.settled) out.push({ id: "blocked", cls: "blocked", t0: T(a.created), t1: null, tip: a.why || stateWord(a.state) });
      return out;
    }
    // An attempt of a settled agent that never reported its end (cancelled
    // before it was placed) stops where the agent did.
    const settledAt = a.settled ? (T(a.cancelled) || Math.max(...a.attempts.map((b) => T(b.finished || b.lost_at || b.started || b.created)))) : NaN;
    for (const b of a.attempts) {
      const end = T(b.finished || b.lost_at) || settledAt;
      const open = isNaN(end);
      const started = T(b.started);
      const tip = geometryOnly ? "" : [`attempt ${b.n}`, b.node && `on ${b.node}`, b.cause && b.cause !== "initial" && `(${b.cause})`].filter(Boolean).join(" ");
      out.push({ id: b.id + ":queue", attempt: b.id, cls: "queued", t0: T(b.created), t1: isNaN(started) ? (open ? null : end) : started, tip: `${tip}: queued` });
      if (!isNaN(started)) {
        const question = a.display_state === "question";
        const waiting = b.waiting || question || a.display_state === "waiting";
        let cls = b.outcome || (b.lost ? "lost" : b.reconnecting ? "reconnecting" : waiting ? "waiting" : "running");
        const what = cls === "waiting" && question ? "awaiting a reply to a question" :
          stateWord(cls) + (b.error ? ` (${b.error})` : "");
        if (open && !b.lost && !b.reconnecting && !b.outcome && a.executing) cls += " live";
        const hasPhases = !b.lost && !b.reconnecting && b.phases?.length > 0;
        if (hasPhases) cls += " has-phases";
        out.push({ id: b.id, attempt: b.id, cls, phases: hasPhases ? b.phases : null, t0: started, t1: open ? null : end, tip: geometryOnly ? "" : `${tip}: ${what}, ${dur(((open ? nowT : end) - started) / 1000)} from ${abs(started)}` });
      }
    }
    return out;
  }

  // makeAxis maps time to [0, 1] over the run, collapsing idle stretches so
  // a run with long pauses stays readable. When windowSec > 0, focuses linearly
  // on the trailing windowSec seconds of active or completed execution.
  function makeAxis(p, intervals, nowT, windowSec = 0) {
    const iv = [];
    for (const row of intervals) for (const s of row) iv.push([s.t0, s.t1 == null ? nowT : s.t1]);
    let t0 = Math.min(...iv.map((x) => x[0]), T(p.run.created));
    let t1 = Math.max(...iv.map((x) => x[1]), t0);
    if (t1 - t0 < 10000) t1 = t0 + 10000;
    const live = p.agents.some((a) => !a.settled) && p.run.status === "open";
    if (windowSec > 0) {
      const end = live ? Math.max(t1, nowT) : t1;
      const start = Math.max(t0, end - windowSec * 1000);
      const span = Math.max(10000, end - start);
      const pieces = [{ a: start, b: start + span, x0: 0, x1: 1 }];
      const at = (t) => t <= start ? 0 : t >= start + span ? 1 : (t - start) / span;
      return { at, t0: start, t1: start + span, nowT, pieces, busy: span, live };
    }
    iv.sort((x, y) => x[0] - y[0]);
    const merged = [];
    for (const [a, b] of iv) {
      const m = merged[merged.length - 1];
      if (m && a <= m[1]) m[1] = Math.max(m[1], b);
      else merged.push([a, b]);
    }
    const min = Math.max(90000, (t1 - t0) * 0.12);
    const gaps = [];
    for (let i = 1; i < merged.length; i++) {
      if (merged[i][0] - merged[i - 1][1] > min) gaps.push([merged[i - 1][1], merged[i][0]]);
    }
    const GAP = 0.03;
    const pieces = [];
    let cur = t0;
    for (const [a, b] of gaps) { pieces.push({ a: cur, b: a }); pieces.push({ a, b, gap: true }); cur = b; }
    pieces.push({ a: cur, b: t1 });
    const busy = pieces.reduce((s, q) => s + (q.gap ? 0 : q.b - q.a), 0) || 1;
    const room = 1 - GAP * gaps.length;
    let x = 0;
    for (const q of pieces) { q.x0 = x; x += q.gap ? GAP : ((q.b - q.a) / busy) * room; q.x1 = x; }
    const at = (t) => {
      if (t <= t0) return 0;
      if (t >= t1) return 1;
      const q = pieces.find((q) => t <= q.b) || pieces[pieces.length - 1];
      return q.b === q.a ? q.x0 : q.x0 + ((t - q.a) / (q.b - q.a)) * (q.x1 - q.x0);
    };
    return { at, t0, t1, nowT, pieces, busy, live };
  }

  const STEPS = [1, 2, 5, 10, 15, 30, 60, 120, 300, 600, 900, 1800, 3600, 7200, 10800, 21600, 43200, 86400].map((s) => s * 1000);
  const measure = document.createElement("canvas").getContext("2d");
  const clockOptions = { hour: "2-digit", minute: "2-digit", hourCycle: "h23" };
  const minutes = new Intl.DateTimeFormat([], clockOptions);
  const seconds = new Intl.DateTimeFormat([], { ...clockOptions, second: "2-digit" });
  // drawRuler fills the timeline's axis. Tick spacing follows the measured
  // width of one label in the track as it is now, so labels never touch at
  // any window or drawer width; a ResizeObserver on the track calls it again.
  function drawRuler() {
    const rt = document.querySelector(".ruler-track");
    const px = rt && rt.clientWidth;
    if (!px || !axis) return;
    const ax = axis;
    measure.font = getComputedStyle(rt).font;
    const textW = (s) => measure.measureText(s).width;
    const secW = textW(seconds.format(ax.t0)) + 12, minW = textW(minutes.format(ax.t0)) + 12;
    const labelW = (step) => step < 60000 ? secW : minW;
    const gaps = ax.pieces.filter((q) => q.gap);
    const perMs = (px * (1 - 0.03 * gaps.length)) / ax.busy; // pixels per busy millisecond, as makeAxis lays it out
    const step = STEPS.find((s) => s * perMs >= labelW(s)) || STEPS[STEPS.length - 1];
    const fmt = step < 60000 ? seconds : minutes, w = labelW(step);
    const marks = gaps.map((q) => ({ x: (q.x0 + q.x1) / 2, len: dur((q.b - q.a) / 1000) }));
    const out = marks.map((m) => h("span", { class: "gap-mark", style: { left: pct(m.x) }, title: `${m.len} with nothing running, collapsed` }, `// ${m.len}`));
    let last = -Infinity;
    for (const q of ax.pieces) {
      if (q.gap) continue;
      for (let t = Math.ceil(q.a / step) * step; t <= q.b; t += step) {
        const x = ax.at(t) * px;
        if (x < w / 2 || x > px - w / 2 || x - last < w) continue;
        if (marks.some((m) => Math.abs(m.x * px - x) < (w + textW(`// ${m.len}`) + 6) / 2 + 4)) continue;
        last = x;
        out.push(h("span", { class: "tick", style: { left: pct(x / px) } }, fmt.format(t)));
      }
    }
    rt.replaceChildren(...out);
  }
  const rulerSize = new ResizeObserver(() => {
    const stage = $("stage");
    if (stage) stage.laneBounds = null;
    drawRuler();
    drawEdges();
  });
  const pct = (x) => `${(x * 100).toFixed(3)}%`;
  function place(el, t0, t1, nowT = now()) {
    const end = t1 == null ? nowT : t1;
    if (end <= axis.t0 || t0 >= axis.t1) {
      el.hidden = true;
      return;
    }
    el.hidden = false;
    const x0 = axis.at(Math.max(t0, axis.t0)), x1 = axis.at(Math.min(end, axis.t1));
    el.style.left = pct(x0);
    el.style.width = pct(Math.max(0, x1 - x0));
  }

  function agentElapsed(a, nowT = now()) {
    const bar = a.attempts?.find(b => b.id === a.attempt) || a.attempts?.at(-1);
    const start = bar ? T(bar.started) : NaN;
    if (!isNaN(start)) {
      let end = T(bar.finished || bar.lost_at || a.cancelled);
      if (isNaN(end) && !a.settled) end = nowT;
      if (!isNaN(end) && end > start) return (end - start) / 1000;
    }
    return a.seconds || 0;
  }

  // Geometry is shared by the ruler, gap markers, all bars (even finished
  // ones), edges, and the collapsible Nodes & GPUs track.
  function timelineView(p, body, model) {
    const compact = S.view === "live";
    let stage = $("stage");
    if (!stage) {
      const track = h("div", { class: "ruler-track" });
      const head = h("div", { class: "ruler" },
        h("span", { class: "eyebrow" }, "Agents ", h("span", { class: "count" })), track,
        h("span", { class: "eyebrow", style: { textAlign: "right", paddingRight: "4px" } }, compact ? "Tokens" : "Result"));
      const lanes = h("div", { class: "lanes", style: { position: "absolute", top: "0", bottom: "0", left: "calc(var(--label-w) + 6px)", right: "calc(var(--right-w) + 12px)", pointerEvents: "none" } });
      stage = h("div", { class: "stage", id: "stage" }, lanes, h("div", { class: "rows" }),
        sv("svg", { class: "edges", id: "edges", "aria-hidden": "true" }));
      if (compact) body.replaceChildren(head, stage);
      else body.replaceChildren(createTimelineBar(), head, stage, h("section", { class: "hw-track", id: "tlHw", hidden: true }));
      rulerSize.observe(track);
    }
    text(body.querySelector(".ruler .count"), p.agents.length);
    const nowT = (!compact && S.tlPaused && S.tlFrozenAt) ? S.tlFrozenAt : now();
    const index = agentIndex(p);
    const intervals = index.intervals ??= p.agents.map(a => spans(a, nowT, true));
    const winSec = compact || S.tlWindow === "full" ? 0 : Number(S.tlWindow) || 0;
    axis = makeAxis(p, intervals, nowT, winSec);
    if (!compact) updateTimelineBar($("tlBar"), axis.live);
    const lanes = stage.firstChild;
    const gaps = axis.pieces.filter(q => q.gap);
    lanes.replaceChildren(...gaps.map(q => h("div", { class: "gap-seam", style: { left: pct(q.x0), width: pct(q.x1 - q.x0) } })));
    if (axis.live) lanes.append(h("div", { class: "now-line", style: { left: "100%" }, title: "now" }));
    const owners = ownerMap(p);
    paintRows(body, stage.querySelector(".rows"), model, a => a.group ? groupRow(a.group.id, false) : h("div", {
      class: "row", "data-id": a.id, tabindex: "-1",
      onclick: e => {
        if (e.target.closest(".tmark")) return;
        const attempt = e.target.closest("[data-attempt]")?.dataset.attempt;
        if (attempt) openAgent(a.id, "log", { attempt });
        else if (S.view === "live" && !S.drawer) chooseAgent(a.id);
        else openAgent(a.id);
      },
      ondblclick: () => {
        if (S.view === "live" && !S.drawer) openAgent(a.id);
      },
    }, label(a), h("div", { class: "track" }, h("div", { class: "track-spans" }), h("div", { class: "track-marks" })), h("div")), (row, a) => {
      if (a.group) return updateGroup(row, a, nowT);
      const owner = agentOwner(p, a, owners);
      row.dataset.owner = owner?.id || "";
      setOwnerVar(row, owner?.color);
      const trackSpans = row.children[1].firstChild;
      const trackMarks = row.children[1].lastChild;
      keyed(trackSpans, spans(a, nowT), s => s.attempt
        ? h("button", { type: "button", "data-attempt": s.attempt, tabindex: "-1" })
        : h("div"), (el, s) => {
          if (el.state !== s.cls) {
            el.state = s.cls;
            el.className = "span " + s.cls;
          }
          const spanTip = displayText(s.tip);
          if (el.title !== spanTip) {
            el.title = spanTip;
            el.setAttribute("aria-label", spanTip);
          }
          place(el, s.t0, s.t1, nowT);
          if (!el.hidden) renderPhaseSegments(el, s, nowT);
        });
      const marks = laneMarkers(p, a, nowT, compact);
      keyed(trackMarks, marks, () => h("button", {
        type: "button",
        tabindex: "-1",
        onclick: e => { e.stopPropagation(); e.currentTarget._action?.(); },
      }), (el, m) => {
        el.className = "tmark " + m.cls;
        el.style.left = pct(m.x);
        text(el, m.label);
        const markTip = displayText(m.tip);
        if (el.title !== markTip) {
          el.title = markTip;
          el.setAttribute("aria-label", markTip);
        }
        el._action = m.action;
      });
      updateLabel(row.firstChild, a, model.order.indexOf(a.id), owner);
      const sec = agentElapsed(a, nowT);
      const result = JSON.stringify([a.questions?.length, a.applied, a.patch, a.checks, a.files?.length, a.unblocks, a.tokens, a.token_reported, a.token_partial, sec >= 1]);
      if (row.result !== result) {
        row.lastChild.replaceWith(right(a, nowT));
        row.result = result;
      } else if (sec >= 1) {
        const durEl = row.querySelector(".dur");
        if (durEl) text(durEl, dur(sec));
      }
    });
    drawRuler();
    if (!compact) renderTimelineHardware($("tlHw"));
  }

  function label(a) {
    return h("div", { class: "label", style: { paddingLeft: `${6 + a.depth * 16}px` } },
      h("div", { class: "label-top" },
        a.depth ? h("span", { class: "elbow" }) : null,
        h("span", { class: "owner-bar", hidden: true }),
        h("span", { class: "jump mono" }), dot(), h("span", { class: "aid", title: a.id }, a.id),
        h("span", { class: "atitle ell", title: a.title }, a.title || ""),
        a.stage ? h("span", { class: "tag", title: `stage: ${a.stage}` }, a.stage) : null,
        (() => {
          const t = a.display_track || a.track;
          if (!t || t === a.stage || t === a.role) return null;
          const tip = a.track && a.track !== t ? `track: ${t} (own: ${a.track})` : `track: ${t}`;
          return h("span", { class: "tag", title: tip }, t);
        })(),
        a.role && a.role !== a.stage ? h("span", { class: "tag", title: `role: ${a.role}` }, a.role) : null,
        a.read_only ? h("span", { class: "tag", title: "read-only workspace" }, "ro") : null,
        a.harness ? h("span", { class: "tag" }, a.harness) : null),
      h("div", { class: "label-sub" },
        h("span", { class: "owner-tag", hidden: true }),
        h("span", { class: "node" }),
        h("span", { class: "model-tag" }, h("span", { class: "model-name" }), h("span", { class: "model-effort" })),
        h("span", { class: "sub-text ell" })));
  }
  function updateLabel(el, a, i, owner = null) {
    const act = a.activity, state = a.display_state;
    const ownerBar = el.querySelector(".owner-bar");
    if (ownerBar) {
      ownerBar.hidden = !owner;
      if (owner) {
        ownerBar.style.background = owner.color;
        ownerBar.title = displayText("Orchestrated by " + owner.id);
      }
    }
    const ownerTag = el.querySelector(".owner-tag");
    if (ownerTag) {
      const showPeer = !!owner && !owner.primary;
      ownerTag.hidden = !showPeer;
      if (showPeer) {
        setOwnerVar(ownerTag, owner.color);
        ownerTag.title = displayText("Orchestrated by " + owner.id);
        text(ownerTag, "@" + owner.id);
      }
    }
    const jump = el.querySelector(".jump");
    text(jump, i < 9 ? i + 1 : "");
    const stuck = state === "waiting" || state === "blocked" || state === "question";
    let cls = tone(a), sub = stateLabel(a);
    if (a.executing) {
      const toolLabel = act?.active_tool && ((act.active_tool_seconds || 0) >= 2 || (act.active_tool_count || 0) > 1)
        ? act.active_tool + ((act.active_tool_count || 0) > 1 ? " ×" + act.active_tool_count : "") + ((act.active_tool_seconds || 0) >= 1 ? " " + dur(act.active_tool_seconds) : "")
        : "";
      const editFiles = act?.edited_files || [];
      const editCount = act?.edit_count || 0;
      const editLabel = editCount > 0
        ? (editFiles.length ? `${editCount} ${editCount === 1 ? "edit" : "edits"} · ${editFiles[0]}${editFiles.length > 1 ? " +" + (editFiles.length - 1) : ""}` : `${editCount} ${editCount === 1 ? "edit" : "edits"}`)
        : "";
      sub = [toolLabel, editLabel].filter(Boolean).join(" · ") || act?.doing || act?.phase || sub;
      if (act?.quiet_seconds > 120) {
        cls = "warn";
        sub = `quiet ${dur(act.quiet_seconds)} · ${sub}`;
      }
    } else if (state === "done") {
      const won = a.attempts.find(b => b.id === a.attempt) || a.attempts.at(-1);
      if (won?.finished) sub += " " + ago(T(won.finished));
    } else if (state === "queued" && a.attempts.at(-1)?.created) {
      sub += " " + dur((now() - T(a.attempts.at(-1).created)) / 1000);
    } else if (state === "gate") {
      sub = gateSummary(a);
    } else if (a.why || stuck && act?.doing) {
      sub = joinStateReason(sub, a.why || act.doing);
    }
    const status = el.querySelector(".dot"), line = el.lastChild;
    const nodeEl = line.querySelector(".node"), modelEl = line.querySelector(".model-tag"), subEl = line.querySelector(".sub-text");
    status.className = "dot " + tone(a);
    status.title = stateLabel(a);
    line.className = "label-sub " + cls;
    nodeEl.hidden = !a.node;
    text(nodeEl, a.node || "");
    const { name, effort } = splitModelEffort(a);
    modelEl.hidden = !name;
    modelEl.title = displayText([a.model, a.effort].filter(Boolean).join(" · "));
    text(modelEl.firstChild, name);
    modelEl.lastChild.hidden = !effort;
    text(modelEl.lastChild, effort ? `:${effort}` : "");
    if (a.unblocks && S.view === "live") sub = "Unblocks " + a.unblocks + " · " + sub;
    subEl.title = displayText(sub);
    text(subEl, sub);
  }

  const TERMINAL_STATES = new Set(["done", "failed", "timed_out", "oom", "stopped", "cancelled", "input_conflict"]);
  function checkState(c) {
    if (TERMINAL_STATES.has(c.state)) return c.state;
    if (c.lost) return "lost";
    if (c.reconnecting) return "reconnecting";
    return c.state;
  }
  function checkPill(c) {
    const state = checkState(c);
    const mark = state === "done" ? "✓" : TONE[state] === "bad" || state === "timed_out" ? "✗" : "…";
    const label = `${c.advisory ? "Advisory" : "Required"} check ${c.name}: ${stateWord(state === "done" ? "passed" : state)}${c.exit != null ? `, exit ${c.exit}` : ""}`;
    return h("span", { class: `ck ${state}${c.advisory ? " advisory" : ""}`, title: c.reason ? `${label} · ${c.reason}` : label }, `${mark} ${c.name}`);
  }
  function patchStat(pt) {
    return h("span", { class: "stat", title: `${pt.files} file${pt.files === 1 ? "" : "s"} changed · patch ${pt.sha.slice(0, 12)}` },
      h("span", { class: "plus" }, `+${pt.insertions}`), " ", h("span", { class: "minus" }, `−${pt.deletions}`));
  }
  function right(a, nowT = now()) {
    const sec = agentElapsed(a, nowT);
    if (S.view === "live") {
      return h("div", { class: "right compact-result" },
        h("span", { class: "stat", title: tokenHint(a) }, tokenText(a)),
        sec >= 1 ? h("span", { class: "stat dur", title: "Active time" }, dur(sec)) : null);
    }
    const q = (a.questions || []).length;
    return h("div", { class: "right" },
      h("div", { class: "right-line" },
        q ? h("span", { class: "badge ask", title: `${q} question${q > 1 ? "s" : ""} for the Lead` }, `? ${q}`) : null,
        a.applied ? h("span", { class: "applied", title: appliedTitle(a) }, appliedText(a)) : null,
        a.unblocks ? h("span", { class: "stat unlock", title: "Only remaining dependency" }, "Unblocks " + a.unblocks) : null,
        a.patch ? patchStat(a.patch) : a.files?.length ? h("span", { class: "stat" }, a.files.length + " published") : null,
        sec >= 1 ? h("span", { class: "stat dur", title: "how long it ran" }, dur(sec)) : null),
      a.checks && a.checks.length ? h("div", { class: "right-line" }, a.checks.map(checkPill)) : null);
  }

  function depChains(sel) {
    const up = new Set(), down = new Set();
    if (!sel || !S.page) return { up, down };
    const { byId, inputs, consumers } = agentIndex(S.page);
    if (!byId.has(sel)) return { up, down };
    for (const [set, links] of [[up, inputs], [down, consumers]]) {
      set.add(sel);
      for (const id of set) {
        if (!byId.has(id)) continue;
        for (const other of links.get(id) || []) if (byId.has(other)) set.add(other);
      }
    }
    return { up, down };
  }

  // drawEdges draws `from` (solid) and `ref` (dashed) edges from the end of
  // the input's bar to the start of the agent that builds on it.
  function drawEdges() {
    const stage = $("stage"), svg = $("edges"), p = S.page;
    if (!stage || !svg || !p || !axis) return;
    const index = agentIndex(p);
    const { byId } = index;
    const lanes = stage.querySelector(".lanes");
    const { L, W } = stage.laneBounds ??= { L: lanes.offsetLeft, W: lanes.offsetWidth };
    const rows = new Map();
    const offset = viewport ? viewport.start * viewport.size : 0;
    svg.style.top = offset + "px";
    svg.style.height = viewport ? (viewport.end - viewport.start) * viewport.size + "px" : "";
    if (viewport) {
      for (let i = viewport.start; i < viewport.end; i++) {
        const row = viewport.rows[i];
        if (!row.group) rows.set(row.id, (i - viewport.start + 0.5) * viewport.size);
      }
      for (const el of stage.querySelectorAll(".row")) edgeBadge(el, index, rows);
    } else {
      for (const el of stage.querySelectorAll(".row")) rows.set(el.dataset.id, el.offsetTop + el.offsetHeight / 2);
    }
    const { up, down } = S.drawer ? depChains(S.sel) : { up: new Set(), down: new Set() };
    const endOf = (a) => {
      const won = a.attempts.find((b) => b.id === a.attempt) || a.attempts[a.attempts.length - 1];
      if (!won) return T(a.cancelled || a.created);
      return T(won.finished || won.lost_at || a.cancelled) || (a.settled ? T(won.started || won.created) : (axis.nowT || axis.t1));
    };
    const edges = [];
    for (const target of rows.keys()) {
      const a = byId.get(target);
      // An agent that never started and never will has nothing to point at.
      if (!a.attempts.length && a.settled) continue;
      for (const [kind, list] of [["from", a.from], ["ref", [...(a.ref || []), ...(a.optional_ref || [])]]]) {
        for (const id of list || []) {
          const src = byId.get(id);
          if (!src || !rows.has(id)) continue;
          const t1 = endOf(src);
          // A waiting agent's line starts when it was declared; the edge
          // lands where the input will have finished.
          const t2 = a.attempts.length ? T(a.attempts[0].created) : Math.max(T(a.created), t1);
          if ((t1 < axis.t0 && t2 < axis.t0) || (t1 > axis.t1 && t2 > axis.t1)) continue;
          const x1 = L + axis.at(t1) * W, y1 = rows.get(id);
          const x2 = L + axis.at(t2) * W, y2 = rows.get(a.id);
          // A near-vertical handoff joins a short, rounded spine. All
          // simultaneous inputs share the same turn into their target.
          const k = Math.abs(x2 - x1) / 2, bend = y2 > y1 ? 8 : -8;
          const turn = Math.max(x1, x2) + 8;
          const d = k >= 10
            ? `M${x1},${y1} C${x1 + k},${y1} ${x2 - k},${y2} ${x2},${y2}`
            : `M${x1},${y1} Q${turn},${y1} ${turn},${y1 + bend} V${y2 - bend} Q${turn},${y2} ${x2},${y2}`;
          const hi = S.drawer ? (up.has(a.id) || down.has(id)) : (S.sel === id || S.sel === a.id);
          edges.push({ id: `${kind}:${id}:${a.id}`, kind, d, x2, y2, hi });
        }
      }
    }
    // Avoid painting muted siblings over the selected path.
    edges.sort((a, b) => Number(a.hi) - Number(b.hi));
    keyed(svg, edges, e => {
      const g = sv("g", {});
      g.append(sv("path", { class: e.kind }), sv("circle", { r: 2.6 }));
      return g;
    }, (g, e) => {
      g.classList.toggle("hi", e.hi);
      if (g.firstChild.getAttribute("d") === e.d) return;
      g.firstChild.setAttribute("d", e.d);
      g.lastChild.setAttribute("cx", e.x2);
      g.lastChild.setAttribute("cy", e.y2);
    });
  }

  const runLive = (p) => p?.run?.status === "open" && p.agents?.some((a) => !a.settled);
  setInterval(() => {
    if (!document.hidden && S.page && (axis?.live || runLive(S.page)) &&
        now() - T(S.page.now) >= 1900) schedule(renderRun);
  }, 2000);

  // ---- List -----------------------------------------------------------------

  const GROUP = { running: 1, placed: 1, pending: 2, blocked: 2, done: 3, stopped: 4, cancelled: 4 };
  function agentsForList(agents) {
    return agents.slice().sort((x, y) =>
      ((ATTN_RANK[x.attention] ?? 9) - (ATTN_RANK[y.attention] ?? 9)) ||
      ((GROUP[x.state] ?? 3) - (GROUP[y.state] ?? 3)));
  }
  function listView(p, body, model) {
    const nowT = now();
    const col = (w, cls) => h("col", { style: { width: w }, class: cls });
    if (!body.querySelector("tbody")) body.replaceChildren(h("table", { class: "grid" },
      h("colgroup", null, col("104px"), col("212px"), col("auto"), col("19%", "wide"), col("60px", "wide"), col("72px"), col("92px"), col("116px", "wide")),
      h("thead", null, h("tr", null, ["State", "Agent", "Title", "Doing or why", "Time", "Tokens", "Output", "Checks"].map((t, i) =>
        h("th", { class: i === 4 ? "num wide" : [5, 6].includes(i) ? "num" : [3, 7].includes(i) ? "wide" : "" }, t)))), h("tbody")));
    const owners = ownerMap(p);
    paintRows(body, body.querySelector("tbody"), model, a => a.group ? groupRow(a.group.id, true) : h("tr", {
      class: "item", "data-id": a.id, tabindex: "-1", onclick: () => openAgent(a.id),
    }, h("td"), h("td", { class: "mono" }),
      h("td", null, h("div", { class: "ell", title: a.title }, a.title || "")),
      h("td", { class: "wide" }, h("div", { class: "why ell" })),
      h("td", { class: "num wide" }), h("td", { class: "num" }), h("td", { class: "num" }), h("td", { class: "wide" })),
    (row, a) => {
      if (a.group) return updateGroup(row, a, nowT);
      const owner = agentOwner(p, a, owners);
      row.dataset.owner = owner?.id || "";
      setOwnerVar(row, owner?.color);
      const cells = row.cells;
      const sig = JSON.stringify([stateLabel(a), tone(a), owner?.id, owner?.color, a.questions?.length, a.unblocks, a.files?.length, a.patch, a.applied, a.checks, a.model, a.effort, a.node]);
      if (row.signature !== sig) {
        row.signature = sig;
        fill(cells[0], h("span", { class: `pill ${tone(a)}` }, dot(), stateLabel(a)));
        const me = shortModelEffort(a);
        const meta = [me, a.node].filter(Boolean).join(" · ");
        fill(cells[1],
          h("div", { class: "list-agent-line" },
            owner ? h("span", { class: "owner-bar", style: { background: owner.color }, title: "Orchestrated by " + owner.id }) : null,
            h("span", { class: "ell" }, a.id),
            owner && !owner.primary ? h("span", { class: "owner-tag", style: { "--owner-col": owner.color }, title: "Orchestrated by " + owner.id }, "@" + owner.id) : null,
            a.questions?.length ? h("span", { class: "badge ask" }, "?") : null),
          meta ? h("div", { class: "list-meta ell", title: [a.model, a.effort, a.node].filter(Boolean).join(" · ") }, meta) : null);
        fill(cells[6], a.patch ? patchStat(a.patch) : null, a.applied ? [" ", h("span", { class: "applied", title: appliedTitle(a) }, appliedText(a))] : null,
          a.unblocks ? h("div", { class: "stat unlock" }, "Unblocks " + a.unblocks) : null,
          a.files?.length ? h("div", { class: "stat" }, a.files.length + " published") : null);
        fill(cells[7], (a.checks || []).map(checkPill));
      }
      const why = cells[3].firstChild;
      text(why, a.ready_gate ? gateSummary(a) : a.activity?.doing || a.why || "");
      why.title = why.textContent;
      const sec = agentElapsed(a, nowT);
      text(cells[4], sec >= 1 ? dur(sec) : "");
      cells[5].dataset.reported = (a.token_reported || a.tokens) ? "1" : "";
      text(cells[5], tokenText(a));
      cells[5].title = tokenHint(a);
    });
  }

  // ---- Drawer ---------------------------------------------------------------

  let tabKey = "", tabCtl = null, jumpTarget = false;

  function openAgent(id, tab, target = {}, push = true, sticky = false) {
    if (S.view === "nodes") {
      S.restoreDrawer = false;
      returnToRun();
    }
    S.follow = false;
    $("resume").hidden = false;
    S.sel = id;
    agentView.reveal = true;
    S.lastFault = false;
    S.drawer = true;
    S.manualAgent = true;
    S.tabPick = tab || "";
    if (!sticky) S.tabSticky = "";
    S.attempt = target.attempt || "";
    S.message = target.message_id || "";
    S.check = target.check || "";
    jumpTarget = true;
    renderDrawer(push);
    renderTelemetryRail();
    renderBody();
    renderKeys();
  }
  function selectTab(tab, target = {}) {
    S.tabSticky = tab;
    openAgent(S.sel, tab, target, !S.drawer, true);
  }
  function stepItem(delta) {
    const a = agentById(S.sel);
    if (!a || !S.drawer) return false;
    const tab = pickTab(a, tabsFor(a));
    if (tab === "log") {
      const n = a.attempts.length;
      if (n <= 1) return false;
      const i = a.attempts.findIndex(b => b.id === S.attempt);
      selectTab(tab, { attempt: a.attempts[(i + n + delta) % n].id });
      return true;
    }
    if (tab !== "files" && tab !== "checks") return false;
    const rows = [...$("drawer").querySelectorAll(".d-body > details")];
    if (rows.length <= 1) return false;
    const current = rows.find(d => d.contains(document.activeElement)) ||
      rows.find(d => d.open && d.classList.contains("target")) || rows.find(d => d.open);
    const i = current ? (rows.indexOf(current) + delta + rows.length) % rows.length : delta < 0 ? rows.length - 1 : 0;
    const next = rows[i];
    if (current && current !== next) current.open = false;
    if (tab === "checks") selectTab(tab, { check: next.dataset.check });
    else next.open = true;
    next.firstElementChild.focus({ preventScroll: true });
    next.scrollIntoView({ block: "nearest" });
    return true;
  }
  function closeDrawer() {
    S.drawer = false;
    $("app").classList.remove("rail-on");
    setURL();
    renderRun();
    if (!returnToHistory()) focusAgent();
  }
  function focusAgent() {
    ($("body").querySelector(".sel") || $("main")).focus({ preventScroll: true });
  }
  function toggleDrawerWide(wide) {
    S.drawerWide = wide ?? !S.drawerWide;
    store.set("drawer-wide", S.drawerWide ? "1" : "");
    applyDrawerLayout();
    renderDrawer();
  }
  function applyDrawerLayout() {
    const app = $("app");
    app.classList.remove("rail-on");
    app.classList.toggle("drawer-wide", S.drawerWide);
    const saved = Number(store.get("drawer-w", ""));
    if (saved >= 420 && !S.drawerWide) document.documentElement.style.setProperty("--drawer-w", `${saved}px`);
    else document.documentElement.style.removeProperty("--drawer-w");
  }
  function startDrawerResize(e) {
    if (e.button !== 0) return;
    e.preventDefault();
    if (S.drawerWide) toggleDrawerWide(false);
    const drawer = $("drawer");
    drawer.classList.add("resizing");
    document.body.style.userSelect = "none";
    document.body.style.cursor = "col-resize";
    const onMove = (ev) => {
      const docked = getComputedStyle(drawer).position !== "fixed";
      const rail = $("rail");
      const railW = docked && getComputedStyle(rail).display !== "none" && getComputedStyle(rail).position !== "fixed" ? rail.offsetWidth : 0;
      const maxW = docked ? Math.max(420, window.innerWidth - 480 - railW) : Math.round(window.innerWidth * 0.86);
      const w = Math.round(Math.max(420, Math.min(maxW, window.innerWidth - ev.clientX)));
      document.documentElement.style.setProperty("--drawer-w", `${w}px`);
      store.set("drawer-w", String(w));
    };
    const onUp = () => {
      drawer.classList.remove("resizing");
      document.body.style.userSelect = "";
      document.body.style.cursor = "";
      window.removeEventListener("pointermove", onMove);
      window.removeEventListener("pointerup", onUp);
      window.removeEventListener("pointercancel", onUp);
    };
    window.addEventListener("pointermove", onMove);
    window.addEventListener("pointerup", onUp);
    window.addEventListener("pointercancel", onUp);
  }
  function markSel() {
    const related = new Set();
    if (S.drawer && S.view !== "list" && S.page) {
      // Follow each direction separately: siblings sharing an input are
      // not dependencies of one another. Delegation is shown by indentation.
      const { up, down } = depChains(S.sel);
      for (const id of up) related.add(id);
      for (const id of down) related.add(id);
    }
    for (const el of document.querySelectorAll("[data-id]")) {
      el.classList.toggle("sel", el.dataset.id === S.sel);
      el.classList.toggle("dim", related.size > 1 && !related.has(el.dataset.id));
    }
    for (const el of document.querySelectorAll(".span[data-attempt]")) {
      el.classList.toggle("picked", S.drawer && S.attempt === el.dataset.attempt && !el.classList.contains("queued"));
    }
    applyMemberFocus();
    if (axis) drawEdges();
  }
  function messagesOf(a) {
    return (S.page.messages || []).filter((m) => m.from === a.id || m.to === a.id || (m.recipients || []).includes(a.id));
  }
  function gateSummary(a) {
    return S.page.attention?.find(it => it.agent === a.id && it.kind === "gate")?.text || a.why;
  }
  function tabsFor(a) {
    const out = [];
    if (a.ready_gate) out.push(["gate", "Proposal"]);
    if (a.result) out.push(["result", "Result"]);
    if (a.patch) out.push(["diff", "Diff", a.patch.files]);
    if (a.attempts.some((b) => b.started || b.lost || b.outcome)) out.push(["log", "Log"]);
    if (a.checks && a.checks.length) out.push(["checks", "Checks", a.checks.length]);
    if (a.files && a.files.length) out.push(["files", "Files", a.files.length]);
    const ms = messagesOf(a).length;
    if (ms) out.push(["messages", "Messages", ms]);
    return out;
  }
  function pickTab(a, tabs) {
    const has = (t) => tabs.some((x) => x[0] === t);
    if (S.tabPick && has(S.tabPick)) return S.tabPick;
    const pref = a.attention === "question" ? ["messages"] : a.state === "running" || a.state === "placed" ? ["log"]
      : a.attention === "check" ? ["checks"] : a.state === "done" ? ["result", "diff"] : ["log", "result"];
    return pref.find(has) || (tabs[0] && tabs[0][0]) || "";
  }

  function renderDrawer(push = false) {
    const el = $("drawer");
    const a = S.drawer && S.sel && S.page && agentById(S.sel);
    $("app").classList.toggle("drawer-open", !!a);
    if (!a) {
      dirty.delete("drawerHead");
      el.hidden = true;
      if (!tabCtl) return;
      tabCtl.abort();
      tabCtl = null;
      el.querySelector(".d-body").replaceChildren();
      stopSpark();
      setConn("log", true);
      tabKey = "";
      return;
    }
    el.hidden = false;
    const tabs = tabsFor(a);
    const tab = pickTab(a, tabs);
    if (tab !== "messages") S.message = "";
    if (tab !== "checks") S.check = "";
    if (tab !== "log") S.attempt = "";
    else if (!a.attempts.some(b => b.id === S.attempt)) S.attempt = a.attempt;
    setURL(push, tab);
    const key = `${S.runId}|${a.id}|${tab}|${tabSource(a, tab)}`;
    let headEl = el.querySelector(".d-head"), tabsEl = el.querySelector(".tabs"), bodyEl = el.querySelector(".d-body");
    if (!headEl) {
      const handle = h("div", {
        class: "d-resize", title: "Drag to resize · double-click to reset",
        onpointerdown: startDrawerResize,
        ondblclick: () => { store.set("drawer-w", ""); S.drawerWide = false; store.set("drawer-wide", ""); applyDrawerLayout(); renderDrawer(); },
      });
      headEl = h("div", { class: "d-head" });
      tabsEl = h("div", { class: "tabs", role: "tablist", onkeydown: (e) => {
        if (!e.target.closest("[role=tab]")) return;
        const buttons = [...tabsEl.querySelectorAll("[role=tab]")];
        if (buttons.length < 2) return;
        let next = -1;
        if (e.key === "ArrowRight") next = (buttons.indexOf(e.target) + 1) % buttons.length;
        else if (e.key === "ArrowLeft") next = (buttons.indexOf(e.target) - 1 + buttons.length) % buttons.length;
        else if (e.key === "Home") next = 0;
        else if (e.key === "End") next = buttons.length - 1;
        else return;
        e.preventDefault();
        e.stopPropagation();
        buttons[next].click();
        buttons[next].focus({ preventScroll: true });
      } });
      bodyEl = h("div", { class: "d-body" });
      el.append(handle, headEl, tabsEl, bodyEl);
    }
    paint("drawerHead", headEl, () => drawerHead(headEl, a));
    keyed(tabsEl, tabs.map(([id, name, n]) => ({ id, name, n })), t => h("button", {
      type: "button", role: "tab", onclick: (e) => {
        if (e.currentTarget.classList.contains("on")) return;
        selectTab(t.id);
      },
    }, t.name, h("span", { class: "n" })), (el, t) => {
      el.classList.toggle("on", t.id === tab);
      el.setAttribute("aria-selected", String(t.id === tab));
      el.lastChild.hidden = !t.n;
      text(el.lastChild, t.n ? String(t.n) : "");
    });
    const changed = key !== tabKey;
    if (changed) {
      tabKey = key;
      tabCtl?.abort();
      setConn("log", true);
      const ctl = (tabCtl = new AbortController());
      bodyEl.scrollTop = 0;
      bodyEl.replaceChildren();
      if (!tab) bodyEl.append(h("p", { class: "note" }, "Nothing to show yet: it has not started."));
      else loadTab(tab, a, bodyEl, ctl.signal).catch((e) => {
        if (ctl.signal.aborted) return;
        if (tab === "log") setConn("log", true);
        bodyEl.append(h("p", { class: "note" }, `Could not load: ${e.message}`));
      });
    } else if (tab === "checks") updateChecks(a, bodyEl, tabCtl.signal);
    else if (tab === "messages") updateMessages(a, bodyEl);
    else if (tab === "diff") updateLineage(a, bodyEl);
    if ((changed || jumpTarget) && (tab === "messages" || tab === "checks")) focusTarget(bodyEl);
    jumpTarget = false;
  }

  // tabSource names what a tab shows; the tab reloads only when it changes.
  function tabSource(a, tab) {
    switch (tab) {
      case "gate": return [a.spec_rev, a.gate_prompt, S.scrub].join(":");
      case "result": return a.result;
      case "diff": return a.patch && a.patch.sha;
      case "log": return S.attempt;
      case "files": return a.files.map((f) => f.digest).join();
    }
    return "";
  }

  function drawerHead(el, a) {
    if (!el.firstChild) {
      const fields = ["harness", "model", "node", "attempts", "ran", "tokens", "cpu", "peak memory", "turns", "tool calls", "tool errors", "unblocks"];
      el.append(h("div", { class: "d-title-line" },
        dot(), h("span", { class: "aid" }), h("span", { class: "d-title ell" }), h("span", { class: "pill" }),
        h("button", { type: "button", class: "icon-btn", onclick: () => toggleDrawerWide() }),
        h("button", { type: "button", class: "icon-btn", title: "Close (Esc)", "aria-label": "Close", onclick: closeDrawer }, "×")),
        h("div", { class: "d-why" }),
        h("select", { class: "attempt-select", "aria-label": "Inspect attempt log",
          onchange: e => selectTab("log", { attempt: e.target.value }) }),
        h("div", { class: "facts" }, fields.map(k => h("div", null, h("span", { class: "fact-k" }, k), h("span", { class: "fact-v ell" })))),
        h("div", { class: "rel" }), h("div", { class: "spark", id: "spark" }));
    }
    const [head, why, select, facts, rel, spark] = el.children;
    const [status, id, title, pill, wide] = head.children;
    status.className = "dot " + tone(a);
    text(id, a.id);
    text(title, a.title || "");
    title.title = displayText(a.title);
    pill.className = "pill " + tone(a);
    text(pill, stateLabel(a));
    wide.classList.toggle("on", S.drawerWide);
    wide.title = (S.drawerWide ? "Restore panel width" : "Widen panel") + " (w)";
    wide.setAttribute("aria-label", S.drawerWide ? "Restore panel width" : "Widen panel");
    text(wide, S.drawerWide ? "⤡" : "⤢");

    const bar = a.attempts.find(b => b.id === (S.attempt || a.attempt));
    const prior = bar && bar.id !== a.attempt;
    const doing = a.activity?.doing || a.activity?.phase;
    const priorLine = prior && [
      `Viewing attempt ${bar.n}`,
      bar.outcome ? stateWord(bar.outcome) : bar.lost ? "lost" : "",
      bar.error,
      (a.result || a.patch) && "result and patch belong to the deciding attempt",
    ].filter(Boolean).join(" · ");
    const line = prior ? priorLine : a.ready_gate ? gateSummary(a) : a.why || (doing && a.activity?.waiting ? "waiting · " + doing : doing);
    why.hidden = !line;
    why.className = "d-why ell " + (prior ? "warn" : tone(a));
    why.title = displayText(line);
    text(why, why.title);

    select.hidden = a.attempts.length < 2;
    if (!select.hidden) {
      keyed(select, a.attempts, b => h("option", { value: b.id }), (opt, b) => {
        const cause = { lost: "replaces lost attempt", manual: "manual retry", retry: "automatic retry" }[b.cause];
        const outcome = b.outcome || (b.lost ? "lost" : b.started ? "running" : "queued");
        text(opt, [`Attempt ${b.n}`, b.node, cause, stateWord(outcome), b.id === a.attempt && "deciding"].filter(Boolean).join(" · "));
      });
      if (bar && select.value !== bar.id) select.value = bar.id;
    }
    const metrics = prior ? { ...bar, token_reported: !!bar.usage } : a;
    const elapsed = prior ? (T(bar.finished || bar.lost_at) - T(bar.started)) / 1000 || bar.seconds : agentElapsed(a);
    const pct = cachedInputPct(metrics.usage);
    const tokLabel = (metrics.token_reported || metrics.tokens) &&
      (pct != null ? `${tokenText(metrics)} (${pct}% cached)` : tokenText(metrics));
    const { model, effort, resolved_model: resolved } = metrics;
    const alias = resolved && model && resolved !== model ? model + " → " : "";
    const modelShort = alias + shortModelEffort({ model: resolved || model, effort });
    const modelFull = alias + [resolved || model, effort].filter(Boolean).join(" · ");
    const values = [metrics.harness, modelShort || modelFull, metrics.node,
      a.attempts.length, elapsed > 0 && dur(elapsed), tokLabel,
      metrics.cpu_seconds && cpu(metrics.cpu_seconds), metrics.peak_memory_mib && mib(metrics.peak_memory_mib),
      metrics.turns, metrics.tool_calls, metrics.tool_errors || (metrics.tool_calls && "0"), !prior && a.unblocks];
    values.forEach((v, i) => {
      const cell = facts.children[i].lastChild;
      cell.parentElement.hidden = (i >= 8 || a.ready_gate) && !v;
      cell.title = i === 1 ? displayText(modelFull || "–") : i === 5 ? tokenHint(metrics) : displayText(v || "–");
      text(cell, v || "–");
    });
    const owner = agentOwner(S.page, a);
    const dependents = agentIndex(S.page).consumers.get(a.id);
    const relations = JSON.stringify([dependents, a.optional_ref, owner?.id, owner?.color, a.parent, a.role, a.stage, a.track, a.display_track, a.effective_base, a.from, a.demoted, a.includes, a.ref, a.children]);
    if (rel.signature !== relations) {
      rel.signature = relations;
      const link = id => h("button", { type: "button", onclick: () => openAgent(id) }, id);
      const chip = (k, v) => h("span", { class: "rel-item" }, `${k} `, h("span", { class: "mono" }, v));
      const group = (label, links) => h("span", { class: "rel-group" }, h("span", null, label), ...links);
      const links = (name, ids) => {
        if (!ids?.length) return null;
        const item = group(name, []);
        let start = 0;
        function page() {
          while (item.children.length > 1) item.lastChild.remove();
          add(item, ids.slice(start, start + 4).map(link));
          if (ids.length > 4) item.append(h("button", {
            type: "button", title: "Cycle through " + name, onclick: () => { start += 4; if (start >= ids.length) start = 0; page(); },
          }, (start + 1) + "–" + Math.min(start + 4, ids.length) + " / " + ids.length + " ›"));
        }
        page();
        return item;
      };
      const ch = Object.entries(a.children || {}).map(([s, n]) => `${n} ${stateWord(s)}`).join(", ");
      const drawerTrack = a.track || a.display_track;
      fill(rel,
        owner ? h("span", { class: "rel-item", title: "Orchestrated by " + owner.id },
          h("span", { class: "owner-dot", style: { background: owner.color } }), "lead ", h("span", { class: "mono" }, owner.id)) : null,
        a.stage ? chip("stage", a.stage) : null,
        drawerTrack && drawerTrack !== a.stage ? chip("track", drawerTrack) : null,
        a.role ? chip("role", a.role) : null,
        a.effective_base ? chip("base", a.effective_base) : null,
        a.parent ? group("started by", [link(a.parent)]) : null,
        a.includes?.length ? links("includes", a.includes) : links("builds on", a.from),
        links("demoted", a.demoted), links("reads", a.ref), links("optional", a.optional_ref),
        links("dependents", dependents),
        ch ? h("span", { class: "rel-item" }, "its agents: " + ch) : null);
      rel.hidden = !rel.childNodes.length;
    }
    loadSpark(a, bar?.id, spark);
  }

  // Logs use byte offsets. A request past the end returns the size and no
  // body, so probing the tail never requires downloading the full log.
  const logURL = (attempt, name) => `/v1/attempts/${encodeURIComponent(attempt)}/logs/${name}`;
  const logSize = (r) => Number(r.headers.get("Swarm-Log-Size"));
  async function logRequest(url, signal, offset = Number.MAX_SAFE_INTEGER, wait = false) {
    const r = await fetch(`${url}?offset=${offset}${wait ? "&wait=20" : ""}`, { signal: timedSignal(signal, wait ? 30000 : 10000) });
    if (!r.ok) {
      checkAuth(r.status);
      throw Object.assign(new Error(r.statusText), { status: r.status });
    }
    return r;
  }
  function logCursor(offset = 0) {
    return { offset, decoder: new TextDecoder(), rest: "", skip: offset > 0 };
  }
  // Both JSONL feeds can split a line or a UTF-8 character across polls.
  async function logLines(r, cursor, flush = false) {
    const buf = await r.arrayBuffer();
    const lines = (cursor.rest + cursor.decoder.decode(buf, { stream: !flush })).split("\n");
    cursor.offset += buf.byteLength;
    cursor.rest = flush ? "" : lines.pop();
    if (cursor.skip && lines.length) { lines.shift(); cursor.skip = false; }
    return lines;
  }

  let samples = null;
  function stopSpark() {
    samples?.ctl.abort();
    samples = null;
  }
  async function loadSpark(a, attempt, box) {
    if (samples?.attempt !== attempt || samples?.box !== box) {
      stopSpark();
      box.replaceChildren();
    }
    const bar = a.attempts.find((b) => b.id === attempt);
    if (!bar?.started) return;
    const live = !bar.finished && !bar.lost;
    const s = samples ||= { attempt, box, ctl: new AbortController(), cursor: logCursor(), cpu: [], mem: [] };
    if (s.busy) { if (!live) s.retryFinal = true; return; }
    if (s.finished || (live && Date.now() < s.next)) return;
    s.busy = true;
    s.retryFinal = false;
    s.next = Date.now() + 10000;
    try {
      await whenVisible();
      const r = await logRequest(logURL(attempt, "samples"), s.ctl.signal, s.cursor.offset);
      const lines = await logLines(r, s.cursor, !live);
      if (s !== samples) return;
      s.finished = !live;
      if (lines.length) {
        for (const line of lines) {
          let pt;
          try { pt = JSON.parse(line); } catch { continue; }
          if (!pt?.t) continue;
          const dt = (T(pt.t) - T(s.prev?.t)) * 1000;
          if (dt > 0 && pt.cpu_usec != null && s.prev.cpu_usec != null) s.cpu.push([T(pt.t), 100 * (pt.cpu_usec - s.prev.cpu_usec) / dt]);
          if (pt.memory_bytes) s.mem.push([T(pt.t), pt.memory_bytes / KiB / KiB]);
          s.prev = pt;
        }
        const out = [];
        if (s.cpu.length > 1) out.push(spark("cpu", s.cpu, `sampled CPU peak ${Math.round(s.cpu.reduce((m, p) => Math.max(m, p[1]), 0))}%`));
        if (s.mem.length > 1) out.push(spark("mem", s.mem, `sampled memory peak ${mib(s.mem.reduce((m, p) => Math.max(m, p[1]), 0))}`));
        box.replaceChildren(...out);
      }
    } catch { /* a sparkline is optional */ }
    finally {
      s.busy = false;
      const latest = agentById(a.id) || a;
      if (s === samples && s.retryFinal && !s.finished) loadSpark(latest, attempt, box);
    }
  }
  function spark(cls, pts, text) {
    const W = 120, H = 22;
    const tx0 = pts[0][0], tx1 = pts[pts.length - 1][0] || tx0 + 1;
    const vmax = pts.reduce((m, p) => Math.max(m, p[1]), 0) || 1;
    const d = pts.map(([t, v], i) => `${i ? "L" : "M"}${(((t - tx0) / (tx1 - tx0 || 1)) * W).toFixed(1)},${(H - 1 - (v / vmax) * (H - 3)).toFixed(1)}`).join("");
    const svg = sv("svg", { width: W, height: H, viewBox: `0 0 ${W} ${H}` });
    svg.append(sv("path", { class: cls, d }));
    return h("span", { style: { display: "inline-flex", alignItems: "center", gap: "6px" } }, svg, text);
  }

  async function writeClipboard(text) {
    if (navigator.clipboard?.writeText) {
      try { await navigator.clipboard.writeText(text); return true; } catch { /* try the fallback */ }
    }
    const focused = document.activeElement;
    const field = h("textarea", { class: "copy-field", readonly: true, tabindex: -1 });
    field.value = text;
    document.body.append(field);
    try {
      field.focus({ preventScroll: true });
      field.select();
      return document.execCommand("copy");
    } catch {
      return false;
    } finally {
      field.remove();
      focused?.focus({ preventScroll: true });
    }
  }

  function copyButton(text, label) {
    let timer;
    const button = h("button", { type: "button", class: "btn copy-btn", onclick: async () => {
      const copied = await writeClipboard(text);
      clearTimeout(timer);
      button.textContent = copied ? "Copied" : "Copy failed";
      timer = setTimeout(() => { button.textContent = label; }, 1500);
    } }, label);
    return button;
  }
  function copyRow(r, note) {
    return h("div", { class: "copy-row" }, note, copyButton(r.text, r.cut ? "Copy preview" : "Copy"));
  }

  async function loadTab(tab, a, box, signal) {
    const art = (d) => `/v1/artifacts/${d}`;
    const cutNote = (r, cap) => (r.cut ? h("p", { class: "note" }, `Showing the first ${bytes(cap)} of ${bytes(r.total)}.`) : null);
    if (tab === "gate") {
      box.append(h("div", { class: "gate-guide" }, prose(a.why)));
      if (S.scrub || !a.gate_prompt) {
        box.append(h("p", { class: "note" }, S.scrub ? "Prompt hidden while presenting." : "No stored prompt."));
        return;
      }
      const r = await fetchText(art(a.gate_prompt), RESULT_CAP, signal);
      if (signal.aborted) return;
      add(box, h("div", { class: "eyebrow" }, "Proposed instructions"),
        cutNote(r, RESULT_CAP), prose(r.text));
    } else if (tab === "result") {
      const r = await fetchText(art(a.result), RESULT_CAP, signal);
      if (signal.aborted) return;
      add(box, copyRow(r, cutNote(r, RESULT_CAP)), r.text.trim() ? prose(r.text.trim()) : h("p", { class: "note" }, "(empty answer)"));
    } else if (tab === "diff") {
      const { files, insertions, deletions, sha } = a.patch;
      const note = h("p", { class: "note", title: sha }, `${files} file${files === 1 ? "" : "s"}, +${insertions} −${deletions} · ${sha.slice(0, 16)}`);
      const tools = h("div", { class: "copy-row" }, note, copyButton(sha, "Copy SHA"));
      box.append(tools, h("p", { class: "lineage note" }));
      updateLineage(a, box);
      const r = await fetchText(art(sha), DIFF_CAP, signal);
      if (signal.aborted) return;
      tools.append(copyButton(r.text, r.cut ? "Copy preview" : "Copy diff"));
      add(box, cutNote(r, DIFF_CAP), diffView(r.text));
    } else if (tab === "log") {
      await followLog(a, box, signal, S.attempt || a.attempt);
    } else if (tab === "checks") {
      updateChecks(a, box, signal);
    } else if (tab === "files") {
      box.append(...a.files.map((f, index) => {
        const pre = h("pre", { class: "text" });
        const body = h("div", null, pre);
        const d = h("details", { class: "block" }, h("summary", null, h("span", { class: "mono grow ell" }, f.path), h("span", { class: "stat" }, bytes(f.size))), body);
        d.addEventListener("toggle", () => {
          if (!d.open || body.dataset.loaded) return;
          body.dataset.loaded = "1";
          fetchText(art(f.digest), FILE_CAP, signal).then((r) => {
            if (signal.aborted) return;
            if (r.binary) return text(pre, `Binary file, ${bytes(r.total)}.`);
            body.prepend(copyRow(r, cutNote(r, FILE_CAP)));
            if (/\.(mdx?|markdown)$/i.test(f.path)) pre.replaceWith(prose(r.text));
            else {
              pre.classList.add("code");
              fill(pre, codeParts(r.text));
            }
          }, (e) => { pre.textContent = `Could not load: ${e.message}`; });
        });
        if (!index) d.open = true;
        return d;
      }));
    } else if (tab === "messages") {
      updateMessages(a, box);
    }
  }

  // Bounded check-output scheduler: mirrors pumpLive so expanding many running
  // checks simultaneously uses at most two short non-blocking reads and never
  // starves Fleet or Run watch connections on HTTP/1.
  const checkPolls = { jobs: new Set(), pending: 0, timer: null };
  function stopCheckJob(job) {
    if (!job) return;
    checkPolls.jobs.delete(job);
    job.ctl?.abort();
    job.ctl = null;
  }
  function pumpChecks() {
    clearTimeout(checkPolls.timer);
    if (document.hidden) {
      for (const job of checkPolls.jobs) job.ctl?.abort();
      return;
    }
    const ready = [];
    for (const job of checkPolls.jobs) {
      if (job.signal.aborted || !job.details.isConnected || !job.details.open) {
        stopCheckJob(job);
        continue;
      }
      if (!job.ctl && !job.done) ready.push(job);
    }
    ready.sort((a, b) => a.next - b.next);
    for (const job of ready) {
      if (checkPolls.pending >= 2) break;
      const delay = job.next - Date.now();
      if (delay > 0) {
        checkPolls.timer = setTimeout(pumpChecks, delay);
        break;
      }
      readCheckJob(job);
    }
  }
  async function readCheckJob(job) {
    const ctl = job.ctl = new AbortController();
    const signal = AbortSignal.any([job.signal, ctl.signal, AbortSignal.timeout(6000)]);
    checkPolls.pending++;
    try {
      const url = logURL(job.attempt, "output"), cap = RESULT_CAP;
      if (!job.started) {
        const size = logSize(await logRequest(url, signal));
        job.offset = Math.max(0, size - cap);
        job.cut = size > cap;
        job.started = true;
      }
      const r = await logRequest(url, signal, job.offset, false);
      const buf = new Uint8Array(await r.arrayBuffer());
      if (signal.aborted) return;
      job.offset += buf.byteLength;
      if (buf.byteLength) {
        job.raw += job.dec.decode(buf, { stream: job.live });
        if (job.raw.length > cap) {
          job.raw = job.raw.slice(-cap);
          const nl = job.raw.indexOf("\n");
          if (nl >= 0 && nl + 1 < job.raw.length) job.raw = job.raw.slice(nl + 1);
          job.cut = true;
        }
        job.pre.textContent = (job.cut ? `… (last ${bytes(cap)})\n` : "") + displayText(job.raw);
      } else if (!job.raw) {
        job.pre.textContent = job.live ? "Running check…" : "(no output)";
      }
      if (!job.live) {
        const tail = job.dec.decode();
        if (tail) {
          job.raw += tail;
          job.pre.textContent = (job.cut ? `… (last ${bytes(cap)})\n` : "") + displayText(job.raw);
        }
        job.done = true;
      }
    } catch (e) {
      if (!job.signal.aborted && !ctl.signal.aborted) {
        if (!job.raw) job.pre.textContent = `Could not load: ${e.message}`;
        job.err = true;
      }
    } finally {
      checkPolls.pending--;
      job.ctl = null;
      if (!job.done && checkPolls.jobs.has(job)) {
        job.next = ctl.signal.aborted ? 0 : Date.now() + (job.err ? 5000 : 1500);
        job.err = false;
      } else {
        checkPolls.jobs.delete(job);
      }
      pumpChecks();
    }
  }
  document.addEventListener("visibilitychange", pumpChecks);

  // The run declares a fixed, ordered set of checks. Keep each disclosure
  // mounted while its siblings settle, including its loaded output and scroll.
  function updateChecks(a, box, signal) {
    a.checks.forEach((c, i) => {
      let d = box.children[i];
      if (!d) {
        d = h("details", { class: "block", "data-check": c.name }, h("summary"), h("p", { class: "note" }));
        box.append(d);
      }
      const version = JSON.stringify(c);
      if (d.version === version) return;
      d.version = version;
      stopCheckJob(d.checkJob);
      d.checkJob = null;
      d.checkCtl?.abort();
      d.checkCtl = null;
      const state = checkState(c);
      const active = !TERMINAL_STATES.has(c.state) && !c.lost && (state === "running" || state === "placed");
      const bad = state !== "done" && state !== "pending" && state !== "blocked" && state !== "reconnecting" && TONE[state] !== "live";
      fill(d.firstChild, checkPill(c), h("span", { class: "grow" }, c.advisory ? "Advisory" : "Required"),
        h("span", { class: "stat" }, c.exit != null ? `exit ${c.exit}` : stateWord(state)));
      const reason = d.children[1];
      reason.hidden = !c.reason;
      text(reason, c.reason || "");
      const body = h("pre", { class: "text" });
      if (d.children[2]) d.children[2].replaceWith(body);
      else d.append(body);
      d.loaded = false;
      const load = () => {
        if (!d.open || d.loaded) return;
        d.loaded = true;
        if (!c.log && !c.attempt) { body.textContent = bad ? "No log was produced." : "It has not run yet."; return; }
        if (c.log) {
          const ctl = d.checkCtl = new AbortController();
          const combined = AbortSignal.any([signal, ctl.signal]);
          fetchTailText(`/v1/artifacts/${c.log}`, RESULT_CAP, combined).then((r) => {
            if (combined.aborted) return;
            body.textContent = r.cut
              ? `… (last ${bytes(RESULT_CAP)} of ${bytes(r.total)})\n${r.text}`
              : r.text || "(no output)";
          }).catch((e) => {
            if (combined.aborted) return;
            d.loaded = false;
            body.textContent = `Could not load: ${e.message}`;
          });
          return;
        }
        const job = d.checkJob = {
          attempt: c.attempt, pre: body, details: d, signal, live: active,
          dec: new TextDecoder(), offset: 0, raw: "", cut: false, started: false, done: false, next: 0, ctl: null,
        };
        checkPolls.jobs.add(job);
        pumpChecks();
      };
      d.ontoggle = () => {
        if (d.open) load();
        else {
          stopCheckJob(d.checkJob);
          d.checkJob = null;
          d.checkCtl?.abort();
          d.checkCtl = null;
          if (active) d.loaded = false;
        }
      };
      if (bad || active) d.open = true;
      if (d.open) load();
    });
  }

  // Messages are append-only. Earlier questions can change status when the
  // Lead answers, the agent finishes or the run closes.
  const ACTIVE_STATES = new Set(["blocked", "pending", "placed", "running"]);
  function updateMessages(a, box) {
    const answered = new Set((S.page.messages || []).filter((m) => m.kind === "answer").map((m) => m.reply_to));
    const runOpen = S.page.run.status !== "closed";
    messagesOf(a).forEach((m, i) => {
      let row = box.children[i];
      if (!row) {
        row = h("div", { class: "msg", "data-message": m.id },
          h("div", { class: "msg-head" }, h("span", { class: "pill" }, m.kind),
            h("span", { class: "who" }, m.from), "→", h("span", { class: "who" }, formatRecipient(m)), when(T(m.time))),
          prose(m.body || ""));
        box.append(row);
      }
      if (m.kind !== "question") return;
      const sender = agentById(m.from);
      const recipient = agentById(m.to);
      const isOpen = runOpen && !answered.has(m.id) &&
        (!sender || ACTIVE_STATES.has(sender.state)) &&
        (!recipient || ACTIVE_STATES.has(recipient.state));
      const badge = row.querySelector(".pill");
      text(badge, isOpen ? "open question" : answered.has(m.id) ? "answered" : "unanswered");
      badge.classList.toggle("wait", isOpen);
    });
  }

  function focusTarget(box) {
    box.querySelector(".target")?.classList.remove("target");
    const row = S.message ? box.querySelector(`[data-message="${CSS.escape(S.message)}"]`)
      : S.check && box.querySelector(`[data-check="${CSS.escape(S.check)}"]`);
    if (!row) return;
    row.classList.add("target");
    if (row.tagName === "DETAILS") row.open = true;
    row.scrollIntoView({ block: "nearest" });
  }

  function updateLineage(a, box) {
    const line = box.querySelector(".lineage");
    line.hidden = !a.from?.length;
    if (line.hidden) return;
    text(line, a.includes?.length ? `Cumulative patch · includes unapplied work from ${a.includes.join(", ")}`
      : `Cumulative patch · built on ${a.from.join(", ")}`);
  }

  function diffView(text) {
    const frag = document.createDocumentFragment();
    let pre, inHunk = false;
    for (const line of text.split("\n")) {
      if (line.startsWith("diff --git ")) {
        const path = line.slice(11).replace(/^a\/(.+) b\/\1$/, "$1");
        pre = h("pre", { class: "text diff code" });
        frag.append(h("details", { class: "block diff-file", open: true },
          h("summary", null, h("span", { class: "mono ell grow", title: line }, path)), pre));
        inHunk = false;
        continue;
      }
      if (!pre) { pre = h("pre", { class: "text diff code" }); frag.append(pre); }
      if (line.startsWith("@@")) inHunk = true;
      const cls = !inHunk ? "meta" : line.startsWith("@@") ? "hunk"
        : line.startsWith("+") ? "add" : line.startsWith("-") ? "del" : "";
      if ((cls === "add" || cls === "del") && text.length <= FILE_CAP) {
        pre.append(h("span", { class: cls }, line[0], codeParts(line.slice(1))));
      } else {
        add(pre, cls ? h("span", { class: cls }, line) : line + "\n");
      }
    }
    return frag;
  }

  function logRow(ev, start) {
    const dt = Math.max(0, (T(ev.t) - start) / 1000);
    const elapsed = isNaN(dt) ? "–" : `+${Math.floor(dt / 60)}:${String(Math.floor(dt % 60)).padStart(2, "0")}`;
    const sum = ev.summary || "";
    const body = ev.tool && sum.toLowerCase().startsWith(ev.tool.toLowerCase() + ":") ? sum.slice(ev.tool.length + 1).trimStart() : sum;
    const kind = String(ev.kind || "").replace(/[^\w-]/g, "");
    const label = kind.replace("_", " ");
    return h("div", {
      class: `log-line ${kind} ${ev.error ? "err" : ""}`,
      "data-search": displayText([elapsed, label, kind, ev.tool, body, ev.file, ev.code].join(" ")).toLowerCase(),
    },
      h("span", { class: "t", title: abs(T(ev.t)) }, elapsed),
      h("span", { class: "k" }, label),
      h("div", { class: "s", title: sum }, ev.tool ? h("b", null, ev.tool) : null,
        !ev.error && (kind === "message" || kind === "result") ? prose(body) : body,
        ev.code || ev.file ? liveCode(ev.file || "", ev.code || "") : null));
  }

  // Follow one attempt even if another wins. Pause freezes the rendered
  // rows while the reader keeps a bounded backlog and a count of new events.
  async function followLog(a, box, signal, attempt) {
    const current = () => agentById(a.id)?.attempts.find((b) => b.id === attempt);
    const bar = current();
    const start = T(bar.started) || T(bar.created);
    const list = h("div", { class: "log" });
    const empty = h("p", { class: "note" });
    const counter = h("span", { class: "log-count" });
    const omitted = h("span", { class: "log-omitted", hidden: true }, "Earlier events omitted. Filters search the displayed tail.");
    const queue = [];
    let paused = false, atEnd = true, unread = 0, frame = 0;
    const pause = h("button", { type: "button", class: "btn log-pause", onclick: () => {
      if (paused) jump();
      else { paused = true; updateCount(); }
    } });
    const latest = h("button", { type: "button", class: "btn log-latest", title: "Jump to latest", onclick: jump });
    let query = "", kind = "", shown = 0, finished = false;
    function filterRow(row) {
      row.hidden = (kind && !row.matches(kind)) || !row.dataset.search.includes(query);
      if (!row.hidden) shown++;
    }
    function updateCount() {
      const total = list.childElementCount;
      counter.textContent = query || kind ? `${shown} / ${total}` : `${total} ${total === 1 ? "event" : "events"}`;
      pause.hidden = finished && !paused;
      pause.textContent = paused ? "Resume" : "Pause";
      latest.hidden = atEnd && !paused;
      latest.textContent = unread ? `↓ ${unread} new` : "↓ Latest";
      empty.hidden = shown > 0 || (!paused && queue.length > 0);
      empty.textContent = total ? "No matching events." : paused ? "Paused." : finished ? "No events were logged." : "No events yet.";
    }
    function filterRows() {
      shown = 0;
      for (const row of list.children) filterRow(row);
      updateCount();
    }
    const search = h("input", {
      type: "search", id: "logFilter", class: "filter", placeholder: "Filter log…", "aria-label": "Filter log", autocomplete: "off",
      oninput: (e) => { query = e.target.value.trim().toLowerCase(); filterRows(); },
    });
    const kinds = h("div", { class: "seg log-kinds", role: "group", "aria-label": "Log event kind" },
      [["All", ""], ["Tools", ".tool_start, .tool_end"], ["Messages", ".message, .result"], ["Errors", ".error, .err"]].map(([label, selector]) => h("button", {
        type: "button", class: selector ? "" : "on", "aria-pressed": String(!selector),
        onclick: (e) => {
          kind = selector;
          for (const button of kinds.children) {
            const active = button === e.currentTarget;
            button.classList.toggle("on", active);
            button.setAttribute("aria-pressed", String(active));
          }
          filterRows();
        },
      }, label)));
    box.append(h("div", { class: "log-toolbar" }, search, kinds, counter, pause, latest, omitted), empty, list);
    box.addEventListener("scroll", () => {
      const end = box.scrollHeight - box.scrollTop - box.clientHeight < 20;
      if (end === atEnd) return;
      atEnd = end;
      if (end && !paused) unread = 0;
      updateCount();
    }, { signal });
    function jump() {
      paused = false;
      atEnd = true;
      unread = 0;
      updateCount();
      schedule();
      box.scrollTop = box.scrollHeight;
    }
    function schedule() {
      if (queue.length && !paused && !frame) frame = requestAnimationFrame(renderBatch);
    }
    function renderBatch() {
      frame = 0;
      if (paused || signal.aborted) return;
      const frag = document.createDocumentFragment();
      for (const ev of queue.splice(0, 150)) {
        const row = logRow(ev, start);
        filterRow(row);
        frag.append(row);
      }
      while (list.childElementCount + frag.childElementCount > LOG_LINES) {
        const first = list.firstElementChild;
        if (!first.hidden) shown--;
        first.remove();
        omitted.hidden = false;
      }
      list.append(frag);
      updateCount();
      if (atEnd) box.scrollTop = box.scrollHeight;
      schedule();
    }
    function enqueue(lines) {
      // Parse newest first. Even the first response can contain many more
      // complete events than we will ever draw.
      const batch = [];
      for (let i = lines.length - 1; i >= 0; i--) {
        let ev;
        try { ev = JSON.parse(lines[i]); } catch { continue; }
        if (!ev || (ev.kind === "tool_end" && !ev.error)) continue;
        if (batch.length === LOG_LINES) { omitted.hidden = false; break; }
        batch.push(ev);
      }
      if (paused || !atEnd) unread += batch.length;
      queue.push(...batch.reverse());
      if (queue.length > LOG_LINES) {
        queue.splice(0, queue.length - LOG_LINES);
        omitted.hidden = false;
      }
      updateCount();
      schedule();
    }

    async function read(fn) {
      for (let fails = 0; ; ) {
        await whenVisible();
        signal.throwIfAborted();
        try {
          const data = await fn();
          signal.throwIfAborted();
          setConn("log", true);
          return data;
        } catch (e) {
          if (signal.aborted || (e.status >= 400 && e.status < 500)) throw e;
          setConn("log", false);
          await sleep(backoff(++fails));
        }
      }
    }
    updateCount();
    const stream = logURL(attempt, "stream");
    const tail = KiB * KiB;
    const size = await read(async () => logSize(await logRequest(stream, signal)));
    // Include the byte before the window, so skipping to the first newline
    // also works when the window happens to start on a record boundary.
    let cursor = logCursor(Math.max(0, size - tail - 1));
    if (cursor.offset) omitted.hidden = false;
    for (;;) {
      const b = current();
      const live = b && !b.finished && !b.lost;
      const lines = await read(async () => {
        const r = await logRequest(stream, signal, cursor.offset, live);
        // A background tab can fall far behind while polling is suspended.
        // Leave headroom above `tail` so normal live growth during the initial
        // tail fetch never triggers a self-cancelling loop.
        if (logSize(r) - cursor.offset > tail * 2) {
          await r.body?.cancel();
          cursor = logCursor(logSize(r) - tail - 1);
          omitted.hidden = false;
          return null;
        }
        return logLines(r, cursor, !live);
      });
      if (!lines) continue;
      enqueue(lines);
      if (!live) break;
      // The server can finish before the final run update reaches us.
      if (!lines.length) await sleep(500);
    }
    finished = true;
    updateCount();
    const end = current();
    if (!end || (!end.lost && end.outcome === "done")) return;
    const stderr = logURL(attempt, "stderr");
    const total = await read(async () => logSize(await logRequest(stderr, signal)));
    if (!total) return;
    const from = Math.max(0, total - 16 * KiB);
    const text = await read(async () => (await logRequest(stderr, signal, from)).text());
    box.append(h("details", { class: "block", open: true, style: { marginTop: "12px" } },
      h("summary", null, h("span", { class: "eyebrow" }, "stderr"), h("span", { class: "grow" }), from ? h("span", { class: "stat" }, `last ${bytes(total - from)} of ${bytes(total)}`) : null),
      h("pre", { class: "text" }, text)));
  }

  /*VIEWS*/

  // ---- Input ----------------------------------------------------------------

  $("agentSearch").addEventListener("input", applyAgentFilters);
  $("agentState").addEventListener("change", applyAgentFilters);
  $("groupAgents").addEventListener("click", toggleGroups);
  $("filterBypass").addEventListener("click", applyAgentFilters);
  document.addEventListener("scroll", e => {
    if (viewport?.box === e.target) schedule(scrollAgents);
  }, true);

  function move(d) {
    if (S.view === "nodes" || !S.order.length) return;
    let i = S.order.indexOf(S.sel);
    i = i < 0 ? (d > 0 ? 0 : S.order.length - 1) : Math.max(0, Math.min(S.order.length - 1, i + d));
    if (S.drawer) openAgent(S.order[i], S.tabSticky, {}, false, true);
    else chooseAgent(S.order[i]);
    const el = document.querySelector(`[data-id="${CSS.escape(S.sel)}"]`);
    if (el) {
      el.scrollIntoView({ block: "nearest" });
      el.focus({ preventScroll: true });
    }
  }
  function toggleRail(show) {
    const app = $("app");
    if (getComputedStyle($("rail")).position === "fixed") app.classList.toggle("rail-on", show ?? !app.classList.contains("rail-on"));
    else {
      app.classList.remove("rail-on");
      app.classList.toggle("rail-off", show == null ? !app.classList.contains("rail-off") : !show);
      store.set("rail", app.classList.contains("rail-off") ? "off" : "on");
    }
    renderTelemetryRail();
  }

  const fault = $("fault");
  $("faultClose").addEventListener("click", () => fault.close());
  fault.addEventListener("click", (e) => { if (e.target === fault) fault.close(); });
  const shortcuts = $("shortcuts");
  $("shortcutsBtn").addEventListener("click", () => shortcuts.showModal());
  $("shortcutsClose").addEventListener("click", () => shortcuts.close());
  shortcuts.addEventListener("click", (e) => { if (e.target === shortcuts) shortcuts.close(); });

  window.addEventListener("keydown", (e) => {
    if (e.defaultPrevented || $("display").open || $("fault").open || $("evidence")?.open) return;
    if (e.repeat && (e.key === "Escape" || e.key === "?")) { e.preventDefault(); return; }
    const modified = e.metaKey || e.ctrlKey || e.altKey;
    if (shortcuts.open) {
      if (e.key === "Escape" || (e.key === "?" && !modified)) { e.preventDefault(); shortcuts.close(); }
      return;
    }
    const t = e.target;
    if ((e.ctrlKey || e.metaKey) && e.key === "k" && S.page?.agents.length && S.view !== "nodes") {
      e.preventDefault();
      focusAgents();
      return;
    }
    if (t.id === "agentSearch" && e.key === "Enter") {
      e.preventDefault();
      if (S.order.length) { t.blur(); openAgent(S.order[0]); }
      return;
    }
    if (t instanceof HTMLInputElement || t instanceof HTMLTextAreaElement || t instanceof HTMLSelectElement || (t instanceof HTMLElement && t.isContentEditable)) {
      if (e.key === "Escape") {
        e.preventDefault();
        if ((t.id === "logFilter" || t.id === "filter" || t.id === "agentSearch") && t.value) {
          t.value = "";
          t.dispatchEvent(new Event("input"));
        } else t.blur();
      }
      return;
    }
    if (modified) return;
    if (historyKey(e)) { e.preventDefault(); return; }
    if (progress.open && t instanceof Node && progress.contains(t) && ["j", "k", "ArrowDown", "ArrowUp", "ArrowLeft", "ArrowRight", "Enter"].includes(e.key)) return;
    if (S.drawer && t instanceof Element && t.closest(".tabs [role=tab]") && ["ArrowLeft", "ArrowRight", "Home", "End"].includes(e.key)) return;
    const rail = $("runList");
    if (rail.contains(t) && ["j", "k", "ArrowDown", "ArrowUp", "Home", "End"].includes(e.key)) {
      const cards = [...rail.querySelectorAll(".card")];
      const i = e.key === "Home" ? 0 : e.key === "End" ? cards.length - 1 :
        cards.indexOf(t.closest(".card")) + (["j", "ArrowDown"].includes(e.key) ? 1 : -1);
      cards[i]?.focus();
      e.preventDefault();
      return;
    }
    if (S.view === "nodes" && hostKey(e.key)) { e.preventDefault(); return; }
    if (/^[1-9]$/.test(e.key)) {
      const idx = Number(e.key) - 1;
      const a = S.view === "nodes" ? S.page?.agents[idx] : agentById(S.order[idx]);
      if (a && (S.view !== "nodes" || livePanel?.layout.running.includes(a))) { e.preventDefault(); openAgent(a.id); }
      return;
    }
    const tab = { l: "log", c: "checks", d: "diff", p: "files", o: "result", m: "messages" }[e.key];
    if (tab && S.view !== "nodes" && agentById(S.sel) && tabsFor(agentById(S.sel)).some(([id]) => id === tab)) {
      e.preventDefault();
      selectTab(tab);
      return;
    }
    switch (e.key) {
      case "z": e.preventDefault(); toggleGroups(); break;
      case "u": case ",": case ".": {
        if (S.view === "nodes" || !S.page || !S.sel) return;
        const { inputs, consumers } = agentIndex(S.page);
        const ids = e.key === "u" ? [agentById(S.sel)?.parent] : (e.key === "," ? inputs : consumers).get(S.sel);
        const id = ids?.find(agentById);
        if (id) { e.preventDefault(); openAgent(id); }
        break;
      }
      case "j": case "ArrowDown": case "k": case "ArrowUp":
        if (S.view === "nodes" || !S.order.length) return;
        e.preventDefault(); move(["j", "ArrowDown"].includes(e.key) ? 1 : -1); break;
      case "ArrowLeft": case "ArrowRight": {
        const delta = e.key === "ArrowLeft" ? -1 : 1;
        if (S.drawer) { e.preventDefault(); move(delta); }
        else if (stepLive(delta)) e.preventDefault();
        break;
      }
      case "Enter":
        if (t instanceof Element && t.closest("button, a, summary")) return;
        if (S.view === "nodes" || !S.sel) return;
        e.preventDefault(); openAgent(S.sel); break;
      case "Escape":
        e.preventDefault();
        if ($("app").classList.contains("rail-on")) $("app").classList.remove("rail-on");
        else if ($("app").classList.contains("telemetry-overlay")) toggleTelemetry(false);
        else if (S.drawer) closeDrawer();
        else if (S.memberFilter) setMemberFilter("");
        else if (S.view === "nodes" && S.runId) returnToRun();
        else if (progress.open) closeProgressSheet(true);
        else if (rail.contains(t)) t.blur();
        else focusRuns();
        break;
      case "s": {
        e.preventDefault();
        const selector = $("runSort");
        sortRuns(selector.options[(selector.selectedIndex + 1) % selector.options.length].value);
        if (getComputedStyle($("rail")).display === "none") focusRuns();
        break;
      }
      case "r": e.preventDefault(); focusRuns(); break;
      case "0": e.preventDefault(); resumeFollow(true); break;
      case "f":
        e.preventDefault();
        if (S.view === "nodes") returnToRun();
        else openHosts(!rail.contains(t));
        break;
      case "a": if (S.view !== "nodes") { e.preventDefault(); nextAction(); } break;
      case "g": if (!S.drawer && toggleLiveFocus()) e.preventDefault(); break;
      case "/": e.preventDefault(); toggleRail(true); $("filter").focus(); break;
      case "v":
        e.preventDefault(); setView(({ live: "timeline", timeline: "list" })[S.view] || "live"); break;
      case "w":
        if (!S.drawer) return;
        e.preventDefault(); toggleDrawerWide(); break;
      case "t":
        if (S.view === "nodes") return;
        e.preventDefault(); toggleTelemetry(); break;
      case "[": case "]":
        if (stepItem(e.key === "[" ? -1 : 1)) e.preventDefault();
        else if (e.key === "[") { e.preventDefault(); toggleRail(); }
        break;
      case "?": e.preventDefault(); shortcuts.showModal(); break;
      default: return;
    }
  }, true);

  function focusRuns() {
    toggleRail(true);
    ($("runList").querySelector(".card.on") || $("runList").querySelector(".card") || $("filter")).focus();
  }
  $("filter").addEventListener("input", e => { S.filter = e.target.value; renderRail(); syncInsights(); });
  $("filter").addEventListener("keydown", e => {
    if (e.key === "ArrowDown" || e.key === "Enter") {
      e.preventDefault();
      const first = $("runList").querySelector(".card");
      if (e.key === "Enter") first?.click();
      else first?.focus();
    }
  });
  $("runSort").addEventListener("change", e => sortRuns(e.target.value));
  $("repoFilter")?.addEventListener("change", e => setRepoFilter(e.target.value));
  $("scopeSeg").addEventListener("click", (e) => { const s = e.target.closest("button"); if (s) setScope(s.dataset.scope); });
  $("viewSeg").addEventListener("click", (e) => { const b = e.target.closest("button"); if (b) setView(b.dataset.view); });
  $("railBtn").addEventListener("click", () => toggleRail());
  $("telemetryBtn").addEventListener("click", () => toggleTelemetry());
  $("telemetryScrim").addEventListener("click", () => toggleTelemetry(false));
  $("resume").addEventListener("click", () => resumeFollow(true));
  document.addEventListener("click", e => {
    if ($("app").classList.contains("rail-on") && !e.target.closest("#rail, #railBtn")) $("app").classList.remove("rail-on");
    if ($("app").classList.contains("telemetry-overlay") && !e.target.closest("#telemetryRail, #telemetryBtn")) toggleTelemetry(false);
  });
  $("clusterBox").addEventListener("click", () => {
    if (S.view === "nodes" && !S.hostOnly && S.runId) returnToRun();
    else openHosts(false);
    $("app").classList.remove("rail-on");
  });

  document.documentElement.dataset.theme = store.get("theme", "dark");
  document.addEventListener("visibilitychange", syncInsights);
  $("rail").addEventListener("focusin", syncInsights);
  $("rail").addEventListener("focusout", () => queueMicrotask(syncInsights));
  shortcuts.addEventListener("close", syncInsights);
  fault.addEventListener("close", syncInsights);
  displaySettings();
  applyDrawerLayout();
  if (store.get("rail", "on") === "off") $("app").classList.add("rail-off");

  const top = document.querySelector(".top");
  new ResizeObserver(() => {
    const hPx = top.offsetHeight + "px";
    $("main").style.setProperty("--top-h", hPx);
    $("app").style.setProperty("--top-h", hPx);
  }).observe(top);
  new ResizeObserver(() => {
    if (getComputedStyle($("rail")).position !== "fixed") $("app").classList.remove("rail-on");
    renderTelemetryRail();
    if (axis) drawEdges();
  }).observe($("body"));
  window.addEventListener("resize", () => {
    schedule(renderTelemetryRail);
    if (S.page?.groups) schedule(renderAttn);
  });
  setInterval(() => { if (!document.hidden) schedule(renderRun); }, 30000);

  window.addEventListener("popstate", restoreURL);
  async function start() {
    // Learn aliases before painting the first title in presentation mode.
    if (S.scrub) await refreshNodes();
    restoreURL();
    railLoop();
    nodesLoop();
  }
  start();
})();
