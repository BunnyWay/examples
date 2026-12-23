// Signs TUS uploads for the app. The API key stays here, and the app only ever sees signatures.
import { createHash } from "node:crypto";
import { createServer } from "node:http";

function requireEnv(name) {
  const value = process.env[name];
  if (!value) {
    console.error(`Missing ${name}. Copy .env.example to .env and fill it in.`);
    process.exit(1);
  }

  return value;
}

const libraryId = requireEnv("BUNNY_STREAM_LIBRARY_ID");
const apiKey = requireEnv("BUNNY_STREAM_API_KEY");
const videosUrl = `https://video.bunnycdn.com/library/${libraryId}/videos`;
const port = Number(process.env.PORT ?? 3000);

// Long enough for a slow upload to finish. Bunny checks the expiry on every TUS request.
const SIGNATURE_TTL_SECONDS = 24 * 60 * 60;

async function stream(path, init = {}) {
  const response = await fetch(`${videosUrl}${path}`, {
    ...init,
    headers: { AccessKey: apiKey, Accept: "application/json", "Content-Type": "application/json" },
  });
  if (!response.ok) {
    throw new Error(`Bunny Stream returned ${response.status}: ${await response.text()}`);
  }

  return response.json();
}

async function createVideo(title) {
  // TUS needs an existing video object to upload into.
  const video = await stream("", { method: "POST", body: JSON.stringify({ title }) });

  return video.guid;
}

function signUpload(videoId) {
  const expirationTime = Math.floor(Date.now() / 1000) + SIGNATURE_TTL_SECONDS;
  const signature = createHash("sha256").update(`${libraryId}${apiKey}${expirationTime}${videoId}`).digest("hex");

  return { videoId, libraryId, expirationTime, signature };
}

// Only re-sign videos that are still waiting for their file (status 0, Created).
async function canResume(videoId) {
  try {
    const video = await stream(`/${encodeURIComponent(videoId)}`);
    return video.status === 0;
  } catch {
    return false;
  }
}

async function readJson(req) {
  let body = "";
  for await (const chunk of req) body += chunk;

  return body ? JSON.parse(body) : {};
}

function send(res, status, body) {
  res.writeHead(status, { "Content-Type": "application/json" });
  res.end(JSON.stringify(body));
}

const server = createServer(async (req, res) => {
  const { pathname } = new URL(req.url, "http://localhost");

  try {
    if (req.method === "POST" && pathname === "/api/uploads") {
      // Require a signed-in user here. This route is public, and it creates videos in your library.
      const { title, videoId } = await readJson(req);

      // Pass the videoId of an unfinished upload to re-sign it, so the app can resume into the same video.
      if (typeof videoId === "string" && (await canResume(videoId))) {
        return send(res, 200, signUpload(videoId));
      }
      if (typeof title !== "string" || !title.trim()) {
        return send(res, 400, { error: "title is required" });
      }

      return send(res, 200, signUpload(await createVideo(title)));
    }

    const videoMatch = pathname.match(/^\/api\/videos\/([^/]+)$/);
    if (req.method === "GET" && videoMatch) {
      // Require a signed-in user here, and check they own this video ID. This route is public.
      const id = encodeURIComponent(decodeURIComponent(videoMatch[1]));
      const video = await stream(`/${id}`);

      return send(res, 200, {
        status: video.status,
        encodeProgress: video.encodeProgress,
        embedUrl: `https://player.mediadelivery.net/embed/${libraryId}/${id}`,
      });
    }

    send(res, 404, { error: "Not found" });
  } catch (error) {
    send(res, 502, { error: error instanceof Error ? error.message : "Unknown error" });
  }
});

server.listen(port, () => console.log(`Signing server running at http://localhost:${port}`));
