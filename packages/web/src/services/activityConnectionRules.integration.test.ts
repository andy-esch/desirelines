/** Credential and registry rules are exercised through the real client SDK. */
import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";
import { initializeApp, deleteApp } from "firebase/app";
import {
  connectAuthEmulator,
  createUserWithEmailAndPassword,
  getAuth,
  sendSignInLinkToEmail,
  signInAnonymously,
  signInWithEmailLink,
  signOut,
} from "firebase/auth";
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
  signInLegacyFixture,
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
  uid = await signInLegacyFixture(auth);
  await seedFirestoreFixture(`users/${uid}/private/strava_tokens`);
  await seedFirestoreFixture(`users/${uid}/private/profile`);
  await seedFirestoreFixture("provider_accounts/strava:123");
});
afterAll(async () => {
  await deleteApp(app);
});

describe("direct Firestore admission", () => {
  it("keeps invitations, feature gates and move records server-only, even for an admitted owner", async () => {
    await seedFirestoreFixture("invitations/test-invitation");
    await seedFirestoreFixture("identity_migration/independent_accounts");
    await seedFirestoreFixture(`uid_migrations/${uid}`);
    try {
      for (const path of [
        "invitations/test-invitation",
        "identity_migration/independent_accounts",
        `uid_migrations/${uid}`,
      ]) {
        await expect(getDocFromServer(doc(db, path))).rejects.toMatchObject({
          code: "permission-denied",
        });
        await expect(setDoc(doc(db, path), { invitations: true })).rejects.toMatchObject({
          code: "permission-denied",
        });
      }
    } finally {
      await deleteFirestoreFixture("invitations/test-invitation");
      await deleteFirestoreFixture("identity_migration/independent_accounts");
      await deleteFirestoreFixture(`uid_migrations/${uid}`);
    }
  });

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

  it("requires an active matching legacy connection when the parent is absent", async () => {
    const legacy = await signInLegacyFixture(testAuth);
    const root = `users/${legacy}`;
    const profile = doc(testDb, `${root}/private/profile`);
    try {
      await expect(getDocFromServer(profile)).resolves.toBeDefined();
      await seedFirestoreFixture(`${root}/connections/strava`, {
        uid: { stringValue: legacy },
        subject: { stringValue: "different-owner" },
        status: { stringValue: "active" },
        provenance: { stringValue: "legacy_uid" },
      });
      await expect(getDocFromServer(profile)).rejects.toMatchObject({ code: "permission-denied" });
      await deleteFirestoreFixture(`${root}/connections/strava`);
      await expect(getDocFromServer(profile)).rejects.toMatchObject({ code: "permission-denied" });
    } finally {
      await signOut(testAuth);
    }
  });

  it("requires an explicit bridge for custom sessions on a seeded account", async () => {
    const uid = await signInLegacyFixture(testAuth);
    const root = `users/${uid}`;
    const profile = doc(testDb, `${root}/private/profile`);
    try {
      await deleteFirestoreFixture(`${root}/connections/strava`);
      await seedFirestoreFixture(root, { state: { stringValue: "active" } });
      await expect(getDocFromServer(profile)).rejects.toMatchObject({ code: "permission-denied" });
      await seedFirestoreFixture(root, {
        state: { stringValue: "active" },
        bridge_retired_at: { nullValue: null },
      });
      await expect(getDocFromServer(profile)).resolves.toBeDefined();
    } finally {
      await signOut(testAuth);
    }
  });

  it("denies anonymous sessions even on an allowlisted UID", async () => {
    const { user } = await signInAnonymously(testAuth);
    await seedFirestoreFixture(`allowlist/${user.uid}`);
    await seedFirestoreFixture(`users/${user.uid}`, { state: { stringValue: "active" } });
    await expect(
      getDocFromServer(doc(testDb, `users/${user.uid}/config/v1`))
    ).rejects.toMatchObject({
      code: "permission-denied",
    });
    await signOut(testAuth);
  });

  it("denies an unverified password session even when the address matches", async () => {
    const email = `${crypto.randomUUID()}@example.test`;
    const { user } = await createUserWithEmailAndPassword(testAuth, email, crypto.randomUUID());
    try {
      await seedFirestoreFixture(`allowlist/${user.uid}`);
      await seedFirestoreFixture(`users/${user.uid}`, {
        state: { stringValue: "active" },
        sign_in_email: { stringValue: email },
      });
      await expect(
        getDocFromServer(doc(testDb, `users/${user.uid}/config/v1`))
      ).rejects.toMatchObject({
        code: "permission-denied",
      });
    } finally {
      await signOut(testAuth);
    }
  });

  it("requires a verified email, matching account and admission for an email-link session", async () => {
    const email = `${crypto.randomUUID()}@example.test`;
    await sendSignInLinkToEmail(testAuth, email, {
      url: "http://localhost/auth/email",
      handleCodeInApp: true,
    });
    const response = await fetch(
      "http://127.0.0.1:9099/emulator/v1/projects/demo-test-project/oobCodes"
    );
    const { oobCodes }: { oobCodes: { email: string; oobLink: string }[] } = await response.json();
    const link = oobCodes.find((code) => code.email === email);
    if (!link) throw new Error("No emulator sign-in link");
    const { user } = await signInWithEmailLink(testAuth, email, link.oobLink);
    const root = `users/${user.uid}`;
    const profile = doc(testDb, `${root}/private/profile`);
    const denied = () =>
      expect(getDocFromServer(profile)).rejects.toMatchObject({ code: "permission-denied" });
    const account = (address: string) =>
      seedFirestoreFixture(root, {
        state: { stringValue: "active" },
        sign_in_email: { stringValue: address },
      });
    try {
      await account(email);
      await denied();
      await seedFirestoreFixture(`allowlist/${user.uid}`);
      await account("other@example.test");
      await denied();
      await account(email);
      await expect(getDocFromServer(profile)).resolves.toBeDefined();
      await expect(setDoc(doc(testDb, root), { state: "active" })).rejects.toMatchObject({
        code: "permission-denied",
      });
      await seedFirestoreFixture(root, {
        state: { stringValue: "deleting" },
        sign_in_email: { stringValue: email },
      });
      await denied();
    } finally {
      await signOut(testAuth);
    }
  });

  it.each(["admission removed", "bridge retired", "deleting"])(
    "denies an open listener after %s",
    async (change) => {
      const admittedUid = await signInLegacyFixture(testAuth);
      const admission = `allowlist/${admittedUid}`;
      const config = doc(testDb, `users/${admittedUid}/config/v1`);
      const update = vi.fn();
      const error = vi.fn();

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
        if (change === "admission removed") {
          await deleteFirestoreFixture(admission);
        } else {
          await seedFirestoreFixture(`users/${admittedUid}`, {
            state: { stringValue: change === "deleting" ? "deleting" : "active" },
            bridge_retired_at:
              change === "deleting" ? { nullValue: null } : { stringValue: "2026-12-27" },
          });
        }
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
    }
  );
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
    "identity_migration/independent_accounts",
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
