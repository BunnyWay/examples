# Upload to Bunny Stream from Android with tus-java-client

A Kotlin and Jetpack Compose app that picks a video with the Android photo picker and uploads it straight to Bunny Stream over [TUS](https://tus.io) with [tus-java-client](https://github.com/tus/tus-java-client) and [tus-android-client](https://github.com/tus/tus-android-client). A small Node.js server signs each upload, so your API key never ships in the app.

```bash
cp .env.example .env
```

Set `BUNNY_STREAM_LIBRARY_ID` and `BUNNY_STREAM_API_KEY` in `.env` from your library's **API** page, then start the signing server:

```bash
node --env-file=.env server.mjs
```

Open this folder in Android Studio and run the app on an emulator, or install it from the command line with an emulator running:

```bash
./gradlew installDebug
```

To get a video onto the emulator, drag a file onto its window. The emulator reaches the server at `10.0.2.2`. On a real phone, change `SIGNING_SERVER_URL` in [`app/build.gradle.kts`](app/build.gradle.kts) to your computer's IP address and add that address to [`network_security_config.xml`](app/src/main/res/xml/network_security_config.xml).

> [!WARNING]
> This example is for demo purposes. The upload routes are public, so anyone who can reach them can create videos in your library and upload to them. Before you deploy, put the routes behind your own user auth, and check that the signed-in user owns a video before re-signing it or returning its status.

## How it works

1. The app asks the server for credentials. The server creates a video through the Bunny Stream API and signs the upload for it.
2. `TusClient` sends the four signed headers on every request, and the `TusUpload` carries `filetype` and `title` as metadata.
3. `TusExecutor` uploads in 1 MB chunks off the main thread, and calls `makeAttempt` again after a short delay when the network drops.
4. When the upload finishes, the app polls the video's status and shows Bunny Player once encoding is done.

`TusPreferencesURLStore` keeps each upload URL in `SharedPreferences`, and the app saves the video ID next to it. If the app is killed partway, pick the same video again. The app asks the server to re-sign the saved video, and resumes from the last offset Bunny Stream acknowledged only when the server signed that same video. If the server had to create a new video, the app drops the old upload URL and starts again, so no bytes land in a video nobody is waiting for.

## Where the code lives

- [`server.mjs`](server.mjs): Creates and signs videos, re-signs unfinished ones, and returns a video's status and embed URL.
- [`UploadViewModel.kt`](app/src/main/java/net/bunny/examples/upload/UploadViewModel.kt): The tus client, the upload loop, and resuming into the same video.
- [`SigningServer.kt`](app/src/main/java/net/bunny/examples/upload/SigningServer.kt): Calls to the signing server.
- [`MainActivity.kt`](app/src/main/java/net/bunny/examples/upload/MainActivity.kt): The photo picker, progress, and player.

## Docs

- [TUS resumable uploads](https://docs.bunny.net/stream/tus-resumable-uploads)
- [tus-java-client](https://github.com/tus/tus-java-client)
- [tus-android-client](https://github.com/tus/tus-android-client)
