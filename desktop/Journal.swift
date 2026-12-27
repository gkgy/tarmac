import Foundation

struct ScheduleEvent: Identifiable {
    let id = UUID()
    let time, action, source, model, kind, target, targetModel, reason, previous: String
    static func sourceName(_ source: String) -> String {
        ["tarmac-console": "Tarmac 网页控制台", "unknown": "未标记来源的请求", "pi": "Pi", "pi-fast-jev": "Pi 上下文瘦身",
         "background-worker": "后台工作器",
         "orca-pi": "Orca / Pi", "deepseek-harness": "DeepSeek Harness", "tarmac-desktop": "Tarmac 桌面端",
         "background-text": "后台文本", "background-ocr": "后台 OCR",
         "job-queue": "作业队列", "tarmac-cli": "Tarmac CLI", "tarmac-mcp": "Tarmac MCP"][source] ?? source
    }
    var title: String {
        switch action {
        case "yield": return "后台让路给 " + Self.sourceName(target)
        case "admit": return ["text": "后台文本获准", "ocr": "后台 OCR 获准", "foreground": "前台获准"][kind] ?? "请求获准"
        case "release": return "交接模型权重"
        default: return "请求释放租约"
        }
    }
    var detail: String {
        switch action {
        case "yield": return "\(Self.sourceName(source)) · \(model) → \(targetModel) · \(reason == "enqueue" ? "前台作业入队" : reason == "admission" ? "前台申请运行" : reason)"
        case "release": return "\(previous) → \(model) · \(reason)"
        default: return "\(Self.sourceName(source)) · \(model)"
        }
    }
}

struct UnitHistory: Identifiable {
    let id, model, kind: String
    var waits = 0
    var reason = ""
    var waitingAt = ""
    var completedAt = ""
}
struct JournalSnapshot {
    var events = [ScheduleEvent]()
    var handoffs = [ScheduleEvent]()
    var units = [UnitHistory]()
    var warnings = [String]()
}

// The two producers own the durable logs. Retain only a display index in memory.
actor JournalReader {
    private struct Tail {
        var offset: UInt64
        var partial = Data()
    }
    private var tails: [String: Tail] = [:]
    private var events: [ScheduleEvent] = []
    private var handoffs: [ScheduleEvent] = []
    private var units: [String: UnitHistory] = [:]
    private let fm = FileManager.default
    private let gatewayLog: URL
    private let assetLog: URL?

    init() {
        let home = FileManager.default.homeDirectoryForCurrentUser
        func launchConfig(_ name: String) -> [String: Any] {
            let dir = home.appendingPathComponent("Library/LaunchAgents")
            guard let url = (try? FileManager.default.contentsOfDirectory(at: dir, includingPropertiesForKeys: nil))?.first(where: { $0.lastPathComponent.hasSuffix(name + ".plist") }) else { return [:] }
            guard let data = try? Data(contentsOf: url),
                  let obj = try? PropertyListSerialization.propertyList(from: data, format: nil) else { return [:] }
            return obj as? [String: Any] ?? [:]
        }
        let launch = launchConfig("tarmac-login")
        gatewayLog = (launch["StandardErrorPath"] as? String).map { URL(fileURLWithPath: $0) }
            ?? home.appendingPathComponent("Library/Logs/Tarmac/gateway.stderr.log")
        let worker = launchConfig("tarmac-worker")
        let dir = (worker["EnvironmentVariables"] as? [String: String])?["TARMAC_WORKER_LOG_DIR"]
            ?? ProcessInfo.processInfo.environment["TARMAC_WORKER_LOG_DIR"]
        assetLog = dir.map { URL(fileURLWithPath: $0).appendingPathComponent("worker.log") }
    }

    func snapshot() -> JournalSnapshot {
        var warnings: [String] = []
        do { try tail(gatewayLog, consume: scheduleLine) }
        catch { warnings.append("调度日志 · " + error.localizedDescription) }
        if let url = assetLog {
            do {
                for suffix in [".2", ".1", ""] {
                    let file = URL(fileURLWithPath: url.path + suffix)
                    if !suffix.isEmpty && !fm.fileExists(atPath: file.path) { continue }
                    try tail(file, consume: assetLine)
                }
            } catch { warnings.append("后台单元日志 · " + error.localizedDescription) }
        }
        return JournalSnapshot(events: Array(events.reversed()), handoffs: Array(handoffs.reversed()),
                               units: units.values.sorted { $0.waitingAt > $1.waitingAt }, warnings: warnings)
    }

    private func tail(_ url: URL, consume: (String) -> Void) throws {
        let attr = try fm.attributesOfItem(atPath: url.path)
        guard let inode = (attr[.systemFileNumber] as? NSNumber)?.uint64Value,
              let size = (attr[.size] as? NSNumber)?.uint64Value else { return }
        // Follow the inode across log rotation, including a renamed .1 or .2.
        let key = "\(url.deletingLastPathComponent().path)/\(inode)"
        var state = tails[key] ?? Tail(offset: size > 8_388_608 ? size - 8_388_608 : 0)
        if size < state.offset { state = Tail(offset: 0) }
        guard size > state.offset else { return }
        let handle = try FileHandle(forReadingFrom: url)
        defer { try? handle.close() }
        try handle.seek(toOffset: state.offset)
        while let data = try handle.read(upToCount: 131072), !data.isEmpty {
            state.offset += UInt64(data.count)
            state.partial.append(data)
            let parts = state.partial.split(separator: 10, omittingEmptySubsequences: false)
            for line in parts.dropLast() { consume(String(decoding: line, as: UTF8.self)) }
            state.partial = Data(parts.last ?? Data())
        }
        tails[key] = state
    }

    private func fields(_ text: Substring) -> [String: String] {
        var result: [String: String] = [:]
        for token in text.split(separator: " ") {
            let pair = token.split(separator: "=", maxSplits: 1)
            if pair.count == 2 { result[String(pair[0])] = String(pair[1]) }
        }
        return result
    }

    private func scheduleLine(_ line: String) {
        guard let marker = line.range(of: " priority "),
              let stamp = line[..<marker.lowerBound].split(separator: " ").last else { return }
        let rest = line[marker.upperBound...]
        let f = fields(rest)
        guard let action = rest.split(separator: " ").first,
              ["admit", "yield", "release", "lease_end"].contains(action), let model = f["model"] else { return }
        let event = ScheduleEvent(time: String(stamp), action: String(action), source: f["source"] ?? "unknown",
                                  model: model, kind: f["class"] ?? "", target: f["to_source"] ?? "",
                                  targetModel: f["to_model"] ?? "", reason: f["reason"] ?? "", previous: f["previous"] ?? "")
        events.append(event)
        if events.count > 600 { events.removeFirst() }
        if action == "yield" || action == "release" {
            handoffs.append(event)
            if handoffs.count > 200 { handoffs.removeFirst() }
        }
    }

    private func assetLine(_ line: String) {
        let waiting = line.contains("后台单元等待 unit=")
        guard waiting || line.contains("后台单元完成 unit=") else { return }
        let f = fields(line[...])
        guard let id = f["unit"], let model = f["model"], let kind = f["kind"] else { return }
        if !waiting && units[id] == nil { return }
        var entry = units[id] ?? UnitHistory(id: id, model: model, kind: kind)
        let time = String(line.prefix(23))
        if waiting {
            entry.waits += 1
            entry.waitingAt = time
            entry.reason = line.components(separatedBy: " reason=").last ?? ""
        } else { entry.completedAt = time }
        units[id] = entry
        if units.count > 300, let oldest = units.values.min(by: { $0.waitingAt < $1.waitingAt }) {
            units[oldest.id] = nil
        }
    }
}
