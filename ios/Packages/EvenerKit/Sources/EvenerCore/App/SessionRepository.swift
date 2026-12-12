import AppWireTypes
import Foundation

/// A clone origin identifies a repository. Only known forges have a known web destination.
public struct RepositoryIdentity: Hashable, Sendable {
    private let host: String
    private let port: Int?
    public let name: String

    init?(_ origin: String) {
        let clean = origin.trimmingCharacters(in: .whitespacesAndNewlines).prefix { $0 != "?" && $0 != "#" }
        let path: String
        if let scp = clean.wholeMatch(of: /^[^\/:@\s]+@([^\/:@\s]+):(.+)$/) {
            host = scp.1.lowercased()
            port = nil
            path = String(scp.2)
        } else {
            guard clean.contains("://"), let parts = URLComponents(string: String(clean)), let scheme = parts.scheme?.lowercased(),
                  ["http", "https", "ssh", "git"].contains(scheme), let hostname = parts.host, !hostname.isEmpty else { return nil }
            host = hostname.lowercased()
            port = (scheme == "https" && parts.port == 443) || (scheme == "http" && parts.port == 80) ? nil : parts.port
            path = parts.percentEncodedPath
        }
        var components: [String] = []
        for part in path.split(separator: "/") {
            guard let decoded = part.removingPercentEncoding, ![".", ".."].contains(decoded),
                  decoded.rangeOfCharacter(from: .controlCharacters) == nil, !decoded.contains("/"), !decoded.contains("\\") else { return nil }
            components.append(decoded)
        }
        guard components.count >= 2, var repository = components.popLast() else { return nil }
        if repository.hasSuffix(".git") { repository.removeLast(4) }
        guard !repository.isEmpty, ![".", ".."].contains(repository) else { return nil }
        name = (components + [repository]).joined(separator: "/")
    }

    public var webURL: URL? {
        guard ["github.com", "gitlab.com", "bitbucket.org"].contains(host) else { return nil }
        var parts = URLComponents()
        parts.scheme = "https"
        parts.host = host
        parts.path = "/" + name
        return parts.url
    }
}

public struct SessionGitLocation: Sendable {
    public let branch: String?
    public let repository: RepositoryIdentity?
}

extension ThreadModel {
    /// Only the same repository can supersede a recorded branch. A checkout
    /// that supplies a missing fact must agree with the session's known facts.
    public func gitLocation(checkout: GitHeadResponse? = nil) -> SessionGitLocation {
        let recorded = gitOrigin.flatMap(RepositoryIdentity.init)
        let current = checkout.flatMap { RepositoryIdentity($0.originUrl) }
        let head = checkout?.head.nonEmpty
        let sameRepository = recorded != nil && recorded == current
        let agrees = (gitBranch == nil || gitBranch == head) && (gitOrigin == nil || gitOrigin == checkout?.originUrl || sameRepository)
        return SessionGitLocation(branch: (sameRepository ? head : nil) ?? gitBranch ?? (agrees ? head : nil),
                                  repository: recorded ?? (agrees ? current : nil))
    }
}

public struct SessionRepositoryRequest: Hashable, Sendable {
    fileprivate let ref: String
    fileprivate let session: String
    fileprivate let cwd: String
    fileprivate let generation: Int
}

extension SessionScope {
    public var repositoryRequest: SessionRepositoryRequest? {
        guard ref.hasPrefix("local:"), let model = thread.model, !model.cwd.isEmpty, context.session.isConnected else { return nil }
        let stopped = model.resumeRequired || shutDownStatuses.contains(model.status.type) || model.status.type == ThreadStatusValue.restartRequired
        guard !stopped || model.gitBranch == nil || model.gitOrigin == nil else { return nil }
        return SessionRepositoryRequest(ref: ref, session: model.imageSessionId, cwd: model.cwd, generation: context.session.generation)
    }

    public func readRepository(_ request: SessionRepositoryRequest) async -> GitHeadResponse? {
        guard request == repositoryRequest else { return nil }
        let checkout = try? await context.session.call(.evenerGitHead, GitHeadParams(cwd: request.cwd, includeOrigin: true))
        return request == repositoryRequest ? checkout : nil
    }
}
