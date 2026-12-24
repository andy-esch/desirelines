# Alert: Webhook for allowlisted athlete whose Strava refresh token is rejected

**Symptom**: the dispatcher received a webhook for an allowlisted athlete with
stored tokens, and Strava's `/oauth/token` refused their refresh token with its
structured refresh-token error. Before treating that as final, the dispatcher
re-read the tokens from Firestore (bypassing its cache) and found the same
refused token, so this is not a stale cache. Fires as HIGH to email + Slack.

The event was acked (Strava will not retry) and dropped. Every activity event
for this athlete that needs a fetch (creates, sport-type changes) is dropped the
same way until they re-authorize.

**Alert shape**: fires on the first event, like the orphan alert. Expect it to
fire again on later events for the same athlete until they re-authorize.

**First place to look**:

- Cloud Logging filter:

  ```
  resource.type="cloud_run_revision"
  resource.labels.service_name="desirelines-dispatcher"
  "Strava rejected the athlete's refresh token"
  ```

  The log line names the athlete.
- In Cloud Trace, `desirelines.strava.refresh_rejected=true` marks the refused
  refresh on the `strava.refresh_token` span.

**Likely causes** (ranked):

1. **The athlete revoked access** in Strava's settings, or the grant was
   otherwise invalidated. Strava also sends a deauthorization webhook, before
   or after this one; see `webhook-deauth-cleanup.md`.
2. **A refreshed token was never stored**: Strava rotated the refresh token
   during a refresh whose write-back failed, so Firestore still holds the old
   one. The dispatcher logs `Refreshed Strava tokens could not be persisted`
   when its own write-back fails; the backfill job fails with
   `CredentialStateError: Could not persist refreshed credentials`.

**Quick mitigations**:

- Ask the athlete to re-authorize through the app's Strava connection flow.
  The callback writes fresh tokens and webhooks resume on the next event.
- Re-run the per-athlete, per-year backfill for the affected years to recover
  the activities dropped in the meantime (see
  [PostgreSQL ↔ BigQuery Consistency](../architecture/postgres-bigquery-consistency.md)).

**Not this alert**: these still return 500 for redelivery and show up in SLO 1
(`slo-1-dispatcher-availability.md`):

- a bare 4xx from `/oauth/token` with no refresh-token marker, which can mean
  the app's own client credentials are wrong;
- a 401 on the activity fetch that persists after a successful refresh (the
  refresh proves the grant is alive);
- a refused refresh token whose Firestore re-read failed, which leaves the
  rejection unconfirmed.

Contrast with `webhook-owner-check-orphan.md`: there the athlete has no tokens at
all; here the tokens exist but Strava refuses the refresh token.
