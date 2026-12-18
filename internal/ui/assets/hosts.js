  // ---- Hosts and request capacity ------------------------------------------

  // Keep a placement for three seconds through a handoff. Repainting never
  // extends a deadline. Closing, settling or changing runs clears it at once.
  const placements = new Map();
  let hostRun = "", hostCursor = "", hostExpiry;

  function syncHosts(at = Date.now()) {
    if (hostExpiry) clearTimeout(hostExpiry);
    hostExpiry = null;
    const p = S.page, id = p?.run?.id || "";
    if (id !== hostRun || S.view !== "nodes") hostCursor = "";
    if (id !== hostRun) placements.clear();
    hostRun = id;
    if (!id || p.run.status === "closed" || !p.agents.some(a => !a.settled)) {
      placements.clear();
      return;
    }
    const current = new Set();
    if (!disconnected.has("run")) for (const a of p.agents) {
      if (a.executing && a.node) current.add(a.node);
      // Checks have independent placement. Their node is live-only.
      for (const c of a.checks || []) if (c.node) current.add(c.node);
    }
    for (const [node, until] of placements) {
      if (current.has(node)) continue;
      if (!until) placements.set(node, at + 3000);
      else if (at >= until) placements.delete(node);
    }
    for (const node of current) placements.set(node, 0);
    // A quiet run may not produce another event for a long time. Repaint
    // at the earliest expiry without starting another poll.
    const deadlines = [...placements.values()].filter(Boolean);
    if (deadlines.length) hostExpiry = setTimeout(() => schedule(renderRun), Math.min(...deadlines) - at);
  }

  function runNodes() {
    const byID = new Map((S.nodes || []).map(n => [n.id, n]));
    return [...placements.keys()].sort().map(id => byID.get(id) || { id, state: "awaiting reading", info: {} });
  }

  function nodeState(n) {
    if (n.state === "ready" && n.info?.problems?.length) return "unhealthy";
    if (n.state === "ready" && n.updating) return "updating";
    return n.state;
  }
  const hostTone = { ready: "ok", draining: "warn", updating: "warn", unhealthy: "bad", offline: "bad" };
  const reporting = n => n.state !== "offline" && n.state !== "awaiting reading";
  const occupied = n => Math.max(0, (n.attempts || 0) - (n.waiting || 0));
  const hostSlots = n => reporting(n) ? `${occupied(n)}/${n.info.max_tasks || "∞"}` : "—";
  const hasCPU = ht => ht?.cpu_cores > 0 && Number.isFinite(ht.cpu_used_cores);
  const hasRAM = ht => ht?.mem_total_mib > 0 && Number.isFinite(ht.mem_used_mib);

  // Agent slots and reservations are scheduler figures. Aggregate physical
  // readings only across reporting hosts, independently for each resource.
  function clusterTotals(ns) {
    const t = {
      ready: 0, draining: 0, updating: 0, unhealthy: 0, offline: 0, online: 0, missing: 0, total: ns?.length || 0,
      running: 0, waiting: 0, freeSlots: 0, unlimited: false,
      cpuUsed: 0, cpuTotal: 0, cpuRsv: 0, cpuReporting: 0,
      memUsed: 0, memTotal: 0, memAvail: 0, memRsv: 0, memReporting: 0, liveMiB: 0,
    };
    for (const n of ns || []) {
      if (n.state === "offline") { t.offline++; continue; }
      if (!reporting(n)) { t.missing++; continue; }
      t.online++;
      const state = nodeState(n), busy = occupied(n);
      t.running += busy;
      t.waiting += n.waiting || 0;
      if (state === "ready") {
        t.ready++;
        if (!n.info.max_tasks) t.unlimited = true;
        else t.freeSlots += Math.max(0, n.info.max_tasks - busy);
      } else if (state === "unhealthy") t.unhealthy++;
      else if (state === "draining") t.draining++;
      else if (state === "updating") t.updating++;
      t.cpuRsv += n.reserved_cpu || 0;
      t.memRsv += n.reserved_mib || 0;
      t.liveMiB += n.live_mib || 0;
      const ht = n.host;
      if (hasCPU(ht)) {
        t.cpuReporting++;
        t.cpuUsed += ht.cpu_used_cores;
        t.cpuTotal += ht.cpu_cores;
      }
      if (hasRAM(ht)) {
        t.memReporting++;
        t.memUsed += ht.mem_used_mib;
        t.memTotal += ht.mem_total_mib;
        t.memAvail += ht.mem_available_mib ?? (ht.mem_total_mib - ht.mem_used_mib);
      }
    }
    t.slots = !t.online || t.missing ? "—" : `${t.running}/${t.unlimited ? "∞" : t.running + t.freeSlots}`;
    t.availability = t.missing ? "Awaiting readings" : !t.online ? "No online hosts" :
      (t.unlimited ? "Unlimited slots" : `${t.freeSlots} free`) + (t.waiting ? ` · ${t.waiting} waiting` : "");
    t.tone = !t.total || t.missing ? "" : !t.online || (!t.ready && t.unhealthy) ? "bad"
      : t.offline || t.draining || t.updating || t.unhealthy ? "warn" : t.running ? "live" : "ok";
    t.label = !t.total ? "no hosts" : t.missing ? "awaiting readings" : !t.online ? `${t.offline} offline`
      : t.unhealthy ? `${t.ready} ready · ${t.unhealthy} unhealthy`
      : t.ready < t.total ? `${t.ready}/${t.total} ready` : `${t.ready} ready`;
    return t;
  }

  function meterBar(used, cap) {
    const f = Math.min(1, Math.max(0, used / cap));
    return h("span", { class: "meter-bar" }, h("i", {
      class: f >= 0.9 ? "crit" : f >= 0.75 ? "hot" : "",
      style: { width: f ? `max(2px, ${pct(f)})` : "0%" },
    }));
  }

  function renderClusterBox() {
    const box = $("clusterBox");
    if (!box) return;
    box.hidden = false;
    box.classList.toggle("on", S.view === "nodes" && !S.hostOnly);
    const t = clusterTotals(S.nodesStale ? null : S.nodes);
    const status = S.nodesStale ? "Stale" : S.nodes ? t.label : "View hosts";
    box.title = "Fleet · " + status + (t.online ? ` · ${t.slots} agent slots · ${t.availability}` : "");
    const rows = [];
    function reading(label, used, total, samples, value) {
      if (!t.online) return;
      const ok = samples === t.online;
      rows.push(h("span", { class: "cluster-row" }, h("span", { class: "cluster-k" }, label),
        ok ? meterBar(used, total) : h("span"),
        h("span", { class: "cluster-v" }, ok ? value : `${samples}/${t.online} reporting`)));
    }
    reading("CPU", t.cpuUsed, t.cpuTotal, t.cpuReporting, `${coresShort(t.cpuUsed)}/${coresShort(t.cpuTotal)}c`);
    reading("RAM", t.memUsed, t.memTotal, t.memReporting, mibPairShort(t.memUsed, t.memTotal));
    fill(box, h("span", { class: "cluster-head" },
      h("span", { class: "cluster-title" }, dot(S.nodesStale ? "warn" : t.tone, "sm"),
        h("span", { class: "eyebrow" }, "Fleet"), h("span", { class: "cluster-st ell" }, status)),
      t.online ? h("span", { class: "cluster-slots mono" }, t.slots + " slots") : null), rows);
  }

  function clusterStrip(t) {
    const bits = ["unhealthy", "updating", "draining", "offline"].filter(k => t[k]).map(k => `${t[k]} ${k}`);
    if (t.missing) bits.push(`${t.missing} awaiting`);
    const sub = bits.join(" · ") || `${t.total} ${t.total === 1 ? "host" : "hosts"}`;
    function stat(label, value, note, bar) {
      return h("div", { class: "kpi" }, h("div", { class: "kpi-k" }, label),
        h("div", { class: "kpi-v mono" }, value), bar, h("div", { class: "kpi-sub ell", title: note }, note));
    }
    function physical(label, used, total, samples, value, note) {
      if (!t.online || t.missing || samples !== t.online) {
        return stat(label, "—", t.missing || t.online ? `${samples}/${t.online + t.missing} hosts reporting` : "No online hosts");
      }
      return stat(label, value, note, meterBar(used, total));
    }
    const ram = [`${mib(t.memAvail)} available`, t.liveMiB > 0 && `${mib(t.liveMiB)} live`, `${mib(t.memRsv)} reserved`];
    return h("div", { class: "cluster-strip" },
      stat("Hosts", [dot(t.tone), `${t.ready} ready`], sub),
      stat("Agent slots", t.slots, t.availability),
      physical("Host CPU", t.cpuUsed, t.cpuTotal, t.cpuReporting,
        `${t.cpuUsed.toFixed(1)} / ${fmtCores(t.cpuTotal)} cores`, `${Math.max(0, t.cpuTotal - t.cpuUsed).toFixed(1)} free · ${fmtCores(t.cpuRsv)} reserved`),
      physical("Host RAM", t.memUsed, t.memTotal, t.memReporting,
        `${mib(t.memUsed)} / ${mib(t.memTotal)}`, ram.filter(Boolean).join(" · ")));
  }

  // Request usage belongs to the whole endpoint. Never assign another
  // provider's capacity to an ambiguous bare ID or an unresolved default.
  function hostModel(n, scoped) {
    if (!reporting(n)) return;
    const models = n.inference || [];
    if (!scoped) {
      return models.find(m => m.summary && m.state === "ready") || models.find(m => m.state === "ready")
        || models.find(m => m.summary) || models.find(m => m.state === "loading");
    }
    const pi = (S.page?.agents || []).filter(a => a.executing && a.node === n.id && a.harness === "pi");
    const active = pi.find(a => a.id === S.sel) || pi[0];
    if (!active) return;
    const id = active.resolved_model || active.model || "";
    const matches = models.filter(m => id && (m.model === id || (!id.includes("/") && m.model.endsWith("/" + id))));
    return matches.length === 1 ? matches[0] : { model: id, state: "unknown" };
  }

  function requestLine(m, detail = false) {
    if (!m) return null;
    let status = m.state || "unknown";
    if (status === "ready") {
      const busy = Number.isInteger(m.busy) && m.busy >= 0 ? m.busy : "?";
      status = m.slots > 0 ? `${busy}/${m.slots} requests` : "Usage unknown";
    }
    if (m.queued > 0) status += ` · ${m.queued} queued`;
    const hot = m.queued > 0 || m.state === "loading" || (m.slots > 0 && m.busy >= m.slots);
    const off = status === "offline" || status === "unknown";
    const tip = [m.model, "Whole endpoint · busy/total", m.state, status, m.busy < 0 && "Usage unknown"].filter(Boolean).join(" · ");
    const name = detail ? m.model : splitModelEffort(m).name;
    return h("span", { class: `host-model${off ? " host-model-off" : ""}`, title: tip },
      h("span", { class: "ell" }, name || "Pi"),
      h("span", { class: hot ? "host-alert" : off ? "muted" : "" }, status));
  }

  const hostPercent = (used, cap) => `${Math.round(used / cap * 100)}%`;
  const gpuLoad = g => Number.isFinite(g.utilization) ? g.utilization + "%" : "—";
  function vram(g) {
    if (!(g.mem_total_mib > 0) || !Number.isFinite(g.mem_used_mib)) return "—";
    return g.mem_total_mib >= 1024 ? `${(g.mem_used_mib / 1024).toFixed(1)}/${mib(g.mem_total_mib)}`
      : `${g.mem_used_mib}/${mib(g.mem_total_mib)}`;
  }
  function gpuLine(g, detail = false) {
    const name = (g.name || "").replace(/^NVIDIA (GeForce )?/, "").replace(/ Workstation Edition$/, "");
    const sensors = [];
    if (Number.isFinite(g.power_watts)) {
      const limit = g.power_limit_watts > 0 ? "/" + Math.round(g.power_limit_watts) : "";
      sensors.push(`${Math.round(g.power_watts)}${limit} W`);
    }
    if (Number.isFinite(g.temperature_c)) sensors.push(`${g.temperature_c}°C`);
    const label = [`GPU ${g.index}`, name].filter(Boolean).join("  ");
    return h("span", { class: "host-gpu", title: [label, gpuLoad(g), "VRAM " + vram(g), ...sensors].join(" · ") },
      h("span", { class: "ell" }, label),
      Number.isFinite(g.utilization) ? meterBar(g.utilization, 100) : h("span"),
      h("span", null, gpuLoad(g)), h("span", null, "VRAM " + vram(g)),
      detail && sensors.length ? h("span", { class: "host-sensors muted" }, sensors.join(" · ")) : null);
  }

  function quickHost(n) {
    const state = nodeState(n), online = reporting(n), ht = n.host;
    const label = online && state === "ready" ? hostSlots(n) + " slots" : state;
    const cards = online ? ht?.gpus || [] : [];
    const model = hostModel(n, true);
    return h("span", { class: "run-host" },
      h("span", { class: "host-facts", title: n.id + " · " + state },
        h("span", { class: "ell" }, dot(hostTone[state], "sm"), n.id), h("span", null, label),
        online && h("span", null, "CPU ", hasCPU(ht) ? hostPercent(ht.cpu_used_cores, ht.cpu_cores) : "—"),
        online && h("span", null, "RAM ", hasRAM(ht) ? hostPercent(ht.mem_used_mib, ht.mem_total_mib) : "—")),
      cards.slice(0, 2).map(g => gpuLine(g)),
      cards.length > 2 && h("span", { class: "muted" }, `+${cards.length - 2} GPUs`),
      requestLine(model));
  }

  function renderRunHosts(box) {
    if (!box) return;
    const ns = runNodes();
    box.hidden = !ns.length || S.view === "nodes";
    if (box.hidden) { box.replaceChildren(); return; }
    let button = box.firstElementChild;
    if (!button) {
      button = h("button", { type: "button", class: "run-host-open", onclick: () => openHosts(true),
        title: "Inspect this run’s hosts · readings include all work on each machine" });
      box.append(button);
    }
    const t = clusterTotals(ns);
    const active = S.page.agents.find(a => a.id === S.sel && a.executing);
    const start = Math.max(0, Math.min(ns.length - 2, ns.findIndex(n => n.id === active?.node)));
    const hosts = ns.length > 2 ? `2 of ${ns.length} hosts` : ns.length === 1 ? "1 host" : "2 hosts";
    const label = S.nodesStale ? "Stale · reconnecting" : `${hosts} · ${t.availability}`;
    fill(button, h("span", { class: "host-facts" }, h("span", { class: "eyebrow" }, "Hardware"),
      h("span", { class: "muted ell" }, label), h("span", { class: "host-more", "aria-hidden": "true" }, "›")),
      !S.nodesStale && ns.slice(start, start + 2).map(quickHost));
  }

  function hostReading(n, memory) {
    const ht = n.host;
    if (!reporting(n) || !(memory ? hasRAM(ht) : hasCPU(ht))) return h("span", { class: "muted" }, "—");
    const used = memory ? ht.mem_used_mib : ht.cpu_used_cores;
    const total = memory ? ht.mem_total_mib : ht.cpu_cores;
    const value = memory ? mibPairShort(used, total) : `${used.toFixed(1)}/${fmtCores(total)} c`;
    const sub = memory ? mib(ht.mem_available_mib ?? total - used) + " available"
      : ht.load1 != null ? "1m load " + ht.load1.toFixed(2) : "";
    const tip = memory ? `${mib(used)} / ${mib(total)}` : `${used.toFixed(1)} / ${fmtCores(total)} cores`;
    return h("div", { class: "meter-wrap", title: [tip, sub].filter(Boolean).join(" · ") },
      h("div", { class: "meter-top" }, h("span", { class: "meter-val" }, value),
        h("span", { class: "meter-pct" }, hostPercent(used, total))),
      meterBar(used, total), sub && h("span", { class: "meter-sub ell" }, sub));
  }

  function hostDetail(n) {
    const info = n.info, live = reporting(n), ht = live && n.host;
    const harnesses = Object.entries(info.harnesses || {}).sort(([a], [b]) => a.localeCompare(b));
    const aliases = [];
    for (const [hname, st] of harnesses) {
      for (const [alias, target] of Object.entries(st.aliases || {}).sort(([a], [b]) => a.localeCompare(b))) {
        aliases.push([hname, alias, target]);
      }
    }
    const labels = Object.entries(info.labels || {});
    const active = [];
    if (live && !disconnected.has("run")) for (const a of S.page?.agents || []) {
      if (!S.hostOnly && a.executing && a.node === n.id) {
        active.push(h("button", { type: "button", class: "link mono", onclick: () => openAgent(a.id) }, a.id));
      }
      for (const c of a.checks || []) if (c.node === n.id) {
        active.push(h("button", { type: "button", class: "link mono", onclick: () => openAgent(a.id, "checks", { check: c.name }) }, `${a.id} / ${c.name}`));
      }
    }
    const activeItems = active.flatMap((btn, i) => i ? [" · ", btn] : [btn]);
    const reservation = live ? [
      `${fmtCores(n.reserved_cpu || 0)}` + (info.cpu > 0 ? " of " + fmtCores(info.cpu) : "") +
        " cores" + (info.cpu_overcommit > 1 ? ` (${info.cpu_overcommit}× overcommit)` : ""),
      mib(n.reserved_mib || 0) + (info.memory_mib > 0 ? " of " + mib(info.memory_mib) : ""),
      n.live_mib > 0 && `${mib(n.live_mib)} live RAM`,
    ].filter(Boolean).join(" · ") : "";
    function field(title, value) {
      return h("div", { class: "host-field" }, h("span", { class: "eyebrow" }, title), h("div", null, value));
    }
    return h("section", { class: "host-detail" },
      h("div", { class: "host-facts" }, h("strong", { class: "mono ell", title: n.id }, n.id),
        h("span", { class: "muted" }, [info.os, info.arch, info.priority ? `priority ${info.priority}` : null, info.version && (n.outdated && !n.updating ? info.version + " (outdated)" : info.version)].filter(Boolean).join(" / "))),
      (info.problems || []).map(p => h("div", { class: "problem" }, p)),
      reservation && field("Reserved", reservation),
      activeItems.length > 0 && field("This run", activeItems),
      ht?.gpus?.length > 0 && field("GPUs", ht.gpus.map(g => gpuLine(g, true))),
      live && n.inference?.length > 0 && field("Requests", n.inference.map(m => requestLine(m, true))),
      harnesses.length > 0 && field("Harnesses", harnesses.map(([name, st]) => h("span", {
        class: `hchip ${st.ready ? "ready" : st.installed ? "login" : "missing"}`,
        title: [name, st.version, st.ready ? "ready" : st.installed ? "installed, not logged in" : "not installed",
          st.detail, st.max_concurrent && `limit ${st.max_concurrent}`].filter(Boolean).join(" · "),
      }, name))),
      aliases.length > 0 && field("Aliases", aliases.map(([hname, alias, target]) => h("span", {
        class: "hchip host-label", title: `${hname}: ${alias} → ${target}`,
      }, `${alias} → ${target.split("/").pop() || target}`))),
      labels.length > 0 && field("Labels", labels.map(([k, v]) => h("span", { class: "hchip host-label" }, `${k}=${v}`))));
  }

  function chooseHost(id) {
    hostCursor = id;
    renderRun();
    const active = $("body").querySelector(".host-link[aria-pressed=true]");
    active?.focus({ preventScroll: true });
    active?.closest("tr").scrollIntoView({ block: "nearest" });
  }

  function hostKey(key) {
    if (S.view !== "nodes" || S.nodesStale) return false;
    const ns = S.hostOnly ? runNodes() : S.nodes;
    if (!ns?.length) return false;
    let i = ns.findIndex(n => n.id === hostCursor);
    switch (key) {
      case "j": case "ArrowDown": i++; break;
      case "k": case "ArrowUp": i--; break;
      case "Home": i = 0; break;
      case "End": i = ns.length - 1; break;
      default: return false;
    }
    chooseHost(ns[Math.max(0, Math.min(ns.length - 1, i))].id);
    return true;
  }

  function makeHostRow(n) {
    return h("tr", { class: "item", "data-key": n.id, onclick: () => chooseHost(n.id) },
      h("td", null, h("button", { type: "button", class: "host-link mono ell", title: `Inspect ${n.id}` }, n.id)),
      h("td"), h("td", { class: "mono" }), h("td"), h("td"), h("td"), h("td"), h("td", { class: "num" }));
  }

  function updateHostRow(tr, n) {
    const chosen = hostCursor === n.id, state = nodeState(n), online = reporting(n);
    const cards = online ? n.host?.gpus || [] : [];
    const model = hostModel(n, S.hostOnly);
    const seen = T(n.last_seen);
    const seenText = seen > 0 ? when(seen) : "—";
    const seenLabel = seen > 0 ? (seenText.textContent ?? seenText) : "—";
    tr.className = `item${chosen ? " sel" : ""}${online ? "" : " node-offline"}`;
    const btn = tr.children[0].firstElementChild;
    if (btn.setAttribute) btn.setAttribute("aria-pressed", String(chosen));
    else btn["aria-pressed"] = String(chosen);
    const sig = JSON.stringify([state, online, n.outdated, n.attempts, n.waiting, n.info?.max_tasks, n.host, model, seenLabel]);
    if (tr.signature === sig) return;
    tr.signature = sig;
    const cells = tr.children;
    fill(cells[1], h("span", { class: `pill ${hostTone[state] || ""}` }, dot(), state));
    if (online && !n.info.max_tasks) {
      if (cells[2].setAttribute) cells[2].setAttribute("title", "Unlimited agent slots");
      else cells[2].title = "Unlimited agent slots";
    } else if (cells[2].removeAttribute) cells[2].removeAttribute("title");
    fill(cells[2], hostSlots(n), online && n.waiting > 0 && h("div", { class: "meter-sub" }, `${n.waiting} waiting`));
    fill(cells[3], hostReading(n, false));
    fill(cells[4], hostReading(n, true));
    fill(cells[5], cards.length ? cards.map(g => h("div", { class: "host-card mono", title: g.name },
      h("span", null, `GPU ${g.index} · ${gpuLoad(g)}`),
      h("span", { class: "meter-sub" }, "VRAM " + vram(g)))) : null);
    fill(cells[6], requestLine(model));
    fill(cells[7], seenText);
  }

  function hostRow(n) {
    const tr = makeHostRow(n);
    updateHostRow(tr, n);
    return tr;
  }

  function nodesView() {
    const scoped = runNodes(), ns = S.hostOnly ? scoped : S.nodes;
    const toggle = (only, label) => h("button", { type: "button",
      class: !!S.hostOnly === only ? "on" : "", "aria-pressed": String(!!S.hostOnly === only),
      disabled: only && !scoped.length, onclick: () => openHosts(only) }, label);
    const out = h("div", { class: "nodes-pane" },
      h("div", { class: "host-nav" },
        h("div", { class: "seg", role: "group", "aria-label": "Host scope" }, toggle(true, "This run"), toggle(false, "Fleet")),
        h("span", { class: "muted" }, "Whole-host readings across all work")));
    if (S.nodesStale || !ns?.length) {
      const message = S.nodesStale ? "Stale · reconnecting to Fleet…" : !ns ? "Loading hosts…"
        : S.hostOnly ? "No active agents or checks in this run." : "No hosts registered.";
      out.append(h("div", { class: "empty" }, message));
      return out;
    }
    const active = S.page?.agents?.find(a => a.id === S.sel && a.executing);
    const selected = ns.find(n => n.id === hostCursor) || ns.find(n => n.id === active?.node)
      || ns.find(n => nodeState(n) === "ready") || ns[0];
    hostCursor = selected.id;
    out.append(clusterStrip(clusterTotals(ns)),
      h("table", { class: "grid nodes-grid" },
        h("colgroup", null, ["14%", "110px", "84px", "15%", "16%", "15%", "auto", "80px"].map(width => h("col", { style: { width } }))),
        h("thead", null, h("tr", null, ["Host", "State", "Slots", "Host CPU", "Host RAM", "GPU", "Model requests", "Seen"]
          .map(label => h("th", { class: label === "Seen" ? "num" : "" }, label)))),
        h("tbody", null, ns.map(hostRow))), hostDetail(selected));
    return out;
  }

  // Refresh readings in place without replacing the table, resetting scroll,
  // or restarting log readers. Fleet never tails sessions.
  function renderNodes(body) {
    const scoped = runNodes(), ns = S.hostOnly ? scoped : S.nodes;
    const populated = !S.nodesStale && ns?.length > 0;
    let pane = $("hostLive") ? body.firstElementChild : null;
    const tbody = pane?.querySelector(".nodes-grid tbody");
    if (!pane || !populated || !tbody) {
      const readings = nodesView();
      if (!$("hostLive")) {
        body.dataset.view = "nodes";
        body.replaceChildren(readings, h("section", { id: "hostLive", "aria-label": "Agents on this host" }));
      } else {
        const scrollLeft = pane.scrollLeft || 0;
        const link = document.activeElement?.matches(".host-link");
        pane.replaceWith(readings);
        readings.scrollLeft = scrollLeft;
        if (link) readings.querySelector(".host-link[aria-pressed=true]")?.focus({ preventScroll: true });
      }
    } else {
      const scrollLeft = pane.scrollLeft || 0;
      const [runBtn, fleetBtn] = pane.querySelectorAll(".host-nav .seg button");
      if (runBtn && fleetBtn) {
        runBtn.classList.toggle("on", !!S.hostOnly);
        runBtn.setAttribute("aria-pressed", String(!!S.hostOnly));
        runBtn.disabled = !scoped.length;
        fleetBtn.classList.toggle("on", !S.hostOnly);
        fleetBtn.setAttribute("aria-pressed", String(!S.hostOnly));
      }
      const active = S.page?.agents?.find(a => a.id === S.sel && a.executing);
      const selected = ns.find(n => n.id === hostCursor) || ns.find(n => n.id === active?.node)
        || ns.find(n => nodeState(n) === "ready") || ns[0];
      hostCursor = selected.id;
      const totals = clusterTotals(ns);
      const stripSig = JSON.stringify(totals);
      const strip = pane.querySelector(".cluster-strip");
      if (strip && strip.signature !== stripSig) {
        const nextStrip = clusterStrip(totals);
        nextStrip.signature = stripSig;
        strip.replaceWith(nextStrip);
      }
      keyed(tbody, ns, makeHostRow, updateHostRow);
      const detailSig = JSON.stringify([selected, S.hostOnly, disconnected.has("run"),
        (S.page?.agents || []).filter(a => (a.executing && a.node === selected.id) || (a.checks || []).some(c => c.node === selected.id))
          .map(a => [a.id, a.executing, a.node, (a.checks || []).filter(c => c.node === selected.id).map(c => c.name)])]);
      const detail = pane.querySelector(".host-detail");
      if (detail && detail.signature !== detailSig) {
        const nextDetail = hostDetail(selected);
        nextDetail.signature = detailSig;
        detail.replaceWith(nextDetail);
      }
      pane.scrollLeft = scrollLeft;
    }
    const board = body.lastElementChild;
    if (S.hostOnly && !S.nodesStale && !disconnected.has("run") &&
        S.nodes?.some(n => n.id === hostCursor && reporting(n))) {
      liveView(S.page, board, hostCursor);
    } else {
      stopLive();
      board.hidden = true;
    }
  }
