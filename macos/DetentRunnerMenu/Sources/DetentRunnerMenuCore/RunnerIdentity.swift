import Foundation

public struct RunnerIdentity: Equatable, Sendable {
    public let hubBaseURL: URL
    public let organizationID: String
    public let runnerID: String
    public let machineID: String
    public let credential: String
    public let sourcePath: String

    public init(
        hubBaseURL: URL,
        organizationID: String,
        runnerID: String,
        machineID: String,
        credential: String,
        sourcePath: String
    ) {
        self.hubBaseURL = hubBaseURL
        self.organizationID = organizationID
        self.runnerID = runnerID
        self.machineID = machineID
        self.credential = credential
        self.sourcePath = sourcePath
    }

    public var routingURL: URL {
        hubBaseURL
            .appendingPathComponent("api")
            .appendingPathComponent("v2")
            .appendingPathComponent("organizations")
            .appendingPathComponent(organizationID)
            .appendingPathComponent("runners")
            .appendingPathComponent(runnerID)
            .appendingPathComponent("routing")
    }

    public var selfStateURL: URL {
        hubBaseURL
            .appendingPathComponent("api")
            .appendingPathComponent("v2")
            .appendingPathComponent("organizations")
            .appendingPathComponent(organizationID)
            .appendingPathComponent("runners")
            .appendingPathComponent(runnerID)
            .appendingPathComponent("state")
    }
}

public enum RunnerIdentityError: Error, Equatable, LocalizedError {
    case notFound([String])
    case invalidFile(String)
    case invalidHubURL(String)

    public var errorDescription: String? {
        switch self {
        case .notFound:
            return "Runner identity file not found. Run `detent hub runner register` on this Mac."
        case .invalidFile(let reason):
            return "Runner identity is invalid: \(reason)"
        case .invalidHubURL(let reason):
            return "Runner Hub URL is invalid: \(reason)"
        }
    }
}

private struct RawIdentityFile: Decodable {
    struct IdentityBody: Decodable {
        let runnerID: String
        let machineID: String
        let organizationID: String?

        enum CodingKeys: String, CodingKey {
            case runnerID = "runner_id"
            case machineID = "machine_id"
            case organizationID = "organization_id"
        }
    }

    let schema: Int
    let hubURL: String
    let identity: IdentityBody
    let credential: String

    enum CodingKeys: String, CodingKey {
        case schema
        case hubURL = "hub_url"
        case identity
        case credential
    }
}

public enum RunnerIdentityLoader {
    public static func defaultCandidatePaths(
        homeDirectory: String = NSHomeDirectory(),
        environment: [String: String] = ProcessInfo.processInfo.environment,
        arguments: [String] = CommandLine.arguments
    ) -> [String] {
        var candidates: [String] = []

        if let argIdentity = flagValue("--identity-file", in: arguments), !argIdentity.isEmpty {
            candidates.append(expandTilde(argIdentity, home: homeDirectory))
        }
        if let argConfig = flagValue("--config", in: arguments), !argConfig.isEmpty {
            let expanded = expandTilde(argConfig, home: homeDirectory)
            if let fromConfig = parseIdentityFile(fromGlobalConfigAt: expanded) {
                candidates.append(expandTilde(fromConfig, home: homeDirectory))
            }
            candidates.append(
                URL(fileURLWithPath: expanded).deletingLastPathComponent().appendingPathComponent("identity.json").path
            )
        }
        if let envIdentity = environment["DETENT_RUNNER_IDENTITY_FILE"], !envIdentity.isEmpty {
            candidates.append(expandTilde(envIdentity, home: homeDirectory))
        }
        if let envConfig = environment["DETENT_RUNNER_CONFIG"], !envConfig.isEmpty {
            let expanded = expandTilde(envConfig, home: homeDirectory)
            if let fromConfig = parseIdentityFile(fromGlobalConfigAt: expanded) {
                candidates.append(expandTilde(fromConfig, home: homeDirectory))
            }
            candidates.append(
                URL(fileURLWithPath: expanded).deletingLastPathComponent().appendingPathComponent("identity.json").path
            )
        }

        let defaultConfigPath = "\(homeDirectory)/.config/detent-runner/global.yaml"
        if let fromDefaultConfig = parseIdentityFile(fromGlobalConfigAt: defaultConfigPath) {
            candidates.append(expandTilde(fromDefaultConfig, home: homeDirectory))
        }
        candidates.append("\(homeDirectory)/.config/detent-runner/identity.json")
        candidates.append("\(homeDirectory)/Library/Application Support/detent/runner/identity.json")

        var seen = Set<String>()
        return candidates.filter { seen.insert($0).inserted }
    }

    public static func loadFirstAvailable(
        candidatePaths: [String],
        fileManager: FileManager = .default
    ) throws -> RunnerIdentity {
        for path in candidatePaths {
            if fileManager.fileExists(atPath: path) {
                return try load(fromPath: path)
            }
        }
        throw RunnerIdentityError.notFound(candidatePaths)
    }

    public static func load(fromPath path: String) throws -> RunnerIdentity {
        let url = URL(fileURLWithPath: path)
        let data: Data
        do {
            data = try Data(contentsOf: url)
        } catch {
            throw RunnerIdentityError.invalidFile("cannot read \(path)")
        }
        return try parse(data: data, sourcePath: path)
    }

    public static func parse(data: Data, sourcePath: String) throws -> RunnerIdentity {
        let raw: RawIdentityFile
        do {
            raw = try JSONDecoder().decode(RawIdentityFile.self, from: data)
        } catch {
            throw RunnerIdentityError.invalidFile("malformed JSON")
        }
        guard raw.schema == 1 else {
            throw RunnerIdentityError.invalidFile("unsupported schema \(raw.schema)")
        }
        let runnerID = raw.identity.runnerID.trimmingCharacters(in: .whitespacesAndNewlines)
        let machineID = raw.identity.machineID.trimmingCharacters(in: .whitespacesAndNewlines)
        let credential = raw.credential.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !runnerID.isEmpty, !machineID.isEmpty, !credential.isEmpty else {
            throw RunnerIdentityError.invalidFile("missing runner_id, machine_id, or credential")
        }

        let (baseURL, orgFromURL) = try normalizeHubURL(raw.hubURL)
        let orgID = (raw.identity.organizationID ?? orgFromURL ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        guard !orgID.isEmpty else {
            throw RunnerIdentityError.invalidFile("missing organization_id")
        }
        return RunnerIdentity(
            hubBaseURL: baseURL,
            organizationID: orgID,
            runnerID: runnerID,
            machineID: machineID,
            credential: credential,
            sourcePath: sourcePath
        )
    }

    public static func normalizeHubURL(_ rawURL: String) throws -> (URL, String?) {
        let trimmed = rawURL.trimmingCharacters(in: .whitespacesAndNewlines).trimmingCharacters(in: CharacterSet(charactersIn: "/"))
        guard var components = URLComponents(string: trimmed),
              let scheme = components.scheme?.lowercased(),
              let host = components.host, !host.isEmpty,
              components.user == nil,
              components.query == nil,
              components.fragment == nil else {
            throw RunnerIdentityError.invalidHubURL("must be an absolute HTTPS URL")
        }
        let isLoopback = host == "localhost" || host == "127.0.0.1" || host == "::1"
        guard scheme == "https" || (scheme == "http" && isLoopback) else {
            throw RunnerIdentityError.invalidHubURL("HTTPS is required except on loopback")
        }

        var pathSegments = components.path.split(separator: "/").map(String.init)
        var extractedOrg: String?
        if pathSegments.count >= 2, pathSegments[pathSegments.count - 2] == "organizations" {
            extractedOrg = pathSegments.last
            pathSegments.removeLast(2)
        }
        components.path = pathSegments.isEmpty ? "" : "/" + pathSegments.joined(separator: "/")
        guard let normalized = components.url else {
            throw RunnerIdentityError.invalidHubURL("could not normalize URL")
        }
        return (normalized, extractedOrg)
    }

    public static func parseIdentityFile(fromGlobalConfigAt path: String) -> String? {
        guard let text = try? String(contentsOfFile: path, encoding: .utf8) else {
            return nil
        }
        return parseIdentityFile(fromGlobalConfigText: text)
    }

    public static func parseIdentityFile(fromGlobalConfigText text: String) -> String? {
        for line in text.split(whereSeparator: \.isNewline) {
            let trimmed = line.trimmingCharacters(in: .whitespaces)
            if trimmed.hasPrefix("#") {
                continue
            }
            guard trimmed.hasPrefix("identity_file:") else {
                continue
            }
            var value = String(trimmed.dropFirst("identity_file:".count)).trimmingCharacters(in: .whitespaces)
            if (value.hasPrefix("\"") && value.hasSuffix("\"")) || (value.hasPrefix("'") && value.hasSuffix("'")) {
                value = String(value.dropFirst().dropLast())
            }
            if !value.isEmpty {
                return value
            }
        }
        return nil
    }

    private static func flagValue(_ flag: String, in arguments: [String]) -> String? {
        for (index, arg) in arguments.enumerated() {
            if arg == flag, index + 1 < arguments.count {
                return arguments[index + 1]
            }
            if arg.hasPrefix(flag + "=") {
                return String(arg.dropFirst(flag.count + 1))
            }
        }
        return nil
    }

    private static func expandTilde(_ path: String, home: String) -> String {
        if path == "~" {
            return home
        }
        if path.hasPrefix("~/") {
            return home + String(path.dropFirst())
        }
        return path
    }
}
