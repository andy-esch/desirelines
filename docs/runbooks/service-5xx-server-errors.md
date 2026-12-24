# Alert: Cloud Run 5xx errors outside SLO coverage

**Symptom**: a watched Cloud Run service is returning 5xx on >2% of its
requests, at least 5 in 10 minutes. Fires as CRITICAL to email + Slack.

Monitored services:

- `desirelines-postgres-writer` and `desirelines-deletion-service`, which have
  no SLO.
- `desirelines-api-gateway`, as a backstop for 5xx its availability SLO (SLO 4)
  can't see: `/auth/*`, `/ready`, and ones Cloud Run returns itself. Watched
  when `enable_application_metric_alerts` is on, which is when SLO 4 counts
  only `/v1`. See [apigateway](#apigateway) below.

Dispatcher 5xx is excluded: the SLO 1 burn-rate alerts already count every
dispatcher request.

**First place to look**:

- The alert's `service_name` label names the failing service.
- Cloud Logging filter (substitute the service):

  ```
  resource.type="cloud_run_revision"
  resource.labels.service_name="desirelines-<service>"
  severity>=ERROR
  ```

**Likely causes** (ranked):

1. A recent deploy or config change to that service.
2. A failing dependency — BigQuery, Postgres (Neon), or Firestore.
3. Resource limits — OOM kills or instance caps under load.

**Quick mitigations**:

- Check the revision history: if 5xx started at a deploy, roll back first and
  diagnose after.
- Verify the dependency the service actually needs is healthy.

**If still stuck**: for postgres-writer and deletion-service, cross-reference the
matching DLQ runbook (`dlq-postgres-writer.md` / `dlq-deletion-service.md`) —
failures here typically land in the DLQ, so the DLQ payloads give you the
concrete failing message.

## apigateway

This alert reads Cloud Run's `request_count`, which has no path label, so it
fires for any apigateway 5xx burst, `/v1` included.

1. **Did SLO 4 fast burn page too?** Then the 5xx are on `/v1`: work from
   `slo-4-apigateway-availability.md`. This page is the same incident.
2. **Otherwise, find which requests failed.** Cloud Run's request log has
   the path and status of every request, including ones the app never saw:

   ```
   resource.type="cloud_run_revision"
   resource.labels.service_name="desirelines-api-gateway"
   httpRequest.status>=500
   ```

   - `/api/auth/*`: the sign-in and Strava connection flows. Check the
     apigateway's error logs for the same requests and the auth runbooks
     (`apigateway-auth-failure-surge.md`).
   - `/api/ready`: the readiness alert (`apigateway-readiness-failing.md`)
     is likely paging as well; follow that runbook.
   - Any path, with no apigateway error log for the request: Cloud Run
     returned the 5xx itself. Look for an instance crash, an OOM kill
     ("Memory limit ... exceeded") or a request that hit the timeout in
     the revision's `severity>=ERROR` logs.
