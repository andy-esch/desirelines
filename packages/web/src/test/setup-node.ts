/**
 * Shared Vitest setup for DOM-free tests (`node` project) and the non-DOM layer
 * of `jsdom` tests. Keeps React / testing-library / DOM polyfills out of Node
 * workers so pure unit tests skip jsdom and DOM matchers.
 */

import { vi, beforeEach, afterEach } from "vitest";

class LocalStorageMock {
  private store: Record<string, string> = Object.create(null) as Record<string, string>;

  clear() {
    this.store = Object.create(null) as Record<string, string>;
  }

  getItem(key: string) {
    return this.store[key] ?? null;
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
    return keys[index] ?? null;
  }
}

// Install an in-memory localStorage via Object.defineProperty (not vi.stubGlobal):
// Vitest 5 exposes jsdom's localStorage as a getter-only global (plain assignment
// throws), and Node 26's built-in localStorage getter warns without
// --localstorage-file if vi.unstubAllGlobals() ever restores it.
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
  vi.clearAllTimers();
});

// Mock the config module to return test values; individual tests can override.
const mockConfig = {
  isDevelopment: false,
  isProduction: false,
  useFixtures: true,
  apiGatewayUrl: "https://test-api-gateway.example.com",
  emailSignIn: true,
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
