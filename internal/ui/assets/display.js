  // Presentation mode affects labels and previews only. Never rewrite the
  // identity used to navigate a run, select an agent, or fetch an artifact.
  const aliases = new Map();
  let hostPattern;
  function rememberHosts(names) {
    const size = aliases.size;
    for (const name of names) {
      if (name && !aliases.has(name.toLowerCase())) aliases.set(name.toLowerCase(), "node-" + (aliases.size + 1));
    }
    if (size === aliases.size) return;
    const escaped = [...aliases.keys()].sort((a, b) => b.length - a.length)
      .map(s => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"));
    hostPattern = new RegExp("(?<![\\w-])(?:" + escaped.join("|") + ")(?![\\w-])", "gi");
  }

  function displayText(value) {
    const str = String(value ?? "");
    if (!S.scrub) return str;
    const clean = str.replace(/\/(?:home|work|Users|tmp|var|opt)\/[^\s'"\x60]+/g, m => m.split("/").filter(Boolean).at(-1) || "local");
    return hostPattern ? clean.replace(hostPattern, name => aliases.get(name.toLowerCase())) : clean;
  }

  function prepare(data, url) {
    if (!S.scrub) return data;
    if (url === "/v1/nodes") {
      rememberHosts(data.map(n => n.id));
    } else if (url === "/ui/runs") {
      for (const r of data) delete r.generated_title;
    } else if (data.run) {
      rememberHosts(data.agents.flatMap(a => [a.node, ...a.attempts.map(b => b.node), ...(a.checks || []).map(c => c.node)]));
      rememberHosts((data.history || []).map(m => m.node));
      // A lead can apply patches without ever registering a worker.
      // Checkout identities can contain arbitrary host names and paths.
      for (const m of data.run.members || []) delete m.checkout;
      for (const a of data.agents) {
        for (const receipt of a.applied_in || []) delete receipt.checkout;
      }
      delete data.run.generated_title;
      const isBoardKind = k => k === "finding" || k === "warning" || k === "decision" || k === "retraction";
      data.history = data.history?.filter(m => m.kind !== "insight").map(m => {
        if (!isBoardKind(m.kind)) return m;
        const who = m.sources?.[0]?.agent || "lead";
        return { ...m, text: `${who} posted a ${m.kind} (hidden in presentation mode)` };
      });
      if (data.messages) {
        data.messages = data.messages.map(m => m.to === "board" ? { ...m, body: "(hidden in presentation mode)" } : m);
      }
      if (data.board) {
        data.board = data.board.map(b => ({ ...b, body: "(hidden in presentation mode)" }));
      }
    }
    return data;
  }

  function displaySettings() {
    const display = $("display"), present = $("present"), light = $("lightTheme"), insights = $("insights");
    present.checked = S.scrub;
    insights.checked = S.insights;
    insights.disabled = S.scrub;
    light.checked = document.documentElement.dataset.theme === "light";
    $("displayBtn").classList.toggle("on", S.scrub);
    $("displayBtn").title = S.scrub ? "Presentation mode on" : "Display settings";
    $("displayBtn").addEventListener("click", () => { display.showModal(); syncInsights(); });
    display.addEventListener("click", e => { if (e.target === display) display.close(); });
    display.addEventListener("close", syncInsights);
    light.addEventListener("change", () => {
      const theme = light.checked ? "light" : "dark";
      document.documentElement.dataset.theme = theme;
      store.set("theme", theme);
    });
    insights.addEventListener("change", () => {
      S.insights = insights.checked;
      store.set("insights", S.insights ? "1" : "");
      syncInsights();
    });
    present.addEventListener("change", () => {
      // Drop all held history, drawer artifacts and in-flight streams, even
      // when the user was looking at a snapshot from an earlier attempt.
      store.set("present", present.checked ? "1" : "");
      if (store.get("present", "") !== (present.checked ? "1" : "")) {
        present.checked = S.scrub;
        text($("presentHelp"), "Settings could not be saved. Presentation mode is " + (S.scrub ? "on." : "off."));
        return;
      }
      S.scrub = true;
      syncInsights();
      document.body.hidden = true;
      location.reload();
    });
  }
