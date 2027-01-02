# Authentication Architecture

## Overview

Strava OAuth signs users in through Firebase Custom Auth. The API and Firestore
check [session admission](#session-admission) before serving personal data.
Signed-out users see client-side demo data.

## Auth Flow

1. The sign-in button calls `/auth/strava`. The gateway redirects to
   `/auth/start` on the configured frontend so a Hosting alias cannot strand
   the tab's session storage. The page stores a random, ten-minute intent
   and sends it to `/auth/strava?intent=…`.
2. The gateway forwards the intent to `/auth/strava/start` on the configured
   callback origin. The signed OAuth state carries the intent and is bound
   to the browser with the `__session` cookie.
3. `/auth/callback` validates state and cookie before exchanging the code,
   resolves the app UID through the registry and rechecks admission and
   bridge status in the credential write transaction. The gateway puts the
   same intent in the Firebase custom token's signed claims. If the bridge is
   retired, the account active and the activity permission granted, the callback
   saves the new tokens and issues no Firebase token. Strava may have replaced
   the stored tokens, so dropping the new ones could stop that account's
   activities. For the same reason, closing the tab doesn't stop the callback.
4. [The completion page](../../packages/web/src/routes/auth/complete.tsx)
   clears the fragment. The [auth service](../../packages/web/src/services/auth/FirebaseAuthService.ts)
   consumes the tab's intent once and rejects mismatches. It checks for an
   existing session before and during the exchange. Concurrent logins can race
   before Firebase synchronizes tabs. Firebase verifies the signature and
   issues the ID token used by the API and Firestore.

### Email sign-in

The account menu and the sign-in error page link to `/auth/email` where
`VITE_EMAIL_SIGN_IN` is `true` in the web app's `.env.*` file. Turn it on only with the
Firebase email provider: without the provider, requesting a link says that email sign-in
isn't available yet. The page shown for a retired Strava sign-in always links there.

1. [The email page](../../packages/web/src/routes/auth/email.tsx) asks Firebase to
   send a link and remembers the address in the browser for an hour.
2. The link returns to the same page, which removes it from the URL. If this browser
   didn't request it, the page asks for the address. It never takes one from the URL,
   where someone else could have put theirs.
3. A link never replaces a signed-in session. The person has to sign out first.
4. [`AuthProvider`](../../packages/web/src/contexts/AuthContext.tsx) asks for
   [admission](#invitations) at each page load. Until the server confirms it, `user` is
   null, `loading` stays true and the root layout shows the access notice instead of
   any page. A failed check offers a retry and never counts as a denial.

Strava sessions skip step 4. The API and Firestore rules check every session either way.

#### Bot check

Anyone can ask the page to email a link to any address. Firebase's reCAPTCHA integration
limits how many a bot can send. It has three modes:

| Mode | Effect |
|---|---|
| `OFF` | No check. This is the default |
| `AUDIT` | Google scores each request and blocks nothing |
| `ENFORCE` | Requests without a token are refused, and so are low scores |

`ENFORCE` alone only requires a token, which a bot can also get. The score limit is what
blocks bots, so [the script](../guides/operations.md#change-the-email-bot-check) that sets
the mode requires one.

- The check doesn't decide who gets access. [Invitations](#invitations) do.
- The page asks Firebase for the mode when it opens. It loads reCAPTCHA, with its badge,
  only in `AUDIT` or `ENFORCE`.
- **A content blocker can stop the email even in `AUDIT`**, because the Firebase SDK gives up
  when reCAPTCHA doesn't load. The page explains this.
- Google creates and uses its own reCAPTCHA key. Don't delete it or make one by hand.

[Terraform](../../terraform/modules/desirelines/identity_platform.tf) owns the APIs and the
access Google's service account needs. The mode isn't in Terraform because the provider
doesn't support it.

**App Check is a different feature** and the web app doesn't send its tokens. Don't enforce it
for Authentication or Firestore, or sign-in and saved data will stop working.

#### Sign-in email

Firebase's sign-in email can't be edited, so the gateway can send our own. It's off unless
Terraform sets `sign_in_email`. **The email page doesn't use it yet** and still asks Firebase.

`POST /v1/identity/sign-in-link` takes an address and no login:

1. The [store](../../packages/apigateway/adapters/firestore/sign_in_link_store.go) checks that the address
   has [access](#session-admission) or an open [invitation](#invitations), and counts the email.
2. Firebase makes the link. The gateway points it straight at the email page, so the email
   links to the site it comes from.
3. The [mailer](../../packages/apigateway/adapters/smtp/mailer.go) sends
   [the message](../../packages/apigateway/internal/signinlink/message.go) over SMTP with TLS.

- **Everyone gets the same answer** after at least two seconds, whether or not an email was sent. If
  sending fails, the person is told to try again, which shows that their address has access.
  Reaching the daily total gives the usual answer. Either way, an [alert](../runbooks/sign-in-email-failing.md) fires.
- **A new link cancels earlier ones.** The gateway ignores repeat requests for a minute, so that
  nobody can keep breaking a link that's on its way.
- [The limits](../../packages/apigateway/internal/signinlink/handler.go) are per address and per day.
  Firestore keeps them in `sign_in_emails/today`, under a hash of each address, and deletes them
  about a day after the day ends. Deleting an account doesn't remove them sooner.
- The [bot check](#bot-check) doesn't cover this route. Strangers can't make it send anything.
- Logs never hold the address or the link.
- The gateway's role can make a link for any login, so someone who controlled the gateway could sign in as anyone.

To turn it on, see [the bootstrap guide](../guides/bootstrap.md#send-our-own-sign-in-email-optional).

#### New sign-ups

`protect_sign_ups` in [Terraform](../../terraform/modules/desirelines/identity_platform.tf) stops
people creating their own logins and turns on Google's sign-in log. An existing email login
still works. Strava sign-in with this on hasn't been tested on a hosted project. Two alerts use the log: one for each new login, and one for a burst of refused attempts. See
[the runbook](../runbooks/unexpected-sign-ups.md).

- To let someone new in, set `allow_new_sign_ups` to `true` and deploy. Set it back afterwards.
- An administrator can still create a login in the Firebase console. That doesn't raise the alert.
- The email page tells anyone who asks that an address has no login. The [bot check](#bot-check) is what
  stops someone testing many addresses.
- The log holds email and IP addresses. Don't copy them elsewhere.

## Session admission

[The API](../../packages/apigateway/internal/auth/session.go) and
[Firestore rules](../../firestore.rules) require `allowlist/{uid}` and an
active account. A seeded Strava bridge requires an explicit null
`bridge_retired_at` and no `sign_in_email`. Email sessions require the verified
address to match `sign_in_email` exactly. Firebase uses `password` for email links
too, so the provider alone cannot prove how a user signed in. New
email accounts need an [invitation](#invitations), which is disabled.

Existing accounts may have no `users/{uid}` parent. Only a custom session
with an active `legacy_uid` connection matching both UID and subject can use that
compatibility path. Seed and verify the account state before removing it.

### Invitations

A Firebase login alone grants nothing. After email sign-in, the client calls
`POST /v1/identity/admission`, which accepts a login without app access. So does
[account deletion](#account-deletion). Admission confirms an admitted session, or claims
one open invitation and creates `allowlist/{uid}` and `users/{uid}` in the same
[transaction](../../packages/apigateway/adapters/firestore/invitation_store.go).

New claims stay off unless `identity_migration/independent_accounts` has boolean
`invitations`, `enrollment` and `connections` fields and `invitations` is true.
A missing or malformed document disables them. Turning the gate off leaves
admitted accounts working.

A login that predates its invitation, has ever had a password, has another provider or
belongs to an existing account needs owner review. Accounts are never merged by
email, and an old claim never restores removed access.

The password check stops someone who registers an invited address with their own
password and gets the invitee to open Firebase's address-verification email. That
person's session survives the verification, a later sign-in link and removal of the
password, and its token looks like a link's. The
[login reader](../../packages/apigateway/adapters/firebase/logins.go) checks the login
itself, including whether it ever had a password. This also refuses an invitee whose link
removed someone else's unverified password. To resolve a refused claim, confirm who owns the address, delete the login in
Firebase and have the invitee request a new link. Their open invitation still works.
A password set after admission doesn't affect access.

The owner issues invitations with an explicit target:

```sh
just identity-invite issue --project PROJECT --database DATABASE --confirm-project PROJECT \
  --email PERSON@EXAMPLE.COM --app-url https://APP_HOST
just identity-invite revoke --project PROJECT --database DATABASE --confirm-project PROJECT \
  --email PERSON@EXAMPLE.COM
just identity-invite list --project PROJECT --database DATABASE
```

The command uses Application Default Credentials and sends no email. Output contains
addresses and UIDs, so keep it private. `revoke` covers unclaimed invitations only.

`issue` refuses an address that already has a login, including one left by someone
who tried to sign in before being invited or after their invitation expired.
Confirm who owns it, then delete the unused login in Firebase and issue again.

Before enabling invitations:

- Turn on [account deletion](#account-deletion) so that someone who never connects
  Strava can be deleted. Unclaimed invitations stay until an operator deletes them.
- The email sign-in page must be live, with the Firebase email provider on and the
  [bot check](#bot-check) in `ENFORCE`.
- If [new sign-ups](#new-sign-ups) are closed, set `allow_new_sign_ups` to `true` and deploy before
  you send an invitation. Otherwise the invitee can't get a link. Close them again once
  they have signed in.
- Verify on a hosted project, with the gateway's own service account, that a login
  that has or had a password is refused and a link-only login is admitted. The gateway's
  role can't read password hashes, so this relies on the other fields Firebase returns.
  The Auth emulator doesn't enforce roles and cannot prove this.

### Account deletion

A connected account is deleted by disconnecting at Strava. `POST /v1/identity/deletion`
covers people who never connected. It is off unless Terraform sets
`enable_account_deletion`. The button is in Settings and only appears for email sessions.

The caller must have signed in by email in the last five minutes and must send their own
UID as confirmation. In one transaction, the gateway removes admission and sets the
account to `deleting`. It then asks the deletion service to
[remove the data and the login](../guides/deauthorization-cleanup.md#account-deletion-without-a-provider).

Closing the page doesn't interrupt this. If a step fails, the caller gets a 503 and can
repeat the call, even though their access may have ended. If they don't, the account can
stay in `deleting`. The gateway logs `Account deletion did not finish` with the UID and
an alert tells the operator to
[send the request](../runbooks/dlq-deletion-service.md#recover-an-account-deletion).

### Session checks

The gateway checks the verified session on each request. Its positive cache
keys on UID, provider, email and verification status. Removal can take up to
the configured TTL to reach a warm instance. The OAuth callback checks
admission without that cache. Invalid tokens return 401, denied sessions 403
and unavailable checks 503. A retired Strava session gets `SIGN_IN_RETIRED`.

**Identity model**: the Firebase UID identifies app data and PostgreSQL `user_id`.
The registry maps a Strava subject to that UID; existing users retain their
numeric UIDs. The callback never derives a UID from an athlete ID or falls back
when ownership is absent, inactive or inconsistent. Persistence and backfill use
resolved app UIDs. Deauthorization cleanup uses the captured binding described
in the [ownership handoff](../guides/deauthorization-cleanup.md).

**User States**:

| State | Result |
|-------|--------|
| Not signed in | Client-side generated demo data (no API calls) |
| Signed in and admitted | Real data from PostgreSQL via API Gateway |
| Not on allowlist | Redirect to `/auth/error?error=not_invited` |
| OAuth denied | Redirect to `/auth/error?error=access_denied` |
| Activity permission not granted | Redirect to `/auth/error?error=insufficient_scope` |
| Retired Strava sign-in | Save the new Strava tokens, then redirect to `/auth/error?error=sign_in_moved` |

## Security Properties

**Secure**:

- Server-side JWT validation (Firebase Admin SDK)
- OAuth callback CSRF protection via an expiring signed state token (exact HS256)
  bound to a Secure, HttpOnly, SameSite=Lax, host-only `__session` cookie
- Custom token delivered via URL fragment (never sent to server in logs or Referer headers)
- `Cache-Control: no-store` by default on authenticated responses (including
  auth rejections), with `Cache-Control: private, max-age=...` and
  `Vary: Authorization` on immutable past-year activity and routes-map reads

**Access control**:

- Admission and account state are server-owned.
- Strava tokens at `users/{uid}/private/strava_tokens` are denied to client SDKs
  by [Firestore rules](../../firestore.rules). Admitted owners can read profile
  metadata. Profile writes are server-only. The
  [registry bootstrap](../guides/activity-connection-registry.md) excludes legacy
  profile and token fields as evidence because clients could write them.

## Firestore User Config

User settings (preferences, goals, annotations) stored in Firestore at `users/{userId}/config/v1`.

**Security rules**: [firestore.rules](../../firestore.rules) owns the executable
policy. Profile reads and config access require the [admitted session](#session-admission).
Config creates and updates also require
`schemaVersion`, `userId` and `lastUpdated`, with a matching `userId`.
Follow the [sign-in rollout](../guides/deployment.md#sign-in-rollout) before
enabling email.

The gateway requires verified, sealed bootstrap evidence through
[`identity-rollout.json`](../../scripts/ci/identity-rollout.json). Missing or inactive
ownership or removed admission returns `not_invited`. Conflicting ownership or backend failures return
`server_error`. Retry OAuth after transient failures; an in-flight grant is never
retargeted to a newly resolved UID. OAuth exchanges and Firebase Auth calls stay
outside Firestore transaction retries. Rollback must retain registry-aware
admission/deletion and the current reviewed rules; never remove sealed mappings.
See the [registry contract and rollout](../guides/activity-connection-registry.md).

**Webhook ownership**: the [dispatcher](../../packages/dispatcher/README.md#architecture)
resolves the provider subject before app UID admission and credential access. Its
cache rechecks ownership on hits; refresh/deletion transactions retain the captured
UID/subject pair across retries. Missing/conflicting mappings remain retryable
errors, distinct from missing credential documents. Python
[backfill credentials](../../packages/stravapipe/src/stravapipe/adapters/firestore/token_store.py)
use the resolved UID and conditional rotation writes, with external OAuth
outside transactions. Persistence and backfill also use resolved app UIDs;
provider IDs remain separate external mappings.

**Whose config**: the web client holds one session's config in one store
(`UserConfigProvider`), with one cache entry for the whole document and one listener.
Components read and save it through the section hooks (`usePreferences`, `useGoals`,
`useAnnotations`, `useAllGoals`); a scan test
(`packages/web/src/services/config/storeBoundary.test.ts`) keeps every other module from
reaching Firestore or the demo's storage around it.

- Signed in: the document at `users/{uid}/config/v1`, the uid being the Firebase UID
  (retained numeric IDs for legacy accounts).
- Signed out: the demo's own storage on the device, under `demo.` keys in localStorage.
  It never reads the account's document, and the account never reads it.

## Local Development

**Demo Mode** (recommended for UI work):

- No backend required — data generated client-side
- Just run `npm run dev` in `packages/web/`

**Authenticated Mode** (for testing auth flows):

- Run `just start-frontend` to start Firebase emulators + API Gateway + PostgreSQL
- Uses Firebase Auth Emulator for real JWT minting/verification
- A mock Strava adapter (`MockOAuthClient`) replaces the real Strava OAuth redirect — clicking "Sign in with Strava" instantly completes the OAuth flow via the gateway's own callback URL
- A mock auth store discards credential writes and accepts local custom sessions. An
  explicit connection fixture resolves only the configured `MOCK_ATHLETE_ID`.
- The middleware verifies Firebase ID tokens against the emulator. The
  [Compose emulator](../../local-dev/containers/firebase-emulators/README.md#files)
  runs open. CI mounts the actual Firestore rules.
- Firebase Emulator UI available at `http://localhost:4000`
- The email page skips the bot check with the emulator
- The gateway prints its [sign-in email](#sign-in-email) in its log instead of sending it, for any address

```
Local dev flow:
1. User clicks "Sign in with Strava"
2. The normal browser handoff runs with the gateway callback as the mock authorization URL
3. HandleCallback validates state JWT, calls MockOAuthClient.ExchangeCode → hardcoded athlete
4. MockAuthStore.WriteAuthData → no-op
5. Firebase Admin SDK mints custom token against Auth emulator
6. Frontend signInWithCustomToken() against Auth emulator → real session
7. All API calls carry real Firebase ID tokens, verified by real auth middleware
```

See the [local frontend setup](../guides/frontend-local-dev.md).

## Key Files

| Component | File |
|-----------|------|
| OAuth handler | `packages/apigateway/internal/auth/handler.go` |
| Email admission | `packages/apigateway/internal/invitation/handler.go` |
| Firebase login reader | `packages/apigateway/adapters/firebase/logins.go` |
| Sign-in email | `packages/apigateway/internal/signinlink/handler.go` |
| Auth interfaces | `packages/apigateway/internal/auth/interfaces.go` |
| Auth middleware | `packages/apigateway/middleware/auth.go` |
| Strava OAuth client | `packages/apigateway/adapters/strava/oauth.go` |
| Mock Strava OAuth | `packages/apigateway/adapters/strava/mock_oauth.go` |
| Firestore auth store | `packages/apigateway/adapters/firestore/auth_store.go` |
| Mock auth store | `packages/apigateway/adapters/mock/auth_store.go` |
| Firebase init | `packages/web/src/lib/firebase.ts` |
| Auth service | `packages/web/src/services/auth/FirebaseAuthService.ts` |
| Auth context | `packages/web/src/contexts/AuthContext.tsx` |
| Auth start route | `packages/web/src/routes/auth/start.tsx` |
| Email sign-in route | `packages/web/src/routes/auth/email.tsx` |
| Auth complete route | `packages/web/src/routes/auth/complete.tsx` |
| Auth error route | `packages/web/src/routes/auth/error.tsx` |
| API client | `packages/web/src/api/client.ts` |
| User config | `packages/web/src/services/userConfigService.ts` |
| User config store | `packages/web/src/contexts/UserConfigProvider.tsx`, `packages/web/src/services/config/` |
| Firestore rules | `firestore.rules` |
| Terraform config | `terraform/modules/desirelines/cloud_run.tf` |
