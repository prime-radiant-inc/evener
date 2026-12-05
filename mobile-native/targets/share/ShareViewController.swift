// The app group the extension and the app share (mirrors
// SHARE_APP_GROUP in mobile-native/src/share/appGroupSharePort.ts, and the
// entitlement both targets carry). The extension writes one JSON file per
// share here, plus any shared files under share-files/<id>/; the app reads
// them back and deletes both once the share is in a draft.
import UIKit
import UniformTypeIdentifiers

private let appGroup = "group.com.primeradiant.evener.native"
private let hostScheme = "evener-native"
let sharePrefix = "share-"
let shareFilesDirName = "share-files"
let maxPendingShares = 10
// Mirrors MAX_ATTACHMENTS, MAX_IMAGE_SOURCE_BYTES, MAX_FILE_BYTES and
// MAX_TOTAL_FILE_BYTES in @evener/appwire-client. A dropped file is the
// user's work, so an over-limit share fails whole rather than silently
// arriving without it.
let maxSharedFiles = 8
let maxRasterSourceBytes = 25 * 1024 * 1024
let maxFileBytes = 20 * 1024 * 1024
let maxTotalFileBytes = 20 * 1024 * 1024

/// Where one share's copied files live: <container>/share-files/<id>/.
func shareFilesDirectory(in container: URL, id: String) -> URL {
	container
		.appendingPathComponent(shareFilesDirName, isDirectory: true)
		.appendingPathComponent(id, isDirectory: true)
}

/// Removes everything one share wrote, JSON and copied files alike.
func removeShareArtifacts(in container: URL, id: String) {
	let manager = FileManager.default
	try? manager.removeItem(at: container.appendingPathComponent("\(sharePrefix)\(id).json"))
	try? manager.removeItem(at: shareFilesDirectory(in: container, id: id))
}

/// Keeps the app group small: a share older than the newest maxPendingShares
/// is dropped, along with its files, so a share left behind by a crash cannot
/// collect forever. Directories with no JSON are crash leftovers and go too.
/// This runs off the main actor, so it is a free function rather than a
/// method.
func prunePendingShares(in container: URL) throws {
	let manager = FileManager.default
	let entries = try manager.contentsOfDirectory(
		at: container,
		includingPropertiesForKeys: [.creationDateKey]
	).filter { $0.lastPathComponent.hasPrefix(sharePrefix) && $0.pathExtension == "json" }
	// Read each date once, then sort, rather than a filesystem read per
	// comparison.
	let dated = entries.map { file in
		((try? file.resourceValues(forKeys: [.creationDateKey]))?.creationDate ?? .distantPast, file)
	}.sorted(by: { $0.0 < $1.0 })
	let kept = Set(dated.suffix(maxPendingShares).map { shareID(from: $0.1) })
	for (_, stale) in dated.dropLast(maxPendingShares) {
		try? manager.removeItem(at: stale)
		try? manager.removeItem(at: shareFilesDirectory(in: container, id: shareID(from: stale)))
	}
	let filesRoot = container.appendingPathComponent(shareFilesDirName, isDirectory: true)
	if let directories = try? manager.contentsOfDirectory(at: filesRoot, includingPropertiesForKeys: nil) {
		for directory in directories where !kept.contains(directory.lastPathComponent) {
			try? manager.removeItem(at: directory)
		}
	}
}

/// The share id a share-<id>.json file names.
private func shareID(from file: URL) -> String {
	String(file.deletingPathExtension().lastPathComponent.dropFirst(sharePrefix.count))
}

/// What went wrong while collecting one provider's file. The view reports a
/// message per case; the collector itself never guesses at user-facing prose.
enum ShareFailure: Error, Equatable {
	case tooMany
	case tooLarge
	case notAFile
	case unreadable
	case empty
}

/// One file copied into the app group and the metadata the app reads.
struct SharedFileRecord {
	let relPath: String
	let name: String
	let mediaType: String
	let size: Int
}

/// The text and files one share brings, with the caps the app will enforce
/// again on its side of the handoff. Files are admitted before they are
/// copied, so an over-limit share leaves nothing behind.
final class ShareCollector: @unchecked Sendable {
	let shareId: String
	let container: URL
	private(set) var textParts: [String] = []
	private(set) var files: [SharedFileRecord] = []
	private var nonImageBytes = 0

	init(shareId: String, container: URL) {
		self.shareId = shareId
		self.container = container
	}

	var isEmpty: Bool { textParts.isEmpty && files.isEmpty }

	func addText(_ text: String) {
		if !text.isEmpty { textParts.append(text) }
	}

	/// Refuses a file that would break a cap or the item count, before a byte
	/// is copied.
	func admit(size: Int, isRasterSource: Bool) throws {
		guard files.count < maxSharedFiles else { throw ShareFailure.tooMany }
		guard size <= (isRasterSource ? maxRasterSourceBytes : maxFileBytes) else {
			throw ShareFailure.tooLarge
		}
		if !isRasterSource {
			guard nonImageBytes + size <= maxTotalFileBytes else { throw ShareFailure.tooLarge }
		}
	}

	func commit(_ staged: (file: SharedFileRecord, isRasterSource: Bool)) {
		files.append(staged.file)
		if !staged.isRasterSource { nonImageBytes += staged.file.size }
	}
}

/// A copy destination for the file at `index`, unique per shared item so two
/// files with the same basename cannot collide.
private func destination(for name: String, index: Int, in container: URL, shareId: String) -> URL {
	let directory = shareFilesDirectory(in: container, id: shareId)
	let relativeName = "\(index)-\(sanitizedFileName(name))"
	return directory.appendingPathComponent(relativeName)
}

/// Keeps a shared file's name readable while making it safe as one path
/// component: ASCII only, no separators, no control characters, a bounded
/// length. The record the app shows keeps the user's original display name;
/// this is only the bytes' name on disk.
func sanitizedFileName(_ name: String) -> String {
	let allowed = CharacterSet(charactersIn: "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._-")
	let cleaned = String(name.unicodeScalars.map { allowed.contains($0) ? Character($0) : "_" })
	if cleaned.isEmpty { return "file" }
	return String(cleaned.prefix(120))
}

/// The exact raster MIME types whose originals may exceed the file cap while
/// the app downloads and re-encodes them: a 48MP photo from Files is a raster
/// source, but an SVG is not one and must obey the file caps.
private let rasterMediaTypes: Set<String> = [
	"image/png",
	"image/jpeg",
	"image/gif",
	"image/webp",
	"image/bmp",
	"image/heic",
	"image/heif",
]

/// The MIME type the app shows and uses to decide raster handling. A matched
/// abstract UTI (image, fileURL, data) names no MIME type of its own, so the
/// file extension and the provider's concrete registrations answer instead.
func mediaType(for name: String, typeIdentifier: String, registeredTypes: [String]) -> String {
	if typeIdentifier != UTType.fileURL.identifier,
	   typeIdentifier != UTType.data.identifier,
	   typeIdentifier != UTType.image.identifier,
	   let type = UTType(typeIdentifier),
	   let mime = type.preferredMIMEType {
		return mime
	}
	if let type = UTType(filenameExtension: (name as NSString).pathExtension),
	   let mime = type.preferredMIMEType {
		return mime
	}
	for identifier in registeredTypes {
		if identifier == UTType.fileURL.identifier || identifier == UTType.data.identifier { continue }
		if let type = UTType(identifier), let mime = type.preferredMIMEType { return mime }
	}
	return "application/octet-stream"
}

/// Copies one shared file into the app group and reports whether the app may
/// treat it as a raster source. The MIME type is resolved before the caps are
/// checked, because which cap applies depends on it: a raster source is
/// measured against maxRasterSourceBytes, everything else against the file
/// caps. It lives at file scope, not on the view controller, so the
/// representation completion handler can call it without crossing the main
/// actor.
func copySharedFile(
	_ source: URL,
	name: String,
	registeredTypes: [String],
	typeIdentifier: String,
	collector: ShareCollector
) throws -> (file: SharedFileRecord, isRasterSource: Bool) {
	let values = try source.resourceValues(forKeys: [.isRegularFileKey, .fileSizeKey])
	guard values.isRegularFile == true else { throw ShareFailure.notAFile }
	let size = values.fileSize ?? 0
	let resolvedMediaType = mediaType(for: name, typeIdentifier: typeIdentifier, registeredTypes: registeredTypes)
	let isRasterSource = rasterMediaTypes.contains(resolvedMediaType)
	try collector.admit(size: size, isRasterSource: isRasterSource)
	let destinationURL = destination(
		for: name,
		index: collector.files.count,
		in: collector.container,
		shareId: collector.shareId
	)
	try FileManager.default.createDirectory(
		at: destinationURL.deletingLastPathComponent(),
		withIntermediateDirectories: true
	)
	// Replace a name an earlier attempt left behind rather than fail.
	if FileManager.default.fileExists(atPath: destinationURL.path) {
		try FileManager.default.removeItem(at: destinationURL)
	}
	try FileManager.default.copyItem(at: source, to: destinationURL)
	let relPath = "\(shareFilesDirName)/\(collector.shareId)/\(destinationURL.lastPathComponent)"
	return (
		SharedFileRecord(relPath: relPath, name: name, mediaType: resolvedMediaType, size: size),
		isRasterSource
	)
}

/// Walks every provider once, in Apple's UTI precedence: file first, then
/// a URL (route file:// to the copy path, http(s):// to text), then
/// plain text, and only last the opaque data fallback. Checking data
/// earlier would swallow every text and web page, which conform to it.
func collect(_ items: [NSExtensionItem], into collector: ShareCollector) async throws {
	for item in items {
		for provider in item.attachments ?? [] {
			try await collect(provider, into: collector)
		}
	}
}

func collect(_ provider: NSItemProvider, into collector: ShareCollector) async throws {
	// 1. A file provider, then the explicit media and document types. A
	// provider that matched one of these is never retried as another type:
	// a file that could not be read fails the whole share visibly instead
	// of arriving as prose with the file missing.
	if provider.hasItemConformingToTypeIdentifier(UTType.fileURL.identifier) {
		collector.commit(try await stageFileProvider(provider, collector: collector))
		return
	}
	let mediaTypes: [UTType] = [
		.image,
		.pdf,
		.audiovisualContent,
		.archive,
		.spreadsheet,
		.presentation,
	]
	for type in mediaTypes {
		guard provider.hasItemConformingToTypeIdentifier(type.identifier) else { continue }
		let identifier = concreteTypeIdentifier(for: provider, matching: type)
		collector.commit(try await stage(provider, typeIdentifier: identifier, collector: collector))
		return
	}
	// 2. A URL: file:// is a file, http(s):// is prose.
	if provider.hasItemConformingToTypeIdentifier(UTType.url.identifier) {
		let url = try await loadURL(provider, UTType.url.identifier)
		if url.isFileURL {
			collector.commit(try await stage(url, provider: provider, typeIdentifier: UTType.fileURL.identifier, collector: collector))
		} else {
			collector.addText(url.absoluteString)
		}
		return
	}
	// 3. Inline draft prose.
	if provider.hasItemConformingToTypeIdentifier(UTType.plainText.identifier) {
		collector.addText(try await loadText(provider, UTType.plainText.identifier))
		return
	}
	// 4. An opaque binary provider, last.
	if provider.hasItemConformingToTypeIdentifier(UTType.data.identifier) {
		collector.commit(try await stage(provider, typeIdentifier: UTType.data.identifier, collector: collector))
		return
	}
	throw ShareFailure.unreadable
}

/// A concrete registered type for an abstract one (image, for example),
/// so a provider that only advertises public.heic can still be loaded.
func concreteTypeIdentifier(for provider: NSItemProvider, matching type: UTType) -> String {
	for identifier in provider.registeredTypeIdentifiers {
		if let candidate = UTType(identifier), candidate.conforms(to: type) {
			return identifier
		}
	}
	return type.identifier
}

/// The first registered UTI a file URL provider also advertises concrete
/// content for (a Files photo registers public.heic or public.jpeg beside
/// public.file-url). Excluding the abstract hand-off types leaves a type
/// whose representation carries the actual bytes.
func concreteContentTypeIdentifier(for provider: NSItemProvider) -> String? {
	for identifier in provider.registeredTypeIdentifiers {
		switch identifier {
		case UTType.fileURL.identifier, UTType.url.identifier, UTType.item.identifier, UTType.data.identifier:
			continue
		default:
			return identifier
		}
	}
	return nil
}

/// Stages a provider that registered a file URL. A concrete content type
/// is asked for its file representation first (Files hands the real
/// temporary file there); when none is registered or the representation
/// is nil, the file URL the provider hands back is copied instead.
func stageFileProvider(
	_ provider: NSItemProvider,
	collector: ShareCollector
) async throws -> (file: SharedFileRecord, isRasterSource: Bool) {
	if let identifier = concreteContentTypeIdentifier(for: provider),
	   let staged = try await stageRepresentation(
	   	provider: provider,
	   	typeIdentifier: identifier,
	   	suggestedName: provider.suggestedName,
	   	collector: collector
	   ) {
		return staged
	}
	guard let url = try? await loadURL(provider, UTType.fileURL.identifier), url.isFileURL else {
		throw ShareFailure.unreadable
	}
	return try await stage(url, provider: provider, typeIdentifier: UTType.fileURL.identifier, collector: collector)
}

/// Copies a provider's file representation, or the URL it hands back when
/// it registered only a file URL. A representation or URL that cannot be
/// read throws, so the share fails whole rather than losing the file.
func stage(
	_ provider: NSItemProvider,
	typeIdentifier: String,
	collector: ShareCollector
) async throws -> (file: SharedFileRecord, isRasterSource: Bool) {
	let suggestedName = provider.suggestedName
	if let staged = try await stageRepresentation(
		provider: provider,
		typeIdentifier: typeIdentifier,
		suggestedName: suggestedName,
		collector: collector
	) {
		return staged
	}
	// A provider registered only as public.file-url hands back the URL
	// item rather than a file representation.
	if let url = try? await loadURL(provider, UTType.url.identifier), url.isFileURL {
		return try await stage(
			url,
			provider: provider,
			typeIdentifier: typeIdentifier,
			collector: collector
		)
	}
	throw ShareFailure.unreadable
}

/// Runs inside the representation's completion handler, while the temporary
/// file it names still exists. The copy happens there before the handler
/// returns, so iOS can delete the temporary file freely afterwards.
func stageRepresentation(
	provider: NSItemProvider,
	typeIdentifier: String,
	suggestedName: String?,
	collector: ShareCollector
) async throws -> (file: SharedFileRecord, isRasterSource: Bool)? {
	// Read the provider's registrations before the handler: the handler
	// only needs values that cross to it safely.
	let registeredTypes = provider.registeredTypeIdentifiers
	return try await withCheckedThrowingContinuation {
		(continuation: CheckedContinuation<(file: SharedFileRecord, isRasterSource: Bool)?, Error>) in
		provider.loadFileRepresentation(forTypeIdentifier: typeIdentifier) { url, _ in
			guard let url else {
				continuation.resume(returning: nil)
				return
			}
			do {
				continuation.resume(
					returning: try copySharedFile(
						url,
						name: suggestedName ?? url.lastPathComponent,
						registeredTypes: registeredTypes,
						typeIdentifier: typeIdentifier,
						collector: collector
					)
				)
			} catch {
				continuation.resume(throwing: error)
			}
		}
	}
}

/// The URL a provider handed back has no temporary-file lifetime to race,
/// so it is copied after the load completes.
func stage(
	_ source: URL,
	provider: NSItemProvider,
	typeIdentifier: String,
	collector: ShareCollector
) async throws -> (file: SharedFileRecord, isRasterSource: Bool) {
	let scoped = source.startAccessingSecurityScopedResource()
	defer { if scoped { source.stopAccessingSecurityScopedResource() } }
	return try copySharedFile(
		source,
		name: provider.suggestedName ?? source.lastPathComponent,
		registeredTypes: provider.registeredTypeIdentifiers,
		typeIdentifier: typeIdentifier,
		collector: collector
	)
}

private enum SharedProviderValue: Sendable {
	case url(URL), data(Data), text(String)
}

private func loadItem(_ provider: NSItemProvider, _ type: String) async throws -> SharedProviderValue {
	try await withCheckedThrowingContinuation { continuation in
		provider.loadItem(forTypeIdentifier: type, options: nil) { value, error in
			if let url = value as? URL { continuation.resume(returning: .url(url)) }
			else if let data = value as? Data { continuation.resume(returning: .data(data)) }
			else if let text = value as? String { continuation.resume(returning: .text(text)) }
			else { continuation.resume(throwing: error ?? ShareFailure.unreadable) }
		}
	}
}

func loadURL(_ provider: NSItemProvider, _ type: String) async throws -> URL {
	let value = try await loadItem(provider, type)
	if case .url(let url) = value { return url }
	// Providers hand URLs over either as NSItemProviderReading wire data
	// (public.url uses a binary plist array) or raw UTF-8 URL bytes.
	if case .data(let data) = value {
		if let url = try? NSURL.object(withItemProviderData: data, typeIdentifier: type) as URL {
			return url
		}
		if let url = URL(dataRepresentation: data, relativeTo: nil), url.scheme != nil {
			return url
		}
	}
	throw ShareFailure.unreadable
}

func loadText(_ provider: NSItemProvider, _ type: String) async throws -> String {
	let value = try await loadItem(provider, type)
	if case .text(let text) = value { return text }
	// NSItemProvider(object: NSString) hands text over as UTF-8 bytes when loaded via loadItem.
	if case .data(let data) = value, let text = String(data: data, encoding: .utf8) {
		return text
	}
	throw ShareFailure.unreadable
}

/// Collects every shared item into `container`, writes `share-<id>.json`
/// atomically, and prunes older pending shares. Any collection or write
/// failure rolls back the share's own artifacts before rethrowing.
func stageShare(
	items: [NSExtensionItem],
	in container: URL,
	id: String = UUID().uuidString
) async throws -> URL {
	let collector = ShareCollector(shareId: id, container: container)
	do {
		try await collect(items, into: collector)
	} catch {
		removeShareArtifacts(in: container, id: id)
		throw error
	}
	guard !collector.isEmpty else { throw ShareFailure.empty }
	let file = container.appendingPathComponent("\(sharePrefix)\(id).json")
	var payload: [String: Any] = [
		"id": id,
		"text": collector.textParts.joined(separator: "\n"),
		"createdAt": ISO8601DateFormatter().string(from: Date()),
	]
	if !collector.files.isEmpty {
		payload["files"] = collector.files.map { shared in
			[
				"relPath": shared.relPath,
				"name": shared.name,
				"mediaType": shared.mediaType,
				"size": shared.size,
			] as [String: Any]
		}
	}
	do {
		let data = try JSONSerialization.data(withJSONObject: payload)
		// The write and the prune are file work the share sheet does not
		// need to wait for on the main thread.
		try await Task.detached(priority: .userInitiated) {
			try data.write(to: file, options: .atomic)
			// The share is saved once the atomic write lands. Pruning older
			// shares is best-effort: a failure here must not delete it.
			try? prunePendingShares(in: container)
		}.value
	} catch {
		removeShareArtifacts(in: container, id: id)
		throw error
	}
	return file
}

/// Takes the shared text, web link and files, saves them, and asks Evener to
/// come forward. The share sheet dismisses only when the save and the open
/// have both been attempted; if either fails the view stays with what
/// happened, so the person can still get the content into Evener by hand.
#if !EVENER_SWIFT_CLIENT
final class ShareViewController: UIViewController {
	private let status = UILabel()
	private let spinner = UIActivityIndicatorView(style: .medium)

	override func viewDidLoad() {
		super.viewDidLoad()
		view.backgroundColor = .systemBackground
		status.numberOfLines = 0
		status.textAlignment = .center
		status.font = .preferredFont(forTextStyle: .body)
		status.text = "Sending to Evener…"
		status.translatesAutoresizingMaskIntoConstraints = false
		spinner.translatesAutoresizingMaskIntoConstraints = false
		view.addSubview(spinner)
		view.addSubview(status)
		NSLayoutConstraint.activate([
			spinner.centerXAnchor.constraint(equalTo: view.centerXAnchor),
			spinner.centerYAnchor.constraint(equalTo: view.centerYAnchor, constant: -24),
			status.topAnchor.constraint(equalTo: spinner.bottomAnchor, constant: 16),
			status.leadingAnchor.constraint(equalTo: view.leadingAnchor, constant: 24),
			status.trailingAnchor.constraint(equalTo: view.trailingAnchor, constant: -24),
		])
		spinner.startAnimating()
		Task { await send() }
	}

	private func send() async {
		guard let container = FileManager.default.containerURL(
			forSecurityApplicationGroupIdentifier: appGroup
		) else {
			finish(failed: "Evener's share directory is unavailable. Reinstall Evener and try again.")
			return
		}
		let items = (extensionContext?.inputItems as? [NSExtensionItem]) ?? []
		do {
			_ = try await stageShare(items: items, in: container)
		} catch {
			finish(failed: message(for: error))
			return
		}
		if openHostApp() {
			extensionContext?.completeRequest(returningItems: [], completionHandler: nil)
		} else {
			finish(failed: "Your share is saved. Open Evener to finish.")
		}
	}

	private func message(for error: Error) -> String {
		switch error {
		case ShareFailure.tooMany:
			return "You can share up to \(maxSharedFiles) files at once. Try again with fewer."
		case ShareFailure.tooLarge:
			return "One of these files is too large to share. Try a smaller file."
		case ShareFailure.notAFile:
			return "One of these items is not a file Evener can take. Try sharing it another way."
		case ShareFailure.empty:
			return "There was nothing to send. Choose text or a file and try again."
		default:
			return "Evener couldn't save this. Try sharing it again."
		}
	}

	/// Opens Evener through the responder chain. A share extension cannot use
	/// UIApplication directly and Apple documents no way to open its host, so
	/// this walks the chain to the application, as other apps' share
	/// extensions do (see the design's App Store risk note).
	private func openHostApp() -> Bool {
		guard let url = URL(string: "\(hostScheme)://share") else { return false }
		var responder: UIResponder? = self
		while let current = responder {
			if let application = current as? UIApplication {
				application.open(url, options: [:], completionHandler: nil)
				return true
			}
			responder = current.next
		}
		return false
	}

	private func finish(failed message: String) {
		spinner.stopAnimating()
		status.text = message
		let done = UIButton(type: .system)
		done.setTitle("Done", for: .normal)
		done.addTarget(self, action: #selector(close), for: .touchUpInside)
		done.translatesAutoresizingMaskIntoConstraints = false
		view.addSubview(done)
		NSLayoutConstraint.activate([
			done.topAnchor.constraint(equalTo: status.bottomAnchor, constant: 16),
			done.centerXAnchor.constraint(equalTo: view.centerXAnchor),
		])
	}

	@objc private func close() {
		extensionContext?.completeRequest(returningItems: [], completionHandler: nil)
	}
}
#endif
