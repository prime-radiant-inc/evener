import EvenerCore
import Foundation
import Glibc
import HubPairing
import SimScheduler

/// Answers the simulator's requests, one at a time, on the one thread
/// everything runs on.
@MainActor
final class Host {
    /// Jobs one request may run before the app counts as looping.
    private static let jobLimit: UInt64 = 200_000

    private let folder: String
    private var phones: [String: Phone] = [:]
    private var boots: [String: Int] = [:]
    private var profiles: [String: Profile] = [:]
    /// The running apps by the name of the folder each sees.
    private var devices: [Substring: Device] = [:]
    private var nextFolder = 0
    private var effects: [JSON] = []
    private var uncaught: [JSON] = []
    /// Dies after this many more jobs.
    private var jobsBeforeCrash: [String: UInt64] = [:]
    private var jobs: UInt64 = 0

    init(folder: String) {
        self.folder = folder
        mkdir(folder, 0o700)
        SimStorage.admits = { [prefix = folder.utf8.count + 1] path in
            try MainActor.assumeIsolated {
                guard path.utf8.count > prefix else { return true }
                let name = path.dropFirst(prefix).prefix { $0 != "/" }
                return try self.devices[name]?.admitsChange(to: path) ?? false
            }
        }
    }

    func serve() {
        guard let input = fdopen(STDIN_FILENO, "r"), let output = fdopen(STDOUT_FILENO, "w") else { return }
        var line: UnsafeMutablePointer<CChar>?
        var capacity = 0
        var out: [UInt8] = []
        while true {
            let count = getline(&line, &capacity, input)
            guard count > 0, let line else { break }
            let response = line.withMemoryRebound(to: UInt8.self, capacity: count) { bytes in
                answer(UnsafeBufferPointer(start: bytes, count: count))
            }
            out.removeAll(keepingCapacity: true)
            response.write(to: &out)
            out.append(0x0a)
            fwrite(out, 1, out.count, output)
            fflush(output)
        }
        forget()
        try? FileManager.default.removeItem(atPath: folder)
    }

    private struct BadRequest: Error {
        let message: String
        init(_ message: String) { self.message = message }
    }

    private func answer(_ line: UnsafeBufferPointer<UInt8>) -> JSON {
        effects = []
        uncaught = []
        jobs = 0
        var members: [(String, JSON)]
        var phone: Phone?
        do {
            let request = try JSON(reading: line)
            let result = try handle(request)
            members = [("ok", true)]
            if let result { members.append(("result", result)) }
            if let client = request["client"]?.string {
                phone = phones[client]
                if phone?.device.alive == false {
                    members.append(("crashed", true))
                    remove(client)
                    phone = nil
                }
            }
        } catch let error as BadRequest {
            members = [("ok", false), ("error", .string(error.message))]
        } catch {
            members = [("ok", false), ("error", "bad request line")]
        }
        members.append(("effects", .array(effects)))
        let due = phone?.device.nextTimer
        members.append(("nextTimer", due.map { $0 % 1000 == 0 ? .int($0 / 1000) : .double(Double($0) / 1000) } ?? .null))
        members.append(("uncaught", .array(uncaught)))
        if let phone, !phone.ended.isEmpty {
            members.append(("acts", .array(phone.ended)))
            phone.ended = []
        }
        members.append(("tasks", .int(Int(jobs))))
        return .object(members)
    }

    private func handle(_ request: JSON) throws -> JSON? {
        switch request["op"]?.string {
        case "hello":
            return [
                "kind": "ios", "version": 1,
                "code": .string(ProcessInfo.processInfo.environment["DST_CLIENT_CODE"] ?? ""),
                "capabilities": [
                    "start", "open", "leave", "send", "steer", "draft", "stop", "answer", "edit-pending",
                    "remove-pending", "retry-pending", "steer-pending", "steer-queue", "approve", "deny", "clear",
                    "fork", "retry-turn", "model", "effort", "goal", "compact", "stop-helper", "rename", "archive", "end",
                    "delete", "pin", "unpin", "favorite", "load-older", "expand", "new-session",
                    "arm-tasks", "arm-writes", "background-refresh",
                ],
            ]
        case "reset":
            forget()
            guard let seed = request["seed"]?.string else {
                throw BadRequest("the seed is a string, because a JSON number holds only 53 bits of it")
            }
            let order = request["options"]?["order"]?.string ?? "seeded"
            sim_scheduler_reset(UInt64(seed) ?? fingerprint(seed), order != "fifo")
            return nil
        case "storage":
            let name = request["profile"]?.string ?? ""
            guard let fault = StorageFault(rawValue: request["fault"]?.string ?? "none") else {
                throw BadRequest("unknown fault")
            }
            let profile = profile(name)
            profile.fault = fault
            profile.writesBeforeFault = request["after"]?.int ?? 0
            defer { profile.struck = false }
            return ["struck": .bool(profile.struck)]
        case "boot": return try boot(request)
        case let op:
            guard let client = request["client"]?.string, let phone = phones[client] else {
                throw BadRequest("no client \(request["client"]?.string ?? "")")
            }
            if let now = request["now"]?.number {
                let time = microseconds(now)
                guard time >= phone.device.time else { throw BadRequest("time runs backwards for \(client)") }
                phone.device.advance(to: time)
            }
            return try handle(op ?? "", request, phone, client)
        }
    }

    private func handle(_ op: String, _ request: JSON, _ phone: Phone, _ client: String) throws -> JSON? {
        let device = phone.device
        var result: (() -> JSON)?
        switch op {
        case "kill":
            // An app iOS has suspended ends without another instruction.
            if request["mode"]?.string == "close", !device.frozen {
                phone.setVisible(false)
                settle(phone)
            }
            remove(client)
            return nil
        case "advance": break
        case "visibility":
            switch request["state"]?.string {
            case "visible": phone.setVisible(true)
            case "hidden": phone.setVisible(false)
            case "frozen":
                if !device.frozen {
                    phone.setVisible(false)
                    settle(phone)
                }
                device.frozen = true
            case "offline": device.setOffline(true)
            case "online": device.setOffline(false)
            case "refresh":
                let taken = phone.refreshInBackground()
                result = { ["taken": .bool(taken)] }
            default: throw BadRequest("unknown visibility")
            }
        case "ws":
            let known = device.deliver(
                socketEvent: request["event"]?.string ?? "", conn: request["conn"]?.string ?? "",
                data: request["data"]?.string, status: request["status"]?.int)
            if !known { result = { ["delivered": false] } }
        case "http":
            let known = device.deliver(response: response(request), req: request["req"]?.string ?? "")
            if !known { result = { ["delivered": false] } }
        case "act":
            result = phone.act(request["action"] ?? .null)
        case "view":
            result = { phone.view() }
        case "arm":
            if let writes = request["crashAfterWrites"]?.int { device.writesBeforeCrash = writes }
            jobsBeforeCrash[client] = request["crashAfterTasks"]?.int.map { UInt64(max(0, $0)) }
            return nil
        default: throw BadRequest("unknown op \(op)")
        }
        settle(phone)
        return device.alive ? result?() : nil
    }

    private func response(_ request: JSON) -> Result<Response, HubHTTPError> {
        if let error = request["error"], !error.isNull, error.string != "" { return .failure(.unreachable) }
        var headers: [String: String] = [:]
        if case .object(let members)? = request["headers"] {
            for (name, value) in members { headers[name.lowercased()] = value.string }
        }
        return .success(Response(
            status: request["status"]?.int ?? 200, headers: headers,
            body: Data(base64Encoded: request["body"]?.string ?? "") ?? Data()))
    }

    // MARK: Lives

    private func boot(_ request: JSON) throws -> JSON? {
        guard let client = request["client"]?.string else { throw BadRequest("no client") }
        guard phones[client] == nil else { throw BadRequest("client \(client) is running; kill it first") }
        let profile = profile(request["profile"]?.string ?? client)
        guard profile.owner == nil else { throw BadRequest("a phone runs one copy of the app at a time") }
        let credential: HubCredential
        do {
            let url = URL(string: request["url"]?.string ?? "")
            credential = try HubCredential(
                address: [url?.scheme, url?.host()].compactMap { $0 }.joined(separator: "://")
                    + (url?.port.map { ":\($0)" } ?? ""),
                token: request["token"]?.string ?? "")
        } catch { throw BadRequest("not a hub address or token: \(error)") }
        let boot = (boots[client] ?? 0) + 1
        boots[client] = boot
        nextFolder += 1
        let name = "app-\(nextFolder)"
        let device = Device(
            id: client, boot: boot, profile: profile, root: folder + "/" + name,
            now: microseconds(request["now"]?.number ?? 0)
        ) { [unowned self] effect in MainActor.assumeIsolated { effects.append(effect) } }
        devices[Substring(name)] = device
        let phone = Phone(device: device, credential: credential)
        phones[client] = phone
        settle(phone)
        return nil
    }

    private func profile(_ name: String) -> Profile {
        if let profile = profiles[name] { return profile }
        nextFolder += 1
        let profile = Profile(folder: folder + "/profile-\(nextFolder)")
        profiles[name] = profile
        return profile
    }

    /// Ends an app at once. What its tasks still do goes nowhere.
    private func remove(_ client: String) {
        guard let phone = phones.removeValue(forKey: client) else { return }
        jobsBeforeCrash[client] = nil
        phone.device.die()
        phone.tearDown()
        for _ in 0..<4 {
            let ran = sim_scheduler_drain(Self.jobLimit)
            phone.device.cancelWaits()
            if ran == 0, sim_scheduler_ready() == 0 { break }
        }
        let name = phone.device.root.split(separator: "/").last!
        devices[name] = nil
        try? FileManager.default.removeItem(atPath: phone.device.root)
    }

    private func forget() {
        for client in phones.keys.sorted() { remove(client) }
        for profile in profiles.values { try? FileManager.default.removeItem(atPath: profile.folder) }
        profiles = [:]
        boots = [:]
        nextFolder = 0
    }

    // MARK: Running

    /// Runs the app until nothing is left to do at this instant: its jobs,
    /// its due timers, and what its screen and the person looking at it do
    /// in answer.
    private func settle(_ phone: Phone) {
        defer {
            let sleeps = sim_scheduler_take_sleeps()
            if sleeps > 0 { uncaught.append(.string("\(sleeps) tasks slept on a clock the host does not run")) }
        }
        let device = phone.device
        while device.alive {
            let allowed = min(Self.jobLimit - min(jobs, Self.jobLimit), jobsBeforeCrash[device.id] ?? .max)
            let ran = sim_scheduler_drain(allowed)
            jobs += ran
            if let left = jobsBeforeCrash[device.id] {
                jobsBeforeCrash[device.id] = left - ran
                if left == ran {
                    device.die()
                    return
                }
            }
            if jobs >= Self.jobLimit {
                uncaught.append(.string("livelock: more than \(Self.jobLimit) jobs at one instant"))
                return
            }
            if device.fireDueTimers() || phone.update() { continue }
            if sim_scheduler_ready() == 0 { return }
        }
    }

    private func microseconds(_ milliseconds: Double) -> Int { Int((milliseconds * 1000).rounded()) }

    /// A seed for a name that is not a number.
    private func fingerprint(_ text: String) -> UInt64 {
        text.utf8.reduce(0xcbf2_9ce4_8422_2325) { ($0 ^ UInt64($1)) &* 0x100_0000_01b3 }
    }
}
