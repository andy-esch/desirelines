/** Credential and registry rules are exercised through the real client SDK. */
import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";
import { initializeApp, deleteApp } from "firebase/app";
import { connectAuthEmulator, getAuth, signInAnonymously, signOut } from "firebase/auth";
import {
  connectFirestoreEmulator,
  deleteDoc,
  doc,
  getDoc,
  getDocFromServer,
  getFirestore,
  onSnapshot,
  setDoc,
} from "firebase/firestore";
import {
  deleteFirestoreFixture,
  seedFirestoreFixture,
  testAuth,
  testDb,
} from "../test/integration-setup";

const app = initializeApp({ projectId: "demo-test-project", apiKey: "fake-key" }, "registry-rules");
const auth = getAuth(app);
const db = getFirestore(app);
connectAuthEmulator(auth, "http://127.0.0.1:9099", { disableWarnings: true });
connectFirestoreEmulator(db, "127.0.0.1", 8080);
let uid: string;

beforeAll(async () => {
  uid = (await signInAnonymously(auth)).user.uid;
  await seedFirestoreFixture(`allowlist/${uid}`);
  await seedFirestoreFixture(`users/${uid}/private/strava_tokens`);
  await seedFirestoreFixture(`users/${uid}/private/profile`);
  await seedFirestoreFixture(`users/${uid}/connections/strava`);
  await seedFirestoreFixture("provider_accounts/strava:123");
});
afterAll(async () => {
  await deleteApp(app);
});

describe("direct Firestore admission", () => {
  it("denies config and profile access to an authenticated, never-admitted UID", async () => {
    const unadmittedUid = (await signInAnonymously(testAuth)).user.uid;
    try {
      const root = `users/${unadmittedUid}`;
      for (const path of ["config/v1", "private/profile"]) {
        await seedFirestoreFixture(`${root}/${path}`);
        await expect(getDocFromServer(doc(testDb, `${root}/${path}`))).rejects.toMatchObject({
          code: "permission-denied",
        });
      }
      const config = doc(testDb, `${root}/config/v1`);
      await expect(
        setDoc(config, { schemaVersion: 1, userId: unadmittedUid, lastUpdated: "2026-11-30" })
      ).rejects.toMatchObject({ code: "permission-denied" });
      await expect(deleteDoc(config)).rejects.toMatchObject({ code: "permission-denied" });
      await expect(setDoc(doc(testDb, `allowlist/${unadmittedUid}`), {})).rejects.toMatchObject({
        code: "permission-denied",
      });
    } finally {
      await signOut(testAuth);
    }
  });

  it("blocks new config snapshots on an open listener after admission is removed", async () => {
    const admittedUid = (await signInAnonymously(testAuth)).user.uid;
    const admission = `allowlist/${admittedUid}`;
    const config = doc(testDb, `users/${admittedUid}/config/v1`);
    const update = vi.fn();
    const error = vi.fn();

    await seedFirestoreFixture(admission);
    await setDoc(config, { schemaVersion: 1, userId: admittedUid, lastUpdated: "2026-11-30" });
    const stop = onSnapshot(
      config,
      { includeMetadataChanges: true },
      (snapshot) => {
        if (!snapshot.metadata.fromCache) update(snapshot.data());
      },
      error
    );
    try {
      await vi.waitFor(() =>
        expect(update).toHaveBeenCalledWith(
          expect.objectContaining({
            userId: admittedUid,
          })
        )
      );
      await deleteFirestoreFixture(admission);
      // This emulator reevaluates the open listener on a watched document update.
      await seedFirestoreFixture(config.path);
      await vi.waitFor(
        () =>
          expect(error).toHaveBeenCalledWith(
            expect.objectContaining({ code: "permission-denied" })
          ),
        { timeout: 5000 }
      );
      await expect(getDocFromServer(config)).rejects.toMatchObject({ code: "permission-denied" });
    } finally {
      stop();
      await signOut(testAuth);
    }
  });
});

describe("server-owned identity records", () => {
  it("denies owner credential access despite a valid Firebase session", async () => {
    const tokens = doc(db, `users/${uid}/private/strava_tokens`);
    await expect(getDoc(tokens)).rejects.toMatchObject({ code: "permission-denied" });
    await expect(setDoc(tokens, { access_token: "attacker-token" })).rejects.toMatchObject({
      code: "permission-denied",
    });
  });

  it("preserves owner profile reads but rejects forged provider ownership", async () => {
    const profile = doc(db, `users/${uid}/private/profile`);
    expect((await getDoc(profile)).data()?.marker).toBe("rules-canary");
    await expect(setDoc(profile, { strava_athlete_id: 999 })).rejects.toMatchObject({
      code: "permission-denied",
    });
    await expect(getDoc(doc(db, "users/someone-else/private/profile"))).rejects.toMatchObject({
      code: "permission-denied",
    });
  });

  it("denies an admitted owner any path the rules do not name", async () => {
    const path = `users/${uid}/profile/v1`;
    await seedFirestoreFixture(path);
    await expect(getDocFromServer(doc(db, path))).rejects.toMatchObject({
      code: "permission-denied",
    });
  });

  it.each([
    "provider_accounts/strava:123",
    "identity_migration/legacy_admissions",
    "invitations/pending",
  ])("denies read/write at %s", async (path) => {
    await expect(getDoc(doc(db, path))).rejects.toMatchObject({ code: "permission-denied" });
    await expect(setDoc(doc(db, path), { uid })).rejects.toMatchObject({
      code: "permission-denied",
    });
  });

  it("keeps the initial connection record server-only", async () => {
    const connection = doc(db, `users/${uid}/connections/strava`);
    await expect(getDoc(connection)).rejects.toMatchObject({ code: "permission-denied" });
    await expect(setDoc(connection, { subject: "999" })).rejects.toMatchObject({
      code: "permission-denied",
    });
  });

  it("preserves legitimate config access while rejecting cross-user writes", async () => {
    const config = doc(db, `users/${uid}/config/v1`);
    await setDoc(config, { schemaVersion: 1, userId: uid, lastUpdated: "2026-10-25" });
    expect((await getDoc(config)).data()?.userId).toBe(uid);
    await expect(
      setDoc(doc(db, "users/someone-else/config/v1"), { userId: uid })
    ).rejects.toMatchObject({ code: "permission-denied" });
  });
});
