  // The selected run stays visible while the operator inspects a tile.
  function renderBrief(p, box) {
    const rows = p.agents, a = rows.find(r => r.id === S.sel);
    const live = rows.filter(r => r.executing);
    const titles = [...new Set(live.map(r => r.title || r.id))];
    const current = titles.filter(title => title !== p.run.title);
    const history = p.history || [], waits = p.waits || [];
    const facts = history.filter(m => m.kind !== "insight").slice(0, 4);
    const lines = [];
    if (live.length) {
      const active = (current.length ? current : titles);
      const label = active.slice(0, 2).join(" · ") + (active.length > 2 ? " +" + (active.length - 2) : "");
      lines.push(h("div", { class: "brief-now" }, dot("live"), h("span", { class: "ell", title: label }, label)));
      // When the operator selects a non-executing row in Live while peers run,
      // surface its state, reason, and a direct Open action without unmounting tiles.
      if (a && !a.executing) {
        const pt = a.patch && `+${a.patch.insertions} −${a.patch.deletions}`;
        const detail = a.ready_gate ? gateSummary(a) : [stateLabel(a), a.why || a.summary || pt].filter(Boolean).join(" · ");
        lines.push(h("div", { class: "brief-sel" },
          dot(tone(a), "sm"),
          h("span", { class: "mono" }, a.id),
          h("span", { class: "ell", title: detail }, detail),
          h("button", { class: "link", type: "button", onclick: () => openAgent(a.id) }, "Open →")));
      }
    } else if (a) {
      const role = a.includes?.length ? "Includes " + a.includes.join(", ") : a.ref?.length ? "Reads " + a.ref.join(", ") : "";
      const files = rows.reduce((n, r) => n + (r.files?.length || 0), 0);
      const detail = [role, files && files + " published " + (files === 1 ? "file" : "files"), a.ready_gate ? gateSummary(a) : a.why].filter(Boolean).join(" · ");
      if (detail) lines.push(h("div", { class: "brief-detail" }, detail));
    }
    for (const w of waits.slice(0, 2)) {
      lines.push(h("div", { class: "brief-wait" },
        h("span", { class: "pill wait" }, "wait"),
        h("span", { class: "ell", title: w.text }, w.text)));
    }
    if (waits.length > 2) {
      lines.push(h("div", { class: "muted" }, `+${waits.length - 2} more waiting`));
    }
    const insight = recentInsight(history);
    if (insight) lines.push(h("div", { class: "brief-insight", title: provenance(insight) }, "✦ " + insight.text));
    for (const m of facts) {
      const elapsed = (T(m.t) - T(p.run.created)) / 1000;
      const mTone = m.kind === "failed" && /\btimed out\b/i.test(m.text || "") ? "warn"
        : TONE[m.kind] || (m.kind === "check" ? "ok" : "");
      lines.push(h("div", { class: "brief-event" },
        h("span", { class: "mono muted", title: abs(T(m.t)) }, Number.isFinite(elapsed) ? "+" + dur(elapsed) : ""),
        dot(mTone, "sm"),
        h("span", { class: "ell", title: m.text }, m.text)));
    }
    box.hidden = !lines.length;
    if (!box.hidden) {
      if (!box.firstChild) box.append(h("div", { class: "brief-label eyebrow" }, "Run progress",
        h("button", { class: "link", type: "button", onclick: () => {
          progress.open = true;
          toggleHistory();
          progress.scrollIntoView({ block: "nearest" });
          if (held) focusMilestone();
        } }, "History →")), h("div", { class: "brief-lines" }));
      box.firstChild.lastChild.hidden = progress.hidden;
      box.lastChild.replaceChildren(...lines);
    }
  }

  function renderKeys() {
    const el = $("keys");
    const keys = [];
    if (S.view === "nodes") {
      keys.push(["↑↓", "host"]);
      if (livePanel?.layout.running.length > 1) keys.push(["←→", "agent"]);
      keys.push(["Esc", "back"]);
    }
    else if (S.drawer) {
      keys.push(["←→", "agent"]);
      const a = agentById(S.sel);
      const tab = a && pickTab(a, tabsFor(a));
      const item = tab === "log" && a.attempts.length > 1 ? "attempt" :
        tab === "checks" && a.checks.length > 1 ? "check" : tab === "files" && a.files.length > 1 ? "file" : "";
      if (item) keys.push(["[ ]", item]);
      keys.push(["w", "widen"], ["Esc", "back"]);
    }
    else if (S.page?.agents.length) {
      keys.push(["↑↓", "agent"], ["Enter", "open"]);
      if (S.page.attention?.length) keys.push(["a", "next action"]);
      if (!progress.hidden) keys.push(["h", "history"]);
      keys.push(["f", placements.size ? "hosts" : "fleet"]);
    }
    if (!S.drawer && livePanel && !livePanel.focusButton.hidden) keys.push(["g", focusedRun === S.runId ? "grid" : "focus"]);
    if (S.view !== "nodes") keys.push(["t", "telemetry"]);
    const bindings = [...keys, ["r", "runs"], ["s", "sort"], ["/", "filter"], ["?", "help"]];
    const mode = JSON.stringify(bindings);
    if (el.dataset.mode === mode) return;
    el.dataset.mode = mode;
    fill(el, bindings.map(([k, label]) => h("span", null, h("kbd", null, k), " " + label)));
  }
