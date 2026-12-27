/**
 * Integration test setup for Firebase Emulator tests
 *
 * This file configures the Firebase SDK to connect to local emulators
 * instead of production Firebase services.
 *
 * IMPORTANT: This setup assumes Firebase emulators are running.
 * Use `npm run test:integration` which starts emulators automatically.
 */

import "@testing-library/jest-dom/vitest";
import { initializeApp, getApps, deleteApp } from "firebase/app";
import { getAuth, connectAuthEmulator, signInWithCustomToken, type Auth } from "firebase/auth";
import { getFirestore, connectFirestoreEmulator } from "firebase/firestore";
import { afterAll, beforeAll } from "vitest";

// Emulator configuration
const EMULATOR_CONFIG = {
  projectId: "demo-test-project", // Special Firebase emulator project ID
  apiKey: "fake-api-key", // Emulator doesn't validate API key
  authDomain: "localhost",
};

const EMULATOR_PORTS = {
  auth: 9099,
  firestore: 8080,
};

const fixtureDocumentUrl = (path: string) =>
  `http://127.0.0.1:${EMULATOR_PORTS.firestore}/v1/projects/${EMULATOR_CONFIG.projectId}/databases/(default)/documents/${path}`;

export async function seedFirestoreFixture(
  path: string,
  fields: Record<
    string,
    | { stringValue: string }
    | { nullValue: null }
    | { integerValue: string }
    | { arrayValue: { values: [] } }
  > = { marker: { stringValue: "rules-canary" } }
) {
  const response = await fetch(fixtureDocumentUrl(path), {
    method: "PATCH",
    headers: { Authorization: "Bearer owner", "Content-Type": "application/json" },
    body: JSON.stringify({ fields }),
  });
  if (!response.ok) throw new Error(`Firestore fixture seeding failed: ${response.status}`);
}

// The Auth emulator accepts a JSON custom token. Never send this fixture to a real project.
export async function signInLegacyFixture(auth: Auth) {
  const uid = String(crypto.getRandomValues(new Uint32Array(1))[0]! + 1);
  await signInWithCustomToken(auth, JSON.stringify({ uid }));
  await seedFirestoreFixture(`allowlist/${uid}`);
  await seedFirestoreFixture(`users/${uid}/connections/strava`, {
    uid: { stringValue: uid },
    subject: { stringValue: uid },
    provider: { stringValue: "strava" },
    schema_version: { integerValue: "1" },
    scopes: { arrayValue: { values: [] } },
    bootstrap_id: { stringValue: "test-bootstrap" },
    status: { stringValue: "active" },
    provenance: { stringValue: "legacy_uid" },
  });
  return uid;
}

export async function deleteFirestoreFixture(path: string) {
  const response = await fetch(fixtureDocumentUrl(path), {
    method: "DELETE",
    headers: { Authorization: "Bearer owner" },
  });
  if (!response.ok) throw new Error(`Firestore fixture deletion failed: ${response.status}`);
}

// Clean up any existing Firebase instances
const existingApps = getApps();
existingApps.forEach((app) => {
  void deleteApp(app);
});

// Initialize test Firebase app IMMEDIATELY (before any imports)
const testApp = initializeApp(EMULATOR_CONFIG);
const testAuth = getAuth(testApp);
const testDb = getFirestore(testApp);

// Connect to emulators
try {
  connectAuthEmulator(testAuth, `http://127.0.0.1:${EMULATOR_PORTS.auth}`, {
    disableWarnings: true,
  });
} catch {
  // Emulator already connected (ignore error)
}

try {
  connectFirestoreEmulator(testDb, "127.0.0.1", EMULATOR_PORTS.firestore);
} catch {
  // Emulator already connected (ignore error)
}

beforeAll(() => {
  // eslint-disable-next-line no-console -- test setup diagnostics
  console.log(
    [
      "✓ Connected to Firebase emulators",
      `  Auth:      http://127.0.0.1:${EMULATOR_PORTS.auth}`,
      `  Firestore: http://127.0.0.1:${EMULATOR_PORTS.firestore}`,
      `  UI:        http://127.0.0.1:4000`,
    ].join("\n")
  );
});

afterAll(async () => {
  // Clean up Firebase instances
  if (testApp) {
    await deleteApp(testApp);
  }
});

// Export test instances for use in tests
export { testApp, testAuth, testDb };
