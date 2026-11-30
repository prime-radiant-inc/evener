import Foundation
import UniformTypeIdentifiers
import XCTest

/// Drives the real share staging pipeline without instantiating the share
/// extension's view controller: every test calls `stageShare`, which is the
/// exact production code the extension runs, against a fresh app-group
/// container. Each test proves one contract: the JSON the app reads, the
/// bytes it finds on disk, the caps that fail a share whole, and the pruning
/// that keeps the app group small.
final class EvenerShareExtensionTests: XCTestCase {
	private var container: URL!
	private var sourceDir: URL!

	override func setUpWithError() throws {
		try super.setUpWithError()
		let base = FileManager.default.temporaryDirectory
			.appendingPathComponent("EvenerShareExtensionTests-\(UUID().uuidString)", isDirectory: true)
		container = base.appendingPathComponent("container", isDirectory: true)
		sourceDir = base.appendingPathComponent("sources", isDirectory: true)
		try FileManager.default.createDirectory(at: container, withIntermediateDirectories: true)
		try FileManager.default.createDirectory(at: sourceDir, withIntermediateDirectories: true)
	}

	override func tearDownWithError() throws {
		if let container = container {
			try? FileManager.default.removeItem(at: container.deletingLastPathComponent())
		}
		container = nil
		sourceDir = nil
		try super.tearDownWithError()
	}

	// MARK: - Publishing

	func testPublishesFilesDocumentWithExactNameAndBytes() async throws {
		let expected = Data("%PDF-1.4\nevener-share-test\n".utf8)
		let source = try write(expected, name: "report..final.pdf")

		// A Files document registers its concrete type and a file URL; the
		// file URL must route through the copy path, not arrive as prose.
		let provider = NSItemProvider()
		provider.suggestedName = "report..final.pdf"
		provider.registerFileRepresentation(
			forTypeIdentifier: UTType.pdf.identifier,
			fileOptions: [],
			visibility: .all
		) { completion in
			completion(source, false, nil)
			return nil
		}
		provider.registerDataRepresentation(
			forTypeIdentifier: UTType.fileURL.identifier,
			visibility: .all
		) { completion in
			completion(source.dataRepresentation, nil)
			return nil
		}

		let share = try await publishedShare(id: "doc-share-1", providers: [provider])

		XCTAssertEqual(share["id"] as? String, "doc-share-1")
		XCTAssertEqual(share["text"] as? String, "")
		let createdAt = try XCTUnwrap(share["createdAt"] as? String)
		XCTAssertFalse(createdAt.isEmpty)
		let files = try fileRecords(of: share)
		XCTAssertEqual(files.count, 1)
		let file = files[0]
		XCTAssertEqual(file["name"] as? String, "report..final.pdf")
		XCTAssertEqual(file["mediaType"] as? String, "application/pdf")
		XCTAssertEqual(file["relPath"] as? String, "share-files/doc-share-1/0-report..final.pdf")
		XCTAssertEqual(file["size"] as? Int, expected.count)
		let copied = try Data(contentsOf: container.appendingPathComponent(
			"share-files/doc-share-1/0-report..final.pdf"
		))
		XCTAssertEqual(copied, expected)
	}

	func testPublishesConcreteMediaRepresentationProvider() async throws {
		let expected = Data([0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A])
		let source = try write(expected, name: "capture.png")

		// Only a concrete image type is registered, so the abstract image
		// match must resolve to it and load its file representation.
		let provider = NSItemProvider()
		provider.suggestedName = "capture.png"
		provider.registerFileRepresentation(
			forTypeIdentifier: UTType.png.identifier,
			fileOptions: [],
			visibility: .all
		) { completion in
			completion(source, false, nil)
			return nil
		}

		let share = try await publishedShare(id: "png-share-1", providers: [provider])

		let files = try fileRecords(of: share)
		XCTAssertEqual(files.count, 1)
		let file = files[0]
		XCTAssertEqual(file["name"] as? String, "capture.png")
		XCTAssertEqual(file["mediaType"] as? String, "image/png")
		XCTAssertEqual(file["relPath"] as? String, "share-files/png-share-1/0-capture.png")
		XCTAssertEqual(file["size"] as? Int, expected.count)
		let copied = try Data(contentsOf: container.appendingPathComponent(
			"share-files/png-share-1/0-capture.png"
		))
		XCTAssertEqual(copied, expected)
	}

	func testRoutesFileURLWebURLAndPlainTextByUTIPrecedence() async throws {
		let expected = Data("notes file bytes\n".utf8)
		let notesURL = try write(expected, name: "notes.txt")

		// 1. A file URL handed over as its serialized bytes, as Files does.
		let fileProvider = NSItemProvider()
		fileProvider.suggestedName = "notes.txt"
		fileProvider.registerDataRepresentation(
			forTypeIdentifier: UTType.fileURL.identifier,
			visibility: .all
		) { completion in
			completion(notesURL.dataRepresentation, nil)
			return nil
		}
		// 2. A web URL becomes prose.
		let webProvider = NSItemProvider(object: URL(string: "https://example.com/pr/1")! as NSURL)
		// 3. Plain text stays plain text.
		let textProvider = NSItemProvider(object: "review notes" as NSString)

		let item = NSExtensionItem()
		item.attachments = [fileProvider, webProvider, textProvider]

		let share = try await publishedShare(items: [item], id: "mixed-share")

		XCTAssertEqual(share["text"] as? String, "https://example.com/pr/1\nreview notes")
		let files = try fileRecords(of: share)
		XCTAssertEqual(files.count, 1)
		let file = files[0]
		XCTAssertEqual(file["name"] as? String, "notes.txt")
		XCTAssertEqual(file["mediaType"] as? String, "text/plain")
		XCTAssertEqual(file["relPath"] as? String, "share-files/mixed-share/0-notes.txt")
		let copied = try Data(contentsOf: container.appendingPathComponent(
			"share-files/mixed-share/0-notes.txt"
		))
		XCTAssertEqual(copied, expected)
	}

	func testDuplicateBasenamesGetDistinctDiskPathsAndKeepDisplayNames() async throws {
		let first = try provider(for: Data("first-copy".utf8), name: "notes.txt")
		let second = try provider(for: Data("second-copy".utf8), name: "notes.txt")
		let item = NSExtensionItem()
		item.attachments = [first, second]

		let share = try await publishedShare(items: [item], id: "dup-share")

		let files = try fileRecords(of: share)
		XCTAssertEqual(files.count, 2)
		XCTAssertEqual(files[0]["name"] as? String, "notes.txt")
		XCTAssertEqual(files[1]["name"] as? String, "notes.txt")
		XCTAssertEqual(files[0]["relPath"] as? String, "share-files/dup-share/0-notes.txt")
		XCTAssertEqual(files[1]["relPath"] as? String, "share-files/dup-share/1-notes.txt")
		XCTAssertEqual(
			try Data(contentsOf: container.appendingPathComponent("share-files/dup-share/0-notes.txt")),
			Data("first-copy".utf8)
		)
		XCTAssertEqual(
			try Data(contentsOf: container.appendingPathComponent("share-files/dup-share/1-notes.txt")),
			Data("second-copy".utf8)
		)
	}

	// MARK: - Caps

	func testRejectsOverLimitShareAtomicallyLeavingNoArtifacts() async throws {
		// A: one item past the file count is refused before it is copied.
		var many: [NSItemProvider] = []
		for index in 0...maxSharedFiles {
			many.append(try provider(for: Data("x".utf8), name: "small-\(index).txt"))
		}
		let manyItem = NSExtensionItem()
		manyItem.attachments = many
		do {
			_ = try await stageShare(items: [manyItem], in: container, id: "too-many")
			XCTFail("a share over the file count was published")
		} catch ShareFailure.tooMany {
		} catch {
			XCTFail("unexpected error for an over-count share: \(error)")
		}
		XCTAssertFalse(fileExists("share-too-many.json"))
		XCTAssertFalse(fileExists("share-files/too-many"))

		// B: a file one byte past the cap is refused before it is copied.
		let bigURL = sourceDir.appendingPathComponent("big.bin")
		XCTAssertTrue(FileManager.default.createFile(atPath: bigURL.path, contents: nil))
		let handle = try FileHandle(forWritingTo: bigURL)
		try handle.truncate(atOffset: UInt64(maxFileBytes) + 1)
		try handle.close()
		let bigProvider = NSItemProvider()
		bigProvider.suggestedName = "big.bin"
		bigProvider.registerDataRepresentation(
			forTypeIdentifier: UTType.fileURL.identifier,
			visibility: .all
		) { completion in
			completion(bigURL.dataRepresentation, nil)
			return nil
		}
		let bigItem = NSExtensionItem()
		bigItem.attachments = [bigProvider]
		do {
			_ = try await stageShare(items: [bigItem], in: container, id: "too-large")
			XCTFail("a share over the file size cap was published")
		} catch ShareFailure.tooLarge {
		} catch {
			XCTFail("unexpected error for an oversize share: \(error)")
		}
		XCTAssertFalse(fileExists("share-too-large.json"))
		XCTAssertFalse(fileExists("share-files/too-large"))
	}

	// MARK: - Pruning

	func testPrunesOldestSharesAndOrphanDirectories() async throws {
		let manager = FileManager.default
		for index in 0..<maxPendingShares + 1 {
			let id = String(format: "old-%02d", index)
			let json = container.appendingPathComponent("share-\(id).json")
			try Data("{\"id\":\"\(id)\"}".utf8).write(to: json)
			let created = Date(timeIntervalSince1970: 1_700_000_000 + Double(index) * 60)
			try manager.setAttributes([.creationDate: created], ofItemAtPath: json.path)
			try manager.createDirectory(
				at: container.appendingPathComponent("share-files/\(id)"),
				withIntermediateDirectories: true
			)
		}
		try manager.createDirectory(
			at: container.appendingPathComponent("share-files/orphan-crash"),
			withIntermediateDirectories: true
		)

		let textProvider = NSItemProvider(object: "prune me" as NSString)
		let item = NSExtensionItem()
		item.attachments = [textProvider]
		_ = try await stageShare(items: [item], in: container, id: "newest-share")

		let remaining = try manager.contentsOfDirectory(atPath: container.path)
			.filter { $0.hasPrefix(sharePrefix) && ($0 as NSString).pathExtension == "json" }
		XCTAssertEqual(remaining.count, maxPendingShares)
		for index in 0..<maxPendingShares + 1 {
			let id = String(format: "old-%02d", index)
			let pruned = index < 2
			XCTAssertEqual(fileExists("share-\(id).json"), !pruned, "share-\(id).json")
			XCTAssertEqual(fileExists("share-files/\(id)"), !pruned, "share-files/\(id)")
		}
		XCTAssertTrue(fileExists("share-newest-share.json"))
		XCTAssertFalse(fileExists("share-files/orphan-crash"))
	}

	// MARK: - Fixtures

	@discardableResult
	private func write(_ bytes: Data, name: String) throws -> URL {
		let url = sourceDir.appendingPathComponent(name)
		try bytes.write(to: url)
		return url
	}

	/// A provider that registers only a file URL, the way a Files document
	/// hands its bytes over. `stageFileProvider` must follow it to the copy
	/// path. The bytes live at a unique source name so two shares with the
	/// same display name never read each other's file.
	private func provider(for bytes: Data, name: String) throws -> NSItemProvider {
		let source = try write(bytes, name: "source-\(UUID().uuidString).tmp")
		let provider = NSItemProvider()
		provider.suggestedName = name
		provider.registerDataRepresentation(
			forTypeIdentifier: UTType.fileURL.identifier,
			visibility: .all
		) { completion in
			completion(source.dataRepresentation, nil)
			return nil
		}
		return provider
	}

	private func publishedShare(id: String, providers: [NSItemProvider]) async throws -> [String: Any] {
		let item = NSExtensionItem()
		item.attachments = providers
		return try await publishedShare(items: [item], id: id)
	}

	private func publishedShare(items: [NSExtensionItem], id: String) async throws -> [String: Any] {
		_ = try await stageShare(items: items, in: container, id: id)
		let data = try Data(contentsOf: container.appendingPathComponent("\(sharePrefix)\(id).json"))
		return try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [String: Any])
	}

	private func fileRecords(of share: [String: Any]) throws -> [[String: Any]] {
		try XCTUnwrap(share["files"] as? [[String: Any]])
	}

	private func fileExists(_ relativePath: String) -> Bool {
		FileManager.default.fileExists(atPath: container.appendingPathComponent(relativePath).path)
	}
}
