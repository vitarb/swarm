  // Use one formatter for results, messages, excerpts and published files.
  // Agent text stays literal text in DOM nodes. Links remain non-interactive.
  function inline(text) {
    return text.split(/(`[^`]+`|\*\*[^*]+\*\*|\*[^\s*](?:[^*]*[^\s*])?\*)/).map((part, i) => {
      if (i % 2 === 0) return part;
      if (part.startsWith("`")) return h("code", null, part.slice(1, -1));
      if (part.startsWith("**")) return h("b", null, part.slice(2, -2));
      return h("em", null, part.slice(1, -1));
    });
  }

  // Limit the number of spans in a long file or fence. Keep the remainder
  // visible and selectable, and scrub before separating the tokens.
  function codeParts(source) {
    const code = displayText(source);
    const tokens = /(\/\/.*|#.*)|("(?:\\.|[^"\\\n])*"|'(?:\\.|[^'\\\n])*'|`[^`\n]*`|\b\d+(?:\.\d+)?\b)|(\b(?:func|def|function|fn|class|type|struct|interface|import|export|package|from|const|let|var|if|else|for|range|in|of|while|case|switch|break|continue|return|async|await|try|catch|throw|true|false|null|nil)\b)|(\b\w+(?=\())/g;
    const parts = [];
    let at = 0;
    for (const m of code.slice(0, 16 * KiB).matchAll(tokens)) {
      const cls = m[1] ? "muted" : m[2] ? "literal" : m[3] ? "keyword" : "call";
      parts.push(code.slice(at, m.index), h("span", { class: cls }, m[0]));
      at = m.index + m[0].length;
    }
    parts.push(code.slice(at));
    return parts;
  }

  // Keep Markdown table cells as text and inline formatting. Unrecognized
  // rows fall through to the ordinary prose renderer.
  function tableCells(line) {
    const t = line?.trim();
    if (!t?.startsWith("|") || !t.endsWith("|")) return [];
    return t.slice(1, -1).split("|").map(c => c.trim());
  }
  function prose(text) {
    const out = h("div", { class: "prose" });
    const lines = text.split("\n");
    let para = [], list = null;
    const flush = () => { if (para.length) out.append(h("p", null, inline(para.join(" ")))); para = []; };
    for (let i = 0; i < lines.length; i++) {
      const line = lines[i], t = line.trim();
      let m;
      const cells = tableCells(t);
      if (cells.length > 1) {
        const rule = tableCells(lines[i + 1]);
        if (rule.length === cells.length && rule.every(c => /^:?-+:?$/.test(c))) {
          flush(); list = null;
          const styles = rule.map(c => ({ textAlign: !c.endsWith(":") ? "left" : c.startsWith(":") ? "center" : "right" }));
          const row = (cols, tag) => h("tr", null, cols.map((c, i) => h(tag, { style: styles[i] }, inline(c))));
          const body = h("tbody");
          i++;
          while (i + 1 < lines.length) {
            const cols = tableCells(lines[i + 1]);
            if (cols.length !== cells.length) break;
            body.append(row(cols, "td"));
            i++;
          }
          out.append(h("div", { class: "table-scroll" },
            h("table", null, h("thead", null, row(cells, "th")), body)));
          continue;
        }
      }
      const fm = /^(`{3,}|~{3,})/.exec(t);
      if (fm) {
        flush(); list = null;
        const code = [], ch = fm[1][0], minLen = fm[1].length;
        const closeRe = new RegExp(`^\\${ch}{${minLen},}$`);
        for (i++; i < lines.length && !closeRe.test(lines[i].trim()); i++) code.push(lines[i]);
        out.append(h("pre", { class: "text code" }, codeParts(code.join("\n"))));
      } else if (/^>\s/.test(t)) {
        flush(); list = null;
        const quote = [t.slice(2)];
        while (i + 1 < lines.length && /^>\s/.test(lines[i + 1].trim())) quote.push(lines[++i].trim().slice(2));
        out.append(h("blockquote", null, inline(quote.join(" "))));
      } else if (!t) {
        flush(); list = null;
      } else if ((m = /^(#{1,6})\s+(.*)$/.exec(t))) {
        flush(); list = null;
        out.append(h(m[1].length < 3 ? "h4" : "h5", null, inline(m[2])));
      } else if ((m = /^(\s*)([-*+]|\d+[.)])\s+(.*)$/.exec(line))) {
        flush();
        const tag = /\d/.test(m[2]) ? "ol" : "ul";
        if (!list || list.tagName.toLowerCase() !== tag) out.append((list = h(tag)));
        list.append(h("li", { style: m[1].length > 1 ? { marginLeft: "16px" } : null }, inline(m[3])));
      } else if (list && /^\s+/.test(line)) {
        add(list.lastChild, " ", inline(t)); // a wrapped list item
      } else {
        list = null;
        para.push(t);
      }
    }
    flush();
    return out;
  }
