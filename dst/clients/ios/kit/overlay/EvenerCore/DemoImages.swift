import Foundation
import HubPairing

// Replaces Demo/DemoImages.swift, which draws the demo hub's pictures with
// Core Graphics. The client host never runs the demo hub.

enum DemoImageRecipe {
    case terminal(lines: [String])
}

extension DemoWorld {
    func addImage(_ recipe: DemoImageRecipe, at path: String) {
        imageRecipes[path] = recipe
    }

    func image(at path: String) -> Data? { images[path] }
}

struct DemoHTTPClient: HubHTTPClient {
    let hub: DemoHub

    func send(_ request: HubHTTPRequest, responseLimit: Int) async throws(HubHTTPError) -> HubHTTPResponse {
        try await hub.answer(request, responseLimit: responseLimit)
    }
}
