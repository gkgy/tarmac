# Orca 经 Tarmac 使用 Splash Q8 看图

适用环境为 Mac Studio、M5 Max、64 GiB 统一内存。Orca 使用 Pi，Tarmac 模型 ID 为 `splash-qwen3.8-27b-q8`，选择器显示为「Splash Qwen3.8 27B Q8 〔Tarmac〕」。

## 如何使用

在已读取最新模型目录的 Pi 对话中，选择上述模型，用附件或粘贴功能把图片和问题一起发送。用 `pi --list-models splash-qwen3.8-27b-q8` 检查本机注册信息，images 列应为 yes。已经打开的旧会话可能保留先前的能力声明；此时可新开聊天，选择同名模型并重新附图。

## 2026 年 11 月 30 日故障与验证

21:51 的原会话保存了用户贴入的图片。Tarmac 当时把 Splash Q8 登记为 llm，Pi 收到的模型输入类型只有 text；发给推理服务时，图片被替换为「(image omitted: model does not support images)」。本机 Q8 已有视觉投影文件 vision/mmproj.gguf。

通过 Tarmac 网关发送两张人工生成的三色块 PNG，Splash 按顺序正确回答蓝黄红、红绿蓝。随后将此模型登记为 vlm，更新 Tarmac 服务与 Pi 提供方目录。用全新 Pi RPC 会话以附件发送另一张图片，注册模型的 input 包含 text 和 image，实际回答「黄、蓝、红」，正常结束。

遇到相同提示时，分别核对引擎读取真实图片的能力、Pi 注册的输入类型、当前会话是否读取最新目录。只看到本地文件名无法证明图片像素已经传给推理引擎。

## 原聊天重发仍然失败

在已打开的旧会话中再次贴入 PNG 时，虽然目录已更新并支持图片，但负责生成回复的旧 Pi 进程若在变更前启动，会沿用旧的模型能力声明，导致图片被忽略。

确认原会话已空闲、原始记录已持久化后，仅重启其持有的旧 Pi 推理进程，在同一个会话中重新选用 VLM 模型并发送测试图片即可正常识别图像内容。单看模型选择器或 options 返回的 acceptsImages 只能验证目录声明，实际排障需确认运行中的推理进程已重载最新能力列表。

## 这台 Mac 的聊天模型图片实测

2026-11-30 22:04 至 22:13，Mac Studio M5 Max、64 GiB 统一内存。每条聊天线路单独经过 Tarmac，以相同提示、相同文件格式分别发送像素顺序不同的两张 PNG，预期为蓝黄红、红绿蓝。以下九条均两次答对。最后一列指本机这一套权重、配置和引擎。

| Tarmac 模型 ID | 推理引擎 | 实测与处理 |
| --- | --- | --- |
| splash-qwen3.8-27b-q8 | Splash | 两图通过。已补齐 Pi 的图片输入声明。 |
| qwen3.6-35b-mlx | oMLX | 两图通过。原来只登记文字，现已修正。用新 Pi 的附件再测第三张，回答「黄色，蓝色，红色」。 |
| qwen3.8-27b-mlx-4bit | oMLX | 两图通过。 |
| inkling-2-mini-gguf | llama.cpp | 两图通过。 |
| inkling-2-mini-strata | Strata | 两图通过。 |
| inkling-2-mini-sq-20-abliterated | Strata | 两图通过。 |
| Qwen3.8-27B-Uncensored-Q8_0 | llama.cpp | 128K 启动时 Metal 报内存不足；按 32K 启动后两图通过。 |
| SC117-Qwen3.8-Flash-Next-Q2_0 | Strata | 首次受内存准入保护拦截，调度成功后两图通过。 |
| qwen-flash-next-splash | Splash | 切换期间一次返回 409，稳定后两图通过。 |

另外四条当前注册为纯文字。向 AtomicChat AD-Q4_K（Strata）、Flash-Next Q2_0（PolyStrata）、Splash Qwen3.8 27B 4-bit 发送图片时，引擎返回 HTTP 400；Kimi Linear 48B Q4_K_M 的 llama.cpp 日志明确提示 image input is not supported。Splash 4-bit 与 oMLX 4-bit 的结果不同，选择模型时要看引擎。其余六项是独立的图像、音视频或 OCR 工作流，使用各自的 API。

## Orca 和其他 Agent 接入

在 Tarmac 的「模型设置推荐」查看各条聊天线路的输入类型、当前推荐窗口和回复预留。Agent 读取本机 `GET http://127.0.0.1:19000/api/model-recommendations`，用 `modality=vlm` 选择可接收图片的聊天模型，使用对应行的 `model` 发送到 `POST /v1/chat/completions`。在同一条 user 消息的 content 数组放入 text 和 image_url，后者的 url 使用含图片字节的 data URL。传一个本地文件名只会传递文字。Pi 读取 Tarmac 提供方的 input 字段；目录声明有变更时，已有 Pi 工作进程需要重新读取目录。验收分别记录网关、全新 Pi、原聊天的结果。
