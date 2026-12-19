# Alert: No Strava webhook events received in 24h

This production alert fires when the dispatcher's webhook counter has no
increments over 24 hours.

**First place to look**:

- Strava status page: <https://status.strava.com>
- Cloud Logging filter:
  `resource.type="cloud_run_revision"
   resource.labels.service_name="desirelines-dispatcher"
   "webhook"`
- In Metrics Explorer, check the dispatcher's
  `prometheus.googleapis.com/desirelines.io/webhook/events/counter` series.
  See the [metric naming guide](../architecture/observability.md#metrics).

**Likely causes** (ranked):

1. Strava OAuth revoked or token refresh failure.
2. Strava webhook subscription dropped server-side.
3. Dispatcher silently failing in webhook handler.
4. Strava-side outage.

**Quick mitigations**:

- Manual test: upload an activity to Strava, watch dispatcher logs
  for webhook arrival.
- If requests are absent, [verify the Strava webhook subscription](../guides/operations.md#verify-the-strava-webhook-subscription).
- If requests arrive while the counter is flat, check dispatcher logs for
  rejected requests or handler failures and verify OTLP export.
- If a grant was revoked, [restore the athlete's Strava authorization](../guides/operations.md#force-an-oauth-token-refresh).
