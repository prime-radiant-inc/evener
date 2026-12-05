import EvenerDesign
import SwiftUI

/// A piece of third-party code linked into the app, and the terms it ships
/// under.
///
/// The list includes dependencies linked into the application.
struct ThirdPartyCode: Identifiable {
    let name: String
    let version: String
    let source: String
    /// The kind of license, for the list.
    let license: LocalizedStringResource
    /// What the terms ask to be reproduced, as the dependency's own files
    /// say it, each split into paragraphs once.
    let documents: [LicenseDocument]

    var id: String { name }

    static let all: [ThirdPartyCode] = [
        ThirdPartyCode(
            name: "HighlightSwift", version: "1.2.0", source: "github.com/appstefan/HighlightSwift",
            license: LocalizedStringResource("MIT License"),
            documents: [LicenseDocument(file: "LICENSE.md", text: LicenseTexts.highlightSwift)]),
        ThirdPartyCode(
            name: "highlight.js", version: "11.12.0", source: "github.com/highlightjs/highlight.js",
            license: LocalizedStringResource("BSD 3-Clause License"),
            documents: [LicenseDocument(file: "LICENSE.md", text: LicenseTexts.highlightJS)]),
        ThirdPartyCode(
            name: "swift-markdown", version: "0.9.0", source: "github.com/swiftlang/swift-markdown",
            license: LocalizedStringResource("Apache License 2.0", comment: "The kind of license a library ships under."),
            documents: [
                LicenseDocument(file: "LICENSE.txt", text: LicenseTexts.swiftMarkdownLicense),
                LicenseDocument(file: "NOTICE.txt", text: LicenseTexts.swiftMarkdownNotice),
            ]),
        ThirdPartyCode(
            name: "swift-cmark", version: "0.9.0", source: "github.com/swiftlang/swift-cmark",
            license: LocalizedStringResource(
                "BSD 2-Clause and MIT licenses", comment: "The kinds of license a library ships under."),
            documents: [LicenseDocument(file: "COPYING", text: LicenseTexts.swiftCmarkCopying)]),
        ThirdPartyCode(
            name: "TweetNaCl", version: "20140427", source: "tweetnacl.cr.yp.to",
            license: LocalizedStringResource("Public domain", comment: "A library's code is in the public domain."),
            // TweetNaCl ships no license file. Its authors placed it in the
            // public domain; the vendored copy's README names them.
            documents: []),
    ]
}

/// One license file, as paragraphs to set as text.
struct LicenseDocument: Identifiable {
    let file: String
    let paragraphs: [LicenseParagraph]

    var id: String { file }

    init(file: String, text: String) {
        self.file = file
        paragraphs = LicenseParagraph.split(text)
    }
}

/// A paragraph of a license file, or a rule the file draws between parts.
///
/// License files are wrapped by hand at 80 columns and indented with spaces.
/// On a phone, at any text size, those breaks and indents would fall in the
/// middle of the screen's own lines, so each paragraph's lines are joined
/// and wrapped by the screen instead. Every word stays, in order; only the
/// line breaks and the spaces at the start of a line change. A line that
/// starts a list item (`* `) keeps its own line.
enum LicenseParagraph: Hashable {
    case text(String)
    case rule

    static func split(_ text: String) -> [LicenseParagraph] {
        var paragraphs: [LicenseParagraph] = []
        var lines: [Substring] = []
        func finish() {
            guard !lines.isEmpty else { return }
            // A block set far in from the margin is a title centered by
            // hand, whose lines are meant to stand one under another.
            let isTitle = lines.allSatisfy { $0.prefix(while: \.isWhitespace).count >= titleIndent }
            var joined = ""
            for line in lines {
                let words = line.trimmingCharacters(in: .whitespaces)
                if !joined.isEmpty { joined += isTitle || words.hasPrefix("* ") ? "\n" : " " }
                joined += words
            }
            paragraphs.append(.text(joined))
            lines = []
        }
        for line in text.split(separator: "\n", omittingEmptySubsequences: false) {
            let words = line.trimmingCharacters(in: .whitespaces)
            if words.isEmpty {
                finish()
            } else if words.count >= 3, words.allSatisfy({ $0 == "-" || $0 == "=" }) {
                finish()
                paragraphs.append(.rule)
            } else {
                lines.append(line)
            }
        }
        finish()
        return paragraphs
    }

    /// Deeper than any list or clause in the files shipped; only centered
    /// titles start this far in.
    private static let titleIndent = 20
}

/// The third-party code the app ships, each opening onto its license.
struct AcknowledgementsList: View {
    var body: some View {
        PaperForm {
            Section {
                ForEach(ThirdPartyCode.all) { code in
                    NavigationLink {
                        LicensePage(code: code)
                    } label: {
                        VStack(alignment: .leading, spacing: 2) {
                            Text(verbatim: code.name)
                                .textStyle(.rowTitle)
                                .foregroundStyle(Theme.ink)
                            Text(code.license)
                                .textStyle(.supporting)
                                .foregroundStyle(Theme.inkSecondary)
                        }
                        .padding(.vertical, 2)
                        .accessibilityElement(children: .combine)
                    }
                    .accessibilityIdentifier("settings.acknowledgement.\(code.name)")
                }
            } footer: {
                Text("Evener is built on this code from other people, used under the terms shown with each.",
                     comment: "Footer of the list of third-party code the app uses.")
                    .settingsCaption()
            }
        }
        .navigationTitle(Text("Acknowledgements", comment: "Title of the list of third-party code the app uses."))
        .toolbarTitleDisplayMode(.inline)
        .accessibilityIdentifier("settings.acknowledgements.list")
    }
}

/// One dependency's terms: where it comes from, then each of its license
/// files in full.
private struct LicensePage: View {
    let code: ThirdPartyCode

    var body: some View {
        ScrollView {
            LazyVStack(alignment: .leading, spacing: 0) {
                VStack(alignment: .leading, spacing: 6) {
                    Text(verbatim: code.name)
                        .textStyle(.largeTitle)
                        .foregroundStyle(Theme.ink)
                        .accessibilityAddTraits(.isHeader)
                    Text(verbatim: "\(code.source) · \(code.version)")
                        .textStyle(.code)
                        .foregroundStyle(Theme.inkTertiary)
                        .textSelection(.enabled)
                }
                .padding(.bottom, 24)
                if code.documents.isEmpty {
                    LicenseText(Text(
                        "TweetNaCl, by Bernstein, van Gastel, Janssen, Lange, Schwabe and Smetsers, is in the public domain. It carries no license terms to reproduce.",
                        comment: "Acknowledgement of TweetNaCl, which has no license file. The names are its authors."))
                    .accessibilityIdentifier("settings.license.end")
                }
                ForEach(code.documents) { document in
                    Text(verbatim: document.file)
                        .textStyle(.code)
                        .fontWeight(.semibold)
                        .foregroundStyle(Theme.inkSecondary)
                        .padding(.top, document.id == code.documents.first?.id ? 0 : 20)
                        .padding(.bottom, 10)
                        .accessibilityAddTraits(.isHeader)
                    ForEach(Array(document.paragraphs.enumerated()), id: \.offset) { index, paragraph in
                        let isEnd = document.id == code.documents.last?.id && index == document.paragraphs.count - 1
                        Group {
                            switch paragraph {
                            case .text(let words):
                                LicenseText(Text(verbatim: words))
                            case .rule:
                                Hairline()
                                    .padding(.vertical, 12)
                            }
                        }
                        // The last words of the terms, so a test can tell the
                        // page reaches its end.
                        .accessibilityIdentifier(isEnd ? "settings.license.end" : "")
                    }
                }
            }
            .padding(.horizontal, Metrics.pageMargin)
            .padding(.vertical, 20)
            .frame(maxWidth: 640, alignment: .leading)
            .frame(maxWidth: .infinity)
        }
        .background(Theme.paper, ignoresSafeAreaEdges: .all)
        .navigationTitle(Text(verbatim: code.name))
        .toolbarTitleDisplayMode(.inline)
        .accessibilityIdentifier("settings.license")
    }
}

private struct LicenseText: View {
    let text: Text

    init(_ text: Text) {
        self.text = text
    }

    var body: some View {
        text
            .textStyle(.supporting)
            .foregroundStyle(Theme.inkSecondary)
            .fixedSize(horizontal: false, vertical: true)
            .textSelection(.enabled)
            .padding(.bottom, 10)
    }
}
