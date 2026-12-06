import CoreImage
import XCTest

final class ClientPairingTests: EvenerUITestCase {
    func testApproveReceiverAfterComparingInvitationCodes() throws {
        launch("-demo", "-sheet", "settings")
        scrolledTo("settings.pairClient").tap()
        tap("pairClient.create")
        waitFor("pairClient.qr")
        shot("pair-client-invitation")
        let pixels = try XCTUnwrap(app.screenshot().image.cgImage)
        let context = CIContext(options: [.useSoftwareRenderer: true])
        let decoder = try XCTUnwrap(CIDetector(ofType: CIDetectorTypeQRCode, context: context,
                                               options: [CIDetectorAccuracy: CIDetectorAccuracyHigh]))
        let codes = decoder.features(in: CIImage(cgImage: pixels)).compactMap { ($0 as? CIQRCodeFeature)?.messageString }
        XCTAssertTrue(codes.contains { $0.hasPrefix("EVENER-INVITE1:45564931") })
        let approve = scrolledTo("pairClient.approve")
        shot("pair-client-compare")
        approve.tap()
        waitFor("pairClient.approved")
    }
}
