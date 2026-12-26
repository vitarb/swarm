  // ---- Live agents ----------------------------------------------------------

  // Highlight only the supplied edit excerpt. Keep indentation and never
  // interpret code as HTML, including in the drawer's log view.
  function liveCode(file, code) {
    const name = displayText(file);
    const raw = displayText(code).replace(/\r\n/g, "\n");
    const snippet = raw.length > 8192 ? raw.slice(0, 8192) + "\n…" : raw;
    const box = h("div", { class: "live-code" }, name && h("div", { class: "live-file mono ell", title: name }, name));
    if (!snippet) return box;
    if (/\.(mdx?|markdown)$/i.test(name)) {
      box.append(prose(snippet));
      return box;
    }
    box.append(h("pre", { class: "code" }, codeParts(snippet)));
    return box;
  }

  // Keep the user's one-up layout and mounted tiles across drawer open/close.
  let livePanel = null, focusedRun = null;

  function liveLayout(agents, selected, width, height, focus) {
    const running = agents.filter(a => a.executing);
    const index = Math.max(0, running.findIndex(a => a.id === selected));
    const columns = width >= 568 ? 2 : 1;
    const capacity = width < 470 ? 1 : columns * Math.max(1, Math.min(3, Math.floor((height - 30) / 178)));
    const size = focus ? 1 : capacity;
    const start = Math.floor(index / size) * size;
    const visible = running.length ? running.slice(start, start + size)
      : [agents.find(a => a.id === selected) || agents[0]].filter(Boolean);
    return { running, visible, index, start, size, columns, capacity };
  }

  function stepLive(delta) {
    if (!livePanel) return false;
    const { running, index, size } = livePanel.layout;
    if (running.length < 2) return false;
    const n = running.length > size ? Math.ceil(running.length / size) : running.length;
    const stride = running.length > size ? size : 1;
    const next = (Math.floor(index / stride) + n + delta) % n;
    chooseAgent(running[next * stride].id);
    return true;
  }

  function toggleLiveFocus() {
    if (!livePanel) return false;
    const { running, index, capacity } = livePanel.layout;
    if (capacity < 2 || running.length < 2) return false;
    focusedRun = focusedRun === livePanel.run ? null : livePanel.run;
    chooseAgent(running[index].id);
    return true;
  }

  function stopLive() {
    const panel = livePanel;
    if (!panel) return;
    livePanel = null;
    panel.resize.disconnect();
    panel.visibility.disconnect();
    clearTimeout(panel.timer);
    document.removeEventListener("visibilitychange", pumpLive);
    for (const tile of panel.grid.children) tile.feed.ctl?.abort();
    panel.box.replaceChildren();
  }

  function liveView(p, box, host = "", matches = p.agents) {
    const agents = host ? p.agents.filter(a => a.executing && a.node === host) : matches;
    box.hidden = !!host && !agents.length;
    if (!agents.length) {
      stopLive();
      return;
    }
    if (livePanel?.box !== box || livePanel.run !== p.run.id) {
      stopLive();
      const pick = h("select", { class: "attempt-select", "aria-label": "Live agent", onchange: e => chooseAgent(e.target.value) });
      const focus = h("button", { class: "btn", type: "button", title: "Toggle single agent (g)", onclick: toggleLiveFocus });
      const arrow = (label, icon, delta) => h("button", {
        type: "button", class: "icon-btn", "aria-label": label, title: label, onclick: () => stepLive(delta),
      }, icon);
      const range = h("span", { class: "mono" });
      const pages = h("div", { class: "live-pages" }, arrow("Previous live page", "‹", -1), range, arrow("Next live page", "›", 1));
      const heading = h("span", { class: "eyebrow" });
      const outputs = h("div", { class: "preview-tools" });
      const grid = h("div", { class: "live-tiles" });
      fill(box, h("div", { class: "live-board" }, h("div", { class: "live-controls" }, heading, outputs, pick, focus, pages), grid));
      const resize = new ResizeObserver(() => {
        if (livePanel?.box !== box) return;
        livePanel.width = box.clientWidth;
        livePanel.height = box.clientHeight;
        renderLive();
        renderKeys();
      });
      const visibility = new IntersectionObserver(entries => {
        for (const entry of entries) entry.target.inView = entry.isIntersecting;
        pumpLive();
      });
      livePanel = { box, run: p.run.id, grid, heading, outputs, pick, focusButton: focus, pages, range, resize, visibility, pending: 0 };
      resize.observe(box);
      document.addEventListener("visibilitychange", pumpLive);
    }
    livePanel.page = p;
    livePanel.agents = agents;
    livePanel.host = host;
    renderLive();
  }

  function renderLive() {
    const panel = livePanel;
    if (!panel) return;
    const { box, grid, heading, pick, focusButton, pages, range, page, agents, host } = panel;
    const focused = focusedRun === panel.run;
    const runningNow = agents.filter(a => a.executing);
    const activeSel = runningNow.some(a => a.id === S.sel) ? S.sel
      : (panel.lastExec && runningNow.some(a => a.id === panel.lastExec)) ? panel.lastExec : S.sel;
    const layout = liveLayout(agents, activeSel, panel.width ?? box.clientWidth, panel.height ?? box.clientHeight, focused);
    if (runningNow.some(a => a.id === S.sel)) panel.lastExec = S.sel;
    else if (panel.lastExec && !runningNow.some(a => a.id === panel.lastExec)) panel.lastExec = "";
    panel.layout = layout;
    const { running, visible, size, start, index, columns, capacity } = layout;
    text(heading, host ? "This run on " + host : running.length ? "Live agents" : "Agent preview");
    const preview = !running.length && visible[0];
    const tools = [];
    if (preview) {
      const pt = preview.patch;
      if (pt) tools.push({ id: "diff", label: `Diff +${pt.insertions} −${pt.deletions}` });
      if (preview.files?.length) tools.push({ id: "files", label: "Files " + preview.files.length });
      if (preview.checks?.length) tools.push({ id: "checks", label: "Checks " + preview.checks.length });
    }
    panel.outputs.hidden = !tools.length;
    keyed(panel.outputs, tools, t => h("button", { type: "button", class: "btn", onclick: () => selectTab(t.id) }),
      (el, t) => text(el, t.label));
    pick.hidden = size !== 1 || running.length < 2 || running.length > 64;
    if (!pick.hidden) {
      keyed(pick, running, a => h("option", { value: a.id }), (option, a) => text(option, a.id));
      if (pick.value !== running[index].id) pick.value = running[index].id;
    }
    focusButton.hidden = capacity < 2 || running.length < 2;
    focusButton.setAttribute("aria-pressed", String(focused));
    text(focusButton, focused ? "Grid" : "Focus");
    pages.hidden = running.length <= size;
    text(range, (start + 1) + (visible.length > 1 ? "–" + (start + visible.length) : "") + " / " + running.length);
    grid.classList.toggle("dual", columns === 2 && visible.length > 1);
    const previous = Array.from(grid.children);
    keyed(grid, visible, a => makeLiveTile(panel, a.id), (tile, a) => {
      tile.agent = a;
      tile.classList.toggle("selected", a.id === S.sel && visible.length > 1);
      const number = (host || !S.order.length ? page.agents.indexOf(a) : S.order.indexOf(a.id)) + 1;
      tile.number.hidden = !number || number > 9;
      text(tile.number, String(number));
      const source = liveSource(a);
      const key = JSON.stringify([a.attempt, source]);
      if (tile.feed?.key !== key) {
        tile.feed?.ctl?.abort();
        tile.feed = { key, ...source, next: 0, events: [], tools: 0 };
        if (tile.body.firstChild) {
          tile.body.replaceChildren();
          tile.body.scrollTop = 0;
        }
      }
      paintLiveTile(tile);
    });
    for (const tile of previous) {
      if (tile.parentNode === grid) continue;
      panel.visibility.unobserve(tile);
      tile.feed.ctl?.abort();
    }
    pumpLive();
  }

  function liveSource(a) {
    if (a.executing) return { tab: "log", stream: a.attempt, active: true };
    if (a.questions?.length) return { tab: "messages", question: a.questions[0] };
    if (a.display_state === "checking" || a.display_state === "check_failed" || a.display_state === "lost" || a.display_state === "reconnecting") {
      const checks = a.checks || [];
      const check = checks.find(c => !c.advisory && c.state !== "done" && !ACTIVE_STATES.has(c.state))
        || checks.find(c => c.state !== "done");
      if (check) {
        if (check.log) return { tab: "checks", check: check.name, info: check, digest: check.log };
        if (check.attempt) return { tab: "checks", check: check.name, info: check, outputStream: check.attempt, active: !check.lost && !check.reconnecting && ACTIVE_STATES.has(check.state) };
        return { tab: "checks", check: check.name, info: check };
      }
    }
    if (a.result) return { tab: "result", digest: a.result };
    if (a.patch) return { tab: "diff", digest: a.patch.sha };
    if (a.settled && a.attempt) return { tab: "log", stream: a.attempt };
    return {};
  }

  function makeLiveTile(panel, id) {
    const ownerBar = h("span", { class: "owner-bar", hidden: true });
    const number = h("kbd"), title = h("span", { class: "ell" }), state = h("span");
    const inspect = () => {
      const f = tile.feed;
      openAgent(id, f.tab, { check: f.check, attempt: f.stream, message_id: f.question?.id });
    };
    const select = h("button", { class: "live-title", type: "button", onclick: () => tile.agent.executing ? chooseAgent(id) : inspect() },
      ownerBar, number, h("bdi", { class: "mono ell" }, id), title);
    const open = h("button", { class: "link", type: "button", "aria-label": "Open " + id, onclick: inspect }, "Open →");
    const body = h("div", { class: "live-body" });
    const action = h("div");
    const model = h("span", { class: "ell" }), metrics = h("span");
    const tile = h("article", { class: "live-tile", "data-agent": id },
      h("div", { class: "live-titlebar" }, select, state, open), body, action,
      h("div", { class: "live-meta" }, model, metrics));
    Object.assign(tile, { ownerBar, number, titleEl: title, state, body, action, model, metrics });
    panel.visibility.observe(tile);
    return tile;
  }

  function paintLiveTile(tile) {
    const { agent: a, feed: f, body } = tile;
    if (selectedText && tile.contains(selectedText)) return;
    const owner = agentOwner(S.page, a);
    if (tile.dataset) tile.dataset.owner = owner?.id || "";
    setOwnerVar(tile, owner?.color);
    if (tile.ownerBar) {
      tile.ownerBar.hidden = !owner;
      if (owner) {
        tile.ownerBar.style.background = owner.color;
        tile.ownerBar.title = displayText("Orchestrated by " + owner.id);
      }
    }
    text(tile.titleEl, a.title !== a.id ? a.title || "" : "");
    tile.titleEl.title = displayText(a.title || "");
    tile.state.className = "pill " + tone(a);
    text(tile.state, stateLabel(a));
    tile.state.title = a.unblocks ? "Unblocks " + a.unblocks + (a.unblocks === 1 ? " agent" : " agents") : "";
    const quiet = a.activity?.quiet_seconds || 0;
    const activeTool = a.activity?.active_tool || "";
    const activeToolSec = a.activity?.active_tool_seconds || 0;
    const activeToolCount = a.activity?.active_tool_count || 0;
    const activeToolLabel = activeTool && (activeToolSec >= 2 || activeToolCount > 1)
      ? activeTool + (activeToolCount > 1 ? " ×" + activeToolCount : "") + (activeToolSec >= 1 ? " " + dur(activeToolSec) : "")
      : "";
    const tools = Math.max(a.tool_calls || 0, f.tools);
    const editCount = a.activity?.edit_count || 0;
    const editFiles = a.activity?.edited_files || [];
    const editLabel = editCount > 0
      ? (editFiles.length ? `${editCount} ${editCount === 1 ? "edit" : "edits"} (${editFiles[0].split("/").pop()})` : `${editCount} ${editCount === 1 ? "edit" : "edits"}`)
      : "";
    const sec = agentElapsed(a);
    const metrics = [
      activeToolLabel || (quiet >= 5 && dur(quiet) + " quiet"),
      editLabel,
      tools && tools + (tools === 1 ? " tool" : " tools"),
      (a.token_reported || a.tokens) && tokenText(a) + " tok", sec >= 1 && dur(sec),
    ];
    text(tile.metrics, metrics.filter(Boolean).join(" · "));
    tile.metrics.title = tokenHint(a);
    const peerOwner = owner && !owner.primary ? "@" + owner.id : "";
    text(tile.model, [shortModelEffort(a) || a.harness, a.node, peerOwner].filter(Boolean).join(" · "));
    tile.model.title = displayText([a.model || a.harness, a.effort, a.node, peerOwner && "orchestrated by " + owner.id].filter(Boolean).join(" · "));
    const latest = f.events.at(-1);
    const action = f.error || a.activity?.doing || a.why || (a.executing && (latest?.summary || a.activity?.phase)) || "";
    tile.action.hidden = !action;
    const actionTone = f.error || (latest?.error && action === latest.summary) ? "bad" : tone(a) || "neutral";
    tile.action.className = "live-action ell " + actionTone;
    text(tile.action, action);
    tile.action.title = displayText(action);
    if (!f.changed && f.lastAction === action && f.lastSummary === a.summary) return;
    f.changed = false;
    f.lastAction = action;
    f.lastSummary = a.summary;
    if (f.digest || f.question || f.check) {
      const message = f.question?.body || f.output || a.summary || "";
      const cState = f.info && checkState(f.info);
      const info = f.info && [f.check, f.info.exit != null ? "exit " + f.info.exit : stateWord(cState), f.info.reason].filter(Boolean).join(" · ");
      const cutLabel = f.tail ? "Showing last preview bytes. Open for more." : "Preview truncated. Open for more.";
      if (f.tab === "checks" && f.outputStream && f.checkPre && f.output) {
        text(f.checkPre, f.output);
        if (f.checkWait) { f.checkWait.remove(); f.checkWait = null; }
        if (f.cut && !f.checkCut) {
          f.checkCut = h("p", { class: "note" }, cutLabel);
          body.insertBefore(f.checkCut, null);
        }
        return;
      }
      f.checkPre = f.checkWait = f.checkCut = null;
      const rendered = f.tab === "checks" ? (f.output ? (f.checkPre = h("pre", { class: "text" }, f.output)) : null)
        : f.tab === "diff" ? diffView(f.output || "") : prose(message);
      const waitNote = (f.digest || f.outputStream) && f.output === undefined && !f.error
        ? (f.checkWait = h("p", { class: "note" }, f.outputStream && f.active ? "Running check…" : "Loading preview…")) : null;
      const cutNote = f.cut ? (f.checkCut = h("p", { class: "note" }, cutLabel)) : null;
      fill(body, info && h("p", { class: "note" }, info), rendered, waitNote, cutNote);
      return;
    }
    if (f.edit && !f.snippet) f.snippet = liveCode(f.edit.file, f.edit.code);
    if (f.mountedSnippet && f.mountedSnippet !== f.snippet) {
      f.mountedSnippet.remove();
      f.mountedSnippet = null;
    }
    if (f.snippet && f.mountedSnippet !== f.snippet) {
      body.insertBefore(f.snippet, body.firstElementChild);
      f.mountedSnippet = f.snippet;
    }
    const events = latest?.summary === action ? f.events.slice(0, -1) : f.events;
    if (events.length) {
      if (!f.recentEl) {
        f.recentEl = h("div", { class: "live-recent" });
        body.insertBefore(f.recentEl, null);
      }
      fill(f.recentEl, events.map(ev =>
        h("div", { class: ev.error ? "error ell" : "ell" },
          h("span", { class: "mono muted" }, ev.time), ev.summary)));
    } else if (f.recentEl) {
      f.recentEl.remove();
      f.recentEl = null;
    }
    const idle = a.executing ? "No events yet." : a.settled ? "No recorded output." : stateLabel(a);
    const idleText = !f.edit && !f.events.length && !action ? (a.summary || idle) : "";
    if (idleText) {
      if (!f.idleEl) {
        f.idleEl = h("p", { class: "note" });
        body.insertBefore(f.idleEl, null);
      }
      text(f.idleEl, idleText);
    } else if (f.idleEl) {
      f.idleEl.remove();
      f.idleEl = null;
    }
  }

  // Preview only the visible page. HTTP/1 connection slots also carry the
  // run watch and node polls, so use at most two short reads, never a wait.
  function pumpLive() {
    const panel = livePanel;
    if (!panel || S.authExpired) return;
    clearTimeout(panel.timer);
    const ready = [];
    for (const tile of panel.grid.children) {
      const f = tile.feed;
      if (document.hidden || !tile.inView || !tile.isConnected) f.ctl?.abort();
      else if (!f.ctl && !f.done && (f.stream || f.digest || f.outputStream)) ready.push(tile);
    }
    ready.sort((a, b) => a.feed.next - b.feed.next);
    for (const tile of ready) {
      if (panel.pending >= 2) break;
      const delay = tile.feed.next - Date.now();
      if (delay > 0) {
        panel.timer = setTimeout(pumpLive, delay);
        break;
      }
      readLiveTile(panel, tile);
    }
  }

  async function readLiveTile(panel, tile) {
    const f = tile.feed;
    const ctl = f.ctl = new AbortController();
    const signal = AbortSignal.any([ctl.signal, AbortSignal.timeout(6000)]);
    panel.pending++;
    try {
      if (f.digest) {
        const readFn = f.tab === "checks" ? fetchTailText : fetchText;
        const r = await readFn("/v1/artifacts/" + encodeURIComponent(f.digest), 64 * KiB, signal);
        f.output = r.text || "(empty)";
        f.cut = r.cut;
        f.tail = !!r.tail;
        f.changed = true;
      } else if (f.outputStream) {
        await readCheckTail(f, signal);
      } else {
        await readLiveTail(f, signal);
      }
      f.error = "";
      f.done = !f.active;
    } catch (err) {
      if (S.authExpired || checkAuth(err?.status)) {
        f.done = true;
        f.error = "Session expired";
      } else if (!ctl.signal.aborted) f.error = "Preview unavailable · retrying";
    } finally {
      panel.pending--;
      f.ctl = null;
      if (panel === livePanel && f === tile.feed && tile.isConnected) {
        f.next = ctl.signal.aborted ? 0 : Date.now() + (f.error ? 5000 : 1500);
        paintLiveTile(tile);
      }
      if (panel === livePanel) pumpLive();
    }
  }

  async function readCheckTail(f, signal) {
    const url = logURL(f.outputStream, "output"), windowSize = 64 * KiB;
    if (!f.cursor) {
      const size = logSize(await logRequest(url, signal));
      f.cursor = { offset: Math.max(0, size - windowSize), decoder: new TextDecoder(), cut: size > windowSize };
      f.raw = "";
      f.output = "";
      f.tail = f.cursor.cut;
      if (!size) return;
    }
    const r = await logRequest(url, signal, f.cursor.offset);
    const buf = new Uint8Array(await r.arrayBuffer());
    f.cursor.offset += buf.byteLength;
    if (buf.byteLength) {
      // Buffer raw decoded text across chunk boundaries and scrub the whole
      // window together so hostnames split across two polls never leak.
      f.raw = (f.raw || "") + f.cursor.decoder.decode(buf, { stream: f.active });
      if (f.raw.length > windowSize) {
        f.raw = f.raw.slice(-windowSize);
        const nl = f.raw.indexOf("\n");
        if (nl >= 0 && nl + 1 < f.raw.length) f.raw = f.raw.slice(nl + 1);
        f.cut = true;
        f.tail = true;
      }
      f.output = displayText(f.raw);
      f.changed = true;
    }
  }

  async function readLiveTail(f, signal) {
    const url = logURL(f.stream, "stream"), windowSize = 64 * KiB;
    if (!f.cursor) {
      const size = logSize(await logRequest(url, signal));
      f.cursor = logCursor(Math.max(0, size - windowSize - 1));
      if (!size) return;
    }
    const r = await logRequest(url, signal, f.cursor.offset);
    const size = logSize(r);
    if (size - f.cursor.offset > 2 * windowSize) {
      await r.body?.cancel();
      f.cursor = logCursor(size - windowSize - 1);
      return;
    }
    const lines = await logLines(r, f.cursor, !f.active);
    if (f.cursor.rest.length > windowSize) {
      f.cursor.rest = "";
      f.cursor.skip = true;
    }
    for (const line of lines) {
      let ev;
      try { ev = JSON.parse(line); } catch { continue; }
      if (!ev?.kind) continue;
      if (ev.kind === "tool_start") f.tools++;
      if (typeof ev.file === "string" && ev.file && typeof ev.code === "string" && ev.code.trim()) {
        if (f.edit?.file !== ev.file || f.edit?.code !== ev.code) {
          f.edit = { file: ev.file, code: ev.code };
          f.snippet = null;
          f.changed = true;
        }
      }
      if (ev.kind === "init" || ev.kind === "thinking" || (ev.kind === "tool_end" && !ev.error)) continue;
      const summary = ev.summary || ev.tool;
      if (typeof summary !== "string" || !summary || summary === f.events.at(-1)?.summary) continue;
      const t = T(ev.t);
      f.events.push({ summary, error: ev.error || ev.kind === "error", time: isNaN(t) ? "" : seconds.format(t) });
      if (f.events.length > 16) f.events.shift();
      f.changed = true;
    }
  }
