# Strava webhook callback capability

Strava delivers webhooks to `/webhook/<capability>`, the dispatcher's only webhook
route. Use this runbook to rotate the capability and check its telemetry. The
capability is a bearer credential, not a Strava payload signature. Never paste the
value or complete callback URL into tickets, task files, chat, screenshots,
commands, dashboards, or logs.

**The capability and the registered Strava subscription are one unit.** The
capability is half of a URL Strava has stored, so changing the deployed value
without recreating the subscription points Strava at a callback that no longer
validates — every delivery becomes a `rejected` 404. Rotation is always
capability change *plus* subscription recreation, in that order, and always
costs a delivery gap. There is only one route, so the gap runs from deleting
the old subscription until the new one exists; keep those steps close together.

The capability URL is only ever resolved from Cloud Run, never typed. The
project's own web domain is a separate static host: a request sent there returns
the frontend and copies the capability into a third-party CDN's access logs.

> **The legacy/dual cutover is complete and the route modes no longer exist.**
> Both environments run the capability route only, and
> `dispatcher_webhook_route_mode` has been removed from the module — setting it
> is now an error, not a no-op. What stays live in this runbook is **rotation**:
> Preconditions, Emergency rotation, and the telemetry checks. The Activation
> gate, Development activation rehearsal, Production cutover, and Rollback
> sections describe the one-time migration and are retained as history —
> rollback to a plain `/webhook` is no longer possible, because that route is
> gone from the code.

## Preconditions

- Deauthorization grant confirmation is deployed and healthy, so a forged
  deauthorization cannot act on a still-authorized athlete.
- Terraform has created `INFISICAL_STRAVA_WEBHOOK_CALLBACK_CAPABILITY` in the
  target project, and Infisical is still the authoritative value source.
- The callback capability has an enabled numeric Secret Manager version. Record
  the version number, not the value; the dispatcher refuses an unpinned or
  `latest` reference, and fails startup without a valid capability.
- Terraform has applied the narrowly scoped
  `exclude-dispatcher-webhook-callback-capability` Cloud Logging exclusion.
  It excludes raw or percent-encoded capability-shaped callback URLs and legacy
  verification GETs, whose query contains `hub.verify_token`.
- The target environment has its own CSPRNG-generated 32-byte value encoded as
  exactly 64 lowercase hexadecimal characters. Do not reuse another
  environment's value or any existing Strava credential.
- The operator can update `INFISICAL_STRAVA_WEBHOOK_SUBSCRIPTION_ID` immediately
  after Strava creates the replacement subscription.
- The matching `desirelines` module tag is selected in the
  `desirelines-deploy` repository, and its module call sets
  `dispatcher_webhook_callback_capability_secret_version`. The CI deploy identity
  already declares `roles/logging.configWriter` in both environments.

## Activation gate: prove the URL is not retained

Do this in development with a disposable canary capability before registering
the real callback:

1. Sync the canary value and note its numeric Secret Manager version. In the
   `desirelines-deploy` development environment, update the module tag, set
   `dispatcher_webhook_route_mode = "dual"`, set
   `dispatcher_webhook_callback_capability_secret_version` on the module call to
   that number, and apply.
2. Send one valid verification-shaped GET and one invalid POST to the capability
   route without printing the URL. Use a client that supplies its configuration
   over stdin rather than putting the URL in process argv.
3. Confirm the Logging exclusion is enabled, then search application logs,
   Cloud Run `run.googleapis.com/requests` logs, Cloud
   Trace span names and attributes, and HTTP metric labels for the exact canary.
4. The application must expose only `/webhook/[redacted]` and the metric route
   template. The capability outcome metric may contain only `accepted` or
   `rejected`. A rejected probe may leave one redacted application
   log with bounded method and client IP, but never its target or user-agent.
5. Inspect any additional user-defined sinks in the project; the project-level
   exclusion protects the default sink but must not be assumed to govern an
   independently configured export.
6. If any retained surface contains the canary, stop — with one known exception
   below. Correct the exclusion or use an authenticated relay. Rotate away from
   the exposed canary before continuing.

`scripts/ops/webhook-activation-gate.sh <env>` runs this gate end to end and
reports counts without ever displaying the capability.

### Known exception: the Cloud Run platform trace span

Every sampled request produces two spans. The application's own span is redacted
(`GET /webhook/[redacted]`, `url.path = /webhook/[redacted]`). Its parent is
emitted by the Google Front End before the container is invoked (automatically
sampled up to 0.1 req/s per instance), is named with the raw path, and carries
the full URL — both the callback capability and `hub.verify_token` on
verification GETs — in its `/http/url` label.

Google Cloud Run v2 provides no knob to disable platform tracing or scrub
`/http/url`, and Cloud Trace retains spans for a fixed 30 days with no
exclusion filter or per-trace deletion API. Cloud Logging exclusions do not
apply to Cloud Trace, and no application change can suppress a span that exists
before the container runs.

**Compensating controls and residual risk:**

- Cloud Trace is readable only by authenticated GCP principals, so the external
  probing threat that the callback capability and `hub.verify_token` defend
  against remains closed.
- The [GitHub Actions WIF module](../../terraform/modules/github-actions-wif/main.tf)
  excludes primitive `roles/viewer` (`cloudtrace.traces.get`) from default
  deploy roles and rejects primitive roles in `additional_project_roles`,
  granting scoped service-specific viewer roles instead. Keep Cloud Trace read
  permissions (`cloudtrace.traces.get` and `cloudtrace.traces.list`, which can
  return `ROOTSPAN`/`COMPLETE` views) limited to principals already trusted with
  secret access.
- **Expiry condition:** This exception expires when Strava supports signed
  webhooks (retiring URL-borne capability and `hub.verify_token` credentials)
  or when Google Cloud adds platform-trace suppression or Cloud Trace exclusion
  filters.
- **Revisit trigger:** Re-evaluate immediately if any new non-admin principal
  is granted `cloudtrace.traces.get` or `cloudtrace.traces.list`, if an
  external Cloud Trace export is enabled, or on any suspected CI/IAM
  compromise (which requires rotating both the callback capability and
  `hub.verify_token`).

Treat at most one such platform parent span per sampled request as expected.
**Anything else** — the capability or verify token in the application's own
span, in any log stream, or in a metric label — is a real regression and must
stop the gate. The gate script encodes this distinction:
`ACCEPT_PLATFORM_TRACE_RISK=1` downgrades the platform-span finding to a warning
and leaves every other assertion hard-failing.

Do not use the real callback capability until this gate passes.

## Development activation rehearsal

Development deliberately receives no live Strava webhooks, so do not delete or
recreate the application's sole Strava subscription here. Development provides
telemetry evidence, not a live-delivery rehearsal:

1. Complete the activation gate above with a disposable development-only canary.
2. Confirm the revision is healthy. A missing, empty, uppercase, non-64-character,
   or unpinned capability must fail startup or Terraform validation rather than
   silently leave an open route.
3. Send a verification-shaped GET with the valid capability and current dev
   verify token; confirm the challenge succeeds. Send a validly shaped POST with
   the capability but a deliberately wrong subscription ID; confirm it reaches
   the existing defense-in-depth check and returns `401` without publishing.
4. Exercise the non-canonical variants from the activation gate and confirm the
   fixed redacted rejection log is the only application evidence they retain.
5. Rotate away from the disposable canary by creating a new value/version and
   updating the pinned version through GitOps. Leave dev in `capability` mode and
   confirm plain GET and POST `/webhook` are generic `404`s.

## Production cutover

1. Generate and sync a production-only capability; do not promote the dev value.
   Record its numeric Secret Manager version without reading the value into
   operator output.
2. In `desirelines-deploy`, update the module tag and set production's route mode
   to `dual` plus the pinned capability version. Apply and verify the healthy
   revision while the existing plain callback continues to deliver.
3. Delete the current Strava subscription. This starts the accepted delivery gap.
4. Run `scripts/ops/webhook-management.sh create prod`. The script reads the
   exact secret version mounted by the deployed revision—not `latest`—and shows
   only `[redacted capability URL]`.
5. Store the returned numeric ID in
   `INFISICAL_STRAVA_WEBHOOK_SUBSCRIPTION_ID`, wait for sync, then **force a new
   revision**. Do not rely on the in-process secret cache: it re-reads a mounted
   file whose contents are resolved when the instance starts, so an instance that
   booted before the sync keeps serving the previous subscription ID until it is
   replaced. A delivery in that window fails the subscription check, and Strava
   drops the event after its retries. Confirm the running revision was created
   after the new secret version.
6. Create or update an owned activity. Confirm the callback metric records
   `accepted`, the normal pipeline completes, and `legacy` stops incrementing.
7. Set production to `capability`, apply, and prove plain GET and POST `/webhook`
   return the same generic `404` with no downstream work.

Record the start/end of the subscription gap, the old and new subscription IDs,
the deployed revisions, and the operator. Do not record the callback URL.

## Rollback

Before the old subscription is deleted, rollback is just a GitOps return to the
previous route mode/version. After deletion, keep or return to `dual` and use the
management script to recreate the subscription against the deployed pinned
capability, then update the newly assigned subscription ID. If the capability
implementation itself must be rolled back to a legacy-only build, recreate the
plain callback with an audited stdin-only request; `webhook-management.sh`
intentionally does not offer a casual plain-route creation mode. Every
recreation produces a new subscription ID; restoring an old secret value does
not restore a deleted subscription.

After rollback, determine whether the capability was exposed. If exposure is
possible, replace it before another cutover attempt.

## Emergency rotation

The dispatcher serves only the capability route, and it reads the pinned
capability once at boot, so a new value takes effect only with a new revision.
Strava delivers nothing from step 1 until step 5.

1. Delete the compromised subscription so Strava stops sending the old URL.
2. Generate and sync a new environment-specific capability, record its numeric
   Secret Manager version, and change the GitOps pin
   (`dispatcher_webhook_callback_capability_secret_version`). Never overwrite or
   disable the old version before the new revision is healthy.
3. Apply, and verify the new revision is Ready and serving.
4. Repeat the telemetry checks with the new value: run
   `scripts/ops/webhook-activation-gate.sh <env>`, which covers Activation gate
   steps 2–5 against the new revision's pinned capability. Set
   `ACCEPT_PLATFORM_TRACE_RISK=1` only for the platform parent span described
   under the known exception.
5. Recreate the subscription against the capability route with the
   management script, and update `INFISICAL_STRAVA_WEBHOOK_SUBSCRIPTION_ID` with
   the newly assigned ID.
6. Verify an owned event arrives as `accepted` on the callback outcome metric
   and completes the normal pipeline.
7. Search for and remove any retained copy of the compromised URL under the
   project's incident-data policy.

Rotation is complete when an owned event arrives as `accepted` through the new
subscription and no retained copy of the old URL remains.

## Observability tradeoff

The Logging exclusion intentionally removes matching Cloud Run
`run.googleapis.com/requests` entries from the `_Default` bucket, including
successful capability-route deliveries. Redacted application request logs and
the callback outcome metric are the replacement; rejected probes additionally
emit a fixed-path application warning with bounded method and client IP. Cloud
Run platform request-count/latency metrics remain available, and project-scoped
log-based metrics are calculated before `_Default` exclusions.

The project currently has no user-defined log sink. A future sink is not covered
by this `_Default` exclusion and must independently exclude capability-shaped
dispatcher request URLs before it is enabled.
