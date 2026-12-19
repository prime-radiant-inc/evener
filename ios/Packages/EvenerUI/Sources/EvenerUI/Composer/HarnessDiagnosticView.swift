import AppWireTypes
import EvenerDesign
import SwiftUI

/// Why a harness failed to launch: the hub's headline and next step, then
/// the hub's full report behind a closed disclosure, because the report can
/// carry the harness's own output. The report is one selectable block of
/// the hub's text; the disclosure is absent when the hub sent none.
struct HarnessDiagnosticView: View {
    let diagnostic: HarnessDiagnostic
    let text: String?

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            Text(verbatim: diagnostic.headline)
                .textStyle(.supporting)
                .foregroundStyle(Theme.ink)
            Text(verbatim: diagnostic.nextStep)
                .textStyle(.supporting)
                .foregroundStyle(Theme.inkSecondary)
            if let text, !text.isEmpty {
                DisclosureGroup {
                    Text(verbatim: text)
                        .textStyle(.code)
                        .textSelection(.enabled)
                } label: {
                    Text("Diagnostics", comment: "Opens the hub's full report on why a harness failed to launch.")
                        .textStyle(.supporting)
                }
                .accessibilityIdentifier("harness.diagnostic.details")
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("harness.diagnostic")
    }
}
