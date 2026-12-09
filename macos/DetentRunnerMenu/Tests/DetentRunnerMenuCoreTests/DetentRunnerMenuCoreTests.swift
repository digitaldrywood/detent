import Foundation
import XCTest
@testable import DetentRunnerMenuCore

final class StubTransport: HTTPTransport, @unchecked Sendable {
    private let lock = NSLock()
    private var handlers: [(URLRequest) throws -> HTTPResponseData]
    private(set) var recordedRequests: [URLRequest] = []

    init(handlers: [(URLRequest) throws -> HTTPResponseData]) {
        self.handlers = handlers
    }

    func send(_ request: URLRequest) async throws -> HTTPResponseData {
        let handler = nextHandler(recording: request)
        guard let handler else {
            throw HubClientError.transportFailure("No stub response configured")
        }
        return try handler(request)
    }

    private func nextHandler(recording request: URLRequest) -> ((URLRequest) throws -> HTTPResponseData)? {
        lock.withLock {
            recordedRequests.append(request)
            return handlers.isEmpty ? nil : handlers.removeFirst()
        }
    }
}

final class AsyncStubTransport: HTTPTransport, @unchecked Sendable {
    private let lock = NSLock()
    private var handlers: [(URLRequest) async throws -> HTTPResponseData]

    init(handlers: [(URLRequest) async throws -> HTTPResponseData]) {
        self.handlers = handlers
    }

    func send(_ request: URLRequest) async throws -> HTTPResponseData {
        let handler = nextHandler()
        guard let handler else {
            throw HubClientError.transportFailure("No async stub response configured")
        }
        return try await handler(request)
    }

    private func nextHandler() -> ((URLRequest) async throws -> HTTPResponseData)? {
        lock.withLock {
            handlers.isEmpty ? nil : handlers.removeFirst()
        }
    }
}

final class ContinuationGate: @unchecked Sendable {
    private let lock = NSLock()
    private var parked: CheckedContinuation<HTTPResponseData, Error>?
    private var waiter: CheckedContinuation<Void, Never>?
    private var isParked = false
    private var isReleased = false

    func park(_ continuation: CheckedContinuation<HTTPResponseData, Error>) {
        let readyToResume: CheckedContinuation<Void, Never>? = lock.withLock {
            parked = continuation
            isParked = true
            let w = waiter
            waiter = nil
            return w
        }
        readyToResume?.resume()
    }

    func waitUntilParked() async {
        await withCheckedContinuation { (continuation: CheckedContinuation<Void, Never>) in
            let alreadyParked: Bool = lock.withLock {
                if isParked {
                    return true
                }
                waiter = continuation
                return false
            }
            if alreadyParked {
                continuation.resume()
            }
        }
    }

    func release(returning response: HTTPResponseData) {
        let toResume: CheckedContinuation<HTTPResponseData, Error>? = lock.withLock {
            guard !isReleased, let p = parked else {
                return nil
            }
            isReleased = true
            parked = nil
            return p
        }
        toResume?.resume(returning: response)
    }
}

@MainActor
final class DetentRunnerMenuCoreTests: XCTestCase {
    private func sampleIdentity(hubURL: String = "https://cloud.detent.build/organizations/org_example") throws -> RunnerIdentity {
        let json = """
        {
          "schema": 1,
          "hub_url": "\(hubURL)",
          "identity": {
            "runner_id": "rnr_mac_01",
            "machine_id": "mch_mac_01",
            "organization_id": "org_example"
          },
          "credential": "det_worker_secret_token"
        }
        """
        return try RunnerIdentityLoader.parse(data: Data(json.utf8), sourcePath: "/Users/example/.config/detent-runner/identity.json")
    }

    private func runnerJSON(
        state: String = "active",
        health: String = "online",
        connectionHealth: String = "online",
        used: Int = 0,
        capacityLimit: Int = 4,
        reportedCapacity: Int = 4,
        revision: Int64 = 3,
        displayName: String = "Mac Studio",
        hostname: String = "mac-studio.local",
        leasesJSON: String = "[]",
        updatePending: Bool = false
    ) -> Data {
        let updateField = updatePending
            ? #","update":{"pending":true,"available_version":"v1.9.0"}"#
            : ""
        let text = """
        {
          "runner_id": "rnr_mac_01",
          "machine_id": "mch_mac_01",
          "organization_id": "org_example",
          "display_name": "\(displayName)",
          "hostname": "\(hostname)",
          "state": "\(state)",
          "health": "\(health)",
          "connection_health": "\(connectionHealth)",
          "revision": \(revision),
          "capacity_limit": \(capacityLimit),
          "reported_capacity": \(reportedCapacity),
          "host_capacity": \(capacityLimit),
          "used": \(used),
          "leases": \(leasesJSON)\(updateField)
        }
        """
        return Data(text.utf8)
    }

    func testIdentityParsingNormalizesOrgSuffixedHubURLAndRejectsInsecureHTTP() throws {
        let identity = try sampleIdentity(hubURL: "https://cloud.detent.build/organizations/org_example/")
        XCTAssertEqual(identity.hubBaseURL.absoluteString, "https://cloud.detent.build")
        XCTAssertEqual(identity.routingURL.absoluteString, "https://cloud.detent.build/api/v2/organizations/org_example/runners/rnr_mac_01/routing")
        XCTAssertEqual(identity.selfStateURL.absoluteString, "https://cloud.detent.build/api/v2/organizations/org_example/runners/rnr_mac_01/state")

        let loopback = try sampleIdentity(hubURL: "http://127.0.0.1:8080")
        XCTAssertEqual(loopback.hubBaseURL.absoluteString, "http://127.0.0.1:8080")

        XCTAssertThrowsError(try sampleIdentity(hubURL: "http://example.com")) { error in
            guard case RunnerIdentityError.invalidHubURL = error else {
                return XCTFail("Expected invalidHubURL, got \(error)")
            }
        }
    }

    func testGlobalConfigIdentityFileParsing() {
        let yaml = """
        apiVersion: detent/v1
        kind: GlobalConfig
        client:
          hub_url: https://cloud.detent.build
          identity_file: "/Users/example/.config/detent-runner/identity.json"
        """
        XCTAssertEqual(
            RunnerIdentityLoader.parseIdentityFile(fromGlobalConfigText: yaml),
            "/Users/example/.config/detent-runner/identity.json"
        )
    }

    func testVisualStatesDistinguishAvailableBusyPausedAndDisconnected() async throws {
        let identity = try sampleIdentity()

        let transport = StubTransport(handlers: [
            { _ in HTTPResponseData(statusCode: 200, body: self.runnerJSON(state: "active", used: 0, capacityLimit: 4)) },
            { _ in HTTPResponseData(statusCode: 200, body: self.runnerJSON(state: "active", used: 2, capacityLimit: 4)) },
            { _ in HTTPResponseData(statusCode: 200, body: self.runnerJSON(state: "draining", used: 1, capacityLimit: 4)) },
            { _ in HTTPResponseData(statusCode: 200, body: self.runnerJSON(state: "active", health: "offline", connectionHealth: "offline", used: 0, capacityLimit: 4)) },
        ])
        let controller = RunnerMenuController(identityProvider: { identity }, hubClient: HubClient(transport: transport))

        let available = await controller.refresh()
        XCTAssertEqual(available.visualState, .available)
        XCTAssertEqual(available.runnerTitle, "Mac Studio")
        XCTAssertEqual(available.slotsLine, "Slots: 0 / 4 occupied")
        XCTAssertEqual(available.primaryAction, .pause(enabled: true, title: "Pause Runner"))

        let busy = await controller.refresh()
        XCTAssertEqual(busy.visualState, .busy)
        XCTAssertEqual(busy.slotsLine, "Slots: 2 / 4 occupied")
        XCTAssertEqual(busy.primaryAction, .pause(enabled: true, title: "Pause Runner"))

        let paused = await controller.refresh()
        XCTAssertEqual(paused.visualState, .paused)
        XCTAssertEqual(paused.statusLine, "Status: Paused (draining active work)")
        XCTAssertEqual(paused.slotsLine, "Slots: 1 / 4 occupied")
        XCTAssertEqual(paused.primaryAction, .resume(enabled: true, title: "Resume Runner"))

        let disconnected = await controller.refresh()
        XCTAssertEqual(disconnected.visualState, .disconnected)
    }

    func testPauseAndResumeAcknowledgeAndPreserveUpdateHoldNotice() async throws {
        let identity = try sampleIdentity()
        let transport = StubTransport(handlers: [
            { _ in HTTPResponseData(statusCode: 200, body: self.runnerJSON(state: "active", used: 1, capacityLimit: 4, revision: 5, updatePending: true)) },
            { req in
                XCTAssertEqual(req.httpMethod, "PUT")
                XCTAssertEqual(req.url?.path, "/api/v2/organizations/org_example/runners/rnr_mac_01/state")
                XCTAssertEqual(req.value(forHTTPHeaderField: "Authorization"), "Bearer det_worker_secret_token")
                return HTTPResponseData(statusCode: 200, body: self.runnerJSON(state: "draining", used: 1, capacityLimit: 4, revision: 6, updatePending: true))
            },
            { _ in HTTPResponseData(statusCode: 200, body: self.runnerJSON(state: "active", used: 0, capacityLimit: 4, revision: 7, updatePending: true)) },
        ])
        let controller = RunnerMenuController(
            identityProvider: { identity },
            hubClient: HubClient(transport: transport),
            idempotencyKeyGenerator: { "idem-1" }
        )

        _ = await controller.refresh()

        let afterPause = await controller.togglePauseResume()
        XCTAssertEqual(afterPause.visualState, .paused)
        XCTAssertEqual(afterPause.acknowledgmentLine, "Hub acknowledged pause")
        XCTAssertEqual(afterPause.holdNotice, "Update pending: v1.9.0")
        XCTAssertEqual(afterPause.primaryAction, .resume(enabled: true, title: "Resume Runner"))

        let afterResume = await controller.togglePauseResume()
        XCTAssertEqual(afterResume.visualState, .available)
        XCTAssertEqual(afterResume.acknowledgmentLine, "Hub acknowledged resume")
        XCTAssertEqual(afterResume.holdNotice, "Update pending: v1.9.0")
        XCTAssertEqual(afterResume.primaryAction, .pause(enabled: true, title: "Pause Runner"))
    }

    func testOperatorDisabledHoldPreventsResume() async throws {
        let identity = try sampleIdentity()
        let transport = StubTransport(handlers: [
            { _ in HTTPResponseData(statusCode: 200, body: self.runnerJSON(state: "disabled", used: 0, capacityLimit: 4)) },
        ])
        let controller = RunnerMenuController(identityProvider: { identity }, hubClient: HubClient(transport: transport))

        let presented = await controller.refresh()
        XCTAssertEqual(presented.visualState, .paused)
        XCTAssertEqual(presented.holdNotice, "Operator hold: disabled by administrator")
        XCTAssertEqual(presented.primaryAction, .unavailable(title: "Disabled by Operator"))
        XCTAssertFalse(presented.primaryAction.isEnabled)
    }

    func testDisconnectedPauseReportsUnknownAcknowledgmentAndReconcilesOnReconnect() async throws {
        let identity = try sampleIdentity()
        let transport = StubTransport(handlers: [
            { _ in HTTPResponseData(statusCode: 200, body: self.runnerJSON(state: "active", used: 0, capacityLimit: 4, revision: 2)) },
            { _ in throw HubClientError.transportFailure("The Internet connection appears to be offline.") },
            { _ in HTTPResponseData(statusCode: 200, body: self.runnerJSON(state: "draining", used: 0, capacityLimit: 4, revision: 3)) },
        ])
        let controller = RunnerMenuController(identityProvider: { identity }, hubClient: HubClient(transport: transport))

        _ = await controller.refresh()

        let duringDisconnect = await controller.togglePauseResume()
        XCTAssertEqual(duringDisconnect.visualState, .disconnected)
        XCTAssertEqual(duringDisconnect.acknowledgmentLine, "Disconnected during pause: Hub acknowledgment unknown")

        // Attempting again while already disconnected reports clearly that Hub did not acknowledge.
        let whileOffline = await controller.togglePauseResume()
        XCTAssertEqual(whileOffline.acknowledgmentLine, "Disconnected: Hub did not acknowledge pause")

        // Next refresh sees Hub actually committed draining.
        let transportCommitted = StubTransport(handlers: [
            { _ in HTTPResponseData(statusCode: 200, body: self.runnerJSON(state: "active", used: 0, capacityLimit: 4, revision: 2)) },
            { _ in throw HubClientError.transportFailure("Timed out") },
            { _ in HTTPResponseData(statusCode: 200, body: self.runnerJSON(state: "draining", used: 0, capacityLimit: 4, revision: 3)) },
        ])
        let controller2 = RunnerMenuController(identityProvider: { identity }, hubClient: HubClient(transport: transportCommitted))
        _ = await controller2.refresh()
        _ = await controller2.togglePauseResume()
        let reconciled = await controller2.refresh()
        XCTAssertEqual(reconciled.visualState, .paused)
        XCTAssertEqual(reconciled.acknowledgmentLine, "Hub acknowledged pause")
    }

    func testDisconnectedRefreshReconcilesUnacknowledgedWhenHubStillActive() async throws {
        let identity = try sampleIdentity()
        let transport = StubTransport(handlers: [
            { _ in HTTPResponseData(statusCode: 200, body: self.runnerJSON(state: "active", used: 0, capacityLimit: 4, revision: 2)) },
            { _ in throw HubClientError.transportFailure("Connection reset") },
            { _ in HTTPResponseData(statusCode: 200, body: self.runnerJSON(state: "active", used: 0, capacityLimit: 4, revision: 2)) },
        ])
        let controller = RunnerMenuController(identityProvider: { identity }, hubClient: HubClient(transport: transport))

        _ = await controller.refresh()
        _ = await controller.togglePauseResume()
        let reconciled = await controller.refresh()
        XCTAssertEqual(reconciled.visualState, .available)
        XCTAssertEqual(reconciled.acknowledgmentLine, "Disconnected: Hub did not acknowledge pause")
    }

    func testGlobalConfigTildeIdentityFileExpandsAgainstHomeDirectory() throws {
        let tempDir = FileManager.default.temporaryDirectory.appendingPathComponent("detent-menu-tilde-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: tempDir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: tempDir) }

        let configPath = tempDir.appendingPathComponent("global.yaml").path
        let yaml = """
        apiVersion: detent/v1
        kind: GlobalConfig
        client:
          hub_url: https://cloud.detent.build
          identity_file: ~/.config/detent-runner/custom-identity.json
        """
        try yaml.write(toFile: configPath, atomically: true, encoding: .utf8)

        let fakeHome = "/Users/example"
        let candidates = RunnerIdentityLoader.defaultCandidatePaths(
            homeDirectory: fakeHome,
            environment: [:],
            arguments: ["DetentRunnerMenu", "--config", configPath]
        )
        XCTAssertEqual(candidates.first, "/Users/example/.config/detent-runner/custom-identity.json")
    }

    func testStaleInFlightRefreshDoesNotOverwriteNewerTogglePauseResult() async throws {
        let identity = try sampleIdentity()
        let gate = ContinuationGate()
        let staleResponse = HTTPResponseData(statusCode: 200, body: self.runnerJSON(state: "active", used: 0, capacityLimit: 4, revision: 5))
        defer { gate.release(returning: staleResponse) }

        let transport = AsyncStubTransport(handlers: [
            // Initial refresh: active, rev 5.
            { _ in staleResponse },
            // Stale refresh: atomically parks until test releases it after pause completes.
            { _ in
                try await withCheckedThrowingContinuation { continuation in
                    gate.park(continuation)
                }
            },
            // Pause mutation: returns rev 6 draining.
            { req in
                XCTAssertEqual(req.httpMethod, "PUT")
                return HTTPResponseData(statusCode: 200, body: self.runnerJSON(state: "draining", used: 0, capacityLimit: 4, revision: 6))
            },
        ])

        let controller = RunnerMenuController(identityProvider: { identity }, hubClient: HubClient(transport: transport))
        let initial = await controller.refresh()
        XCTAssertEqual(initial.visualState, .available)

        let staleTask = Task { @MainActor in
            await controller.refresh()
        }
        await gate.waitUntilParked()

        let paused = await controller.togglePauseResume()
        XCTAssertEqual(paused.visualState, .paused)
        XCTAssertEqual(paused.acknowledgmentLine, "Hub acknowledged pause")
        XCTAssertEqual(controller.lastStatus?.revision, 6)

        // Now complete the older refresh with stale revision 5 ("active").
        gate.release(returning: staleResponse)
        let afterStale = await staleTask.value

        XCTAssertEqual(afterStale.visualState, .paused)
        XCTAssertEqual(controller.lastStatus?.state, "draining")
        XCTAssertEqual(controller.lastStatus?.revision, 6)
        XCTAssertEqual(afterStale.acknowledgmentLine, "Hub acknowledged pause")
    }

    func testExternalStateChangeOnRefreshClearsStaleAcknowledgment() async throws {
        let identity = try sampleIdentity()
        let transport = StubTransport(handlers: [
            { _ in HTTPResponseData(statusCode: 200, body: self.runnerJSON(state: "active", used: 0, capacityLimit: 4, revision: 5)) },
            { _ in HTTPResponseData(statusCode: 200, body: self.runnerJSON(state: "draining", used: 0, capacityLimit: 4, revision: 6)) },
            // Operator externally resumes runner to active rev 7.
            { _ in HTTPResponseData(statusCode: 200, body: self.runnerJSON(state: "active", used: 0, capacityLimit: 4, revision: 7)) },
        ])
        let controller = RunnerMenuController(identityProvider: { identity }, hubClient: HubClient(transport: transport))
        _ = await controller.refresh()

        let paused = await controller.togglePauseResume()
        XCTAssertEqual(paused.acknowledgmentLine, "Hub acknowledged pause")

        let externalResume = await controller.refresh()
        XCTAssertEqual(externalResume.visualState, .available)
        XCTAssertNil(externalResume.acknowledgmentLine)
    }
}
