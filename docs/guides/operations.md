# Operations Reference

What's running where, how to reach it, and the procedures that aren't obvious
when you come back to this project after a month away.

For alert response, start at [`docs/runbooks/README.md`](../runbooks/README.md).

> This is a public repo. Project IDs, dashboard IDs, notification channel IDs,
> and secret paths are deliberately absent — navigate by path, not by URL.

## Services

All run on Cloud Run. Console → Cloud Run → the service name.

| Service | Does |
|---|---|
| `desirelines-api-gateway` | Go HTTP API. Serves `/v1/*` to the frontend. |
| `desirelines-dispatcher` | Go webhook receiver. Takes Strava `POST /webhook`, publishes to Pub/Sub. |
| `desirelines-postgres-writer` | Python. Consumes activity events, writes Postgres. |
| `desirelines-deletion-service` | Python. Handles activity/user deletion. |

## Public endpoints

The frontend is Firebase Hosting; the API is reached through a Hosting rewrite
(`/api/*` → apigateway Cloud Run).

- `https://<hosting-domain>/` — frontend
- `https://<hosting-domain>/api/health` — liveness (process up)
- `https://desirelines-api-gateway-<project-number>.<region>.run.app/api/ready` — deep
  readiness (dependencies reachable); operational only, authenticated by the
  hourly Cloud Scheduler OIDC token. This direct probe deliberately bypasses
  Hosting; the separate `/api/health` uptime check above still exercises the
  Firebase Hosting rewrite.
- `https://<hosting-domain>/api/v1/...` — application API

Health vs readiness matters during triage: health passing while readiness fails
means the process is fine and a dependency is not.

## Pub/Sub

Topics and subscriptions per service, each dead-lettering to its own
`*-dlq` topic with a matching `*-dlq-monitoring` pull subscription for
inspection. Console → Pub/Sub → Topics / Subscriptions.

The DLQs are the ones that page — see the DLQ runbooks, and **Redrive a DLQ**
under Common procedures below.

## Logs

Console → Logging → Logs Explorer. Useful filters:

```
# One service, errors only
resource.type="cloud_run_revision"
resource.labels.service_name="desirelines-dispatcher"
severity>=ERROR
```

```
# Follow one request end-to-end
resource.type="cloud_run_revision"
jsonPayload.correlation_id="<id>"
```

```
# Everything in one trace
resource.type="cloud_run_revision"
trace="projects/${GCP_PROJECT}/traces/<trace-id>"
```

See [`docs/runbooks/reading-traces.md`](../runbooks/reading-traces.md) for
interpreting what you find.

## Dashboard

Console → Monitoring → Dashboards → the Desirelines observability dashboard.

## External services

- **Strava developer console** — <https://www.strava.com/settings/api>
- **Strava status** — <https://status.strava.com>
- **Google Cloud status** — <https://status.cloud.google.com>
- **Neon** — log in, pick the project matching `${ENV}`. Watch for suspended
  compute; it explains most readiness and query-latency alerts.
- **Infisical** — secrets source of truth; syncs to GCP Secret Manager, which
  mounts into services. Navigate from the Infisical dashboard.

## Common procedures

### Verify the Strava webhook subscription

Strava will silently stop delivering if the subscription is gone. Query
Strava's `/push_subscriptions` endpoint with the app's client credentials and
confirm the `callback_url` still points at the dispatcher. Setup and re-creation
steps: [`docs/guides/strava-webhook.md`](strava-webhook.md).

### Force an OAuth token refresh

The dispatcher refreshes valid stored grants automatically. There is no manual
refresh command; missing or revoked grants require the athlete to reauthorize.
See [`webhook-owner-check-orphan.md`](../runbooks/webhook-owner-check-orphan.md)
(no tokens) and
[`webhook-owner-check-auth-failed.md`](../runbooks/webhook-owner-check-auth-failed.md)
(a refresh token Strava refuses).

1. Resolve the athlete through `provider_accounts/strava:{athleteID}`, then
   inspect `users/{uid}/private/strava_tokens`. See the
   [registry contract](activity-connection-registry.md#ownership-readers).
2. Have the athlete re-authorize through the app's sign-in-with-Strava flow.
   This writes fresh tokens.
3. Webhooks resume on their next activity; already-acked events are not
   redelivered by Strava.

Note that a Strava OAuth grant survives a rejected callback — only an explicit
user revoke or a deauthorization call actually drains it.

### Redrive a DLQ

Fix the failure first, then `just dlq-replay <service> <env>` for a dry run and
again with `--execute`. Full procedure:
[Redriving a DLQ](../runbooks/dlq-redrive.md).

### Change the email bot check

See [how it works](../architecture/authentication.md#bot-check). You need an Identity Platform
project, the Terraform module applied, and your gcloud login set to that project.

```bash
just email-bot-check dev                                      # show the mode
just email-bot-check dev --set AUDIT
just email-bot-check dev --set ENFORCE --block-score 0.3      # block 0.3 and lower
just email-bot-check dev --set OFF
```

1. Start with `AUDIT`. Google takes a few minutes to create its key.
2. Look in Monitoring at the `identitytoolkit.googleapis.com/recaptcha/` metrics. The app doesn't send
   these requests, so any you see come from somewhere else.
3. Set `ENFORCE` with a block score. 0.0 is probably a bot and 1.0 is probably a person. The script
   refuses to skip `AUDIT`.

It can't block the app's own sign-in email, which doesn't use this endpoint.

### Make a sign-in link by hand

Use this when the sign-in email doesn't arrive, or to create the login for an
[account move](activity-connection-registry.md#move-an-account). You need to be a project owner.

**The link signs in as that person.** Make one only for your own address, or for someone who
asked you and whose address you've confirmed. Don't paste it into chat or a ticket.

```bash
# For prod, use its project and the address people open.
PROJECT=desirelines-dev APP=https://desirelines-dev.web.app
read -r "EMAIL?Email: "   # in bash: read -rp "Email: " EMAIL
curl -s "https://identitytoolkit.googleapis.com/v1/projects/$PROJECT/accounts:sendOobCode" \
  -H "Authorization: Bearer $(gcloud auth print-access-token)" \
  -H "x-goog-user-project: $PROJECT" -H "Content-Type: application/json" \
  -d "$(jq -n --arg email "$EMAIL" --arg url "$APP/auth/email" \
    '{requestType: "EMAIL_SIGNIN", email: $email, continueUrl: $url, canHandleCodeInApp: true, returnOobLink: true}')" |
  jq -r '.oobLink // .error.message'
```

Nothing is emailed. Open the link in the browser you want to sign in with, and enter the address when asked.

- **Only the newest link works, and only once.** Making or requesting another cancels the earlier ones.
- `ADMIN_ONLY_OPERATION` means the address has no login and
  [new sign-ups](../architecture/authentication.md#new-sign-ups) are closed.

### Make a sign-in link by hand

Use this when the sign-in email doesn't arrive, or to create the login for an
[account move](activity-connection-registry.md#move-an-account). You need to be a project owner.

**The link signs in as that person.** Make one only for your own address, or for someone who
asked you and whose address you've confirmed. Don't paste it into chat or a ticket.

```bash
PROJECT=desirelines-dev APP=https://desirelines-dev.web.app
read -r "EMAIL?Email: "   # in bash: read -rp "Email: " EMAIL
curl -s "https://identitytoolkit.googleapis.com/v1/projects/$PROJECT/accounts:sendOobCode" \
  -H "Authorization: Bearer $(gcloud auth print-access-token)" \
  -H "x-goog-user-project: $PROJECT" -H "Content-Type: application/json" \
  -d "$(jq -n --arg email "$EMAIL" --arg url "$APP/auth/email" \
    '{requestType: "EMAIL_SIGNIN", email: $email, continueUrl: $url, canHandleCodeInApp: true, returnOobLink: true}')" |
  jq -r '.oobLink // .error.message'
```

Nothing is emailed. Open the link in the browser you want to sign in with, and enter the address when asked.

- **Only the newest link works, and only once.** Making or requesting another cancels the earlier ones.
- `ADMIN_ONLY_OPERATION` means the address has no login and
  [new sign-ups](../architecture/authentication.md#new-sign-ups) are closed.

### Cut a new Terraform module tag

Module changes ship via a `tf-*` tag that the deploy repo pins. Look at the
recent `tf-*` tags for the current numbering, and at the deploy repo's pin for
what consumes it.

### Trigger a test alert

Console → Monitoring → Alerting → pick a policy → **Test notification**. Confirms
the notification channels are live without waiting for a real incident.

## Related

- [`docs/runbooks/README.md`](../runbooks/README.md) — alert index
- [`docs/slo.md`](../slo.md) — SLO definitions and error budgets
- [`docs/architecture/sitemap.md`](../architecture/sitemap.md) — architecture
  view; this page is the operations view
