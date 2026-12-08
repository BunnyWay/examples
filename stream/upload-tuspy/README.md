# Upload to Bunny Stream with tuspy

A Python script that uploads a video file to Bunny Stream over [TUS](https://tus.io) with [tuspy](https://github.com/tus/tus-py-client). Use it as a starting point for migrations, bulk imports, and scheduled jobs that push recordings from a server.

```bash
cp .env.example .env
```

Set `BUNNY_STREAM_LIBRARY_ID` and `BUNNY_STREAM_API_KEY` in `.env` from your library's **API** page, then run the script with [uv](https://docs.astral.sh/uv/):

```bash
uv run --env-file .env upload.py path/to/video.mp4 --title "Launch keynote" --wait
```

`--wait` keeps the script running until Bunny Stream has encoded the video, then it prints the embed URL. `--chunk-size` sets the chunk size in MB (default 5).

## How it works

1. The script creates a video through the Bunny Stream API and signs the upload with your API key. It runs somewhere trusted, so it can do both itself.
2. tuspy sends the file in 5 MB chunks. When a chunk fails, it waits 10 seconds, asks Bunny Stream for the current offset, and tries again, up to 5 times.
3. tuspy saves the upload URL in `.tus-upload-urls.json`, and the script saves the video ID in `.video-ids.json`.

If the script is stopped partway, run the same command again. The script checks that the saved video is still waiting for its file, signs that same video again, and tuspy carries on from the last offset Bunny Stream acknowledged. Signing a different video would leave the file in one video and the other empty. If the saved upload has expired, the next run starts a new upload into the same video.

## Where the code lives

- [`upload.py`](upload.py): Creating and signing the video, the tuspy upload, and resuming.

## Docs

- [TUS resumable uploads](https://docs.bunny.net/stream/tus-resumable-uploads)
- [tuspy](https://tus-py-client.readthedocs.io)
