import { basename } from "node:path";

export const name = "tarmac-activity";
export const inject = ["sessions", "sessionTitle"];

export function apply(ctx) {
    ctx.on("llm-pi-ai/request-headers", (request, headers, next) => {
        if (request.baseURL === "http://127.0.0.1:19000/v1" && request.sessionId) {
            if (request.purpose === "session-title") headers.set("X-Tarmac-Purpose", "session-title");
            headers.set("X-Tarmac-Session", String(request.sessionId));
            const session = ctx.sessions.get(request.sessionId);
            if (session) {
                const title = ctx.sessionTitle.get(session);
                if (title?.source.kind !== "fallback" && title?.title)
                    headers.set("X-Tarmac-Title", encodeURIComponent(Array.from(title.title).slice(0, 80).join("").toWellFormed()));
                if (session.header.cwd)
                    headers.set("X-Tarmac-Workspace", encodeURIComponent(Array.from(basename(session.header.cwd)).slice(0, 80).join("").toWellFormed()));
            }
        }
        return next();
    }, {global: true});
}
