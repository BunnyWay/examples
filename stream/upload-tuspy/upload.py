"""Upload a video file to Bunny Stream over TUS with tuspy, resuming where a previous run stopped."""

import argparse
import hashlib
import json
import mimetypes
import os
import sys
import time
from pathlib import Path

import requests
from tusclient import client
from tusclient.exceptions import TusCommunicationError
from tusclient.fingerprint.fingerprint import Fingerprint
from tusclient.storage.filestorage import FileStorage

TUS_ENDPOINT = "https://video.bunnycdn.com/tusupload"

# Long enough for a slow upload to finish. Bunny checks the expiry on every TUS request.
SIGNATURE_TTL_SECONDS = 24 * 60 * 60

# Upload URLs from tuspy, and the Bunny Stream video each file is going into.
UPLOAD_URLS_FILE = Path(".tus-upload-urls.json")
VIDEO_IDS_FILE = Path(".video-ids.json")

# Bunny Stream video statuses.
STATUS_CREATED = 0
STATUS_FINISHED = 4
STATUS_ERROR = 5
STATUS_UPLOAD_FAILED = 6


def require_env(name: str) -> str:
    value = os.environ.get(name)
    if not value:
        sys.exit(f"Missing {name}. Copy .env.example to .env and fill it in.")

    return value


library_id = require_env("BUNNY_STREAM_LIBRARY_ID")
api_key = require_env("BUNNY_STREAM_API_KEY")
videos_url = f"https://video.bunnycdn.com/library/{library_id}/videos"


def stream(method: str, path: str = "", **kwargs) -> dict:
    response = requests.request(
        method, f"{videos_url}{path}", headers={"AccessKey": api_key}, timeout=30, **kwargs
    )
    response.raise_for_status()

    return response.json()


def create_video(title: str) -> str:
    # TUS needs an existing video object to upload into.
    return stream("POST", json={"title": title})["guid"]


def video_status(video_id: str) -> int | None:
    try:
        return stream("GET", f"/{video_id}")["status"]
    except requests.RequestException:
        # An error response or a dropped connection. The caller polls again.
        return None


def sign_upload(video_id: str) -> dict[str, str]:
    expiration_time = int(time.time()) + SIGNATURE_TTL_SECONDS
    signature = hashlib.sha256(f"{library_id}{api_key}{expiration_time}{video_id}".encode()).hexdigest()

    return {
        "AuthorizationSignature": signature,
        "AuthorizationExpire": str(expiration_time),
        "VideoId": video_id,
        "LibraryId": library_id,
    }


def load_video_ids() -> dict[str, str]:
    return json.loads(VIDEO_IDS_FILE.read_text()) if VIDEO_IDS_FILE.exists() else {}


def save_video_ids(video_ids: dict[str, str]) -> None:
    VIDEO_IDS_FILE.write_text(json.dumps(video_ids, indent=2))


def upload(path: Path, title: str, chunk_size: int) -> str:
    with path.open("rb") as file:
        fingerprint = Fingerprint().get_fingerprint(file)

    url_storage = FileStorage(UPLOAD_URLS_FILE)
    video_ids = load_video_ids()

    # Only resume a stored upload URL with the video it was started for, and only while
    # that video is still waiting for its file. Sign that same video again.
    video_id = video_ids.get(fingerprint)
    if video_id and video_status(video_id) == STATUS_CREATED:
        print(f"Resuming upload into video {video_id}")
    else:
        url_storage.remove_item(fingerprint)
        video_id = create_video(title)
        video_ids[fingerprint] = video_id
        save_video_ids(video_ids)
        print(f"Created video {video_id}")

    tus = client.TusClient(TUS_ENDPOINT, headers=sign_upload(video_id))
    try:
        uploader = tus.uploader(
            str(path),
            chunk_size=chunk_size,
            retries=5,
            retry_delay=10,
            store_url=True,
            url_storage=url_storage,
            metadata={
                "filetype": mimetypes.guess_type(path.name)[0] or "video/mp4",
                "title": title,
            },
        )
    except TusCommunicationError:
        # The stored upload expired (about 48 hours idle, or past its signature's expiry).
        # Drop the upload URL but keep the video ID, so the next run starts a new upload
        # into the same video if it's still waiting for its file.
        url_storage.remove_item(fingerprint)
        sys.exit("The stored upload has expired. Run the command again to start a new upload.")

    if uploader.offset:
        print(f"Bunny Stream already has {uploader.offset:,} of {uploader.get_file_size():,} bytes")

    while uploader.offset < uploader.get_file_size():
        uploader.upload_chunk()
        percent = uploader.offset * 100 // uploader.get_file_size()
        print(f"\rUploaded {uploader.offset:,} of {uploader.get_file_size():,} bytes ({percent}%)", end="")
    print()

    url_storage.remove_item(fingerprint)
    video_ids.pop(fingerprint, None)
    save_video_ids(video_ids)

    return video_id


def wait_for_encoding(video_id: str) -> None:
    print("Waiting for Bunny Stream to encode it", end="", flush=True)
    while True:
        status = video_status(video_id)
        if status == STATUS_FINISHED:
            print(" done")
            return
        if status == STATUS_UPLOAD_FAILED:
            print()
            sys.exit("The upload failed on Bunny Stream's side. Run the script again to send the file again.")
        if status == STATUS_ERROR:
            print()
            sys.exit("Bunny Stream could not encode the video")
        print(".", end="", flush=True)
        time.sleep(5)


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("file", type=Path, help="Video file to upload")
    parser.add_argument("--title", help="Video title (defaults to the file name)")
    parser.add_argument("--chunk-size", type=int, default=5, help="Chunk size in MB (default 5)")
    parser.add_argument("--wait", action="store_true", help="Wait until the video has encoded")
    args = parser.parse_args()

    if not args.file.is_file():
        sys.exit(f"No such file: {args.file}")

    video_id = upload(args.file, args.title or args.file.name, args.chunk_size * 1024 * 1024)
    print(f"Uploaded video {video_id}")

    if args.wait:
        wait_for_encoding(video_id)
    print(f"Watch it at https://player.mediadelivery.net/embed/{library_id}/{video_id}")


if __name__ == "__main__":
    main()
