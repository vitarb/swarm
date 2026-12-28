  // ---- Optional display inference ------------------------------------------

  // Only the open run can request work. Polls may replace the page many
  // times during the initial pause, so keep deadlines on the selection.
  let insightRun = null;
  function syncInsights() {
    if (S.authExpired) {
      if (insightRun) {
        clearTimeout(insightRun.timer);
        insightRun.ctl.abort();
        insightRun = null;
      }
      return;
    }
    const p = S.page, id = S.runId, focus = document.activeElement;
    const visible = S.insights && !S.scrub && !document.hidden && !S.missing &&
      !S.nodesStale && !disconnected.has("run") &&
      id && p?.run?.id === id && p.run.status === "open" && p.agents?.length && S.view !== "nodes" &&
      matchesRun(p.run, S.filter.trim().toLowerCase()) && !$("app").classList.contains("rail-on") &&
      (!focus?.closest("#rail") || focus.closest(".card.on")) &&
      !["progress", "evidence", "display", "shortcuts", "fault"].some(key => $(key)?.open);
    if (!visible || insightRun?.id !== id) {
      if (insightRun) {
        clearTimeout(insightRun.timer);
        insightRun.ctl.abort();
        insightRun = null;
      }
      if (!visible) return;
      insightRun = { id, ctl: new AbortController(), nextSummary: 0 };
    }

    const run = insightRun, now = Date.now();
    const agents = p.agents, settled = agents.every(a => a.settled);
    // The goal follows the original agent even if its title is just an ID.
    const firstInput = agents.find(a => a.title && a.title !== a.id)?.title;
    const title = !p.run.generated_title && firstInput && (!p.run.title || p.run.title === agents[0].title) &&
      agents.some(a => a.title && a.title !== firstInput && a.title !== a.id);
    const titleRetry = 30000 + 750; // Offer cooldown plus one title budget for transit.
    const summaryInterval = 20000;

    function hint(kind, key, delay, retry) {
      // The server owns admission, cooldown and coalescing across viewers.
      const summary = kind === "summary";
      if (!key || !S.nodes?.some(n => n.inference?.some(m => m.summary && (!summary || m.supports_history)))) {
        run[kind] = null;
        return Infinity;
      }
      let job = run[kind];
      if (!job || key !== job.key || settled !== job.settled) {
        // Settlement may have freed the last worker. Otherwise respect
        // the previous request interval, even if newer evidence arrived.
        const changed = job && settled !== job.settled;
        const earliest = summary && !(settled && changed) ? run.nextSummary : 0;
        const previous = job && !changed ? job.due : Infinity;
        const due = Math.max(earliest, Math.min(previous, now + delay));
        job = run[kind] = { key, settled, due, tries: 0 };
      }
      if (now >= job.due) {
        job.tries++;
        if (summary) run.nextSummary = now + retry;
        job.due = (settled ? job.tries < 2 : summary) ? now + retry : Infinity;
        const signal = AbortSignal.any([run.ctl.signal, AbortSignal.timeout(3000)]);
        // The run watch delivers accepted text. Failure leaves facts visible.
        fetch("/v1/runs/" + encodeURIComponent(id) + "/" + kind,
          { method: "POST", mode: "same-origin", redirect: "error", signal })
          .then(r => { if (r && !r.ok) checkAuth(r.status); })
          .catch(() => {});
      }
      return job.due;
    }

    clearTimeout(run.timer);
    const next = Math.min(hint("title", title && agents.length, 500, titleRetry),
      hint("summary", p.summary_pending, 1500, summaryInterval));
    if (Number.isFinite(next)) run.timer = setTimeout(syncInsights, next - now);
  }
