# Alert: Dispatcher deauthorization confirmation, cleanup, or forgery

Covers the three alerts on `desirelines.io/webhook/deauth_cleanup`:

- **`🔒 dispatcher: Forged Strava deauthorization events`** (HIGH) — sustained
  nonzero rate of `outcome="rejected_forged"` over 5m (baseline is `0`).
- **`🚨 dispatcher: Deauthorization confirmation or handoff failing`** (HIGH, 24h
  renotify): sustained nonzero rate of `unconfirmed_error` or `publish_failed`
  over 5m.
- **`🚨 dispatcher: Deauthorization acked without full cleanup`** (HIGH, 24h
  renotify): any single occurrence (`duration="0s"`) of `delete_failed` or
  `unrecognized_authorized`.

Un-alerted outcomes (visible on the **Webhook Deauthorization Outcomes**
dashboard tile): `deleted` (happy path) and `unconfirmed_no_tokens`
(informational: no active connection or stored tokens for the athlete, e.g.
post-cleanup redelivery or forged event for an unknown athlete). Redelivery is
normal after a cold start, because Strava waits only two seconds for a reply.

**First place to look**:

- Cloud Logging filter:

  ```
  resource.type="cloud_run_revision"
  resource.labels.service_name="desirelines-dispatcher"
  ("Deauth rejected" OR "Deauth owner resolution failed" OR "Deauth confirmation" OR "Publish failed" OR "Failed to delete tokens during deauth" OR "unrecognized authorized value")
  ```

- Observability dashboard → **Webhook Deauthorization Outcomes (per minute)**
  tile to see the split by `outcome`.

**Likely causes and first-responder actions (by `outcome`)**:

1. **`rejected_forged`** — Someone is posting deauth webhooks for live athletes
   (grant verified active; nothing deleted or published). Check source IPs and
   confirm the callback capability URL has not leaked; see
   [webhook-callback-capability.md](webhook-callback-capability.md).
2. **`unconfirmed_error`** — Dispatcher could not resolve ownership or reach
   Strava `/oauth/token` to confirm revocation and returned `500`. Strava caps
   redelivery at 3 attempts; check [Strava Status](https://status.strava.com) and Firestore
   health. If retries exhaust, confirm revocation manually and trigger cleanup
   within the 48h window.
3. **`publish_failed`** — Revocation was confirmed, but publishing to
   `deauth_events` failed (tokens retained so Strava retries). Check Pub/Sub
   health and dispatcher `roles/pubsub.publisher` IAM on `deauth_events`.
4. **`delete_failed`** — Durable deauth event was published, but inline
   Firestore token deletion failed (privacy signal). Verify `deletion-service`
   completed cleanup and check `dlq-deletion-service.md` if it dead-lettered.
5. **`unrecognized_authorized`** — An athlete update carried an `authorized`
   value the detector could not classify and was acked without cleanup. Inspect
   the logged raw value immediately; if Strava changed its revocation encoding,
   update `classifyAuthorizedUpdate` in `packages/dispatcher/adapters/http/handler.go`
   and run manual cleanup for the affected athlete.

**If still stuck**: Cross-check [dlq-deletion-service.md](dlq-deletion-service.md)
and [deauthorization-cleanup.md](../guides/deauthorization-cleanup.md) for
manual cleanup and DLQ replay steps.
