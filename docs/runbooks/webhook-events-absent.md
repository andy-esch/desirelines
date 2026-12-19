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
- Re-create the Strava webhook subscription if missing (see
  `docs/guides/strava-webhook.md`).
- Force OAuth token refresh — see
  [Force an OAuth token refresh](../guides/operations.md#force-an-oauth-token-refresh).
  Short version: there is no admin-side refresh; the athlete must re-authorize
  through the app's sign-in flow.

If the counter is flat or absent, compare it with request logs. Webhook
requests with no counter increments point to handler instrumentation or metric
export. Check the provider subscription if requests are also absent.
