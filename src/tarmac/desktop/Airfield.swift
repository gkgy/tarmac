import AppKit
import SwiftUI
import WebKit

// These are the console's dark/light colors, resolved with the window appearance.
enum Apron {
    static func color(_ dark: Int, _ light: Int) -> Color {
        Color(nsColor: NSColor(name: nil) { appearance in
            let rgb = appearance.bestMatch(from: [.darkAqua, .aqua]) == .darkAqua ? dark : light
            return NSColor(srgbRed: CGFloat(rgb >> 16) / 255, green: CGFloat((rgb >> 8) & 255) / 255,
                           blue: CGFloat(rgb & 255) / 255, alpha: 1)
        })
    }
    static let ground = color(0x10151c, 0xedf1f4)
    static let panel = color(0x171f29, 0xffffff)
    static let bay = color(0x1b2936, 0xe4edf5)
    static let ink = color(0xeff3f7, 0x182634)
    static let muted = color(0xa6b5c4, 0x45576b)
    static let line = color(0x344253, 0xaab8c7)
    static let amber = color(0xffc46a, 0xa05508)
    static let ready = color(0x76d8b2, 0x11644e)
    static let warning = color(0xffb0a1, 0xad3d24)
}

struct Aircraft: View {
    let tier: String
    var body: some View {
        if let url = Bundle.main.url(forResource: tier, withExtension: "svg"),
           let icon = NSImage(contentsOf: url) {
            Image(nsImage: icon).renderingMode(.template).resizable().scaledToFit()
                .foregroundStyle(Apron.amber).rotationEffect(.degrees(24)).accessibilityHidden(true)
        }
    }
}

struct Console: NSViewRepresentable {
    let url: URL
    let refreshToken: Int
    let connected: Bool
    let control: (String, UUID)?

    final class Coordinator: NSObject, WKScriptMessageHandler, WKNavigationDelegate {
        var parent: Console
        var ready = false
        var lastControl: UUID?
        var loadFailed = false
        var lastAttempt = Date.distantPast
        var token: Int
        init(_ parent: Console) { self.parent = parent; token = parent.refreshToken }

        func load(_ view: WKWebView) {
            ready = false
            loadFailed = false
            lastAttempt = Date()
            view.load(URLRequest(url: parent.url, cachePolicy: .reloadIgnoringLocalCacheData))
        }
        func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError error: Error) {
            if (error as NSError).code != NSURLErrorCancelled { loadFailed = true }
        }
        func webViewWebContentProcessDidTerminate(_ webView: WKWebView) { load(webView) }
        func userContentController(_ controller: WKUserContentController, didReceive message: WKScriptMessage) {
            guard let view = message.webView, message.frameInfo.isMainFrame,
                  message.frameInfo.securityOrigin.host == parent.url.host else { return }
            switch message.body as? String {
            case "ready": ready = true; update(view)
            default: break
            }
        }
        func update(_ view: WKWebView) {
            if token != parent.refreshToken || (loadFailed && parent.connected && Date().timeIntervalSince(lastAttempt) > 3) {
                token = parent.refreshToken
                load(view)
            } else if ready, let (button, id) = parent.control, id != lastControl {
                lastControl = id
                view.callAsyncJavaScript("document.getElementById(id)?.click()", arguments: ["id": button],
                                         in: nil, in: .defaultClient, completionHandler: nil)
            }
        }
    }
    func makeCoordinator() -> Coordinator { Coordinator(self) }
    func makeNSView(context: Context) -> WKWebView {
        let config = WKWebViewConfiguration()
        let scripts = config.userContentController
        scripts.add(context.coordinator, contentWorld: .defaultClient, name: "airfield")
        if let path = Bundle.main.url(forResource: "Airfield", withExtension: "js"),
           let script = try? String(contentsOf: path, encoding: .utf8) {
            scripts.addUserScript(WKUserScript(source: script, injectionTime: .atDocumentEnd,
                                               forMainFrameOnly: true, in: .defaultClient))
        }
        let view = WKWebView(frame: .zero, configuration: config)
        view.underPageBackgroundColor = .clear
        view.navigationDelegate = context.coordinator
        context.coordinator.load(view)
        return view
    }
    func updateNSView(_ view: WKWebView, context: Context) {
        context.coordinator.parent = self
        context.coordinator.update(view)
    }
    static func dismantleNSView(_ view: WKWebView, coordinator: Coordinator) {
        view.configuration.userContentController.removeScriptMessageHandler(forName: "airfield", contentWorld: .defaultClient)
        view.navigationDelegate = nil
        view.stopLoading()
    }
}
