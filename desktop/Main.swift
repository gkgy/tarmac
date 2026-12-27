import AppKit
import SwiftUI

@main
@MainActor
final class DesktopApplication: NSObject, NSApplicationDelegate, NSPopoverDelegate {
    var window: NSWindow?
    let api = Gateway()
    private let popover = NSPopover()
    private var localEvents: Any?
    private var externalClicks: Any?
    private var activation: NSObjectProtocol?
    private var lastClosed = TimeInterval.zero
    private var statusItem: NSStatusItem?

    static func main() {
        let app = NSApplication.shared
        let delegate = DesktopApplication()
        app.delegate = delegate
        app.setActivationPolicy(.regular)
        withExtendedLifetime(delegate) { app.run() }
    }
    func applicationDidFinishLaunching(_ notification: Notification) {
        api.prepareGateway()
        let bar = NSMenu()
        let appItem = NSMenuItem()
        bar.addItem(appItem)
        let menu = NSMenu()
        menu.addItem(withTitle: "关于 Tarmac", action: #selector(NSApplication.orderFrontStandardAboutPanel(_:)), keyEquivalent: "")
        menu.addItem(.separator())
        menu.addItem(withTitle: "隐藏 Tarmac", action: #selector(NSApplication.hide(_:)), keyEquivalent: "h")
        menu.addItem(withTitle: "退出 Tarmac", action: #selector(NSApplication.terminate(_:)), keyEquivalent: "q")
        appItem.submenu = menu
        let edit = NSMenu(title: "编辑")
        for (label, selector, shortcut) in [("剪切", "cut:", "x"), ("复制", "copy:", "c"), ("粘贴", "paste:", "v"), ("全选", "selectAll:", "a")] {
            edit.addItem(withTitle: label, action: NSSelectorFromString(selector), keyEquivalent: shortcut)
        }
        let editItem = NSMenuItem(); editItem.submenu = edit; bar.addItem(editItem)
        let windowMenu = NSMenu(title: "窗口")
        windowMenu.addItem(withTitle: "关闭窗口", action: #selector(NSWindow.performClose(_:)), keyEquivalent: "w")
        let windowItem = NSMenuItem()
        windowItem.submenu = windowMenu
        bar.addItem(windowItem)
        NSApp.mainMenu = bar
        let w = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 1080, height: 720),
                         styleMask: [.titled, .closable, .miniaturizable, .resizable, .fullSizeContentView], backing: .buffered, defer: false)
        w.title = "Tarmac"
        w.isReleasedWhenClosed = false
        w.titleVisibility = .hidden
        w.titlebarAppearsTransparent = true
        w.appearance = NSAppearance(named: .darkAqua)
        w.isMovableByWindowBackground = true
        w.contentView = NSHostingView(rootView: DesktopView(api: api).ignoresSafeArea(.container, edges: .top))

        w.center()
        w.setFrameAutosaveName("Tarmac Desktop")
        window = w
        let item = NSStatusBar.system.statusItem(withLength: NSStatusItem.squareLength)
        statusItem = item
        item.button?.image = NSImage(systemSymbolName: "airplane", accessibilityDescription: "Tarmac 塔台")
        item.button?.target = self
        item.button?.action = #selector(toggleTower)
        item.button?.sendAction(on: [.leftMouseDown])
        popover.behavior = .transient
        popover.animates = false
        popover.delegate = self
        let panel = TowerPanel(api: api, navigate: { [weak self] in self?.navigate($0) })
        popover.contentViewController = NSHostingController(rootView: panel)
        popover.contentSize = NSSize(width: 344, height: 352)
        if ProcessInfo.processInfo.arguments.contains("--background-window") { w.orderBack(nil) }
        else { showWindow() }
    }
    @objc private func toggleTower() {
        guard let button = statusItem?.button else { return }
        if popover.isShown { dismissTower(); return }
        if ProcessInfo.processInfo.systemUptime - lastClosed < 0.16 { return }
        popover.show(relativeTo: button.bounds, of: button, preferredEdge: .minY)
        Task { await api.refresh(force: true) }
    }
    private func dismissTower() { popover.performClose(nil) }
    func popoverDidShow(_ notification: Notification) {
        popover.contentViewController?.view.window?.hasShadow = false
        let mouse: NSEvent.EventTypeMask = [.leftMouseDown, .rightMouseDown, .otherMouseDown]
        localEvents = NSEvent.addLocalMonitorForEvents(matching: mouse.union(.keyDown)) { [weak self] event in
            guard let self else { return event }
            if event.type == .keyDown {
                if event.keyCode == 53 { self.dismissTower(); return nil }
            } else if event.window !== self.popover.contentViewController?.view.window && event.window !== self.statusItem?.button?.window {
                self.dismissTower()
            }
            return event
        }
        externalClicks = NSEvent.addGlobalMonitorForEvents(matching: mouse.union(.keyDown)) { [weak self] event in
            if event.type != .keyDown || event.keyCode == 53 { self?.dismissTower() }
        }
        activation = NSWorkspace.shared.notificationCenter.addObserver(
            forName: NSWorkspace.didActivateApplicationNotification, object: nil, queue: .main
        ) { [weak self] note in
            if (note.userInfo?[NSWorkspace.applicationUserInfoKey] as? NSRunningApplication)?.processIdentifier != ProcessInfo.processInfo.processIdentifier {
                Task { @MainActor in self?.dismissTower() }
            }
        }
    }
    func popoverDidClose(_ notification: Notification) {
        lastClosed = ProcessInfo.processInfo.systemUptime
        if let localEvents { NSEvent.removeMonitor(localEvents) }
        if let externalClicks { NSEvent.removeMonitor(externalClicks) }
        if let activation { NSWorkspace.shared.notificationCenter.removeObserver(activation) }
        localEvents = nil
        externalClicks = nil
        activation = nil
    }
    func applicationDidResignActive(_ notification: Notification) { dismissTower() }
    private func navigate(_ page: Page) {
        dismissTower()
        api.page = page
        NSApp.activate(ignoringOtherApps: true)
        showWindow()
    }
    private func showWindow() {
        if window?.isMiniaturized == true { window?.deminiaturize(nil) }
        window?.makeKeyAndOrderFront(nil)
    }
    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        showWindow()
        return false
    }
    func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool { false }
}


struct TowerPanel: View {
    let navigate: (Page) -> Void
    @State private var confirming = false
    @State private var visible = false
    init(api: Gateway, navigate: @escaping (Page) -> Void) { self.api = api; self.navigate = navigate }
    private func action(_ title: String, _ icon: String, _ handler: @escaping () -> Void) -> some View {
        Button(action: handler) {
            Label(title, systemImage: icon).frame(maxWidth: .infinity, alignment: .leading)
                .padding(9).background(Apron.bay, in: RoundedRectangle(cornerRadius: 6))
        }.buttonStyle(.plain)
    }
    @ViewBuilder private func speedRow(_ label: String, _ detail: String, tone: Color) -> some View {
        HStack(spacing: 0) {
            Text(label + "　").foregroundStyle(Apron.muted).lineLimit(1).fixedSize(horizontal: true, vertical: false)
            Text(detail).foregroundStyle(tone).lineLimit(1).truncationMode(.tail)
        }.font(.caption.monospacedDigit())
    }
    @ViewBuilder private func speedSummary(_ board: FlightBoard, running: [FlightTask]) -> some View {
        if running.count > 1 {
            let rates = running.compactMap { task -> (Double, Bool)? in
                guard let tps = task.metrics?.tok_per_sec, tps > 0 else { return nil }
                return (tps, task.metrics?.estimated ?? true)
            }
            if !rates.isEmpty {
                let total = rates.reduce(0.0) { $0 + $1.0 }
                let est = rates.contains { $0.1 }
                speedRow("总吞吐", "\(formatTokRate(total, estimated: est))（\(running.count) 路生成）", tone: Apron.ready)
            } else {
                speedRow("总吞吐", "生成中（\(running.count) 路）", tone: Apron.amber)
            }
        } else if let task = running.first, let m = task.metrics {
            if m.phase == "prefill" {
                let wait = m.elapsed_ms.map { " · " + formatSeconds($0) } ?? ""
                speedRow("生成速度", "首字中" + wait, tone: Apron.amber)
            } else if m.streaming == true {
                let ttft = m.ttft_ms.map { " · 首字 " + formatSeconds($0) } ?? ""
                if let tps = m.tok_per_sec, tps > 0 {
                    speedRow("生成速度", formatTokRate(tps, estimated: m.estimated ?? true) + ttft, tone: Apron.ready)
                } else {
                    speedRow("生成速度", "生成中" + ttft, tone: Apron.ready)
                }
            } else {
                let elapsed = m.elapsed_ms.map { " · " + formatSeconds($0) } ?? ""
                speedRow("生成速度", "生成中" + elapsed, tone: Apron.amber)
            }
        } else if running.isEmpty, let last = board.last_generation, let tps = last.tok_per_sec, tps > 0 {
            let rate = formatTokRate(tps, estimated: last.estimated ?? false)
            let tokens = last.output_tokens.map { " · \($0) tok" } ?? ""
            let model = last.model_name.map { " · " + shortModelTitle($0) } ?? ""
            speedRow("最近速度", rate + tokens + model, tone: Apron.muted)
        }
    }
    @ObservedObject var api: Gateway
    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack {
                Label("Tarmac · 塔台 v" + (Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? ""), systemImage: "airplane")
                    .font(.headline)
                Spacer()
                Circle().fill(api.connected ? Apron.ready : Apron.warning).frame(width: 7, height: 7)
                Text(api.connected ? "网关在线" : "等待网关").font(.caption)
            }
            ScrollView { VStack(alignment: .leading, spacing: 8) {
            if let s = api.status {
                Text(String(format: "统一内存　%.1f / %.1f GiB", s.memory.used_gb, s.memory.total_gb))
                Text(String(format: "模型预留　%.1f / %.1f GiB 软预算", s.scheduler.allocated_gb, s.scheduler.soft_budget_gb))
                    .font(.caption)
                ForEach(s.scheduler.loaded_slots) { Text("驻留　" + $0.model.name).font(.callout) }
                if s.scheduler.loaded_slots.isEmpty { Text("当前无驻留模型").font(.caption) }
            }
            if let board = api.flights {
                let runningLLM = board.active.filter { $0.state == "running" && $0.isLLM }
                let multiLLM = runningLLM.count > 1
                if board.active.isEmpty { Text("当前无活动任务").font(.callout) }
                ForEach(board.active.prefix(4)) { task in
                    let suffix = (multiLLM ? task.liveSpeedLabel : nil) ?? task.status
                    Text(task.client + " · " + task.operation + " · " + suffix).font(.callout.monospacedDigit())
                }
                speedSummary(board, running: runningLLM)
            }
            }.frame(maxWidth: .infinity, alignment: .leading) }
            Divider()
            Grid(horizontalSpacing: 8, verticalSpacing: 8) {
                GridRow {
                    action("打开主控制台", "airplane.departure") { navigate(.console) }
                    action("查看当前任务", "list.bullet.rectangle") { navigate(.current) }
                }
                GridRow {
                    action(confirming ? "确认清空" : "清空跑道", "parkingsign.circle") {
                        if confirming { Task { await api.clearRunway() } }
                        confirming.toggle()
                    }.disabled(!api.connected)
                    action("刷新状态", "arrow.clockwise") { Task { await api.refresh(force: true); await api.refreshFlights() } }
                }
            }
            if confirming { Button("取消清空") { confirming = false } }
            if !api.actionMessage.isEmpty { Text(api.actionMessage).font(.caption).lineLimit(2) }
            Divider()
            HStack {
                Button("退出 Tarmac 桌面端") { NSApp.terminate(nil) }.buttonStyle(.plain)
                Spacer()
                Text("网关继续在后台运行").font(.caption).foregroundStyle(Apron.muted)
            }
        }.padding(16).frame(width: 344, height: 352)
            .background(Apron.panel).foregroundStyle(Apron.ink).preferredColorScheme(.dark)
            .onAppear { visible = true }
            .onDisappear { visible = false; confirming = false }
            .task(id: visible) {
                guard visible else { return }
                while !Task.isCancelled {
                    await api.refreshFlights()
                    if Task.isCancelled { break }
                    let activeLLM = api.flights?.active.contains {
                        ($0.state == "running" || $0.state == "waiting") && $0.isLLM
                    } ?? false
                    do { try await Task.sleep(for: activeLLM ? .seconds(1) : .seconds(3)) } catch { break }
                }
            }
    }
}
