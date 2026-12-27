---
name: tarmac
description: 在 macOS 上通过本机 Tarmac 网关扫描、收录与调度本地模型。
---

# Tarmac 本地模型调度

先用 `tarmac status --json` 或 MCP 的 `tarmac_status` 查看统一内存、软硬上限、运行请求及协同服务。桌面端首次打开时会准备运行环境并启动网关。

| 操作 | MCP 工具 | CLI 示例 |
| --- | --- | --- |
| 发现本机六类来源 | `tarmac_scan_models` | `tarmac scan --json` |
| 预览增量收录 | `tarmac_onboard_models` | `tarmac onboard --dry-run --json` |
| 确认后收录 | `tarmac_onboard_models` | `tarmac onboard --json` |
| 查看目录及驻留 | `tarmac_list_models` | `tarmac models --json` |
| 设置优先级或预算 | `tarmac_set_model_policy` | `tarmac policy --model-id ID --policy background --json` |
| 清空跑道 | `tarmac_manage_runway` | `tarmac evict --all --json` |
| 接入客户端 | `tarmac_connect_agent` | `tarmac connect codex --json` |

在客户端的 stdio MCP 配置中使用可执行文件 `~/.local/bin/tarmac` 的绝对路径，参数为 `["mcp"]`。可通过 `tarmac skill --export 目录` 导出本技能。

扫描支持 ollama、lmstudio、huggingface、gguf、splash、strata。通过重复的 `--source`、`--extra-path` 或 MCP 的 `sources`、`extra_paths` 缩小范围。使用返回的 ID 选择模型。merge 保留精调参数，replace 会替换整个目录，应先预览并取得用户同意。轻量协同服务可设 pinned_coop，前台推理用 interactive，允许让路的任务用 background。over_budget 仅登记。手动会话的软释放需由用户明确发起。


通过 `tarmac naming --badge-style plane_icon --verbosity ultra_short --json` 预览外部名称。确认后加 `--apply --sync` 发布并刷新已接入的客户端。用 `tarmac naming --rollback --apply` 恢复上一版。MCP 对应 `tarmac_configure_naming`，默认只预览。
