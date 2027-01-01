import { defineConfig, loadEnv, type Plugin } from "vite";
import babel from "@rolldown/plugin-babel";
import react, { reactCompilerPreset } from "@vitejs/plugin-react";
import { TanStackRouterVite } from "@tanstack/router-plugin/vite";
import tailwindcss from "@tailwindcss/vite";
import { execSync } from "child_process";
import { fileURLToPath, URL } from "node:url";
import { buildThemeBootScript, THEME_BOOT_PLACEHOLDER } from "./src/themes/bootScript.ts";

/**
 * Inline the first-paint theme script into index.html. Generated from the theme list so
 * the pre-stylesheet theme choice can never drift from the themes that exist. Fails the
 * build loudly if the placeholder goes missing, rather than shipping a page that flashes.
 */
function themeBootScript(): Plugin {
  return {
    name: "desirelines-theme-boot-script",
    transformIndexHtml: {
      order: "pre",
      handler(html) {
        if (!html.includes(THEME_BOOT_PLACEHOLDER)) {
          throw new Error(`index.html is missing the ${THEME_BOOT_PLACEHOLDER} placeholder`);
        }
        return html.replace(THEME_BOOT_PLACEHOLDER, `<script>${buildThemeBootScript()}</script>`);
      },
    },
  };
}

/**
 * Fail the build if the entry chunk's static import graph reaches the chart library.
 *
 * recharts is ~110 KB gzipped and only chart routes need it, but it depends on React
 * and on micro-utils the app itself uses, so a chunking change can quietly make it a
 * prerequisite of the first render on every route. That costs seconds on a slow
 * connection and nothing warns about it. If this fires, look at which module pulled
 * the chart chunk in and give the package it shares a group of its own above
 * chart-vendor, rather than relaxing the check.
 */
function keepChartsOffTheEntryPath(): Plugin {
  return {
    name: "desirelines-charts-off-entry-path",
    generateBundle(_options, bundle) {
      const reached = new Set<string>();
      const queue = Object.values(bundle)
        .filter((chunk) => chunk.type === "chunk" && chunk.isEntry)
        .map((chunk) => chunk.fileName);

      while (queue.length > 0) {
        const fileName = queue.pop();
        if (fileName === undefined || reached.has(fileName)) continue;
        reached.add(fileName);
        const chunk = bundle[fileName];
        // Static imports only: a dynamic import is a later round trip, which is the
        // whole point of the split.
        if (chunk?.type === "chunk") queue.push(...chunk.imports);
      }

      const chart = [...reached].find((fileName) => fileName.includes("chart-vendor"));
      if (chart) {
        throw new Error(
          `${chart} is on the entry chunk's static import path, so every route now downloads ` +
            "the chart library before it can render. See the vendor groups in vite.config.ts."
        );
      }
    },
  };
}

// In test runs, force the timezone to a zone with a non-zero UTC offset (default:
// the sole athlete's) so timezone off-by-one bugs surface in CI too — under UTC the
// local-vs-UTC-midnight distinction collapses and this whole class of bug hides.
// `pool: "forks"` workers inherit this env, set here before they spawn.
//
// A deliberate override to another real zone is respected: running the suite under
// Asia/Tokyo or Europe/Berlin is a useful check and still exercises the offset.
// A UTC-equivalent value is NOT respected, because it silently disables the guard
// rather than changing what it tests: a getTodayLocalMidnight() wrongly anchored to UTC
// is caught under New_York, Tokyo and Berlin, and passes under TZ=UTC.
//
// This was previously `??=`, which had two holes: TZ=UTC was honoured outright, and
// TZ="" is neither null nor undefined so `??=` never fired and Node resolved
// Etc/Unknown (effectively UTC). Either one turned the guard off with no signal.
if (process.env.VITEST) {
  const requested = process.env.TZ?.trim();
  const isUtcEquivalent =
    !requested ||
    /^(UTC|GMT|Z|Zulu|Universal|Etc\/(UTC|GMT|Zulu|Universal|Unknown|GMT[+-]?0))$/i.test(requested);
  if (isUtcEquivalent) {
    if (requested) {
      console.warn(
        `[vitest] Ignoring TZ=${JSON.stringify(process.env.TZ)}: a UTC-equivalent zone disables ` +
          "the local-vs-UTC regression guard. Forcing America/New_York. " +
          "Set TZ to a real offset zone (e.g. Asia/Tokyo) to test another timezone."
      );
    }
    process.env.TZ = "America/New_York";
  }
}

// Get git commit hash for versioning
let commitHash = "unknown";
try {
  commitHash = execSync("git rev-parse --short HEAD").toString().trim();
} catch {
  console.warn("Could not determine git commit hash");
}

// https://vite.dev/config/
export default defineConfig(({ mode }) => {
  // Load env files for the current mode
  // This loads .env, .env.local, .env.[mode], .env.[mode].local
  const env = loadEnv(mode, process.cwd(), "");

  // Validate critical environment variables at build time
  // This catches missing config before deployment
  // Skip validation explicitly (set SKIP_ENV_VALIDATION=true)
  const skipValidation = env.SKIP_ENV_VALIDATION === "true";

  if (mode === "production" && !skipValidation) {
    const requiredVars = [
      "VITE_FIREBASE_API_KEY",
      "VITE_FIREBASE_AUTH_DOMAIN",
      "VITE_FIREBASE_PROJECT_ID",
      "VITE_API_GATEWAY_URL",
      // Required so a missing Infisical key fails the prod build loudly instead
      // of baking in a committed placeholder / shipping a token-less map.
      "VITE_MAPBOX_TOKEN",
    ];

    const missing = requiredVars.filter((key) => !env[key] || env[key] === "");

    // A secret sk.* token can't be URL-restricted — never let one into a bundle.
    const mapboxToken = env.VITE_MAPBOX_TOKEN ?? "";
    if (mapboxToken && !mapboxToken.startsWith("pk.")) {
      throw new Error("VITE_MAPBOX_TOKEN must be a public pk.* token (never a secret sk.* token).");
    }

    if (missing.length > 0) {
      throw new Error(
        `\n━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n` +
          `Build-Time Configuration Validation Failed\n` +
          `━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n\n` +
          `Missing required environment variables for production build:\n\n` +
          missing.map((v) => `  • ${v}`).join("\n") +
          "\n\n" +
          `Create .env.production.local with your credentials (see README.md)\n` +
          `To skip validation (e.g., in CI), set SKIP_ENV_VALIDATION=true\n` +
          `━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n`
      );
    }

    console.log("✓ Production build configuration validated");
  } else if (mode === "production" && skipValidation) {
    console.log("⚠ Production build validation skipped (SKIP_ENV_VALIDATION=true)");
  }

  // Local-dev preflight: the dockerized local API gateway serves under /api
  // (Go's http.StripPrefix("/api", ...)), so a localhost gateway URL missing the
  // /api suffix 404s every request — including sign-in (/auth/strava). This is a
  // common drift when an override sneaks into .env.development.local. Fail fast
  // with a clear message instead of a downstream 404. Runs on every `npm run dev`
  // regardless of how it's invoked.
  if (mode === "development" && !skipValidation) {
    const gw = env.VITE_API_GATEWAY_URL ?? "";
    const isLocalhostGateway = /^https?:\/\/(localhost|127\.0\.0\.1)(:\d+)?(\/|$)/.test(gw);
    if (isLocalhostGateway && !/\/api\/?$/.test(gw)) {
      throw new Error(
        `\n━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n` +
          `Local Dev Configuration Error\n` +
          `━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n\n` +
          `VITE_API_GATEWAY_URL="${gw}" targets the local gateway but is missing the /api suffix.\n` +
          `The local API gateway serves under /api (http.StripPrefix), so requests — including\n` +
          `sign-in at /auth/strava — will 404.\n\n` +
          `Fix: use "http://localhost:8084/api" (the committed .env.development default). If this\n` +
          `came from .env.development.local, remove/correct that override (it shouldn't carry a\n` +
          `non-secret like VITE_API_GATEWAY_URL — keep that in the committed .env.development).\n` +
          `To bypass: SKIP_ENV_VALIDATION=true\n` +
          `━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n`
      );
    }
  }

  // Allow overriding via env var (useful for CI)
  const version = env.VITE_GIT_COMMIT || commitHash;

  // Vendor chunks — cached separately from app code, and kept off each other's
  // critical path. Each group holds libraries that update on a similar cadence.
  //
  // Higher priority matches first, and a claimed module is removed from every lower
  // group, so this order is what decides where a package that several libraries
  // depend on actually lands. That matters more than it looks: recharts depends on
  // React and on micro-utils the app itself uses (clsx, use-sync-external-store),
  // and if those land in chart-vendor then every route has to download the whole
  // chart library before React exists. `shared-vendor` sits above chart-vendor for
  // exactly that reason. Check the emitted chunks, not this list: `just web-build`
  // then confirm chart-vendor is absent from build/index.html's modulepreloads.
  const vendorGroups = [
    {
      name: "react-vendor",
      test: /node_modules[\\/](?:react|react-dom|scheduler|@tanstack[\\/](?:react-router|router-core|history|store))[\\/]/,
      priority: 50,
    },
    {
      name: "shared-vendor",
      test: /node_modules[\\/](?:clsx|tailwind-merge|use-sync-external-store|react-is)[\\/]/,
      priority: 45,
    },
    {
      name: "firebase-vendor",
      test: /node_modules[\\/](?:@firebase[\\/]|firebase[\\/]|idb[\\/])/,
      priority: 40,
    },
    {
      name: "query-vendor",
      test: /node_modules[\\/]@tanstack[\\/](?:react-query|query-core)[\\/]/,
      priority: 35,
    },
    {
      name: "zod-vendor",
      test: /node_modules[\\/]zod[\\/]/,
      priority: 30,
    },
    {
      // recharts and everything only it pulls in, so chart pages carry this alone.
      name: "chart-vendor",
      test: /node_modules[\\/](?:recharts|victory-vendor|d3-[a-z-]+|decimal\.js-light|es-toolkit|eventemitter3|@reduxjs[\\/]toolkit|react-redux|reselect|immer|tiny-invariant)[\\/]/,
      priority: 20,
    },
  ];

  // Exclude integration tests from regular unit test runs
  const unitTestExcludes = ["**/*.integration.test.{ts,tsx}", "node_modules/**"];

  // `.test.ts` files that require a real DOM environment. All other `.test.ts`
  // files run in the `node` project without spinning up jsdom.
  const jsdomTsTests = [
    "src/activitiesGroupNavigation.test.ts", // TanStack Router navigation
    "src/api/errors.test.ts", // asserts jsdom's non-Error DOMException
    "src/hooks/**/*.{test,spec}.ts", // React hooks via renderHook
    "src/lib/configErrorPage.test.ts", // DOM rendering via document.createElement
    "src/lib/global-error-handlers.test.ts", // window ErrorEvent dispatch
    "src/services/auth/FirebaseAuthService.test.ts", // localStorage + window.location
    "src/themes/bootScript.test.ts", // document.head / dataset / matchMedia
    "src/themes/fontPreloads.test.ts", // document.head <link> queries
    "src/utils/chunkLoadHandler.test.ts", // sessionStorage + window.location
  ];

  return {
    define: {
      __COMMIT_HASH__: JSON.stringify(version),
    },
    resolve: {
      // Mirror of the tsconfig "@/*" path alias.
      alias: {
        "@": fileURLToPath(new URL("./src", import.meta.url)),
      },
    },
    plugins: [
      TanStackRouterVite({
        quoteStyle: "double",
        semicolons: true,
        // Tests may sit beside the routes they cover; they are not routes themselves.
        routeFileIgnorePattern: "\\.test\\.tsx?$",
      }),
      themeBootScript(),
      keepChartsOffTheEntryPath(),
      tailwindcss(),
      react(),
      // plugin-react v6 dropped its Babel pipeline, so React Compiler runs
      // through @rolldown/plugin-babel with the preset plugin-react provides.
      babel({ presets: [reactCompilerPreset()] }),
    ],
    server: {
      port: 3000,
      // Fail if the port is taken. On another one, sign-in redirects back to 3000 and breaks.
      strictPort: true,
      host: true, // Needed for Docker
      watch: {
        // `just web-test` writes an HTML coverage report here; watching it made an open
        // dev server reload the page once per generated file.
        ignored: ["**/coverage/**"],
      },
    },
    build: {
      outDir: "build", // Keep same output dir for compatibility
      sourcemap: mode === "production" ? "hidden" : true,
      rolldownOptions: {
        output: {
          advancedChunks: { groups: vendorGroups },
        },
      },
    },
    envPrefix: "VITE_",
    test: {
      globals: true,
      css: true, // Support CSS imports in tests
      // Memory optimization: limit parallel workers to reduce memory pressure
      // Each jsdom worker spawns its own DOM environment which is memory-intensive
      pool: "forks",
      maxWorkers: 3, // Limit to 3 workers (adjust based on available RAM)
      minWorkers: 1,
      isolate: true, // Isolate tests for cleaner memory
      // Reduce memory by not keeping test results in memory
      reporters: ["default"],
      // Fail fast on memory issues
      bail: 1,
      // Force exit after tests complete to prevent hanging from open handles
      // (e.g., unresolved promises or leaked timers)
      teardownTimeout: 5000,
      // Split DOM-free unit tests into `node` so they skip jsdom startup and
      // React/jest-dom setup. Both inline projects use `extends: true` without
      // overriding Vite-level options, so Vitest 5 shares one Vite server and
      // transform cache across both projects. `groupOrder` batches `node` ahead
      // of `jsdom` — interleaving them in the 3-fork pool thrashes worker
      // environments and adds ~4–6s of overhead.
      projects: [
        {
          extends: true,
          test: {
            name: "node",
            environment: "node",
            setupFiles: ["./src/test/setup-node.ts"],
            include: ["src/**/*.{test,spec}.ts"],
            exclude: [...unitTestExcludes, ...jsdomTsTests],
            sequence: { groupOrder: 0 },
          },
        },
        {
          extends: true,
          test: {
            name: "jsdom",
            environment: "jsdom",
            setupFiles: ["./src/test/setup.ts", "./src/test/setup-node.ts"],
            include: ["src/**/*.{test,spec}.tsx", ...jsdomTsTests],
            exclude: unitTestExcludes,
            sequence: { groupOrder: 1 },
          },
        },
      ],
      coverage: {
        provider: "v8",
        reporter: ["text", "json", "html", "lcov"],
        exclude: [
          "node_modules/",
          "src/test/setup.ts",
          "src/test/setup-node.ts",
          "src/test/integration-setup.ts",
          "**/*.test.{ts,tsx}",
          "**/*.spec.{ts,tsx}",
          "**/*.integration.test.{ts,tsx}",
          "vite.config.ts",
          "vitest.integration.config.ts",
          // Exclude generated protobuf code - machine-generated, tested via usage
          "src/types/generated/**",
        ],
        thresholds: {
          statements: 77,
          branches: 63,
          functions: 80,
          lines: 85,
        },
      },
    },
  };
});
