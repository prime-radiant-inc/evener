import EvenerMarkdown
import SwiftUI
import UIKit
import WebKit

/// Draws mermaid diagrams as pictures, one at a time, in one hidden web
/// view that is made when the first diagram is asked for.
///
/// The diagram's source is untrusted text from a model, so the web view is
/// locked to the page the renderer gives it:
/// - mermaid runs at its strictest security level and the page's content
///   security policy allows no request of any kind, so a diagram cannot
///   fetch anything;
/// - the only navigation the web view ever takes is the one that loads that
///   page, and it opens no windows;
/// - it has no script message handlers: a render's result comes back as the
///   value of the script that ran it;
/// - its data store is not persistent.
@MainActor
public final class MermaidRenderer {
    /// A drawn diagram, as wide as the column it was drawn for or narrower.
    public struct Picture: Sendable, Equatable {
        public let image: UIImage
        public var size: CGSize { image.size }

        /// What the picture's bitmap takes in memory.
        var byteCost: Int {
            Int(image.size.width * image.scale) * Int(image.size.height * image.scale) * 4
        }
    }

    /// What the pictures of drawn diagrams may take in all.
    private nonisolated static let memoryBudget = 100_000_000

    private var cache = MermaidDiagram.Cache<Picture>(budget: MermaidRenderer.memoryBudget) { $0.byteCost }
    private var memoryWarnings: Task<Void, Never>?
    private var session: Session?
    private var lastJob: Task<Void, Never>?

    nonisolated public init() {}

    /// What this renderer already knows about the diagram, if it has drawn it.
    func remembered(_ key: MermaidDiagram.CacheKey) -> MermaidDiagram.Outcome<Picture>? {
        cache.outcome(for: key)
    }

    /// The diagram as a picture, or the reason it is shown as source. It
    /// returns by the time limit at the latest, counted from when this
    /// diagram's turn to be drawn comes. A caller that is cancelled before
    /// its turn leaves the queue without drawing.
    func outcome(for key: MermaidDiagram.CacheKey) async -> MermaidDiagram.Outcome<Picture> {
        if memoryWarnings == nil {
            memoryWarnings = Task { [weak self] in
                for await _ in NotificationCenter.default.notifications(named: UIApplication.didReceiveMemoryWarningNotification) {
                    self?.cache.removeAll()
                }
            }
        }
        let previous = lastJob
        let job = Task { () -> MermaidDiagram.Outcome<Picture> in
            await previous?.value
            if let known = cache.outcome(for: key) { return known }
            if Task.isCancelled { return .source(.timedOut) }
            let sessionsLostBefore = sessionsLost
            let outcome = await MermaidDiagram.outcome { try await self.draw(key) }
            // A failure of the web view itself says nothing about the
            // diagram, so only a failure of the diagram is remembered.
            if sessionsLost == sessionsLostBefore { cache.store(outcome, for: key) }
            if outcome == .source(.timedOut) { lose(session) }
            return outcome
        }
        lastJob = Task { _ = await job.value }
        return await withTaskCancellationHandler { await job.value } onCancel: { job.cancel() }
    }

    private var sessionsLost = 0

    /// Drops the web view, so the next diagram gets a fresh one and does not
    /// wait behind a script that is stuck or a process that has died.
    private func lose(_ lost: Session?) {
        guard let lost, lost === session else { return }
        lost.close()
        session = nil
        sessionsLost += 1
    }

    private func draw(_ key: MermaidDiagram.CacheKey) async throws -> Picture {
        let session = try await readySession()
        do {
            return try await session.draw(source: key.source, isDark: key.isDark, width: CGFloat(key.width))
        } catch let error as MermaidRenderError {
            // The diagram could not be drawn; the web view is fine.
            throw error
        } catch {
            // Anything else is the web view failing.
            lose(session)
            throw error
        }
    }

    private func readySession() async throws -> Session {
        if let session { return session }
        let session = Session(pageHTML: try Session.pageHTML())
        session.onProcessTerminated = { [weak self, weak session] in self?.lose(session) }
        self.session = session
        do {
            try await session.load()
        } catch {
            lose(session)
            throw error
        }
        return session
    }
}

// MARK: - The web view

@MainActor
private final class Session: NSObject, WKNavigationDelegate {
    private let webView: WKWebView
    private var loading: CheckedContinuation<Void, Error>?
    /// Whether the one navigation that loads the page may still start.
    private var permitsPageLoad = false

    /// Nothing may be requested. Scripts and styles are inline.
    private static let contentSecurityPolicy = "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'"

    /// The most points a picture may cover. At three pixels to a point that
    /// is about 36 MB, so one diagram cannot take most of the memory budget.
    private static let largestArea: CGFloat = 1_000_000

    private let pageHTML: String
    /// Called when the web content process dies, as iOS does to reclaim memory.
    var onProcessTerminated: (() -> Void)?

    init(pageHTML: String) {
        self.pageHTML = pageHTML
        let configuration = WKWebViewConfiguration()
        configuration.websiteDataStore = .nonPersistent()
        configuration.defaultWebpagePreferences.allowsContentJavaScript = true
        configuration.preferences.javaScriptCanOpenWindowsAutomatically = false
        configuration.dataDetectorTypes = []
        configuration.mediaTypesRequiringUserActionForPlayback = .all
        webView = WKWebView(frame: CGRect(x: 0, y: 0, width: 320, height: 600), configuration: configuration)
        webView.isOpaque = false
        webView.isInspectable = false
        super.init()
        webView.navigationDelegate = self
    }

    /// A web view outside every window does not lay out or paint, so this
    /// one sits in the app's window, behind everything the person sees.
    private func attachBehindTheApp() {
        guard webView.superview == nil else { return }
        // No window is key while a system alert is up.
        let windows = UIApplication.shared.connectedScenes.compactMap { ($0 as? UIWindowScene)?.windows }.flatMap { $0 }
        let window = windows.first(where: \.isKeyWindow) ?? windows.first
        webView.isUserInteractionEnabled = false
        webView.accessibilityElementsHidden = true
        window?.insertSubview(webView, at: 0)
    }

    func close() {
        webView.navigationDelegate = nil
        webView.removeFromSuperview()
        loading?.resume(throwing: MermaidRenderError.noPicture)
        loading = nil
    }

    func webViewWebContentProcessDidTerminate(_ webView: WKWebView) {
        onProcessTerminated?()
    }

    func load() async throws {
        attachBehindTheApp()
        try await withCheckedThrowingContinuation { continuation in
            loading = continuation
            permitsPageLoad = true
            webView.loadHTMLString(pageHTML, baseURL: nil)
        }
    }

    func draw(source: String, isDark: Bool, width: CGFloat) async throws -> MermaidRenderer.Picture {
        webView.frame = CGRect(x: 0, y: 0, width: width, height: 600)
        let reply = try await webView.callAsyncJavaScript(
            "return await renderDiagram(source, theme)",
            arguments: ["source": source, "theme": Self.theme(isDark: isDark)],
            in: nil,
            contentWorld: .page
        )
        if let answer = reply as? [String: Any], answer["rejected"] != nil { throw MermaidRenderError.rejected }
        guard let size = reply as? [String: Any],
              let drawnWidth = (size["width"] as? NSNumber)?.doubleValue,
              let drawnHeight = (size["height"] as? NSNumber)?.doubleValue,
              drawnWidth >= 1, drawnHeight >= 1
        else { throw MermaidRenderError.noPicture }

        // A web view paints only what lies inside the window, so a tall
        // diagram is taken as a PDF of the page, which holds all of it, and
        // drawn into a picture.
        let area = CGRect(x: 0, y: 0, width: ceil(drawnWidth), height: ceil(drawnHeight))
        // The picture is a bitmap, so a diagram of absurd size stays source.
        guard area.width * area.height <= Self.largestArea else { throw MermaidRenderError.noPicture }
        let pdf = WKPDFConfiguration()
        pdf.rect = area
        let page = try Self.firstPage(of: try await webView.pdf(configuration: pdf))
        let ground = UIColor(Theme.inset).resolvedColor(with: UITraitCollection(userInterfaceStyle: isDark ? .dark : .light))
        let image = UIGraphicsImageRenderer(size: area.size).image { context in
            ground.setFill()
            context.fill(area)
            let cg = context.cgContext
            cg.translateBy(x: 0, y: area.height)
            cg.scaleBy(x: 1, y: -1)
            // The page is the size of the area; draw it to fill it exactly.
            let box = page.getBoxRect(.mediaBox)
            cg.scaleBy(x: area.width / box.width, y: area.height / box.height)
            cg.drawPDFPage(page)
        }
        return MermaidRenderer.Picture(image: image)
    }

    private static func firstPage(of data: Data) throws -> CGPDFPage {
        guard let provider = CGDataProvider(data: data as CFData),
              let document = CGPDFDocument(provider),
              let page = document.page(at: 1)
        else { throw MermaidRenderError.noPicture }
        return page
    }

    // MARK: Page

    static func pageHTML() throws -> String {
        func resource(_ name: String) throws -> String {
            guard let url = Bundle.module.url(forResource: name, withExtension: "js", subdirectory: "Mermaid") else {
                throw MermaidRenderError.missingResource
            }
            return try String(contentsOf: url, encoding: .utf8)
        }
        return """
            <!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
            <meta http-equiv="Content-Security-Policy" content="\(contentSecurityPolicy)">
            <style>html,body{margin:0;padding:0}#out svg{display:block}</style>
            <script>\(try resource("mermaid.min"))</script>
            <script>\(try resource("render"))</script>
            </head><body><div id="out"></div></body></html>
            """
    }

    /// Mermaid's theme variables, from the app's own colors in one appearance.
    private static func theme(isDark: Bool) -> [String: Any] {
        let traits = UITraitCollection(userInterfaceStyle: isDark ? .dark : .light)
        func hex(_ color: Color, paler: Bool = false) -> String {
            var (red, green, blue, alpha) = (CGFloat(0), CGFloat(0), CGFloat(0), CGFloat(0))
            UIColor(color).resolvedColor(with: traits).getRed(&red, green: &green, blue: &blue, alpha: &alpha)
            if paler { (red, green, blue) = (red + (1 - red) * 0.45, green + (1 - green) * 0.45, blue + (1 - blue) * 0.45) }
            return String(format: "#%02X%02X%02X", Int((red * 255).rounded()), Int((green * 255).rounded()), Int((blue * 255).rounded()))
        }
        return [
            "darkMode": isDark,
            "background": hex(Theme.inset),
            "primaryColor": hex(Theme.raised),
            "primaryBorderColor": hex(Theme.edge),
            "primaryTextColor": hex(Theme.ink),
            "secondaryColor": hex(Theme.wash),
            "tertiaryColor": hex(Theme.inset),
            "textColor": hex(Theme.ink),
            "lineColor": hex(Theme.inkSecondary),
            // Pie slices and their legend need colors that tell apart.
            "pie1": hex(Theme.accent),
            "pie2": hex(Signal.success.mark),
            "pie3": hex(Signal.warning.mark),
            "pie4": hex(Signal.failed.mark),
            "pie5": hex(Theme.inkSecondary),
            "pie6": hex(Theme.inkTertiary),
            // Labels are dark on every slice: on the light page the slices are
            // washed to 70%, and on the dark page they are full strength.
            "pieOpacity": isDark ? "1" : "0.7",
            // Mermaid's pie uses twelve slots; the second six are paler
            // versions of the first, so dark labels stay legible on them.
            "pie7": hex(Theme.accent, paler: true),
            "pie8": hex(Signal.success.mark, paler: true),
            "pie9": hex(Signal.warning.mark, paler: true),
            "pie10": hex(Signal.failed.mark, paler: true),
            "pie11": hex(Theme.inkSecondary, paler: true),
            "pie12": hex(Theme.inkTertiary, paler: true),
            "pieSectionTextColor": hex(isDark ? Theme.onInk : Theme.ink),
            "edgeLabelBackground": hex(Theme.inset),
            "fontFamily": "-apple-system, system-ui, sans-serif",
        ]
    }

    // MARK: Navigation

    func webView(
        _ webView: WKWebView,
        decidePolicyFor navigationAction: WKNavigationAction
    ) async -> WKNavigationActionPolicy {
        guard permitsPageLoad, navigationAction.targetFrame?.isMainFrame == true else { return .cancel }
        permitsPageLoad = false
        return .allow
    }

    func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
        loading?.resume()
        loading = nil
    }

    func webView(_ webView: WKWebView, didFail navigation: WKNavigation!, withError error: any Error) {
        loading?.resume(throwing: error)
        loading = nil
    }

    func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError error: any Error) {
        loading?.resume(throwing: error)
        loading = nil
    }
}

enum MermaidRenderError: Error {
    case rejected
    case missingResource
    case noPicture
}

extension EnvironmentValues {
    /// The renderer that draws every diagram in a view's reply.
    @Entry var mermaidRenderer = MermaidRenderer.shared
}

extension MermaidRenderer {
    /// One renderer serves the whole app, so diagrams are drawn one at a
    /// time and remembered, and only one web view is ever made. An
    /// environment default is made again at every read unless it is held
    /// somewhere else.
    nonisolated static let shared = MermaidRenderer()
}
