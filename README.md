<p align="left">
  <img src="assets/icon.svg" width="56" height="56" alt="Tarmac Icon">
</p>

# Tarmac

**Apple Silicon macOS 本地多模态 AI 统一内存跑道、OpenAI 兼容网关与 MCP 控制面（v1.0.0 · Pure Go + Native Swift）**

[中文说明](#中文说明) · [English](#english) · [Agent Skill (`SKILL.md`)](SKILL.md) · [Parity Checklist](docs/v1-go-parity-checklist.md) · [Releases](https://github.com/gkgy/tarmac/releases/latest) · [License (`MITNC-1.0`)](LICENSE)

---

## v1.0.0 核心架构升级 / What's New in v1.0.0

- **纯 Go 单二进制后端（Zero Embedded Python）**：将 `v0.7.7` 的 Python 3.12 后端全量重写为 Apple Silicon `arm64` 静态/无外部运行库依赖的纯 Go 单二进制（`CGO_ENABLED=0`，内置纯 Go SQLite WAL 与 `//go:embed` WebUI），彻底移除安装包内原 2,400+ 个 Python 3.12 运行时文件。
- **保留原生 Swift 桌面壳**：`Tarmac.app` 保留原生 macOS SwiftUI 菜单栏塔台与主窗口，与 Go 网关无缝衔接。
- **100% 功能对齐**：完整保留全部 45+ HTTP/SSE 网关路由（含 `/v1/chat/completions` 零缓冲流式透传、`/v1/responses`、`/v1/systemone`、`/api/prefill`、可重试 HTTP 409 RFC 9110 `Retry-After`、AutoRouter、ToolLoopGuard、统一内存跑道、外接 SSD 守卫、六源发现、对外模型名总控台与多客户端同步/回滚）、全部 18 个 stdio MCP 工具及全部 24 条 CLI 子命令，无缝兼容既有 `~/.tarmac/tarmac.yaml` 与 `~/.tarmac/models.yaml`。

---

## 给 AI Agent 的一句话安装与接入指令 / One-Line Prompt for Any Coding Agent

**中文版：**

```text
请读取 https://github.com/gkgy/tarmac 的 README.md 与 SKILL.md，帮我在这台 Apple Silicon Mac 上下载并校验最新 Release（v1.0.0）的 Tarmac-v1.0.0-Installer.dmg，安装到 /Applications/Tarmac.app 并启动 127.0.0.1:19000 网关；然后运行 tarmac status --json 与 tarmac scan --json 扫描本机已有模型，先用 tarmac onboard --dry-run --json 给我看预览清单，待我确认后再收录并把 ~/.local/bin/tarmac mcp 与 Skill 接入当前客户端。
```

**English:**

```text
Read README.md and SKILL.md from https://github.com/gkgy/tarmac, download and verify Tarmac-v1.0.0-Installer.dmg against SHA256SUMS.txt on this Apple Silicon Mac, install /Applications/Tarmac.app and start the local 127.0.0.1:19000 gateway, then run `tarmac status --json`, `tarmac scan --json`, and `tarmac onboard --dry-run --json` for my confirmation before onboarding local models and wiring `~/.local/bin/tarmac mcp` plus the Tarmac Skill into this client.
```

---

<a id="中文说明"></a>

## 中文说明

### Tarmac 解决什么问题

在同一台 Apple Silicon Mac（32 GB / 64 GB / 128 GB 统一内存）上同时运行 Ollama、LM Studio、llama.cpp、oMLX、Splash、Strata、ComfyUI、Whisper、TTS、OCR 与视频模型时，Tarmac 在本机 `127.0.0.1:19000` 提供一层极速、低占用的统一调度与控制面：

- **统一内存跑道与租约调度**：依据内核内存压力（`sysctl kern.memorystatus_vm_pressure_level`）、wired 内存与软/硬预算红线管理 `micro` / `warm` / `exclusive` 三级驻留；支持空闲回收（Idle TTL）、前台优先抢占后台与预填、可重试 409 `Retry-After` 退避头及一键「清空跑道」。
- **多模态一等接入**：提供 OpenAI 兼容端点（`/v1/chat/completions`、`/v1/responses`、`/v1/images/generations`、`/v1/audio/transcriptions`、`/v1/audio/speech`）与原生端点（`/v1/videos/generations`、`/v1/ocr`、`/v1/systemone`、`/api/prefill`）；内置虚拟自动路由（`engine: auto_route`）与两级工具调用防死循环断路器。
- **外接 SSD 守卫**：通过 `VolumeGuard` 校验真实挂载卷，将缓存与媒体输出隔离至外接盘，防止误写内盘 `/`。
- **六源扫描与 Agent 控制面**：零侵入发现本机 Ollama、LM Studio、Hugging Face / MLX、GGUF、Splash、Strata 六类来源；原生提供 18 个 stdio MCP 工具、可导出 `SKILL.md` 与「对外模型名总控台」。

### 适用环境

- **硬件**：Apple Silicon Mac（M1 / M2 / M3 / M4 / M5 系列）
- **系统**：macOS 14（Sonoma）及以上
- **运行时**：离线 DMG 仅包含原生 Swift 桌面壳与单个纯 Go `arm64` 二进制，**零内嵌 Python 运行时**；外部引擎（llama.cpp、Splash、oMLX、Strata、ComfyUI、外部 Python 语音/OCR venv 等）由本机已有安装按需调起。

### 安装与快速上手

```sh
# 1. 下载 v1.0.0 离线安装包与校验文件
curl -fL -o /tmp/Tarmac-v1.0.0-Installer.dmg \
  https://github.com/gkgy/tarmac/releases/download/v1.0.0/Tarmac-v1.0.0-Installer.dmg
curl -fL -o /tmp/SHA256SUMS.txt \
  https://github.com/gkgy/tarmac/releases/download/v1.0.0/SHA256SUMS.txt
(cd /tmp && shasum -a 256 -c SHA256SUMS.txt)

# 2. 挂载并安装到 /Applications/Tarmac.app
hdiutil attach /tmp/Tarmac-v1.0.0-Installer.dmg -readonly -nobrowse -mountpoint /tmp/tarmac-dmg
cp -R /tmp/tarmac-dmg/Tarmac.app /Applications/
hdiutil detach /tmp/tarmac-dmg

# 3. 安装用户级 CLI（~/.local/bin/{tarmac,tarmacd,tarmac-mcp}）并启动 127.0.0.1:19000 网关
/Applications/Tarmac.app/Contents/Resources/bootstrap.sh install
~/.local/bin/tarmac --version   # 1.0.0

# 4. 检查状态、六源扫描、预览并收录模型
~/.local/bin/tarmac status --json
~/.local/bin/tarmac scan --json
~/.local/bin/tarmac onboard --dry-run --json
~/.local/bin/tarmac onboard --json

# 5. 接入 MCP、导出 Skill 与配置对外展示名
~/.local/bin/tarmac skill --export ~/.agents/skills/tarmac
~/.local/bin/tarmac connect codex --json
~/.local/bin/tarmac naming --badge-style plane_icon --verbosity ultra_short --apply --sync --json
```

### 从源码编译与构建离线 DMG

```sh
# 运行全量测试（含 -race 竞争检测）
go vet ./...
go test -race ./...

# 编译 Apple Silicon 纯 Go 单二进制
GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build \
  -trimpath -ldflags="-s -w" -o tarmac ./cmd/tarmac

# 用 Mock 引擎在本地预览控制台
./tarmac up --mock

# 构建离线 Apple Silicon DMG（需 Go 1.24+ 与 Xcode Command Line Tools）
scripts/build_dmg.sh /Volumes/AI-SSD/Outputs/tarmac/v1.0.0-dist
```

---

<a id="english"></a>

## English

### What Tarmac Does

**Tarmac v1.0.0** is a Pure Go (`arm64`) local multimodal AI control plane, unified-memory lease scheduler, and OpenAI-compatible gateway (`http://127.0.0.1:19000`) paired with a native macOS Swift desktop shell (`Tarmac.app`).

- **Zero Embedded Python Runtime**: Rewritten from Python 3.12 to a single self-contained `darwin/arm64` Go binary (`CGO_ENABLED=0`) with embedded Pure Go SQLite WAL and `//go:embed` Runway WebUI — dramatically smaller DMG, millisecond cold starts, and minimal idle RSS.
- **Unified-Memory Runway & Lease Scheduler**: Admission uses macOS kernel VM pressure (`kern.memorystatus_vm_pressure_level`), wired memory, and soft/hard budgets across `micro`, `warm`, and `exclusive` tiers, with idle TTL eviction, foreground preemption, RFC 9110 `Retry-After` on retryable HTTP 409, and one-click runway clearing.
- **First-Class Multimodal Gateway**: Serves `/v1/chat/completions` (zero-buffer SSE streaming & tool pass-through), `/v1/responses`, `/v1/images/generations`, `/v1/audio/*`, `/v1/videos/generations`, `/v1/ocr`, `/v1/systemone`, `/api/prefill`, `engine: auto_route`, and the two-tier tool-loop circuit breaker.
- **18 Stdio MCP Tools & Six-Source Discovery**: Non-destructively scans Ollama, LM Studio, Hugging Face / MLX, GGUF, Splash, and Strata; exposes 18 stdio MCP tools (`tarmac mcp`), exportable `SKILL.md`, and unified model naming sync with atomic rollback.

### Build From Source

```sh
go vet ./...
go test -race ./...
GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o tarmac ./cmd/tarmac
./tarmac up --mock
```

---

## License & Acknowledgements

- **License**: [MIT + NO CLAUDE License (MITNC-1.0)](LICENSE) (`SPDX-License-Identifier: LicenseRef-MITNC-1.0`), Copyright (c) 2026 随性人啊 (gkgy).
- **Ecosystem**: Built to coordinate open local inference engines on Apple Silicon, including `llama.cpp`, `MLX` / `oMLX`, `Ollama`, `LM Studio`, `Splash`, `Strata`, `ComfyUI`, `faster-whisper`, `Qwen3-TTS`, and `GLM-OCR`.
