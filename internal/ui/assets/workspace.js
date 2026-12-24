  // The selected run stays visible while the operator inspects a tile.
  // Wide Live (>= 906px container) consolidates compact Board | Log here and
  // hides the redundant collapsed top #progress bar.
  let briefTab = ""; // "" (auto) | "board" | "log"
  let briefRun = "";

  function renderBrief(p, box) {
    if (briefRun !== S.runId) {
      briefRun = S.runId;
      briefTab = "";
    }
    const rows = p.agents, a = rows.find(r => r.id === S.sel);
    const live = rows.filter(r => r.executing);
    const titles = [...new Set(live.map(r => r.title || r.id))];
    const current = titles.filter(title => title !== p.run.title);
    const history = p.history || [], waits = p.waits || [], board = p.board || [];
    const rankedBoard = rankedBoardEntries(p);
    const activeBoardCount = rankedBoard.length;
    const totalBoardCount = board.length;
    const activeTab = briefTab || (activeBoardCount > 0 ? "board" : "log");
    const effectiveTab = activeTab === "board" && !totalBoardCount ? "log" : activeTab;

    // Exclude board kinds from compact Log rows (keep them in expanded Log).
    const facts = history.filter(m => m.kind !== "insight" && !isBoardKind(m.kind)).slice(0, 4);
    const lines = [];
    if (live.length) {
      const active = (current.length ? current : titles);
      const label = active.slice(0, 2).join(" · ") + (active.length > 2 ? " +" + (active.length - 2) : "");
      lines.push(h("div", { class: "brief-now brief-progress-only" }, dot("live"), h("span", { class: "ell", title: label }, label)));
      // Keep the non-executing selected agent's Open action visible at every width.
      if (a && !a.executing) {
        const pt = a.patch && `+${a.patch.insertions} −${a.patch.deletions}`;
        const detail = a.ready_gate ? gateSummary(a) : joinStateReason(stateLabel(a), a.why || a.summary || pt);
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
      if (detail) lines.push(h("div", { class: "brief-detail brief-progress-only" }, detail));
    }
    for (const w of waits.slice(0, 2)) {
      lines.push(h("div", { class: "brief-wait brief-progress-only" },
        h("span", { class: "pill wait" }, "wait"),
        h("span", { class: "ell", title: w.text }, w.text)));
    }
    if (waits.length > 2) {
      lines.push(h("div", { class: "muted brief-progress-only" }, `+${waits.length - 2} more waiting`));
    }
    if (effectiveTab === "board" && totalBoardCount > 0) {
      const shown = rankedBoard.slice(0, 3);
      for (const b of shown) {
        const txt = boardHeadlineText(b);
        lines.push(h("div", {
          class: "brief-board brief-progress-only",
          onclick: () => openProgressMode("board", b.id),
        },
          milestoneTag({ kind: b.kind }),
          h("span", { class: "ell", title: S.scrub ? "" : txt }, txt)));
      }
      if (activeBoardCount > shown.length) {
        lines.push(h("div", { class: "muted brief-progress-only" }, `+${activeBoardCount - shown.length} more active on Board`));
      } else if (!shown.length) {
        lines.push(h("div", { class: "muted brief-progress-only" }, `${totalBoardCount} archived board ${totalBoardCount === 1 ? "entry" : "entries"}`));
      }
    } else {
      const insight = recentInsight(history);
      if (insight) lines.push(h("div", { class: "brief-insight brief-progress-only", title: provenance(insight) }, "✦ " + insight.text));
      for (const m of facts) {
        const elapsed = (T(m.t) - T(p.run.created)) / 1000;
        const mTone = m.kind === "failed" && /\btimed out\b/i.test(m.text || "") ? "warn"
          : TONE[m.kind] || (m.kind === "check" ? "ok" : "");
        lines.push(h("div", { class: "brief-event brief-progress-only" },
          h("span", { class: "mono muted", title: abs(T(m.t)) }, Number.isFinite(elapsed) ? "+" + dur(elapsed) : ""),
          dot(mTone, "sm"),
          h("span", { class: "ell", title: m.text }, m.text)));
      }
    }
    box.hidden = !lines.length;
    if (!box.hidden) {
      const header = h("div", { class: "brief-label eyebrow" },
        totalBoardCount > 0
          ? h("div", { class: "brief-tabs", role: "group", "aria-label": "Brief mode" },
            h("button", {
              type: "button",
              class: effectiveTab === "board" ? "link on" : "link",
              onclick: () => { briefTab = "board"; renderBrief(S.page, box); },
            }, activeBoardCount > 0 ? `Board ${activeBoardCount}` : `Board 0/${totalBoardCount}`),
            h("button", {
              type: "button",
              class: effectiveTab === "log" ? "link on" : "link",
              onclick: () => { briefTab = "log"; renderBrief(S.page, box); },
            }, "Log"))
          : h("span", null, "Run progress"),
        h("button", {
          class: "link", type: "button",
          hidden: !progressAvailable(p),
          onclick: () => openProgressMode(effectiveTab === "board" ? "board" : "history"),
        }, "Expand →"));
      box.replaceChildren(header, h("div", { class: "brief-lines" }, ...lines));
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
      if (S.page.board?.length) keys.push(["b", "board"]);
      if (progressAvailable()) keys.push(["h", "log"]);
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
