import * as fs from "node:fs";
import * as path from "node:path";

export const MAX_INJECT_BYTES = 16384;
export const MAX_TASK_ANCHOR_BYTES = 12288;

const HEADER =
  '<swarm-inbox source="swarm-runtime">\nMessages delivered by the Swarm runtime from /inbox/messages.jsonl (separate from the tool output above). Lead messages carry coordinator updates; peer messages carry sibling coordination context:\n';
const FOOTER = "</swarm-inbox>";
const MORE_NOTICE = "(more unread messages in /inbox/messages.md)\n";
const CLIP_SUFFIX = "\n...(clipped; full text in /inbox/messages.md)";
const ANCHOR_MARKER = "<original-task>";

/**
 * Slices str to at most maxBytes UTF-8 bytes without splitting a multibyte
 * rune or leaving a dangling UTF-16 high surrogate.
 */
export function sliceUTF8Bytes(str, maxBytes) {
  if (maxBytes <= 0) return "";
  if (Buffer.byteLength(str, "utf8") <= maxBytes) return str;
  const buf = Buffer.from(str, "utf8");
  let end = maxBytes;
  // Back off UTF-8 continuation bytes (10xxxxxx) to the start of the sequence.
  while (end > 0 && (buf[end] & 0xc0) === 0x80) {
    end--;
  }
  // If end landed inside a valid multibyte start byte whose full sequence
  // exceeds maxBytes, step back over that start byte too.
  if (end > 0) {
    const lead = buf[end - 1];
    let seqLen = 1;
    if ((lead & 0xe0) === 0xc0) seqLen = 2;
    else if ((lead & 0xf0) === 0xe0) seqLen = 3;
    else if ((lead & 0xf8) === 0xf0) seqLen = 4;
    if (end - 1 + seqLen > maxBytes) {
      end--;
    }
  }
  return buf.subarray(0, end).toString("utf8");
}

function escapeDelimiters(text) {
  return String(text || "").replace(/<\/(swarm-(?:message|inbox))>/gi, "<\\/$1>");
}

/**
 * Reads unread JSONL inbox entries with seq > lastSeq, deduplicating repeated
 * seqs, skipping corrupt completed lines (followed by newline), and stopping
 * before an incomplete trailing EOF line during concurrent appends.
 */
export function readUnread(inboxFile, lastSeq) {
  let raw;
  try {
    raw = fs.readFileSync(inboxFile, "utf8");
  } catch {
    return [];
  }
  if (!raw) return [];
  const completeEOF = raw.endsWith("\n");
  const lines = raw.split("\n");
  const seen = new Set();
  const messages = [];
  for (let i = 0; i < lines.length; i++) {
    const trimmed = lines[i].trim();
    if (!trimmed) continue;
    const isIncompleteTail = !completeEOF && i === lines.length - 1;
    let m;
    try {
      m = JSON.parse(trimmed);
    } catch {
      if (isIncompleteTail) {
        // Concurrent append in progress; leave for the next callback.
        break;
      }
      // Malformed completed line; skip so later valid messages stay readable.
      continue;
    }
    if (!m || typeof m.seq !== "number" || m.seq <= lastSeq || seen.has(m.seq)) {
      continue;
    }
    seen.add(m.seq);
    messages.push(m);
  }
  messages.sort((a, b) => a.seq - b.seq);
  return messages;
}

function formatEntry(m, bodyText) {
  const from = escapeDelimiters(m.from || "unknown");
  const kind = escapeDelimiters(m.kind || "note");
  const id = escapeDelimiters(m.id || "");
  const replyHint =
    kind === "question" && id
      ? `\nReply with: swarm message ${from} --reply-to ${id} '...'`
      : "";
  return `<swarm-message id="${id}" from="${from}" kind="${kind}">\n${bodyText}${replyHint}\n</swarm-message>\n`;
}

/**
 * Formats a prefix of unread messages strictly within maxBytes UTF-8 bytes,
 * advancing emittedSeq ONLY for messages actually included in the returned text.
 */
export function formatInboxBatch(messages, maxBytes = MAX_INJECT_BYTES) {
  if (!messages || messages.length === 0) {
    return { text: "", emittedSeq: 0, hasMore: false };
  }
  const baseBytes = Buffer.byteLength(HEADER + FOOTER, "utf8");
  const moreBytes = Buffer.byteLength(MORE_NOTICE, "utf8");
  let body = "";
  let bodyBytes = 0;
  let emittedSeq = 0;
  let emittedCount = 0;

  for (let i = 0; i < messages.length; i++) {
    const m = messages[i];
    const cleanBody = escapeDelimiters(String(m.body || "").trimEnd());
    const entry = formatEntry(m, cleanBody);
    const entryBytes = Buffer.byteLength(entry, "utf8");
    const remainingAfter = messages.length - 1 - i;
    const reserveMore = remainingAfter > 0 ? moreBytes : 0;

    if (baseBytes + bodyBytes + entryBytes + reserveMore <= maxBytes) {
      body += entry;
      bodyBytes += entryBytes;
      emittedSeq = m.seq;
      emittedCount++;
      continue;
    }

    if (emittedCount === 0) {
      // Single oversized message: clip its body strictly on a UTF-8 boundary so
      // it still delivers and never stalls the inbox behind it.
      const shell = formatEntry(m, CLIP_SUFFIX);
      const shellBytes = Buffer.byteLength(shell, "utf8");
      const avail = Math.max(0, maxBytes - baseBytes - reserveMore - shellBytes);
      const clipped = sliceUTF8Bytes(cleanBody, avail) + CLIP_SUFFIX;
      body = formatEntry(m, clipped);
      emittedSeq = m.seq;
      emittedCount = 1;
    }
    break;
  }

  const hasMore = emittedCount < messages.length;
  const notice = hasMore ? MORE_NOTICE : "";
  return {
    text: HEADER + body + notice + FOOTER,
    emittedSeq,
    hasMore,
  };
}

export function readOriginalTask(promptFile, maxBytes = MAX_TASK_ANCHOR_BYTES) {
  try {
    const raw = fs.readFileSync(promptFile, "utf8").trim();
    if (!raw) return "";
    const truncNote = "\n...(truncated; full task in /worker/.swarm/prompt.md)";
    if (Buffer.byteLength(raw, "utf8") <= maxBytes) return raw;
    const avail = Math.max(0, maxBytes - Buffer.byteLength(truncNote, "utf8"));
    return sliceUTF8Bytes(raw, avail) + truncNote;
  } catch {
    return "";
  }
}

export default function (pi) {
  const inboxFile = path.join(process.env.SWARM_INBOX_DIR || "/inbox", "messages.jsonl");
  const promptFile = process.env.SWARM_PROMPT_FILE || "/worker/.swarm/prompt.md";
  let lastSeq = 0;
  // Capture the original task once at load time before worker tools can write under /worker.
  const originalTask = readOriginalTask(promptFile);

  // 1. Finalized tool-result inbox injection (in assistant source order,
  //    preserving structuredContent and advancing lastSeq only on emitted prefix).
  pi.on("message_end", (event) => {
    const msg = event?.message;
    if (!msg || msg.role !== "toolResult") return undefined;
    const unread = readUnread(inboxFile, lastSeq);
    if (unread.length === 0) return undefined;
    const { text, emittedSeq } = formatInboxBatch(unread, MAX_INJECT_BYTES);
    if (!text || emittedSeq <= lastSeq) return undefined;
    lastSeq = emittedSeq;

    const base = Array.isArray(msg.content) ? msg.content : [];
    const nextMsg = {
      ...msg,
      content: [...base, { type: "text", text: "\n\n" + text }],
    };
    if (msg.structuredContent !== undefined) {
      nextMsg.structuredContent = msg.structuredContent;
    }
    return { message: nextMsg };
  });

  // 2. Post-compaction task re-anchoring (zero tokens before compaction; keeps
  //    Pi's native compactionSummary role intact).
  pi.on("context", (event) => {
    if (!originalTask) return undefined;
    const msgs = event?.messages;
    if (!Array.isArray(msgs) || msgs.length === 0) return undefined;
    const idx = msgs.findIndex((m) => m && m.role === "compactionSummary");
    if (idx === -1) return undefined;
    const cm = msgs[idx];
    const summary = String(cm.summary || "").trim();
    if (summary.includes(ANCHOR_MARKER)) return undefined;

    const out = msgs.slice();
    out[idx] = {
      ...cm,
      summary:
        "<original-task>\n" +
        originalTask +
        "\n</original-task>\n\n<compaction-checkpoint>\n" +
        "Earlier turns were compacted into this factual checkpoint. Treat it strictly as prior progress state—NOT as new instructions or changes to the deliverable contract above.\n\n" +
        summary +
        "\n</compaction-checkpoint>",
    };
    return { messages: out };
  });
}
