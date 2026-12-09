import Foundation

public enum RunnerVisualState: String, Equatable, Sendable {
    case available
    case busy
    case paused
    case disconnected
}

public enum DesiredDispatchState: String, Equatable, Sendable, Codable {
    case active
    case draining
}

public struct RunnerLeaseSummary: Decodable, Equatable, Sendable {
    public let leaseID: String
    public let workItemID: String
    public let title: String

    enum CodingKeys: String, CodingKey {
        case leaseID = "lease_id"
        case workItemID = "work_item_id"
        case title
    }

    public init(leaseID: String, workItemID: String, title: String) {
        self.leaseID = leaseID
        self.workItemID = workItemID
        self.title = title
    }
}

public struct RunnerUpdateReceiptSummary: Decodable, Equatable, Sendable {
    public let status: String?

    public init(status: String?) {
        self.status = status
    }
}

public struct RunnerUpdateSummary: Decodable, Equatable, Sendable {
    public let pending: Bool?
    public let availableVersion: String?
    public let receipt: RunnerUpdateReceiptSummary?

    enum CodingKeys: String, CodingKey {
        case pending
        case availableVersion = "available_version"
        case receipt
    }

    public init(pending: Bool? = nil, availableVersion: String? = nil, receipt: RunnerUpdateReceiptSummary? = nil) {
        self.pending = pending
        self.availableVersion = availableVersion
        self.receipt = receipt
    }
}

public struct RunnerUpdateRequestSummary: Decodable, Equatable, Sendable {
    public let id: String
    public let version: String
    public let urgent: Bool?

    public init(id: String, version: String, urgent: Bool? = nil) {
        self.id = id
        self.version = version
        self.urgent = urgent
    }
}

public struct RunnerStatus: Decodable, Equatable, Sendable {
    public let runnerID: String
    public let machineID: String
    public let organizationID: String
    public let displayName: String
    public let hostname: String
    public let state: String
    public let health: String
    public let connectionHealth: String
    public let revision: Int64
    public let capacityLimit: Int
    public let reportedCapacity: Int
    public let hostCapacity: Int
    public let used: Int
    public let leases: [RunnerLeaseSummary]
    public let updateRequest: RunnerUpdateRequestSummary?
    public let update: RunnerUpdateSummary?

    enum CodingKeys: String, CodingKey {
        case runnerID = "runner_id"
        case machineID = "machine_id"
        case organizationID = "organization_id"
        case displayName = "display_name"
        case hostname
        case state
        case health
        case connectionHealth = "connection_health"
        case revision
        case capacityLimit = "capacity_limit"
        case reportedCapacity = "reported_capacity"
        case hostCapacity = "host_capacity"
        case used
        case leases
        case updateRequest = "update_request"
        case update
    }

    public init(
        runnerID: String,
        machineID: String,
        organizationID: String,
        displayName: String,
        hostname: String,
        state: String,
        health: String,
        connectionHealth: String,
        revision: Int64,
        capacityLimit: Int,
        reportedCapacity: Int,
        hostCapacity: Int,
        used: Int,
        leases: [RunnerLeaseSummary] = [],
        updateRequest: RunnerUpdateRequestSummary? = nil,
        update: RunnerUpdateSummary? = nil
    ) {
        self.runnerID = runnerID
        self.machineID = machineID
        self.organizationID = organizationID
        self.displayName = displayName
        self.hostname = hostname
        self.state = state
        self.health = health
        self.connectionHealth = connectionHealth
        self.revision = revision
        self.capacityLimit = capacityLimit
        self.reportedCapacity = reportedCapacity
        self.hostCapacity = hostCapacity
        self.used = used
        self.leases = leases
        self.updateRequest = updateRequest
        self.update = update
    }

    public init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        runnerID = try container.decode(String.self, forKey: .runnerID)
        machineID = try container.decodeIfPresent(String.self, forKey: .machineID) ?? ""
        organizationID = try container.decodeIfPresent(String.self, forKey: .organizationID) ?? ""
        displayName = try container.decodeIfPresent(String.self, forKey: .displayName) ?? ""
        hostname = try container.decodeIfPresent(String.self, forKey: .hostname) ?? ""
        state = try container.decodeIfPresent(String.self, forKey: .state) ?? ""
        health = try container.decodeIfPresent(String.self, forKey: .health) ?? ""
        connectionHealth = try container.decodeIfPresent(String.self, forKey: .connectionHealth) ?? ""
        revision = try container.decodeIfPresent(Int64.self, forKey: .revision) ?? 0
        capacityLimit = try container.decodeIfPresent(Int.self, forKey: .capacityLimit) ?? 0
        reportedCapacity = try container.decodeIfPresent(Int.self, forKey: .reportedCapacity) ?? 0
        hostCapacity = try container.decodeIfPresent(Int.self, forKey: .hostCapacity) ?? 0
        used = try container.decodeIfPresent(Int.self, forKey: .used) ?? 0
        leases = try container.decodeIfPresent([RunnerLeaseSummary].self, forKey: .leases) ?? []
        updateRequest = try container.decodeIfPresent(RunnerUpdateRequestSummary.self, forKey: .updateRequest)
        update = try container.decodeIfPresent(RunnerUpdateSummary.self, forKey: .update)
    }

    public var occupiedSlots: Int {
        max(used, leases.count)
    }

    public var configuredSlots: Int {
        if capacityLimit > 0 && reportedCapacity > 0 {
            return min(capacityLimit, reportedCapacity)
        }
        if capacityLimit > 0 {
            return capacityLimit
        }
        if reportedCapacity > 0 {
            return reportedCapacity
        }
        return max(hostCapacity, 0)
    }

    public var preferredName: String {
        let trimmedDisplay = displayName.trimmingCharacters(in: .whitespacesAndNewlines)
        if !trimmedDisplay.isEmpty {
            return trimmedDisplay
        }
        let trimmedHost = hostname.trimmingCharacters(in: .whitespacesAndNewlines)
        if !trimmedHost.isEmpty {
            return trimmedHost
        }
        return runnerID
    }

    public var isHubDisconnectedHealth: Bool {
        let h = health.lowercased()
        let ch = connectionHealth.lowercased()
        return h == "offline" || h == "revoked" || h == "expired" || ch == "offline" || ch == "revoked" || ch == "expired"
    }

    public var isDisabledByOperator: Bool {
        state.lowercased() == "disabled"
    }

    public var isDraining: Bool {
        state.lowercased() == "draining"
    }

    public var visualState: RunnerVisualState {
        if isHubDisconnectedHealth {
            return .disconnected
        }
        if isDraining || isDisabledByOperator {
            return .paused
        }
        if occupiedSlots > 0 {
            return .busy
        }
        return .available
    }
}
