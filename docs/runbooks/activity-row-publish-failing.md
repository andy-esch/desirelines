# Alert: Activity-row publish failing

The MEDIUM alert fires when activity-row publish failures exceed 1/min for
10 minutes. Publishing is best effort. Webhook responses and the primary
`activity_events` publish continue. The `detail` label locates the failure.

| `detail`  | means                                                              |
| --------- | ------------------------------------------------------------------ |
| `refetch` | Strava will not re-serve an activity that still exists — outage, rate limit, token problem |
| `build`   | the payload could not be mapped onto a row                          |
| `publish` | Pub/Sub publishing failed or the dispatcher could not confirm it |
| `panic`   | a bug in the mapping; should never appear                           |

`result="skipped"` is normal and does not page — an activity deleted before the
re-fetch legitimately produces no row.

```
resource.labels.service_name="desirelines-dispatcher"
jsonPayload.message=~"Activity-row publish failed|Failed to build activity row"
```

**Quick mitigations**:

- `publish` — read the serving revision's `Activity-row publish configured` log.
  Check its topic, encoding and the dispatcher's `roles/pubsub.publisher` grant.
- `refetch` — check [Strava API health](strava-api-latency.md).
- To pause publishing, set `dispatcher_activity_row_publish_enabled = false`
  and redeploy.

For successful publishes with stale analytics, check
[native CDC and its dead-letter queue](dlq-activity-rows.md) or the
[guarded dev worker](../../scripts/ops/README.md#on-demand-dev-job), depending
on the selected route.
