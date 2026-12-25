import SwiftUI

struct TaskMetrics: Decodable {
    let phase: String?
    let streaming: Bool?
    let tok_per_sec: Double?
    let output_tokens: Int?
    let ttft_ms: Double?
    let elapsed_ms: Double?
    let duration_ms: Double?
    let estimated: Bool?
}

struct GenerationSummary: Decodable {
    let model_id: String?
    let model_name: String?
    let tok_per_sec: Double?
    let output_tokens: Int?
    let ttft_ms: Double?
    let duration_ms: Double?
    let estimated: Bool?
    let finished_at: String?
}

func formatTokRate(_ tps: Double, estimated: Bool) -> String {
    String(format: "%@%.1f tok/s", estimated ? "~" : "", tps)
}

func formatSeconds(_ ms: Double) -> String {
    String(format: "%.1fs", max(0, ms) / 1000.0)
}

func shortModelTitle(_ name: String) -> String {
    name.components(separatedBy: " · ").first ?? name
}

struct FlightTask: Decodable, Identifiable {
    let id, model_id, model_name, source, operation, title, session, workspace, state, started_at: String
    let priority: Int?
    let modality: String?
    let metrics: TaskMetrics?
    var client: String {
        ScheduleEvent.sourceName(source)
    }
    var status: String {
        ["queued": "排队中", "waiting": "等待准入", "running": "运行中", "ended": "已结束",
         "interrupted": "已中断", "failed": "失败"][state] ?? state
    }
    var isLLM: Bool {
        modality == "llm" || modality == "vlm"
    }
    var liveSpeedLabel: String? {
        guard state == "running", isLLM, let m = metrics else { return nil }
        if let tps = m.tok_per_sec, tps > 0 {
            return formatTokRate(tps, estimated: m.estimated ?? true)
        }
        if m.phase == "prefill" { return "首字中" }
        return nil
    }
}
struct FlightBoard: Decodable {
    let active, recent: [FlightTask]
    let idle: [String]
    let last_generation: GenerationSummary?
}

struct CurrentTasks: View {
    @ObservedObject var api: Gateway

    private func row(_ task: FlightTask) -> some View {
        let context = [
            task.workspace.isEmpty ? nil : "工作区  " + task.workspace,
            task.session.isEmpty ? nil : "会话 / 单元  " + task.session,
            task.priority.map { "队列优先值  " + String($0) }
        ].compactMap { $0 }
        return Record(title: task.operation + " · " + (task.title.isEmpty ? "标题未提供" : task.title),
                      detail: ([task.client + "　·　" + task.model_name] + context +
                               ["请求  " + String(task.id.prefix(12)) + "　·　" + localTime(task.started_at)]).joined(separator: "\n"),
                      trailing: task.status, symbol: task.state == "running" ? "airplane.departure" : "ticket",
                      tone: task.state == "running" ? Apron.ready : Apron.muted)
    }
    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            if let board = api.flights {
                Panel("正在执行  ·  " + String(board.active.filter { $0.state == "running" }.count), icon: "airplane.departure") {
                    let running = board.active.filter { $0.state == "running" }
                    if running.isEmpty { Text("当前没有模型正在执行任务。").foregroundStyle(Apron.muted) }
                    ForEach(running) { row($0) }
                }
                let waiting = board.active.filter { $0.state != "running" }
                if !waiting.isEmpty {
                    Panel("等待调度  ·  " + String(waiting.count), icon: "clock") { ForEach(waiting) { row($0) } }
                }
                if !board.idle.isEmpty {
                    Panel("驻留空闲", icon: "parkingsign.circle") {
                        ForEach(board.idle, id: \.self) { id in
                            Text(api.catalog.first { $0.id == id }?.name ?? id).font(.callout)
                        }
                    }
                }
                if !board.recent.isEmpty {
                    Panel("刚刚结束  ·  最近 90 秒", icon: "airplane.arrival") {
                        ForEach(board.recent) { row($0) }
                    }
                }
            } else {
                Text(api.failures["当前任务"] == nil ? "正在读取网关任务…" : "任务状态暂时无法读取。")
                    .foregroundStyle(Apron.muted)
            }
        }.task {
            while !Task.isCancelled {
                await api.refreshFlights()
                do { try await Task.sleep(for: .milliseconds(750)) } catch { break }
            }
        }
    }
}
