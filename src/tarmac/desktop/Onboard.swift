import SwiftUI

private struct Candidate: Decodable, Identifiable {
    let id, name, source, engine, allocation, policy: String
    let bytes: Int64
    let est_ram_gb: Double
    let over_budget: Bool
    let quantization: String?
    var label: String {
        if over_budget { return "超预算 · 仅登记" }
        if allocation == "pinned_coop" { return "协同常驻" }
        if allocation == "coop_active" { return "手动会话礼让" }
        return policy == "background" ? "后台让路" : "前台跑道"
    }
}
private struct MemoryBudget: Decodable { let total_system_gb, soft_budget_gb, hard_budget_gb: Double }
private struct ScanResult: Decodable { let candidates: [Candidate]; let memory: MemoryBudget }
private struct AgentClient: Decodable, Identifiable { let id: String; let detected: Bool }
private struct OnboardInfo: Decodable { let mcp_connections: Int; let branding_style: String; let previews: [String: String]; let tools: [String]; let clients: [AgentClient]; let memory: MemoryBudget }

struct Onboarding: View {
    @ObservedObject var api: Gateway
    @State private var scan: ScanResult?
    @State private var info: OnboardInfo?
    @State private var selected = Set<String>()
    @State private var target = "generic"
    @State private var note = ""
    @State private var busy = false
    @State private var agents = false
    @State private var style = "prefix_full"
    @State private var verbosity = "full"
    @State private var modelID = ""
    @State private var customAlias = ""
    @State private var preview = ""
    @State private var syncClients = ""
    @State private var overrides: [String: String] = [:]
    @State private var initialized = false
    @State private var snippet = ""
    private let sources = [("ollama", "Ollama"), ("lmstudio", "LM Studio"), ("huggingface", "Hugging Face / MLX"),
                           ("gguf", "本地与外置盘 GGUF"), ("splash", "Splash"), ("strata", "Strata")]
    private func perform(_ work: @escaping @MainActor () async throws -> Void) {
        busy = true; note = ""
        Task { @MainActor in
            defer { busy = false }
            do { try await work() } catch { note = error.localizedDescription }
        }
    }
    private func connect(_ apply: Bool) async throws {
        let data = try await api.request("/api/onboard/connect", body: ["target": target, "apply": apply])
        let object = try JSONSerialization.jsonObject(with: data) as? [String: Any]
        if let text = object?["snippet"] as? String { snippet = text }
        else if let value = object?["snippet"] {
            snippet = String(decoding: try JSONSerialization.data(withJSONObject: value, options: [.prettyPrinted, .sortedKeys]), as: UTF8.self)
        }
        if apply { note = "已配置 " + target + " 的 MCP 与 Skill" }
    }
    private struct Names: Decodable {
        let badge_style, verbosity: String
        let models, custom_aliases: [String: String]
        let clients: [String]
    }
    private func naming(_ apply: Bool, rollback: Bool = false) async throws {
        var body: [String: Any] = ["badge_style": style, "verbosity": verbosity,
                                   "sync": true, "dry_run": !apply, "rollback": rollback]
        if !modelID.isEmpty { body["model_id"] = modelID; body["custom_alias"] = customAlias }
        let value = try JSONDecoder().decode(Names.self, from: await api.request("/api/naming", body: body))
        guard !Task.isCancelled else { return }
        preview = value.models[modelID] ?? ""
        syncClients = value.clients.joined(separator: "、")
        if apply {
            style = value.badge_style; verbosity = value.verbosity; overrides = value.custom_aliases
            customAlias = overrides[modelID] ?? ""
            note = rollback ? "已恢复上次命名设置和客户端配置" : "展示名已发布 · " + syncClients
        }
    }
    private var namingControls: some View {
        VStack(alignment: .leading, spacing: 8) {
            Text("对外模型名总控台").font(.headline)
            Picker("品牌标识", selection: $style) {
                Text("前置塔台").tag("prefix_full"); Text("✈️ 极简").tag("plane_icon")
                Text("引擎尾标").tag("base_first"); Text("跑道状态").tag("status_tag"); Text("经典").tag("classic")
            }.pickerStyle(.segmented)
            Picker("名称长度", selection: $verbosity) {
                Text("完整名称").tag("full"); Text("智能缩字").tag("compact"); Text("超窄胶囊").tag("ultra_short")
            }.pickerStyle(.segmented)
            HStack {
                Picker("预览模型", selection: $modelID) {
                    ForEach(api.catalog) { Text($0.name).tag($0.id) }
                }
                TextField("自定义短名", text: $customAlias).frame(maxWidth: 140)
            }
            Text(preview).font(.callout)
            HStack {
                Text("18 字窄框").font(.caption)
                Text(preview).font(.system(size: 12, design: .monospaced))
                    .lineLimit(1).truncationMode(.tail).frame(width: 130, alignment: .leading)
                    .padding(5).background(Apron.ground, in: Capsule())
            }
            HStack {
                Button("应用并同步到已接入 Harness") { perform { try await naming(true) } }
                Button("回滚上次命名") { perform { try await naming(true, rollback: true) } }
                Text(syncClients).font(.caption).foregroundStyle(Apron.muted)
            }
        }.padding(12).background(Apron.bay, in: RoundedRectangle(cornerRadius: 8))
        .task(id: [style, verbosity, modelID, customAlias]) {
            guard initialized else { return }
            do { try await Task.sleep(for: .milliseconds(100)); try await naming(false) }
            catch { if !Task.isCancelled { note = error.localizedDescription } }
        }
        .onChange(of: modelID) { _, new in customAlias = overrides[new] ?? "" }
    }
    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            Picker("", selection: $agents) {
                Text("模型收录与分配").tag(false)
                Text("Agent 控制接入").tag(true)
            }.pickerStyle(.segmented).frame(maxWidth: 440)
            if agents {
                Text("Agent 控制接入（MCP & Skill）").font(.title2.bold())
                Text("stdio · 当前连接 " + String(info?.mcp_connections ?? 0) + "  /  tarmac mcp").font(.system(.callout, design: .monospaced))
                if let info {
                    Text(info.tools.joined(separator: "   ·   ")).font(.caption).foregroundStyle(Apron.muted)
                    namingControls
                    Picker("目标客户端", selection: $target) {
                        ForEach(info.clients) { c in Text(c.id + (c.detected ? "　已检测" : "")).tag(c.id) }
                    }.frame(maxWidth: 340)
                }
                HStack {
                    Button("一键配置 MCP & Skill") { perform { try await connect(true) } }
                    Button("复制配置") { NSPasteboard.general.clearContents(); NSPasteboard.general.setString(snippet, forType: .string) }
                        .disabled(snippet.isEmpty)
                    Button("复制 CLI 命令") { NSPasteboard.general.clearContents(); NSPasteboard.general.setString("tarmac connect \(target) --apply", forType: .string) }
                }
                Text(snippet).font(.system(.caption, design: .monospaced)).textSelection(.enabled)
                    .padding(12).frame(maxWidth: .infinity, alignment: .leading).background(Apron.bay)
            } else {
                Text("一键扫描收录本机模型").font(.title2.bold())
                if let memory = scan?.memory ?? info?.memory {
                    Text(String(format: "统一内存 %.0f GiB     软上限 %.1f GiB     硬上限 %.1f GiB", memory.total_system_gb, memory.soft_budget_gb, memory.hard_budget_gb))
                        .font(.system(.callout, design: .monospaced))
                }
                HStack {
                    Button("扫描本机模型") { perform {
                        let data = try await api.request("/api/onboard/scan", body: [:])
                        let result = try JSONDecoder().decode(ScanResult.self, from: data)
                        scan = result; selected = Set(result.candidates.map(\.id))
                        note = "发现 \(result.candidates.count) 个候选模型"
                    } }
                    Button("确认收录并统一分配（\(selected.count)）") { perform {
                        let data = try await api.request("/api/onboard/apply", body: ["ids": Array(selected), "mode": "merge"])
                        let obj = try JSONSerialization.jsonObject(with: data) as? [String: Any]
                        note = "已生效 · 目录共 \(obj?["count"] as? Int ?? 0) 个模型"
                        await api.refresh(force: true)
                    } }.disabled(selected.isEmpty)
                }
                ForEach(sources, id: \.0) { source in
                    let rows = scan?.candidates.filter { $0.source == source.0 } ?? []
                    DisclosureGroup {
                        ForEach(rows) { row in
                            Toggle(isOn: Binding(get: { selected.contains(row.id) }, set: { on in
                                if on { selected.insert(row.id) } else { selected.remove(row.id) }
                            })) {
                                VStack(alignment: .leading) {
                                    Text(row.name)
                                    Text(String(format: "%.2f GiB 文件 · %.2f GiB 预估 · %@ · %@ · %@", Double(row.bytes)/1073741824, row.est_ram_gb, row.engine, row.quantization ?? "精度未知", row.label)).font(.caption).foregroundStyle(Apron.muted)
                                }
                            }.toggleStyle(.checkbox).padding(.vertical, 3)
                        }
                    } label: { HStack { Text(source.1).bold(); Spacer(); Text(scan == nil ? "待扫描" : "\(rows.count) 个模型").foregroundStyle(Apron.muted) } }
                        .padding(11).background(Apron.bay, in: RoundedRectangle(cornerRadius: 8))
                }
            }
            if busy { ProgressView().controlSize(.small) }
            Text(note).font(.callout).foregroundStyle(Apron.amber)
        }.frame(maxWidth: .infinity, alignment: .leading).disabled(busy)
        .task(id: api.connected) {
            guard api.connected else { return }
            do {
                info = try JSONDecoder().decode(OnboardInfo.self, from: await api.request("/api/onboard/info"))
                let values = try JSONDecoder().decode(Names.self, from: await api.request("/api/naming"))
                style = values.badge_style; verbosity = values.verbosity; overrides = values.custom_aliases
                modelID = api.catalog.first?.id ?? values.models.keys.sorted().first ?? ""
                preview = values.models[modelID] ?? ""; customAlias = overrides[modelID] ?? ""
                syncClients = values.clients.joined(separator: "、"); initialized = true
                try await connect(false)
            } catch { note = error.localizedDescription }
        }.task(id: target) { do { try await connect(false) } catch { note = error.localizedDescription } }
    }
}

