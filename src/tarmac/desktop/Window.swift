import AppKit
import SwiftUI

enum Page: String, CaseIterable {
    case onboard = "收录与 Agent", console = "完整控制台", overview = "运行总览", models = "模型管理", schedule = "调度与恢复", jobs = "请求记录", incidents = "故障记录", current = "当前任务"
    var icon: String {
        switch self {
        case .onboard: "tray.and.arrow.down"
        case .overview: "chart.bar.xaxis"
        case .models: "shippingbox"
        case .schedule: "point.3.connected.trianglepath.dotted"
        case .current: "airplane.circle"
        case .jobs: "list.bullet.rectangle"
        case .incidents: "exclamationmark.triangle"
        case .console: "airplane.departure"
        }
    }
}

let reasons = [
    "idle": "空闲，可接后台任务", "inference": "前台请求运行或正在准入",
    "text": "后台文本运行中", "ocr": "后台 OCR 运行中", "queue": "前台队列有作业",
    "foreground_grace": "等待前台工具续答保护期结束", "foreground_resident": "等待前台模型释放",
    "transition": "模型切换或引擎维护", "gpu": "GPU 正忙", "memory": "内存压力过高",
    "foreground_arrival": "前台请求刚到达"
]
private func stateName(_ key: String) -> String {
    ["completed": "已完成", "failed": "失败", "running": "运行中", "queued": "排队中", "ready": "已就绪",
     "loading": "载入中", "draining": "正在排空", "unloading": "卸载中"][key] ?? key
}
private func gb(_ value: Double) -> String { String(format: "%.1f GiB", value) }
private let incidentReasons = [
    "AdapterOperationError": "引擎操作失败", "ContextLengthExceeded": "上下文超出上限",
    "MemoryBudgetError": "内存预算不足", "ModelBusyError": "模型忙碌",
    "UpstreamInsufficientMemory": "上游引擎内存不足"
]
private let phases = ["admission": "申请准入", "engine_log": "引擎日志", "inference": "推理",
                      "stream_open": "建立流式连接"]
private let recoveryActions = [
    "evict_for_memory_history": "依据内存记录释放模型", "release_idle_weights": "释放空闲权重",
    "recover_stale_orca_context_budget": "恢复 Orca 上下文预算", "readmit_after_507": "内存不足后重新准入"
]
private let beijingDate: DateFormatter = {
    let formatter = DateFormatter()
    formatter.locale = Locale(identifier: "en_US_POSIX")
    formatter.timeZone = TimeZone(identifier: "Asia/Shanghai")
    formatter.dateFormat = "yyyy-MM-dd HH:mm:ss"
    return formatter
}()

func localTime(_ stamp: String) -> String {
    let iso = ISO8601DateFormatter()
    iso.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
    if let date = iso.date(from: stamp) { return beijingDate.string(from: date) }
    iso.formatOptions = [.withInternetDateTime]
    if let date = iso.date(from: stamp) { return beijingDate.string(from: date) }
    // Asset Hub's Python logging.Formatter writes the host's local wall time.
    if let date = beijingDate.date(from: String(stamp.prefix(19))) { return beijingDate.string(from: date) }
    return "时间未知"
}

struct Record: View {
    let title, detail: String
    var trailing = ""
    var symbol = "circle.fill"
    var tone = Apron.muted
    var body: some View {
        HStack(alignment: .top, spacing: 10) {
            Image(systemName: symbol).font(.system(size: symbol == "circle.fill" ? 7 : 14, weight: .medium))
                .foregroundStyle(tone).frame(width: 20, height: 20)
            VStack(alignment: .leading, spacing: 5) {
                HStack(alignment: .firstTextBaseline) {
                    Text(title).font(.body.weight(.semibold))
                    Spacer(minLength: 6)
                    if !trailing.isEmpty { Text(trailing).font(.caption.monospacedDigit()).foregroundStyle(Apron.muted) }
                }
                if !detail.isEmpty { Text(detail).font(.callout).foregroundStyle(Apron.muted) }
            }
        }.frame(maxWidth: .infinity, alignment: .leading).padding(12).textSelection(.enabled)
            .background(Apron.panel, in: RoundedRectangle(cornerRadius: 7))
            .overlay(RoundedRectangle(cornerRadius: 7).strokeBorder(Apron.line))
    }
}
struct Panel<Content: View>: View {
    let title: String
    var icon: String
    var tier: String?
    @ViewBuilder var content: () -> Content
    init(_ title: String, icon: String = "antenna.radiowaves.left.and.right", tier: String? = nil,
         @ViewBuilder content: @escaping () -> Content) {
        self.title = title; self.icon = icon; self.tier = tier; self.content = content
    }
    var body: some View {
        VStack(alignment: .leading, spacing: 11) {
            HStack(spacing: 9) {
                if let tier { Aircraft(tier: tier).frame(width: 24, height: 24) }
                else { Image(systemName: icon).foregroundStyle(Apron.amber) }
                Text(title).font(.headline)
            }
            content()
        }.frame(maxWidth: .infinity, alignment: .leading).padding(14)
            .background(Apron.panel, in: RoundedRectangle(cornerRadius: 10))
            .overlay(RoundedRectangle(cornerRadius: 10).strokeBorder(Apron.line))
    }
}

struct DesktopView: View {
    @ObservedObject var api: Gateway
    private var page: Page { api.page }
    @State private var refreshToken = 0
    private let version = Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String
    @State private var search = ""
    @State private var prompt = ""
    @State private var compose: ModelInfo?
    @State private var confirmUnload: ModelInfo?
    @State private var requestTab = "调度流水"
    @State private var historyTab = "让路"
    @State private var selectedJob: Job?
    private var bg: String {
        guard api.connected, let state = api.status?.background?.state else { return "等待网关状态" }
        return reasons[state] ?? state
    }
    var body: some View {
        HStack(spacing: 0) {
            VStack(alignment: .leading, spacing: 6) {
                HStack {
                    Image(nsImage: NSApp.applicationIconImage).resizable().frame(width: 37, height: 37)
                    VStack(alignment: .leading, spacing: 2) {
                        Text("Tarmac").font(.title2.bold())
                        if let version { Text("v" + version).font(.system(size: 12, weight: .medium, design: .monospaced)).foregroundStyle(Apron.muted) }
                    }
                }.padding(.top, 23).padding(.bottom, 18)
                ForEach(Page.allCases, id: \.self) { p in
                    Button { api.page = p } label: {
                        HStack(spacing: 10) {
                            Image(systemName: p.icon).frame(width: 18)
                            Text(p.rawValue).fontWeight(page == p ? .semibold : .regular)
                        }.foregroundStyle(page == p ? Apron.amber : Apron.muted)
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .padding(.vertical, 8).padding(.horizontal, 10)
                            .background(page == p ? Apron.bay : .clear, in: RoundedRectangle(cornerRadius: 7))
                    }.buttonStyle(.plain).accessibilityLabel(p.rawValue)
                        .accessibilityAddTraits(page == p ? [.isSelected] : [])
                }
                Spacer()
                HStack { Circle().fill(api.connected ? Apron.ready : Apron.warning).frame(width: 8, height: 8)
                    Text(api.connected ? "网关在线" : "等待网关").fontWeight(.medium) }
                Text(api.base.absoluteString).font(.caption.monospaced()).foregroundStyle(Apron.muted).textSelection(.enabled)
            }.padding(16).frame(width: 182).background(Apron.panel)
            Divider()
            VStack(alignment: .leading, spacing: 0) {
                HStack {
                    Image(systemName: page.icon).foregroundStyle(Apron.amber).font(.system(size: 20, weight: .medium))
                    Text(page.rawValue).font(.system(size: 25, weight: .bold))
                    Spacer()
                    if page == .console {
                        Button("收录与 Agent") { api.page = .onboard }
                        Button("Splash 设置") { api.consoleControl = ("splash-toggle", UUID()) }
                        Button("使用指南") { api.consoleControl = ("guide-toggle", UUID()) }
                    }
                    if let last = api.lastUpdate { Text(beijingDate.string(from: last).suffix(8)).font(.caption).foregroundStyle(Apron.muted) }
                    Button { refreshToken += 1; Task { await api.refresh(force: true) } } label: { Label("刷新", systemImage: "arrow.clockwise") }
                        .keyboardShortcut("r")
                }.padding(.horizontal, 24).padding(.vertical, 16)
                Divider()
                if !api.failures.isEmpty {
                    Text(api.failures.keys.sorted().map { "\($0) · \(api.failures[$0] ?? "")" }.joined(separator: "\n"))
                        .foregroundStyle(Apron.warning).padding(.horizontal, 24).padding(.top, 8).textSelection(.enabled)
                }
                ZStack {
                    Console(url: api.base.appending(queryItems: [.init(name: "host", value: "desktop")]),
                            refreshToken: refreshToken, connected: api.connected, control: api.consoleControl)
                        .opacity(page == .console ? 1 : 0)
                        .allowsHitTesting(page == .console)
                        .accessibilityHidden(page != .console)
                    if page == .console, !api.connected, api.failures["运行状态"] != nil {
                        VStack { Text(api.startupMessage.isEmpty ? "等待本地网关" : api.startupMessage)
                            Button("启动网关并安装 CLI") { api.prepareGateway() }.disabled(api.preparing)
                        }
                            .frame(maxWidth: .infinity, maxHeight: .infinity).background(Apron.ground)
                    }
                    if page != .console {
                    ScrollView {
                        LazyVStack(alignment: .leading, spacing: 14) {
                            switch page {
                            case .onboard: Onboarding(api: api)
                            case .overview: overview
                            case .models: models
                            case .schedule: schedule
                            case .current: CurrentTasks(api: api)
                            case .jobs: requests
                            case .incidents: incidentHistory
                            case .console: EmptyView()
                            }
                        }.padding(20)
                    }.id(page).frame(maxWidth: .infinity, maxHeight: .infinity).background(Apron.ground)
                    }
                }
            }
        }.frame(minWidth: 850, minHeight: 560)
            .background(Apron.ground).foregroundStyle(Apron.ink).tint(Apron.amber)
            .preferredColorScheme(.dark)
            .environment(\.locale, Locale(identifier: "zh_CN"))
            .sheet(item: $compose) { model in
                VStack(alignment: .leading, spacing: 14) {
                    Text("提交文本作业").font(.title2.bold())
                    Text(model.name)
                    TextField("输入请求内容", text: $prompt, axis: .vertical).lineLimit(3...8)
                    HStack { Spacer(); Button("取消") { compose = nil }
                        Button("提交至网关") {
                            let text = prompt
                            compose = nil
                            Task { await api.operate(model, verb: "submit", prompt: text) }
                        }.disabled(prompt.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty).keyboardShortcut(.defaultAction)
                    }
                }.padding(24).frame(width: 480)
            }
            .sheet(item: $selectedJob) { job in
                VStack(alignment: .leading, spacing: 14) {
                    Text("作业详情").font(.title2.bold())
                    Text(job.id).font(.callout.monospaced())
                    Text("\(job.model_id) · \(stateName(job.status))")
                    ScrollView { Text(job.error ?? job.result?.choices?.first?.message?.content ?? job.result?.text
                                      ?? "网关未提供文本结果。").frame(maxWidth: .infinity, alignment: .leading) }
                    Button("关闭") { selectedJob = nil }.keyboardShortcut(.cancelAction)
                }.padding(24).frame(width: 560, height: 330).textSelection(.enabled)
            }
            .alert("卸载模型？", isPresented: Binding(get: { confirmUnload != nil }, set: { if !$0 { confirmUnload = nil } }),
                   presenting: confirmUnload) { m in
                Button("卸载", role: .destructive) { Task { await api.operate(m, verb: "unload") } }
                Button("取消", role: .cancel) {}
            } message: { m in Text("从内存中卸载 " + m.name + "。模型文件保留在原位置。") }
            .task {
                while !Task.isCancelled {
                    await api.refresh()
                    await api.refreshFlights()
                    do { try await Task.sleep(for: .seconds(3)) } catch { break }
                }
            }
    }

    @ViewBuilder private var overview: some View {
        if let status = api.status {
            Panel("统一内存", icon: "memorychip") {
                HStack(alignment: .firstTextBaseline) {
                    Text(gb(status.memory.used_gb)).font(.system(size: 27, weight: .semibold))
                    Text("/ " + gb(status.memory.total_gb)).foregroundStyle(Apron.muted)
                    Spacer()
                    Text("模型预留 " + gb(status.scheduler.allocated_gb))
                }
                ProgressView(value: status.memory.used_gb, total: status.memory.total_gb)
            }
            HStack(alignment: .top) {
                Panel("当前与刚结束的任务", icon: Page.current.icon) {
                    if let task = api.flights?.active.first ?? api.flights?.recent.first {
                        Text(task.operation + " · " + task.client).fontWeight(.semibold)
                        Text(task.model_name).font(.callout)
                    } else { Text("当前无任务").foregroundStyle(Apron.muted) }
                    Button("查看当前任务") { api.page = .current }
                }
                Panel("调度与恢复", icon: Page.schedule.icon) {
                    Text(bg).fontWeight(.semibold)
                    if let last = api.journal.handoffs.first { Text(last.title + " · " + localTime(last.time)).font(.callout) }
                    if let unit = api.journal.units.filter({ !$0.completedAt.isEmpty }).max(by: { $0.completedAt < $1.completedAt }) {
                        Text("最近恢复　" + localTime(unit.completedAt)).font(.callout)
                    }
                    Button("查看调度记录") { api.page = .schedule }
                }
            }
            Panel("协同服务与引擎", icon: "network") {
                ForEach(status.scheduler.loaded_slots) { slot in
                    Text(slot.model.name + " · " + stateName(slot.state)).foregroundStyle(Apron.ready)
                }
                ForEach(status.external_services ?? []) { service in
                    HStack {
                        Circle().fill(service.category == "cooperative" ? Apron.ready : Apron.warning).frame(width: 7, height: 7)
                        Text(service.name + "　:" + String(service.port))
                        Spacer()
                        Text(service.category == "cooperative" ? "协同在线" : "需核对 · PID " + (service.pid.map(String.init) ?? "未知"))
                            .foregroundStyle(Apron.muted)
                    }
                }
                Button("打开完整控制台") { api.page = .console }
            }
        }
    }

    @ViewBuilder private var models: some View {
        TextField("搜索模型名称、引擎或 ID", text: $search).textFieldStyle(.roundedBorder)
        if !api.actionMessage.isEmpty { Text(api.actionMessage).foregroundStyle(Apron.amber).textSelection(.enabled) }
        ForEach(api.catalog.filter { search.isEmpty || [$0.id, $0.name, $0.engine].joined().localizedCaseInsensitiveContains(search) }) { m in
            let slot = api.status?.scheduler.loaded_slots.first { $0.id == m.id }
            Panel(m.name, tier: m.tier) {
                HStack {
                    Text(m.id).font(.caption.monospaced()).foregroundStyle(Apron.muted).textSelection(.enabled)
                    Spacer()
                    Label(slot.map { $0.active_requests > 0 ? "运行中" : stateName($0.state) } ?? "停放机库",
                          systemImage: slot == nil ? "parkingsign" : "circle.fill")
                        .font(.caption).foregroundStyle(slot == nil ? Apron.muted : ((slot?.active_requests ?? 0) > 0 ? Apron.amber : Apron.ready))
                }
                HStack {
                    Text("\(m.engine)  ·  \(m.modality.uppercased())  ·  \(gb(m.est_ram_gb))").font(.callout)
                    Spacer()
                    if m.modality == "llm" || m.modality == "vlm" {
                        Button("文本作业") { prompt = ""; compose = m }.accessibilityLabel("文本作业 " + m.id)
                    }
                    if slot != nil {
                        Button("卸载") { confirmUnload = m }.disabled((slot?.active_requests ?? 0) > 0)
                    } else {
                        Button("载入") { Task { await api.operate(m, verb: "load") } }.accessibilityLabel("载入 " + m.id)
                    }
                }.disabled(api.busy || !api.connected)
            }
        }
    }

    private func eventRow(_ e: ScheduleEvent) -> some View {
        let symbol = ["yield": "arrow.turn.up.right", "admit": "airplane.departure",
                      "release": "arrow.left.arrow.right", "lease_end": "airplane.arrival"][e.action] ?? "circle.fill"
        return Record(title: e.title, detail: e.detail, trailing: localTime(e.time), symbol: symbol,
                      tone: e.action == "admit" ? Apron.ready : Apron.amber)
    }

    @ViewBuilder private var schedule: some View {
        Panel("后台准入", icon: "antenna.radiowaves.left.and.right") {
            Picker("准入探测", selection: $api.probeModel) {
                Text("网关整体状态").tag("")
                ForEach(api.catalog.filter { ["llm", "vlm"].contains($0.modality) }) { m in Text(m.name).tag(m.id) }
            }.onChange(of: api.probeModel) { _, _ in Task { await api.refresh(force: true) } }
            Label(bg, systemImage: "point.3.connected.trianglepath.dotted")
                .foregroundStyle(api.connected && api.status?.background?.state == "idle" ? Apron.ready : Apron.amber)
            if let grace = api.status?.background?.grace_sec {
                Text("交互、工具续答和队列作业优先。前台释放后保留 \(Int(grace)) 秒续答窗口。后台自动文本与 OCR 任务只在空闲时逐单元运行。")
                    .font(.callout)
            }
            DisclosureGroup("后台何时可以恢复") {
                Text("网关检查活动租约、排队作业、模型切换、内存压力和 GPU 占用。后台不能为自己腾退受保护的前台模型。后台调度客户端保留等待的单元，条件允许时重试。")
                    .font(.callout).foregroundStyle(Apron.muted)
            }
            if let s = api.status {
                ForEach(s.scheduler.loaded_slots.filter { $0.active_requests > 0 }) { slot in
                    Text("\(slot.model.name) · \(slot.active_requests) 个活动请求").font(.callout)
                }
            }
        }
        Picker("记录", selection: $historyTab) {
            ForEach(["让路", "恢复结果", "全部调度"], id: \.self) { Text($0) }
        }.pickerStyle(.segmented)
        ForEach(api.journal.warnings, id: \.self) { Text($0).foregroundStyle(Apron.warning) }
        if historyTab == "恢复结果" {
            Text("按后台工作器的同一单元 ID 核对等待和完成。").foregroundStyle(Apron.muted)
            if api.journal.units.isEmpty { Text("日志保留范围内没有等待过的后台单元。") }
            ForEach(api.journal.units) { unit in
                Record(title: "\(unit.completedAt.isEmpty ? "尚无完成记录" : "已恢复并完成") · \(unit.kind) · \(unit.id)",
                       detail: "\(unit.model) · 等待 \(unit.waits) 次 · \(unit.reason)\n最近等待  \(localTime(unit.waitingAt))" +
                        (unit.completedAt.isEmpty ? "" : "\n完成时间  \(localTime(unit.completedAt))"), symbol: unit.completedAt.isEmpty ? "pause.circle" : "checkmark.circle", tone: unit.completedAt.isEmpty ? Apron.amber : Apron.ready)
            }
        } else {
            let entries = historyTab == "让路" ? api.journal.handoffs : api.journal.events
            if entries.isEmpty { Text("日志保留范围内没有对应事件。") }
            ForEach(entries) { eventRow($0) }
        }
    }

    @ViewBuilder private var requests: some View {
        Picker("请求类型", selection: $requestTab) {
            Text("调度流水").tag("调度流水"); Text("持久作业").tag("持久作业")
        }.pickerStyle(.segmented)
        if requestTab == "调度流水" {
            Text("网关记录的请求来源、模型和租约起止。").foregroundStyle(Apron.muted)
            ForEach(api.journal.warnings.prefix(1), id: \.self) { Text($0).foregroundStyle(Apron.warning) }
            ForEach(api.journal.events) { eventRow($0) }
        } else {
            Text("队列按优先值降序领取，同分先取匹配模态，再按入队顺序。").foregroundStyle(Apron.muted)
            if api.jobs.isEmpty { Text("队列暂无作业。") }
            ForEach(api.jobs) { job in
                HStack {
                    Record(title: job.model_id, detail: "\(ScheduleEvent.sourceName(job.activity?.source ?? "unknown")) · \(job.id.prefix(8)) · 队列优先值 \(job.priority) · \(job.phase ?? "")",
                           trailing: stateName(job.status) + " · " + localTime(job.updated_at),
                           symbol: job.status == "completed" ? "checkmark.circle" : "clock",
                           tone: job.status == "completed" ? Apron.ready : Apron.amber)
                    Button("详情") { selectedJob = job }
                }
            }
        }
    }

    @ViewBuilder private var incidentHistory: some View {
        if let history = api.incidents {
            DisclosureGroup("网关恢复动作（\(history.actions.count)）") {
                ForEach(history.actions) { a in
                    Record(title: recoveryActions[a.action] ?? a.action,
                           detail: "\(a.previous_model.map { $0 + " → " } ?? "")\(a.model) · \(a.action)",
                           trailing: localTime(a.occurred), symbol: "arrow.counterclockwise", tone: Apron.ready)
                }
            }
            if history.recent.isEmpty { Text("网关没有故障记录。") }
            ForEach(history.bursts ?? history.recent.map { [$0] }, id: \.first?.id) { batch in
                if let latest = batch.first, let earliest = batch.last {
                    if batch.count == 1 { incidentRow(latest) }
                    else {
                        DisclosureGroup {
                            ForEach(batch) { incidentRow($0) }
                        } label: {
                            Record(title: (incidentReasons[latest.reason] ?? latest.reason) + "　×" + String(batch.count) + " 次",
                                   detail: latest.model + " · " + (phases[latest.phase] ?? latest.phase) +
                                    "\n" + localTime(earliest.occurred) + " → " + localTime(latest.occurred),
                                   trailing: latest.upstream_status.map { "HTTP " + String($0) } ?? latest.reason,
                                   symbol: "exclamationmark.triangle", tone: Apron.warning)
                        }
                    }
                }
            }
        }
    }

    private func incidentRow(_ i: Incident) -> some View {
        Record(title: "#\(i.id)  " + (incidentReasons[i.reason] ?? i.reason),
               detail: i.model + " · " + (phases[i.phase] ?? i.phase) + " · " + i.reason,
               trailing: localTime(i.occurred), symbol: "exclamationmark.triangle", tone: Apron.warning)
    }
}
