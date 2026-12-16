import type { ColorToken } from "../themes/contract";

/**
 * Helpers for referencing the CSS color-token layer from TypeScript.
 *
 * The color system is layered: primitives (`--color-neon-*`, `--color-brand-*`) are
 * defined once in `css/tailwind.css`, semantic/role tokens derive from them, and
 * components reference tokens — never raw values. These helpers exist so inline
 * styles and chart props can follow that rule without hand-writing `var()` strings.
 *
 * Anything the browser resolves as CSS (DOM styles, SVG attributes, Recharts props)
 * can take a `var(...)` string directly. Consumers that parse colors in JS — Mapbox
 * style expressions, numeric interpolation — cannot, and need a runtime resolver
 * instead.
 */

/**
 * Apply partial opacity to any CSS color expression.
 *
 * `alpha("rgb(0, 255, 255)", 12)` is equivalent to `rgba(0, 255, 255, 0.12)` —
 * mixing N% of a color into transparent yields exactly alpha = N/100.
 *
 * Use this when the color arrives as a value (e.g. a `SPORT_COLORS` entry); use
 * {@link tint} when you have a token name.
 *
 * @param color - any CSS color, including `var(...)` and another `color-mix(...)`
 * @param pct - opacity as a percentage (0-100)
 */
export function alpha(color: string, pct: number): string {
  return `color-mix(in srgb, ${color} ${pct}%, transparent)`;
}

/**
 * Reference a color token at partial opacity.
 *
 * `tint("--color-neon-cyan", 12)` is equivalent to `rgba(0, 255, 255, 0.12)` when
 * that token holds `rgb(0, 255, 255)`.
 *
 * @param token - CSS custom property name, including the leading `--`
 * @param pct - opacity as a percentage (0-100)
 */
export function tint(token: ColorToken, pct: number): string {
  return alpha(`var(${token})`, pct);
}

/**
 * Resolve a color token to a concrete value for consumers that cannot accept
 * `var(...)` — Mapbox GL style expressions, `<meta>` tag content, and anything that
 * parses colors in JS to interpolate them.
 *
 * Reads the live value off `<html>`, so it reflects the current theme. Callers that
 * must update when the theme changes need to re-run this on that change (e.g. by
 * depending on `useTheme().theme.id`) — it is a point-in-time read, not a
 * subscription.
 *
 * @param token - CSS custom property name, including the leading `--`
 * @param fallback - returned when there is no DOM or the token is undefined
 */
export function resolveThemeColor(token: ColorToken, fallback: string): string {
  if (typeof document === "undefined") return fallback;
  const value = getComputedStyle(document.documentElement).getPropertyValue(token).trim();
  return value || fallback;
}

/**
 * A color in a form Mapbox GL paint accepts. Mapbox parses `#rgb`, `#rrggbb`, `rgb()`,
 * `rgba()` and named colors, but not hex with alpha (`#rgba`, `#rrggbbaa`). The production
 * CSS minifier writes a translucent `rgba()` token exactly that way (`rgba(0, 0, 0, 0)`
 * ships as `#0000`), and a custom property reads back as written. So hex with alpha
 * becomes `rgba()`; anything else passes through.
 */
export function toMapboxColor(color: string): string {
  const value = color.trim();
  const hex = value.match(/^#([0-9a-f]{4}|[0-9a-f]{8})$/i)?.[1];
  if (!hex) return value;
  const full = hex.length === 4 ? [...hex].map((c) => c + c).join("") : hex;
  const [r, g, b, a] = [0, 2, 4, 6].map((i) => parseInt(full.slice(i, i + 2), 16)) as [
    number,
    number,
    number,
    number,
  ];
  // eslint-disable-next-line no-restricted-properties -- a CSS value, not a number to show
  return `rgba(${r}, ${g}, ${b}, ${Number((a / 255).toFixed(3))})`;
}

/** A theme color token, resolved for a Mapbox paint property (see `toMapboxColor`). */
export function resolveMapColor(token: ColorToken, fallback: string): string {
  return toMapboxColor(resolveThemeColor(token, fallback));
}

/** Parsed sRGB channels. */
export interface Rgb {
  r: number;
  g: number;
  b: number;
}

/** Clamp a parsed colour channel into the valid 0-255 range. */
function clampChannel(n: number): number {
  if (!Number.isFinite(n)) return 0;
  return Math.min(255, Math.max(0, Math.round(n)));
}

/**
 * Parse a CSS color into channels, accepting the forms our tokens actually hold:
 * `#rgb`, `#rrggbb`, and `rgb()`/`rgba()`. Returns null for anything else, so
 * callers can fall back rather than render a broken color.
 */
export function parseRgb(color: string): Rgb | null {
  // Trim once, up front: `getComputedStyle().getPropertyValue()` commonly returns a
  // leading space, and anchoring the rgb() pattern against an untrimmed string made it
  // silently return null for exactly the input this function exists to handle.
  const value = color.trim();
  const hex = value.match(/^#([0-9a-f]{3}|[0-9a-f]{6})$/i);
  if (hex) {
    const h = hex[1]!;
    const full =
      h.length === 3
        ? h
            .split("")
            .map((c) => c + c)
            .join("")
        : h;
    const n = parseInt(full, 16);
    return { r: (n >> 16) & 0xff, g: (n >> 8) & 0xff, b: n & 0xff };
  }
  const fn = value.match(/^rgba?\(\s*([\d.]+)[\s,]+([\d.]+)[\s,]+([\d.]+)/i);
  if (fn) {
    // Clamp: the hex branch is bounded by its 0xff masks, but this one accepts any
    // digits the regex matches, so a malformed `rgb(300, 0, 0)` would escape as
    // r = 300 and skew every downstream luminance/contrast computation instead of
    // being rejected or corrected at the boundary.
    return { r: clampChannel(+fn[1]!), g: clampChannel(+fn[2]!), b: clampChannel(+fn[3]!) };
  }
  return null;
}

/** WCAG relative luminance of sRGB channels. */
function luminance({ r, g, b }: Rgb): number {
  const linear = (channel: number) => {
    const c = channel / 255;
    return c <= 0.04045 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4;
  };
  return 0.2126 * linear(r) + 0.7152 * linear(g) + 0.0722 * linear(b);
}

/**
 * Black or white, whichever contrasts more with `color`: the ink for a label on a fill of
 * that color. The better of the two is always at least 4.58:1 (the square root of 21). Null
 * when the color can't be parsed, so the caller can leave the ink to its CSS fallback.
 */
export function readableInk(color: string): "#000000" | "#ffffff" | null {
  const rgb = parseRgb(color);
  if (!rgb) return null;
  const l = luminance(rgb);
  return (l + 0.05) / 0.05 >= 1.05 / (l + 0.05) ? "#000000" : "#ffffff";
}
