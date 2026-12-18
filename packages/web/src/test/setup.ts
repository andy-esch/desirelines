/**
 * Vitest DOM / React setup for the `jsdom` project (paired with `setup-node.ts`
 * in `vite.config.ts`). Runs before `setup-node.ts` so React `cleanup()` unmounts
 * components before `vi.clearAllTimers()` sweeps leftover timers.
 */

import "@testing-library/jest-dom/vitest";
import { cleanup } from "@testing-library/react";
import { afterEach } from "vitest";

// --- jsdom polyfills ---
// jsdom lacks ResizeObserver (Floating UI positioning needs it) and scrollIntoView
// (Base UI's Menu/Select/Popover use it). Pointer capture and matchMedia are native
// since jsdom v31.1.0.
if (typeof globalThis.ResizeObserver === "undefined") {
  globalThis.ResizeObserver = class {
    observe(): void {}
    unobserve(): void {}
    disconnect(): void {}
  };
}
if (!Element.prototype.scrollIntoView) {
  Element.prototype.scrollIntoView = () => {};
}
// TanStack Router's scroll restoration calls window.scrollTo() on navigation;
// jsdom's default throws a noisy "Not implemented" stderr message on every call.
window.scrollTo = () => {};

// Suppress TanStack Router's internal act() warnings in tests.
// These are false positives: Transitioner, MatchImpl, and MatchesInner update
// state asynchronously after router.load(), but tests already await the load.
const originalConsoleError = console.error;
console.error = (...args: Parameters<typeof console.error>) => {
  if (typeof args[0] === "string" && args[0].includes("was not wrapped in act(")) {
    return;
  }
  originalConsoleError(...args);
};

// Unmount React components and clean up JSDOM after each test
afterEach(() => {
  cleanup();
});
