# Verification Gate — 严苛自动化验收闸门（Goal 达成条件）

> 本文件定义了 Gemini（审查官）与 Codex（执行者）完成每次 Sprint / Bug 修复 / 合并的**最低不可妥协门槛**。
> 任何一项未满足，均**禁止宣布完成、禁止合并主分支或打 Tag**。

---

## 1. 防作弊回退测试（Red Check 强制令）

所有 Bug 修复类任务，必须遵循 **Red -> Green -> Full Suite** 铁律：

1. **先写复现测试**：修改业务代码前，先针对 Bug 写出最小自动化测试用例。
2. **证明 Red Check**：在**未修复的旧代码**上运行该测试，确认它**确实失败**且报错原因与原 Bug 一致，并记录失败摘要。
3. **修复并证明 Green Check**：修复后重新运行该测试确认通过。
4. **禁止只跑单测就交差**：必须执行 `AGENTS.md` 中的 `lint`、`typecheck` 与 `test_full`（完整测试套件），全绿才算通过。

---

## 2. 真机 / 真实本地引擎实测（禁止纯 Mock 蒙混过关）

凡涉及以下改动，**严禁只靠 Mock 单元测试宣布通过**：

- 接入或修改任何真实本地 AI 引擎适配器（`llama-server`、`oMLX`、`h3metal`、`faster-whisper`、`Qwen3-TTS`、`H3cApp`、`Strata`、`Splash`、`ComfyUI`、`OCR`）
- 修改 macOS 内存探针、外接 SSD 挂载守卫或跨模态切换逻辑
- 修改数据库 Schema、异步任务消费或 CLI 端到端链路

**硬性要求**：
- 必须在本机 Mac Studio 上使用**真实外置 SSD 模型权重 + 真实引擎接口**至少跑通 1 次端到端推理，记录命令、输出文件/结果摘要、耗时与前后内存/Swap 变化。
- 若某个引擎因客观原因未启动或暂未实测：**严禁假装通过**，必须将该检查项如实写入 `Not run`，并由人类 Owner 或后续实测补齐后才能视为完全闭环。

Sprint 4 的真机升级验收只执行诊断和 dry-run。链接切换、Git 快进和 venv 安装只能在 pytest 临时目录里验证应用与回滚。
Dashboard 需要用独立的回环守护进程验证 HTML、SSE 和引擎诊断，再用真实 stdio 客户端列出 12 个 MCP 工具并调用诊断。单独记录浏览器交互、远端查询与真实引擎推理的验收情况。
语言切换的浏览器验收覆盖实时状态、已加载的诊断、刷新后的语言偏好，以及切换前后诊断请求次数。

---

## 3. 诚实声明未测项（Commit / 交付报告规范）

每次提交 Commit 或 Sprint 交付报告**必须**包含 `Verification` 与 `Not run` 两节，严禁省略：

```text
<type>(<scope>): <concise summary>

<背景与改动说明>

Verification:
- Red check: <旧代码上运行复现测试的命令与报错摘要；纯新功能写 N/A>
- Full suite: `UV_CACHE_DIR=/Volumes/AI-SSD/Caches/uv uv run pytest -v` -> PASS (<通过数/总数>)
- Lint & Typecheck: `<lint / typecheck 命令>` -> PASS
- Live / Real-Engine E2E: <本机真实引擎实测命令、输出产物与耗时，或写见 Not run>

Not run:
- <明确列出所有未执行的检查项及原因；若全部已跑，必须显式写 "None — all required checks executed.">
```

> **红线**：如果缺少 `Not run`，或实际未测项隐瞒未写，`nightly-review` 会直接判定为 `weak-verification` 记入 `LESSONS.md`。

---

## 4. 合并与发版安全闸门

1. **禁止绕过校验**：严禁 `git push --force` 主分支或 `--no-verify` 跳过检查。
2. **高危改动暂停交人工审批**：涉及修改用户存量 `LaunchAgents`、移动/删除外接盘权重文件、破坏性 API/Schema 变更，必须先获得人类 Owner 明确确认。
