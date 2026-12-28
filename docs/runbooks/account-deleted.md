# Alert: Account deleted, written confirmation due

**Symptom**: the deletion service finished deleting an account after its owner
disconnected Strava. Nothing failed. Strava's
[API Policy](https://www.strava.com/legal/api_policy) asks for written
confirmation to that person, and the app can't send one, so you do it by hand.

The alert leaves out the user ID on purpose, because an older ID is a Strava
athlete ID. Keep it out of email, chat and tickets too.

## 1. Find the account

Look in Cloud Logging within 30 days, while the entry still exists. A second
deletion doesn't send a new notification while the alert is open, so check for
more than one:

```bash
gcloud logging read 'resource.type="cloud_run_revision"
  resource.labels.service_name="desirelines-deletion-service"
  jsonPayload.cleanup_scope="legacy_account"' \
  --project=<project> --freshness=30d --format='value(timestamp,jsonPayload.message)'
```

The message ends with the user ID. Entries for the same ID a few minutes apart
are one deletion that Pub/Sub delivered again. For the Strava athlete ID, find
`Deleted BigQuery data for athlete` in the same service at the same time.

## 2. Check that nothing is left

Wait until step 1 is at least 10 minutes old, so that events already in progress
can finish. If any check finds something, stop: don't send the message. Start
with [the deletion queue runbook](dlq-deletion-service.md).

**Queues.** `activities-live-writer` and `postgres-writer` can put rows back
after a delete, and the dead-letter queues can do so when replayed. All four must
show 0 (no data also means 0):

```bash
for sub in activities-live-writer postgres-writer deletion-service deletion-service-dlq-monitoring; do
  curl -sG "https://monitoring.googleapis.com/v3/projects/<project>/timeSeries" \
    -H "Authorization: Bearer $(gcloud auth print-access-token)" \
    --data-urlencode "filter=metric.type=\"pubsub.googleapis.com/subscription/num_undelivered_messages\" AND resource.labels.subscription_id=\"desirelines-$sub-<env>\"" \
    --data-urlencode "interval.startTime=$(date -u -v-10M +%Y-%m-%dT%H:%M:%SZ)" \
    --data-urlencode "interval.endTime=$(date -u +%Y-%m-%dT%H:%M:%SZ)" |
    jq -r --arg sub "$sub" '"\($sub): \(.timeSeries[0].points[0].value.int64Value // "no data")"'
done
```

Then look in the `postgres-writer` and `activity-rows` dead-letter queues for
this athlete. Don't replay a message that belongs to them.

**PostgreSQL** (`just db-connect <env>`). Every count must be 0:

```sql
SELECT (SELECT count(*) FROM desirelines.activities WHERE user_id = '<uid>') AS activities,
       (SELECT count(*) FROM desirelines.activity_deletion_fences WHERE user_id = '<uid>') AS fences,
       (SELECT count(*) FROM desirelines.activity_connection_generations WHERE user_id = '<uid>') AS connections;
```

One leftover is expected. `deleted_activities` keeps the Strava IDs of activities
that were deleted one at a time before `activity_deletion_fences` replaced it. Its
rows have no user ID, so account deletion can't tell whose they are.

**BigQuery.** The count must be 0:

```bash
bq query --project_id=<project> --use_legacy_sql=false \
  --parameter='athlete::<athlete ID>' \
  'SELECT COUNT(*) FROM desirelines.activities_live WHERE CAST(athlete.id AS STRING) = @athlete'
```

**Firestore** (`desirelines-user-configs` in the console). None of these exist:

- `users/<uid>`, including its `private`, `config` and `connections` collections
- `allowlist/<uid>`
- `provider_accounts/strava:<athlete ID>`
- `deauthorization_cleanup_pending/<uid>`
- anything in `invitations` whose `claimed_uid` is the user ID

**Firebase Authentication.** Searching for the user ID finds no user.

If the person has already signed up again, they have new records. Check the
creation times, and don't delete anything that is newer than step 1.

## 3. Send the message

The app keeps no contact address after a deletion, so use one the person gave you. If you
don't have one, record that and leave the confirmation open for owner review.

Before the first message, check that every copy really does expire within 30
days. Cloud Logging keeps 30 days, dead-letter queues 14, BigQuery time travel
and fail-safe 14 together, and Firestore recovery 7. Read the Neon history
length in the Neon console under the project's settings, and look for snapshots
or old branches there. If anything lasts longer, change the number in the
message.

> Your Desirelines account was deleted on DATE, after you disconnected it from
> Strava. That includes your activities, routes, settings and login. Recovery
> copies and system logs aren't used by the app and expire within 30 days.
> Questions: CONTACT.

## 4. Keep proof, then delete the address

Record a random reference, the deletion date, the date you sent the message and
the result of step 2. Leave out the user ID, athlete ID, name and address. Put
the reference in the message, so you can find the record if the person asks.

Then delete the address and the sent message from wherever you kept them.
