import AppWireTypes
import Testing
@testable import EvenerCore

// Translated from appwire-client/typescript/sendQueueGate.test.ts (the base
// matrix, the browser recovery matrix, and the precedence rows),
// sendQueueAvailability.test.ts and submitRouting.test.ts.

private func caps(send: Bool, queue: Bool, steer: Bool = false, interrupt: Bool = false) -> ThreadCapabilities {
    var capabilities = ThreadCapabilities()
    capabilities.send = send
    capabilities.queue = queue
    capabilities.steer = steer
    capabilities.interrupt = interrupt
    return capabilities
}

private let idleSnapshot = [ThreadStatusValue.idle, ThreadStatusValue.awaiting, ThreadStatusValue.warning, ThreadStatusValue.systemError]
private let activeStatuses = [ThreadStatusValue.active]
private let notLoaded = [ThreadStatusValue.notLoaded]
private let terminal = [ThreadStatusValue.ended, ThreadStatusValue.closed]
private let restart = [ThreadStatusValue.restartRequired]
private let unknown = ["futureStatus"]
private let anyNonRestart = idleSnapshot + activeStatuses + notLoaded + terminal + unknown

struct BaseRow: Sendable, CustomTestStringConvertible {
    let statusType: String
    let send: Bool
    let queue: Bool
    let pending: Bool
    let browser: SendQueueAction
    let nativeOnline: SendQueueAction
    let nativeOffline: SendQueueAction

    var testDescription: String {
        "\(statusType) send=\(send) queue=\(queue) pending=\(pending)"
    }
}

private func rows(
    _ statuses: [String],
    _ table: [(Bool, Bool, Bool, SendQueueAction, SendQueueAction, SendQueueAction)]
) -> [BaseRow] {
    statuses.flatMap { status in
        table.map { BaseRow(statusType: status, send: $0.0, queue: $0.1, pending: $0.2, browser: $0.3, nativeOnline: $0.4, nativeOffline: $0.5) }
    }
}

// The 48 literal rows of the reference's base matrix: (send, queue,
// pending) -> browser, native online, native offline.
private let baseMatrixRows: [BaseRow] =
    rows(idleSnapshot, [
        (true, true, true, .queue, .queue, .queue),
        (true, true, false, .send, .send, .queue),
        (true, false, true, .none, .none, .none),
        (true, false, false, .send, .send, .none),
        (false, true, true, .queue, .queue, .queue),
        (false, true, false, .send, .none, .queue),
        (false, false, true, .none, .none, .none),
        (false, false, false, .send, .none, .none),
    ])
    + rows(activeStatuses, [
        (true, true, true, .queue, .queue, .queue),
        (true, true, false, .queue, .queue, .queue),
        (true, false, true, .none, .none, .none),
        (true, false, false, .none, .none, .none),
        (false, true, true, .queue, .queue, .queue),
        (false, true, false, .queue, .queue, .queue),
        (false, false, true, .none, .none, .none),
        (false, false, false, .none, .none, .none),
    ])
    + rows(notLoaded, [
        (true, true, true, .queue, .queue, .queue),
        (true, true, false, .send, .resume, .resume),
        (true, false, true, .queue, .queue, .queue),
        (true, false, false, .send, .resume, .resume),
        (false, true, true, .queue, .queue, .queue),
        (false, true, false, .send, .none, .none),
        (false, false, true, .queue, .queue, .queue),
        (false, false, false, .send, .none, .none),
    ])
    + rows(terminal, [
        (true, true, true, .queue, .queue, .queue),
        (true, true, false, .send, .resume, .resume),
        (true, false, true, .queue, .queue, .queue),
        (true, false, false, .send, .resume, .resume),
        (false, true, true, .queue, .queue, .queue),
        (false, true, false, .none, .none, .none),
        (false, false, true, .queue, .queue, .queue),
        (false, false, false, .none, .none, .none),
    ])
    + rows(restart, [
        (true, true, true, .none, .none, .none),
        (true, true, false, .none, .none, .none),
        (true, false, true, .none, .none, .none),
        (true, false, false, .none, .none, .none),
        (false, true, true, .none, .none, .none),
        (false, true, false, .none, .none, .none),
        (false, false, true, .none, .none, .none),
        (false, false, false, .none, .none, .none),
    ])
    + rows(unknown, [
        (true, true, true, .queue, .queue, .queue),
        (true, true, false, .send, .send, .queue),
        (true, false, true, .queue, .queue, .queue),
        (true, false, false, .send, .send, .queue),
        (false, true, true, .queue, .queue, .queue),
        (false, true, false, .send, .none, .queue),
        (false, false, true, .queue, .queue, .queue),
        (false, false, false, .send, .none, .queue),
    ])

struct SendQueueGateTests {
    private func action(_ row: BaseRow, connected: Bool, recovery: SendQueueRecovery = .none, policy: SendQueuePolicy) -> SendQueueAction {
        sendQueueGate(
            statusType: row.statusType,
            capabilities: caps(send: row.send, queue: row.queue),
            hasPendingSend: row.pending,
            connected: connected,
            recovery: recovery,
            policy: policy
        ).action
    }

    @Test(arguments: baseMatrixRows)
    func baseMatrix(_ row: BaseRow) {
        #expect(action(row, connected: true, policy: .browser) == row.browser)
        #expect(action(row, connected: true, policy: .native) == row.nativeOnline)
        #expect(action(row, connected: false, policy: .native) == row.nativeOffline)
    }

    @Test func theBaseMatrixHasEveryRow() {
        #expect(baseMatrixRows.count == 4 * 8 + 8 + 8 + 2 * 8 + 8 + 8)
    }

    @Test(arguments: anyNonRestart)
    func browserRecoveryFacesHoldForEveryNonRestartStatus(_ status: String) {
        for send in [true, false] {
            for queue in [true, false] {
                for pending in [true, false] {
                    for connected in [true, false] {
                        func decide(_ recovery: SendQueueRecovery) -> SendQueueAction {
                            sendQueueGate(
                                statusType: status, capabilities: caps(send: send, queue: queue),
                                hasPendingSend: pending, connected: connected, recovery: recovery, policy: .browser
                            ).action
                        }
                        #expect(decide(.blocked) == .none)
                        #expect(decide(.sendResumes) == .send)
                        #expect(decide(.foldedResume) == (pending ? .none : .send))
                    }
                }
            }
        }
    }

    @Test(arguments: anyNonRestart)
    func nativeExplicitResumeResumesFirstThenQueuesWhereItCan(_ status: String) {
        for send in [true, false] {
            for queue in [true, false] {
                for connected in [true, false] {
                    let first = sendQueueGate(
                        statusType: status, capabilities: caps(send: send, queue: queue),
                        hasPendingSend: false, connected: connected, recovery: .explicitResume, policy: .native
                    )
                    #expect(first == SendQueueDecision(.resume, .resume))
                    let behind = sendQueueGate(
                        statusType: status, capabilities: caps(send: send, queue: queue),
                        hasPendingSend: true, connected: connected, recovery: .explicitResume, policy: .native
                    )
                    // The reference's literal rows: queue when the harness can,
                    // and a live or active session without a queue seam
                    // offers nothing.
                    let liveOrActive = (idleSnapshot + activeStatuses).contains(status)
                    let expected = queue || !liveOrActive ? SendQueueDecision(.queue, .queue) : SendQueueDecision(.none, .queueUnavailable)
                    #expect(behind == expected)
                }
            }
        }
    }

    @Test(arguments: anyNonRestart)
    func nativeSendResumesFirstThenQueuesBehindItsOwnResumeWhereItCan(_ status: String) {
        for send in [true, false] {
            for queue in [true, false] {
                for connected in [true, false] {
                    let first = sendQueueGate(
                        statusType: status, capabilities: caps(send: send, queue: queue),
                        hasPendingSend: false, connected: connected, recovery: .sendResumes, policy: .native
                    )
                    #expect(first == SendQueueDecision(.send, .recoverySend))
                    // A second Send behind this phone's own resume-and-send
                    // would be a second turn/start the daemon refuses.
                    let behind = sendQueueGate(
                        statusType: status, capabilities: caps(send: send, queue: queue),
                        hasPendingSend: true, connected: connected, recovery: .sendResumes, policy: .native
                    )
                    let liveOrActive = (idleSnapshot + activeStatuses).contains(status)
                    let expected = queue || !liveOrActive ? SendQueueDecision(.queue, .queue) : SendQueueDecision(.none, .queueUnavailable)
                    #expect(behind == expected)
                }
            }
        }
    }

    @Test func restartRequiredWinsOverEveryRecoveryFaceAndConnectivity() {
        for recovery in [SendQueueRecovery.none, .blocked, .sendResumes, .foldedResume, .explicitResume] {
            for connected in [true, false] {
                let decision = sendQueueGate(
                    statusType: ThreadStatusValue.restartRequired, capabilities: caps(send: true, queue: true),
                    hasPendingSend: false, connected: connected, recovery: recovery, policy: .native
                )
                #expect(decision == SendQueueDecision(.none, .restartRequired))
            }
        }
    }

    @Test func eachRefusalNamesItsReason() {
        func decide(_ status: String, send: Bool, queue: Bool, pending: Bool, connected: Bool, policy: SendQueuePolicy = .native) -> SendQueueDecision {
            sendQueueGate(statusType: status, capabilities: caps(send: send, queue: queue), hasPendingSend: pending, connected: connected, recovery: .none, policy: policy)
        }
        #expect(decide(ThreadStatusValue.idle, send: true, queue: false, pending: false, connected: true) == SendQueueDecision(.send, .plainSend))
        #expect(decide(ThreadStatusValue.idle, send: false, queue: false, pending: false, connected: true) == SendQueueDecision(.none, .sendUnavailable))
        #expect(decide(ThreadStatusValue.active, send: false, queue: false, pending: false, connected: true) == SendQueueDecision(.none, .noAction))
        #expect(decide(ThreadStatusValue.idle, send: true, queue: false, pending: false, connected: false) == SendQueueDecision(.none, .offlineNoQueue))
        #expect(decide(ThreadStatusValue.closed, send: false, queue: false, pending: false, connected: false) == SendQueueDecision(.none, .sendUnavailable))
        #expect(decide(ThreadStatusValue.closed, send: true, queue: false, pending: false, connected: true, policy: .browser) == SendQueueDecision(.send, .shutDownSend))
        #expect(
            sendQueueGate(statusType: ThreadStatusValue.idle, capabilities: caps(send: true, queue: true), hasPendingSend: true, connected: true, recovery: .foldedResume, policy: .browser)
                == SendQueueDecision(.none, .pendingSendInFlight)
        )
    }
}

struct SendQueueAvailabilityTests {
    @Test func activeAloneQueuesWhateverSendSays() {
        let availability = SendQueueAvailability(statusType: ThreadStatusValue.active, capabilities: caps(send: true, queue: true), hasPendingSend: false)
        #expect(!availability.canSend && availability.canQueue)
    }

    @Test func aPendingSendQueuesTheNextMessageOnALiveSnapshotWithAQueueSeam() {
        #expect(SendQueueAvailability(statusType: ThreadStatusValue.idle, capabilities: caps(send: true, queue: true), hasPendingSend: true).canQueue)
        let noSeam = SendQueueAvailability(statusType: ThreadStatusValue.idle, capabilities: caps(send: true, queue: false), hasPendingSend: true)
        #expect(!noSeam.canQueue && !noSeam.canSend)
        // A cold stub's queue bit is not a daemon's answer.
        #expect(SendQueueAvailability(statusType: ThreadStatusValue.notLoaded, capabilities: caps(send: true, queue: false), hasPendingSend: true).canQueue)
    }

    @Test func anEndedSessionHoldsNothingUnlessASendIsPending() {
        for status in [ThreadStatusValue.ended, ThreadStatusValue.closed] {
            let idle = SendQueueAvailability(statusType: status, capabilities: caps(send: true, queue: true), hasPendingSend: false)
            #expect(!idle.canSend && !idle.canQueue)
            #expect(SendQueueAvailability(statusType: status, capabilities: caps(send: true, queue: true), hasPendingSend: true).canQueue)
        }
    }

    @Test func anIncompatibleDaemonTakesNothingEvenWithAnOutstandingSend() {
        let availability = SendQueueAvailability(statusType: ThreadStatusValue.restartRequired, capabilities: caps(send: true, queue: true), hasPendingSend: true)
        #expect(!availability.canSend && !availability.canQueue)
    }
}

struct SessionControlsTests {
    @Test func aRunningTurnOnACapableHarnessOffersStopSteerDrainAndQueueNotSend() {
        let controls = SessionControls(statusType: ThreadStatusValue.active, capabilities: caps(send: true, queue: true, steer: true, interrupt: true), queueDepth: 0)
        #expect(controls.stop && controls.steer && controls.drain && controls.queue)
        #expect(!controls.send && !controls.drainQueue)
        #expect(controls.reasons[.send] == .turnRunning)
        #expect(controls.reasons[.drainQueue] == .queueEmpty)
    }

    @Test func anIdleSessionOffersSendWithNoActiveTurnAsEveryOtherReason() {
        let controls = SessionControls(statusType: ThreadStatusValue.idle, capabilities: caps(send: true, queue: true, steer: true, interrupt: true), queueDepth: 0)
        #expect(controls.send)
        for control in [SessionControls.Control.stop, .steer, .drain, .drainQueue, .queue] {
            #expect(controls.reasons[control] == .noActiveTurn)
        }
    }

    @Test func aQueueParkedByStopMakesDrainAvailableAndNothingElse() {
        let controls = SessionControls(statusType: ThreadStatusValue.idle, capabilities: caps(send: false, queue: true, steer: true, interrupt: true), queueDepth: 2)
        #expect(controls.drain && controls.drainQueue)
        #expect(!controls.stop && !controls.steer && !controls.queue && !controls.send)
    }

    @Test func aHarnessWithoutSteerNamesTheCapabilityNotTheStatus() {
        let controls = SessionControls(statusType: ThreadStatusValue.active, capabilities: caps(send: true, queue: true, steer: false, interrupt: false), queueDepth: 0)
        #expect(controls.reasons[.steer] == .steerUnavailable)
        #expect(controls.reasons[.drain] == .steerUnavailable)
        #expect(controls.reasons[.stop] == .stopUnavailable)
    }

    @Test func awaitingWithAQueueIsTheAskBoundaryNotAParkedQueue() {
        let controls = SessionControls(statusType: ThreadStatusValue.awaiting, capabilities: caps(send: true, queue: true, steer: true), queueDepth: 1)
        #expect(!controls.drain)
        #expect(controls.reasons[.drain] == .noActiveTurn)
    }
}

struct SteerRouteTests {
    @Test func steerRoutes() {
        #expect(SteerRoute(hasText: true, hasAttachments: false, hasSkills: false, queueDepth: 0) == .steer)
        #expect(SteerRoute(hasText: false, hasAttachments: false, hasSkills: false, queueDepth: 1) == .drain)
        #expect(SteerRoute(hasText: true, hasAttachments: false, hasSkills: false, queueDepth: 1) == .drain)
        #expect(SteerRoute(hasText: false, hasAttachments: true, hasSkills: false, queueDepth: 0) == .drain)
        #expect(SteerRoute(hasText: false, hasAttachments: false, hasSkills: false, queueDepth: 0) == .none)
        #expect(SteerRoute(hasText: false, hasAttachments: false, hasSkills: true, queueDepth: 0) == .steer)
    }
}

struct ComposerActionsTests {
    private func actions(status: String, text: Bool, queueDepth: Int = 0, connected: Bool = true) -> ComposerActions {
        ComposerActions(
            statusType: status,
            capabilities: caps(send: status != ThreadStatusValue.active, queue: true, steer: true, interrupt: true),
            queueDepth: queueDepth,
            hasPendingSend: false,
            connected: connected,
            recovery: .none,
            policy: .native,
            hasText: text,
            hasAttachments: false,
            hasSkills: false
        )
    }

    @Test func idleWithTextSends() {
        let idle = actions(status: ThreadStatusValue.idle, text: true)
        #expect(idle.primary == .send)
        #expect(idle.sendDecision.action == .send)
        #expect(idle.send.isAvailable)
        #expect(idle.steer == .unavailable(.control(.noActiveTurn)))
        #expect(idle.stop == .unavailable(.noActiveTurn))
    }

    @Test func workingWithAnEmptyDraftOffersStop() {
        let working = actions(status: ThreadStatusValue.active, text: false)
        #expect(working.primary == .stop)
        #expect(working.stop.isAvailable)
        #expect(working.send == .unavailable(.nothingToSend))
        #expect(working.steer == .unavailable(.nothingToSteer))
    }

    @Test func workingWithTextQueuesAndOffersSteer() {
        let working = actions(status: ThreadStatusValue.active, text: true)
        #expect(working.primary == .send)
        #expect(working.sendDecision.action == .queue)
        #expect(working.steerRoute == .steer)
        #expect(working.steer.isAvailable)
    }

    @Test func steerBecomesDrainWhenTheQueueHoldsAnything() {
        let working = actions(status: ThreadStatusValue.active, text: true, queueDepth: 2)
        #expect(working.steerRoute == .drain)
        #expect(working.steer.isAvailable)
    }

    @Test func aRefusedSendCarriesTheGatesReason() {
        let restarting = actions(status: ThreadStatusValue.restartRequired, text: true)
        #expect(restarting.send == .unavailable(.gate(.restartRequired)))
    }
}
