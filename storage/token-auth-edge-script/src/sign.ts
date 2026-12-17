import { createHmac } from "node:crypto";

// Advanced token authentication: "HS256-" + Base64(HMAC-SHA256(key, path + expires)), made URL safe.
// https://docs.bunny.net/cdn/security/token-authentication/advanced
export function signUrl(
  baseUrl: string,
  key: string,
  path: string,
  expires: number,
): string {
  const url = new URL(path, baseUrl);

  // Sign the URL-encoded path, which is what the CDN checks against.
  const hash = createHmac("sha256", key)
    .update(url.pathname + expires)
    .digest("base64")
    .replace(/\+/g, "-")
    .replace(/\//g, "_")
    .replace(/=/g, "");

  url.searchParams.set("token", `HS256-${hash}`);
  url.searchParams.set("expires", String(expires));

  return url.href;
}
