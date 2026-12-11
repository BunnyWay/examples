"use client";

import type { ImageLoaderProps } from "next/image";

const cdn = process.env.NEXT_PUBLIC_CDN_URL;

export default function bunnyLoader({ src, width, quality }: ImageLoaderProps) {
  // Optimizer only resizes files on your own pull zone: paths on this site, or URLs on the CDN.
  const origin = new URL(cdn || "http://localhost").origin;
  const url = new URL(src, origin);
  if (url.origin !== origin) return src;

  // Optimizer serves SVGs as they are.
  if (url.pathname.toLowerCase().endsWith(".svg")) return src;

  // Params already on src, like ?aspect_ratio=1:1, win.
  const params = { width, quality: quality ?? 75 };
  const added = Object.entries(params).filter(([name]) => !url.searchParams.has(name));
  // Written by hand, since URLSearchParams would encode the colon in 1:1.
  url.search = [url.search.slice(1), ...added.map(([name, value]) => `${name}=${value}`)].filter(Boolean).join("&");

  return cdn ? url.href : url.pathname + url.search;
}
