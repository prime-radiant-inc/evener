import AppWireTypes
import Observation

/// An OAuth flow belongs to the endpoint that issued it. The hub reports when
/// a code expires or when a changed endpoint requires a fresh sign-in.
@MainActor @Observable
public final class ProviderSignIn {
    public enum Step: Equatable {
        case device(AuthDeviceStartResponse)
        case redirect(AuthLoginStartResponse)
        case authorized(AuthStatusResponse?)
        case expired
    }

    public private(set) var step: Step?
    private var revision = 0

    public init() {}

    public var device: AuthDeviceStartResponse? { if case .device(let value) = step { value } else { nil } }
    public var redirect: AuthLoginStartResponse? { if case .redirect(let value) = step { value } else { nil } }

    public func cancel() {
        revision += 1
        step = nil
    }

    public func start(on settings: HostSettings, provider: String) async throws {
        revision += 1
        let attempt = revision
        do {
            let device = try await settings.call(.evenerAuthDeviceStart, AuthDeviceStartParams(provider: provider))
            try Task.checkCancellation()
            guard revision == attempt else { return }
            if device.fallback {
                let redirect = try await settings.call(.evenerAuthLoginStart, AuthLoginStartParams(provider: provider))
                try Task.checkCancellation()
                if revision == attempt { step = .redirect(redirect) }
            } else {
                step = .device(device)
            }
        } catch {
            if revision == attempt && !Task.isCancelled { step = nil }
            throw error
        }
    }

    public func poll(on settings: HostSettings, provider: String, clock: any SessionClock = SystemSessionClock()) async throws {
        guard let device else { return }
        let attempt = revision
        let interval = device.intervalSeconds > 0 ? device.intervalSeconds : 5
        while revision == attempt {
            try await clock.sleep(for: .seconds(interval))
            guard revision == attempt else { return }
            if !settings.session.isConnected { continue }
            let response: AuthDevicePollResponse
            do {
                response = try await settings.call(.evenerAuthDevicePoll, AuthDevicePollParams(provider: provider, flowId: device.flowId))
            } catch {
                try Task.checkCancellation()
                guard revision == attempt else { return }
                if !settings.session.isConnected { continue }
                step = nil
                throw error
            }
            try Task.checkCancellation()
            guard revision == attempt else { return }
            switch response.state {
            case "authorized": step = .authorized(response.status)
            case "expired": step = .expired
            case "restart": try await start(on: settings, provider: provider)
            default: continue
            }
            return
        }
    }

    public func finish(on settings: HostSettings, provider: String, redirectURL: String) async throws {
        guard let redirect else { return }
        let attempt = revision
        let response = try await settings.call(.evenerAuthLoginComplete, AuthLoginCompleteParams(
            provider: provider, flowId: redirect.flowId, redirectUrl: redirectURL))
        try Task.checkCancellation()
        guard revision == attempt else { return }
        if response.restart { try await start(on: settings, provider: provider) }
        else { step = .authorized(response.status) }
    }
}
