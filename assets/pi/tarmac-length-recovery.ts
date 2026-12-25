// Pi 1.7 actionable boundaries keep the persisted user message (including images)
// and run the continuation before the session settles in Orca.
import type { AssistantMessage, UserMessage } from "@earendil-works/pi-ai";
import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent";

const kind = "tarmac-length-recovery";
const repeated = "压缩后仍被截断，没有生成正文。本回合已重试一次，已停止。";

function local(ctx: ExtensionContext): ctx is ExtensionContext & { model: NonNullable<ExtensionContext["model"]> } {
    return ctx.mode === "rpc" && ctx.model?.provider === "tarmac" &&
        ["localhost", "127.0.0.1", "[::1]"].includes(new URL(ctx.model.baseUrl).hostname);
}

function textOf(content: UserMessage["content"] | AssistantMessage["content"]) {
    if (typeof content === "string") return content;
    return content.flatMap(part => part.type === "text" ? [part.text] : []).join("\n");
}

function checkpoint(ctx: ExtensionContext, userId: string) {
    const projection = ctx.sessionManager.buildSessionProjection().entries;
    const cut = projection.findIndex(entry => entry.sourceEntry.id === userId &&
        entry.messages.some(message => message.role === "user"));
    if (cut < 0) throw new Error("当前上下文已无法定位原始用户消息");
    // Summarizing via the same model exhausted its output budget in the original
    // incident. Keep bounded verbatim excerpts of earlier conversation instead.
    // Use the projection so omitted/edited content never re-enters the request.
    let previous = "";
    let recent = "";
    for (const entry of projection.slice(0, cut)) {
        for (const message of entry.messages) {
            if (message.role === "compactionSummary") previous = message.summary.slice(-2400);
            if (message.role !== "user" && message.role !== "assistant") continue;
            const text = textOf(message.content).trim();
            if (text) recent = (recent + "\n" + message.role + ": " + text.slice(-1000)).slice(-4000);
        }
    }
    if (!recent && !previous && !projection.slice(0, cut).some(e =>
        e.messages.some(m => m.role === "toolResult"))) throw new Error("没有可压缩的早期回合");
    return {
        summary: "Earlier conversation excerpts (older history remains in the session):\n" +
            [previous, recent].filter(Boolean).join("\n"),
        firstKeptEntryId: userId,
        details: { recovery: kind, userId },
    };
}

function isRecovery(details: unknown, userId: string) {
    return typeof details === "object" && details !== null &&
        "recovery" in details && details.recovery === kind && "userId" in details && details.userId === userId;
}

function terminal(message: AssistantMessage, notice?: string): { message: AssistantMessage } {
    // Pi otherwise automatically omits even a visible early length response.
    // Keep provider termination/usage and all existing blocks for the transcript.
    return { message: { ...message, rawStopReason: message.rawStopReason ?? message.stopReason,
        stopReason: "stop", content: notice ? [...message.content, { type: "text", text: notice }] : message.content } };
}

export default function (pi: ExtensionAPI) {
    if (!process.env.ORCA_STRUCTURED_SESSION) return;
    type Checkpoint = ReturnType<typeof checkpoint>;
    let requestBudget: number | undefined;
    let planned: { timestamp: number; compaction: Checkpoint } | undefined;
    let pendingResume: Checkpoint | undefined;
    const resumeTag = kind + "-resume";
    // Orca bot chats prepend host instructions to ordinary input. An explicit
    // recovery request may finish a pre-install attempt already omitted by Pi.
    pi.on("input", async (event, ctx) => {
        if (!local(ctx) || event.source !== "rpc" || event.images?.length) return;
        const command = event.text.trim().split("\n").at(-1)?.trim() ?? "";
        const targeted = /^恢复未完成回合 ([a-f0-9]{8})$/.exec(command);
        if (!targeted) return;
        // On reconnect Orca re-selects its model before delivering the prompt.
        const [user, failed, edit] = ctx.sessionManager.getBranch()
            .filter(e => e.type !== "model_change" && e.type !== "thinking_level_change").slice(-3);
        if (!ctx.isIdle() || pendingResume || user?.type !== "message" || user.message.role !== "user" ||
            failed?.type !== "message" || failed.message.role !== "assistant" ||
            failed.id !== targeted[1] || failed.message.stopReason !== "length" || failed.message.provider !== "tarmac" ||
            failed.message.model !== ctx.model.id || textOf(failed.message.content).trim() ||
            failed.message.content.some(p => p.type === "toolCall") || edit?.type !== "context_edit" ||
            edit.targetId !== failed.id || edit.replacement !== null) {
            ctx.ui.notify("当前没有可恢复的原始截断回合，已停止。", "warning");
            return { action: "handled" };
        }
        try {
            pendingResume = checkpoint(ctx, user.id);
            await new Promise((resolve, reject) => ctx.compact({
                customInstructions: resumeTag, onComplete: resolve, onError: reject,
            }));
            const leaf = ctx.sessionManager.getLeafEntry();
            if (leaf?.type !== "compaction" || !isRecovery(leaf.details, user.id) ||
                leaf.firstKeptEntryId !== user.id) throw new Error("未能确认原始用户回合的压缩记录");
            pi.sendMessage({ customType: resumeTag, content: "继续回答。", display: false }, { triggerTurn: true });
        } catch (error) {
            ctx.ui.notify("原回合压缩失败，已停止重试。" + String(error), "error");
        } finally {
            pendingResume = undefined;
        }
        return { action: "handled" };
    });
    pi.on("session_before_compact", event => {
        if (pendingResume && event.reason === "manual" && event.customInstructions === resumeTag)
            return { compaction: { ...pendingResume, tokensBefore: event.preparation.tokensBefore } };
    });
    pi.on("context", (event, ctx) => {
        if (local(ctx) && event.messages.some(m => m.role === "custom" && m.customType === resumeTag))
            return { messages: event.messages.filter(m => m.role !== "custom" || m.customType !== resumeTag) };
    });
    pi.on("turn_start", () => { requestBudget = undefined; });
    pi.on("before_provider_request", ({ payload }, ctx) => {
        if (!local(ctx) || !payload || typeof payload !== "object") return;
        const limit = "max_completion_tokens" in payload ? payload.max_completion_tokens :
            "max_tokens" in payload ? payload.max_tokens : undefined;
        requestBudget = typeof limit === "number" && limit > 0 ? limit : undefined;
    });
    pi.on("message_end", ({ message }, ctx) => {
        if (message.role !== "assistant" || !["length", "error"].includes(message.stopReason) || !local(ctx) ||
            ctx.signal?.aborted || message.provider !== "tarmac" || message.model !== ctx.model.id ||
            message.content.some(part => part.type === "toolCall")) return;
        const branch = ctx.sessionManager.getBranch();
        const index = branch.findLastIndex(e => e.type === "message" && e.message.role === "user");
        if (index < 0) return;
        const userId = branch[index].id;
        const tail = branch.slice(index + 1);
        const attempted = tail.some(e => e.type === "compaction" && isRecovery(e.details, userId));
        if (message.stopReason === "error") {
            if (attempted) return terminal(message, "压缩后的请求失败，已停止重试。" + (message.errorMessage ?? ""));
            return;
        }
        const u = message.usage;
        // Pi clamps against its estimate before the provider counts tokens. The
        // actual input can be below the usual watermark even with one token left.
        const clamped = requestBudget !== undefined && requestBudget < ctx.model.maxTokens;
        if (!attempted && !clamped && u.input + u.cacheRead + u.cacheWrite < ctx.model.contextWindow * 0.75) return;
        if (textOf(message.content).trim()) return terminal(message);
        if (attempted) return terminal(message, repeated);
        if (ctx.hasPendingMessages() || tail.some(e => e.type === "message" &&
            (e.message.role === "toolResult" || e.message.role === "assistant" &&
            (textOf(e.message.content).trim() || e.message.content.some(p => p.type === "toolCall"))))) {
            return terminal(message, "本轮已执行工具、已有正文或还有排队消息。回复被截断，已停止自动重试。");
        }
        try {
            planned = { timestamp: message.timestamp, compaction: checkpoint(ctx, userId) };
        } catch (error) {
            return terminal(message, "长上下文压缩失败，已停止重试。" + String(error));
        }
    });

    pi.on("turn_end", (event, ctx) => {
        const plan = planned;
        planned = undefined;
        if (!plan || event.message.role !== "assistant" || plan.timestamp !== event.message.timestamp || ctx.signal?.aborted ||
            event.outcome !== "completed" || event.continue || event.toolResults.length) return;
        return { entries: [...event.entries,
            { type: "context_edit", targetId: event.messageEntryId, replacement: null },
            { type: "compaction", ...plan.compaction }], continue: true };
    });
    pi.on("session_shutdown", () => {
        planned = undefined;
        pendingResume = undefined;
    });
}
