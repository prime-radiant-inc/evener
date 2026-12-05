import AppWireTypes

// String values the wire carries in fields AppWireTypes types as plain
// `String` (ThreadItem.type, Turn.status, ThreadStatus.type, servedFrom,
// ThreadModelRetryParams.errorClass): the values the reference client
// (appwire-client/typescript) compares against, collected here so no other
// file spells one. Each takes its value from AppWireTypes where Go declares a
// constant; the rest Go only writes inline, and each cites where.
enum ThreadWireValues {
    /// ThreadItem.type values. Go writes these inline:
    /// appwire/history_content.go:182-191 and appwire/paging.go:156. No hub
    /// sends "warning": the client folds a `warning` notification into an item
    /// of that type, as appwire-client/typescript/reducer.ts:627 does.
    enum ItemType {
        static let agentMessage = "agentMessage"
        static let reasoning = "reasoning"
        static let commandExecution = "commandExecution"
        static let warning = "warning"
    }

    /// Turn.status and ThreadItem.status values.
    enum Status {
        static let inProgress = TurnStatus.inProgress
        static let completed = TurnStatus.completed
    }

    /// ThreadStatus.type values.
    enum ThreadStatusType {
        static let active = AppWireTypes.ThreadStatusType.active
    }

    /// The `servedFrom` serving fact's values. Go writes these inline:
    /// appwire/types_history_serving.go:85-88.
    enum ServedFrom {
        static let liveDaemon = "live-daemon"
        static let savedIndex = "saved-index"
    }

    /// ThreadModelRetryParams.errorClass values. Go writes this inline:
    /// llm/errorkind.go:66 (ErrorKind.String).
    enum RetryErrorClass {
        static let quotaExceeded = "quota_exceeded"
    }

    /// The items a model call produces (MODEL_OUTPUT_ITEM_TYPES): their
    /// recorded arrival is what ends a pending retry's wait.
    static let modelOutputItemTypes: Set<String> = [
        ItemType.agentMessage, ItemType.reasoning, ItemType.commandExecution,
    ]
}
