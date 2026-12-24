# Alert: Webhook for allowlisted athlete whose Strava credentials are rejected

**Symptom**: the dispatcher received a webhook for an allowlisted athlete with
stored tokens, and Strava rejected those tokens. Either `/oauth/token` refused
the refresh token, or the activity fetch still returned 401 with a freshly
refreshed access token. Fires as HIGH to email + Slack.

The event was acked (Strava will not retry) and dropped. Every activity event
for this athlete is dropped the same way until they re-authorize: the tokens
are dead, and redelivery would fail identically.

**Alert shape**: fires on the first event, like the orphan alert. Expect it to
fire again on each later event for the same athlete until they re-authorize.

**First place to look**:

- Cloud Logging filter:

  ```
  resource.type="cloud_run_revision"
  resource.labels.service_name="desirelines-dispatcher"
  "Strava rejected the athlete's credentials"
  ```

  The log line names the athlete, and its `error` says which case it was:
  `token refresh failed` (Strava refused the refresh token) or
  `still unauthorized after token refresh` (a fresh access token is still
  refused, for example a missing activity scope).
- In Cloud Trace, `desirelines.strava.refresh_rejected=true` on the
  `strava.refresh_token` span marks a refused refresh token.

**Likely causes** (ranked):

1. **The athlete revoked access** in Strava's settings, or the grant was
   otherwise invalidated. Strava also sends a deauthorization webhook, before
   or after this one; see `webhook-deauth-cleanup.md`.
2. **The stored refresh token is stale**: a refresh that Strava accepted was
   never written back, so the token on file was already rotated.
3. **Insufficient scope** (the `still unauthorized` case): the athlete granted
   access without the activity scope the fetch needs.

**Quick mitigations**:

- Ask the athlete to re-authorize through the app's Strava connection flow.
  The callback writes fresh tokens and webhooks resume on the next event.
- Re-run the per-athlete, per-year backfill for the affected years to recover
  the activities dropped in the meantime (see
  [PostgreSQL ↔ BigQuery Consistency](../architecture/postgres-bigquery-consistency.md)).

**If still stuck**: if it recurs right after a successful re-authorization,
suspect the refresh write-back. Check recent changes to the dispatcher's Strava
and Firestore adapters. A bare 4xx from `/oauth/token` with no
refresh-token marker (for example the app's own client credentials being
wrong) does not land here: it returns 500 for redelivery and shows up in SLO 1
(`slo-1-dispatcher-availability.md`).

Contrast with `webhook-owner-check-orphan.md`: there the athlete has no tokens at
all; here the tokens exist but Strava refuses them.
