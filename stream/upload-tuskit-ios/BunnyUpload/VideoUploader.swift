import Foundation
import TUSKit
import UniformTypeIdentifiers

@MainActor
final class VideoUploader: ObservableObject {
    enum Phase: Equatable {
        case idle
        case preparing
        case uploading(Double)
        case failed(String)
        case encoding(Int)
        case ready(URL)
    }

    @Published private(set) var phase: Phase = .idle

    private let client: TUSClient
    private var failedUploadId: UUID?
    /// The Bunny Stream video each TUS upload is going into.
    private var videoIds: [UUID: String] = [:]

    init() {
        do {
            client = try TUSClient(
                server: URL(string: "https://video.bunnycdn.com/tusupload")!,
                sessionIdentifier: "BunnyStreamUploads",
                sessionConfiguration: .background(withIdentifier: "net.bunny.examples.BunnyUpload.tus"),
                storageDirectory: URL(string: "TUS")!,
                chunkSize: 2 * 1024 * 1024
            )
        } catch {
            fatalError("Could not create the TUS storage directory: \(error)")
        }
        client.delegate = self

        // TUSKit stores each upload's headers on disk, including the VideoId header.
        for upload in (try? client.getStoredUploads()) ?? [] {
            videoIds[upload.id] = upload.customHeaders?["VideoId"]
        }

        // Carry on with uploads a previous launch didn't finish, and retry ones that failed.
        // TUSKit stored their signed headers on disk, so these requests still send them.
        if !client.start().isEmpty {
            phase = .uploading(0)
        }
        for id in (try? client.failedUploadIDs()) ?? [] {
            try? client.retry(id: id)
            phase = .uploading(0)
        }
    }

    var isBusy: Bool {
        switch phase {
        case .preparing, .uploading, .encoding: true
        default: false
        }
    }

    func upload(_ fileURL: URL) async {
        phase = .preparing
        do {
            let title = fileURL.lastPathComponent
            let credentials = try await UploadAPI.credentials(title: title)

            let id = try client.uploadFileAt(
                filePath: fileURL,
                customHeaders: credentials.headers,
                context: [
                    // A .mov from the camera roll goes up as video/quicktime.
                    "filetype": UTType(filenameExtension: fileURL.pathExtension)?.preferredMIMEType ?? "video/mp4",
                    "title": title,
                ]
            )
            videoIds[id] = credentials.videoId
            phase = .uploading(0)
        } catch {
            phase = .failed(error.localizedDescription)
        }
    }

    func retry() {
        guard let id = failedUploadId, (try? client.retry(id: id)) == true else {
            phase = .idle
            return
        }
        failedUploadId = nil
        phase = .uploading(0)
    }

    private func waitForEncoding(videoId: String) async {
        while true {
            do {
                let video = try await UploadAPI.status(videoId: videoId)
                if video.isFinished {
                    phase = .ready(video.embedUrl)
                    return
                }
                if video.hasFailed {
                    // Status 6 means storing the uploaded file failed, so it needs sending again.
                    phase = .failed(video.status == 6
                        ? "The upload failed on Bunny Stream's side. Please upload the file again."
                        : "Bunny Stream couldn't encode this video")
                    return
                }
                phase = .encoding(video.encodeProgress)
            } catch {
                // Keep polling through a dropped connection.
            }
            try? await Task.sleep(for: .seconds(3))
        }
    }
}

// TUSKit calls these on the main queue.
extension VideoUploader: TUSClientDelegate {
    nonisolated func didStartUpload(id: UUID, context: [String: String]?, client: TUSClient) {}

    nonisolated func didFinishUpload(id: UUID, url: URL, context: [String: String]?, client: TUSClient) {
        MainActor.assumeIsolated {
            guard let videoId = videoIds.removeValue(forKey: id) else {
                phase = .idle
                return
            }
            phase = .encoding(0)
            Task { await waitForEncoding(videoId: videoId) }
        }
    }

    nonisolated func uploadFailed(id: UUID, error: Error, context: [String: String]?, client: TUSClient) {
        MainActor.assumeIsolated {
            failedUploadId = id
            phase = .failed(error.localizedDescription)
        }
    }

    nonisolated func fileError(error: TUSClientError, client: TUSClient) {
        MainActor.assumeIsolated {
            phase = .failed(error.localizedDescription)
        }
    }

    nonisolated func totalProgress(bytesUploaded: Int, totalBytes: Int, client: TUSClient) {}

    nonisolated func progressFor(id: UUID, context: [String: String]?, bytesUploaded: Int, totalBytes: Int, client: TUSClient) {
        MainActor.assumeIsolated {
            guard totalBytes > 0 else { return }
            phase = .uploading(Double(bytesUploaded) / Double(totalBytes))
        }
    }
}
