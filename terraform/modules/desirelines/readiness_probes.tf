# ============================================================================
# Hourly Readiness Probes (Cloud Scheduler → /ready)
# ============================================================================
# DB-touching readiness probes for apigateway + Python Cloud Run
# services. Cloud Scheduler (single region, hourly) is used instead of
# uptime checks because uptime checks fan out across ~6 probe regions at
# a 15-min minimum cadence, which would keep Neon's compute awake
# continuously.
#
# Two readiness families share the same hourly cadence (var.readiness_probe_schedule)
# so all probes land in one Neon wake window — two probes per wake costs
# the same as one. Every deep probe carries an OIDC token signed by the
# dedicated scheduler SA. Python services also enforce it at Cloud Run IAM;
# apigateway remains public for Firebase Hosting and enforces it in-app.
#
# Adding a new Python service: append one entry to
# `local.python_readiness_targets`. The for_each-driven IAM, scheduler,
# log metric filter, and shared alert all extend automatically.
# ============================================================================

# Why this isn't a second uptime check: GCP uptime checks fan out across ~6
# probe regions and have a max cadence of 15 min. We want a single, hourly,
# DB-touching probe — Cloud Scheduler hits /api/ready from one location at the
# desired cadence, so Neon's compute can stay suspended between probes.
locals {
  # Use Cloud Run's deterministic project-number URL for the operational probe.
  # Going direct avoids relying on Firebase Hosting to forward Authorization
  # unchanged, while the exact URI remains stable across revisions. The
  # apigateway /api/health uptime check still exercises the Hosting rewrite.
  apigateway_readiness_uri = "https://${var.project_name}-api-gateway-${var.gcp_project_number}.${var.gcp_region}.run.app/api/ready"
}

resource "google_cloud_scheduler_job" "apigateway_readiness" {
  name        = "${var.project_name}-${var.environment}-apigateway-readiness"
  description = "DB-touching readiness probe for apigateway (default hourly)"
  schedule    = var.readiness_probe_schedule
  time_zone   = "UTC"
  region      = var.gcp_region

  # The readiness check after a deploy can't pass until this deadline has, so
  # Scheduler's 3-minute default held up every deploy. A running service answers
  # within about 21s, and a cold start usually takes about 12s but sometimes over
  # 55s. One too slow for this fails the first attempt, and the retry reaches the
  # instance it started. The alerts below read the app's verdict, not Scheduler's.
  attempt_deadline = "60s"

  retry_config {
    # One retry, not zero: these services scale to zero, so the hourly probe
    # routinely wakes a cold (or being-replaced) single instance and the first
    # request can 503 on the startup-probe race before the instance binds. The
    # retry lands on the now-warm instance, so a transient cold-start blip reads
    # as healthy while a genuine outage still fails attempt #2. Mirrors the
    # in-app one-retry readiness policy (shared/readiness.py). min_backoff gives
    # the cold start time to finish before the retry fires.
    retry_count          = 1
    min_backoff_duration = "30s"
  }

  http_target {
    http_method = "GET"
    uri         = local.apigateway_readiness_uri

    # Cloud Run is public for Firebase Hosting rewrites, so IAM cannot protect
    # this one route. The application validates this token's
    # signature, exact audience, and immutable scheduler-SA subject before it
    # performs any DB work.
    oidc_token {
      service_account_email = google_service_account.scheduler.email
      audience              = local.apigateway_readiness_uri
    }
  }

  depends_on = [google_project_service.required_apis]
}

# Count genuine (post-retry) readiness failures from apigateway's own verdict
# log — NOT the Cloud Scheduler HTTP status. The hourly probe wakes a cold
# instance whose first attempt can 503 on the startup-probe race; the scheduler
# retry (retry_count=1) recovers it, but the scheduler logs BOTH attempts, so a
# `httpRequest.status>=400` filter counted recovered cold starts as failures and
# false-paged a few times a day. apigateway logs the structured event
# `jsonPayload.event="readiness_db_unhealthy"` exactly once, only after its own
# internal retry is exhausted — see packages/apigateway/internal/health/handler.go
# (LogEventReadinessDBUnhealthy + its contract test). Keying on the event field
# (not the message text) means the log wording can change without breaking this.
resource "google_logging_metric" "apigateway_readiness_failures" {
  name        = "${var.project_name}_${var.environment}_apigateway_readiness_failures"
  description = "Genuine (post-retry) apigateway readiness failures, from the app's verdict log event"
  filter      = <<-EOT
    resource.type="cloud_run_revision"
    resource.labels.service_name="${google_cloud_run_v2_service.api_gateway.name}"
    jsonPayload.event="readiness_db_unhealthy"
  EOT
  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

resource "google_monitoring_alert_policy" "apigateway_readiness_failing" {
  display_name = "🚨 apigateway /api/ready failing"
  combiner     = "OR"

  documentation {
    content = <<-EOT
      **Runbook**: docs/runbooks/apigateway-readiness-failing.md

      **HIGH**: At least 3 `readiness_db_unhealthy` events were emitted by
      `/api/ready` in the last 4 hours (this can occur in fewer than 3 hourly
      runs when Cloud Scheduler retries a failing probe). This typically means
      Postgres (Neon) is down, the connection pool is misconfigured, or
      apigateway's readiness/canary wiring has a bug.

      **Action**:
      1. Check Neon dashboard — is the compute suspended? Down?
      2. Check apigateway logs by structured event:
         `jsonPayload.event="readiness_db_unhealthy"` (covers DB ping failures,
         transient canary DB/transport errors after retry, and a miswired nil
         canary checker). Each occurrence is already a genuine failure —
         recovered cold-start retries are excluded by construction, and this
         metric counts the event, not the Scheduler HTTP status.
      3. If `/api/ready` returned 503 without `readiness_db_unhealthy`, check
         `jsonPayload.event="postgres_tenant_rls_error"` (which pages
         immediately on `readiness_canary_empty`, `postgres_42501`, or
         `set_tenant_context_failed`).
      4. Trigger the authenticated probe: `gcloud scheduler jobs run ${google_cloud_scheduler_job.apigateway_readiness.name} --location=${var.gcp_region} --project=${var.gcp_project_id}`.
    EOT
  }

  conditions {
    display_name = "Readiness probe failures ≥ 3 in 4h"
    condition_threshold {
      filter          = "resource.type=\"cloud_run_revision\" AND metric.type=\"logging.googleapis.com/user/${google_logging_metric.apigateway_readiness_failures.name}\""
      duration        = "0s"
      comparison      = "COMPARISON_GT"
      threshold_value = 2 # > 2 means ≥3 failures
      aggregations {
        alignment_period   = "14400s" # 4 hours
        per_series_aligner = "ALIGN_SUM"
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

# ============================================================================
# Hourly readiness checks for Python Cloud Run services
# ============================================================================
# The private (INGRESS_TRAFFIC_INTERNAL_ONLY) Python services expose
# /ready endpoints with dependency probes. Cloud Scheduler hits each one on
# the same hourly cadence as apigateway_readiness, sharing
# var.readiness_probe_schedule so the postgres-writer probe lands inside
# apigateway's Neon compute wake window — two probes during one wake costs
# the same as one probe.
#
# Auth differs from apigateway: those services aren't fronted by Firebase
# Hosting, so the scheduler must present an OIDC token signed by a
# dedicated SA whose roles/run.invoker grant is limited to /ready.
#
# Adding a Python service later: add one entry to
# local.python_readiness_targets and re-apply — the for_each on IAM and
# scheduler resources, plus the keys()-interpolated regex on the shared
# metric, all derive from that single map. No new alert resource. The only
# manual step is adding a runbook bullet in the alert documentation under
# "Likely causes" (the failure modes are per-service so they can't be
# auto-generated).

resource "google_service_account" "scheduler" {
  account_id   = "${var.project_name}-scheduler"
  display_name = "Cloud Scheduler invoker for Python /ready probes"
  description  = "Used by hourly Cloud Scheduler jobs to call internal Python Cloud Run /ready endpoints with OIDC tokens."
}

locals {
  # Single source of truth for Python readiness targets — store the full
  # service objects so downstream resources can derive both `.name` (for IAM)
  # and `.uri` (for scheduler target + OIDC audience) from one entry.
  #
  # Keys use dashes (matching the URL-safe Cloud Run service names that land
  # in scheduler `name` and the `service` metric label); the right-hand-side
  # TF resource references use underscores per Terraform identifier
  # conventions. Not a typo — the asymmetry is intentional.
  python_readiness_targets = {
    postgres-writer  = google_cloud_run_v2_service.postgres_writer
    deletion-service = google_cloud_run_v2_service.deletion_service
  }
}

# Keep the scheduler out of ingestion/deletion routes. Cloud Run evaluates
# request.path before forwarding to the app; the OIDC audience stays the
# service URI. Other invokers (including Pub/Sub push) keep their own grants.
# https://docs.cloud.google.com/run/docs/securing/managing-access#use_iam_conditions
resource "google_cloud_run_v2_service_iam_member" "scheduler_python_invoker" {
  for_each = local.python_readiness_targets

  project  = var.gcp_project_id
  location = var.gcp_region
  name     = each.value.name
  role     = "roles/run.invoker"
  member   = "serviceAccount:${google_service_account.scheduler.email}"

  condition {
    title       = "readiness-only"
    description = "Scheduler may invoke only the readiness endpoint."
    expression  = "request.path == \"/ready\""
  }
}

resource "google_cloud_scheduler_job" "python_readiness" {
  for_each = local.python_readiness_targets

  name        = "${var.project_name}-${var.environment}-${each.key}-readiness"
  description = "DB-touching readiness probe for ${each.key} (shares var.readiness_probe_schedule)"
  schedule    = var.readiness_probe_schedule
  time_zone   = "UTC"
  region      = var.gcp_region

  # Short because a deploy waits it out: see apigateway_readiness above.
  attempt_deadline = "60s"

  retry_config {
    # One retry, not zero: these services scale to zero, so the hourly probe
    # routinely wakes a cold (or being-replaced) single instance and the first
    # request can 503 on the startup-probe race before the instance binds. The
    # retry lands on the now-warm instance, so a transient cold-start blip reads
    # as healthy while a genuine outage still fails attempt #2. Mirrors the
    # in-app one-retry readiness policy (shared/readiness.py). min_backoff gives
    # the cold start time to finish before the retry fires.
    retry_count          = 1
    min_backoff_duration = "30s"
  }

  http_target {
    http_method = "GET"
    uri         = "${each.value.uri}/ready"

    # Python services are private Cloud Run (INGRESS_TRAFFIC_INTERNAL_ONLY)
    # — caller needs roles/run.invoker via OIDC. The audience must equal the
    # service URI for Cloud Run to accept the token.
    oidc_token {
      service_account_email = google_service_account.scheduler.email
      audience              = each.value.uri
    }
  }

  depends_on = [
    google_project_service.required_apis,
    google_cloud_run_v2_service_iam_member.scheduler_python_invoker,
  ]
}

# Single log-based metric covering the configured Python readiness jobs. The
# `service` label is extracted from service_name so the alert can group per
# service without spawning one metric per job.
resource "google_logging_metric" "python_readiness_failures" {
  name        = "${var.project_name}_${var.environment}_python_readiness_failures"
  description = "Genuine (post-retry) Python service readiness failures, from each app's verdict log event"
  # Count each app's own post-retry verdict — the structured event
  # `jsonPayload.event="readiness_probe_failed"`, emitted once per genuinely
  # failed probe by stravapipe.shared.readiness (READINESS_PROBE_FAILED_EVENT) —
  # NOT the Cloud Scheduler HTTP status. A cold instance's first /ready attempt
  # can 503 on the startup-probe race and the scheduler retry (retry_count=1)
  # recovers it; the old `httpRequest.status>=400` filter counted that recovered
  # probe as a failure and false-paged. Keying on the event field (not the
  # message text) means the wording can change without breaking this.
  #
  # service_name is still pinned to the known Cloud Run slugs (rather than a
  # wildcard) so an unrelated service can't get bucketed in. NOTE the asymmetry:
  # the Cloud Run service name is `${project}-<slug>` with NO environment suffix
  # (see local.python_readiness_targets / cloud_run.tf), unlike the scheduler
  # job_id this metric used to key off.
  filter = <<-EOT
    resource.type="cloud_run_revision"
    resource.labels.service_name=~"^${var.project_name}-(${join("|", keys(local.python_readiness_targets))})$"
    jsonPayload.event="readiness_probe_failed"
  EOT
  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
    labels {
      key        = "service"
      value_type = "STRING"
      # Deliberately NOT interpolated from local.python_readiness_targets.
      # metric_descriptor.labels is ForceNew, so listing the slugs here would
      # make every change to the target map plan a full metric replacement —
      # and that replacement cannot proceed while an alert policy references
      # the metric (see the replace_triggered_by on python_readiness_failing).
      # The live slugs are already visible in `filter` and `label_extractors`.
      description = "Python service slug"
    }
  }
  label_extractors = {
    "service" = "REGEXP_EXTRACT(resource.labels.service_name, \"${var.project_name}-(${join("|", keys(local.python_readiness_targets))})$\")"
  }
}

# Single alert with per-service grouping, one policy.
resource "google_monitoring_alert_policy" "python_readiness_failing" {
  display_name = "🚨 Python service /ready failing"
  combiner     = "OR"

  documentation {
    content = <<-EOT
      **Runbook**: docs/runbooks/python-readiness-failing.md

      **HIGH**: 3 consecutive hourly readiness probes against a Python
      service `/ready` have failed in the last 4 hours. The `service` label
      on the alert tells you which one (${join(" / ", keys(local.python_readiness_targets))}).

      Likely causes (add a bullet here when adding a new service to
      local.python_readiness_targets):
      - postgres-writer: Neon down, pool exhausted
      - deletion-service: BigQuery or Firestore credential expired

      **Action**:
      1. Check the failing service's logs for the `readiness_probe_failed` event
         (`jsonPayload.event="readiness_probe_failed"`, message
         `Readiness probe '...' failed after retry`). The app emits it once per
         probe only after its internal retry is exhausted, so each occurrence is
         already a genuine failure — recovered cold-start retries (the
         `; retrying after ...s` lines) are excluded by construction and this
         metric counts the event, not the Scheduler HTTP status.
      2. Test the endpoint directly via the scheduler's "Run now" button.
      3. Cross-check with apigateway readiness alert — concurrent failures
         on apigateway + postgres-writer indicate a shared (Neon) outage.
    EOT
  }

  conditions {
    display_name = "Readiness probe failures ≥ 3 in 4h (per service)"
    condition_threshold {
      filter          = "resource.type=\"cloud_run_revision\" AND metric.type=\"logging.googleapis.com/user/${google_logging_metric.python_readiness_failures.name}\""
      duration        = "0s"
      comparison      = "COMPARISON_GT"
      threshold_value = 2 # > 2 means ≥3 failures
      aggregations {
        alignment_period     = "14400s" # 4 hours, mirrors apigateway_readiness_failing
        per_series_aligner   = "ALIGN_SUM"
        cross_series_reducer = "REDUCE_SUM"
        group_by_fields      = ["metric.label.service"]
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

  # Cloud Logging refuses to delete a metric that an alert policy still
  # references, so replacing the metric deadlocks against this policy. Tying
  # this policy's lifecycle to the metric makes Terraform tear the policy down
  # first (dependents are destroyed before their dependencies) and recreate it
  # afterwards, rather than trying to update it around a destroy that cannot
  # succeed.
  lifecycle {
    replace_triggered_by = [google_logging_metric.python_readiness_failures]
  }
}

# ============================================================================
# Completed healthy readiness verdicts — log-based metric
# ============================================================================
# Counts completed HTTP 200 /ready verdicts under monitored resource
# cloud_run_revision (which already carries resource.labels.service_name and
# resource.labels.revision_name in Cloud Monitoring) with the bounded 3-value
# `event` label (zero PII, zero new IAM needed on the deploy SA because it
# already holds roles/monitoring.admin). Lets post-deploy verification confirm
# a fresh readiness probe completed on the serving revision — eliminating Cloud
# Scheduler's lastAttemptTime start-time race and distinguishing apigateway's
# tenant-canary pass (readiness_canary_healthy) from a ping-only pass
# (readiness_ping_healthy).
#
# Note: requires LOG_LEVEL=INFO (or DEBUG) on the covered services, which is
# already the platform default.
resource "google_logging_metric" "readiness_probe_healthy" {
  name        = "${var.project_name}_${var.environment}_readiness_probe_healthy"
  description = "Completed healthy /ready verdicts per Cloud Run revision (apigateway canary/ping and Python readiness probes)."

  filter = <<-EOT
    resource.type="cloud_run_revision"
    severity=INFO
    (
      (resource.labels.service_name="${google_cloud_run_v2_service.api_gateway.name}" AND (jsonPayload.event="readiness_canary_healthy" OR jsonPayload.event="readiness_ping_healthy"))
      OR
      (resource.labels.service_name=~"^${var.project_name}-(${join("|", keys(local.python_readiness_targets))})$" AND jsonPayload.event="readiness_probe_healthy")
    )
  EOT

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
    labels {
      key         = "event"
      value_type  = "STRING"
      description = "Bounded structured readiness verdict event name (readiness_canary_healthy, readiness_ping_healthy, or readiness_probe_healthy)."
    }
  }

  label_extractors = {
    "event" = "EXTRACT(jsonPayload.event)"
  }
}
