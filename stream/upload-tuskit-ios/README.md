# Upload to Bunny Stream from iOS with TUSKit

A SwiftUI app that picks a video from the photo library and uploads it straight to Bunny Stream over [TUS](https://tus.io) with [TUSKit](https://github.com/tus/TUSKit). A small Node.js server signs each upload, so your API key never ships in the app.

```bash
cp .env.example .env
```

Set `BUNNY_STREAM_LIBRARY_ID` and `BUNNY_STREAM_API_KEY` in `.env` from your library's **API** page, then start the signing server:

```bash
node --env-file=.env server.mjs
```

Open `BunnyUpload.xcodeproj` in Xcode, pick an iPhone simulator, and run. Xcode fetches TUSKit through Swift Package Manager on the first build. To get a video into the simulator's photo library, drag a file onto the simulator window, or run:

```bash
xcrun simctl addmedia booted path/to/video.mp4
```

The simulator reaches the server at `localhost`. On a real iPhone, change `UploadAPI.baseURL` in [`BunnyUpload/UploadAPI.swift`](BunnyUpload/UploadAPI.swift) to your Mac's IP address, such as `http://192.168.1.20:3000`.

> [!WARNING]
> This example is for demo purposes. The upload routes are public, so anyone who can reach them can create videos in your library and upload to them. Before you deploy, put the routes behind your own user auth, and check that the signed-in user owns a video before returning its status.

## How it works

1. The app asks the server for credentials. The server creates a video through the Bunny Stream API and signs the upload for it.
2. TUSKit uploads the file in 2 MB chunks, sending the four signed headers as `customHeaders` and the `filetype` and `title` as `context`, which TUSKit puts in `Upload-Metadata`.
3. When the upload finishes, the app polls the video's status and shows Bunny Player once encoding is done.

TUSKit keeps each upload, with its headers, on disk. If the app is closed partway, the next launch calls `start()` to carry on from the last offset Bunny Stream acknowledged, and `retry(id:)` for uploads that failed. The stored signature lasts 24 hours, so an upload that sits unfinished for longer needs to start again as a new upload.

## Where the code lives

- [`server.mjs`](server.mjs): Creates and signs videos, and returns a video's status and embed URL.
- [`BunnyUpload/VideoUploader.swift`](BunnyUpload/VideoUploader.swift): The TUSKit client, its delegate, and resuming on launch.
- [`BunnyUpload/UploadAPI.swift`](BunnyUpload/UploadAPI.swift): Calls to the signing server.
- [`BunnyUpload/ContentView.swift`](BunnyUpload/ContentView.swift): The photo picker, progress, and player.

## Docs

- [TUS resumable uploads](https://docs.bunny.net/stream/tus-resumable-uploads)
- [TUSKit](https://github.com/tus/TUSKit)
