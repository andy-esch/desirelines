/**
 * Vitest setup for DOM-free tests running in the `node` project (and imported
 * by `setup.ts` for the `jsdom` project).
 *
 * Keeps React / testing-library / DOM polyfills out of the Node worker path so
 * pure unit tests start without loading jsdom or DOM matchers.
 */

import { vi, beforeEach, afterEach } from "vitest";

// In-memory localStorage mock used by storage/service tests (and by jsdom tests
// because Vitest 5 exposes jsdom's localStorage as a getter-only global).
class LocalStorageMock {
  private store: Record<string, string> = {};

  clear() {
    this.store = {};
  }

  getItem(key: string) {
    return this.store[key] || null;
  }

  setItem(key: string, value: string) {
    this.store[key] = value.toString();
  }

  removeItem(key: string) {
    delete this.store[key];
  }

  get length() {
    return Object.keys(this.store).length;
  }

  key(index: number) {
    const keys = Object.keys(this.store);
    return keys[index] || null;
  }
}

// Redefine via Object.defineProperty rather than vi.stubGlobal: Vitest 5 exposes
// jsdom's localStorage as a getter-only global (so plain assignment throws), and
// Node 26's built-in localStorage getter warns without --localstorage-file if
// vi.unstubAllGlobals() ever restores it.
const localStorageMock = new LocalStorageMock();
Object.defineProperty(globalThis, "localStorage", {
  value: localStorageMock,
  writable: true,
  configurable: true,
});

beforeEach(() => {
  localStorageMock.clear();
});

afterEach(() => {
  // Clear any pending timers
  vi.clearAllTimers();
});

// Mock the config module to return test values
// Individual tests can override this mock if they need a specific URL
const mockConfig = {
  isDevelopment: false,
  isProduction: false,
  useFixtures: true,
  apiGatewayUrl: "https://test-api-gateway.example.com",
  firebase: {
    apiKey: "test-api-key-for-vitest",
    authDomain: "test-project.firebaseapp.com",
    projectId: "test-project",
    storageBucket: "test-project.firebasestorage.app",
    messagingSenderId: "123456789012",
    appId: "1:123456789012:web:test",
    measurementId: "G-TEST",
  },
  emulators: {
    enabled: false,
    firestoreHost: "127.0.0.1",
    firestorePort: 8089,
  },
};

vi.mock("../lib/config", () => ({
  loadConfig: vi.fn(() => mockConfig),
  getConfig: vi.fn(() => mockConfig),
}));

// Note: The polling loop in src/lib/firebase.ts (waitForAuthReady) can keep
// Node.js alive. However, test files that use Firebase mock firebase/auth's
// onAuthStateChanged to immediately call the callback, which resolves the
// authReadyResolved flag and stops the polling.
//
// The teardownTimeout in vite.config.ts provides a safety net if any test
// doesn't properly mock Firebase.
