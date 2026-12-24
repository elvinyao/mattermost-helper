(() => {
  "use strict";

  const MAX_NEST_DEPTH = 4;
  const MAX_MARKDOWN_CHARS = 65536;
  const MAX_INLINE_SCAN = 2048;
  const BARE_URL_RE = /^https?:\/\/[^\s<>]+/i;
  const MENTION_RE = /^@(all|channel|here|[A-Za-z0-9][A-Za-z0-9._-]{0,63})(?![A-Za-z0-9._-])/;
  const DOMAIN_LABEL_RE =
    /^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,}(?::\d{1,5})?(?:\/[^\s]*)?$/i;

  function normalizeSafeHref(raw) {
    if (!raw || typeof raw !== "string") return null;
    const trimmed = raw.trim();
    if (!trimmed) return null;
    for (let i = 0; i < trimmed.length; i += 1) {
      const code = trimmed.charCodeAt(i);
      if (code < 0x20 || code === 0x7f) return null;
    }
    try {
      const parsed = new URL(trimmed);
      if (parsed.protocol === "https:" || parsed.protocol === "http:") {
        if (!parsed.hostname) return null;
        return parsed.href;
      }
      if (parsed.protocol === "mailto:") {
        return parsed.href;
      }
    } catch {
      return null;
    }
    return null;
  }

  function isSafeHref(raw) {
    return Boolean(normalizeSafeHref(raw));
  }

  function normalizeHost(host) {
    return String(host || "")
      .trim()
      .toLowerCase()
      .replace(/\.+$/, "");
  }

  function extractLabelHost(label) {
    const clean = String(label || "")
      .replace(/\\([\\`*_~[\]()#+-])/g, "$1")
      .trim()
      .replace(/^[*_~`]+|[*_~`]+$/g, "")
      .trim();
    if (!clean) return "";
    if (/^https?:\/\//i.test(clean)) {
      try {
        return normalizeHost(new URL(clean).hostname);
      } catch {
        return "";
      }
    }
    if (DOMAIN_LABEL_RE.test(clean)) {
      const hostPort = clean.split("/")[0];
      const host = hostPort.split(":")[0];
      return normalizeHost(host);
    }
    return "";
  }

  function getLinkHostWarning(labelText, safeHref) {
    try {
      const parsed = new URL(safeHref);
      if (parsed.protocol !== "https:" && parsed.protocol !== "http:") return "";
      const actualHost = normalizeHost(parsed.hostname);
      if (!actualHost) return "";
      if (actualHost.includes("xn--")) {
        return actualHost;
      }
      const labelHost = extractLabelHost(labelText);
      if (labelHost && labelHost !== actualHost) {
        return actualHost;
      }
    } catch {
      return "";
    }
    return "";
  }

  function attachLinkHandler(anchor, safeHref, opts) {
    if (!opts || typeof opts.onOpenLink !== "function") return;
    if (!/^https?:/i.test(safeHref)) return;
    anchor.addEventListener("click", (ev) => {
      if (ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey || ev.button !== 0) return;
      ev.preventDefault();
      opts.onOpenLink(safeHref);
    });
  }

  function appendHostWarningBadge(parent, host, opts) {
    if (!host) return;
    const badge = document.createElement("span");
    badge.className = "md-link-host";
    badge.textContent = `(${host})`;
    if (opts && typeof opts.formatLookalikeTip === "function") {
      badge.setAttribute("data-tip", opts.formatLookalikeTip(host));
    }
    parent.appendChild(badge);
  }

  function createCopyButton(codeText, opts) {
    const copyLabel = (opts && opts.copyLabel) || "Copy";
    const copiedLabel = (opts && opts.copiedLabel) || "Copied";
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "md-code-copy";
    btn.textContent = copyLabel;
    if (opts && opts.copyTip) {
      btn.setAttribute("data-tip", opts.copyTip);
    }

    let timer = null;
    const markCopied = () => {
      btn.textContent = copiedLabel;
      btn.classList.add("copied");
      clearTimeout(timer);
      timer = setTimeout(() => {
        btn.textContent = copyLabel;
        btn.classList.remove("copied");
      }, 1500);
    };

    btn.addEventListener("click", (ev) => {
      ev.stopPropagation();
      if (navigator.clipboard && typeof navigator.clipboard.writeText === "function") {
        navigator.clipboard
          .writeText(codeText)
          .then(markCopied)
          .catch(() => {});
        return;
      }
      try {
        const ta = document.createElement("textarea");
        ta.value = codeText;
        ta.setAttribute("readonly", "");
        ta.className = "sr-copy-buffer";
        document.body.appendChild(ta);
        ta.select();
        document.execCommand("copy");
        ta.remove();
        markCopied();
      } catch {
        // ignore clipboard failure
      }
    });
    return btn;
  }

  function parseBracketed(str, startIdx) {
    if (str[startIdx] !== "[") return null;
    let depth = 0;
    const limit = Math.min(str.length, startIdx + MAX_INLINE_SCAN);
    for (let i = startIdx; i < limit; i += 1) {
      const ch = str[i];
      if (ch === "\\") {
        i += 1;
        continue;
      }
      if (ch === "[") depth += 1;
      else if (ch === "]") {
        depth -= 1;
        if (depth === 0) {
          return { text: str.slice(startIdx + 1, i), end: i };
        }
      }
    }
    return null;
  }

  function parseParenTarget(str, openIdx) {
    if (str[openIdx] !== "(") return null;
    let depth = 0;
    const limit = Math.min(str.length, openIdx + MAX_INLINE_SCAN);
    for (let i = openIdx; i < limit; i += 1) {
      const ch = str[i];
      if (ch === "\\") {
        i += 1;
        continue;
      }
      if (ch === "(") depth += 1;
      else if (ch === ")") {
        depth -= 1;
        if (depth === 0) {
          const inner = str.slice(openIdx + 1, i).trim();
          let target = inner;
          if (target.startsWith("<")) {
            const closeAngle = target.indexOf(">");
            if (closeAngle > 1) {
              target = target.slice(1, closeAngle).trim();
            }
          } else {
            const wsIdx = target.search(/\s/);
            if (wsIdx > 0) {
              target = target.slice(0, wsIdx);
            }
          }
          return { url: target, end: i };
        }
      }
    }
    return null;
  }

  function trimBareUrl(raw) {
    let url = raw;
    while (url.length > 0) {
      const last = url[url.length - 1];
      if (/[.,;:!?。、）」】》’”"']/.test(last)) {
        url = url.slice(0, -1);
        continue;
      }
      if (last === ")") {
        const opens = (url.match(/\(/g) || []).length;
        const closes = (url.match(/\)/g) || []).length;
        if (closes > opens) {
          url = url.slice(0, -1);
          continue;
        }
      }
      if (last === "]") {
        const opens = (url.match(/\[/g) || []).length;
        const closes = (url.match(/\]/g) || []).length;
        if (closes > opens) {
          url = url.slice(0, -1);
          continue;
        }
      }
      break;
    }
    return url;
  }

  function isWordChar(ch) {
    return Boolean(ch) && /[A-Za-z0-9_]/.test(ch);
  }

  function findClosingBackticks(str, startIdx, ticks) {
    let i = startIdx;
    const limit = Math.min(str.length, startIdx + MAX_INLINE_SCAN);
    while (i < limit) {
      if (str[i] === "`") {
        let run = 1;
        while (i + run < str.length && str[i + run] === "`") run += 1;
        if (run === ticks) {
          return i;
        }
        i += run;
        continue;
      }
      i += 1;
    }
    return -1;
  }

  function findClosingDelim(str, startIdx, delim) {
    let i = startIdx;
    const limit = Math.min(str.length, startIdx + MAX_INLINE_SCAN);
    while (i < limit) {
      if (str[i] === "\\") {
        i += 2;
        continue;
      }
      if (str[i] === "`") {
        let ticks = 1;
        while (i + ticks < str.length && str[i + ticks] === "`") ticks += 1;
        const closeTicks = findClosingBackticks(str, i + ticks, ticks);
        if (closeTicks >= 0) {
          i = closeTicks + ticks;
          continue;
        }
        i += ticks;
        continue;
      }
      if (str.startsWith(delim, i)) {
        return i;
      }
      i += 1;
    }
    return -1;
  }

  function renderInline(text, opts, depth = 0, inLink = false) {
    const frag = document.createDocumentFragment();
    if (!text) return frag;
    if (depth > MAX_NEST_DEPTH) {
      frag.appendChild(document.createTextNode(text));
      return frag;
    }

    let buf = "";
    const flushBuf = () => {
      if (buf) {
        frag.appendChild(document.createTextNode(buf));
        buf = "";
      }
    };

    let i = 0;
    while (i < text.length) {
      const ch = text[i];

      // Backslash escape for punctuation
      if (ch === "\\" && i + 1 < text.length && /[\\`*_~[\]()#+-]/.test(text[i + 1])) {
        buf += text[i + 1];
        i += 2;
        continue;
      }

      // Inline code (`...` or ``...``): require exact-length closing backtick run;
      // on unclosed runs emit the entire run literally so multi-backtick opens never re-enter.
      if (ch === "`") {
        let ticks = 1;
        while (text[i + ticks] === "`") ticks += 1;
        const closeIdx = findClosingBackticks(text, i + ticks, ticks);
        if (closeIdx > i + ticks) {
          flushBuf();
          const codeEl = document.createElement("code");
          codeEl.className = "md-inline-code";
          codeEl.textContent = text.slice(i + ticks, closeIdx);
          frag.appendChild(codeEl);
          i = closeIdx + ticks;
          continue;
        }
        buf += text.slice(i, i + ticks);
        i += ticks;
        continue;
      }

      // External Markdown image: ![alt](url) -> NEVER create <img>, render safe link pill or plain text
      if (!inLink && ch === "!" && text[i + 1] === "[") {
        const br = parseBracketed(text, i + 1);
        if (br && text[br.end + 1] === "(") {
          const par = parseParenTarget(text, br.end + 1);
          if (par) {
            const safe = normalizeSafeHref(par.url);
            if (safe && /^https?:/i.test(safe)) {
              flushBuf();
              const a = document.createElement("a");
              a.className = "md-ext-img";
              a.href = safe;
              a.target = "_blank";
              a.rel = "noopener noreferrer";
              let fallbackHost = "image";
              try {
                fallbackHost = new URL(safe).hostname || "image";
              } catch {
                fallbackHost = "image";
              }
              const altLabel = br.text.trim() || fallbackHost;
              a.textContent = `🖼 ${altLabel} ↗`;
              if (opts && opts.extImageTip) {
                a.setAttribute("data-tip", opts.extImageTip);
              }
              attachLinkHandler(a, safe, opts);
              frag.appendChild(a);
              const warnHost = getLinkHostWarning(br.text, safe);
              if (warnHost) appendHostWarningBadge(frag, warnHost, opts);
            } else {
              buf += text.slice(i, par.end + 1);
            }
            i = par.end + 1;
            continue;
          }
        }
      }

      // Markdown link: [label](url)
      if (!inLink && ch === "[") {
        const br = parseBracketed(text, i);
        if (br && text[br.end + 1] === "(") {
          const par = parseParenTarget(text, br.end + 1);
          if (par) {
            const safe = normalizeSafeHref(par.url);
            if (safe) {
              flushBuf();
              const a = document.createElement("a");
              a.className = "md-link";
              a.href = safe;
              a.target = "_blank";
              a.rel = "noopener noreferrer";
              const labelContent = br.text.trim() ? br.text : safe;
              a.appendChild(renderInline(labelContent, opts, depth + 1, true));
              attachLinkHandler(a, safe, opts);
              frag.appendChild(a);
              const warnHost = getLinkHostWarning(br.text, safe);
              if (warnHost) appendHostWarningBadge(frag, warnHost, opts);
            } else {
              buf += text.slice(i, par.end + 1);
            }
            i = par.end + 1;
            continue;
          }
        }
      }

      // Bare http(s) autolink
      if (!inLink && (ch === "h" || ch === "H") && (i === 0 || !isWordChar(text[i - 1]))) {
        const m = BARE_URL_RE.exec(text.slice(i));
        if (m) {
          const candidate = trimBareUrl(m[0]);
          const safe = normalizeSafeHref(candidate);
          if (safe) {
            flushBuf();
            const a = document.createElement("a");
            a.className = "md-link";
            a.href = safe;
            a.target = "_blank";
            a.rel = "noopener noreferrer";
            a.textContent = candidate;
            attachLinkHandler(a, safe, opts);
            frag.appendChild(a);
            const warnHost = getLinkHostWarning("", safe);
            if (warnHost) appendHostWarningBadge(frag, warnHost, opts);
            i += candidate.length;
            continue;
          }
        }
      }

      // Bold (**...** or __...__)
      if (
        (ch === "*" && text[i + 1] === "*") ||
        (ch === "_" && text[i + 1] === "_" && !isWordChar(text[i - 1]))
      ) {
        const delim = ch + ch;
        const closeIdx = findClosingDelim(text, i + 2, delim);
        if (closeIdx > i + 2 && (ch === "*" || !isWordChar(text[closeIdx + 2]))) {
          const inner = text.slice(i + 2, closeIdx);
          if (inner.trim()) {
            flushBuf();
            const strong = document.createElement("strong");
            strong.appendChild(renderInline(inner, opts, depth + 1, inLink));
            frag.appendChild(strong);
            i = closeIdx + 2;
            continue;
          }
        }
      }

      // Strikethrough (~~...~~)
      if (ch === "~" && text[i + 1] === "~") {
        const closeIdx = findClosingDelim(text, i + 2, "~~");
        if (closeIdx > i + 2) {
          const inner = text.slice(i + 2, closeIdx);
          if (inner.trim()) {
            flushBuf();
            const del = document.createElement("del");
            del.className = "md-del";
            del.appendChild(renderInline(inner, opts, depth + 1, inLink));
            frag.appendChild(del);
            i = closeIdx + 2;
            continue;
          }
        }
      }

      // Italic (*...*) — intentionally avoids single _ so snake_case stays intact
      if (ch === "*" && text[i + 1] !== "*" && text[i + 1] && !/\s/.test(text[i + 1])) {
        let closeIdx = -1;
        let scan = i + 1;
        while (scan < text.length) {
          if (text[scan] === "\\") {
            scan += 2;
            continue;
          }
          if (text[scan] === "`") {
            const nextTick = text.indexOf("`", scan + 1);
            if (nextTick > scan) {
              scan = nextTick + 1;
              continue;
            }
          }
          if (text[scan] === "*" && text[scan + 1] !== "*" && !/\s/.test(text[scan - 1])) {
            closeIdx = scan;
            break;
          }
          scan += 1;
        }
        if (closeIdx > i + 1) {
          const inner = text.slice(i + 1, closeIdx);
          flushBuf();
          const em = document.createElement("em");
          em.appendChild(renderInline(inner, opts, depth + 1, inLink));
          frag.appendChild(em);
          i = closeIdx + 1;
          continue;
        }
      }

      // @mention / @all / @channel / @here (avoid matching emails like user@domain.com)
      if (ch === "@" && (i === 0 || !/[A-Za-z0-9._%+-]/.test(text[i - 1]))) {
        const m = MENTION_RE.exec(text.slice(i));
        if (m) {
          flushBuf();
          const span = document.createElement("span");
          const tok = m[1].toLowerCase();
          const isBroadcast = tok === "all" || tok === "channel" || tok === "here";
          span.className = "md-mention" + (isBroadcast ? " md-mention-broadcast" : "");
          const resolved =
            !isBroadcast && opts && typeof opts.resolveMention === "function"
              ? String(opts.resolveMention(m[1]) || "").trim()
              : "";
          if (resolved) {
            span.textContent = `@${resolved}`;
            span.setAttribute("data-tip", m[0]);
          } else {
            span.textContent = m[0];
          }
          frag.appendChild(span);
          i += m[0].length;
          continue;
        }
      }

      buf += ch;
      i += 1;
    }

    flushBuf();
    return frag;
  }

  function isFenceStart(line) {
    const m = /^\s*(```+|~~~+)\s*([A-Za-z0-9_+#.-]*)\s*$/.exec(line);
    if (!m) return null;
    return { fenceChar: m[1][0], fenceLen: m[1].length, lang: m[2] || "" };
  }

  function isFenceEnd(line, fenceChar, fenceLen) {
    const trimmed = line.trim();
    if (trimmed.length < fenceLen) return false;
    for (let i = 0; i < trimmed.length; i += 1) {
      if (trimmed[i] !== fenceChar) return false;
    }
    return true;
  }

  function isHrLine(line) {
    return /^\s*(?:---+|\*\*\*+|___+)\s*$/.test(line);
  }

  function matchHeading(line) {
    const m = /^\s*(#{1,4})\s+(.+?)\s*#*$/.exec(line);
    if (!m) return null;
    return { level: m[1].length, content: m[2] };
  }

  function isQuoteLine(line) {
    return /^\s*>\s?(.*)$/.test(line);
  }

  function matchUnorderedItem(line) {
    const m = /^\s*[-*+]\s+(.*)$/.exec(line);
    return m ? m[1] : null;
  }

  function matchOrderedItem(line) {
    const m = /^\s*\d+\.\s+(.*)$/.exec(line);
    return m ? m[1] : null;
  }

  function isBlockBoundary(line) {
    return (
      !line.trim() ||
      Boolean(isFenceStart(line)) ||
      isHrLine(line) ||
      Boolean(matchHeading(line)) ||
      isQuoteLine(line) ||
      matchUnorderedItem(line) !== null ||
      matchOrderedItem(line) !== null
    );
  }

  function renderBlocks(lines, opts, depth = 0) {
    const frag = document.createDocumentFragment();
    let idx = 0;

    while (idx < lines.length) {
      const line = lines[idx];

      if (!line.trim()) {
        idx += 1;
        continue;
      }

      // Fenced code block
      const fence = isFenceStart(line);
      if (fence) {
        const codeLines = [];
        idx += 1;
        while (idx < lines.length && !isFenceEnd(lines[idx], fence.fenceChar, fence.fenceLen)) {
          codeLines.push(lines[idx]);
          idx += 1;
        }
        if (idx < lines.length) idx += 1;

        const codeText = codeLines.join("\n");
        const block = document.createElement("div");
        block.className = "md-code-block";

        const header = document.createElement("div");
        header.className = "md-code-header";

        const langEl = document.createElement("span");
        langEl.className = "md-code-lang";
        langEl.textContent = fence.lang || "";
        header.appendChild(langEl);
        header.appendChild(createCopyButton(codeText, opts));

        const pre = document.createElement("pre");
        pre.className = "md-code-pre";
        const code = document.createElement("code");
        code.textContent = codeText;
        pre.appendChild(code);

        block.appendChild(header);
        block.appendChild(pre);
        frag.appendChild(block);
        continue;
      }

      // Horizontal rule
      if (isHrLine(line)) {
        const hr = document.createElement("hr");
        hr.className = "md-hr";
        frag.appendChild(hr);
        idx += 1;
        continue;
      }

      // Heading (# .. ####)
      const heading = matchHeading(line);
      if (heading) {
        const h = document.createElement("div");
        h.className = `md-heading md-h${heading.level}`;
        h.appendChild(renderInline(heading.content, opts, 0));
        frag.appendChild(h);
        idx += 1;
        continue;
      }

      // Blockquote (> ...)
      if (isQuoteLine(line)) {
        const quoteLines = [];
        while (idx < lines.length && isQuoteLine(lines[idx])) {
          const m = /^\s*>\s?(.*)$/.exec(lines[idx]);
          quoteLines.push(m ? m[1] : "");
          idx += 1;
        }
        const bq = document.createElement("blockquote");
        bq.className = "md-quote";
        if (depth < 2) {
          bq.appendChild(renderBlocks(quoteLines, opts, depth + 1));
        } else {
          const p = document.createElement("p");
          p.className = "md-p";
          quoteLines.forEach((ql, qi) => {
            if (qi > 0) p.appendChild(document.createElement("br"));
            p.appendChild(renderInline(ql, opts, 0));
          });
          bq.appendChild(p);
        }
        frag.appendChild(bq);
        continue;
      }

      // Unordered list (- / * / +, including task checkboxes)
      if (matchUnorderedItem(line) !== null) {
        const ul = document.createElement("ul");
        ul.className = "md-list md-ul";
        while (idx < lines.length) {
          const itemText = matchUnorderedItem(lines[idx]);
          if (itemText === null) break;
          const li = document.createElement("li");
          const taskMatch = /^\[([ xX])\]\s+(.*)$/.exec(itemText);
          if (taskMatch) {
            const checked = taskMatch[1].toLowerCase() === "x";
            li.className = "md-task-item" + (checked ? " is-checked" : "");
            const box = document.createElement("span");
            box.className = "md-checkbox" + (checked ? " checked" : "");
            box.setAttribute("aria-hidden", "true");
            box.textContent = checked ? "✓" : "";
            const txt = document.createElement("span");
            txt.className = "md-task-text";
            txt.appendChild(renderInline(taskMatch[2], opts, 0));
            li.appendChild(box);
            li.appendChild(txt);
          } else {
            li.appendChild(renderInline(itemText, opts, 0));
          }
          ul.appendChild(li);
          idx += 1;
        }
        frag.appendChild(ul);
        continue;
      }

      // Ordered list (1. ...)
      if (matchOrderedItem(line) !== null) {
        const ol = document.createElement("ol");
        ol.className = "md-list md-ol";
        while (idx < lines.length) {
          const itemText = matchOrderedItem(lines[idx]);
          if (itemText === null) break;
          const li = document.createElement("li");
          li.appendChild(renderInline(itemText, opts, 0));
          ol.appendChild(li);
          idx += 1;
        }
        frag.appendChild(ol);
        continue;
      }

      // Paragraph (preserve single line breaks like chat messages)
      const paraLines = [];
      while (idx < lines.length && !isBlockBoundary(lines[idx])) {
        paraLines.push(lines[idx]);
        idx += 1;
      }
      if (paraLines.length > 0) {
        const p = document.createElement("p");
        p.className = "md-p";
        paraLines.forEach((pl, pi) => {
          if (pi > 0) p.appendChild(document.createElement("br"));
          p.appendChild(renderInline(pl, opts, 0));
        });
        frag.appendChild(p);
      }
    }

    return frag;
  }

  function render(text, opts = {}) {
    const normalized = String(text || "").replace(/\r\n?/g, "\n");
    if (!normalized.trim()) {
      return document.createDocumentFragment();
    }
    if (normalized.length > MAX_MARKDOWN_CHARS) {
      const frag = document.createDocumentFragment();
      const pre = document.createElement("p");
      pre.className = "md-p";
      pre.textContent = normalized;
      frag.appendChild(pre);
      return frag;
    }
    return renderBlocks(normalized.split("\n"), opts, 0);
  }

  window.MMMarkdown = {
    render,
    isSafeHref,
  };
})();
