import { basename } from "node:path";
import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";

export default function (pi: ExtensionAPI) {
    pi.on("before_provider_headers", ({ headers }, ctx) => {
        if (ctx.model?.provider !== "tarmac" || ctx.model.baseUrl !== "http://127.0.0.1:19000/v1") return;
        headers["X-Tarmac-Source"] = process.env.ORCA_STRUCTURED_SESSION ? "orca-pi" : "pi";
        headers["X-Tarmac-Session"] = ctx.sessionManager.getSessionId();
        const workspace = basename(ctx.cwd);
        const name = ctx.sessionManager.getSessionName();
        if (workspace) headers["X-Tarmac-Workspace"] = encodeURIComponent(Array.from(workspace).slice(0, 80).join("").toWellFormed());
        if (name) headers["X-Tarmac-Title"] = encodeURIComponent(Array.from(name).slice(0, 80).join("").toWellFormed());
    });
}
