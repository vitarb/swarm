  // The page is an immutable polling snapshot. Share its lookup tables between
  // the window of rows, the drawer and the live tiles. Never key by row number.
  const agentIndexes = new WeakMap();
  function agentIndex(p) {
    if (agentIndexes.has(p)) return agentIndexes.get(p);
    const byId = new Map(), inputs = new Map(), consumers = new Map(), questions = new Map();
    for (const a of p.agents || []) {
      byId.set(a.id, a);
      const deps = [...new Set([...(a.from || []), ...(a.ref || []), ...(a.optional_ref || [])])];
      inputs.set(a.id, deps);
      for (const id of deps) {
        if (!consumers.has(id)) consumers.set(id, []);
        consumers.get(id).push(a.id);
      }
    }
    for (const m of p.messages || []) if (m.kind === "question") {
      if (!questions.has(m.from)) questions.set(m.from, []);
      questions.get(m.from).push(m);
    }
    const index = { byId, inputs, consumers, questions };
    agentIndexes.set(p, index);
    return index;
  }

  const filters = {
    running: a => a.executing,
    queued: a => a.display_state === "queued",
    blocked: a => ["blocked", "held", "waiting", "gate", "question"].includes(a.display_state),
    failed: a => a.failed,
    review: a => a.display_state === "review" || a.ready_gate,
    attention: a => !!a.attention,
    settled: a => a.settled,
  };

  function newAgentView() {
    return { query: "", state: "", grouped: true, expanded: new Map(), filtered: new Map(), showSearch: false, bypass: "", reveal: true, reset: false };
  }
  let agentView = newAgentView();

  function agentRows(p, view, selected, list) {
    const { byId } = agentIndex(p);
    const query = view.query.trim().toLowerCase();
    const filtered = !!(query || view.state);
    const expanded = filtered ? view.filtered : view.expanded;
    const matches = a => (!view.state || filters[view.state](a)) &&
      (!query || [a.id, a.title, a.model, a.node, a.role, a.track, a.display_track, a.stage, a.harness, a.by, a.parent]
        .some(field => field && displayText(field).toLowerCase().includes(query)));
    const agents = filtered ? p.agents.filter(matches) : p.agents;
    if (view.reveal) view.bypass = selected;
    if (!filtered || !byId.has(view.bypass) || matches(byId.get(view.bypass))) view.bypass = "";
    if (view.bypass) agents.unshift(byId.get(view.bypass));

    const order = [], rows = [];
    if (!p.groups || !view.grouped) {
      rows.push(...(list ? agentsForList(agents) : agents));
      for (const a of rows) order.push(a.id);
    } else {
      // Fold from leaves to roots. Each row contributes once, even in deep
      // delegation trees. Filtered groups expose matches and retain totals.
      const included = filtered && new Set(agents.map(a => a.id));
      const groups = new Map(), owners = new Map(), roots = [];
      for (const group of p.groups) {
        const parent = groups.get(group.parent);
        const g = { id: ":" + group.id, group, depth: parent ? parent.depth + 1 : 0,
          children: [], count: 0, t0: Infinity, t1: 0, selected: false };
        groups.set(group.id, g);
        for (const id of group.agents) owners.set(id, g);
      }
      for (const a of p.agents) {
        const g = owners.get(a.id);
        // Insert each subgroup at its first agent's position. A track can
        // interleave delegated teams with individual agents.
        for (let child = g; child && !child.added;) {
          const parent = groups.get(child.group.parent);
          (parent ? parent.children : roots).push(child);
          child.added = true;
          child = parent;
        }
        const last = a.attempts?.at(-1);
        g.t0 = Math.min(g.t0, T(a.created));
        g.t1 = Math.max(g.t1, T(a.cancelled || last?.finished || last?.lost_at || last?.started || a.created));
        if (included && !included.has(a.id)) continue;
        g.children.push(a);
        g.count++;
        if (a.id === selected) g.selected = true;
      }
      for (let i = p.groups.length - 1; i >= 0; i--) {
        const g = groups.get(p.groups[i].id), parent = groups.get(g.group.parent);
        if (parent) {
          parent.t0 = Math.min(parent.t0, g.t0);
          parent.t1 = Math.max(parent.t1, g.t1);
          parent.count += g.count;
          parent.selected ||= g.selected;
        }
      }
      const stack = roots.reverse().map(row => ({ row, visible: true }));
      while (stack.length) {
        const { row, visible } = stack.pop();
        if (!row.group) {
          order.push(row.id);
          if (visible) rows.push(row);
          continue;
        }
        if (!row.count) continue;
        const id = row.group.id;
        if (view.reveal && row.selected) expanded.set(id, true);
        row.open = expanded.get(id) ?? filtered;
        if (visible) rows.push(row);
        for (let i = row.children.length - 1; i >= 0; i--) {
          stack.push({ row: row.children[i], visible: visible && row.open });
        }
      }
    }
    return { agents, rows, order };
  }

  function updateAgentTools(p, model) {
    const v = agentView;
    $("agentTools").hidden = !p.groups && !v.showSearch;
    $("groupAgents").hidden = !p.groups;
    $("groupAgents").setAttribute("aria-pressed", String(v.grouped));
    if ($("agentSearch").value !== v.query) $("agentSearch").value = v.query;
    $("agentState").value = v.state;
    $("filterBypass").hidden = !v.bypass;
    if (v.bypass) text($("filterBypass"), "Outside filters · " + v.bypass + " ×");
    text($("agentCount"), (model.agents.length - Number(!!v.bypass)) + " / " + p.agents.length);
  }

  function focusAgents() {
    if (!S.page?.agents.length || S.view === "nodes") return;
    agentView.showSearch = true;
    $("agentTools").hidden = false;
    $("agentSearch").focus();
    $("agentSearch").select();
  }
  function applyAgentFilters() {
    agentView.filtered.clear();
    agentView.query = $("agentSearch").value;
    agentView.state = $("agentState").value;
    agentView.bypass = "";
    agentView.reset = true;
    renderBody();
  }
  function toggleGroups() {
    if (!S.page?.groups || S.view === "nodes") return;
    agentView.grouped = !agentView.grouped;
    agentView.reveal = S.order.includes(S.sel);
    renderBody();
  }

  function groupRow(id, list) {
    const button = h("button", {
      type: "button", class: "group-toggle", onclick: e => {
        const expanded = agentView.query.trim() || agentView.state ? agentView.filtered : agentView.expanded;
        expanded.set(id, e.currentTarget.getAttribute("aria-expanded") !== "true");
        renderBody();
      },
    }, h("span", { class: "group-label ell" }), h("span", { class: "group-meta" }));
    if (list) return h("tr", { class: "agent-group" }, h("td", { colspan: 8 }, button));
    return h("div", { class: "agent-group" }, button,
      h("div", { class: "group-track" }, h("div", { class: "group-span" })));
  }
  function updateGroup(row, g, nowT) {
    const group = g.group, button = row.querySelector("button");
    const end = group.total === group.settled ? g.t1 : nowT;
    const summary = [group.settled + "/" + group.total + " settled",
      group.executing && group.executing + " running", group.failed && group.failed + " failed",
      group.attention && group.attention + " need attention", dur((end - g.t0) / 1000)].filter(Boolean);
    button.setAttribute("aria-expanded", String(g.open));
    button.style.paddingLeft = (6 + Math.min(5, g.depth) * 12) + "px";
    button.title = displayText(group.label + " · " + summary.join(" · "));
    text(button.firstChild, group.label + (g.count < group.total ? " · " + g.count + " matched" : ""));
    text(button.lastChild, summary[0] + (group.executing ? " · " + group.executing + " live" : "") +
      (group.failed ? " · " + group.failed + " failed" : "") + (group.attention ? " · " + group.attention + " !" : ""));
    row.classList.toggle("urgent", !!group.attention);
    row.classList.toggle("contains-selection", !g.open && g.selected);
    const span = row.querySelector(".group-span");
    if (span) {
      place(span, g.t0, end, nowT);
      span.style.setProperty("--done", pct(group.settled / group.total));
    }
  }

  // Keep native scrolling, find-in-view keyboard navigation and sticky rulers.
  // Synthetic space occupies exactly the height of the unmounted rows.
  function rowRange(top, height, size, count) {
    const bound = i => Math.max(0, Math.min(count, i));
    return [bound(Math.floor(top / size) - 6), bound(Math.ceil((top + height) / size) + 6)];
  }
  // Preserve the fractional row offset when List changes between stacked
  // mobile cards and desktop rows. Keep the end pinned if it was in view.
  function resizedTop(v, size, height) {
    if (v.top + v.height >= v.rows.length * v.size) return Math.max(0, v.rows.length * size - height);
    return v.top / v.size * size;
  }
  const viewportSize = new ResizeObserver(() => schedule(scrollAgents));
  let viewport = null;
  function paintRows(box, parent, model, create, update) {
    const { rows } = model;
    if (!S.page.groups) {
      keyed(parent, rows, create, update);
      agentView.reveal = agentView.reset = false;
      return;
    }
    const old = viewport;
    if (old?.box !== box) {
      viewportSize.disconnect();
      viewportSize.observe(box);
    }
    const target = agentView.reveal && S.sel;
    const reset = agentView.reset;
    agentView.reveal = agentView.reset = false;
    viewport = { box, parent, rows, create, update };
    const size = rowSize(parent);
    const current = box.scrollTop;
    let top = reset ? 0 : current;
    if (target) {
      const i = rows.findIndex(r => r.id === target);
      if (i >= 0 && (i * size < top || (i + 2) * size >= top + box.clientHeight)) {
        top = Math.max(0, i * size - Math.max(size * 2, Math.floor(box.clientHeight / 3)));
      }
    } else if (!reset && old?.parent === parent && old.size !== size) {
      top = resizedTop(old, size, box.clientHeight);
    } else if (!reset && old?.parent === parent && top > 0) {
      const index = Math.floor(top / old.size);
      const anchor = old.rows[index];
      const next = anchor && rows.findIndex(r => r.id === anchor.id);
      if (next >= 0) top = next * size + top % old.size;
    }
    refreshRows(Math.min(top, Math.max(0, rows.length * size - box.clientHeight + 26)), size);
    if (current !== top) box.scrollTop = top;
  }
  function seekAgent(id) {
    if (!viewport) return false;
    const { box, rows, size } = viewport;
    const i = rows.findIndex(r => r.id === id);
    if (i < 0) return false;
    if (i * size < box.scrollTop || (i + 2) * size >= box.scrollTop + box.clientHeight) {
      box.scrollTop = Math.max(0, i * size - Math.floor(box.clientHeight / 3));
      refreshRows();
    }
    return true;
  }
  function rowSize(parent) {
    return parseFloat(getComputedStyle(parent).getPropertyValue("--row-h"));
  }
  function refreshRows(top, size) {
    const v = viewport;
    if (!v) return false;
    const { box, parent, rows } = v;
    size ??= rowSize(parent);
    const resizing = v.size && v.size !== size;
    const height = box.clientHeight;
    v.top = resizing ? resizedTop(v, size, height) : top ?? box.scrollTop;
    v.height = height;
    const [start, end] = rowRange(v.top, v.height, size, rows.length);
    if (start === v.start && end === v.end && size === v.size) return false;
    Object.assign(v, { start, end, size });
    parent.style.setProperty("--before", start * size + "px");
    parent.style.setProperty("--after", (rows.length - end) * size + "px");
    keyed(parent, rows.slice(start, end), v.create, v.update);
    if (resizing) box.scrollTop = v.top;
    return true;
  }
  function scrollAgents() {
    if (refreshRows()) markSel();
  }

  // An arrow can only terminate on a mounted row. Keep omitted dependencies
  // discoverable even when their group is closed or a filter excludes them.
  function hiddenLinks(index, id, mounted) {
    const outside = links => (links.get(id) || []).filter(x => !mounted.has(x) && index.byId.has(x));
    return { inputs: outside(index.inputs), dependents: outside(index.consumers) };
  }
  function edgeBadge(row, index, mounted) {
    let badge = row.querySelector(".hidden-edges");
    const { inputs, dependents } = hiddenLinks(index, row.dataset.id, mounted);
    if (!inputs.length && !dependents.length) { badge?.remove(); return; }
    if (!badge) {
      badge = h("button", {
        class: "hidden-edges", type: "button", onclick: e => {
          e.stopPropagation();
          openAgent(e.currentTarget.targetId);
        },
      });
      row.querySelector(".aid").after(badge);
    }
    const desc = [inputs.length && inputs.length + " inputs", dependents.length && dependents.length + " dependents"].filter(Boolean);
    badge.targetId = inputs[0] || dependents[0];
    badge.title = displayText(desc.join(" · ") + " outside view · Jump to " + badge.targetId);
    badge.setAttribute("aria-label", badge.title);
    text(badge, [inputs.length && "↑" + inputs.length, dependents.length && "↓" + dependents.length].filter(Boolean).join(" "));
  }
