import UIKit

// The host supplies an immutable request until completion. Only this worker
// reads its providers, sequentially, while their temporary files are available.
struct ShareRequest: @unchecked Sendable {
    let items: [NSExtensionItem]

    @concurrent func publish(to group: URL) async throws {
        let root = group.appending(path: "Shared Items", directoryHint: .isDirectory)
        let id = UUID().uuidString
        let staging = root.appending(path: "." + id, directoryHint: .isDirectory)
        try FileManager.default.createDirectory(at: staging, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: staging) }
        _ = try await stageShare(items: items, in: staging, id: id)
        // One rename makes the manifest and every attachment visible together.
        try FileManager.default.moveItem(at: staging, to: root.appending(path: id, directoryHint: .isDirectory))
    }
}

/// The host app chooses the draft. The extension needs no hub credentials.
final class ShareViewController: UIViewController {
    private let status = UILabel()
    private let done = UIButton(type: .system)

    override func viewDidLoad() {
        super.viewDidLoad()
        view.backgroundColor = .systemBackground
        // Text stops growing where the app's does: `ReadingPreferences.largestSize`,
        // which the extension does not link.
        view.maximumContentSizeCategory = .accessibilityExtraLarge
        status.text = "Saving to Evener…"
        status.font = .preferredFont(forTextStyle: .body)
        status.adjustsFontForContentSizeCategory = true
        status.numberOfLines = 0
        status.textAlignment = .center
        status.accessibilityIdentifier = "share.status"
        done.configuration = .borderedProminent()
        done.configuration?.title = "Done"
        done.isHidden = true
        done.addAction(UIAction { [weak self] _ in
            self?.extensionContext?.completeRequest(returningItems: nil)
        }, for: .touchUpInside)
        let stack = UIStackView(arrangedSubviews: [status, done])
        stack.axis = .vertical
        stack.spacing = 18
        stack.alignment = .center
        stack.translatesAutoresizingMaskIntoConstraints = false
        view.addSubview(stack)
        NSLayoutConstraint.activate([
            stack.leadingAnchor.constraint(equalTo: view.layoutMarginsGuide.leadingAnchor),
            stack.trailingAnchor.constraint(equalTo: view.layoutMarginsGuide.trailingAnchor),
            stack.centerYAnchor.constraint(equalTo: view.safeAreaLayoutGuide.centerYAnchor),
        ])
        Task { await receive() }
    }

    private func receive() async {
        do {
            guard let identifier = Bundle.main.object(forInfoDictionaryKey: "EvenerShareGroup") as? String,
                  let group = FileManager.default.containerURL(forSecurityApplicationGroupIdentifier: identifier)
            else { throw CocoaError(.fileWriteNoPermission) }
            let items = extensionContext?.inputItems as? [NSExtensionItem] ?? []
            try await ShareRequest(items: items).publish(to: group)
            status.text = "Saved to Evener. Open the app to choose a draft."
        } catch ShareFailure.tooMany {
            status.text = "Evener can receive up to eight files in one share."
        } catch ShareFailure.tooLarge {
            status.text = "This share exceeds Evener’s attachment size limit. Choose a smaller file or share the files separately."
        } catch {
            status.text = "Evener couldn’t save these items. They are still in the app you shared from."
        }
        done.isHidden = false
        UIAccessibility.post(notification: .announcement, argument: status.text)
    }
}
