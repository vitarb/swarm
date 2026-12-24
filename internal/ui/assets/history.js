  // ---- Consolidated Run Board & Log overlay ---------------------------------

  const provenance = m => "Generated" + (m.model ? " by " + m.model : "") + (m.node ? " on " + m.node : "");
  const isBoardKind = k => k === "finding" || k === "warning" || k === "decision" || k === "retraction";
  const isBoardActive = b => b && (b.validity === "current" || b.validity === "provisional" || b.validity === "partial");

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
    }, h("bdi", { class: "mono" }, s.agent || "lead"), ref.label && " " + ref.label);
  }

  // The drawer follows retries. Prefer the exact immutable artifact whenever
  // a source names one, and never substitute a different attempt's stream.
  function openEvidence(ref) {
    const { s, tab, digest } = ref;
    const agent = s.agent ? agentById(s.agent) : null;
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
      if (S.scrub && isBoardKind(message.kind)) {
        return note(`${message.from} posted a ${message.kind} (hidden).`);
      }
      const value = message.body || "";
      return fill(body, prose(value.slice(0, cap) + (value.length > cap ? "…" : "")));
    }
    if (!/^[a-f0-9]{64}$/.test(digest)) return note("No output was recorded.");
    note("Loading…");
    try {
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
      for (const row of history.slice(0, i)) {
        for (const s of row.sources || []) {
          if (s.result && !s.check && !m.sources?.some(c => c.attempt === s.attempt && c.result === s.result)) return;
        }
      }
      return m;
    }
  }

  // Ranked active Board headlines using the shared Go Page.board_headlines order.
  function rankedBoardEntries(page) {
    const board = page?.board || [];
    if (!board.length) return [];
    const byId = new Map(board.map(b => [b.id, b]));
    const ids = page.board_headlines?.length ? page.board_headlines
      : board.slice().reverse().filter(isBoardActive).map(b => b.id);
    return ids.map(id => byId.get(id)).filter(Boolean);
  }

  function boardHeadlineText(b) {
    if (S.scrub) return `${b.from} posted a ${b.kind} (hidden)`;
    const first = (b.body || "").split("\n")[0].trim();
    const prefix = [b.from, b.track && b.track, b.validity && b.validity !== "current" ? "[" + b.validity + "]" : ""].filter(Boolean).join(" · ");
    return prefix ? `${prefix}: ${first}` : first;
  }

  function boardRowsOf(page, activeOnly, trackFilter) {
    const all = (page?.board || []).slice().reverse();
    return all.filter(b => {
      if (activeOnly && !isBoardActive(b)) return false;
      if (trackFilter === "__runwide__") return !b.track;
      if (trackFilter && trackFilter !== "all") return b.track === trackFilter;
      return true;
    }).map(b => ({
      seq: b.seq,
      change_seq: b.change_seq || b.seq,
      t: b.t,
      kind: b.kind,
      board_id: b.id,
      validity: b.validity,
      track: b.track,
      supersedes: b.supersedes,
      superseded_by: b.superseded_by,
      text: boardHeadlineText(b),
      sources: [{ agent: b.from.startsWith("lead") ? "" : b.from, message_id: b.id }],
    }));
  }

  // Per-run overlay & filter state (reset on run switch).
  let historyMode = "history";   // "board" | "history"
  let boardValidityFilter = "active"; // "active" | "all"
  let boardTrackFilter = "all";       // "all" | "__runwide__" | <track>
  let progressReturnFocus = null;

  const progress = $("progress"), milestones = $("milestones");
  const historyPosition = h("span", { class: "mono muted" });
  const historyTitle = h("bdi", { class: "mono ell", "aria-live": "polite" });
  const sourceCount = h("span", { class: "mono" });
  const sourcePicker = h("div", { class: "source-picker" },
    h("button", { class: "icon-btn", type: "button", "aria-label": "Previous source", onclick: () => moveSource(-1, false) }, "←"),
    sourceCount,
    h("button", { class: "icon-btn", type: "button", "aria-label": "Next source", onclick: () => moveSource(1, false) }, "→"));
  const modeBoardBtn = h("button", {
    type: "button", onclick: () => switchProgressMode("board"),
  }, "Board");
  const modeHistoryBtn = h("button", {
    type: "button", onclick: () => switchProgressMode("history"),
  }, "Log");
  const modeSeg = h("div", { class: "seg", role: "group", "aria-label": "Panel mode" }, modeBoardBtn, modeHistoryBtn);
  const valActiveBtn = h("button", {
    type: "button", onclick: () => { boardValidityFilter = "active"; refreshHistory(); },
  }, "Active");
  const valAllBtn = h("button", {
    type: "button", onclick: () => { boardValidityFilter = "all"; refreshHistory(); },
  }, "All");
  const validitySeg = h("div", { class: "seg", role: "group", "aria-label": "Board validity" }, valActiveBtn, valAllBtn);
  const trackSelect = h("select", {
    class: "filter", "aria-label": "Filter board by track",
    onchange: e => { boardTrackFilter = e.target.value; refreshHistory(); },
  });
  const staleBadge = h("span", { class: "board-stale-badge", hidden: true });
  const progressBar = h("div", { class: "progress-bar" }, modeSeg, validitySeg, trackSelect, staleBadge);
  const progressEmpty = h("div", { class: "progress-empty", hidden: true });
  const historyOpen = h("button", { type: "button", class: "btn", onclick: () => held?.ref && openEvidence(held.ref) }, "Open ↵");
  const historyRefresh = h("button", { type: "button", class: "link", title: "Refresh waits, board, and log (Home)", onclick: refreshHistory }, "Refresh");
  const historyPreview = h("div", { class: "history-preview", tabindex: 0, "aria-label": "Evidence preview" });
  const historyDetail = h("div", { class: "history-detail" },
    h("div", { class: "history-tools" }, historyPosition, sourcePicker, historyTitle, historyOpen, historyRefresh),
    historyPreview);
  const progressSheet = h("div", { class: "progress-sheet" }, progressBar, progressEmpty, milestones, historyDetail);
  progress.append(progressSheet);

  let held = null, historyDrawer = null;

  function progressAvailable(p = S.page) {
    if (!p || S.view === "nodes") return false;
    return !!(held || p.waits?.length || p.history?.length || p.board?.length);
  }

  function focusMilestone() {
    if (!held || !held.rows.length) {
      progress.firstElementChild?.focus?.({ preventScroll: true });
      return;
    }
    const row = milestones.children[held.index];
    if (!row) return;
    row.focus({ preventScroll: true });
    row.scrollIntoView({ block: "nearest" });
  }

  function closeProgressSheet(restore = true) {
    if (!progress.open) return;
    progress.open = false;
    toggleHistory();
    if (!restore) return;
    const target = progressReturnFocus;
    progressReturnFocus = null;
    if (target && document.contains?.(target) && target.offsetParent !== null) {
      target.focus?.({ preventScroll: true });
    } else {
      focusAgent();
    }
  }

  function openProgressMode(mode, focusEntryId = "") {
    if (!progressAvailable()) return;
    if (!progress.open) progressReturnFocus = document.activeElement;
    if (mode === "board" && !(S.page?.board?.length)) mode = "history";
    historyMode = mode;
    if (mode === "board" && focusEntryId) {
      const target = (S.page?.board || []).find(b => b.id === focusEntryId);
      if (target && !isBoardActive(target)) boardValidityFilter = "all";
      boardTrackFilter = "all";
    }
    progress.open = true;
    clearHistory();
    toggleHistory();
    if (held && focusEntryId) {
      const idx = held.rows.findIndex(r => r.board_id === focusEntryId);
      if (idx >= 0) selectHistory(idx, 0, true);
      else focusMilestone();
    } else if (held) {
      focusMilestone();
    }
  }

  function switchProgressMode(mode) {
    if (mode === "board" && !(S.page?.board?.length)) return;
    if (historyMode === mode && progress.open) return;
    historyMode = mode;
    if (!progress.open) openProgressMode(mode);
    else refreshHistory();
  }

  function returnToHistory() {
    const origin = historyDrawer;
    historyDrawer = null;
    if (!origin || origin !== held || progress.hidden || !progress.open) return false;
    focusMilestone();
    return true;
  }

  function moveSource(delta, focus = true) {
    if (!held || !held.rows.length) return;
    const n = held.rows[held.index]?.sources?.length || 0;
    if (n > 1) selectHistory(held.index, (held.source + n + delta) % n, focus);
  }

  function updateStaleValidityBadge() {
    if (!held || !held.rows.length) {
      staleBadge.hidden = true;
      return;
    }
    const m = held.rows[held.index];
    if (!m?.board_id) {
      staleBadge.hidden = true;
      return;
    }
    const live = (S.page?.board || []).find(b => b.id === m.board_id);
    if (!live || live.validity !== m.validity || live.superseded_by !== m.superseded_by) {
      text(staleBadge, live ? `Now ${live.validity}${live.superseded_by ? " by " + live.superseded_by : ""}` : "Entry changed");
      staleBadge.hidden = false;
    } else {
      staleBadge.hidden = true;
    }
  }

  function selectHistory(index, source = index === held.index ? held.source : 0, focus = true) {
    if (!held || !held.rows.length) {
      text(historyPosition, "0/0");
      sourcePicker.hidden = true;
      text(historyTitle, historyMode === "board" ? "No matching board entries" : "No events");
      historyOpen.hidden = true;
      historyPreview.hidden = true;
      historyPreview.replaceChildren();
      staleBadge.hidden = true;
      return;
    }
    const row = milestones.children[index];
    if (!row) return;
    if (index !== held.index || source !== held.source || !held.ctl) {
      held.ctl?.abort();
      const old = milestones.children[held.index];
      if (old) {
        old.tabIndex = -1;
        old.setAttribute("aria-current", "false");
        old.lastElementChild?.children?.[held.source]?.setAttribute?.("aria-current", "false");
      }
      held.index = index;
      held.source = source;
      held.ctl = new AbortController();
      held.preview = null;
      row.tabIndex = 0;
      row.setAttribute("aria-current", "true");
      row.lastElementChild?.children?.[source]?.setAttribute?.("aria-current", "true");

      const m = held.rows[index], sources = m.sources || [];
      const ref = held.ref = sources.length ? citation(sources[source], m.kind) : null;
      text(historyPosition, (index + 1) + "/" + held.rows.length);
      sourcePicker.hidden = sources.length < 2;
      text(sourceCount, (source + 1) + "/" + sources.length);
      text(historyTitle, ref?.title || (m.board_id ? `Board ${m.board_id}` : "Run event"));
      historyOpen.hidden = !ref;
      historyPreview.hidden = !ref?.digest && !ref?.s.message_id;
      historyPreview.scrollTop = 0;
      if (historyPreview.hidden) historyPreview.replaceChildren();
      else readEvidence(historyPreview, ref, 8 * KiB, held.ctl.signal);
      updateStaleValidityBadge();
    }
    if (focus) focusMilestone();
  }

  function clearHistory() {
    held?.ctl?.abort();
    held = historyDrawer = null;
    milestones.replaceChildren();
    historyPreview.replaceChildren();
    staleBadge.hidden = true;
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
    if (!progressAvailable() || S.drawer || $("app").classList.contains("rail-on")) return false;
    const key = e.key;
    if (key === "b" || key === "B") {
      if (!e.repeat) {
        if (!(S.page?.board?.length)) return false;
        if (progress.open && historyMode === "board") closeProgressSheet(true);
        else openProgressMode("board");
      }
      return true;
    }
    if (key === "h" || key === "H") {
      if (!e.repeat) {
        if (progress.open && historyMode === "history") closeProgressSheet(true);
        else openProgressMode("history");
      }
      return true;
    }
    if (!held || !progress.open || !progress.contains(e.target)) return false;
    if (key === "Escape") {
      closeProgressSheet(true);
      return true;
    }
    if (e.target === historyPreview) return false;
    const { index, rows } = held;
    if (!rows.length) {
      if (key === "Home") { refreshHistory(); return true; }
      return false;
    }
    const step = Math.max(1, Math.floor(milestones.clientHeight / Math.max(1, milestones.children[index]?.offsetHeight || 30)) - 1);
    switch (key) {
      case "Enter":
        if (e.target.closest("button, a, summary, select")) return false;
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

  function syncTrackOptions(board) {
    const tracks = [...new Set(board.map(b => b.track).filter(Boolean))].sort();
    const hasRunWide = board.some(b => !b.track);
    const opts = [["all", "Track: All"]];
    if (hasRunWide) opts.push(["__runwide__", "Run-wide"]);
    for (const tr of tracks) opts.push([tr, tr]);
    const sig = JSON.stringify(opts);
    if (trackSelect.dataset.sig !== sig) {
      trackSelect.dataset.sig = sig;
      trackSelect.replaceChildren(...opts.map(([v, label]) => h("option", { value: v }, label)));
    }
    if (!opts.some(([v]) => v === boardTrackFilter)) boardTrackFilter = "all";
    trackSelect.value = boardTrackFilter;
    trackSelect.hidden = historyMode !== "board" || opts.length <= 2;
  }

  function boardFingerprint(board) {
    return (board || []).map(b => `${b.id}:${b.seq}:${b.change_seq || b.seq}:${b.validity}:${b.superseded_by || ""}`);
  }

  function renderProgress() {
    const summary = progress.firstElementChild;
    if (progress.dataset.run !== S.runId) {
      progress.dataset.run = S.runId;
      progress.open = false;
      historyMode = "history";
      boardValidityFilter = "active";
      boardTrackFilter = "all";
      progressReturnFocus = null;
    }
    if (!progress.open && held) clearHistory();
    const waits = S.page?.waits || [], history = S.page?.history || [], board = S.page?.board || [];
    progress.hidden = !progressAvailable();
    if (progress.hidden) {
      if (held) {
        held.ctl?.abort();
        held.ctl = null;
      } else progress.open = false;
      return;
    }

    const activeBoardCount = S.page?.board_active ?? board.filter(isBoardActive).length;
    const totalBoardCount = board.length;
    if (historyMode === "board" && !totalBoardCount) historyMode = "history";

    // Fingerprint includes waits, history, AND board identity/validity/supersession.
    const stamp = progress.open && JSON.stringify([waits, history, boardFingerprint(board)]);
    if (held) {
      const n = historyMode === "board"
        ? board.filter(b => !held.seenBoard.has(`${b.id}:${b.change_seq || b.seq}:${b.validity}`)).length
        : history.filter(m => !held.seen.has(m.kind + ":" + m.seq)).length;
      const changed = held.stamp !== stamp;
      text(summary.lastElementChild, n ? n + " new · Refresh to update" : changed ? "Updates available" : "Snapshot");
      historyRefresh.className = changed ? "btn on" : "link";
      updateStaleValidityBadge();
      if (!held.ctl) selectHistory(held.index, held.source, false);
      return;
    }

    const headingLabel = historyMode === "board" ? "Board" : "Log";
    const headingCount = historyMode === "board"
      ? `${activeBoardCount}/${totalBoardCount}`
      : (history.length ? String(history.length) : "");
    const heading = h("span", { class: "eyebrow" }, headingLabel, headingCount ? h("span", { class: "count" }, headingCount) : null);
    const waiting = waits.length ? h("span", { class: "pill wait" }, waits.length + " waiting") : null;

    if (!progress.open) {
      const topBoard = rankedBoardEntries(S.page)[0] || null;
      const firstFail = history.find(m => m.kind === "failed" || m.kind === "lost");
      const first = waits[0] || (firstFail && (!topBoard || firstFail.seq > topBoard.seq) ? firstFail : null)
        || (topBoard ? { kind: topBoard.kind, t: topBoard.t, text: boardHeadlineText(topBoard), board_id: topBoard.id } : null)
        || recentInsight(history)
        || history[0]
        || (board[0] ? { kind: board.at(-1).kind, t: board.at(-1).t, text: boardHeadlineText(board.at(-1)), board_id: board.at(-1).id } : null);
      const triggers = h("span", { class: "summary-triggers" },
        totalBoardCount > 0 ? h("button", {
          type: "button",
          class: activeBoardCount > 0 ? "btn" : "link",
          title: "Open Run Board (b)",
          onclick: e => { e.preventDefault(); e.stopPropagation(); openProgressMode("board"); },
        }, activeBoardCount > 0 ? `Board ${activeBoardCount}` : `Board 0/${totalBoardCount}`) : null,
        h("button", {
          type: "button",
          class: "link",
          title: "Open Run Log (h)",
          onclick: e => { e.preventDefault(); e.stopPropagation(); openProgressMode("history"); },
        }, history.length ? `Log ${history.length}` : "Log"));
      fill(summary,
        h("span", { class: "eyebrow" }, topBoard && !waits.length ? "Board" : "Progress",
          activeBoardCount > 0 ? h("span", { class: "count" }, activeBoardCount) : (history.length ? h("span", { class: "count" }, history.length) : null)),
        waiting || (first ? milestoneTag(first) : null),
        first ? h("bdi", { class: "grow ell", title: S.scrub && isBoardKind(first.kind) ? "" : first.text }, first.text) : h("span", { class: "grow" }),
        !waiting && first?.t && when(T(first.t), "muted"),
        triggers);
      return;
    }

    // Update switchable overlay toolbar controls.
    modeBoardBtn.hidden = !totalBoardCount;
    modeBoardBtn.className = historyMode === "board" ? "on" : "";
    text(modeBoardBtn, `Board ${activeBoardCount}/${totalBoardCount}`);
    modeHistoryBtn.className = historyMode === "history" ? "on" : "";
    text(modeHistoryBtn, history.length ? `Log ${history.length}` : "Log");
    validitySeg.hidden = historyMode !== "board";
    valActiveBtn.className = boardValidityFilter === "active" ? "on" : "";
    valAllBtn.className = boardValidityFilter === "all" ? "on" : "";
    syncTrackOptions(board);

    const rows = historyMode === "board"
      ? boardRowsOf(S.page, boardValidityFilter === "active", boardTrackFilter)
      : [...waits, ...history];
    const waitLen = historyMode === "board" ? 0 : waits.length;
    held = {
      stamp, rows,
      seen: new Set(history.map(m => m.kind + ":" + m.seq)),
      seenBoard: new Set(board.map(b => `${b.id}:${b.change_seq || b.seq}:${b.validity}`)),
      index: -1,
    };
    milestones.tabIndex = -1;
    historyRefresh.className = "link";
    fill(summary, heading, waiting,
      h("span", { class: "history-hint muted" }, "b Board · h Log · ↑↓ Select · Enter Open · Esc Close"),
      h("span", { class: "grow ell" }, "Snapshot"));
    progressEmpty.hidden = rows.length > 0;
    if (!rows.length) {
      text(progressEmpty, historyMode === "board"
        ? (boardValidityFilter === "active" ? "No active board entries match this filter. Switch to All to view archived entries." : "No board entries match this track.")
        : "No events recorded yet.");
      milestones.replaceChildren();
      selectHistory(0, 0, false);
      return;
    }
    fill(milestones, held.rows.map((m, i) => {
      const current = i < waitLen;
      const t = T(m.t);
      const metaParts = [];
      if (m.board_id) {
        metaParts.push(m.board_id);
        if (m.track) metaParts.push(m.track);
        else metaParts.push("run-wide");
        if (m.validity) metaParts.push(m.validity);
        if (m.supersedes) metaParts.push("supersedes " + m.supersedes);
        if (m.superseded_by) metaParts.push("superseded by " + m.superseded_by);
      }
      return h("li", { tabindex: "-1", onclick: e => {
        if (!e.target.closest("button")) selectHistory(i);
      } },
        current ? h("span", { class: "mono muted" }, "Snapshot")
          : h("time", { class: "mono muted", datetime: m.t, title: abs(t) }, isNaN(t) ? "" : seconds.format(t)),
        current ? h("span", { class: "pill wait" }, "waiting") : milestoneTag(m),
        h("div", null,
          h("bdi", null, m.text),
          metaParts.length ? h("span", { class: "board-meta mono" }, metaParts.join(" · ")) : null,
          m.kind === "insight" && h("div", { class: "via" }, provenance(m))),
        h("div", { class: "sources" }, (m.sources || []).map((s, j) => sourceButton(s, m.kind, () => selectHistory(i, j)))));
    }));
    milestones.scrollTop = 0;
    selectHistory(0, 0, false);
  }
