import Foundation

/// What the signing server returns for each upload. The API key never leaves the server.
struct UploadCredentials: Decodable {
    let videoId: String
    let libraryId: String
    let expirationTime: Int
    let signature: String

    /// The four headers Bunny Stream checks on every TUS request.
    var headers: [String: String] {
        [
            "AuthorizationSignature": signature,
            "AuthorizationExpire": String(expirationTime),
            "VideoId": videoId,
            "LibraryId": libraryId,
        ]
    }
}

struct VideoStatus: Decodable {
    let status: Int
    let encodeProgress: Int
    let embedUrl: URL

    var isFinished: Bool { status == 4 }
    var hasFailed: Bool { status == 5 || status == 6 }
}

enum UploadAPI {
    /// The signing server from server.mjs. The simulator reaches your Mac at localhost.
    /// On a real device, use your Mac's IP address instead.
    static let baseURL = URL(string: "http://localhost:3000")!

    /// Creates a video and signs an upload for it.
    static func credentials(title: String) async throws -> UploadCredentials {
        var request = URLRequest(url: baseURL.appending(path: "api/uploads"))
        request.httpMethod = "POST"
        request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        request.httpBody = try JSONEncoder().encode(["title": title])

        return try await send(request)
    }

    static func status(videoId: String) async throws -> VideoStatus {
        try await send(URLRequest(url: baseURL.appending(path: "api/videos/\(videoId)")))
    }

    private static func send<T: Decodable>(_ request: URLRequest) async throws -> T {
        let (data, response) = try await URLSession.shared.data(for: request)
        guard let http = response as? HTTPURLResponse, http.statusCode == 200 else {
            let message = (try? JSONDecoder().decode([String: String].self, from: data))?["error"]
            throw UploadError(message: message ?? "The signing server returned an error")
        }

        return try JSONDecoder().decode(T.self, from: data)
    }
}

struct UploadError: LocalizedError {
    let message: String
    var errorDescription: String? { message }
}
