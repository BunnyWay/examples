# Track direct uploads

A [Bunny Stream webhook](https://docs.bunny.net/stream/webhooks) handler running as a standalone Edge Script.

With pre-signed uploads the file goes from the browser straight to Stream, so your backend never sees it. These statuses report what happened after it arrived:

| Status | Meaning |
| --- | --- |
| 6 | The full TUS upload was received |
| 7 | The file is in storage |
| 8 | Copying the file to storage failed, so it needs uploading again |

Failures before the upload completes show up in your TUS client, not here.

Handles status 6, 7 and 8. Every other status gets a `200` and is ignored.

> [!WARNING]
> This example is for demo purposes. Replace the `TODO` in [`src/main.ts`](src/main.ts) with your own database write.

## Environment

| Variable | Value |
| --- | --- |
| `STREAM_READ_ONLY_KEY` | The library's read-only API key, used to verify webhook signatures. `bunny stream libraries credentials <library> --read-only --show-secret` |

## Deploy

```bash
npm install
bunny scripts create stream-webhook-direct-upload-status --type standalone
bunny scripts env set STREAM_READ_ONLY_KEY <value> --secret
npm run deploy
```

Then point your library's webhook at the script's URL:

```bash
bunny api POST /videolibrary/<library-id> --body '{"WebhookUrl":"https://<your-script>.b-cdn.net"}'
```

## Run locally

```bash
cp .env.example .env
npm install
npm run dev
```

The script runs at http://127.0.0.1:8080. Send it a signed test event:

```bash
source .env
body='{"VideoLibraryId":123456,"VideoGuid":"657bb740-a71b-4529-a012-528021c31a92","Status":6,"EventId":"test","Timestamp":"2026-01-01T00:00:00Z"}'
signature=$(printf '%s' "$body" | openssl dgst -sha256 -hmac "$STREAM_READ_ONLY_KEY" | sed 's/^.* //')
curl -X POST http://127.0.0.1:8080 \
  -H "X-BunnyStream-Signature-Version: v1" \
  -H "X-BunnyStream-Signature: $signature" \
  -d "$body"
```
