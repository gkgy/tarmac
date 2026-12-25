import Foundation

struct ModelInfo: Decodable, Identifiable {
    let id, name, modality, engine, tier: String
    let est_ram_gb: Double
}
struct Catalog: Decodable { let data: [ModelInfo] }
struct Slot: Decodable, Identifiable {
    let model: ModelInfo
    let state: String
    let active_requests: Int
    let background_owned: Bool?
    var id: String { model.id }
}
struct Service: Decodable, Identifiable {
    let port: Int
    let name: String
    let category: String?
    let pid: Int?
    var id: Int { port }
}
struct Status: Decodable {
    let external_services: [Service]?
    struct Memory: Decodable { let used_gb, total_gb: Double; let pressure_level: String }
    struct Volume: Decodable { let healthy: Bool; let free_gb: Double }
    struct Scheduler: Decodable { let loaded_slots: [Slot]; let allocated_gb, soft_budget_gb: Double }
    struct Background: Decodable { let state: String; let grace_sec: Double? }
    let memory: Memory
    let volume: Volume
    let scheduler: Scheduler
    let queued_jobs_count: Int
    let background: Background?
}
struct Job: Decodable, Identifiable {
    struct Output: Decodable {
        struct Choice: Decodable {
            struct Message: Decodable { let content: String? }
            let message: Message?
        }
        let choices: [Choice]?
        let text: String?
    }
    let id, model_id, status, updated_at: String
    struct Caller: Decodable { let source: String? }
    let activity: Caller?
    let phase, error: String?
    let priority: Int
    let result: Output?
}
struct Incident: Decodable, Identifiable {
    let id: Int
    let occurred, model, phase, reason: String
    let upstream_status: Int?
}
struct Action: Decodable, Identifiable {
    let id: Int
    let occurred, model, action: String
    let previous_model: String?
}
struct Incidents: Decodable { let recent: [Incident]; let actions: [Action]; let bursts: [[Incident]]? }

struct GatewayError: LocalizedError {
    let message: String
    var errorDescription: String? { message }
}

@MainActor final class Gateway: ObservableObject {
    @Published var page: Page = .console
    @Published var consoleControl: (String, UUID)?
    let base = URL(string: Bundle.main.object(forInfoDictionaryKey: "TarmacGatewayURL") as? String ?? "http://127.0.0.1:19000")!
    private let session: URLSession
    @Published var status: Status?
    @Published var catalog: [ModelInfo] = []
    @Published var flights: FlightBoard?
    @Published var jobs: [Job] = []
    @Published var incidents: Incidents?
    @Published var journal = JournalSnapshot()
    @Published var failures: [String: String] = [:]
    @Published var preparing = false
    @Published var startupMessage = ""
    func prepareGateway() {
        guard !preparing, let script = Bundle.main.url(forResource: "bootstrap", withExtension: "sh") else { return }
        preparing = true
        startupMessage = "正在准备本机网关与 CLI…"
        let process = Process()
        process.executableURL = URL(fileURLWithPath: "/bin/sh")
        process.arguments = [script.path, "install"]
        let output = Pipe()
        process.standardError = output
        process.terminationHandler = { process in
            let message = String(decoding: output.fileHandleForReading.readDataToEndOfFile(), as: UTF8.self)
            Task { @MainActor in
                self.preparing = false
                self.startupMessage = process.terminationStatus == 0 ? "" : "网关启动失败 · " + String(message.suffix(400))
                await self.refresh(force: true)
            }
        }
        do { try process.run() } catch { preparing = false; startupMessage = error.localizedDescription }
    }

    @Published var connected = false
    @Published var lastUpdate: Date?
    @Published var probeModel = ""
    @Published var busy = false
    @Published var actionMessage = ""
    private let reader = JournalReader()
    private var firstCatalog = true
    private var refreshing = false
    private var lastHistory = Date.distantPast

    init() {
        let config = URLSessionConfiguration.ephemeral
        config.connectionProxyDictionary = [:]
        config.requestCachePolicy = .reloadIgnoringLocalCacheData
        session = URLSession(configuration: config)
    }

    func request(_ path: String, body: [String: Any]? = nil) async throws -> Data {
        let url = URL(string: path, relativeTo: base)!.absoluteURL
        var req = URLRequest(url: url)
        req.timeoutInterval = body == nil ? 8 : 180
        if let body {
            req.httpMethod = "POST"
            req.setValue("tarmac-desktop", forHTTPHeaderField: "X-Tarmac-Source")
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
            req.httpBody = try JSONSerialization.data(withJSONObject: body)
        }
        let (data, response) = try await session.data(for: req)
        guard let http = response as? HTTPURLResponse else { throw GatewayError(message: "网关未返回 HTTP 响应") }
        guard (200..<300).contains(http.statusCode) else {
            let obj = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any]
            let detail = obj?["detail"] as? String ?? (obj?["error"] as? [String: Any])?["message"] as? String
            throw GatewayError(message: "HTTP \(http.statusCode) · \(detail ?? path)")
        }
        return data
    }

    private func isCancelled(_ error: Error) -> Bool {
        if Task.isCancelled || error is CancellationError { return true }
        if (error as? URLError)?.code == .cancelled { return true }
        let ns = error as NSError
        return ns.domain == NSURLErrorDomain && ns.code == NSURLErrorCancelled
    }

    private func read<T: Decodable>(_ path: String, _ type: T.Type, label: String) async -> T? {
        do {
            let data = try await request(path)
            let value = try JSONDecoder().decode(type, from: data)
            failures[label] = nil
            return value
        } catch {
            if !isCancelled(error) { failures[label] = error.localizedDescription }
            return nil
        }
    }

    func refreshFlights() async {
        do {
            let data = try await request("/api/activity")
            let value = try JSONDecoder().decode(FlightBoard.self, from: data)
            failures["当前任务"] = nil
            flights = value
        } catch {
            if isCancelled(error) { return }
            failures["当前任务"] = error.localizedDescription
            flights = nil
        }
    }

    func refresh(force: Bool = false) async {
        guard !refreshing else { return }
        refreshing = true
        defer { refreshing = false }
        let full = force || Date().timeIntervalSince(lastHistory) >= 12
        var query = URLComponents()
        query.path = "/api/status"
        // The gateway opts into the device GPU probe when ocr_model is present.
        query.queryItems = [URLQueryItem(name: "ocr_model", value: probeModel.isEmpty ? "1" : probeModel)]
        if !probeModel.isEmpty { query.queryItems?.append(URLQueryItem(name: "background_model", value: probeModel)) }
        if let result = await read(query.string!, Status.self, label: "运行状态") {
            status = result; connected = true; lastUpdate = Date()
        } else { connected = false }
        journal = await reader.snapshot()
        if full {
            lastHistory = Date()
            if let result = await read("/api/models", Catalog.self, label: "模型目录") { catalog = result.data
                if firstCatalog && catalog.isEmpty { page = .onboard }
                firstCatalog = false
            }
            if let result = await read("/api/jobs?limit=100", [Job].self, label: "作业队列") { jobs = result }
            if let result = await read("/api/incidents?limit=200", Incidents.self, label: "故障记录") { incidents = result }
        }
    }

    func clearRunway() async {
        do {
            _ = try await request("/api/onboard/clear", body: [:])
            actionMessage = "清空请求已完成"
            await refresh(force: true)
        } catch { actionMessage = error.localizedDescription }
    }

    func operate(_ model: ModelInfo, verb: String, prompt: String = "") async {
        guard !busy else { return }
        busy = true
        defer { busy = false }
        actionMessage = ""
        do {
            if verb == "submit" {
                let body: [String: Any] = ["model_id": model.id, "payload": [
                    "messages": [["role": "user", "content": prompt]],
                    "max_tokens": 512
                ] as [String: Any]]
                let result = try JSONDecoder().decode(Job.self, from: await request("/api/jobs", body: body))
                actionMessage = "已提交作业 \(result.id.prefix(8))，可在请求记录中查看结果。"
            } else {
                let url = base.appendingPathComponent("api/models").appendingPathComponent(model.id).appendingPathComponent(verb)
                _ = try await request(url.absoluteString, body: [:])
                actionMessage = "\(model.id) · \(verb == "load" ? "载入完成" : "卸载请求完成")"
            }
            await refresh(force: true)
        } catch { actionMessage = error.localizedDescription }
    }
}
