<p align="left">
  <img src="assets/icon.svg" width="56" height="56" alt="Tarmac Icon">
</p>

# Tarmac

**Apple Silicon macOS 本地多模态 AI 统一内存跑道、OpenAI 兼容网关与 MCP 控制面（v0.7.7）**

[中文说明](#中文说明) · [English](#english) · [Agent Skill (`SKILL.md`)](SKILL.md) · [Releases](https://github.com/gkgy/tarmac/releases/latest) · [License (`MITNC-1.0`)](LICENSE)

---

## 给 AI Agent 的一句话安装与接入指令 / One-Line Prompt for Any Coding Agent

直接复制下面任意一段发给你的 Coding Agent（适用于 Codex / Cursor / Antigravity / Pi / OpenCode / Orca 等支持 Shell 与 MCP 的客户端），它就能自动读取本仓库指南完成下载、校验、安装、扫描与接入：

**中文版：**

```text
请读取 https://github.com/gkgy/tarmac 的 README.md 与 SKILL.md，帮我在这台 Apple Silicon Mac 上下载并校验最新 Release（v0.7.7）的 Tarmac-v0.7.7-Installer.dmg，安装到 /Applications/Tarmac.app 并启动 127.0.0.1:19000 网关；然后运行 tarmac status --json 与 tarmac scan --json 扫描本机已有模型，先用 tarmac onboard --dry-run --json 给我看预览清单，待我确认后再收录并把 ~/.local/bin/tarmac mcp 与 Skill 接入当前客户端。
```

**English:**

```text
Read README.md and SKILL.md from https://github.com/gkgy/tarmac, download and verify Tarmac-v0.7.7-Installer.dmg against SHA256SUMS.txt on this Apple Silicon Mac, install /Applications/Tarmac.app and start the local 127.0.0.1:19000 gateway, then run `tarmac status --json`, `tarmac scan --json`, and `tarmac onboard --dry-run --json` for my confirmation before onboarding local models and wiring `~/.local/bin/tarmac mcp` plus the Tarmac Skill into this client.
```

---

<a id="中文说明"></a>

## 中文说明

### Tarmac 解决什么问题

在同一台 Apple Silicon Mac（尤其是 32 GB / 64 GB / 128 GB 统一内存机型）上同时折腾 Ollama、LM Studio、llama.cpp、oMLX、Splash、Strata、ComfyUI、Whisper、TTS、OCR 与视频模型时，最常见的痛点不是「跑不动」，而是：

1. **多引擎各占内存互不相让**：聊天大模型未释放，切到生图或视频模型直接触发内存压力飙升或 OOM。
2. **端口、别名和客户端配置碎片化**：每个客户端各填一套地址与模型名，上下文窗口和 `reasoning` 标记经常配错或漂移。
3. **重型权重与缓存挤爆内盘**：未隔离缓存与产物时，macOS 内置 SSD 很快告急。

Tarmac 在本机 `127.0.0.1:19000` 提供一层统一的调度与控制面：

- **统一内存跑道与租约调度**：按内核内存压力（`sysctl kern.memorystatus_vm_pressure_level`）、物理 wired 内存与软/硬预算红线管理 `micro` / `warm` / `exclusive` 三级驻留；支持空闲回收（Idle TTL）、前台优先与后台自动让路、一键「清空跑道」。
- **多模态一等接入**：通过 OpenAI 兼容接口（`/v1/chat/completions`、`/v1/images/generations`、`/v1/audio/transcriptions`、`/v1/audio/speech`）与原生端点（`/v1/videos/generations`、`/v1/ocr`、`/v1/systemone`、`/api/prefill`）统一承接文本/VLM、生图、语音、视频、OCR 与本地决策核；内置虚拟自动路由（`engine: auto_route`）与工具调用防死循环断路器。
- **外接 SSD 守卫**：通过 `VolumeGuard` 校验真实挂载卷，将模型缓存与输出隔离至外接盘，防止误写内盘 `/`。
- **六源扫描与 Agent 控制面**：零侵入发现本机 Ollama、LM Studio、Hugging Face / MLX、GGUF、Splash、Strata 六类来源，原生提供 18 个 stdio MCP 工具、可导出 `SKILL.md` 及「对外模型名总控台」（统一品牌头标、18 字窄框胶囊与一键回滚）。
- **纯本地、无损渐进收编**：不绑定云端账号，不擅自修改现有 `LaunchAgents` 或移动用户已有权重。

### 实机界面预览（v0.7.6）

**1. 完整控制台 · 统一内存跑道与多模态机库**

![Tarmac v0.7.6 Runway Console](docs/assets/01-runway-console.png)

**2. 收录与 Agent（MCP & Skill）· 对外模型名总控台**

![Tarmac v0.7.6 MCP and Naming Console](docs/assets/02-mcp-naming-console.png)

### 适用环境

- **硬件**：Apple Silicon Mac（M1 / M2 / M3 / M4 / M5 系列）
- **系统**：macOS 14（Sonoma）及以上
- **运行时**：离线 DMG 安装包已内置 Python 3.12 与网关依赖，用户无需手动配 Python；具体模型推理仍由本机已安装的引擎执行。

### 完整安装与接入步骤（可直接交由人或 Agent 逐条执行）

#### 1. 下载 DMG、核对校验并启动网关

可从 [GitHub Releases 最新版](https://github.com/gkgy/tarmac/releases/latest) 手动下载，或直接执行以下命令安装 `v0.7.7`：

```sh
# 下载离线安装包与 SHA-256 校验文件
curl -fL -o /tmp/Tarmac-v0.7.7-Installer.dmg \
  https://github.com/gkgy/tarmac/releases/download/v0.7.7/Tarmac-v0.7.7-Installer.dmg
curl -fL -o /tmp/SHA256SUMS.txt \
  https://github.com/gkgy/tarmac/releases/download/v0.7.7/SHA256SUMS.txt

# 校验完整性
(cd /tmp && shasum -a 256 -c SHA256SUMS.txt)

# 挂载镜像、安装到 /Applications 并卸载镜像（也可双击 DMG 拖入 Applications）
hdiutil attach /tmp/Tarmac-v0.7.7-Installer.dmg -readonly -nobrowse -mountpoint /tmp/tarmac-dmg
cp -R /tmp/tarmac-dmg/Tarmac.app /Applications/
hdiutil detach /tmp/tarmac-dmg

# 安装用户级 CLI（~/.local/bin/{tarmac,tarmacd,tarmac-mcp}）并启动 127.0.0.1:19000 网关
/Applications/Tarmac.app/Contents/Resources/bootstrap.sh install
~/.local/bin/tarmac --version
```

> 说明：离线镜像采用 ad-hoc 签名，未经 Apple 公证。双击 `/Applications/Tarmac.app` 后会在菜单栏驻留塔台图标并打开主窗口；终端里把 `~/.local/bin` 加入 `PATH` 后可随时运行 `tarmac open`、`tarmac stop`。首次访问外置 SSD 权重目录时，请在 macOS 弹窗中授予「可移动宗卷」权限。

#### 2. 检查网关状态与六源模型扫描

```sh
# 查看本机统一内存、软硬预算、外接盘与当前跑道租约
~/.local/bin/tarmac status --json

# 扫描本机六类来源（ollama / lmstudio / huggingface / gguf / splash / strata）
~/.local/bin/tarmac scan --json

# 按来源或附加目录缩小扫描范围（可选）
~/.local/bin/tarmac scan --source ollama --source gguf --extra-path /Volumes/AI-SSD/Models --json
```

#### 3. 预览并增量收录本地模型

```sh
# 第一步：只读预览将要收录的模型与推荐内存策略（不写盘、不加载权重）
~/.local/bin/tarmac onboard --dry-run --json

# 第二步：确认后增量合并写入 ~/.tarmac/models.yaml（默认 --mode merge，保留已有精调参数）
~/.local/bin/tarmac onboard --json

# 或只收录选定的模型 ID
~/.local/bin/tarmac onboard --id <MODEL_ID> --json

# 查看当前目录与驻留状态
~/.local/bin/tarmac models --json
```

#### 4. 配置 MCP、导出 Skill 与同步客户端命名

```sh
# 启动 stdio MCP 服务（在客户端配置中使用绝对路径 ~/.local/bin/tarmac，参数 ["mcp"]；或使用 ~/.local/bin/tarmac-mcp）
~/.local/bin/tarmac mcp

# 导出最新 SKILL.md 到任意 Agent 技能目录
~/.local/bin/tarmac skill --export ~/.agents/skills/tarmac

# 预览各客户端接入配置（支持：pi / codex / opencode / cursor / claude / harness / generic）
~/.local/bin/tarmac connect codex --json
~/.local/bin/tarmac connect pi --json

# 确认后自动备份并写入客户端配置与 Skill（示例：codex / pi / cursor / opencode / harness）
~/.local/bin/tarmac connect codex --apply --yes --json

# 预览对外模型展示名（支持品牌风格 prefix_full / plane_icon / base_first / classic / status_tag 与长度 full / compact / ultra_short）
~/.local/bin/tarmac naming --badge-style plane_icon --verbosity ultra_short --json

# 确认后发布展示名并同步至已接入客户端（可随时 --rollback --apply 一键回滚）
~/.local/bin/tarmac naming --badge-style plane_icon --verbosity ultra_short --apply --sync --json
~/.local/bin/tarmac naming --rollback --apply --json
```

### 常用运维命令速查

```sh
# 调整单模型策略或主机内存预算
tarmac policy --model-id <MODEL_ID> --policy background --json
tarmac policy --soft-budget-gb 38 --hard-budget-gb 52 --json

# 卸载指定模型或一键清空跑道
tarmac evict --model <MODEL_ID> --json
tarmac evict --all --json

# 引擎健康诊断、配置一致性检查与版本升级预览
tarmac doctor --json
tarmac verify-config
tarmac upgrade

# 命令行直调或经网关调用模型 / 空闲 KV 预热
tarmac run <MODEL_ID> "你好，请介绍一下你的架构"
tarmac prefill --model <MODEL_ID> --text "System context to warm..."
```

OpenAI 兼容客户端直接指向 `http://127.0.0.1:19000/v1`（API Key 填任意本地占位值如 `tarmac-local`），控制台地址为 `http://127.0.0.1:19000/dashboard`，OpenAPI 文档位于 `http://127.0.0.1:19000/docs`。

### 从源码运行与构建离线 DMG

```sh
# 建议将 uv 缓存指向外置卷，避免占用内盘空间
export UV_CACHE_DIR=/Volumes/AI-SSD/Caches/uv
uv sync
uv run pytest -q
uv run tarmac up --mock   # 无真实权重时用 Mock 引擎预览控制台与调度逻辑

# 构建离线 Apple Silicon DMG（需 Xcode Command Line Tools）
TARMAC_BUILD_VOLUME=/Volumes/AI-SSD TARMAC_BUILD_PYTHON="$(uv run which python)" \
  scripts/build_dmg.sh /Volumes/AI-SSD/Outputs/tarmac/v0.7.7-dist
```

新机器首次使用默认读写 `~/.tarmac`（可通过 `TARMAC_CONFIG_DIR` 覆盖）；仓库内 `config/tarmac.yaml` 与 `config/models.yaml` 为脱敏后的开箱示例配置。

---

<a id="english"></a>

## English

### What Tarmac Does

Running multiple local AI stacks on a single Apple Silicon Mac (Ollama, LM Studio, llama.cpp, oMLX, Splash, Strata, ComfyUI, Whisper, Qwen3-TTS, GLM-OCR, and local video engines) usually fails at orchestration rather than raw compute: engines compete for unified memory, clients drift out of sync on context windows and model aliases, and caches silently fill the internal SSD.

**Tarmac** runs as a single local control plane and OpenAI-compatible gateway on `http://127.0.0.1:19000`:

- **Unified-Memory Runway & Lease Scheduler**: Admission uses macOS kernel VM pressure (`kern.memorystatus_vm_pressure_level`), wired memory, and soft/hard budgets across `micro`, `warm`, and `exclusive` tiers, with idle TTL eviction, foreground priority / background yielding, and one-click runway clearing.
- **First-Class Multimodal Gateway**: Serves text/VLM (`/v1/chat/completions` with streaming and tool pass-through), image (`/v1/images/generations`), ASR/TTS (`/v1/audio/*`), async video (`/v1/videos/generations`), OCR (`/v1/ocr`), cooperative System-One routing (`/v1/systemone`, `engine: auto_route`), prefix-only KV warming (`/api/prefill`), and a two-tier tool-loop guard.
- **External SSD Volume Guard**: Verifies real mounted external volumes before writing model caches or outputs so internal `/` is never filled by mistake.
- **Six-Source Discovery & Agent Control Plane**: Non-destructively scans Ollama, LM Studio, Hugging Face / MLX, GGUF, Splash, and Strata; exposes 18 stdio MCP tools (`tarmac mcp`), exportable `SKILL.md`, and a unified model naming console with atomic client sync and rollback.

### Requirements

- **Hardware**: Apple Silicon Mac (M1 / M2 / M3 / M4 / M5)
- **OS**: macOS 14 (Sonoma) or newer
- **Runtime**: The offline `.dmg` bundles Python 3.12 and gateway dependencies. Local inference engines remain managed or attached on your host.

### Quick Install & Agent Onboarding (Verified Against `src/tarmac/cli.py`)

```sh
# 1. Download v0.7.7 DMG & SHA256SUMS (or grab latest from https://github.com/gkgy/tarmac/releases/latest)
curl -fL -o /tmp/Tarmac-v0.7.7-Installer.dmg \
  https://github.com/gkgy/tarmac/releases/download/v0.7.7/Tarmac-v0.7.7-Installer.dmg
curl -fL -o /tmp/SHA256SUMS.txt \
  https://github.com/gkgy/tarmac/releases/download/v0.7.7/SHA256SUMS.txt
(cd /tmp && shasum -a 256 -c SHA256SUMS.txt)

# 2. Install /Applications/Tarmac.app, user CLI wrappers (~/.local/bin/tarmac*), and start 127.0.0.1:19000
hdiutil attach /tmp/Tarmac-v0.7.7-Installer.dmg -readonly -nobrowse -mountpoint /tmp/tarmac-dmg
cp -R /tmp/tarmac-dmg/Tarmac.app /Applications/
hdiutil detach /tmp/tarmac-dmg
/Applications/Tarmac.app/Contents/Resources/bootstrap.sh install

# 3. Inspect host memory/gateway status and scan 6 local model sources
~/.local/bin/tarmac status --json
~/.local/bin/tarmac scan --json

# 4. Preview first, then incrementally onboard discovered models
~/.local/bin/tarmac onboard --dry-run --json
~/.local/bin/tarmac onboard --json

# 5. Wire MCP, export SKILL.md, connect clients, and sync published model names
~/.local/bin/tarmac skill --export ~/.agents/skills/tarmac
~/.local/bin/tarmac connect codex --json
~/.local/bin/tarmac naming --badge-style plane_icon --verbosity ultra_short --apply --sync --json
```

- **OpenAI-compatible endpoint**: `http://127.0.0.1:19000/v1`
- **Web Runway Console**: `http://127.0.0.1:19000/dashboard`
- **Stdio MCP command**: `~/.local/bin/tarmac` with args `["mcp"]` (or `~/.local/bin/tarmac-mcp`)

### Build From Source

```sh
export UV_CACHE_DIR=/Volumes/AI-SSD/Caches/uv
uv sync
uv run pytest -q
uv run tarmac up --mock
```

---

## License & Acknowledgements

- **License**: [MIT + NO CLAUDE License (MITNC-1.0)](LICENSE) (`SPDX-License-Identifier: LicenseRef-MITNC-1.0`), Copyright (c) 2026 随性人啊 (gkgy).
  Independent third-party developers and organizations are free to use, modify, and distribute Tarmac under MIT-like terms, subject to the Section 2 exclusion regarding Anthropic, PBC and its Affiliates / automated training pipelines. See [LICENSE](LICENSE) for the full text.
- **Ecosystem**: Built to coordinate open local inference engines on Apple Silicon, including `llama.cpp`, `MLX` / `oMLX`, `Ollama`, `LM Studio`, `Splash`, `Strata`, `ComfyUI`, `faster-whisper`, `Qwen3-TTS`, and `GLM-OCR`.
