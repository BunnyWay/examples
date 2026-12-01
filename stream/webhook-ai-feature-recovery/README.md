# Recover from failed captions and AI features

A [Bunny Stream webhook](https://docs.bunny.net/stream/webhooks) handler running as a standalone Edge Script.

Alerts Slack when automatic captions (status 11) or a smart feature (status 33) fail. For status 33, `Reason` names the feature: `Title`, `Description`, `Chapters` or `Moments`.

To retry status 11, call [Transcribe](https://docs.bunny.net/api-reference/stream/manage-videos/transcribe-video) again. It needs **Keep Original Files** on, and `force=true` only if an auto caption track already exists. To retry status 33, call `POST /library/{id}/videos/{guid}/smart` with the failed feature. It reuses the existing captions.

Handles status 11 and 33. Every other status gets a `200` and is ignored.

> [!WARNING]
> This example is for demo purposes. Replace the `TODO` in [`src/main.ts`](src/main.ts) with your own database write.

## Environment

| Variable | Value |
| --- | --- |
| `STREAM_READ_ONLY_KEY` | The library's read-only API key, used to verify webhook signatures. `bunny stream libraries credentials <library> --read-only --show-secret` |
| `SLACK_WEBHOOK_URL` | A Slack incoming webhook URL |

## Deploy

```bash
npm install
bunny scripts create stream-webhook-ai-feature-recovery --type standalone
bunny scripts env set STREAM_READ_ONLY_KEY <value> --secret
bunny scripts env set SLACK_WEBHOOK_URL <value> --secret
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
body='{"VideoLibraryId":123456,"VideoGuid":"657bb740-a71b-4529-a012-528021c31a92","Status":11,"EventId":"test","Timestamp":"2026-01-01T00:00:00Z"}'
signature=$(printf '%s' "$body" | openssl dgst -sha256 -hmac "$STREAM_READ_ONLY_KEY" | sed 's/^.* //')
curl -X POST http://127.0.0.1:8080 \
  -H "X-BunnyStream-Signature-Version: v1" \
  -H "X-BunnyStream-Signature: $signature" \
  -d "$body"
```
