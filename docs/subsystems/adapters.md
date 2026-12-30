# Subsystem: Multi-Modal Engine Adapters (文 / 图 / 音 / 视频)

## 1. 职责边界
- **负责什么**：通过统一的 `EngineAdapter` 抽象接口把本机异构推理引擎接入 `MemoryLeaseScheduler` 与 `Gateway`，屏蔽各引擎的启动方式、端口、协议差异和内存释放方式。
- **不负责什么**：不做跨模型的全局内存仲裁或预算计算；所有启停时机必须由 `MemoryLeaseScheduler` 统一调度。

## 2. 四大核心模态与本机引擎映射

| 模态 | Engine 名称 | 本机引擎/路径 | 驻留层级 | 内存释放方式 |
| --- | --- | --- | --- | --- |
| **文本 / VLM** | `llama_cpp` | `~/.local/lib/llama-current/llama-server`，首次升级前使用 `llama-b12631` | `warm` | 托管独立端口子进程 `SIGTERM -> wait -> SIGKILL` |
| **文本 / VLM** | `omlx` | `~/.omlx/bin/omlx` 或既有 `127.0.0.1:18765` | `warm` | `POST /v1/models/<id>/unload` 或停止托管子进程 |
| **文本 / VLM** | `strata` | `/Applications/Strata.app` 或配置的回环服务 | `warm` (20 GiB) | 停止托管进程，移除临时配置 |
| **文本 / VLM** | `splash` | 既有 `127.0.0.1:8000` 或独立托管 Splash | `exclusive` (33 GiB) | 释放附接的逻辑租约，托管时停止自己的进程 |
| **生图** | `h3metal` | `~/.local/bin/h3metal` (`MiniMax-H3-Image`) | `exclusive` (28 GiB) | 托管 `h3metal serve` 或单次 CLI 子进程退出即释放 Metal 内存 |
| **生图 / 视频** | `comfyui` | `~/AI/ComfyUI` 及外盘模型目录 | `exclusive` (24 GiB) | 向托管实例请求 `/free` 并停止进程 |
| **语音 ASR** | `faster_whisper` | `/Volumes/AI-SSD/Models/Audio/faster-whisper-*` | `micro` (2.5 GiB) | 独立 worker 子进程退出释放 |
| **语音 TTS** | `qwen3_tts` | `/Volumes/AI-SSD/Models/Audio/Qwen3-TTS-VoiceDesign-4bit` (`mlx-audio`) | `warm` (3.5 GiB) | 独立 worker 子进程退出释放 |
| **语音 TTS** | `pokka_tts` | 外部 Python venv（`pokka-tts`，默认 `cpu` 后端，离线运行且 `TMPDIR`/`TMP`/`TEMP`/`TEMPDIR` 隔离至外盘 `tmp`） | `micro` (~0.7 GiB) | 独立 worker 子进程退出释放 |
| **视频 Video** | `h3capp` | `/Applications/H3cApp.app` (`http://127.0.0.1:8420`) | `exclusive` (30 GiB) | 经 Bearer Token 调用 `/api/generate` + 轮询 `/api/status` + 下载 `/api/result/video`；停止时按需优雅关闭（`osascript quit` 或取消任务释放 GPU） |
| **OCR** | `ocr` | `/Volumes/AI-SSD/Models/OCR/GLM-OCR` | `warm` (4.5 GiB) | 独立 Transformers / PyTorch worker 退出释放 |

## 3. 关键入口文件
- `src/tarmac/adapters/base.py` — `EngineAdapter` 抽象基类
- `src/tarmac/adapters/registry.py` — 插件注册表
- `src/tarmac/adapters/mock.py` — 测试用 MockAdapter
- 上表十个真实适配器由 `build_default_adapters(storage_cfg)` 注册。
- `invoke(..., progress=callback)` 接受异步回调，参数依次是 0–1 的完成比例和阶段说明。单次命令型引擎维持逻辑驻留，进程在每次推理结束后释放内存。
- `stream_invoke(model, request)` 以异步上下文管理器提供 SSE 字节流。llama.cpp、oMLX、Strata 和 Splash 复用 Chat 适配器，保留工具定义、采样参数和流式选项，并用引擎自己的模型别名发起请求。Mock 返回 OpenAI 格式的增量帧。网关发送响应头前会检查上游 HTTP 状态与 SSE 类型。工具调用增量、用量及结束帧的内容由上游引擎决定。
- HTTP 适配器通过 `active_http_port(model)` 报告槽位对应的托管或附接端口，调度器借此排除已经纳入管理的服务。
- llama.cpp 可在模型配置设置 `model_file`、`mmproj_file`、`draft_model_file` 和 `context_size`。支持按模型显式配置 `server_bin`（严格校验绝对路径、普通可执行文件且禁止参数注入，例如 `~/.local/lib/llama-nonuniform/llama-server`），优先级为 `server_bin` > `executable` > 默认 `llama-current` 链接；`extra_args` 拼接时阻止覆盖托管保留项（`--host`/`--port`/`-m`/`--model`/`-a`/`--alias`），避免与结构化参数重复注入 `--ctx-size`/`--n-gpu-layers`/`--parallel`/`-md`，并拒绝冲突的重复 `--fit`/`--spec-type`。oMLX 默认从模型父目录发现模型，独立状态保存在外置盘；显式配置回环 `base_url` 时可用 `alias` 选择服务中的模型。
- h3metal 将 PNG 写入 `images/`，Qwen3-TTS 将 PCM WAV 写入 `audio/`，H3cApp 将 MP4 下载至 `videos/`。目录均位于 `storage.outputs_root`。语音适配器可配置 `python_executable`。
- h3metal 在 `n > 1` 且未指定 `seed` 时生成一个种子并显式传给引擎。第 `index` 张图使用 `seed + index` 作为文件名后缀。
- Strata 默认从 `config_file` 读取现有 JSON，在外盘写临时副本与独立引擎日志。托管时禁用启动钩子和外部 MCP。设置 `base_url` 可复用已有回环服务，`model_name` 为后端模型 ID。
- Splash 默认附接现有服务。读取 `api_key_file` 的 `auth.api_key` 并以 Bearer 头认证，`remote_model` 必须出现在 `/v1/models` 中。独立托管需要 `managed: true` 和已由当前 Splash 版本准备的模型目录，可用 `prepared_model_path` 指向该目录。托管实例用外盘状态目录，默认 `--max-cache-disk 0` 保持零落盘；同时兼容 `python3 -m server.server` 与回退的 `splash serve` 启动路径，并在 `engine_config` 中支持校验并透传 Splash 1.8.0+ 参数：`max_cache_disk`（`"0"`/`"auto"`/大小字符串/字节整数）、`max_cache_disk_writes`（`"0"`/正字节大小字符串或正整数，拒绝 `"auto"`/`"off"`/`"0G"`，需搭配非 `"0"` 的 `max_cache_disk`）、`persistent_cache`（布尔，需搭配非 `"0"` 的 `max_cache_disk`，默认落盘到 `storage.outputs_root/splash-prefix-cache/<model.id>`）、`cache_dir`（需搭配 `persistent_cache: true`，限定在外盘存储根内、阻断符号链接循环与非目录祖先并自动建目录）、`cache_history_spacing`（4K–1M tokens，需搭配非 `"0"` 的 `max_cache_disk`）、`kv_format`（`int8`/`bf16`/`nvfp4`）、`ple_memory`、`ple_file_cache`（布尔或 `on`/`off`）、`expert_memory`、`sparse_kv_memory` 以及防注入、防冲突、防 `argparse` 前缀缩写绕过、缺值校验与布尔开关校验后的 `extra_args`（禁止覆盖 `--host`/`--port`/`--api-key`/`--binary`/`--max-cache-disk`/`--max-cache-disk-writes`/`--persistent-cache`/`--cache-dir`/`--cache-history-spacing` 等托管保留项及其缩写与已配置结构化项，已知布尔开关如 `--strict-thinking` 及其缩写不允许附带值）。
- Splash SSD 盘缓存防磨损保护：新收录（onboard）的 Splash 模型默认显式写入 `max_cache_disk: "0"`（保持向后兼容，不覆盖既有配置）；当模型未配置或设为 `max_cache_disk: "0"` 时仅输出 `--max-cache-disk 0` 且不输出 `--max-cache-disk-writes`；当 `max_cache_disk` 非 `"0"` 且未显式配置 `max_cache_disk_writes` 时，底层自动追加 `--max-cache-disk-writes 50G` 作为日写入上限（可显式配置如 `"80G"` 或 `"0"` 覆盖）。托管拉起 Splash 子进程时，通过 `OutputDirectory("tmp")` 与 `OutputDirectory("splash-state")` 隔离 `TMPDIR`/`TMP`/`TEMP`/`TEMPDIR` 与 `HOME` 至外置存储，同时支持在 `engine_config` 中通过 `tmp_dir`（`temp_dir`）与 `home_dir`（`state_dir`）自定义绝对隔离目录。
- 启动失败日志脱敏与 `head 1KB + tail 1KB` 回传（v1.0.2）：所有托管启动失败与命令执行失败 `stderr` 均先经 `SanitizeStartupLog` 确定性遮罩 `Authorization` 头、`Bearer`、常见 API Key/Token 前缀、敏感 CLI 参数、键值密文与本机用户/外置卷绝对路径，再经 `FormatStartupLog` 按 UTF-8 安全边界保留完整 ≤2048B 日志或 `head 1KB + truncation marker + tail 1KB`；`SplashAdapter` 已安全启用 `IncludeStartupLog`。`tarmac doctor` 同时提供跨引擎（`Splash`、`oMLX`、`Sushi`、`MTPLX`）非致命 SSD 盘缓存磨损风险检查（`ssd_cache_checks`）。
- ComfyUI 接受 API 格式的 `workflow` 对象或 `workflow_path`，可用 `overrides` 覆盖指定节点的输入。输出路径需指向 `storage.outputs_root/comfyui` 下已落盘的文件。托管实例显式使用独立的内存数据库，工作流文件、媒体和临时文件使用外盘目录。API 节点停用，可信自定义节点可在 `whitelist_custom_nodes` 指定文件夹名。
- GLM-OCR 复用 ComfyUI 的本地 Python 环境，使用 `python_executable` 可指定另一个提供 Transformers、PyTorch 和 Pillow 的环境。默认优先 MPS，`device: cpu` 可指定 CPU。默认提示词为 `Text Recognition:`，支持传入表格或公式识别提示。

## 4. 不变量与常见陷阱（Invariants）
1. **回环 HTTP 禁用代理**：所有对 `127.0.0.1` 引擎的 `httpx` 请求必须传 `trust_env=False`。
2. **H3cApp Token 安全**：每次调用时从 `~/Library/Application Support/H3cApp/api-token` 读取并仅放入 HTTP `Authorization: Bearer` 请求头，禁止出现在日志、命令行参数或 URL 中。
3. **端口不冲突**：`tarmac` 托管拉起的子进程使用独立端口段（如 `19100–19199`），严禁抢占用户存量服务的端口（`8000`、`8080`、`18083–18086`、`18765`、`18766`）；复用既有常驻应用（如 `H3cApp :8420`）时必须先检测冲突与活跃状态。
4. **外盘缓存隔离**：所有拉起的子进程必须使用 `VolumeGuard.build_subprocess_env()` 注入环境变量。
5. **H3cApp 共享生成器**：生成时使用应用当前选择的模型和项目，检测到现有工作时返回冲突。API 只公开一个全局任务与结果，运行 Tarmac 视频任务期间应由单一调用方操作该应用。适配器收到自己的生成确认后才有权请求取消。退出应用需要 Tarmac 启动它，或模型配置显式设置 `quit_on_unload: true`。

## 5. 3 分钟接入新引擎脚手架

```sh
export UV_CACHE_DIR=/Volumes/AI-SSD/Caches/uv
uv run tarmac scaffold adapter demo_embed --modality embedding
uv run tarmac scaffold adapter demo_embed --modality embedding --write
```

预览会显示生成文件的完整内容，以及 `config/models.yaml` 和 `build_default_adapters` 的注册片段。
`--write` 只写适配器和匹配的测试，`--write --force` 可覆盖这两个目标文件。
把注册片段贴入对应位置，填入模型目录、内存估算与本地服务地址，再把示例的 `/health` 和
`/invoke` 换成目标引擎的接口。

模板通过 `ManagedHttpAdapter` 复用 SSD 环境校验和自有进程回收，默认附接本机回环服务。
所有 HTTP 调用禁用环境代理。改为托管启动时，用 `start_managed` 启动新进程，显式隔离外盘输出、临时文件、用户状态和数据库。
生成的测试验证模型加载、健康检查、调用和逻辑卸载。

## 6. 引擎诊断与升级

`tarmac doctor` 读取版本、模型目录、SSD 和缓存隔离、内存层级预算与旧 LaunchAgent 配置。
用 `--json` 获取结构化结果。默认使用本机数据，`--check-remote` 才会查询 GitHub 和 PyPI。
目录体积按已分配磁盘块估算。旧版本或原始 checkpoint 仍可能被外部服务、回滚或重新转换依赖。

`tarmac upgrade [ENGINE]` 显示计划。显式应用使用 `tarmac upgrade ENGINE --apply`，交互确认或用 `--yes`。
可应用的策略包括托管 current 链接的原子替换、官方 ComfyUI 分支的快进、独立语音 venv 的直接依赖更新。
ComfyUI 快进前检查本地文件冲突。语音更新保留依赖栈，并检查包版本、导入和依赖兼容性。
通过正在运行的网关升级时，先等待受影响的 Tarmac 槽位排空，升级期间拒绝新租约。
应用会检查 SSD，验证变更结果，验证失败时尝试回滚，结果记入任务数据库同目录下的 `upgrade-history.json`。
H3cApp、Strata 和无法确认归属的安装使用手动升级流程。

- `llama_cpp` 检查官方 GitHub Releases 的 macOS arm64 发行包。稳定条目没有二进制资产时查最近的带构建号发行版。正式应用时通过官方资源 API 直连分段下载到外接 SSD，核对大小与 SHA-256，在安装目录下暂存并检查 `llama-server --version`。保留旧版本目录，原子切换 `llama-current`。切换后检查失败时恢复原链接，首次升级失败则移除本次创建的链接，重新使用原二进制。
- `splash` 使用已安装的 `~/.local/share/splash-qwen/splash-update.py`。仅当官方稳定安装包和本地 `splash-current` 可验证时可应用。升级复用原脚本的安装包校验、空闲检查与回滚。原来启动的服务只通过其已注册的任务重启，原来停止的服务保持停止。Tarmac 验证 current 链接、版本和启动文件。
- `h3metal` 只为外接 SSD venv 中由包索引安装且可确认 PyPI 版本的分发提供 Python 自动升级。本机的 0.6.4 来自本地 wheel，由原安装流程维护。

## 7. 专项验证命令
- 单元测试：`UV_CACHE_DIR=/Volumes/AI-SSD/Caches/uv uv run pytest -v tests/test_adapters*.py`
- 诊断、升级、脚手架：`UV_CACHE_DIR=/Volumes/AI-SSD/Caches/uv uv run pytest -v tests/test_upgrades.py tests/test_scaffold.py`
- 真机实测：每个真实 Adapter 必须至少跑通 1 次真实模型推理并验证输出文件非空可读。

## 8. 托管进程的归属与端口

直接调用与守护进程共用每用户的 `~/Library/Application Support/Tarmac/runtime`。测试用 `TARMAC_RUNTIME_DIR` 隔离。启动 HTTP 服务时持有对应端口的文件锁，直至监听就绪或启动失败。推理进程在独立会话中运行，环境变量 `TARMAC_MANAGED_BY_PID` 和 `TARMAC_SLOT_MODEL` 标明启动方与模型。

`managed-slots.json` 在文件锁下原子更新，记录 PID、PGID、启动时间、完整命令的 SHA-256、启动方及模型。停止时先向该进程组发送 TERM，五秒后向仍存活的组发送 KILL。新网关只清理启动方已退出、且组长 PID、启动时间、命令摘要和 PGID 均匹配的旧记录。

本机聊天服务的旧模型 ID 可通过目录中的 `client_aliases` 在 Chat Completions 入口复用同一租约。外部附接（`managed: false`）Splash 的思考模式别名会原样透传到已登记的后端；托管（`managed: true`）Splash 统一映射为后端加载的 `server.alias`（`remote_model`），避免后端返回 HTTP 404。Strata 可按模型配置使用本机 PolyStrata 的控制程序。独立 Splash 槽位使用已准备好的本地模型及其上下文和内存参数。

托管 oMLX 在外盘独立状态目录中按模型写入目录指定的上下文窗口。引擎在生成前使用模型分词器校验提示词。聊天接口将已识别的超窗错误转换为 HTTP 400，并仅从上游消息提取 token 数和窗口上限。

## 0.7.0 本地收录与 Agent

0.7.0 发现本地权重时按 GGUF 分片编号、完整缓存及实际字节统计。Ollama 使用定向 keep_alive=0，LM Studio 使用定向 lms unload。托管 Splash 使用独立回环端口和空闲时限，协同附接仅结束 Tarmac 的逻辑槽位。显式清空可对身份已核验的 Splash 请求软释放。Strata 优先使用本机已安装的配置。

## 远程局域网 `llama_cpp` 与按需 WoL / 启停

`llama_cpp` 适配器支持通过 `engine_config.base_url` 挂载局域网远程 `llama-server`（配合 `tier: cooperative` 与 `est_ram_gb: 0` 实现零本机显存占用且与本机 `exclusive`/`warm` 槽位互不驱逐）：

- **安全边界（防 SSRF）**：`base_url` 经 `LANOrLoopbackOrigin` 严格校验，仅允许 `http://`/`https://` 下的回环地址、RFC1918 私网（`10/8`、`172.16/12`、`192.168/16`）、`169.254/16` 与 `*.local`，拒绝公网 IP/域名、userinfo、路径、查询串、片段与非法端口；远程主机 `ActiveHTTPPort` 返回 `nil` 以免误作本机端口探测。
- **配置字段**：`base_url`、`alias`、`startup_timeout`（默认 `120`s）、`wol_mac`（`XX:XX:XX:XX:XX:XX` 或 `XX-XX-XX-XX-XX-XX`）、`wol_broadcast`（默认 `255.255.255.255:9`，仅限广播或 RFC1918 IPv4）、`wol_timeout_sec`（默认 `45`s，上限 `180`s）、`wol_probe_port`（默认 `22`）、`ssh_host`（严格限制安全字符集 `[A-Za-z0-9][A-Za-z0-9._-]*`）、结构化 `remote_start`（`executable`、`args`、`workdir`、`log_file`、`pid_file`、`os`、`env`）与 `remote_stop_on_idle`（配置 `ssh_host` + `remote_start` 时默认 `true`）。
- **生命周期与防注入**：按模型 ID 维护单飞锁；在线时零开销直连，离线时先发 102 字节 WoL 魔术包唤醒并探测 TCP，再通过固定安全参数的 `ssh` 执行无注入远程启动（Windows 侧使用 UTF-16LE Base64 的 PowerShell `-EncodedCommand` + Base64 JSON 传参，POSIX 侧严格单引号转义）。闲置超过 `idle_ttl_sec` 或执行 `tarmac evict --model <id>` 时优雅停机并校验进程名；远端已休眠时 `Stop` 幂等返回，下次请求经 `Health()` 失活检测自动重新唤醒拉起。
