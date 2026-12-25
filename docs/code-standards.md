# Code Standards — 代码与审查硬性规范

> **生效范围**：所有新增代码、Bug 修复、引擎适配器接入与代码审查（Gemini 与 Codex 均需逐条核对）。
> **动态演进**：当 `LESSONS.md` 中任意错题累计在不同日期出现 3 次（`Seen 3×`）时，必须自动晋升至本文件第 3 节，成为不可绕过的合并前硬检查项。

---

## 1. 通用与本机专项工程规范

1. **最小变更面原则**：修复 Bug 或实现小需求时，严禁顺手重构或大面积格式化无关文件，保持 diff 聚焦且可审查。
2. **错误处理显式化**：禁止静默吞异常（`except Exception: pass`）；对外报错必须携带可诊断上下文（模型 ID、引擎名、端口或路径）。
3. **凭据与 Token 安全**：本地服务的私密 Token（例如 `H3cApp` 的 `~/Library/Application Support/H3cApp/api-token`）只能在进程内存读取并通过 HTTP Header 传递，**严禁**拼接到命令行参数、URL、日志或提交进仓库。
4. **本地回环请求禁用代理**：所有调用本机 `127.0.0.1` / `localhost` 本地 AI 引擎的 HTTP 客户端必须显式关闭环境变量代理（如 `httpx.AsyncClient(trust_env=False)`），防止系统代理劫持回环流量。
5. **外接 SSD 防写爆约束**：任何模型下载、缓存、临时输出都必须经过 `VolumeGuard` 检查并落在已配置的外置卷（示例 `/Volumes/AI-SSD`）下，禁止回退写入内盘 `/`。
6. **精确进程管理**：Adapter 启停子进程时必须持有并仅终止自己拉起的子进程句柄/PID，禁止执行全局 `pkill` / `killall`。
7. **文档同步更新**：修改调度状态机、Adapter 契约或网关 API 时，必须同步更新 `docs/subsystems/<subsystem>.md`。
8. **不推翻 `LOCKED` 产品决策**：修改前先读 `docs/product-decisions.md`，禁止擅自违背已锁定的产品边界。

---

## 2. 合并/交付前强制核对清单（Pre-Merge Checklist）

- [ ] 已通读 `LESSONS.md` 且未触发任何活跃错题。
- [ ] 已逐条核对下方「Promoted Hard Rules」且全部满足。
- [ ] 满足 `docs/verification-gate.md` 的全部验收门槛（Red check、全量测试、真实引擎实测）。
- [ ] Commit / 交付说明包含完整的 `Verification` 与 `Not run` 声明（无遗漏、无粉饰）。
- [ ] 无敏感 Token 泄露、无误杀外部进程风险、无写爆内盘风险。

---

## 3. Promoted Hard Rules (From LESSONS.md)

> **说明**：以下规则均来自 `LESSONS.md` 中累计出现 3 个不同日期（`Seen 3×`）的高频踩坑记录。**违反任一条直接阻断合并。**

*(当前暂无从 `LESSONS.md` 晋升的硬性规则。)*
