import Foundation

public enum ActionAcknowledgment: Equatable, Sendable {
    case acknowledged(DesiredDispatchState)
    case rejected(DesiredDispatchState, String)
    case unacknowledgedDisconnected(DesiredDispatchState)
    case unknownDisconnected(DesiredDispatchState)

    public var message: String {
        switch self {
        case .acknowledged(.draining):
            return "Hub acknowledged pause"
        case .acknowledged(.active):
            return "Hub acknowledged resume"
        case .rejected(.draining, let reason):
            return "Hub did not pause: \(reason)"
        case .rejected(.active, let reason):
            return "Hub did not resume: \(reason)"
        case .unacknowledgedDisconnected(.draining):
            return "Disconnected: Hub did not acknowledge pause"
        case .unacknowledgedDisconnected(.active):
            return "Disconnected: Hub did not acknowledge resume"
        case .unknownDisconnected(.draining):
            return "Disconnected during pause: Hub acknowledgment unknown"
        case .unknownDisconnected(.active):
            return "Disconnected during resume: Hub acknowledgment unknown"
        }
    }
}

public enum MenuPrimaryAction: Equatable, Sendable {
    case pause(enabled: Bool, title: String)
    case resume(enabled: Bool, title: String)
    case unavailable(title: String)

    public var title: String {
        switch self {
        case .pause(_, let title), .resume(_, let title), .unavailable(let title):
            return title
        }
    }

    public var isEnabled: Bool {
        switch self {
        case .pause(let enabled, _), .resume(let enabled, _):
            return enabled
        case .unavailable:
            return false
        }
    }

    public var targetState: DesiredDispatchState? {
        switch self {
        case .pause:
            return .draining
        case .resume:
            return .active
        case .unavailable:
            return nil
        }
    }
}

public struct MenuPresentation: Equatable, Sendable {
    public let visualState: RunnerVisualState
    public let accessibilityLabel: String
    public let runnerTitle: String
    public let runnerSubtitle: String?
    public let statusLine: String
    public let slotsLine: String
    public let holdNotice: String?
    public let acknowledgmentLine: String?
    public let primaryAction: MenuPrimaryAction
}

@MainActor
public final class RunnerMenuController {
    private let identityProvider: () throws -> RunnerIdentity
    private let hubClient: HubClient
    private let idempotencyKeyGenerator: () -> String
    private var mutationGeneration: UInt64 = 0

    public private(set) var identity: RunnerIdentity?
    public private(set) var lastStatus: RunnerStatus?
    public private(set) var connectionError: String?
    public private(set) var isRequestInFlight: Bool = false
    public private(set) var lastAcknowledgment: ActionAcknowledgment?

    public init(
        identityProvider: @escaping () throws -> RunnerIdentity,
        hubClient: HubClient,
        idempotencyKeyGenerator: @escaping () -> String = { UUID().uuidString }
    ) {
        self.identityProvider = identityProvider
        self.hubClient = hubClient
        self.idempotencyKeyGenerator = idempotencyKeyGenerator
    }

    public func refresh() async -> MenuPresentation {
        let startGeneration = mutationGeneration
        do {
            let loaded = try identityProvider()
            let status = try await hubClient.fetchStatus(identity: loaded)
            guard startGeneration == mutationGeneration else {
                return presentation()
            }
            if let previous = lastStatus, status.revision > 0, previous.revision > 0, status.revision < previous.revision {
                return presentation()
            }
            let previousState = lastStatus?.state.lowercased()
            identity = loaded
            lastStatus = status
            connectionError = nil
            reconcileAcknowledgment(with: status, previousState: previousState)
        } catch let error as RunnerIdentityError {
            guard startGeneration == mutationGeneration else {
                return presentation()
            }
            identity = nil
            lastStatus = nil
            connectionError = error.localizedDescription
        } catch let error as HubClientError {
            guard startGeneration == mutationGeneration else {
                return presentation()
            }
            connectionError = error.localizedDescription
        } catch {
            guard startGeneration == mutationGeneration else {
                return presentation()
            }
            connectionError = error.localizedDescription
        }
        return presentation()
    }

    public func togglePauseResume() async -> MenuPresentation {
        guard !isRequestInFlight else {
            return presentation()
        }
        let currentPresentation = presentation()
        guard let target = currentPresentation.primaryAction.targetState else {
            return presentation()
        }
        if connectionError != nil || lastStatus == nil || lastStatus?.isHubDisconnectedHealth == true {
            mutationGeneration &+= 1
            lastAcknowledgment = .unacknowledgedDisconnected(target)
            return presentation()
        }
        guard let loaded = identity ?? (try? identityProvider()) else {
            mutationGeneration &+= 1
            lastAcknowledgment = .unacknowledgedDisconnected(target)
            return presentation()
        }

        mutationGeneration &+= 1
        isRequestInFlight = true
        let key = idempotencyKeyGenerator()
        do {
            let updated = try await hubClient.setState(
                identity: loaded,
                targetState: target,
                expectedRevision: lastStatus?.revision,
                idempotencyKey: key
            )
            mutationGeneration &+= 1
            lastStatus = updated
            connectionError = nil
            lastAcknowledgment = .acknowledged(target)
        } catch let error as HubClientError {
            mutationGeneration &+= 1
            if error.isConnectionFailure {
                connectionError = error.localizedDescription
                lastAcknowledgment = .unknownDisconnected(target)
            } else {
                lastAcknowledgment = .rejected(target, error.localizedDescription)
            }
        } catch {
            mutationGeneration &+= 1
            connectionError = error.localizedDescription
            lastAcknowledgment = .unknownDisconnected(target)
        }
        isRequestInFlight = false
        return presentation()
    }

    public func presentation() -> MenuPresentation {
        if let status = lastStatus, connectionError == nil {
            let visual = status.visualState
            let runnerTitle = status.preferredName
            let subtitleParts = [status.runnerID, status.hostname].filter { !$0.isEmpty && $0 != runnerTitle }
            let subtitle = subtitleParts.isEmpty ? nil : subtitleParts.joined(separator: " · ")

            let statusLine: String
            switch visual {
            case .available:
                statusLine = "Status: Available"
            case .busy:
                statusLine = "Status: Busy"
            case .paused:
                if status.isDisabledByOperator {
                    statusLine = "Status: Paused (disabled by operator)"
                } else if status.occupiedSlots > 0 {
                    statusLine = "Status: Paused (draining active work)"
                } else {
                    statusLine = "Status: Paused"
                }
            case .disconnected:
                statusLine = "Status: Disconnected (\(status.health.isEmpty ? "offline" : status.health))"
            }

            let slotsLine = "Slots: \(status.occupiedSlots) / \(status.configuredSlots) occupied"

            var holds: [String] = []
            if status.isDisabledByOperator {
                holds.append("Operator hold: disabled by administrator")
            }
            if let updateReq = status.updateRequest {
                holds.append("Update pending: \(updateReq.version)")
            } else if status.update?.pending == true, let availableVersion = status.update?.availableVersion, !availableVersion.isEmpty {
                holds.append("Update pending: \(availableVersion)")
            }
            let holdNotice = holds.isEmpty ? nil : holds.joined(separator: " · ")

            let primaryAction: MenuPrimaryAction
            if status.isDisabledByOperator {
                primaryAction = .unavailable(title: "Disabled by Operator")
            } else if status.isDraining {
                primaryAction = .resume(enabled: !isRequestInFlight, title: "Resume Runner")
            } else {
                primaryAction = .pause(enabled: !isRequestInFlight, title: "Pause Runner")
            }

            return MenuPresentation(
                visualState: visual,
                accessibilityLabel: accessibilityLabel(for: visual),
                runnerTitle: runnerTitle,
                runnerSubtitle: subtitle,
                statusLine: statusLine,
                slotsLine: slotsLine,
                holdNotice: holdNotice,
                acknowledgmentLine: lastAcknowledgment?.message,
                primaryAction: primaryAction
            )
        }

        let runnerTitle = lastStatus?.preferredName ?? identity?.runnerID ?? "This Mac's Runner"
        let subtitle = identity?.runnerID != runnerTitle ? identity?.runnerID : nil
        let slotsLine: String
        if let status = lastStatus {
            slotsLine = "Slots: \(status.occupiedSlots) / \(status.configuredSlots) occupied (last known)"
        } else {
            slotsLine = "Slots: —"
        }
        let reason = connectionError ?? "Cannot reach Hub"
        let action: MenuPrimaryAction
        if let status = lastStatus, !status.isDisabledByOperator {
            action = status.isDraining
                ? .resume(enabled: !isRequestInFlight, title: "Resume Runner")
                : .pause(enabled: !isRequestInFlight, title: "Pause Runner")
        } else {
            action = .unavailable(title: "Pause / Resume Unavailable")
        }

        return MenuPresentation(
            visualState: .disconnected,
            accessibilityLabel: accessibilityLabel(for: .disconnected),
            runnerTitle: runnerTitle,
            runnerSubtitle: subtitle,
            statusLine: "Status: Disconnected (\(reason))",
            slotsLine: slotsLine,
            holdNotice: nil,
            acknowledgmentLine: lastAcknowledgment?.message,
            primaryAction: action
        )
    }

    private func reconcileAcknowledgment(with status: RunnerStatus, previousState: String?) {
        guard let ack = lastAcknowledgment else {
            return
        }
        switch ack {
        case .unknownDisconnected(let desired):
            if status.state.lowercased() == desired.rawValue {
                lastAcknowledgment = .acknowledged(desired)
            } else {
                lastAcknowledgment = .unacknowledgedDisconnected(desired)
            }
        case .acknowledged, .rejected, .unacknowledgedDisconnected:
            if let previousState, previousState != status.state.lowercased() {
                lastAcknowledgment = nil
            }
        }
    }

    private func accessibilityLabel(for state: RunnerVisualState) -> String {
        switch state {
        case .available:
            return "Detent Runner: Available"
        case .busy:
            return "Detent Runner: Busy"
        case .paused:
            return "Detent Runner: Paused"
        case .disconnected:
            return "Detent Runner: Disconnected"
        }
    }
}
