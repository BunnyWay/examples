import PhotosUI
import SwiftUI

struct ContentView: View {
    @StateObject private var uploader = VideoUploader()
    @State private var selection: PhotosPickerItem?
    @State private var loadError: String?

    var body: some View {
        NavigationStack {
            VStack(spacing: 24) {
                status

                PhotosPicker("Choose a video", selection: $selection, matching: .videos)
                    .buttonStyle(.borderedProminent)
                    .disabled(uploader.isBusy)
            }
            .padding()
            .frame(maxHeight: .infinity, alignment: .top)
            .navigationTitle("Bunny Stream")
            .onChange(of: selection) { _, item in
                guard let item else { return }
                Task { await upload(item) }
            }
        }
    }

    @ViewBuilder
    private var status: some View {
        switch uploader.phase {
        case .idle:
            Text(loadError ?? "Pick a video from your library to upload it straight to Bunny Stream.")
                .foregroundStyle(loadError == nil ? Color.secondary : Color.red)
                .multilineTextAlignment(.center)
        case .preparing:
            ProgressView("Getting a signed upload…")
        case .uploading(let fraction):
            ProgressView(value: fraction) {
                Text("Uploading")
            } currentValueLabel: {
                Text(fraction, format: .percent.precision(.fractionLength(0)))
            }
        case .encoding(let percent):
            ProgressView(value: Double(percent), total: 100) {
                Text("Uploaded. Bunny Stream is encoding it")
            } currentValueLabel: {
                Text("\(percent)%")
            }
        case .ready(let embedURL):
            PlayerView(url: embedURL)
                .aspectRatio(16 / 9, contentMode: .fit)
                .clipShape(RoundedRectangle(cornerRadius: 12))
        case .failed(let message):
            VStack(spacing: 12) {
                Text(message).foregroundStyle(.red).multilineTextAlignment(.center)
                Button("Retry", action: uploader.retry)
            }
        }
    }

    private func upload(_ item: PhotosPickerItem) async {
        defer { selection = nil }
        loadError = nil
        do {
            guard let video = try await item.loadTransferable(type: PickedVideo.self) else {
                loadError = "Couldn't read that video"
                return
            }
            await uploader.upload(video.url)
        } catch {
            loadError = error.localizedDescription
        }
    }
}

/// A copy of the picked video in a temporary folder. TUSKit copies it again into its own storage.
struct PickedVideo: Transferable {
    let url: URL

    static var transferRepresentation: some TransferRepresentation {
        FileRepresentation(contentType: .movie) { video in
            SentTransferredFile(video.url)
        } importing: { received in
            let folder = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
            try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
            let copy = folder.appending(path: received.file.lastPathComponent)
            try FileManager.default.copyItem(at: received.file, to: copy)

            return PickedVideo(url: copy)
        }
    }
}

#Preview {
    ContentView()
}
