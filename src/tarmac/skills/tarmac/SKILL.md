---
name: tarmac
description: 在 Apple Silicon macOS 上通过本机 Tarmac 网关（127.0.0.1:19000）安装、扫描、收录、调度本地多模态模型并接入 MCP/OpenAI 客户端。
---

# Tarmac 本地模型调度技能（v0.7.6）

## 0. 未安装时的自助安装流程

当本机尚未安装 `~/.local/bin/tarmac` 时，先取得用户确认，再按顺序执行：

```sh
# 1. 下载最新 v0.7.6 DMG 与校验文件（Release 页面：https://github.com/gkgy/tarmac/releases/latest）
curl -fL -o /tmp/Tarmac-v0.7.6-Installer.dmg \
  https://github.com/gkgy/tarmac/releases/download/v0.7.6/Tarmac-v0.7.6-Installer.dmg
curl -fL -o /tmp/SHA256SUMS.txt \
  https://github.com/gkgy/tarmac/releases/download/v0.7.6/SHA256SUMS.txt

# 2. 核对 SHA-256
(cd /tmp && shasum -a 256 -c SHA256SUMS.txt)

# 3. 挂载 DMG、复制 Tarmac.app 到 /Applications 并卸载镜像
hdiutil attach /tmp/Tarmac-v0.7.6-Installer.dmg -readonly -nobrowse -mountpoint /tmp/tarmac-dmg
cp -R /tmp/tarmac-dmg/Tarmac.app /Applications/
hdiutil detach /tmp/tarmac-dmg

# 4. 安装用户级 CLI（~/.local/bin/{tarmac,tarmacd,tarmac-mcp}）并启动 127.0.0.1:19000 网关
/Applications/Tarmac.app/Contents/Resources/bootstrap.sh install
~/.local/bin/tarmac --version
```

> 镜像采用 ad-hoc 签名（未经 Apple 公证）。首次双击 `/Applications/Tarmac.app` 若触发 Gatekeeper 提示，可在「系统设置 → 隐私与安全性」放行；外置 SSD 目录需在首次访问时授予「可移动宗卷」权限。

## 1. 标准运行与收录工作流

先用 `~/.local/bin/tarmac status --json` 或 MCP 的 `tarmac_status` 查看统一内存、软硬预算、外接盘状态、当前跑道租约及协同服务。

| 操作 | MCP 工具 | CLI 命令（均已对照 `cli.py` 核实） |
| --- | --- | --- |
| 检查网关与内存状态 | `tarmac_status` | `tarmac status --json` |
| 六源扫描本地模型 | `tarmac_scan_models` | `tarmac scan --json` |
| 只读预览增量收录 | `tarmac_onboard_models` | `tarmac onboard --dry-run --json` |
| 确认后增量收录 | `tarmac_onboard_models` | `tarmac onboard --json` |
| 查看模型目录及驻留 | `tarmac_list_models` | `tarmac models --json` |
| 调整模型策略或预算 | `tarmac_set_model_policy` | `tarmac policy --model-id ID --policy background --json` |
| 卸载单模型 / 清空跑道 | `tarmac_manage_runway` | `tarmac evict --model ID --json` / `tarmac evict --all --json` |
| 预览对外模型名 | `tarmac_configure_naming` | `tarmac naming --badge-style plane_icon --verbosity ultra_short --json` |
| 发布模型名并同步客户端 | `tarmac_configure_naming` | `tarmac naming --badge-style plane_icon --verbosity ultra_short --apply --sync --json` |
| 回滚上次命名同步 | `tarmac_configure_naming` | `tarmac naming --rollback --apply --json` |
| 预览 / 接入客户端配置 | `tarmac_connect_agent` | `tarmac connect codex --json` / `tarmac connect pi --apply --yes` |
| 导出本技能到指定目录 | — | `tarmac skill --export ~/.agents/skills/tarmac` |
| 引擎诊断与漂移检查 | `tarmac_doctor` | `tarmac doctor --json` / `tarmac verify-config --json` |
| 升级计划预览 | `tarmac_upgrade_plan` | `tarmac upgrade` |

## 2. MCP 与多模态工具

在 MCP 客户端的 stdio 配置中使用绝对路径（展开后的 `~/.local/bin/tarmac`）与参数 `["mcp"]`，或直接配置 `~/.local/bin/tarmac-mcp`。默认连接运行中的 `http://127.0.0.1:19000` 网关（可用 `TARMAC_BASE_URL` 覆盖）；加 `--direct` 可在进程内直连调度器。

除上述控制面工具外，`tarmac mcp` 还提供 7 个多模态与队列工具：`tarmac_chat`、`tarmac_generate_image`、`tarmac_transcribe`、`tarmac_speak`、`tarmac_generate_video`、`tarmac_ocr`、`tarmac_job_status`。

## 3. 安全与操作约定

- **六类扫描来源**：`ollama`、`lmstudio`、`huggingface`、`gguf`、`splash`、`strata`。可通过重复传 `--source` / `--extra-path`（或 MCP 的 `sources` / `extra_paths`）限定范围。
- **先预览再写入**：`tarmac onboard --dry-run --json`、`tarmac connect <target> --json`、`tarmac naming --json` 默认均只预览；写入模型目录、修改客户端配置或使用 `--mode replace` 替换整个目录前，必须先向用户展示预览并取得确认。
- **策略分级**：轻量常驻协同服务设为 `pinned_coop`，前台交互模型为 `interactive`，可自动让路的后台任务为 `background`；`over_budget` 仅登记不自动加载。
- **配置一致性**：修改模型台账或同步客户端后，可执行 `tarmac verify-config` 校验上下文窗口、输出上限与 `reasoning` 标记无漂移。
