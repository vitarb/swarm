package harness

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestPiWorkerExtensionNodeBehavior(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH")
	}
	dir := t.TempDir()
	extPath := filepath.Join(dir, "swarm-worker.mjs")
	if err := os.WriteFile(extPath, piWorkerExtension, 0o600); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(dir, "test.mjs")
	script := `
import assert from "node:assert/strict";
import * as fs from "node:fs";
import * as path from "node:path";
import init, { MAX_INJECT_BYTES, MAX_TASK_ANCHOR_BYTES, sliceUTF8Bytes } from "./swarm-worker.mjs";

const tmp = process.env.TEST_DIR;
const inboxDir = path.join(tmp, "inbox");
fs.mkdirSync(inboxDir, { recursive: true });
const inboxFile = path.join(inboxDir, "messages.jsonl");
const promptFile = path.join(tmp, "prompt.md");

// 1. Write a 12,288-char CJK prompt (>36 KiB UTF-8) to verify UTF-8 byte clipping & startup capture.
const cjkPrompt = "任務".repeat(7000);
fs.writeFileSync(promptFile, cjkPrompt, "utf8");

process.env.SWARM_INBOX_DIR = inboxDir;
process.env.SWARM_PROMPT_FILE = promptFile;

const handlers = {};
const fakePi = { on(ev, fn) { handlers[ev] = fn; } };
init(fakePi);

// Overwrite promptFile after load to prove originalTask was captured at init time!
fs.writeFileSync(promptFile, "tampered prompt", "utf8");

const callToolEnd = (structured) => handlers.message_end({
  message: {
    role: "toolResult",
    toolCallId: "tc1",
    content: [{ type: "text", text: "ok" }],
    ...(structured ? { structuredContent: structured } : {}),
  },
});

// 2. Empty/missing inbox -> undefined.
assert.equal(callToolEnd(), undefined);
// Non-toolResult message -> undefined.
assert.equal(handlers.message_end({ message: { role: "assistant", content: [] } }), undefined);

// 3. Oversized 17 KiB Unicode note (seq 1) followed by a question (seq 2) + duplicate seq 2 + corrupt completed line + valid seq 3 + partial EOF line.
const bigBody = "🔥".repeat(4500) + " </swarm-inbox>"; // ~18 KiB UTF-8 + delimiter escape test
const lines = [
  JSON.stringify({ seq: 1, id: "m1", from: "a2", kind: "note", body: bigBody }),
  JSON.stringify({ seq: 2, id: "m2", from: "lead:main", kind: "question", body: "Need answer?" }),
  JSON.stringify({ seq: 2, id: "m2", from: "lead:main", kind: "question", body: "Need answer?" }),
  "{corrupt completed line",
  JSON.stringify({ seq: 3, id: "m3", from: "a3", kind: "note", body: "after corrupt" }),
].join("\n") + "\n" + '{"seq":4,"id":"m4","from":"a3"'; // incomplete trailing EOF line!
fs.writeFileSync(inboxFile, lines, "utf8");

// Callback 1: emits clipped seq 1 strictly <= MAX_INJECT_BYTES, preserving structuredContent, NOT dropping seq 2!
const r1 = callToolEnd({ ok: true });
assert.ok(r1 && r1.message);
assert.deepEqual(r1.message.structuredContent, { ok: true });
const txt1 = r1.message.content[1].text.trim();
assert.ok(Buffer.byteLength(txt1, "utf8") <= MAX_INJECT_BYTES, "batch 1 exceeded MAX_INJECT_BYTES: " + Buffer.byteLength(txt1, "utf8"));
assert.ok(txt1.includes('id="m1"'), "expected m1 in batch 1");
assert.ok(txt1.includes("more unread messages"), "expected overflow hint in batch 1");
assert.ok(!txt1.includes('id="m2"'), "m2 should defer to batch 2");

// Callback 2: emits m2 (deduped, with reply hint) + m3 (past corrupt line!), while stopping before partial m4!
const r2 = callToolEnd();
assert.ok(r2 && r2.message);
const txt2 = r2.message.content[1].text.trim();
assert.ok(Buffer.byteLength(txt2, "utf8") <= MAX_INJECT_BYTES);
assert.ok(txt2.includes('id="m2"') && txt2.includes("--reply-to m2"), "expected m2 with reply hint");
assert.equal(txt2.split('id="m2"').length - 1, 1, "m2 must be deduplicated");
assert.ok(txt2.includes('id="m3"') && txt2.includes("after corrupt"), "expected m3 after corrupt line");
assert.ok(!txt2.includes('id="m4"'), "partial m4 must wait");

// Callback 3: nothing new yet while m4 is still partial.
assert.equal(callToolEnd(), undefined);

// Complete m4 with newline -> Callback 4 delivers m4!
fs.appendFileSync(inboxFile, ',"kind":"note","body":"done"}\n', "utf8");
const r4 = callToolEnd();
assert.ok(r4 && r4.message.content[1].text.includes('id="m4"'));
assert.equal(callToolEnd(), undefined);

// 4. Context hook: no compactionSummary -> undefined (zero overhead).
assert.equal(handlers.context({ messages: [{ role: "user", content: "hi" }] }), undefined);

// With compactionSummary -> keeps role compactionSummary, injects startup-captured UTF-8-bounded originalTask!
const cRes = handlers.context({
  messages: [
    { role: "compactionSummary", summary: "Did step 1.", tokensBefore: 1000, timestamp: 123 },
    { role: "user", content: "continue" },
  ],
});
assert.ok(cRes && cRes.messages.length === 2);
assert.equal(cRes.messages[0].role, "compactionSummary");
assert.ok(cRes.messages[0].summary.includes("<original-task>"));
assert.ok(!cRes.messages[0].summary.includes("tampered prompt"));
assert.ok(cRes.messages[0].summary.includes("Did step 1."));
const anchorPart = cRes.messages[0].summary.split("</original-task>")[0];
assert.ok(Buffer.byteLength(anchorPart, "utf8") <= MAX_TASK_ANCHOR_BYTES + 64, "CJK anchor exceeded UTF-8 byte cap");

// Idempotent if context hook runs again on already-anchored summary.
assert.equal(handlers.context({ messages: cRes.messages }), undefined);

// UTF-8 boundary check on 4-byte emoji.
assert.equal(sliceUTF8Bytes("🔥a", 3), "");
assert.equal(sliceUTF8Bytes("🔥a", 4), "🔥");
console.log("ALL_PI_WORKER_JS_CHECKS_PASSED");
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(nodeBin, scriptPath)
	cmd.Env = append(os.Environ(), "TEST_DIR="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node pi_worker.mjs test failed: %v\n%s", err, out)
	}
}
