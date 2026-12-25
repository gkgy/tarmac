// Run with Node 24+ (Pi's installed runtime supports TypeScript type stripping).
import assert from "node:assert/strict";
import test from "node:test";
import install from "../assets/pi/tarmac-length-recovery.ts";

const prior = { type: "message", id: "past", message: { role: "assistant", content: [{ type: "text", text: "prior result" }] } };
const user = { type: "message", id: "user", message: { role: "user", content: [
    { type: "text", text: "What is pictured?" }, { type: "image", mimeType: "image/png", data: "AQID" },
] } };
const length = { role: "assistant", provider: "tarmac", model: "vision", stopReason: "length",
    content: [{ type: "thinking", thinking: "hmm" }], timestamp: 17,
    usage: { input: 61089, output: 1, cacheRead: 0, cacheWrite: 0 } };

function runtime(branch = [prior, user]) {
    const handlers = new Map();
    const old = process.env.ORCA_STRUCTURED_SESSION;
    process.env.ORCA_STRUCTURED_SESSION = "1";
    try {
        install({ on: (event, handler) => handlers.set(event, handler) });
    } finally {
        if (old === undefined) delete process.env.ORCA_STRUCTURED_SESSION;
        else process.env.ORCA_STRUCTURED_SESSION = old;
    }
    const ctx = {
        mode: "rpc", model: { id: "vision", provider: "tarmac", contextWindow: 65536, maxTokens: 4096, baseUrl: "http://127.0.0.1:19000/v1" },
        hasPendingMessages: () => false, sessionManager: {
            getBranch: () => branch,
            buildSessionProjection: () => ({ entries: branch.map(sourceEntry => ({
                sourceEntry, messages: sourceEntry.message ? [sourceEntry.message] : [],
            })) }),
        },
    };
    return {
        ctx, budget: limit => handlers.get("before_provider_request")({ payload: { max_tokens: limit } }, ctx),
        endMessage: (message = length) => handlers.get("message_end")({ message }, ctx),
        endTurn: () => handlers.get("turn_end")({ message: length, outcome: "completed", continue: false,
            entries: [], messageEntryId: "cut", toolResults: [] }, ctx),
    };
}

test("one continuation uses the original user entry and an omission, with no new user message", () => {
    const branch = [prior, user];
    const first = runtime(branch);
    assert.equal(first.endMessage(), undefined);
    const proposal = first.endTurn();
    assert.equal(proposal.continue, true);
    const [edit, compaction] = proposal.entries;
    assert.deepEqual(edit, { type: "context_edit", targetId: "cut", replacement: null });
    assert.equal(compaction.firstKeptEntryId, user.id);
    assert.match(compaction.summary, /prior result/);
    assert.equal(first.endTurn(), undefined);
    const resumed = runtime([...branch, ...proposal.entries]);
    const failure = resumed.endMessage().message;
    assert.equal(failure.rawStopReason, "length");
    assert.match(failure.content.at(-1).text, /已重试一次/);
    assert.equal(resumed.endTurn(), undefined);
});

test("no recoverable history gives visible feedback and no continuation", () => {
    const r = runtime([user]);
    assert.match(r.endMessage().message.content.at(-1).text, /压缩失败/);
    assert.equal(r.endTurn(), undefined);
});

test("an already executed tool or visible output is never replayed", () => {
    const r = runtime([prior, user, { type: "message", message: { role: "toolResult" } }]);
    assert.match(r.endMessage().message.content.at(-1).text, /已执行工具/);
    assert.equal(r.endTurn(), undefined);
    const partial = { ...length, content: [{ type: "text", text: "partial answer" }] };
    assert.deepEqual(r.endMessage(partial).message.content, partial.content);
    assert.equal(r.endTurn(), undefined);
});

test("ordinary completions, cancellation, remote endpoints and other providers pass through", () => {
    for (const stopReason of ["stop", "aborted", "toolUse"]) {
        const r = runtime();
        assert.equal(r.endMessage({ ...length, stopReason }), undefined);
        assert.equal(r.endTurn(), undefined);
    }
    for (const override of [{ baseUrl: "https://example.org/v1" }, { provider: "other" }]) {
        const r = runtime();
        Object.assign(r.ctx.model, override);
        assert.equal(r.endMessage(), undefined);
        assert.equal(r.endTurn(), undefined);
    }
    const r = runtime();
    r.endMessage();
    r.ctx.signal = AbortSignal.abort();
    assert.equal(r.endTurn(), undefined);
});

test("actual request clamp triggers recovery below the reported usage watermark", () => {
    const r = runtime();
    r.budget(1);
    r.endMessage({ ...length, usage: { ...length.usage, input: 48351 } });
    assert.equal(r.endTurn().continue, true);
});
