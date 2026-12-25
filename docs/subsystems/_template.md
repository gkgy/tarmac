# Subsystem: <子系统名称>

> 将本文件复制为 `docs/subsystems/<subsystem>.md`，并在根目录 `AGENTS.md` 的路由表中登记。

## 1. 职责边界
- **负责什么**：<一句话说明核心职责>
- **不负责什么**：<明确边界，防止 AI 越界改错模块>

## 2. 关键入口文件
- `src/tarmac/<path>/...` — <作用>
- `tests/<path>/...` — <测试位置>

## 3. 不变量与常见陷阱（Invariants）
- <例如：状态转移只能单向从 A -> B -> C>
- <例如：持锁期间严禁发起不可中断的长耗时 IO>

## 4. 专项验证命令
- 单元测试：`UV_CACHE_DIR=/Volumes/AI-SSD/Caches/uv uv run pytest -v <test_file>`
- 真实环境集成验证：`<command>`
