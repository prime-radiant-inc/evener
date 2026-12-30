#if DEBUG
import SwiftUI

// Invented content the gallery pages share. Everything here is assembled
// from the module's public parts, the way a feature screen would be.

struct QuestionCardSample: View {
    var body: some View {
        NeedsYouCard(
            state: Text(verbatim: "Question"),
            session: Text(verbatim: "Port the transcript reducer"),
            age: Text(verbatim: "2m")
        ) {
            Text(verbatim: "What should happen when a reply gets cut off?")
                .textStyle(.prose)
                .fontWeight(.semibold)
                .foregroundStyle(Theme.ink)
        } actions: {
            VStack(spacing: 8) {
                Button {} label: {
                    Label("Keep the partial reply", systemImage: "checkmark.circle.fill")
                }
                .buttonStyle(OptionButtonStyle(selected: true))
                .accessibilityAddTraits(.isSelected)
                Button {} label: { Text(verbatim: "Discard it") }
                Button {} label: { Text(verbatim: "Something else…") }
            }
            .buttonStyle(.option)
        }
    }
}

struct ApprovalCardSample: View {
    var body: some View {
        NeedsYouCard(
            state: Text(verbatim: "Approval"),
            session: Text(verbatim: "Tighten the pairing errors"),
            age: Text(verbatim: "now")
        ) {
            VStack(alignment: .leading, spacing: 6) {
                Text(verbatim: "Wants to write outside the project.")
                    .textStyle(.supporting)
                    .foregroundStyle(Theme.inkSecondary)
                HStack(alignment: .firstTextBaseline, spacing: 8) {
                    Text(verbatim: "Write")
                        .textStyle(.state)
                    Text(verbatim: "~/Library/Preferences/evener.plist")
                        .textStyle(.code)
                }
                .foregroundStyle(Theme.ink)
            }
        } actions: {
            AdaptiveRow {
                Button {} label: { Text(verbatim: "Deny").frame(maxWidth: .infinity) }
                    .buttonStyle(.quiet)
                Button {} label: { Text(verbatim: "Allow").frame(maxWidth: .infinity) }
                    .buttonStyle(.ink)
            }
        }
    }
}

struct FailedCardSample: View {
    var body: some View {
        NeedsYouCard(
            .failed,
            state: Text(verbatim: "Failed"),
            session: Text(verbatim: "Bisect the flaky drain test"),
            project: Text(verbatim: "evener"),
            age: Text(verbatim: "14m"),
            actionsBesideContent: true
        ) {
            Text(verbatim: "The provider was overloaded three times in a row, and the turn gave up.")
                .textStyle(.supporting)
                .foregroundStyle(Theme.inkSecondary)
        } actions: {
            Button {} label: { Text(verbatim: "Retry") }
                .buttonStyle(.ink)
        }
    }
}

struct WorkingRowSample: View {
    let title: String
    let activity: String
    let detail: String
    let levels: [Double]

    var body: some View {
        // The trace sits beside the title while there is room for both, and
        // under the text once the type needs the full width.
        MarkedRow {
            StatusMark(.working)
        } content: {
            AdaptiveRow(alignment: .firstTextBaseline, spacing: 12) {
                VStack(alignment: .leading, spacing: 2) {
                    Text(verbatim: title)
                        .textStyle(.rowTitle)
                        .foregroundStyle(Theme.ink)
                    Text(verbatim: activity)
                        .textStyle(.supporting)
                        .foregroundStyle(Theme.inkSecondary)
                    Text(verbatim: detail)
                        .textStyle(.caption)
                        .foregroundStyle(Theme.inkTertiary)
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                PulseTrace(levels: levels)
            }
        }
        .padding(.vertical, 12)
    }
}

struct RecentRowSample: View {
    let title: String
    let age: String
    let isUnread: Bool

    var body: some View {
        MarkedRow {
            if isUnread {
                UnreadDot()
            }
        } content: {
            HStack(alignment: .firstTextBaseline, spacing: 12) {
                Text(verbatim: title)
                    .textStyle(.rowTitle)
                    .fontWeight(isUnread ? .semibold : .regular)
                    .foregroundStyle(Theme.ink)
                    .frame(maxWidth: .infinity, alignment: .leading)
                Text(verbatim: age)
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkTertiary)
            }
        }
        .padding(.vertical, 13)
    }
}

struct ProjectRowSample: View {
    let name: String
    let count: Int

    var body: some View {
        MarkedRow {
            Image(systemName: "chevron.right")
                .font(.system(.footnote, design: .default, weight: .semibold))
                .foregroundStyle(Theme.inkTertiary)
        } content: {
            HStack(alignment: .firstTextBaseline, spacing: 8) {
                Text(verbatim: name)
                    .textStyle(.rowTitle)
                    .fontWeight(.regular)
                    .foregroundStyle(Theme.ink)
                    .frame(maxWidth: .infinity, alignment: .leading)
                Text(count, format: .number)
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkTertiary)
            }
        }
        .padding(.vertical, 13)
    }
}

/// The fill extends into the margin so the words align with the reply.
struct PersonBubbleSample: View {
    let text: String

    var body: some View {
        VStack(alignment: .leading, spacing: Space.xs) {
            Label("You", systemImage: "person.fill")
                .textStyle(.groupLabel)
                .foregroundStyle(Theme.inkSecondary)
            Text(verbatim: text)
                .textStyle(.message)
                .accessibilityIdentifier("gallery.message")
        }
        .foregroundStyle(Theme.ink)
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.vertical, Space.s)
        .background {
            RoundedRectangle(cornerRadius: Radius.block, style: .continuous)
                .fill(Theme.selection.opacity(0.35))
                .padding(.horizontal, -Space.s)
        }
    }
}

/// Things that share a line at ordinary text sizes and stack at the
/// accessibility sizes, where a line is too narrow to hold them side by side.
struct AdaptiveRow<Content: View>: View {
    var alignment: VerticalAlignment = .center
    var spacing: CGFloat = 10
    @ViewBuilder let content: Content

    @Environment(\.dynamicTypeSize) private var dynamicTypeSize

    var body: some View {
        let layout = dynamicTypeSize.isAccessibilitySize
            ? AnyLayout(VStackLayout(alignment: .leading, spacing: spacing))
            : AnyLayout(HStackLayout(alignment: alignment, spacing: spacing))
        layout {
            content
        }
    }
}

enum SampleLevels {
    static let busy: [Double] = [0.34, 0.62, 0.45, 0.83, 0.58, 0.95, 0.72]
    static let steady: [Double] = [0, 0.22, 0.46, 0.16, 0.3, 0.52, 0.27]
    static let goneQuiet: [Double] = [0.5, 0.24, 0, 0, 0, 0, 0]
    static let flat: [Double] = [0, 0, 0, 0, 0, 0, 0]
    static let justStarted: [Double] = [0, 0, 0, 0, 0, 0.3, 0.68]
    static let minute: [Double] = [
        0, 0.12, 0.3, 0.2, 0.55, 0.75, 0.4, 0.22, 0, 0, 0.18, 0.5,
        0.85, 1, 0.7, 0.45, 0.3, 0.6, 0.35, 0.2, 0.42, 0.66, 0.9, 0.58,
    ]
}
#endif
