# Alert: dispatcher 400 surge (webhook tampering)

**Symptom**: dispatcher returning 400 (Bad Request) at >5/min sustained for 5
minutes. Fires as HIGH to email + Slack. Legitimate Strava webhook payloads are
well-formed. A request with the wrong callback path gets a 404, so whoever sends
these 400s knows the full callback URL.

**First place to look**:

- Cloud Logging filter:

  ```
  resource.type="cloud_run_revision"
  resource.labels.service_name="desirelines-dispatcher"
  httpRequest.status=400
  ```

  The rejection reason distinguishes a body that isn't valid JSON, a missing or
  invalid field, and a bad subscription-verification request.

**Likely causes** (ranked):

1. Crafted or replayed payloads from a non-Strava origin: the callback URL has leaked.
2. A real Strava-side schema change — Strava added a required field and our
   proto has not caught up.

**Quick mitigations**:

- Inspect source IPs. Strava webhook traffic comes from documented Strava IP
  ranges; any other origin is the actor.
- If the origin isn't Strava, rotate the callback capability: see
  [Emergency rotation](webhook-callback-capability.md#emergency-rotation).
- If volume threatens capacity, block at Cloud Run ingress or via Cloud Armor.
- If Strava changed the schema: update the proto and redeploy.

**If still stuck**: distinguish tampering from a schema change by checking
whether *any* webhooks are still succeeding. All-400 means a schema break;
mixed means an external actor alongside healthy traffic. Cross-check
`webhook-events-absent.md` if successful events have stopped entirely.
