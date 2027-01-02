# Activity connection registry

The registry separates a Strava account from the Firebase UID that owns it.
Bootstrap preserves existing Firebase UIDs, credential paths and activity ownership.

## Contract

Go's [activityconnection](../../packages/shared/activityconnection/) package and
Python's [activity_connection](../../packages/stravapipe/src/stravapipe/adapters/firestore/activity_connection.py)
share the [contract fixture](../../schemas/test-fixtures/activity_connection.json).
The same record is stored at both paths:

- `provider_accounts/strava:{subject}`: one UID per canonical positive decimal Strava ID.
- `users/{uid}/connections/strava`: one active Strava account per UID.

Scope names use lowercase ASCII `[a-z0-9_:]+`; duplicate scopes are invalid.
The [shared scope cases](../../schemas/test-fixtures/activity_connection_scopes.json)
exercise both validators. Fields are `schema_version`, `uid`, `provider`, `subject`,
`scopes`, `status`, `provenance` and `bootstrap_id`. UIDs are opaque. Records contain no credentials;
client SDK access is denied. Both ownership directions are claimed atomically;
conflicts, incomplete pairs and inactive connections fail closed. OAuth exchanges
and Firebase Auth calls stay outside retryable Firestore transactions.

Legacy bootstrap uses provenance `legacy_uid`, preserves UID = original athlete
ID and records an operation ID. Scopes start empty because legacy token/profile
fields are not trusted evidence. Bootstrap never copies or rotates tokens.
Future OAuth connection work supplies verified scopes independently.

Registry `active` means the ownership pair can be resolved; it does not establish
a usable Strava grant. Provider operations still require real credentials.

## Ownership readers

Go's [Store.Resolve](../../packages/shared/activityconnection/store.go) and
Python's [ConnectionResolver.resolve](../../packages/stravapipe/src/stravapipe/adapters/firestore/activity_connection.py) return only an
active, matching pair. Keep the returned UID separate from the provider subject:
UIDs identify app data and credentials; subjects identify Strava accounts.

An absent or inactive lookup returns `ErrNotFound` / `ConnectionNotFoundError`.
Malformed or inconsistent pairs return `ErrConflict` / `ConnectionConflictError`;
SDK and network failures propagate separately.

For a caller-owned credential transaction, use Go's `ResolveInTransaction` or
Python's `resolve_in_transaction` so ownership and credentials share a snapshot.
Finish reads before writes, as required by [Firestore transactions](https://firebase.google.com/docs/firestore/manage-data/transactions).
Bind a refresh write to the UID/subject pair that supplied its credentials, and
keep external OAuth/Auth calls outside retryable callbacks.

These readers do not establish app admission, verify a provider grant or prove
rollout readiness. Callers enforce those boundaries separately. The gateway
adopts these readers for sign-in and credential writes; the
[dispatcher](../../packages/dispatcher/README.md#architecture) uses them for
admission, credential/cache reads, refresh and token deletion.
[Python backfill](../../packages/stravapipe/README.md#configuration) binds credential
reads, rotation writes and activity persistence to the resolved pair.
[Deauthorization cleanup](deauthorization-cleanup.md) carries that pair across
retries. All three service images require the bootstrap, verification and sealing
steps below.

[The release declaration](../../scripts/ci/identity-rollout.json) records which
service images depend on bootstrapped ownership. Set an image's requirement in
the same PR that wires its runtime consumers. The release producer validates
the declaration and includes it in every image's build inputs; it neither enables
independent enrollment nor performs a bootstrap.

### Connection generation

The generation is the lookup document's Firestore
[`createTime`](https://firebase.google.com/docs/firestore/reference/rest/v1/projects.databases.documents#Document),
encoded as UTC RFC 3339 at full precision and scoped to the provider and subject.
Repeated claims and token rotations retain it. Reconnect must activate a fresh
pair and credentials together after cleanup. A recreated lookup gets a new
generation even when the UID and subject match.

The [dispatcher credential path](../../packages/dispatcher/README.md#architecture)
enforces this generation. Reconnect activation also requires generation checks
on queued work, writers, and purges. See the
[generation-aware deauthorization handoff](deauthorization-cleanup.md#generation-aware-delivery).

#### Activity events and backfill

The [dispatcher](../../packages/dispatcher/adapters/pubsub/publisher.go) attaches
its captured binding to create, update and delete Pub/Sub messages:

| Attribute | Value |
| --- | --- |
| `activity_owner_version` | `1` |
| `activity_owner_provider` | `strava` |
| `activity_owner_uid` | Captured app UID |
| `activity_owner_subject` | Captured Strava athlete ID, matching the webhook `owner_id` |
| `activity_owner_generation` | Captured lookup creation timestamp |

The [analytics row publisher](../../packages/dispatcher/adapters/pubsub/publisher.go)
also carries these attributes alongside the existing CDC body. They retain the
owner for replay, including DELETE rows that only carry a key and CDC fields.
The direct BigQuery subscription consumes the row body. Generation enforcement
requires a writer that checks the captured binding in its write transaction.

The [writer](../../packages/stravapipe/src/stravapipe/cloudrun/postgres_writer_app.py)
checks the complete binding against the active registry pair before opening a
PostgreSQL transaction. If that connection was removed, held for disconnection or
replaced by a newer generation for the same UID, the writer acknowledges the event,
logs it, counts it and writes nothing. It retries when the registry can't be read, the
pair is inconsistent, or the athlete now belongs to another UID. An untagged delivery
uses the legacy registry routing and carries no generation, so a missing connection is
retried too. [DLQ replay](../runbooks/dlq-redrive.md) preserves the
original attributes.

Verify that the binding-aware writer serves all traffic in each environment
before deploying the publisher there. Keep that writer capability on rollback
until every publisher has stopped emitting bindings and tagged deliveries have
drained from in-flight requests, the source subscription and its DLQ. To verify
tagged delivery, find a dispatcher log with
`jsonPayload.activity_owner_version="1"` and match its `message_id` to the
writer's `pubsub_message_id`.

Each [backfill execution](../../packages/stravapipe/src/stravapipe/cloudrun/backfill_job.py)
captures one generation for its credential reads, refresh writes and activity
batches, including in-process retries. Writer and backfill pass that captured
binding to the [staged PostgreSQL check](activity-ownership-fences.md#connection-generation-preparation).

## Inventory and review

The [operator command](../../packages/apigateway/cmd/connection-registry/main.go)
requires explicit project and database flags. It uses Application Default
Credentials and reads `POSTGRES_CONNECTION_STRING` without printing it. Its
Postgres inventory runs in a read-only transaction and requires a role that can
see every activity owner; RLS-filtered snapshots and multi-host failover URLs
are refused. The manifest binds the non-secret Postgres host/port/database as well
as Firebase's target. Keep reports/manifests in a private operator workspace; they contain UIDs, never tokens or profile payloads.

```sh
just connection-registry --mode inventory --project PROJECT --database DATABASE > inventory.json
```

Inventory cross-checks Firebase UID/admission document IDs, provider metadata,
Firestore user paths and persisted PostgreSQL owners. Client-writable legacy
profile fields can identify a mismatch, never establish a mapping. Inventory
lists absent legacy profile/credential paths in `missing_legacy_documents`,
without reading credential payloads. A numeric UID alone is
insufficient: the owner must attest that approved UIDs were issued by the legacy
server flow. Unknown provenance and conflicts stop apply.

Create a reviewed manifest; do not blindly turn inventory output into approval:

```json
{
  "project": "PROJECT",
  "database": "DATABASE",
  "postgres_target": "DATABASE_HOST:5432/DATABASE_NAME",
  "operation_id": "legacy-bootstrap-1",
  "reviewed_legacy_uids": true,
  "uids": ["123"],
  "excluded": {"456": "allowlist-only; not previously enrolled, keep admission frozen"}
}
```

Every eligible candidate must be included. Blocking mismatches/orphans cannot
be overridden by exclusions; fix their cause and regenerate inventory. Exclusions
only disposition non-admitted identities such as allowlist-only entries. They receive no
mapping and cannot newly sign in while admissions are frozen. Reusing a manifest
refuses newly appeared or changed owners; it is not a stale snapshot override.

An admitted, existing legacy UID can own preserved activities without provider
documents. To bootstrap that owner, explicitly acknowledge the exact absent
document names in the reviewed manifest, for example:

```json
{"missing_legacy_documents": {"123": ["profile", "strava_tokens"]}}
```

Only claimed UIDs and those two names are accepted. Omit the field when both
documents exist; old manifests still reject missing documents. Any change in
their presence requires fresh inventory and review. Acknowledgement cannot
override identity/admission failures, profile mismatches or ownership conflicts.
Bootstrap creates neither private document and does not restore provider access.

### Moved accounts

An account the owner moves off its athlete ID keeps the same `subject` under a new UID, with
provenance `owner_move` and the migration's name in `bootstrap_id`. Images built before this value
existed reject the record, so the deployment guard must refuse them before any account moves.

Inventory finds moved accounts from the registry alone and lists them under `moved`. Compare
`activities` there with the count before the move. Name each one in the manifest, by UID and
athlete ID:

```json
{"uids": [], "moved": {"NEW_UID": "123"}}
```

Verify then also requires:

- admission, and an enabled login with a verified email and no other provider
- an active account with that email and Strava sign-in retired
- no login, admission, Firestore documents or PostgreSQL rows under the old UID
- the same athlete ID in the profile and in every activity
- a connection row in PostgreSQL

For every account, a connection row in PostgreSQL must have the registry's generation. A missing
profile or token document needs the same acknowledgement as before. Apply refuses a manifest that
names a moved account.

### Check an account before moving it

`move-check` reports whether one account can [move](#move-an-account) from its athlete ID to an
email login. It only reads.

```sh
just connection-registry --mode move-check --project PROJECT --database DATABASE --old-uid 123 --new-uid NEW_UID
```

The new login has to exist first, made by opening an emailed link. If
[new sign-ups](../architecture/authentication.md#new-sign-ups) are closed, set `allow_new_sign_ups` to
`true` and deploy, sign in once with a [link made by hand](operations.md#make-a-sign-in-link-by-hand), then
close them again.

Set `POSTGRES_CONNECTION_STRING` to the `admin` login. It owns the tables, so
[row-level security](postgres-rls.md) doesn't hide rows from it, and only an owner can change
connection rows. The service logins can't.

The report names both logins and the new login's email address, so keep it private. It lists every
problem and exits with an error until there are none. It checks that:

- the new login uses only emailed links, never had a password, has no open or claimed invitation and
  owns nothing
- the old account is admitted and active, with a matching connection in Firestore and PostgreSQL and
  no documents that a move wouldn't expect
- the registry is frozen and sealed, the `enrollment` gate is on, and PostgreSQL enforces connection
  generations
- the Strava token lasts at least another hour, so that routine renewal doesn't change it part-way
- the writer and both deletion subscriptions are held
- those queues, the guarded analytics queue and their dead-letter queues have been empty for ten minutes
- no other move is unfinished
- the guarded analytics connections table is empty, because a move doesn't update it
- no service or job is being deployed in `--region`, no job is running, the guarded analytics schedule is
  paused, and the readiness canary doesn't read this account

`confirm_by_hand` lists what the command can't see: the owner's agreement, paused deploys, how long
deliveries have been held, and the backup. In a dev project, `--allow-missing-grant` accepts an account
with neither a Strava profile nor tokens.

**Holding deliveries.** A subscription is held when it has no push endpoint. Pub/Sub then keeps its
messages, for up to seven days, until the endpoint returns. Hold deliveries instead of blocking the
webhook, because Strava stops retrying after a few attempts. Pause deploys first: any Terraform apply
puts the endpoints back. Then wait at least ten minutes, because queue sizes arrive late.

**The answer can go stale.** The dispatcher keeps running during a hold. An activity event published
before a move names the old UID, and the writer refuses it afterwards. A disconnect deletes the Strava
token at once, and only the rest of the cleanup waits in the queue. If either arrives, resume deliveries,
let the queues drain and start again.

### Move an account

**A move can't be undone.** Rehearse it in dev first. Activities are missing from the app until it
finishes, normally within a few minutes.

1. Pause deploys, backfills and the guarded analytics schedule.
2. Hold deliveries by clearing the push endpoint of the `postgres-writer`, `deletion-service` and
   `account-deletion` subscriptions. Record each subscription's settings first. Wait ten minutes.

   ```sh
   gcloud pubsub subscriptions modify-push-config SUBSCRIPTION --project PROJECT --push-endpoint=""
   ```

3. Create a PostgreSQL backup branch, and confirm that Firestore's recovery window covers the move.
4. Turn on the two settings that a move needs. Nothing else should have them on yet.

   - In the Firebase console, set `enrollment` to true in `identity_migration/independent_accounts`.
   - In PostgreSQL, refuse writes that don't match the account's current connection. First check that the
     running writer and backfill use protocol 2 in
     [identity-rollout.json](../../scripts/ci/identity-rollout.json).

     ```sh
     echo "UPDATE desirelines.activity_connection_write_policy SET enforce_generation=TRUE WHERE singleton" \
       | ./scripts/database/connect.sh ENV --admin
     ```

   This is only for the move. Keeping the second one on needs its own
   [release](activity-ownership-fences.md#connection-generation-preparation).

5. Run `move-check` until it is `ready`. Compare `postgres_target` with the live database's address:
   the backup holds the same rows, so nothing else would reveal a mix-up.
6. Move the account:

   ```sh
   just connection-registry --mode move --project PROJECT --database DATABASE --confirm-project PROJECT \
     --old-uid 123 --new-uid NEW_UID --new-email EMAIL --backup BRANCH \
     --postgres-target HOST:5432/NAME --deliveries-held
   ```

   In dev, add `--allow-missing-grant` if `move-check` needed it.

7. Once it prints `finished`, set both settings back to false. Do the same if you give up before the
   move starts. Running the command again afterwards complains about the second setting, even though the
   move is complete.
8. Read the held messages without acknowledging them. Any that name the old UID will be refused, so note
   them. Backfill the year of each added or changed activity first. Then delete each deleted one from
   PostgreSQL. If one is a disconnect, settle it before going on.
9. Resume deliveries and the schedule by applying Terraform, then allow deploys again. The
   messages you noted may reach the dead-letter queues and raise an alert. They are settled, so acknowledge
   them there and don't replay them.
10. Run [verify](#moved-accounts), sign in by email and compare the activity count. Then delete the
    backup branch. The account now opens only by email, so keep that sign-in method on.

It prints the record after each step. The output names both logins, so keep it private.

| Step | What is done |
| --- | --- |
| `recorded` | Nothing has moved |
| `switched` | The new login owns the account, and Strava sign-in is off |
| `locked_out` | The old login is disabled and its sessions have ended |
| `rows_moved` | PostgreSQL names the new login |
| `verified` | Nothing is left under the old UID except its disabled login |
| `finished` | The old login and the move record are deleted |

**If it stops,** it says why and names the last confirmed step. Settle that, then run the same command
again. It continues from there, and prints `finished` if nothing is left to do. The move may be one step
further than it says, because a reply can get lost. So never delete the move record to start over without
reading `step` in `uid_migrations/NEW_UID` first: only `recorded` means that nothing has moved. If
deliveries resumed in the meantime, hold them again and wait ten minutes. Both settings must still be on.

If the rows changed during the hold, it stops before moving them. When the change was real, such as a
deleted activity, set `activities` and `deletion_fences` in `uid_migrations/NEW_UID` to match. If rows are missing
after they moved, find out why and compare with the backup branch before changing anything.

## Owner-controlled rollout

These commands are for a reviewed maintenance window, not automatic deployment.
No live bootstrap is performed by tests or by merging this code.

The [deploy script](../../scripts/ops/deploy/deploy-web.sh), invoked with
`just deploy-web ENV` from the reviewed checkout, publishes Hosting and rules.
GitOps web deploys publish Hosting only. Confirm that [firebase.json](../../firebase.json)
targets the database being bootstrapped. Before freezing, compare the published
source with [firestore.rules](../../firestore.rules) in the target database's
[Firestore Rules tab](https://docs.cloud.google.com/firestore/native/docs/security/get-started#use_the_google_cloud_console)
(Cloud console → database → Security). Record the project, database, deployed
commit and published ruleset in the rollout checkpoint. Stop on a mismatch;
emulator tests and a successful Hosting deployment do not verify hosted rules.

1. Deploy registry-aware legacy deletion and the gateway's transactional admission
   check. Deploy and verify credential-denial rules before any bootstrap writes.
2. Freeze admissions, let in-flight legacy sign-ins settle, then refresh inventory
   and review the manifest. The freeze initially denies unmapped legacy sign-ins;
   existing sessions continue. Applied, still-admitted mappings permit sign-in.
3. Apply and verify. Existing mappings are never overwritten, and partial runs
   resume using the same operation ID. Resolve failures before sealing.
4. Seal rollback, then run read-only verify again. Use the **post-seal** summary
   and control updateTime for the deployment checkpoint; pre-seal evidence cannot
   prove the sealed registry. Resolver deployment waits for that checkpoint.
   Preserve mappings after sealing. Independent admission remains disabled until
   its separate readiness checkpoint; then old ownership-inference binaries are
   no longer safe rollback targets.

```sh
just connection-registry --mode freeze --project PROJECT --database DATABASE --confirm-project PROJECT
just connection-registry --mode apply --project PROJECT --database DATABASE --manifest reviewed.json --confirm-project PROJECT
just connection-registry --mode verify --project PROJECT --database DATABASE --manifest reviewed.json
just connection-registry --mode seal --project PROJECT --database DATABASE --confirm-project PROJECT
just connection-registry --mode verify --project PROJECT --database DATABASE --manifest reviewed.json
```

To renew evidence after a PostgreSQL endpoint change, refresh inventory/review
against the new runtime target and rerun read-only verify. Replace the checkpoint
summary with that successful output; do not reseal or edit receipt timestamps.
The summary's `verified_at` records when inventory started, with subsecond
precision; it is emitted only after the entire verification succeeds.

The control document `identity_migration/legacy_admissions` contains `frozen` and
`rollback_allowed` booleans. Missing control preserves the pre-migration legacy
bridge; malformed control
fails its legacy admission check. The resolver-based gateway always requires an
active mapping and revalidates that exact UID/subject pair and UID admission in
the credential transaction. Its release gate checks sealed control metadata.
Freeze cannot reopen sealed rollback. Legacy deletion atomically removes admission, registry records and user documents so
concurrent login/bootstrap cannot recreate Firestore ownership or tokens. Do not
manually re-add revoked admissions during the freeze; that bypasses the migration
policy when an old mapping remains.

## Rollback

Before sealing, rollback removes only unchanged record pairs created by that
operation. Existing credentials/config/ownership are not migrated or removed.
**Rolled-back users cannot start a new sign-in while admissions remain frozen.**
Existing sessions continue. The supported exit is to correct the underlying issue,
refresh inventory/review, re-apply the reviewed manifest and verify. Keep the freeze
and hardened rules throughout; rollback is temporary removal of bootstrap records,
not an exit from the migration. No thaw is supported during this migration.
While registry data or the freeze remains active, backend rollback must retain
registry-aware deletion and admission checks. Older backends that ignore those
controls are not supported rollback targets.

```sh
just connection-registry --mode rollback --project PROJECT --database DATABASE --manifest reviewed.json --confirm-project PROJECT
```

Apply, verify and rollback emit per-UID JSON progress; preserve stdout on failure.
Apply receipts record committed claims; only the final verification summary confirms
all owners resolved successfully. Errors name the failed UID. Rollback reports `removed`,
`already_absent` or `retained_other_operation`; it fails if only other operations'
records remain. Retrying an already-absent rollback succeeds. A partial failure
preserves earlier receipts, so review them before retrying or re-applying.

For a frontend rollback, use the supported `deploy-web.sh ENV --hosting-only`
route, retaining hardened rules. Do not run an older combined Hosting/rules
script. Once resolvers depend on mappings, fix forward and preserve the registry;
the bootstrap rollback command refuses after sealing.

## Activity writer compatibility

The separate [activity fence rollout](activity-ownership-fences.md) prepares
owner-scoped PostgreSQL deletion markers and an earlier writer rollback minimum.
Its checkpoint does not replace or change the sealed bootstrap evidence above.
