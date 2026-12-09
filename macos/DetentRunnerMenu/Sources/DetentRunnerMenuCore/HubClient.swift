import Foundation

public struct HTTPResponseData: Equatable, Sendable {
    public let statusCode: Int
    public let body: Data

    public init(statusCode: Int, body: Data) {
        self.statusCode = statusCode
        self.body = body
    }
}

public protocol HTTPTransport: Sendable {
    func send(_ request: URLRequest) async throws -> HTTPResponseData
}

public final class URLSessionTransport: HTTPTransport, @unchecked Sendable {
    private final class NoRedirectDelegate: NSObject, URLSessionTaskDelegate {
        func urlSession(
            _ session: URLSession,
            task: URLSessionTask,
            willPerformHTTPRedirection response: HTTPURLResponse,
            newRequest request: URLRequest,
            completionHandler: @escaping (URLRequest?) -> Void
        ) {
            completionHandler(nil)
        }
    }

    private let session: URLSession
    private let delegate = NoRedirectDelegate()

    public init(timeout: TimeInterval = 10) {
        let config = URLSessionConfiguration.ephemeral
        config.timeoutIntervalForRequest = timeout
        config.timeoutIntervalForResource = timeout
        config.requestCachePolicy = .reloadIgnoringLocalCacheData
        self.session = URLSession(configuration: config, delegate: delegate, delegateQueue: nil)
    }

    public func send(_ request: URLRequest) async throws -> HTTPResponseData {
        let (data, response) = try await session.data(for: request)
        guard let http = response as? HTTPURLResponse else {
            throw HubClientError.transportFailure("Non-HTTP response from Hub")
        }
        return HTTPResponseData(statusCode: http.statusCode, body: data)
    }
}

public enum HubClientError: Error, Equatable, LocalizedError {
    case transportFailure(String)
    case unauthorized(String)
    case forbidden(String)
    case conflict(String)
    case serverError(Int, String)
    case invalidResponse(String)

    public var isConnectionFailure: Bool {
        switch self {
        case .transportFailure:
            return true
        case .serverError(let code, _):
            return code >= 500
        default:
            return false
        }
    }

    public var errorDescription: String? {
        switch self {
        case .transportFailure(let detail):
            return detail
        case .unauthorized(let detail):
            return detail
        case .forbidden(let detail):
            return detail
        case .conflict(let detail):
            return detail
        case .serverError(let code, let detail):
            return detail.isEmpty ? "Hub returned HTTP \(code)" : detail
        case .invalidResponse(let detail):
            return detail
        }
    }
}

private struct HubErrorPayload: Decodable {
    let code: String?
    let message: String?
}

private struct SelfStateRequestBody: Encodable {
    let state: String
    let expectedRevision: Int64?
    let idempotencyKey: String?

    enum CodingKeys: String, CodingKey {
        case state
        case expectedRevision = "expected_revision"
        case idempotencyKey = "idempotency_key"
    }
}

public final class HubClient: Sendable {
    private let transport: HTTPTransport

    public init(transport: HTTPTransport = URLSessionTransport()) {
        self.transport = transport
    }

    public func fetchStatus(identity: RunnerIdentity) async throws -> RunnerStatus {
        var request = URLRequest(url: identity.routingURL)
        request.httpMethod = "GET"
        request.setValue("Bearer \(identity.credential)", forHTTPHeaderField: "Authorization")
        request.setValue("application/json", forHTTPHeaderField: "Accept")
        let response = try await execute(request)
        return try decodeRunner(response)
    }

    public func setState(
        identity: RunnerIdentity,
        targetState: DesiredDispatchState,
        expectedRevision: Int64?,
        idempotencyKey: String
    ) async throws -> RunnerStatus {
        var request = URLRequest(url: identity.selfStateURL)
        request.httpMethod = "PUT"
        request.setValue("Bearer \(identity.credential)", forHTTPHeaderField: "Authorization")
        request.setValue("application/json", forHTTPHeaderField: "Accept")
        request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        let body = SelfStateRequestBody(
            state: targetState.rawValue,
            expectedRevision: expectedRevision,
            idempotencyKey: idempotencyKey
        )
        request.httpBody = try JSONEncoder().encode(body)
        let response = try await execute(request)
        return try decodeRunner(response)
    }

    private func execute(_ request: URLRequest) async throws -> HTTPResponseData {
        do {
            return try await transport.send(request)
        } catch let error as HubClientError {
            throw error
        } catch {
            throw HubClientError.transportFailure(error.localizedDescription)
        }
    }

    private func decodeRunner(_ response: HTTPResponseData) throws -> RunnerStatus {
        switch response.statusCode {
        case 200:
            do {
                return try JSONDecoder().decode(RunnerStatus.self, from: response.body)
            } catch {
                throw HubClientError.invalidResponse("Could not decode runner status from Hub")
            }
        case 401:
            throw HubClientError.unauthorized(extractMessage(response.body) ?? "Runner credential was rejected by Hub")
        case 403:
            throw HubClientError.forbidden(extractMessage(response.body) ?? "Hub refused this operation")
        case 409:
            throw HubClientError.conflict(extractMessage(response.body) ?? "Runner state changed concurrently; refresh and try again")
        default:
            throw HubClientError.serverError(
                response.statusCode,
                extractMessage(response.body) ?? "Hub returned HTTP \(response.statusCode)"
            )
        }
    }

    private func extractMessage(_ data: Data) -> String? {
        guard let payload = try? JSONDecoder().decode(HubErrorPayload.self, from: data),
              let message = payload.message?.trimmingCharacters(in: .whitespacesAndNewlines),
              !message.isEmpty else {
            return nil
        }
        return message
    }
}
