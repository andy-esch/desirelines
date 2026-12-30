# ============================================================================
# Monitoring module orchestration
# ============================================================================
# This file is the orchestration hub for the monitoring module. The bulk
# of resources live in focused siblings:
#
#   - dashboards.tf        Cloud Monitoring dashboard
#   - alerts.tf            Static-threshold alert policies (pipeline
#                          health: DLQ + 5xx outside SLO coverage +
#                          PubSub backlog;
#                          security: per-response-code anomaly signals;
#                          OTel application-metric alerts)
#   - uptime_checks.tf     Synthetic HTTPS probes + alerts
#   - readiness_probes.tf  Cloud Scheduler-driven /ready probes + alerts
#   - slos.tf              `google_monitoring_slo` + burn-rate alerts
#
# What stays here:
#   - Notification channels (email + Slack composite locals)
#   - Log-based metrics, their alerts, and log exclusions
#   - Top-level outputs (dashboard URL + alert policy IDs)
#
# Custom OTel metrics from both languages land as
# `prometheus.googleapis.com/desirelines.io/<name>/<kind>` on
# `prometheus_target`, with `job` set to the service. The
# `workload.googleapis.com/desirelines.io/...` types left in Metrics Explorer
# receive no data, and a query on one matches nothing. See "Metrics" in
# docs/architecture/observability.md.
#
# PromQL sees metric labels under their attribute names (`operation`, not
# `metric_operation`). Grouping by a label that doesn't exist
# raises no error: `sum by (le, <missing>)` collapses every series into one, so
# a per-operation alert silently becomes an all-operations alert. Before
# relying on a new grouping, run the query in Metrics Explorer and check that
# it returns one series per label value.
# ============================================================================

# ============================================================================
# Notification Channels
# ============================================================================
# Notification channels are conditional: created only if developer_email is set.
# Alert policies below always exist (visible in GCP Console) but only send
# notifications if a channel is configured. Uses count instead of for_each
# because developer_email is marked sensitive (for_each keys appear in state).

# Email notification channel for alerts
resource "google_monitoring_notification_channel" "email_alerts" {
  count = var.developer_email != null ? 1 : 0

  display_name = "Desirelines ${title(var.environment)} - Developer Email"
  type         = "email"

  labels = {
    email_address = var.developer_email
  }

  enabled = true
}

# Combined notification channel list used by every alert policy below. The
# Slack channel is created outside Terraform (via GCP Console OAuth) so the
# auth token never enters state; we just reference its ID. Email is kept
# as a backup — both fire in parallel so nothing is missed if Slack is muted.
#
# `slack_only_notification_channels` is the lower-urgency variant used by
# slow-burn SLO alerts in slos.tf — Slack only, no email — so the inbox
# isn't flooded by sustained-mild-degradation alerts.
locals {
  notification_channels = concat(
    google_monitoring_notification_channel.email_alerts[*].id,
    var.slack_notification_channel_id != null ? [var.slack_notification_channel_id] : [],
  )
  slack_only_notification_channels = (
    var.slack_notification_channel_id != null
    ? [var.slack_notification_channel_id]
    : []
  )

  # Reminder cadence for open incidents on the critical (🚨) policies, and on
  # guarded_rows_waiting, where a missed notification loses rows. A policy
  # otherwise notifies once when an incident opens and then stays quiet for as
  # long as it remains open. Give any new 🚨 policy the same
  # notification_channel_strategy block in its alert_strategy.
  critical_renotify_interval = "86400s"
}

# ============================================================================
# Unknown Strava sport_type — log-based metric + alert
# ============================================================================
# Surfaces sport_type values that Strava added upstream before we registered
# them in schemas/sports/sport_types.json. apigateway (Go) emits a structured
# WARNING log
#   "Unknown Strava sport_type detected"
# from its sport-config layer on first sighting (deduped per process); the
# unmapped activity is bucketed to the "other" category so it still renders
# in the UI. This metric counts those WARNINGs and the alert pages on the
# first one so an operator can extend the registry.
#
# Filter keys on the structured `jsonPayload.event="unknown_sport_type"` field,
# NOT the human-readable log message, so a reworded message can't silently break
# this metric. The `event` value is the contract pinned by apigateway's
# sport-config contract test. If that event value ever changes, update it here
# in lockstep — otherwise the alert silently goes dark. See the inline comment
# on the filter below.
#
# Not gated on enable_application_metric_alerts: log-based metric descriptors
# are created with the Terraform resource itself (no app emission required),
# so the alert can bind on the first apply without the "metric does not exist
# yet" 404 that gates the OTel-based alerts.
resource "google_logging_metric" "unknown_sport_type" {
  name        = "${var.project_name}_${var.environment}_unknown_sport_type"
  description = "Strava sport_type values seen by apigateway/stravapipe that have no mapping in schemas/sports/sport_types.json. Each datapoint is one first-sighting WARNING; per-process dedup means the count tracks distinct unknown types observed (not raw activity count)."

  # Keyed on the structured `event` field, NOT the human-readable message — so a
  # reworded message can't silently break this metric. apigateway sets
  # jsonPayload.event="unknown_sport_type" via slog attr
  # (config/sport_config.go unknownSportLogEvent), pinned by a contract test.
  # `severity=WARNING` + cloud_run_revision keep an unrelated emitter of the
  # same event value from false-positiving.
  filter = <<-EOT
    resource.type="cloud_run_revision"
    severity=WARNING
    jsonPayload.event="unknown_sport_type"
  EOT

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
    labels {
      key         = "unmapped_sport_type"
      value_type  = "STRING"
      description = "The Strava sport_type value that fell through to the 'other' bucket."
    }
    labels {
      key         = "service"
      value_type  = "STRING"
      description = "Cloud Run service that emitted the warning (apigateway or stravapipe-*)."
    }
  }

  # Extract the unmapped sport name and the Cloud Run service name so the
  # alert message names the specific sport without requiring a log dive.
  label_extractors = {
    "unmapped_sport_type" = "EXTRACT(jsonPayload.unmapped_sport_type)"
    "service"             = "EXTRACT(resource.labels.service_name)"
  }
}

# HIGH (but volume-bounded): A previously-unmapped Strava sport_type just
# landed in production. The first occurrence in a given Cloud Run instance
# emits one WARNING (per-process dedup); subsequent activities of the same
# type are silently re-bucketed into "other" until the instance recycles.
# That makes the alert exactly the signal we want: page once when a new
# upstream sport appears, then go quiet so the operator can register it
# without inbox noise.
resource "google_monitoring_alert_policy" "unknown_sport_type_detected" {
  display_name = "⚠️ Strava sport_type detected with no registry mapping"
  combiner     = "OR"

  documentation {
    content = <<-EOT
      **Runbook**: docs/runbooks/unknown-sport-type-detected.md

      **HIGH**: apigateway or stravapipe just saw a Strava `sport_type` value
      that has no entry in `schemas/sports/sport_types.json`. The activity
      was bucketed into the "other" category so the user can still see it in
      the UI, but until the registry is updated all future activities of
      this type will also land in "other" instead of their proper bucket.

      **Where it came from**: the alert's `unmapped_sport_type` label names
      the exact Strava enum value (e.g., `HighIntensityIntervalTraining`).

      **Action**:
      1. Cross-check against Strava's current `SportType` enum:
         `just check-upstream-sports`.
      2. Add the value to the most fitting category in
         `schemas/sports/sport_types.json`. If none fits, leave it in
         "other" — that's a valid permanent state.
      3. Run `just sync-schemas && just verify-schemas` and open a PR.
      4. Once deployed, the alert auto-closes after 1h with no fresh firings.

      Dedup note: each Cloud Run instance only emits one WARNING per
      unmapped type. Quiet alerts don't mean the unmapped type stopped
      arriving — it means the instance hasn't recycled. Check the GCP
      "other" category counts (apigateway dashboard) to see ongoing
      volume.
    EOT
  }

  conditions {
    display_name = "Unknown sport_type detected at least once in 5m"

    condition_threshold {
      filter          = "metric.type=\"logging.googleapis.com/user/${google_logging_metric.unknown_sport_type.name}\" AND resource.type=\"cloud_run_revision\""
      duration        = "0s"
      comparison      = "COMPARISON_GT"
      threshold_value = 0

      aggregations {
        alignment_period     = "300s"
        per_series_aligner   = "ALIGN_SUM"
        cross_series_reducer = "REDUCE_SUM"
        group_by_fields      = ["metric.label.unmapped_sport_type"]
      }

      trigger {
        count = 1
      }
    }
  }

  notification_channels = local.notification_channels

  alert_strategy {
    # Per-process dedup means a recurring unmapped type produces sparse,
    # bursty datapoints (one per cold start). 1h auto-close keeps the alert
    # actionable without re-firing forever on the same gap-in-registry.
    auto_close = "3600s"
  }
}

# ============================================================================
# Account deleted — log-based metric + alert
# ============================================================================
# Strava requires written confirmation once a user's data is deleted, and the app
# can't send one yet. This tells the operator that a confirmation is due.
#
# deletion_service_app.py writes jsonPayload.cleanup_scope only after every store
# succeeds, so failures and skipped events don't count. "connection" cleanup keeps
# the account and isn't counted here.
#
# The metric has no labels on purpose. A legacy UID is a Strava athlete ID, and
# alert emails outlive the logs.
resource "google_logging_metric" "account_deleted" {
  name        = "${var.project_name}_${var.environment}_account_deleted"
  description = "Accounts whose cleanup finished in every store after a Strava disconnect."

  filter = <<-EOT
    resource.type="cloud_run_revision"
    resource.labels.service_name="${google_cloud_run_v2_service.deletion_service.name}"
    jsonPayload.cleanup_scope="legacy_account"
  EOT

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

resource "google_monitoring_alert_policy" "account_deleted" {
  display_name = "📬 Account deleted: written confirmation due"
  combiner     = "OR"

  documentation {
    content = <<-EOT
      **Runbook**: docs/runbooks/account-deleted.md

      **ACTION NEEDED**: An account was deleted after its owner disconnected
      Strava. Nothing failed. Strava requires written confirmation to that person,
      and the app doesn't send one.

      Follow the runbook to find the account, check that nothing is left, and send
      the message. Don't copy the user ID into email or chat.
    EOT
  }

  conditions {
    display_name = "At least one account deleted"

    condition_threshold {
      filter          = "metric.type=\"logging.googleapis.com/user/${google_logging_metric.account_deleted.name}\" AND resource.type=\"cloud_run_revision\""
      duration        = "0s"
      comparison      = "COMPARISON_GT"
      threshold_value = 0

      aggregations {
        alignment_period     = "300s"
        per_series_aligner   = "ALIGN_SUM"
        cross_series_reducer = "REDUCE_SUM"
      }

      trigger {
        count = 1
      }
    }
  }

  notification_channels = local.notification_channels

  alert_strategy {
    # The shortest allowed. A second deletion while this is open sends no new
    # notification, so the runbook has the operator check for more than one.
    auto_close = "1800s"
  }
}

# ============================================================================
# PostgreSQL tenant context / RLS errors — log-based metric + alert
# ============================================================================
# Fires on any apigateway ERROR emitted by packages/apigateway/adapters/postgres/
# tenant_tx.go or packages/apigateway/internal/health/handler.go when:
#   - reason="invalid_tenant_context": empty/malformed/oversized userID rejected
#     fail-closed before opening a DB transaction
#   - reason="set_tenant_context_failed": set_config('app.current_user_id', ...)
#     failed inside the tenant transaction
#   - reason="postgres_42501": PostgreSQL raised SQLSTATE 42501 (permission or
#     RLS policy denial)
#   - reason="readiness_canary_empty": /api/ready's tenant canary executed
#     cleanly under active RLS but returned zero activities or zero routes
#     (the silent-200 failure mode)
#
# Keyed on the structured jsonPayload.event="postgres_tenant_rls_error" field
# (pinned by TestQueryTenantRows_ValidationAndStructuredLogging and
# TestHandleReady_TenantCanary) rather than the human-readable log message.
# Labels are bounded and PII-free (no user IDs or SQL parameters). Not gated on
# enable_application_metric_alerts because log-based metric descriptors exist
# on first apply.
resource "google_logging_metric" "postgres_tenant_rls_errors" {
  name        = "${var.project_name}_${var.environment}_postgres_tenant_rls_errors"
  description = "apigateway PostgreSQL tenant-context validation, set_config, SQLSTATE 42501, and readiness canary empty-read errors (PII-free labels)."

  filter = <<-EOT
    resource.type="cloud_run_revision"
    resource.labels.service_name="${google_cloud_run_v2_service.api_gateway.name}"
    severity>=ERROR
    jsonPayload.event="postgres_tenant_rls_error"
  EOT

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
    labels {
      key        = "reason"
      value_type = "STRING"
      # Deliberately unchanged: label keys/value_types are ForceNew and keeping
      # metric_descriptor.labels untouched avoids unnecessary descriptor churn.
      # The label also receives reason="readiness_canary_empty".
      description = "Bounded failure class: invalid_tenant_context, set_tenant_context_failed, or postgres_42501."
    }
    labels {
      key         = "operation"
      value_type  = "STRING"
      description = "Repository read operation name (e.g., list, route_tile, get_by_id)."
    }
  }

  label_extractors = {
    "reason"    = "EXTRACT(jsonPayload.reason)"
    "operation" = "EXTRACT(jsonPayload.operation)"
  }
}

# CRITICAL: Any apigateway tenant-context, PostgreSQL 42501 RLS error, or empty
# /api/ready tenant canary read means either auth/context wiring regressed,
# role grants drifted, an RLS policy is rejecting legitimate reads, or
# READINESS_CANARY_USER_ID is stale. Page immediately on the first occurrence.
resource "google_monitoring_alert_policy" "postgres_tenant_rls_error" {
  display_name = "🚨 apigateway: PostgreSQL tenant context / RLS error"
  combiner     = "OR"

  documentation {
    content = <<-EOT
      **Runbook**: docs/runbooks/postgres-tenant-rls-error.md

      **CRITICAL**: `apigateway` emitted a structured `postgres_tenant_rls_error`
      ERROR log (`invalid_tenant_context`, `set_tenant_context_failed`,
      `postgres_42501`, or `readiness_canary_empty`).

      **Action Required**:
      1. Inspect the alert's `reason` label, then check Cloud Logging (or
         Metrics Explorer) for the affected `operation`, `table_name`,
         `pg_message`, or `has_activities` / `has_routes` / `has_external_ids`
         flags (no user IDs are logged or included in metrics).
      2. For `readiness_canary_empty`, check whether `app.current_user_id` or
         RLS policies regressed, or whether `READINESS_CANARY_USER_ID` is stale
         after an account UID move.
      3. Run the read-only readiness check to detect grant or policy drift:
         `(set -o pipefail; { printf "SET LOCAL app.expected_rls_stage = 'stage2';\n"; cat schemas/database/scripts/verify-rls-readiness.sql; } | ./scripts/database/connect.sh ${var.environment} --admin)`
      4. Never widen `apigateway` grants or add `BYPASSRLS`; follow the
         emergency rollback procedure in `docs/guides/postgres-rls.md`.
    EOT
  }

  conditions {
    display_name = "PostgreSQL tenant context or 42501 RLS error in 5m"

    condition_threshold {
      filter          = "metric.type=\"logging.googleapis.com/user/${google_logging_metric.postgres_tenant_rls_errors.name}\" AND resource.type=\"cloud_run_revision\""
      duration        = "0s"
      comparison      = "COMPARISON_GT"
      threshold_value = 0

      aggregations {
        alignment_period     = "300s"
        per_series_aligner   = "ALIGN_SUM"
        cross_series_reducer = "REDUCE_SUM"
        group_by_fields      = ["metric.label.reason"]
      }

      trigger {
        count = 1
      }
    }
  }

  notification_channels = local.notification_channels

  alert_strategy {
    auto_close = "3600s"
    dynamic "notification_channel_strategy" {
      for_each = length(local.notification_channels) > 0 ? [1] : []
      content {
        notification_channel_names = local.notification_channels
        renotify_interval          = local.critical_renotify_interval
      }
    }
  }
}
# Output the dashboard URL for easy access
output "monitoring_dashboard_url" {
  description = "URL to the GCP Monitoring Dashboard"
  value       = "https://console.cloud.google.com/monitoring/dashboards/custom/${google_monitoring_dashboard.desirelines_observability.id}"
}

output "alert_policy_ids" {
  description = "Alert policy IDs by name, with null for policies absent from this environment."
  value = {
    dlq_postgres_writer             = google_monitoring_alert_policy.dlq_postgres_writer.id
    dlq_deletion_service            = google_monitoring_alert_policy.dlq_deletion_service.id
    service_5xx                     = google_monitoring_alert_policy.service_5xx_errors.id
    apigateway_auth_failure_surge   = google_monitoring_alert_policy.apigateway_auth_failure_surge.id
    apigateway_not_found_surge      = google_monitoring_alert_policy.apigateway_not_found_surge.id
    apigateway_rate_limited_surge   = google_monitoring_alert_policy.apigateway_rate_limited_surge.id
    dispatcher_bad_request_surge    = google_monitoring_alert_policy.dispatcher_bad_request_surge.id
    old_messages                    = google_monitoring_alert_policy.old_messages.id
    apigateway_uptime               = google_monitoring_alert_policy.apigateway_uptime.id
    apigateway_readiness_failing    = google_monitoring_alert_policy.apigateway_readiness_failing.id
    python_readiness_failing        = google_monitoring_alert_policy.python_readiness_failing.id
    frontend_uptime                 = google_monitoring_alert_policy.frontend_uptime.id
    postgres_pool_exhaustion        = one(google_monitoring_alert_policy.postgres_pool_exhaustion[*].id)
    strava_api_latency              = one(google_monitoring_alert_policy.strava_api_latency[*].id)
    http_request_latency            = one(google_monitoring_alert_policy.http_request_latency[*].id)
    postgres_query_latency          = one(google_monitoring_alert_policy.postgres_query_latency[*].id)
    firestore_operation_latency     = one(google_monitoring_alert_policy.firestore_operation_latency[*].id)
    pubsub_publish_latency          = one(google_monitoring_alert_policy.pubsub_publish_latency[*].id)
    webhook_events_absent           = one(google_monitoring_alert_policy.webhook_events_absent[*].id)
    webhook_owner_check_orphan      = one(google_monitoring_alert_policy.webhook_owner_check_orphan[*].id)
    webhook_owner_check_auth_failed = one(google_monitoring_alert_policy.webhook_owner_check_auth_failed[*].id)
    webhook_owner_check_error       = one(google_monitoring_alert_policy.webhook_owner_check_error[*].id)
    webhook_deauth_forged           = one(google_monitoring_alert_policy.webhook_deauth_forged[*].id)
    webhook_deauth_cleanup_failing  = one(google_monitoring_alert_policy.webhook_deauth_cleanup_failing[*].id)
    webhook_deauth_incomplete       = one(google_monitoring_alert_policy.webhook_deauth_incomplete[*].id)
    unknown_sport_type_detected     = google_monitoring_alert_policy.unknown_sport_type_detected.id
    account_deleted                 = google_monitoring_alert_policy.account_deleted.id
    account_deletion_incomplete     = google_monitoring_alert_policy.account_deletion_incomplete.id
    dlq_account_deletion            = google_monitoring_alert_policy.dlq_account_deletion.id
    postgres_tenant_rls_error       = google_monitoring_alert_policy.postgres_tenant_rls_error.id
  }
}
# Cloud Run request logs are created before application middleware runs and
# retain the request URL, including Strava's verification-token query. Exclude
# dispatcher URLs containing raw or percent-encoded capability shapes plus
# legacy verification GETs so neither credential is routed into the project's
# _Default log bucket.
# Application logs, traces, and metrics remain available with query-free,
# redacted paths and bounded outcome labels.
resource "google_logging_project_exclusion" "dispatcher_webhook_callback_capability" {
  name        = "exclude-dispatcher-webhook-callback-capability"
  description = "Prevent Strava webhook URL credentials from being retained in Cloud Run platform request logs."
  project     = var.gcp_project_id

  filter = <<-EOT
    resource.type = "cloud_run_revision" AND
    resource.labels.service_name = "${var.project_name}-dispatcher" AND
    log_id("run.googleapis.com/requests") AND
    (httpRequest.requestUrl =~ "(?i)([0-9a-f]|%[0-9a-f]{2}){64}" OR
     (httpRequest.requestMethod = "GET" AND httpRequest.requestUrl =~ "(?i)/webhook([/?#]|$)"))
  EOT
}
