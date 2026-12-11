import type { ExternalImageService, ImageTransform } from "astro";
import { baseService } from "astro/assets";

const base = baseService as Required<typeof baseService>;

// Astro's own presets, so quality="high" means the same here.
const QUALITY_PRESETS: Record<string, number> = { low: 25, mid: 50, high: 80, max: 100 };
const FORMATS: Record<string, string> = { avif: "avif", webp: "webp", jpeg: "jpeg", jpg: "jpeg", png: "png", gif: "gif" };
// These fit the image inside the box. Optimizer can't stretch, so every other fit crops like cover.
const FITS_INSIDE = ["contain", "inside", "scale-down"];

// Astro builds the srcset, and this service only writes each URL, so nothing is resized at build time.
const service: ExternalImageService<{ baseURL?: string }> = {
  ...baseService,

  // Astro gives every image WebP unless it names a format. Without one, Optimizer serves each browser
  // the best format it accepts, so the default is dropped.
  validateOptions(options, imageConfig, logger) {
    // Read before Astro's validateOptions, which sets the default on options.
    const named = options.format;
    const validated = base.validateOptions(options, imageConfig, logger);
    const withFormat = (result: ImageTransform) =>
      named || result.format === "svg" ? result : { ...result, format: undefined };

    return validated instanceof Promise ? validated.then(withFormat) : withFormat(validated);
  },

  getURL(options, imageConfig) {
    const src = typeof options.src === "string" ? options.src : options.src.src;

    // Optimizer can't reach your machine, so dev serves the original image.
    if (import.meta.env.DEV) return src;

    // Optimizer only resizes files on your own pull zone: paths on this site, or URLs on CDN_URL.
    const origin = new URL(imageConfig.service.config?.baseURL || "http://localhost").origin;
    const url = new URL(src, origin);
    if (url.origin !== origin) return src;

    // Optimizer serves SVGs as they are.
    if (options.format !== "svg" && !url.pathname.toLowerCase().endsWith(".svg")) {
      const original = typeof options.src === "string" ? undefined : options.src;
      const params = {
        ...resize(options, original),
        quality: toQuality(options.quality),
        format: options.format && FORMATS[options.format],
      };

      // Params already on src, like ?aspect_ratio=1:1, win.
      const added = Object.entries(params).filter(([name, value]) => value && !url.searchParams.has(name));
      // Written by hand, since URLSearchParams would encode the colon in 1:1.
      url.search = [url.search.slice(1), ...added.map(([name, value]) => `${name}=${value}`)].filter(Boolean).join("&");
    }

    return origin === "http://localhost" ? url.pathname + url.search : url.href;
  },
};

// Astro 7 makes a remote image's own format its output format. Optimizer picks one per browser, so it's dropped.
service.getRemoteSize = async (url, imageConfig, logger) => {
  const size = await base.getRemoteSize(url, imageConfig, logger);
  return size.format === "svg" ? size : { ...size, format: undefined as unknown as typeof size.format };
};

export default service;

// With a width and a height, the image is cropped to their aspect ratio, from the edge `position` names.
function resize(options: ImageTransform, original?: { width: number; height: number }) {
  const width = options.width && Math.round(options.width);
  const height = options.height && Math.round(options.height);

  if (!width || !height) return width ? { width } : { height };
  if (options.fit && FITS_INSIDE.includes(options.fit)) return { width, height };

  // A srcset width of an imported image that keeps its shape needs no crop.
  if (original && Math.abs(width / height / (original.width / original.height) - 1) < 0.01) return { width };

  const divisor = gcd(width, height);
  return { width, aspect_ratio: `${width / divisor}:${height / divisor}`, crop_gravity: toGravity(options.position) };
}

// "top left" or "bottom-right" to Optimizer's northwest or southeast. Other positions crop from the centre.
function toGravity(position = "") {
  const words = position.toLowerCase().split(/[\s-]+/);
  const vertical = words.includes("top") ? "north" : words.includes("bottom") ? "south" : "";
  const horizontal = words.includes("left") ? "west" : words.includes("right") ? "east" : "";
  return vertical + horizontal || undefined;
}

function toQuality(quality: ImageTransform["quality"] = 75) {
  if (typeof quality === "string" && quality in QUALITY_PRESETS) return QUALITY_PRESETS[quality];
  const value = Math.round(Number(quality));
  return value >= 1 ? Math.min(100, value) : 75;
}

function gcd(a: number, b: number): number {
  return b === 0 ? a : gcd(b, a % b);
}
