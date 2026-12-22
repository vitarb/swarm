  // The server returns activity order. Sorting the visible cards must never
  // steer Follow, and a size comparison spans repositories.
  const runTitle = r => r.generated_title?.text ? "✦ " + r.generated_title.text : r.title || r.id;
  const actionNames = { fault: "Fault", question: "Reply", gate: "Gate", failed: "Failed", check: "Check failed", unapplied: "Review" };
  const repoLabel = r => r.repo_label || r.repo || "";
  const repoIdentity = r => r.repo_key ? "k:" + r.repo_key : repoLabel(r) ? "r:" + repoLabel(r) : "";
  function contextLabel(r) {
    const repo = repoLabel(r);
    const session = r.session;
    if (!session || session === r.repo || session === repo || session.startsWith("dir-")) return repo;
    return repo ? repo + " / " + session : session;
  }

  function eventAge(at) {
    if (!Number.isFinite(at)) return "—";
    const s = Math.max(0, (now() - at) / 1000);
    if (s < 60) return Math.floor(s) + "s";
    if (s < 3600) return Math.floor(s / 60) + "m";
    if (s < 86400) return Math.floor(s / 3600) + "h";
    return Math.floor(s / 86400) + "d";
  }

  function matchesRun(r, filter) {
    return !filter || [r.title, r.generated_title?.text, r.repo_label, r.repo, r.repo_key, r.id, r.session].some(s =>
      s && displayText(s).toLowerCase().includes(filter));
  }

  function syncRepoFilter() {
    const sel = $("repoFilter");
    if (!sel) return;
    const repos = new Map();
    for (const r of S.runs || []) {
      const id = repoIdentity(r);
      if (id && !repos.has(id)) repos.set(id, repoLabel(r) || r.repo_key);
    }
    if (repos.size <= 1) {
      sel.hidden = true;
      if (S.repoFilter && !repos.has(S.repoFilter)) S.repoFilter = "";
      return;
    }
    if (S.repoFilter && !repos.has(S.repoFilter)) {
      S.repoFilter = "";
      store.set("repo", "");
    }
    const entries = [...repos.entries()].sort((a, b) => a[1].localeCompare(b[1]));
    const sig = JSON.stringify(entries);
    if (sel.signature !== sig) {
      sel.signature = sig;
      sel.replaceChildren(
        h("option", { value: "" }, `All repos (${entries.length})`),
        ...entries.map(([id, label]) => h("option", { value: id }, label)),
      );
    }
    sel.hidden = false;
    sel.value = S.repoFilter;
  }

  function visibleRuns() {
    const f = S.filter.trim().toLowerCase();
    const rows = (S.runs || []).filter(r =>
      (S.scope === "all" || r.status === "open") &&
      (!S.repoFilter || repoIdentity(r) === S.repoFilter) &&
      matchesRun(r, f));
    if (S.sort === "agents") rows.sort((a, b) => b.agent_count - a.agent_count);
    if (S.sort === "tokens") {
      const volume = r => r.token_reported ? r.tokens || 0 : -1;
      rows.sort((a, b) => volume(b) - volume(a));
    }
    return rows;
  }

  function renderRail() {
    for (const b of $("scopeSeg").children) b.classList.toggle("on", b.dataset.scope === S.scope);
    $("runSort").value = S.sort;
    syncRepoFilter();
    const runs = visibleRuns(), list = $("runList");
    text($("railCount"), S.runs ? String(runs.length) : "");
    const need = runs.filter(r => r.attention > 0).length;
    $("railNeed").hidden = !need;
    text($("railNeed"), need + (need === 1 ? " needs you" : " need you"));
    if (!runs.length) {
      const n = S.runs?.length;
      list.replaceChildren(h("div", { class: "rail-note" },
        !S.runs ? "Loading…" : S.filter ? "No run matches the filter." : S.repoFilter && S.scope === "open" ? "No open runs in this repo. " : S.repoFilter ? "No runs in this repo. " : n ? "No open runs. " : "No runs yet.",
        !S.filter && n && S.scope === "open" ? h("button", { type: "button", class: "link", onclick: () => setScope("all") }, `Show all ${n}`) : null,
        !S.filter && S.repoFilter ? [" ", h("button", { type: "button", class: "link", onclick: () => setRepoFilter("") }, "All repos")] : null));
      return;
    }
    // Repository headings can pull a queued run ahead of an executing
    // one. Keep the exact order and identify each run on its own card.
    keyed(list, runs, r => h("button", { type: "button", onclick: () => selectRun(r.id, true) }), (el, r) => {
      const selected = r.id === S.runId && S.view !== "nodes";
      el.className = `card ${selected ? "on" : ""} ${r.status}`;
      el.setAttribute("aria-current", String(selected));
      // Overlay live totals from the open run stream so the left rail never
      // disagrees with the header chip or right Telemetry Rail between 4s polls.
      const livePage = r.id === S.runId && S.page?.run?.id === r.id ? S.page : null;
      const tot = livePage?.run?.totals;
      const tokObj = tot ? { tokens: tot.tokens, usage: tot.usage, token_reported: tot.token_reported, token_partial: tot.token_partial } : r;
      const n = livePage ? livePage.agents.length : r.agent_count;
      const executing = livePage ? livePage.agents.filter(a => a.executing).length : r.executing;
      const age = eventAge(T(r.updated));
      const sig = JSON.stringify([r, tokObj.tokens, tokObj.token_partial, tokObj.token_reported, n, executing, age, S.sort]);
      if (el.signature === sig) return;
      el.signature = sig;
      const kind = r.attention_kind;
      const state = executing ? executing + " live" : r.activity === "idle" ? "settled" : r.activity;
      const action = r.attention && (actionNames[kind] || "Action") + (r.attention > 1 ? " +" + (r.attention - 1) : "");
      const label = action && kind === "unapplied" && r.active ? state + " +" + r.attention : action || state;
      el.title = displayText([runTitle(r), r.repo, r.session, r.id, "Started " + abs(T(r.created)), state, action, tokenHint(tokObj, true)].filter(Boolean).join("\n"));
      fill(el, dot(TONE[r.activity]), h("span", { class: "card-title" }, runTitle(r)),
        h("span", { class: action ? "badge " + ATTN[kind] : "card-state " + (TONE[r.activity] || "") }, label),
        h("span", { class: "card-sub" },
          h("span", { class: "ell" }, contextLabel(r)),
          h("span", { class: S.sort === "agents" ? "ordered" : "" }, n + (n === 1 ? " agent" : " agents")),
          h("span", { class: S.sort === "tokens" ? "ordered" : "", title: tokenHint(tokObj, true) },
            tokenText(tokObj) + (tokObj.token_reported || tokObj.tokens ? " tok" : "")),
          h("span", { class: "changed", title: "Last event " + abs(T(r.updated)) }, age)));
    });
  }

  function setScope(s) { S.scope = s; store.set("scope", s); renderRail(); }
  function setRepoFilter(v) { S.repoFilter = v; store.set("repo", v); renderRail(); syncInsights(); }
  function sortRuns(s) {
    S.sort = s;
    store.set("order", s);
    renderRail();
    $("runList").querySelector(".on")?.scrollIntoView({ block: "nearest" });
  }

  function runStatus(p) {
    const live = p.agents.filter(a => a.executing).length;
    const action = p.attention?.[0];
    if (action?.kind === "fault") return ["bad", "Run fault"];
    if (p.run.status === "closed") return ["", "Closed"];
    if (live) return ["live", live + " running"];
    if (action && action.kind !== "unapplied") return [ATTN[action.kind], actionNames[action.kind]];
    const pending = p.agents.filter(a => !a.settled);
    if (pending.length) {
      const state = ["checking", "question", "gate", "lost", "reconnecting", "waiting", "queued", "held"].find(s => pending.some(a => a.display_state === s));
      return state ? [TONE[state], state] : [tone(pending[0]), stateLabel(pending[0])];
    }
    return action ? [ATTN.unapplied, "Ready for review"] : ["", "Settled"];
  }

  // Match the terminal scale. Settled clocks stop at the last attempt or
  // check completion so reopening a finished run never adds an idle day and
  // finishing a check never jumps the duration backwards.
  function elapsed(p) {
    const start = T(p.run.created);
    let end = T(p.run.closed) || start;
    for (const a of p.agents) {
      if (!a.settled && !p.run.closed) return dur((now() - start) / 1000);
      end = Math.max(end, T(a.cancelled || a.created) || start);
      for (const b of a.attempts) end = Math.max(end, T(b.finished || b.lost_at || b.started || b.placed || b.created) || start);
      for (const c of a.checks || []) end = Math.max(end, T(c.finished || c.lost_at || c.started) || start);
    }
    return dur((end - start) / 1000);
  }

  function renderHead() {
    const head = $("head");
    for (const c of $("viewSeg").children) {
      c.classList.toggle("on", c.dataset.view === S.view);
      c.setAttribute("aria-pressed", String(c.dataset.view === S.view));
    }
    const hosts = runNodes(), p = S.page;
    text($("viewSeg").lastElementChild, (S.view === "nodes" ? S.hostOnly : hosts.length) ? "Hosts" : "Fleet");
    const sep = () => h("span", { class: "sep" }, "·");
    if (S.view === "nodes") {
      const t = clusterTotals(S.hostOnly ? hosts : S.nodes);
      const ready = t.online && !t.missing && !S.nodesStale;
      const items = [];
      if (ready) items.push(t.slots + " agent slots");
      if (ready && t.cpuReporting === t.online) items.push(`${t.cpuUsed.toFixed(1)}/${fmtCores(t.cpuTotal)} cores`);
      if (ready && t.memReporting === t.online) items.push(`${mib(t.memAvail)} RAM available`);
      fill(head, h("div", { class: "head-line" }, h("span", { class: "head-title" }, S.hostOnly ? "Run hosts" : "Fleet"),
        h("span", { class: "pill " + (S.nodesStale ? "warn" : t.tone) }, dot(), S.nodesStale ? "Stale" : t.label)),
        h("div", { class: "head-sub" },
          p && h("button", { type: "button", class: "back-btn ell", onclick: returnToRun, title: "Return to run (Esc)" }, "← ", runTitle(p.run)),
          h("span", { class: "mono" }, items.join(" · "))));
      return;
    }
    if (!p) {
      head.replaceChildren(h("div", { class: "head-line" }, h("span", { class: "head-title" }, "swarm")));
      return;
    }
    const r = p.run, totals = r.totals, [tn, state] = runStatus(p);
    const settled = p.agents.filter(a => a.settled).length;
    const checks = p.agents.flatMap(a => a.checks || []);
    const passing = checks.filter(c => c.state === "done" && !c.exit).length;
    const n = p.agents.length;
    const meta = [r.repo, r.session, r.id, r.head && "Base " + r.head + (r.dirty ? " +dirty" : ""), "Started " + abs(T(r.created))];
    if (r.generated_title) meta.unshift(provenance(r.generated_title), r.title);
    const agentCount = n + (n === 1 ? " agent" : " agents");
    const token = (totals.token_reported || totals.tokens) && h("span", { class: "chip", title: tokenHint(totals, true) }, h("b", null, tokenText(totals)), "tokens");
    fill(head,
      h("div", { class: "head-line" }, h("span", { class: "head-title ell", title: meta.filter(Boolean).join("\n") }, runTitle(r)),
        h("span", { class: "pill " + tn }, dot(), state)),
      h("div", { class: "head-sub" },
        contextLabel(r) && [h("span", { class: "mono head-repo ell", title: meta.filter(Boolean).join("\n") }, contextLabel(r), r.dirty && " +dirty"), sep()],
        r.scratch && [h("span", { class: "tag", title: "repo-less scratch run (workspace: none)" }, "scratch"), sep()],
        h("span", { title: settled + " settled, including failures" }, settled < n ? `${settled}/${n} settled` : agentCount),
        h("span", { class: "mono", title: "Elapsed from " + abs(T(r.created)) }, elapsed(p)),
        token,
        checks.length > 0 && h("span", { class: "check-score", title: "Checks passed" }, `${passing}/${checks.length} checks`),
        h("span", { class: "stats" },
          totals.cpu_seconds > 0 && h("span", { class: "chip wide", title: "CPU time of every attempt, checks included" }, h("b", null, cpu(totals.cpu_seconds)), "CPU"),
          totals.peak_memory_mib > 0 && h("span", { class: "chip wide", title: "Largest peak memory of one attempt" }, h("b", null, mib(totals.peak_memory_mib)), "peak"))));
  }
