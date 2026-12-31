/**
 * Centralized configuration module with runtime validation.
 *
 * This module provides type-safe access to all environment variables
 * with Zod validation to catch configuration errors early.
 *
 * Environment variables are validated once at startup and cached.
 * Invalid configuration throws clear error messages before the app starts.
 */

import { z } from "zod";
import { logger } from "./logger";

// ============================================================================
// Validators
// ============================================================================

/**
 * Validates `VITE_API_GATEWAY_URL` shape.
 *
 * Accepts either:
 * - An absolute URL with scheme (e.g. `http://localhost:8084`,
 *   `https://api.example.com`) — used for local dev and the pre-proxy Cloud
 *   Run URL rollback scenario.
 * - A same-origin relative path starting with a single slash (e.g. `/api`,
 *   `/api/v1`) — used when routing through Firebase Hosting rewrites to
 *   Cloud Run. The axios client appends `/v1` to this value.
 *
 * Rejects protocol-relative URLs (`//example.com/...`): they start with `/`
 * but are NOT same-origin paths — the browser resolves them against the
 * current scheme and targets a different host, which would silently leak
 * auth tokens to a third party. Also rejects empty strings and arbitrary
 * non-URL strings.
 *
 * Exported for direct unit testing independently of the full config schema.
 */
export function isValidApiGatewayUrl(val: string): boolean {
  // Same-origin path: must start with "/" but NOT "//" (protocol-relative),
  // and must have at least one path character after the slash. A bare "/"
  // would produce "//v1" when the client appends "/v1", creating a
  // protocol-relative URL that leaks auth tokens to host "v1".
  if (val.startsWith("/")) {
    return !val.startsWith("//") && val.length > 1;
  }
  // Absolute URL: must parse and use http or https. Non-HTTP schemes (file:,
  // javascript:, ftp:, etc.) are syntactically valid but would fail at the
  // axios transport layer — reject at boot for a clear error.
  try {
    const url = new URL(val);
    return url.protocol === "http:" || url.protocol === "https:";
  } catch {
    return false;
  }
}

const API_GATEWAY_URL_VALIDATION_MESSAGE =
  "Must be an http(s) URL (e.g. http://localhost:8084) or a same-origin path with " +
  "at least two characters (e.g. /api). Protocol-relative URLs (//) and bare '/' are not allowed.";

// ============================================================================
// Zod Schemas
// ============================================================================

/**
 * Firebase configuration schema
 * All Firebase client config values are public identifiers, not secrets.
 * Security is enforced by Firebase Security Rules and Authentication.
 */
const FirebaseConfigSchema = z.object({
  apiKey: z.string().min(1, "Firebase API Key is required"),
  authDomain: z.string().min(1, "Firebase Auth Domain is required"),
  projectId: z.string().min(1, "Firebase Project ID is required"),
  storageBucket: z.string().optional(),
  messagingSenderId: z.string().optional(),
  appId: z.string().optional(),
  measurementId: z.string().optional(),
  firestoreDatabase: z.string().optional(),
});

/**
 * Emulator configuration schema
 * Settings for connecting to local Firebase emulators during development.
 * Both Auth and Firestore emulators are supported via Firebase Emulator Suite.
 */
const EmulatorConfigSchema = z.object({
  enabled: z.boolean(),
  authHost: z.string().optional(),
  authPort: z.number().optional(),
  firestoreHost: z.string().optional(),
  firestorePort: z.number().optional(),
});

/**
 * Application configuration schema
 * Defines all environment variables the app needs to function.
 */
const AppConfigSchema = z.object({
  // Environment metadata
  isDevelopment: z.boolean(),
  isProduction: z.boolean(),

  // API configuration — see isValidApiGatewayUrl for the accepted shapes.
  apiGatewayUrl: z
    .string()
    .refine(isValidApiGatewayUrl, { message: API_GATEWAY_URL_VALIDATION_MESSAGE })
    .optional(),

  // Mapbox public access token (pk.*) for the /routes slippy map. This is a
  // PUBLIC, URL-restricted token that ships in the client bundle — never a
  // server secret. Optional: when absent (e.g. tests, or before the token is
  // provisioned) the map degrades to a graceful "map unavailable" state.
  //
  // The `pk.` refinement is a safety net: a secret `sk.*` token can't be
  // URL-restricted, so shipping one in the bundle would be an account-takeover
  // risk. Reject it at boot rather than silently bundle it.
  mapboxToken: z
    .string()
    .refine((v) => v.startsWith("pk."), {
      message: "VITE_MAPBOX_TOKEN must be a public pk.* token (never a secret sk.* token).",
    })
    .optional(),

  // Whether to offer email sign-in. Keep it in step with the environment's Firebase
  // email provider: with that off, every link request fails.
  emailSignIn: z.boolean(),

  // Firebase configuration
  firebase: FirebaseConfigSchema,

  // Emulator configuration (local development only)
  emulators: EmulatorConfigSchema,
});

// ============================================================================
// TypeScript Types
// ============================================================================

export type AppConfig = z.infer<typeof AppConfigSchema>;

// ============================================================================
// Configuration Loading
// ============================================================================

/**
 * The Firebase project the local emulators run (`.firebaserc`, the emulator
 * container's `--project`). `.env.development` defaults to it, so it must never
 * reach real Firebase.
 */
const LOCAL_EMULATOR_PROJECT_ID = "desirelines-local";

/** The environment variable behind each validated field, for error messages. */
const ENV_VAR_FOR_PATH: Record<string, string> = {
  apiGatewayUrl: "VITE_API_GATEWAY_URL",
  mapboxToken: "VITE_MAPBOX_TOKEN",
  "firebase.apiKey": "VITE_FIREBASE_API_KEY",
  "firebase.authDomain": "VITE_FIREBASE_AUTH_DOMAIN",
  "firebase.projectId": "VITE_FIREBASE_PROJECT_ID",
  "firebase.storageBucket": "VITE_FIREBASE_STORAGE_BUCKET",
  "firebase.messagingSenderId": "VITE_FIREBASE_MESSAGING_SENDER_ID",
  "firebase.appId": "VITE_FIREBASE_APP_ID",
  "firebase.measurementId": "VITE_FIREBASE_MEASUREMENT_ID",
};

/**
 * Loads and validates application configuration from environment variables.
 *
 * @throws {Error} If configuration is invalid with detailed error messages
 * @returns Validated configuration object
 */
export function loadConfig(): AppConfig {
  // Parse emulator settings
  const useEmulators = import.meta.env.VITE_USE_FIREBASE_EMULATORS === "true";
  const authPort = import.meta.env.VITE_AUTH_EMULATOR_PORT;
  const firestorePort = import.meta.env.VITE_FIRESTORE_EMULATOR_PORT;

  // Load raw environment variables
  const raw = {
    isDevelopment: import.meta.env.DEV,
    isProduction: import.meta.env.PROD,
    apiGatewayUrl: import.meta.env.VITE_API_GATEWAY_URL,
    // Coerce an empty string (unset Infisical key) to undefined so it reads as
    // "absent" (graceful degradation) rather than tripping the pk.* refinement.
    mapboxToken: import.meta.env.VITE_MAPBOX_TOKEN || undefined,
    emailSignIn: import.meta.env.VITE_EMAIL_SIGN_IN === "true",
    firebase: {
      apiKey: import.meta.env.VITE_FIREBASE_API_KEY,
      authDomain: import.meta.env.VITE_FIREBASE_AUTH_DOMAIN,
      projectId: import.meta.env.VITE_FIREBASE_PROJECT_ID,
      storageBucket: import.meta.env.VITE_FIREBASE_STORAGE_BUCKET,
      messagingSenderId: import.meta.env.VITE_FIREBASE_MESSAGING_SENDER_ID,
      appId: import.meta.env.VITE_FIREBASE_APP_ID,
      measurementId: import.meta.env.VITE_FIREBASE_MEASUREMENT_ID,
    },
    emulators: {
      enabled: useEmulators,
      authHost: import.meta.env.VITE_AUTH_EMULATOR_HOST || "127.0.0.1",
      authPort: authPort ? parseInt(authPort, 10) : 9099,
      firestoreHost: import.meta.env.VITE_FIRESTORE_EMULATOR_HOST || "127.0.0.1",
      firestorePort: firestorePort ? parseInt(firestorePort, 10) : 8089,
    },
  };

  try {
    const validated = AppConfigSchema.parse(raw);

    // Reject emulator config in production builds
    if (validated.isProduction && validated.emulators.enabled) {
      throw new Error(
        "Firebase emulators cannot be enabled in production builds. " +
          "Remove VITE_USE_FIREBASE_EMULATORS from your production environment."
      );
    }

    // With the emulators off, the emulator project would send sign-in to real
    // Firebase, which fails later with a far less helpful error.
    if (
      !validated.emulators.enabled &&
      validated.firebase.projectId === LOCAL_EMULATOR_PROJECT_ID
    ) {
      throw new Error(
        `Firebase project "${LOCAL_EMULATOR_PROJECT_ID}" exists only in the local emulators, ` +
          `but VITE_USE_FIREBASE_EMULATORS is not "true". Set real VITE_FIREBASE_* values ` +
          `in .env.development.local, or turn the emulators back on.`
      );
    }

    // Additional validation: Check for placeholder values
    const placeholderPatterns = ["YOUR_", "YOUR-", "XXXXX", "TODO", "REPLACE", "CHANGEME"];

    for (const [key, value] of Object.entries(validated.firebase)) {
      if (typeof value === "string") {
        for (const pattern of placeholderPatterns) {
          if (value.includes(pattern)) {
            throw new Error(
              `Firebase ${key} appears to be a placeholder value: "${value}". ` +
                `Please replace with actual ${validated.isProduction ? "production" : "development"} credentials.`
            );
          }
        }
      }
    }

    return validated;
  } catch (error) {
    if (error instanceof z.ZodError) {
      // Format Zod validation errors into a readable message
      const issues = error.issues
        .map((issue) => {
          const path = issue.path.join(".");
          const envVar = ENV_VAR_FOR_PATH[path];
          return `  • ${envVar ? `${envVar} (${path})` : path}: ${issue.message}`;
        })
        .join("\n");

      const errorMessage =
        `\n━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n` +
        `Configuration Validation Failed\n` +
        `━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n\n` +
        `The following configuration errors were found:\n\n` +
        `${issues}\n\n` +
        `Please check your environment configuration files:\n` +
        `  • .env.{mode} (template with defaults)\n` +
        `  • .env.{mode}.local (your credentials)\n\n` +
        `See README.md for setup instructions.\n` +
        `━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n`;

      throw new Error(errorMessage, { cause: error });
    }
    // Re-throw non-Zod errors
    throw error;
  }
}

// ============================================================================
// Singleton Instance
// ============================================================================

let configInstance: AppConfig | null = null;

/**
 * Gets the validated application configuration.
 * Configuration is loaded and validated once, then cached.
 *
 * @returns Validated configuration object
 * @throws {Error} If configuration is invalid
 */
export function getConfig(): AppConfig {
  if (!configInstance) {
    configInstance = loadConfig();

    // Log configuration summary in development only (without sensitive values)
    if (configInstance.isDevelopment) {
      logger.info("Configuration loaded successfully");
      logger.info(`  Environment: ${configInstance.isProduction ? "production" : "development"}`);
      logger.info(`  Firebase project: ${configInstance.firebase.projectId}`);
      logger.info(`  API Gateway: ${configInstance.apiGatewayUrl || "not configured"}`);
      if (configInstance.emulators.enabled) {
        logger.info(
          `  Emulators: enabled (Auth: ${configInstance.emulators.authHost}:${configInstance.emulators.authPort}, ` +
            `Firestore: ${configInstance.emulators.firestoreHost}:${configInstance.emulators.firestorePort})`
        );
      }
    }
  }

  return configInstance;
}

/**
 * Resets the configuration cache. Useful for testing.
 * @internal
 */
export function resetConfig(): void {
  configInstance = null;
}
