import AppWireTypes
import HubPairing
import SwiftUI
import Testing
import UIKit
@testable import EvenerCore
@testable import EvenerUI

/// A message steered into a running turn draws as any other the person
/// sent: the steer leaves nothing under the bubble.
@MainActor
struct SteeredMessageTests {
    private static let text = "Write the receiver signing guide."

    /// The bubble of a message the person sent, steered or not, as wide as
    /// a phone's words.
    private func bubble(steered: Bool) throws -> some View {
        let app = AppModel(dependencies: AppDependencies(
            credentials: InMemoryHubCredentialStore(), keyValues: InMemoryKeyValueStore(),
            persistence: InMemoryPersistence(), http: URLSessionHubHTTPClient(),
            client: ClientInfo(name: "evener-ios-tests", version: "1")))
        return PersonBubble(
            message: UserMessage(
                files: [], inherited: false, text: Self.text, actor: nil,
                transcriptEntryIndex: nil, steered: steered))
            .frame(width: 330)
            .environment(app)
    }

    @Test func aSteeredMessageDrawsAsAnyOtherThePersonSent() throws {
        let plain = try drawnPicture(of: bubble(steered: false))
        let steered = try drawnPicture(of: bubble(steered: true))
        // The bubble itself, so the two pictures cannot match by both being empty.
        try #require(holdsInk(plain))
        #expect(steered.pngData() == plain.pngData())
    }

    /// Whether `picture` holds any ink at all.
    private func holdsInk(_ picture: UIImage) -> Bool {
        guard let image = picture.cgImage,
              let data = image.dataProvider?.data, let bytes = CFDataGetBytePtr(data) else { return false }
        for index in stride(from: 3, to: image.width * image.height * 4, by: 4) where bytes[index] > 0 {
            return true
        }
        return false
    }
}
