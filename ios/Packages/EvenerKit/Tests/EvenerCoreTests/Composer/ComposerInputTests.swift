import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

// Translated from appwire-client/typescript/composerInput.test.ts,
// attachmentMarkers.test.ts, attachmentLimits.test.ts and
// mobile-native/src/nativeImagePicker.test.ts. The marker translation is the
// wire text the model reads, so its exact form is asserted.

private func image(_ marker: Int, name: String? = nil) -> ComposerAttachment {
    ComposerAttachment(marker: marker, kind: .image, mediaType: "image/png", data: Data([1, 2, 3]), name: name)
}

private func file(_ marker: Int, name: String?) -> ComposerAttachment {
    ComposerAttachment(marker: marker, kind: .file, mediaType: "text/csv", data: Data([1, 2, 3]), name: name)
}

struct AttachmentMarkerTests {
    @Test func translatesAMarkerToProseNamingTheStagedAttachment() {
        #expect(ComposerInput.translateAttachmentMarkers("[image 1]Describe the attached image", attachments: [image(1, name: "shot.png")])
            == "(attached image 1: shot.png)Describe the attached image")
    }

    @Test func omitsTheNameClauseWhenTheAttachmentHasNoName() {
        #expect(ComposerInput.translateAttachmentMarkers("look: [image 1]", attachments: [image(1)]) == "look: (attached image 1)")
        #expect(ComposerInput.translateAttachmentMarkers("[file 2]", attachments: [file(2, name: nil)]) == "(attached file 2)")
    }

    @Test func markerlessTextComesBackByteForByte() {
        let original = "  keep\n  every\n\n  byte  "
        #expect(ComposerInput.translateAttachmentMarkers(original, attachments: [image(1, name: "shot.png")]) == original)
    }

    @Test func aMarkerWithNoStagedAttachmentStaysVerbatim() {
        #expect(ComposerInput.translateAttachmentMarkers("[image 1]hi", attachments: []) == "[image 1]hi")
        #expect(ComposerInput.translateAttachmentMarkers("[image 1][image 2]", attachments: [image(1, name: "a.png")])
            == "(attached image 1: a.png)[image 2]")
    }

    @Test func mapsByMarkerNumberNotPositionAndRepeatsTranslateAlike() {
        let attachments = [image(1, name: "a.png"), image(2, name: "b.png")]
        #expect(ComposerInput.translateAttachmentMarkers("[image 2] then [image 1]", attachments: attachments)
            == "(attached image 2: b.png) then (attached image 1: a.png)")
        #expect(ComposerInput.translateAttachmentMarkers("[image 1] [image 1]", attachments: attachments)
            == "(attached image 1: a.png) (attached image 1: a.png)")
        #expect(ComposerInput.translateAttachmentMarkers("[image 2][image 3]", attachments: [image(3, name: "c.png"), image(2, name: "b.png")])
            == "(attached image 2: b.png)(attached image 3: c.png)")
    }

    @Test func leavesNearMissSyntaxAndOtherKindsAlone() {
        let attachments = [image(1, name: "a.png")]
        for text in ["[image1]", "[ image 1]", "[image 1 ]", "[Image 1]", "[image -1]", "(image 1)"] {
            #expect(ComposerInput.translateAttachmentMarkers(text, attachments: attachments) == text)
        }
        #expect(ComposerInput.translateAttachmentMarkers("[file 1]", attachments: attachments) == "[file 1]")
    }

    @Test func translatesMixedKindsToTheirOwnNames() {
        #expect(ComposerInput.translateAttachmentMarkers("[file 1] and [image 2]", attachments: [file(1, name: "old.csv"), image(2, name: "chart.png")])
            == "(attached file 1: old.csv) and (attached image 2: chart.png)")
    }
}

struct ComposerInputBuildTests {
    @Test func ordersTextThenAttachmentsThenSkillsThenCommands() {
        let input = ComposerInput.build(text: "see [image 1]", attachments: [image(1, name: "one.png"), file(2, name: "  old.csv  ")], skillNames: ["probe"], commandNames: ["probe"])
        typealias Kind = InputItemTypeValue
        #expect(input.map(\.type) == [Kind.text, Kind.image, Kind.file, Kind.skill, Kind.command])
        #expect(input[0].text == "see (attached image 1: one.png)")
        #expect(input[1].metadata == [Kind.markerMetadataKey: "1"])
        #expect(input[1].data == Data([1, 2, 3]))
        #expect(input[1].name == "one.png")
        #expect(input[2].name == "old.csv")
        #expect(input[2].metadata == [Kind.markerMetadataKey: "2"])
    }

    @Test func aBlankFileNameFallsBackAndBlankTextIsOmitted() {
        let input = ComposerInput.build(text: "  \n ", attachments: [file(1, name: "   ")])
        #expect(input.map(\.type) == [InputItemTypeValue.file])
        #expect(input[0].name == "file")
    }

    @Test func skillAndCommandNamesAreTrimmedDedupedAndKeptApart() {
        let input = ComposerInput.build(text: "DATA_318", skillNames: [" pkg:probe ", "", "pkg:probe", "pkg:other"], commandNames: [" probe ", "", "probe", "pkg:probe"])
        #expect(input.filter { $0.type == InputItemTypeValue.skill }.map(\.name) == ["pkg:probe", "pkg:other"])
        #expect(input.filter { $0.type == InputItemTypeValue.command }.map(\.name) == ["probe", "pkg:probe"])
    }

    @Test func repeatedInlineReferencesKeepTheirWireOffsetsAfterAttachmentTranslation() {
        let prefix = "🧪 (attached image 1: one.png) "
        let input = ComposerInput.build(text: "🧪 [image 1] /probe /probe /probe", attachments: [image(1, name: "one.png")],
                                        catalog: [.skill("probe")], mentions: [
                                            InputMention(kind: "skill", name: "probe", offset: 13),
                                            InputMention(kind: "skill", name: "probe", offset: 27),
                                        ])
        #expect(input[0].text == prefix + "/probe /probe /probe")
        #expect(input[0].mentions == [
            InputMention(kind: "skill", name: "probe", offset: prefix.utf16.count),
            InputMention(kind: "skill", name: "probe", offset: (prefix + "/probe /probe ").utf16.count),
        ])
        #expect(input.filter { $0.type == InputItemTypeValue.skill }.map(\.name) == ["probe"])
    }

    @Test func mergeDraftTextAppendsAfterOneBlankLineOrReplacesABlankDraft() {
        #expect(ComposerInput.mergeDraftText("", adding: "queued text") == "queued text")
        #expect(ComposerInput.mergeDraftText("  \n", adding: "queued text") == "queued text")
        #expect(ComposerInput.mergeDraftText("draft  \n\n", adding: "queued text") == "draft\n\nqueued text")
    }
}

struct AttachmentLimitTests {
    typealias Limits = AttachmentLimits

    @Test func pinsTheSharedLimits() {
        #expect(Limits.maxAttachments == 8)
        #expect(Limits.maxImageBytes == 8 * 1024 * 1024)
        #expect(Limits.maxFileBytes == 20 * 1024 * 1024)
        #expect(Limits.maxTotalFileBytes == 20 * 1024 * 1024)
        #expect(Limits.maxTotalAttachmentBytes == 64 * 1024 * 1024)
        #expect(Limits.maxImageSourceBytes == 25 * 1024 * 1024)
        #expect(Limits.maxSourcePixels == 8064 * 6048)
        #expect(Limits.maxImageLongEdge == 2048)
        #expect(Limits.jpegQuality == 0.85)
    }

    @Test func admitsUpToTheCountCapAndChecksCountFirst() {
        #expect(Limits.admissionRejection(mediaType: "image/png", byteCount: 1024, reservedCount: 7) == nil)
        #expect(Limits.admissionRejection(mediaType: "image/png", byteCount: 1024, reservedCount: 8) == .tooMany)
        #expect(Limits.admissionRejection(mediaType: "application/pdf", byteCount: Limits.maxFileBytes + 1, reservedCount: 8) == .tooMany)
    }

    @Test func aRasterIsMeasuredAfterScalingAndAFileAtAdmission() {
        #expect(Limits.admissionRejection(mediaType: "image/jpeg", byteCount: 12 * 1024 * 1024, reservedCount: 0) == nil)
        #expect(Limits.admissionRejection(mediaType: "image/jpeg", byteCount: Limits.maxImageSourceBytes, reservedCount: 0) == nil)
        #expect(Limits.admissionRejection(mediaType: "image/jpeg", byteCount: Limits.maxImageSourceBytes + 1, reservedCount: 0) == .tooLarge)
        #expect(Limits.admissionRejection(mediaType: "application/pdf", byteCount: Limits.maxFileBytes, reservedCount: 0) == nil)
        #expect(Limits.admissionRejection(mediaType: "application/pdf", byteCount: Limits.maxFileBytes + 1, reservedCount: 0) == .tooLarge)
        #expect(Limits.sizeRejection(byteCount: Limits.maxImageBytes + 1, kind: .image) == .tooLarge)
        #expect(Limits.sizeRejection(byteCount: Limits.maxImageBytes, kind: .image) == nil)
    }

    @Test func runningBudgetsRefuseAFileThatWouldBreakThem() {
        let mib = 1024 * 1024
        #expect(Limits.admissionRejection(mediaType: "text/csv", byteCount: 5 * mib, reservedCount: 0, stagedFileBytes: 15 * mib) == nil)
        #expect(Limits.admissionRejection(mediaType: "text/csv", byteCount: 5 * mib, reservedCount: 0, stagedFileBytes: 15 * mib + 1) == .totalFileTooLarge)
        #expect(Limits.admissionRejection(mediaType: "application/pdf", byteCount: 5 * mib, reservedCount: 0, stagedTotalBytes: 60 * mib) == .totalTooLarge)
        #expect(Limits.admissionRejection(mediaType: "application/pdf", byteCount: 4 * mib, reservedCount: 0, stagedTotalBytes: 60 * mib) == nil)
        #expect(Limits.admissionRejection(mediaType: "image/png", byteCount: 9 * mib, reservedCount: 7, stagedTotalBytes: 60 * mib) == nil)
    }

    @Test func classifiesRastersWithinTheDecodeBoundAsImages() {
        #expect(Limits.classify(mediaType: "image/png", byteCount: 0) == .image)
        #expect(Limits.classify(mediaType: " IMAGE/JPEG ", byteCount: Limits.maxImageSourceBytes) == .image)
        #expect(Limits.classify(mediaType: "image/png", byteCount: Limits.maxImageSourceBytes + 1) == .file)
        for type in ["image/svg+xml", "application/pdf", "", "image/heic"] {
            #expect(Limits.classify(mediaType: type, byteCount: 10) == .file)
        }
    }

    @Test func theWholeSendIsCheckedFailClosed() {
        let mib = 1024 * 1024
        #expect(Limits.capsRejection(Array(repeating: (AttachmentKind.image, Limits.maxImageBytes), count: 8)) == nil)
        #expect(Limits.capsRejection(Array(repeating: (AttachmentKind.file, 1), count: 9)) == .tooMany)
        #expect(Limits.capsRejection([(.image, Limits.maxImageBytes + 1)]) == .tooLarge)
        #expect(Limits.capsRejection([(.file, Limits.maxFileBytes + 1)]) == .tooLarge)
        #expect(Limits.capsRejection([(.file, 11 * mib), (.file, 11 * mib)]) == .totalFileTooLarge)
        #expect(Limits.capsRejection(Array(repeating: (AttachmentKind.image, Limits.maxImageBytes), count: 7) + [(.file, 9 * mib)]) == .totalTooLarge)
    }

    @Test func fitsTheLongEdgeAndRoundsToWholePixels() {
        func fit(_ width: Double, _ height: Double) -> [Int] {
            let fitted = Limits.fitImageDimensions(width: width, height: height)
            return [fitted.width, fitted.height]
        }
        #expect(fit(4032, 3024) == [2048, 1536])
        #expect(fit(3024, 4032) == [1536, 2048])
        #expect(fit(4096, 4096) == [2048, 2048])
        #expect(fit(800, 600) == [800, 600])
        #expect(fit(2048, 1536) == [2048, 1536])
        #expect(fit(0, 0) == [1, 1])
        #expect(fit(-5, 100) == [1, 100])
        #expect(fit(800.4, 600.6) == [800, 601])
        #expect(fit(10000, 1) == [2048, 1])
        #expect(fit(1, 10000) == [1, 2048])
    }
}

struct ImagePreparationTests {
    @Test func aPNGThatFitsGoesAsItIs() {
        #expect(ImagePreparation.decide(width: 1170, height: 2000, byteCount: 900_000, mediaType: "image/png") == .passThrough(mediaType: "image/png"))
        #expect(ImagePreparation.decide(width: 2048, height: 100, byteCount: AttachmentLimits.maxImageBytes, mediaType: "image/png") == .passThrough(mediaType: "image/png"))
    }

    @Test func aLargePNGIsScaledAndReencoded() {
        #expect(ImagePreparation.decide(width: 4096, height: 2048, byteCount: 900_000, mediaType: "image/png")
            == .reencodeJPEG(width: 2048, height: 1024, quality: 0.85, mediaType: "image/jpeg"))
        #expect(ImagePreparation.decide(width: 100, height: 100, byteCount: AttachmentLimits.maxImageBytes + 1, mediaType: "image/png")
            == .reencodeJPEG(width: 100, height: 100, quality: 0.85, mediaType: "image/jpeg"))
    }

    @Test func everyOtherImageIsReencodedAtItsOwnSizeOrScaledDown() {
        #expect(ImagePreparation.decide(width: 800, height: 600, byteCount: 100, mediaType: "image/jpeg")
            == .reencodeJPEG(width: 800, height: 600, quality: 0.85, mediaType: "image/jpeg"))
        #expect(ImagePreparation.decide(width: 3024, height: 4032, byteCount: 3_000_000, mediaType: "image/heic")
            == .reencodeJPEG(width: 1536, height: 2048, quality: 0.85, mediaType: "image/jpeg"))
    }
}
