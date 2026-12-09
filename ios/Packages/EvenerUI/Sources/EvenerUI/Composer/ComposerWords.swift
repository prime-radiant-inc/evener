import EvenerCore
import SwiftUI

/// What the composer has to say above itself, as the fact behind the words,
/// so a change of fact can be told from a redraw.
enum ComposerNoticeKind: Hashable {
    case loading
    case problem(ComposerProblem)
    case earlierCopy(EarlierCopyDelivery)
    /// Send is unavailable for this reason.
    case blocked(SendQueueReason)
    case unsupported(ComposerActions.UnsupportedInput)
}

/// The composer's words, in one place.
enum ComposerWords {
    // MARK: The field and its action

    /// The placeholder says what Send will do with what is typed.
    static func placeholder(_ action: SendQueueAction) -> Text {
        switch action {
        case .queue:
            Text("Queue a message", comment: "Placeholder of the composer while the agent works: a message will wait for the turn to end.")
        case .resume:
            Text("Message to resume", comment: "Placeholder of the composer for a session that is shut down: a message starts it again.")
        case .send, .none:
            Text("Message", comment: "Placeholder of the composer's text field.")
        }
    }

    static func sendTitle(_ action: SendQueueAction) -> LocalizedStringResource {
        switch action {
        case .queue:
            LocalizedStringResource("Queue message", comment: "The composer's send button while the agent works: the message waits for the turn to end.")
        case .resume:
            LocalizedStringResource("Send and resume", comment: "The composer's send button for a session that is shut down.")
        case .send, .none:
            LocalizedStringResource("Send", comment: "The composer's send button.")
        }
    }

    /// Why Send is dimmed, for VoiceOver.
    static func sendHint(
        _ send: ComposerActions.Availability<ComposerActions.SendBlock>, preparing: Bool
    ) -> Text {
        if preparing {
            return Text("Waits for the attachment to be ready", comment: "VoiceOver hint on a dimmed Send: an attachment is still being read.")
        }
        switch send {
        case .available:
            return Text(verbatim: "")
        case .unavailable(.nothingToSend):
            return Text("Write a message first", comment: "VoiceOver hint on a dimmed Send: the draft is empty.")
        case .unavailable(.gate(let reason)):
            return Text(blocked(reason))
        case .unavailable(.unsupported(let input)):
            return Text(unsupported(input))
        }
    }

    // MARK: The line above the composer

    static func notice(_ kind: ComposerNoticeKind) -> LocalizedStringResource {
        switch kind {
        case .loading:
            LocalizedStringResource(
                "Still loading this session", comment: "Above the composer: input waits for the session's first read.")
        case .problem(let problem): self.problem(problem)
        case .earlierCopy(let delivery): earlierCopy(delivery)
        case .blocked(let reason): blocked(reason)
        case .unsupported(let input): unsupported(input)
        }
    }

    private static func unsupported(_ input: ComposerActions.UnsupportedInput) -> LocalizedStringResource {
        switch input {
        case .file: "This session can’t receive files. Remove the file to send the rest."
        case .attachments:
            "This harness accepts only text. Remove the attachments to send the rest."
        case .skill: "This session can’t use the selected skill. Remove it to send the rest."
        case .command: "This session can’t run the selected command. Remove it to send the rest."
        }
    }

    static func problem(_ problem: ComposerProblem) -> LocalizedStringResource {
        switch problem {
        case .attachment(.tooMany, _):
            LocalizedStringResource(
                "A message carries up to \(AttachmentLimits.maxAttachments) attachments",
                comment: "Above the composer: an attachment was refused because the draft is full.")
        case .attachment(.tooLarge, .image):
            LocalizedStringResource(
                "That image is over \(megabytes(AttachmentLimits.maxImageBytes)) even after resizing",
                comment: "Above the composer: an image was refused for its size. The placeholder is a size like 8 MB.")
        case .attachment(.tooLarge, .file):
            LocalizedStringResource(
                "That file is over \(megabytes(AttachmentLimits.maxFileBytes))",
                comment: "Above the composer: a file was refused for its size. The placeholder is a size like 20 MB.")
        case .attachment(.totalFileTooLarge, _):
            LocalizedStringResource(
                "The files in one message can total \(megabytes(AttachmentLimits.maxTotalFileBytes))",
                comment: "Above the composer: a file was refused because the draft's files are too large together. The placeholder is a size like 20 MB.")
        case .attachment(.totalTooLarge, _):
            LocalizedStringResource(
                "The attachments in one message can total \(megabytes(AttachmentLimits.maxTotalAttachmentBytes))",
                comment: "Above the composer: an attachment was refused because the draft's attachments are too large together. The placeholder is a size like 64 MB.")
        case .unreadable(.image):
            LocalizedStringResource("Couldn't read that image", comment: "Above the composer: a picked image could not be opened.")
        case .unreadable(.file):
            LocalizedStringResource("Couldn't read that file", comment: "Above the composer: a picked file could not be opened.")
        case .draftNotSaved:
            LocalizedStringResource(
                "Couldn't save your draft on this iPhone", comment: "Above the composer: the draft could not be stored.")
        case .notReady:
            LocalizedStringResource(
                "Still loading this session", comment: "Above the composer: a message cannot be sent before the session has been read.")
        }
    }

    private static func earlierCopy(_ delivery: EarlierCopyDelivery) -> LocalizedStringResource {
        switch delivery {
        case .uncertain:
            LocalizedStringResource(
                "An earlier copy of this message may have been delivered",
                comment: "Above the composer: the draft holds a message the hub refused, and it is not known whether the first attempt arrived.")
        case .delivered:
            LocalizedStringResource(
                "An earlier copy of this message was delivered",
                comment: "Above the composer: the draft holds a message the hub refused, and the first attempt did arrive.")
        }
    }

    /// Why the send gate offers nothing.
    private static func blocked(_ reason: SendQueueReason) -> LocalizedStringResource {
        switch reason {
        case .restartRequired:
            LocalizedStringResource(
                "This session needs a restart before it can take a message",
                comment: "Above the composer: why a message cannot be sent.")
        case .recoveryFenced:
            LocalizedStringResource(
                "This session is recovering and can't take a message yet",
                comment: "Above the composer: why a message cannot be sent.")
        case .pendingSendInFlight:
            LocalizedStringResource(
                "Your last message is still on its way", comment: "Above the composer: why a message cannot be sent yet.")
        case .queueUnavailable:
            LocalizedStringResource(
                "This session can't queue a message while it works",
                comment: "Above the composer: why a message cannot be sent.")
        case .offlineNoQueue:
            LocalizedStringResource(
                "Couldn't reach the hub, and this session can't hold a message until it is back",
                comment: "Above the composer: why a message cannot be sent while the hub is out of reach.")
        case .sendUnavailable, .noAction, .plainSend, .shutDownSend, .resumeFolded, .recoverySend, .queue, .resume:
            LocalizedStringResource(
                "This session can't take a message right now", comment: "Above the composer: why a message cannot be sent.")
        }
    }

    /// The gate's reasons that are worth saying to an empty draft: the
    /// session can take nothing at all. Being momentarily busy is not.
    static func saidToAnEmptyDraft(_ reason: SendQueueReason) -> Bool {
        switch reason {
        case .restartRequired, .recoveryFenced, .sendUnavailable, .queueUnavailable, .offlineNoQueue: true
        case .pendingSendInFlight, .noAction, .plainSend, .shutDownSend, .resumeFolded, .recoverySend, .queue, .resume:
            false
        }
    }

    private static func megabytes(_ bytes: Int) -> String {
        Int64(bytes).formatted(.byteCount(style: .binary, allowedUnits: .mb))
    }
}
