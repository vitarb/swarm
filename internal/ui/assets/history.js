  // ---- Run progress ---------------------------------------------------------

  const provenance = m => "Generated" + (m.model ? " by " + m.model : "") + (m.node ? " on " + m.node : "");
  const isBoardKind = k => k === "finding" || k === "warning" || k === "decision" || k === "retraction";
  function milestoneTag(m) {
    if (m.kind === "insight") return h("span", { class: "pill insight", title: provenance(m) }, "✦ Insight");
    if (m.kind === "finding") return h("span", { class: "pill ok" }, "◈ Finding");
    if (m.kind === "warning") return h("span", { class: "pill warn" }, "▲ Warning");
    if (m.kind === "decision") return h("span", { class: "pill insight" }, "◆ Decision");
    if (m.kind === "retraction") return h("span", { class: "pill" }, "⊘ Retracted");
    const tone = { question: "wait", done: "ok", check: "ok", applied: "ok", failed: "bad", lost: "bad", retry: "warn" };
    let cls = tone[m.kind] || "";
    if (m.kind === "failed" && /\btimed out\b/i.test(m.text || "")) cls = "warn";
    return h("span", { class: "pill " + cls }, m.kind);
  }

  function citation(s, kind) {
    const tab = s.message_id ? "messages" : s.check || s.log ? "checks" : kind === "applied" ? "diff"
      : (kind === "start" || kind === "lost" || kind === "retry") && s.attempt ? "log"
        : s.result ? "result" : s.attempt ? "log" : "";
    const label = s.check || (tab === "messages" ? "message" : tab);
    const title = [s.agent, label, s.attempt || s.message_id].filter(Boolean).join(" · ");
    const digest = tab === "checks" ? s.log : tab === "result" ? s.result : "";
    return { s, tab, label, title, digest };
  }

  function sourceButton(s, kind, select) {
    const ref = citation(s, kind);
    return h("button", {
      type: "button", class: "link", title: ref.title, tabindex: "-1", onclick: () => {
        select?.();
        return openEvidence(ref);
      },
    }, h("bdi", { class: "mono" }, s.agent), ref.label && " " + ref.label);
  }

  // The drawer follows retries. Prefer the exact immutable artifact whenever
  // a source names one, and never substitute a different attempt's stream.
  function openEvidence(ref) {
    const { s, tab, digest } = ref;
    const agent = agentById(s.agent);
    if (digest || !agent) return previewEvidence(ref);
    if (tab === "checks" && !agent.checks?.some(c => c.name === s.check && (!s.attempt || c.attempt === s.attempt))) return previewEvidence(ref);
    if (tab === "log" && !agent.attempts?.some(a => a.id === s.attempt)) return previewEvidence(ref);
    if (tab === "diff" && (!agent.patch || (s.attempt && agent.attempt !== s.attempt))) return previewEvidence(ref);
    if (tab === "messages" && !S.page.messages?.some(m => m.id === s.message_id)) return previewEvidence(ref);
    historyDrawer = held;
    openAgent(s.agent, tab, s);
  }

  async function readEvidence(body, ref, cap, signal) {
    const { s, digest, tab } = ref;
    const note = msg => fill(body, h("p", { class: "note" }, msg));
    if (s.message_id) {
      const message = S.page?.messages?.find(m => m.id === s.message_id);
      if (!message) return note("Message unavailable.");
      const value = message.body || "";
      return fill(body, prose(value.slice(0, cap) + (value.length > cap ? "…" : "")));
    }
    if (!/^[a-f0-9]{64}$/.test(digest)) return note("No output was recorded.");
    note("Loading…");
    try {
      // A direct source click selects and opens in the same turn. Reuse
      // that single preview read unless the full dialog needs more bytes.
      const url = "/v1/artifacts/" + digest;
      let r;
      if (body === historyPreview) {
        held.preview = fetchText(url, cap, signal);
        r = await held.preview;
      } else {
        if (held?.ref?.digest === digest && held.preview) {
          try { r = await held.preview; } catch { r = null; }
        }
        if (signal.aborted) return;
        if (!r || r.cut) r = await fetchText(url, cap, signal);
      }
      if (signal.aborted) return;
      const display = r.text || "(empty)";
      fill(body, tab === "result" ? prose(display) : h("pre", { class: "text" }, display),
        r.cut && h("p", { class: "note" }, "Showing the first " + bytes(cap) + "."));
    } catch (e) {
      if (signal.aborted) return;
      if (body === historyPreview) held.preview = null;
      note("Could not load evidence. " + e.message);
    }
  }

  function previewEvidence(ref) {
    const ctl = new AbortController();
    const body = h("div", { class: "answer" });
    const origin = held;
    const dialog = h("dialog", {
      id: "evidence", class: "shortcuts fault", "aria-label": ref.title,
      onclick: e => { if (e.target === dialog) dialog.close(); },
      onclose: () => {
        ctl.abort();
        dialog.remove();
        if (origin && held === origin && progress.open && !progress.hidden) focusMilestone();
      },
    }, h("div", { class: "shortcuts-content" },
      h("div", { class: "shortcuts-head" }, h("h2", null, ref.title),
        h("button", { type: "button", class: "icon-btn", "aria-label": "Close", onclick: () => dialog.close() }, "×")),
      body));
    document.body.append(dialog);
    dialog.showModal();
    return readEvidence(body, ref, RESULT_CAP, ctl.signal);
  }

  function recentInsight(history) {
    for (const [i, m] of history.entries()) {
      if (m.kind === "answer" || m.kind === "check") continue;
      if (m.kind !== "insight") return;
      // A check may include a more recent result. Compare attempts even
      // when two runs of the same task produced identical bytes.
      for (const row of history.slice(0, i)) {
        for (const s of row.sources || []) {
          if (s.result && !s.check && !m.sources?.some(c => c.attempt === s.attempt && c.result === s.result)) return;
        }
      }
      return m;
    }
  }

  function recentDiscovery(history) {
    // Never mask a newer failure, lost attempt, or cancellation behind an older discovery.
    for (const m of history) {
      if (m.kind === "failed" || m.kind === "lost" || m.kind === "cancelled") return null;
      if (m.kind === "warning" || m.kind === "decision" || m.kind === "finding") return m;
      if (m.kind === "done" || m.kind === "applied" || m.kind === "closed") return null;
    }
    return null;
  }

  function boardRowsOf(page) {
    return (page?.board || []).slice().reverse().map(b => ({
      seq: b.seq,
      t: b.t,
      kind: b.kind,
      text: S.scrub
        ? `${b.from} posted a ${b.kind} (hidden in presentation mode)`
        : `${b.from}${b.validity && b.validity !== "current" ? " [" + b.validity + "]" : ""}: ${(b.body || "").split("\n")[0]}`,
      sources: [{ agent: b.from.startsWith("lead") ? "" : b.from, message_id: b.id }],
    }));
  }

  let historyFilter = "all"; // "all" | "board"
  const progress = $("progress"), milestones = $("milestones");
  const historyPosition = h("span", { class: "mono muted" });
  const historyTitle = h("bdi", { class: "mono ell", "aria-live": "polite" });
  const sourceCount = h("span", { class: "mono" });
  const sourcePicker = h("div", { class: "source-picker" },
    h("button", { class: "icon-btn", type: "button", "aria-label": "Previous source", onclick: () => moveSource(-1, false) }, "←"),
    sourceCount,
    h("button", { class: "icon-btn", type: "button", "aria-label": "Next source", onclick: () => moveSource(1, false) }, "→"));
  const historyFilterBtn = h("button", {
    type: "button", class: "link", title: "Toggle Discoveries-only filter",
    onclick: () => { historyFilter = historyFilter === "board" ? "all" : "board"; refreshHistory(); },
  }, "Discoveries");
  const historyOpen = h("button", { type: "button", class: "btn", onclick: () => openEvidence(held.ref) }, "Open ↵");
  const historyRefresh = h("button", { type: "button", class: "link", title: "Refresh waits and history (Home)", onclick: refreshHistory }, "Refresh");
  const historyPreview = h("div", { class: "history-preview", tabindex: 0, "aria-label": "Evidence preview" });
  progress.append(h("div", { class: "history-detail" },
    h("div", { class: "history-tools" }, historyPosition, sourcePicker, historyTitle, historyFilterBtn, historyOpen, historyRefresh),
    historyPreview));

  let held = null, historyDrawer = null;
  function focusMilestone() {
    const row = milestones.children[held.index];
    row.focus({ preventScroll: true });
    row.scrollIntoView({ block: "nearest" });
  }
  function returnToHistory() {
    const origin = historyDrawer;
    historyDrawer = null;
    if (!origin || origin !== held || progress.hidden || !progress.open) return false;
    focusMilestone();
    return true;
  }
  function moveSource(delta, focus = true) {
    const n = held.rows[held.index].sources?.length || 0;
    if (n > 1) selectHistory(held.index, (held.source + n + delta) % n, focus);
  }

  function selectHistory(index, source = index === held.index ? held.source : 0, focus = true) {
    const row = milestones.children[index];
    if (!row) return;
    if (index !== held.index || source !== held.source || !held.ctl) {
      held.ctl?.abort();
      const old = milestones.children[held.index];
      if (old) {
        old.tabIndex = -1;
        old.setAttribute("aria-current", "false");
        old.lastElementChild.children[held.source]?.setAttribute("aria-current", "false");
      }
      held.index = index;
      held.source = source;
      held.ctl = new AbortController();
      held.preview = null;
      row.tabIndex = 0;
      row.setAttribute("aria-current", "true");
      row.lastElementChild.children[source]?.setAttribute("aria-current", "true");

      const m = held.rows[index], sources = m.sources || [];
      const ref = held.ref = sources.length ? citation(sources[source], m.kind) : null;
      text(historyPosition, (index + 1) + "/" + held.rows.length);
      sourcePicker.hidden = sources.length < 2;
      text(sourceCount, (source + 1) + "/" + sources.length);
      text(historyTitle, ref?.title || "Run event");
      historyOpen.hidden = !ref;
      // Do not subscribe to live streams just to browse history.
      historyPreview.hidden = !ref?.digest && !ref?.s.message_id;
      historyPreview.scrollTop = 0;
      if (historyPreview.hidden) historyPreview.replaceChildren();
      else readEvidence(historyPreview, ref, 8 * KiB, held.ctl.signal);
    }
    if (focus) focusMilestone();
  }

  function clearHistory() {
    held?.ctl?.abort();
    held = historyDrawer = null;
    milestones.replaceChildren();
    historyPreview.replaceChildren();
  }
  function refreshHistory() {
    clearHistory();
    renderProgress();
    if (held) focusMilestone();
  }

  function toggleHistory() {
    if (progress.open && S.follow) {
      S.follow = false;
      $("resume").hidden = false;
      setURL(true);
    }
    renderProgress();
    syncInsights();
  }
  progress.addEventListener("toggle", toggleHistory);

  function historyKey(e) {
    if (progress.hidden || S.drawer || $("app").classList.contains("rail-on")) return false;
    const key = e.key;
    if (key === "h" || key === "H") {
      if (!e.repeat) {
        progress.open = !progress.open;
        toggleHistory();
        if (held) focusMilestone();
        else focusAgent();
      }
      return true;
    }
    if (!held || !progress.open || !progress.contains(e.target)) return false;
    if (key === "Escape") {
      progress.open = false;
      toggleHistory();
      focusAgent();
      return true;
    }
    if (e.target === historyPreview) return false; // native preview scrolling
    const { index, rows } = held;
    const step = Math.max(1, Math.floor(milestones.clientHeight / Math.max(1, milestones.children[index].offsetHeight)) - 1);
    switch (key) {
      case "Enter":
        if (e.target.closest("button, a, summary")) return false;
        if (held.ref && !e.repeat) openEvidence(held.ref);
        break;
      case "ArrowLeft": moveSource(-1); break;
      case "ArrowRight": moveSource(1); break;
      case "ArrowUp": case "k": selectHistory(Math.max(0, index - 1)); break;
      case "ArrowDown": case "j": selectHistory(Math.min(rows.length - 1, index + 1)); break;
      case "PageUp": selectHistory(Math.max(0, index - step)); break;
      case "PageDown": selectHistory(Math.min(rows.length - 1, index + step)); break;
      case "End": selectHistory(rows.length - 1); break;
      case "Home": refreshHistory(); break;
      default: return false;
    }
    return true;
  }

  function renderProgress() {
    const summary = progress.firstElementChild;
    if (progress.dataset.run !== S.runId) {
      progress.dataset.run = S.runId;
      progress.open = false;
    }
    if (!progress.open && held) clearHistory();
    const waits = S.page?.waits || [], history = S.page?.history || [];
    progress.hidden = !S.page || S.view === "nodes" || (!held && !waits.length && !history.length);
    if (progress.hidden) {
      if (held) {
        held.ctl?.abort();
        held.ctl = null;
      } else progress.open = false;
      return;
    }

    // Retain the same nodes, scroll offsets, and cited bytes on every watch
    // update. A generated insight and a fact can share a sequence number.
    const stamp = progress.open && JSON.stringify([waits, history]);
    if (held) {
      const n = history.filter(m => !held.seen.has(m.kind + ":" + m.seq)).length;
      const changed = held.stamp !== stamp;
      text(summary.lastElementChild, n ? n + " new · Refresh to update" : changed ? "Updates available" : "Snapshot");
      historyRefresh.className = changed ? "btn on" : "link";
      if (!held.ctl) selectHistory(held.index, held.source, false);
      return;
    }
    const boardCount = (S.page?.board || []).filter(b => b.validity === "current" || b.validity === "provisional" || b.validity === "partial").length;
    historyFilterBtn.hidden = !((S.page?.board || []).length);
    historyFilterBtn.className = historyFilter === "board" ? "btn on" : "link";
    text(historyFilterBtn, historyFilter === "board" ? "All events" : `Discoveries (${boardCount})`);
    const heading = h("span", { class: "eyebrow" }, "History", history.length ? h("span", { class: "count" }, history.length) : null);
    const waiting = waits.length ? h("span", { class: "pill wait" }, waits.length + " waiting") : null;
    if (!progress.open) {
      const first = waits[0] || recentDiscovery(history) || recentInsight(history) || history[0];
      fill(summary, heading, waiting || milestoneTag(first),
        h("bdi", { class: "grow ell", title: first.text }, first.text),
        !waiting && when(T(first.t), "muted"));
      return;
    }
    const rows = historyFilter === "board" ? boardRowsOf(S.page) : [...waits, ...history];
    const waitLen = historyFilter === "board" ? 0 : waits.length;
    held = { stamp, rows, seen: new Set(history.map(m => m.kind + ":" + m.seq)), index: -1 };
    milestones.tabIndex = -1; // Only the selected list item is in the Tab order.
    historyRefresh.className = "link";
    fill(summary, heading, waiting, h("span", { class: "history-hint muted" }, "↑↓ Select · ←→ Source · Enter Open"),
      h("span", { class: "grow ell" }, "Snapshot"));
    fill(milestones, held.rows.map((m, i) => {
      const current = i < waitLen;
      const t = T(m.t);
      return h("li", { tabindex: "-1", onclick: e => {
        if (!e.target.closest("button")) selectHistory(i);
      } },
        current ? h("span", { class: "mono muted" }, "Snapshot")
          : h("time", { class: "mono muted", datetime: m.t, title: abs(t) }, isNaN(t) ? "" : seconds.format(t)),
        current ? h("span", { class: "pill wait" }, "waiting") : milestoneTag(m),
        h("div", null, h("bdi", null, m.text),
          m.kind === "insight" && h("div", { class: "via" }, provenance(m))),
        h("div", { class: "sources" }, (m.sources || []).map((s, j) => sourceButton(s, m.kind, () => selectHistory(i, j)))));
    }));
    milestones.scrollTop = 0;
    selectHistory(0, 0, false);
  }

