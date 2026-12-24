  // ---- Multi-Lead Ownership Attribution ------------------------------------

  const LEAD_COLORS = ["var(--lead-0)", "var(--lead-1)", "var(--lead-2)", "var(--lead-3)", "var(--lead-4)"];

  function memberName(actor, primary = "") {
    if (!actor || typeof actor !== "string") return "";
    if (actor === "lead") return primary || "lead";
    if (actor.startsWith("lead:")) return actor.slice(5);
    return "";
  }

  function ownerMap(p) {
    const map = new Map();
    if (!p?.run) return map;
    const index = agentIndex(p);
    if (index.owners) return index.owners;
    index.owners = map;
    const primary = p.run.primary || "";
    const add = (id, isPrimary = false, status = "") => {
      if (!id) return;
      if (!map.has(id)) {
        const idx = isPrimary ? 0 : (map.size === 0 && primary ? 1 : map.size);
        map.set(id, { id, primary: isPrimary, status, count: 0, color: LEAD_COLORS[idx % LEAD_COLORS.length] });
      }
    };
    const members = [...(p.run.members || [])].sort((a, b) => Number(!!b.primary) - Number(!!a.primary));
    for (const m of members) add(m.id, !!m.primary, m.status || "active");
    const byId = index.byId;
    const resolveLead = (a) => {
      let cur = a;
      const seen = new Set();
      while (cur && !seen.has(cur.id)) {
        seen.add(cur.id);
        const direct = memberName(cur.by || cur.proposed_by, primary);
        if (direct) return direct;
        cur = cur.parent ? byId.get(cur.parent) : null;
      }
      return "";
    };
    for (const a of p.agents || []) {
      const id = resolveLead(a);
      if (!id) continue;
      add(id, id === primary);
      map.get(id).count++;
    }
    return map;
  }

  function multiLead(p) {
    if (!p?.run) return false;
    if ((p.run.members || []).length > 1) return true;
    return ownerMap(p).size > 1;
  }

  function agentOwner(p, a, owners = ownerMap(p)) {
    if (!p || !a || owners.size <= 1) return null;
    const primary = p.run?.primary || "";
    const { byId } = agentIndex(p);
    let cur = a;
    const seen = new Set();
    while (cur && !seen.has(cur.id)) {
      seen.add(cur.id);
      const id = memberName(cur.by || cur.proposed_by, primary);
      if (id && owners.has(id)) return owners.get(id);
      cur = cur.parent ? byId.get(cur.parent) : null;
    }
    return null;
  }

  function setOwnerVar(el, color) {
    if (!el?.style) return;
    if (color) {
      if (el.style.setProperty) el.style.setProperty("--owner-col", color);
      else el.style["--owner-col"] = color;
    } else {
      if (el.style.removeProperty) el.style.removeProperty("--owner-col");
      else delete el.style["--owner-col"];
    }
  }

  function applyMemberFocus() {
    const target = S.memberHover || S.memberFilter || "";
    for (const el of document.querySelectorAll("[data-owner]")) {
      const own = el.dataset.owner || "";
      el.classList.toggle("owner-dim", !!target && own !== target);
      el.classList.toggle("owner-hi", !!target && own === target);
    }
    for (const chip of document.querySelectorAll("#membersStrip .member-chip[data-member]")) {
      const on = S.memberFilter === chip.dataset.member;
      chip.classList.toggle("on", on);
      chip.setAttribute("aria-pressed", String(on));
    }
  }

  // ---- Right Telemetry Rail, Slot Squares & Timeline Instrumentation -------

  const clientHostHistory = new Map(); // fallback in-memory ring when server history is sparse
  const MAX_CLIENT_SAMPLES = 120;

  function recordClientNodeSamples(nodes) {
    if (!Array.isArray(nodes)) return;
    const at = new Date(now()).toISOString();
    for (const n of nodes) {
      if (!reporting(n) || !n.host) continue;
      let list = clientHostHistory.get(n.id);
      if (!list) { list = []; clientHostHistory.set(n.id, list); }
      const ht = n.host;
      let gpuPct = 0, hasGPU = false, vramUsed = 0, vramTotal = 0;
      for (const g of ht.gpus || []) {
        vramUsed += g.mem_used_mib || 0;
        vramTotal += g.mem_total_mib || 0;
        if (Number.isFinite(g.utilization)) {
          if (!hasGPU || g.utilization > gpuPct) gpuPct = g.utilization;
          hasGPU = true;
        }
      }
      const sample = {
        t: at,
        cpu_pct: hasCPU(ht) ? Math.round(Math.min(100, Math.max(0, ht.cpu_used_cores / ht.cpu_cores * 100))) : -1,
        mem_pct: hasRAM(ht) ? Math.round(Math.min(100, Math.max(0, ht.mem_used_mib / ht.mem_total_mib * 100))) : -1,
        gpu_pct: gpuPct,
        has_gpu: hasGPU,
        vram_used_mib: vramUsed,
        vram_total_mib: vramTotal,
        busy_slots: occupied(n),
      };
      const prev = list[list.length - 1];
      if (!prev || T(sample.t) - T(prev.t) >= 1800) {
        list.push(sample);
        if (list.length > MAX_CLIENT_SAMPLES) list.splice(0, list.length - MAX_CLIENT_SAMPLES);
      }
    }
  }

  function nodeSamplesFor(n) {
    if (n.history?.length) return n.history;
    return clientHostHistory.get(n.id) || [];
  }

  // Decide whether the right Telemetry Rail is hidden, docked, or an overlay.
  function telemetryMode() {
    if (S.view === "nodes" || S.telemetry === "off") return "hidden";
    const railOff = $("app").classList.contains("rail-off") || getComputedStyle($("rail")).position === "fixed";
    const w = window.innerWidth;
    const dockThreshold = S.view === "list"
      ? (railOff ? 1280 : 1560)
      : S.view === "live"
        ? (railOff ? 1360 : 1520)
        : (railOff ? 1240 : 1520);
    if (S.telemetry === "on") {
      return w >= dockThreshold ? "docked" : "overlay";
    }
    // "auto": dock automatically when wide screen gives generous headroom.
    return w >= dockThreshold ? "docked" : "hidden";
  }

  function syncTelemetryLayout() {
    const app = $("app"), rail = $("telemetryRail"), scrim = $("telemetryScrim"), btn = $("telemetryBtn");
    if (!rail || !btn) return "hidden";
    const mode = telemetryMode();
    const visible = mode !== "hidden" && !(S.drawer && S.view !== "live");
    rail.hidden = !visible;
    if (scrim) scrim.hidden = !(visible && mode === "overlay");
    app.classList.toggle("telemetry-docked", visible && mode === "docked");
    app.classList.toggle("telemetry-overlay", visible && mode === "overlay");
    btn.hidden = S.view === "nodes";
    btn.classList.toggle("on", visible);
    btn.setAttribute("aria-pressed", String(visible));
    return visible ? mode : "hidden";
  }

  function toggleTelemetry(force) {
    if (S.view === "nodes") return;
    const rail = $("telemetryRail");
    const cur = rail ? !rail.hidden : telemetryMode() !== "hidden";
    const next = force ?? !cur;
    S.telemetry = next ? "on" : "off";
    store.set("telemetry", S.telemetry);
    if (next && S.drawer && S.view !== "live") {
      closeDrawer();
      return;
    }
    renderTelemetryRail();
    if (axis) { drawRuler(); drawEdges(); }
  }

  function highlightSlotAgent(id, on) {
    if (!id) return;
    for (const el of document.querySelectorAll(`[data-id="${CSS.escape(id)}"], .live-tile[data-agent="${CSS.escape(id)}"]`)) {
      el.classList.toggle("slot-hi", on);
    }
  }

  function nodeSlotStrip(n) {
    // Match the scheduler's occupied(n) slot count 1:1: include only actively
    // executing agents and live check attempts running on this node.
    const busy = reporting(n) ? occupied(n) : 0;
    const items = [];
    const limit = Math.min(12, busy);
    for (const a of S.page?.agents || []) {
      if (items.length >= limit) break;
      if (a.executing && a.node === n.id) {
        const detail = a.activity?.doing || stateLabel(a);
        items.push({ id: a.id, cls: "slot-live", tip: `${a.id} · ${detail}` + (a.token_reported || a.tokens ? ` · ${tokenText(a)} tok` : "") });
      }
    }
    for (const a of S.page?.agents || []) {
      if (items.length >= limit) break;
      for (const c of a.checks || []) {
        if (items.length >= limit) break;
        if (c.node === n.id) {
          items.push({ id: a.id, check: c.name, cls: "slot-check", tip: `${a.id} · check ${c.name}` });
        }
      }
    }
    while (items.length < limit) {
      items.push({ cls: "slot-other", tip: "Occupied by another run" });
    }
    const cap = n.info?.max_tasks > 0 ? n.info.max_tasks : Math.max(busy, 1);
    const show = Math.min(12, Math.max(cap, busy));
    const squares = [];
    for (let i = 0; i < Math.min(show, 12); i++) {
      const it = items[i];
      if (it?.id) {
        squares.push(h("button", {
          type: "button",
          class: `slot-sq ${it.cls}`,
          title: it.tip,
          "aria-label": it.tip,
          onmouseenter: () => highlightSlotAgent(it.id, true),
          onmouseleave: () => highlightSlotAgent(it.id, false),
          onclick: () => {
            if (it.check) openAgent(it.id, "checks", { check: it.check });
            else if (S.view === "live" && S.sel !== it.id) chooseAgent(it.id);
            else openAgent(it.id);
          },
        }));
      } else if (it) {
        squares.push(h("span", { class: `slot-sq ${it.cls}`, title: it.tip }));
      } else {
        squares.push(h("span", { class: "slot-sq", title: "Free slot" }));
      }
    }
    if (cap > 12) squares.push(h("span", { class: "slot-more" }, `+${cap - 12}`));
    return h("div", { class: "slot-grid", "aria-label": `${n.id} slots ${hostSlots(n)}` }, squares);
  }

  function renderTelemetryNode(n) {
    const state = nodeState(n), online = reporting(n), ht = n.host;
    const cards = online ? (ht?.gpus || []) : [];
    const model = hostModel(n, false);
    const prio = n.info?.priority ? h("span", { class: "tr-prio", title: `Scheduler priority ${n.info.priority}` }, `p${n.info.priority}`) : null;
    const gpuEls = cards.slice(0, 2).map(g => {
      const short = (g.name || "").replace(/^NVIDIA (GeForce )?/, "").replace(/ Workstation Edition$/, "").replace(/ Blackwell Max-Q$/, "");
      const label = [`GPU ${g.index}`, short].filter(Boolean).join(" ");
      const sensors = [];
      if (Number.isFinite(g.power_watts)) sensors.push(`${Math.round(g.power_watts)}W`);
      if (Number.isFinite(g.temperature_c)) sensors.push(`${g.temperature_c}°C`);
      return h("div", { class: "tr-gpu", title: [label, gpuLoad(g), "VRAM " + vram(g), ...sensors].join(" · ") },
        h("div", { class: "tr-gpu-top" }, h("span", { class: "ell" }, label), h("span", null, gpuLoad(g))),
        Number.isFinite(g.utilization) ? meterBar(g.utilization, 100) : null,
        h("div", { class: "tr-gpu-sub" }, h("span", null, "VRAM " + vram(g)), sensors.length ? h("span", null, sensors.join(" · ")) : null));
    });
    const meters = [];
    if (online && hasCPU(ht)) {
      meters.push(h("div", { class: "tr-meter", title: `CPU ${ht.cpu_used_cores.toFixed(1)}/${fmtCores(ht.cpu_cores)} cores` },
        h("span", { class: "tr-meter-k" }, "CPU"),
        meterBar(ht.cpu_used_cores, ht.cpu_cores),
        h("span", { class: "tr-meter-v" }, hostPercent(ht.cpu_used_cores, ht.cpu_cores))));
    }
    if (online && hasRAM(ht)) {
      meters.push(h("div", { class: "tr-meter", title: `RAM ${mib(ht.mem_used_mib)} / ${mib(ht.mem_total_mib)}` },
        h("span", { class: "tr-meter-k" }, "RAM"),
        meterBar(ht.mem_used_mib, ht.mem_total_mib),
        h("span", { class: "tr-meter-v" }, mibPairShort(ht.mem_used_mib, ht.mem_total_mib))));
    }
    return h("div", { class: "tr-node", "data-node": n.id },
      h("div", { class: "tr-node-top", title: `${n.id} · ${state} · ${hostSlots(n)} slots` },
        dot(hostTone[state], "sm"),
        h("span", { class: "ell" }, n.id),
        prio,
        h("span", { class: "tr-node-meta" }, online && state === "ready" ? hostSlots(n) : state)),
      online ? nodeSlotStrip(n) : null,
      gpuEls,
      cards.length > 2 ? h("div", { class: "tr-sub" }, `+${cards.length - 2} more GPUs`) : null,
      meters,
      requestLine(model));
  }

  function renderTelemetryRail() {
    const mode = syncTelemetryLayout();
    const rail = $("telemetryRail");
    if (!rail || mode === "hidden") return;
    const p = S.page, ns = S.nodes || [];
    const sections = [
      h("div", { class: "tr-head" },
        h("span", { class: "eyebrow" }, "Telemetry"),
        h("button", { type: "button", class: "icon-btn", title: "Hide telemetry rail (t)", "aria-label": "Hide telemetry rail", onclick: () => toggleTelemetry(false) }, "×")),
    ];

    if (p) {
      const totals = p.run.totals || {};
      const u = totals.usage;
      const cachePct = cachedInputPct(u);
      const tokRows = [];
      if (u?.input_tokens) tokRows.push(["uncached in", count(u.input_tokens)]);
      if (u?.cache_read_tokens) tokRows.push(["cache read", count(u.cache_read_tokens)]);
      if (u?.cache_write_tokens) tokRows.push(["cache write", count(u.cache_write_tokens)]);
      if (u?.output_tokens) tokRows.push(["output", count(u.output_tokens), "hi"]);
      tokRows.push(["elapsed", elapsed(p)]);
      if (totals.cpu_seconds > 0) tokRows.push(["run CPU", cpu(totals.cpu_seconds)]);
      if (totals.peak_memory_mib > 0) tokRows.push(["peak RAM", mib(totals.peak_memory_mib)]);

      sections.push(h("section", { class: "tr-sec", "aria-label": "Token throughput" },
        h("div", { class: "tr-sec-head" }, h("span", { class: "eyebrow" }, "Tokens")),
        h("div", { class: "tr-hero", title: tokenHint(totals, true) },
          h("span", { class: "tr-big" }, tokenText(totals))),
        h("div", { class: "tr-sub" },
          cachePct != null ? [h("span", { class: "ok" }, `${cachePct}% cached input`), " · total processed"] : "total processed"),
        h("div", { class: "tr-kv" }, tokRows.flatMap(([k, v, cls]) => [
          h("span", { class: "tr-k" }, k),
          h("span", { class: `tr-v ${cls || ""}` }, v),
        ]))));

      const agents = p.agents || [];
      const running = agents.filter(a => a.executing).length;
      const waiting = agents.filter(a => !a.settled && !a.executing && ["queued", "waiting", "question", "blocked", "held", "gate", "reconnecting"].includes(a.display_state)).length;
      const checking = agents.filter(a => a.display_state === "checking").length;
      const done = agents.filter(a => a.state === "done").length;
      const failed = agents.filter(a => ["failed", "timed_out", "oom", "input_conflict"].includes(a.state)).length;
      const cancelled = agents.filter(a => a.state === "cancelled" || a.state === "stopped").length;
      const attn = (p.attention || []).length;
      const ct = clusterTotals(S.nodesStale ? null : ns);
      const workerRows = [
        ["total agents", String(agents.length)],
        waiting ? ["waiting / queued", String(waiting), "warn"] : null,
        checking ? ["checks active", String(checking), "live"] : null,
        done ? ["done", String(done), "ok"] : null,
        failed ? ["failed", String(failed), "bad"] : null,
        cancelled ? ["cancelled", String(cancelled)] : null,
        attn ? ["needs attention", String(attn), "warn"] : null,
      ].filter(Boolean);

      const heroVal = running || checking || waiting || agents.length;
      const heroTone = running || checking ? " live" : waiting ? "" : failed ? " bad" : "";
      const heroSub = running
        ? h("span", { class: "live" }, "executing")
        : checking
          ? h("span", { class: "live" }, "checking")
          : waiting
            ? h("span", { class: "warn" }, "waiting")
            : failed
              ? h("span", { class: "bad" }, `${failed} failed`)
              : agents.length ? "settled" : "no agents";

      sections.push(h("section", { class: "tr-sec", "aria-label": "Workers" },
        h("div", { class: "tr-sec-head" }, h("span", { class: "eyebrow" }, "Workers")),
        h("div", { class: "tr-hero" },
          h("span", { class: `tr-big${heroTone}` }, String(heroVal))),
        h("div", { class: "tr-sub" },
          [heroSub, ct.online ? ` · ${ct.slots} fleet slots` : ""]),
        h("div", { class: "tr-kv" }, workerRows.flatMap(([k, v, cls]) => [
          h("span", { class: "tr-k" }, k),
          h("span", { class: `tr-v ${cls || ""}` }, v),
        ]))));
    }

    const activeSet = new Set(runNodes().map(n => n.id));
    const orderedNodes = [...ns].sort((a, b) => Number(activeSet.has(b.id)) - Number(activeSet.has(a.id)) || a.id.localeCompare(b.id));
    sections.push(h("section", { class: "tr-sec", "aria-label": "Nodes" },
      h("div", { class: "tr-sec-head" },
        h("span", { class: "eyebrow" }, "Nodes"),
        h("button", { type: "button", class: "link", onclick: () => openHosts(false) }, "Fleet →")),
      S.nodesStale ? h("div", { class: "tr-sub" }, h("span", { class: "warn" }, "Stale · reconnecting")) : null,
      !S.nodesStale && !orderedNodes.length ? h("div", { class: "tr-sub" }, "No nodes reporting") : null,
      !S.nodesStale ? orderedNodes.map(renderTelemetryNode) : null));

    fill(rail, sections);
  }

  // ---- Timeline Controls, Phase Segments, Markers & Hardware Track ---------

  const TL_WINDOWS = [["60", "1m"], ["300", "5m"], ["900", "15m"], ["full", "Full"]];
  const TL_LEGEND = [
    ["var(--p-preparing)", "Prep"],
    ["var(--p-thinking)", "Think"],
    ["var(--p-tool)", "Tool"],
    ["var(--p-writing)", "Write"],
    ["var(--p-waiting)", "Wait"],
    ["var(--s-failed)", "Fail"],
  ];

  function createTimelineBar() {
    const winSeg = h("div", { class: "seg", role: "group", "aria-label": "Timeline window" },
      TL_WINDOWS.map(([val, lbl]) => h("button", {
        type: "button",
        "data-win": val,
        onclick: () => {
          S.tlWindow = val;
          renderRun();
        },
      }, lbl)));
    const pauseBtn = h("button", {
      type: "button",
      class: "btn tl-pause",
      id: "tlPause",
      title: "Pause or resume live timeline",
      onclick: () => {
        S.tlPaused = !S.tlPaused;
        S.tlFrozenAt = S.tlPaused ? now() : 0;
        renderRun();
      },
    }, "||");
    return h("div", { class: "tl-bar", id: "tlBar" },
      h("div", { class: "tl-legend", "aria-label": "Phase legend" },
        TL_LEGEND.map(([col, lbl]) => h("span", { class: "tl-key" },
          h("span", { class: "tl-sw", style: { background: col } }), lbl))),
      h("div", { class: "tl-tools" }, winSeg, pauseBtn));
  }

  function updateTimelineBar(bar, live) {
    if (!bar) return;
    for (const b of bar.querySelectorAll("[data-win]")) {
      const on = b.dataset.win === S.tlWindow;
      b.classList.toggle("on", on);
      b.setAttribute("aria-pressed", String(on));
    }
    const pauseBtn = bar.querySelector("#tlPause");
    if (pauseBtn) {
      pauseBtn.hidden = !live && !S.tlPaused;
      pauseBtn.classList.toggle("paused", S.tlPaused);
      pauseBtn.setAttribute("aria-pressed", String(S.tlPaused));
      text(pauseBtn, S.tlPaused ? "▶ Paused" : "||");
    }
  }

  // Render phase sub-segments inside an attempt span button.
  function renderPhaseSegments(el, s, nowT) {
    const phases = s.phases;
    if (!phases?.length || !axis) {
      if (el.firstElementChild?.classList.contains("seg-track")) el.firstElementChild.remove();
      return;
    }
    const spanStart = Math.max(s.t0, axis.t0);
    const spanEnd = Math.min(s.t1 == null ? nowT : s.t1, axis.t1);
    const x0 = axis.at(spanStart), x1 = axis.at(spanEnd);
    const spanW = x1 - x0;
    if (spanW <= 0) {
      if (el.firstElementChild?.classList.contains("seg-track")) el.firstElementChild.remove();
      return;
    }
    let track = el.firstElementChild;
    if (!track || !track.classList.contains("seg-track")) {
      track = h("span", { class: "seg-track", "aria-hidden": "true" });
      el.replaceChildren(track);
    }
    const frag = [];
    for (const ph of phases) {
      const ps = T(ph.start), pe = ph.end ? T(ph.end) : (s.t1 == null ? nowT : s.t1);
      if (isNaN(ps) || isNaN(pe)) continue;
      const a = Math.max(ps, spanStart), b = Math.min(pe, spanEnd);
      if (b <= a) continue;
      const lx = (axis.at(a) - x0) / spanW;
      const rx = (axis.at(b) - x0) / spanW;
      if (rx - lx <= 0.001) continue;
      frag.push(h("i", {
        class: `pseg p-${ph.phase || "writing"}`,
        style: { left: pct(lx), width: pct(rx - lx) },
      }));
    }
    track.replaceChildren(...frag);
  }

  // Collect clickable anomaly/event markers for one agent row.
  function laneMarkers(p, a, nowT, compact) {
    const out = [];
    for (const b of a.attempts || []) {
      const errs = b.tool_errors || (b.id === a.attempt ? a.tool_errors : 0) || 0;
      const start = T(b.started || b.created);
      const end = T(b.finished || b.lost_at) || (a.settled ? T(a.cancelled || b.started || b.created) : nowT);
      if (errs > 0 && !isNaN(end)) {
        out.push({
          id: `err:${b.id}`,
          cls: "err",
          t: end,
          live: !b.finished && !b.lost_at && !a.settled,
          label: compact ? "!" : String(errs),
          tip: `${errs} tool error${errs === 1 ? "" : "s"} on attempt ${b.n} — click for log`,
          action: () => openAgent(a.id, "log", { attempt: b.id }),
        });
      }
      if (!compact && b.n > 1 && !isNaN(start)) {
        out.push({
          id: `retry:${b.id}`,
          cls: "retry",
          t: start,
          label: `↺${b.n}`,
          tip: `Retry #${b.n}${b.cause ? ` (${b.cause})` : ""} — click for log`,
          action: () => openAgent(a.id, "log", { attempt: b.id }),
        });
      }
    }
    for (const m of agentIndex(p).questions.get(a.id) || []) {
      const mt = T(m.time);
      if (!isNaN(mt)) {
        out.push({
          id: `ask:${m.id}`,
          cls: "ask",
          t: mt,
          label: "?",
          tip: `Question to ${formatRecipient(m)} — click for messages`,
          action: () => openAgent(a.id, "messages", { message_id: m.id }),
        });
      }
    }
    for (const c of a.checks || []) {
      const st = checkState(c);
      if (["failed", "timed_out", "oom", "lost"].includes(st)) {
        const ct = T(c.finished || c.lost_at || c.started);
        if (!isNaN(ct)) {
          out.push({
            id: `chk:${c.name}`,
            cls: "chk",
            t: ct,
            label: "✗",
            tip: `Check ${c.name} ${stateWord(st)} — click for checks`,
            action: () => openAgent(a.id, "checks", { check: c.name }),
          });
        }
      }
    }
    // Filter to active time axis window and nudge nearby markers apart slightly.
    const visible = out.filter(m => m.t >= axis.t0 && m.t <= axis.t1);
    visible.sort((x, y) => x.t - y.t);
    let lastX = -1;
    for (const m of visible) {
      let x = axis.at(m.t);
      // Keep live tool-error pills slightly clear of the pulsing live dot and now-line.
      if (m.live && x > 0.94) x = Math.max(0.02, x - 0.024);
      if (lastX >= 0 && x - lastX < 0.024) x = Math.min(0.99, lastX + 0.024);
      m.x = Math.min(0.99, Math.max(0.01, x));
      lastX = m.x;
    }
    return visible;
  }

  // Render the collapsible time-aligned Nodes & GPUs correlation strip below
  // the full Timeline stage, sharing the exact same axis.at(t) coordinate space.
  function renderTimelineHardware(hostBox) {
    if (!hostBox) return;
    if (S.nodesStale || !axis) {
      hostBox.hidden = true;
      hostBox.replaceChildren();
      return;
    }
    const entries = [];
    for (const n of S.nodes || []) {
      if (!reporting(n)) continue;
      const samples = nodeSamplesFor(n).filter(s => {
        const ts = T(s.t);
        return !isNaN(ts) && ts >= axis.t0 - 10000 && ts <= axis.t1 + 10000;
      });
      if (samples.length) entries.push({ n, samples });
    }
    hostBox.hidden = !entries.length;
    if (hostBox.hidden) { hostBox.replaceChildren(); return; }

    const activeSet = new Set(runNodes().map(n => n.id));
    entries.sort((a, b) => Number(activeSet.has(b.n.id)) - Number(activeSet.has(a.n.id)) || a.n.id.localeCompare(b.n.id));
    const rowsEl = S.tlHwOpen ? h("div", { class: "hw-rows" }, entries.map(({ n, samples }) => {
      const svg = sv("svg", { viewBox: "0 0 1000 22", preserveAspectRatio: "none", "aria-hidden": "true" });
      const cpuPts = [];
      const barW = samples.length > 1 ? Math.max(4, Math.min(18, 900 / Math.max(samples.length, 20))) : 12;
      for (const s of samples) {
        const x = axis.at(T(s.t)) * 1000;
        if (s.has_gpu && s.gpu_pct > 0) {
          const bh = Math.max(2, (s.gpu_pct / 100) * 20);
          svg.append(sv("rect", {
            x: (x - barW / 2).toFixed(1),
            y: (22 - bh).toFixed(1),
            width: barW.toFixed(1),
            height: bh.toFixed(1),
            rx: "1",
            fill: "var(--s-running)",
            "fill-opacity": "0.72",
          }));
        }
        if (s.cpu_pct >= 0) {
          const cy = 21 - (s.cpu_pct / 100) * 19;
          cpuPts.push(`${x.toFixed(1)},${cy.toFixed(1)}`);
        }
      }
      if (cpuPts.length >= 2) {
        svg.append(sv("polyline", {
          points: cpuPts.join(" "),
          fill: "none",
          stroke: "var(--s-waiting)",
          "stroke-width": "1.6",
          "vector-effect": "non-scaling-stroke",
        }));
      } else if (cpuPts.length === 1) {
        const [cx, cy] = cpuPts[0].split(",");
        svg.append(sv("circle", { cx, cy, r: "2.2", fill: "var(--s-waiting)" }));
      }
      const latest = samples[samples.length - 1];
      // Prefer live host readings when showing the live edge so the correlation
      // strip agrees exactly with the docked Telemetry Rail beside it.
      const liveEdge = axis.live && !S.tlPaused;
      let gpuRight = latest?.has_gpu ? latest.gpu_pct : null;
      let cpuRight = latest && latest.cpu_pct >= 0 ? latest.cpu_pct : null;
      if (liveEdge && n.host) {
        const gpus = (n.host.gpus || []).filter(g => Number.isFinite(g.utilization));
        if (gpus.length) gpuRight = Math.max(...gpus.map(g => g.utilization));
        if (hasCPU(n.host)) cpuRight = Math.round(Math.min(100, Math.max(0, n.host.cpu_used_cores / n.host.cpu_cores * 100)));
      }
      const tip = latest
        ? `${n.id} · ${samples.length} sample${samples.length === 1 ? "" : "s"} in view` +
          (gpuRight != null ? ` · GPU ${gpuRight}%` : "") +
          (cpuRight != null ? ` · CPU ${cpuRight}%` : "") +
          (latest.mem_pct >= 0 ? ` · RAM ${latest.mem_pct}%` : "")
        : n.id;
      const lane = h("div", { class: "hw-lane", title: tip }, svg);
      for (const q of axis.pieces.filter(q => q.gap)) {
        lane.append(h("div", { class: "gap-seam", style: { left: pct(q.x0), width: pct(q.x1 - q.x0) } }));
      }
      return h("div", { class: "hw-row" },
        h("div", { class: "hw-label", title: `${n.id} · ${hostSlots(n)} slots` },
          dot(hostTone[nodeState(n)], "sm"),
          h("span", { class: "ell" }, n.id)),
        lane,
        h("div", { class: "hw-right" },
          gpuRight != null ? h("span", { class: "gpu-v" }, `GPU ${gpuRight}%`) : null,
          cpuRight != null ? h("span", { class: "cpu-v" }, `CPU ${cpuRight}%`) : null));
    })) : null;

    fill(hostBox,
      h("button", {
        type: "button",
        class: "hw-head",
        "aria-expanded": String(S.tlHwOpen),
        onclick: () => {
          S.tlHwOpen = !S.tlHwOpen;
          store.set("tl-hw", S.tlHwOpen ? "1" : "0");
          renderTimelineHardware(hostBox);
        },
      },
        h("span", { class: "hw-chev", "aria-hidden": "true" }, S.tlHwOpen ? "▾" : "▸"),
        h("span", { class: "eyebrow" }, "Nodes & GPUs"),
        h("span", { class: "hw-head-meta ell" }, `${entries.length} ${entries.length === 1 ? "host" : "hosts"} · aligned to run axis`),
        h("span", { class: "hw-legend" },
          h("span", { class: "tl-key" }, h("span", { class: "tl-sw", style: { background: "var(--s-running)" } }), "GPU"),
          h("span", { class: "tl-key" }, h("span", { class: "tl-sw", style: { background: "var(--s-waiting)" } }), "CPU"))),
      rowsEl);
  }
