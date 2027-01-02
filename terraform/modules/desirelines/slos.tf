# ============================================================================
# Service Level Objectives
# ============================================================================
# SLOs and their burn-rate alerts. Spec lives in `docs/slo.md`; this file is
# the implementation. Burn-rate math follows the SRE Workbook's multi-window
# pattern — fast-burn (1h, 14.4× rate) for active incidents and slow-burn
# (6h, 6× rate) for sustained mild degradation. Notifications routed per
# `docs/slo.md`'s Decisions log: fast-burn → email + Slack, slow-burn →
# Slack only (lower urgency).
#
# Each alert also requires the same burn rate over a window 1/12 as long (5m for
# fast, 30m for slow), so it pages only while the problem is still happening and
# clears once good traffic follows. `alignment_period` is how often the burn rate is
# sampled, not a second window.
#
# GCP-native SLOs (this file): SLO 1 (dispatcher availability),
# SLO 4 (apigateway availability), SLO 5 (apigateway latency). All three
# attach to Cloud Run services via `google_monitoring_service` with
# `basic_service { service_type = "CLOUD_RUN" }`. SLO 1 reads Cloud Run's
# request_count; SLO 4 and SLO 5 read the apigateway's OTel request metrics
# on /v1 routes (see their sections), and their burn alerts also require a
# minimum request volume.
#
# MQL-based SLOs (separate from this file): SLO 2 (Pub/Sub DLQ ratio) and
# SLO 3 (custom freshness histogram). These target non-Cloud-Run signals
# and are implemented as alert policies with MQL queries rather than
# google_monitoring_slo resources.
# ============================================================================

# Notification routing: fast-burn alerts (paging-equivalent) reuse
# `local.notification_channels` (email + Slack); slow-burn alerts use
# `local.slack_only_notification_channels`. Both locals live in monitoring.tf
# alongside the channel resource definitions.

locals {
  # Close a burn incident after 30 minutes without data, the shortest Cloud
  # Monitoring allows. At this traffic the data often just stops after a failure,
  # and the default of 7 days would leave the incident open, so a new failure
  # would join it instead of notifying again.
  slo_burn_auto_close = "1800s"
}

# ============================================================================
# Service definitions — required parent for google_monitoring_slo resources.
# ============================================================================

resource "google_monitoring_service" "apigateway" {
  service_id   = "${var.project_name}-api-gateway-svc"
  display_name = "Desirelines API Gateway"

  basic_service {
    service_type = "CLOUD_RUN"
    service_labels = {
      service_name = google_cloud_run_v2_service.api_gateway.name
      location     = google_cloud_run_v2_service.api_gateway.location
    }
  }
}

resource "google_monitoring_service" "dispatcher" {
  service_id   = "${var.project_name}-dispatcher-svc"
  display_name = "Desirelines Dispatcher"

  basic_service {
    service_type = "CLOUD_RUN"
    service_labels = {
      service_name = google_cloud_run_v2_service.dispatcher.name
      location     = google_cloud_run_v2_service.dispatcher.location
    }
  }
}

# ============================================================================
# SLO 4 — Apigateway availability (target: 99.5% over 30 days)
# ============================================================================
# SLI definition (from docs/slo.md): "% of /v1/* requests returning HTTP < 500".
#
# Reads the apigateway's request counter, desirelines.io/http/requests
# (packages/shared/gcplog/middleware.go), on /v1 routes: 5xx is bad, anything
# else (4xx and 429 included) is good. It carries the same labels and probe
# exclusion as the histogram SLO 5 cuts, which a good/total ratio can't read:
# it needs a numeric metric.
#
# The counter is recorded in-process, after routing, so SLO 4 doesn't see a
# 5xx that Cloud Run returns itself (an instance crashing mid-request, an OOM
# kill), one from /auth/* or /ready, or a panic in the outer middleware
# (recorded as route "unknown"). A full outage still fails the /api/health
# uptime check (uptime_checks.tf).
#
# Without enable_application_metric_alerts the SLI reads Cloud Run's
# request_count for the whole service instead (no path label: probes and
# /auth/* count too). Creating an SLO fails while its metric has never been
# written in the project, so a new project starts there and switches once
# the apigateway has served /v1 traffic. Either way the SLO updates in place.

locals {
  # service.name the apigateway passes to otel.Setup
  # (packages/apigateway/cmd/apigateway/main.go), exported as the `job` label.
  apigateway_otel_job = "desirelines-api-gateway"

  # /v1 requests from the apigateway's OTel counter. `/v1(/.*)?` also matches
  # the bare /v1 route and the dev-only /v1/__synthetic_fault__ route.
  apigateway_v1_requests_filter = join(" ", [
    "metric.type=\"prometheus.googleapis.com/desirelines.io/http/requests/counter\"",
    "resource.type=\"prometheus_target\"",
    "resource.label.\"job\"=\"${local.apigateway_otel_job}\"",
    "metric.label.\"http.route\"=monitoring.regex.full_match(\"/v1(/.*)?\")",
  ])
  apigateway_request_count_filter = join(" ", [
    "metric.type=\"run.googleapis.com/request_count\"",
    "resource.type=\"cloud_run_revision\"",
    "resource.label.\"service_name\"=\"${google_cloud_run_v2_service.api_gateway.name}\"",
  ])

  apigateway_availability_total_filter = var.enable_application_metric_alerts ? local.apigateway_v1_requests_filter : local.apigateway_request_count_filter
  apigateway_availability_bad_filter = (var.enable_application_metric_alerts
    ? "${local.apigateway_v1_requests_filter} metric.label.\"http.status_code\"=monitoring.regex.full_match(\"5..\")"
    : "${local.apigateway_request_count_filter} metric.label.\"response_code_class\"=\"5xx\""
  )

  # SLO 4 and SLO 5 burn alerts page only when their window held at least
  # this many requests in the SLI's denominator. At /v1 volume (median 1
  # request in an hour that has any) one bad request alone is a 20x (SLO 5)
  # or 200x (SLO 4) burn: worth a look in the budget, not a page. Thresholds
  # come from a 30-day replay of prod: they drop the one page a lone slow
  # request caused, and the alerts stay armed in hours of real use.
  #
  # ALIGN_DELTA over these prometheus counters misses some requests right
  # after a cold start (about 15% of prod /v1 traffic), so the guard reads
  # low and errs toward silence. With application metrics off there is no
  # /v1 counter and the burn alerts fire on their two burn windows alone.
  apigateway_burn_guard = {
    fast = { window = "3600s", min_requests = 5 }
    slow = { window = "21600s", min_requests = 10 }
  }
}

resource "google_monitoring_slo" "apigateway_availability" {
  # `service` takes the short service ID, NOT the full resource path.
  # The provider substitutes this directly into the API URL's `{service}`
  # path component — passing `.name` (which is the full path) causes a
  # doubled-up URL and 404. Verified the hard way: a previous commit
  # used `.name` per a code-review suggestion; terraform apply failed
  # with a 404 on /v3/projects/.../services/projects/.../services/...
  service             = google_monitoring_service.apigateway.service_id
  slo_id              = "apigateway-availability"
  display_name        = "Apigateway availability — 99.5% over 30d"
  goal                = 0.995
  rolling_period_days = 30

  request_based_sli {
    good_total_ratio {
      # Scoped by its own labels (job or service_name): the basic_service
      # binding on the parent google_monitoring_service is organizational only
      # and does NOT restrict the SLI filters (see the SLO 2 note below).
      # Without them the SLI would aggregate every service in the project.
      bad_service_filter   = local.apigateway_availability_bad_filter
      total_service_filter = local.apigateway_availability_total_filter
    }
  }
}

# ============================================================================
# SLO 4 — Burn-rate alerts
# ============================================================================
# Fast-burn (1h / 14.4× rate): consuming the 30-day budget at this rate would
# exhaust it in ~2 days. Treated as paging-equivalent — both email + Slack.
# At 99.5% goal, 14.4× rate means bad-rate exceeds 7.2% over 1h.

resource "google_monitoring_alert_policy" "slo_4_apigateway_availability_fast_burn" {
  display_name = "SLO 4 (apigateway availability) — fast burn (1h)"
  # Both burn windows, and the volume condition (apigateway_burn_guard) when
  # application metrics are on.
  combiner = "AND"

  conditions {
    display_name = "Fast burn: 14.4× rate over 1 hour"
    condition_threshold {
      filter          = "select_slo_burn_rate(\"${google_monitoring_slo.apigateway_availability.name}\", \"3600s\")"
      comparison      = "COMPARISON_GT"
      threshold_value = 14.4
      duration        = "0s"
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_MEAN"
      }
    }
  }

  conditions {
    display_name = "Fast burn: 14.4× rate over 5 minutes"
    condition_threshold {
      filter          = "select_slo_burn_rate(\"${google_monitoring_slo.apigateway_availability.name}\", \"300s\")"
      comparison      = "COMPARISON_GT"
      threshold_value = 14.4
      duration        = "0s"
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_MEAN"
      }
    }
  }

  dynamic "conditions" {
    for_each = var.enable_application_metric_alerts ? [local.apigateway_burn_guard.fast] : []
    content {
      display_name = "Volume: at least ${conditions.value.min_requests} /v1 requests in the window"
      condition_threshold {
        filter          = local.apigateway_v1_requests_filter
        comparison      = "COMPARISON_GT"
        threshold_value = conditions.value.min_requests - 1
        duration        = "0s"
        aggregations {
          alignment_period     = conditions.value.window
          per_series_aligner   = "ALIGN_DELTA"
          cross_series_reducer = "REDUCE_SUM"
        }
      }
    }
  }

  notification_channels = local.notification_channels

  alert_strategy {
    auto_close = local.slo_burn_auto_close
  }

  documentation {
    content   = <<-EOT
      **Runbook**: docs/runbooks/slo-4-apigateway-availability.md

      The apigateway availability SLO is burning fast. At the current rate
      the 30-day error budget will be exhausted in ~2 days.

      **Targets**: 99.5% of `/v1/*` requests return < 500 over rolling 30d.
      **Error budget**: 0.5% of `/v1` requests, a handful of 5xx a month.

      **Investigate**:
      - Recent deploys on apigateway
      - Cloud Run instance health (cold-start spikes, OOM kills)
      - Database connectivity (postgres pool, Neon compute)
      - Firebase auth verification failures (separate auth metric)

      **Spec**: `docs/slo.md` SLO 4.
      **Triage**: `docs/runbooks/reading-traces.md` for trace inspection.
    EOT
    mime_type = "text/markdown"
  }
}

# Slow-burn (6h / 6× rate): consuming budget at 6× normal rate exhausts it
# in ~5 days. Lower urgency than fast-burn — Slack only, no email.
# At 99.5% goal, 6× rate means bad-rate exceeds 3% over 6h.

resource "google_monitoring_alert_policy" "slo_4_apigateway_availability_slow_burn" {
  display_name = "SLO 4 (apigateway availability) — slow burn (6h)"
  # Both burn windows, and the volume condition (apigateway_burn_guard) when
  # application metrics are on.
  combiner = "AND"

  conditions {
    display_name = "Slow burn: 6× rate over 6 hours"
    condition_threshold {
      filter          = "select_slo_burn_rate(\"${google_monitoring_slo.apigateway_availability.name}\", \"21600s\")"
      comparison      = "COMPARISON_GT"
      threshold_value = 6.0
      duration        = "0s"
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_MEAN"
      }
    }
  }

  conditions {
    display_name = "Slow burn: 6× rate over 30 minutes"
    condition_threshold {
      filter          = "select_slo_burn_rate(\"${google_monitoring_slo.apigateway_availability.name}\", \"1800s\")"
      comparison      = "COMPARISON_GT"
      threshold_value = 6.0
      duration        = "0s"
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_MEAN"
      }
    }
  }

  dynamic "conditions" {
    for_each = var.enable_application_metric_alerts ? [local.apigateway_burn_guard.slow] : []
    content {
      display_name = "Volume: at least ${conditions.value.min_requests} /v1 requests in the window"
      condition_threshold {
        filter          = local.apigateway_v1_requests_filter
        comparison      = "COMPARISON_GT"
        threshold_value = conditions.value.min_requests - 1
        duration        = "0s"
        aggregations {
          alignment_period     = conditions.value.window
          per_series_aligner   = "ALIGN_DELTA"
          cross_series_reducer = "REDUCE_SUM"
        }
      }
    }
  }

  notification_channels = local.slack_only_notification_channels

  alert_strategy {
    auto_close = local.slo_burn_auto_close
  }

  documentation {
    content   = <<-EOT
      **Runbook**: docs/runbooks/slo-4-apigateway-availability.md

      The apigateway availability SLO is burning slowly — sustained mild
      degradation. At 6× normal rate, the 30-day error budget would deplete
      in ~5 days.

      Lower urgency than fast-burn; investigate in the next working session.

      Same investigation steps as the fast-burn alert; see `docs/slo.md`
      SLO 4.
    EOT
    mime_type = "text/markdown"
  }
}

# ============================================================================
# SLO 1 — Dispatcher availability (target: 99% over 30 days)
# ============================================================================
# SLI: % of POST /webhook requests returning HTTP < 500.
#
# Lower target than apigateway (99% vs 99.5%) because volume is much lower
# (~150-600 webhooks/month vs ~7.5K-30K apigateway requests/month). At low
# volume, tighter targets flap on individual transient blips. 99% gives
# 1.5-6 fails/month budget — fits the empirical rate of occasional Cloud
# Run cold-start blips.
#
# Note: a dispatcher 5xx that Strava successfully retries is invisible to
# this SLO (Strava's retry recovers it). Only a 5xx that survives all 3
# Strava retries = lost webhook from the user's perspective.

resource "google_monitoring_slo" "dispatcher_availability" {
  service             = google_monitoring_service.dispatcher.service_id
  slo_id              = "dispatcher-availability"
  display_name        = "Dispatcher availability — 99% over 30d"
  goal                = 0.99
  rolling_period_days = 30

  request_based_sli {
    good_total_ratio {
      # Explicit service_name scope — basic_service binding is organizational
      # only and does not restrict the SLI (see the SLO 2 note below). Without
      # this the SLI aggregates every Cloud Run service and goes blind to
      # dispatcher-only regressions. Matches alerts.tf.
      bad_service_filter   = "metric.type=\"run.googleapis.com/request_count\" resource.type=\"cloud_run_revision\" resource.label.\"service_name\"=\"${google_cloud_run_v2_service.dispatcher.name}\" metric.label.\"response_code_class\"=\"5xx\""
      total_service_filter = "metric.type=\"run.googleapis.com/request_count\" resource.type=\"cloud_run_revision\" resource.label.\"service_name\"=\"${google_cloud_run_v2_service.dispatcher.name}\""
    }
  }
}

resource "google_monitoring_alert_policy" "slo_1_dispatcher_availability_fast_burn" {
  display_name = "SLO 1 (dispatcher availability) — fast burn (1h)"
  combiner     = "AND"

  conditions {
    display_name = "Fast burn: 14.4× rate over 1 hour"
    condition_threshold {
      filter          = "select_slo_burn_rate(\"${google_monitoring_slo.dispatcher_availability.name}\", \"3600s\")"
      comparison      = "COMPARISON_GT"
      threshold_value = 14.4
      duration        = "0s"
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_MEAN"
      }
    }
  }

  conditions {
    display_name = "Fast burn: 14.4× rate over 5 minutes"
    condition_threshold {
      filter          = "select_slo_burn_rate(\"${google_monitoring_slo.dispatcher_availability.name}\", \"300s\")"
      comparison      = "COMPARISON_GT"
      threshold_value = 14.4
      duration        = "0s"
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_MEAN"
      }
    }
  }

  notification_channels = local.notification_channels

  alert_strategy {
    auto_close = local.slo_burn_auto_close
  }

  documentation {
    content   = <<-EOT
      **Runbook**: docs/runbooks/slo-1-dispatcher-availability.md

      The dispatcher availability SLO is burning fast. At the current rate
      the 30-day error budget will be exhausted in ~2 days.

      **Targets**: 99% of POST /webhook requests return < 500 over rolling 30d.
      **Error budget**: ~1.5-6 sustained 5xx/month at typical volume.

      **Investigate**:
      - Recent deploys on dispatcher
      - Strava API connectivity (token refresh failures, 401 chains)
      - Firestore read failures (allowlist check, token store)
      - Pub/Sub publish failures (downstream of dispatcher work)

      **Spec**: `docs/slo.md` SLO 1.
      **Triage**: `docs/runbooks/reading-traces.md` for trace inspection;
      `docs/runbooks/webhook-events-absent.md` for the related "no events
      arriving" story.
    EOT
    mime_type = "text/markdown"
  }
}

resource "google_monitoring_alert_policy" "slo_1_dispatcher_availability_slow_burn" {
  display_name = "SLO 1 (dispatcher availability) — slow burn (6h)"
  combiner     = "AND"

  conditions {
    display_name = "Slow burn: 6× rate over 6 hours"
    condition_threshold {
      filter          = "select_slo_burn_rate(\"${google_monitoring_slo.dispatcher_availability.name}\", \"21600s\")"
      comparison      = "COMPARISON_GT"
      threshold_value = 6.0
      duration        = "0s"
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_MEAN"
      }
    }
  }

  conditions {
    display_name = "Slow burn: 6× rate over 30 minutes"
    condition_threshold {
      filter          = "select_slo_burn_rate(\"${google_monitoring_slo.dispatcher_availability.name}\", \"1800s\")"
      comparison      = "COMPARISON_GT"
      threshold_value = 6.0
      duration        = "0s"
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_MEAN"
      }
    }
  }

  notification_channels = local.slack_only_notification_channels

  alert_strategy {
    auto_close = local.slo_burn_auto_close
  }

  documentation {
    content   = <<-EOT
      **Runbook**: docs/runbooks/slo-1-dispatcher-availability.md

      The dispatcher availability SLO is burning slowly — sustained mild
      degradation. Lower urgency than fast-burn; investigate next session.

      Same investigation steps as the fast-burn alert; see `docs/slo.md`
      SLO 1.
    EOT
    mime_type = "text/markdown"
  }
}

# ============================================================================
# SLO 5 — Apigateway latency (target: 95% under 1s over 30 days)
# ============================================================================
# SLI: % of successful (2xx/3xx) /v1 requests completing in <= 1000ms.
#
# Reads the apigateway's request histogram, desirelines.io/http/request.duration
# (packages/shared/gcplog/middleware.go). It labels each request with its chi
# route and leaves out the /health and /ready probes; the route filter keeps
# /auth/* and unmatched paths (route "unknown") out too, as in SLO 4.
#
# `distribution_cut` counts the requests whose duration falls within
# `range.max`. 1000 is one of the histogram's bucket boundaries
# (extendedDurationBuckets in packages/shared/otel/provider.go), so the cut is
# exact; a `max` between boundaries makes Cloud Monitoring estimate within a
# bucket.
#
# Counts only 2xx/3xx, as the SRE Workbook does for latency: an error says
# nothing about how fast the dashboard is served, and SLO 4 already counts
# 5xx. Rejections matter most: the per-user rate limiters and the auth
# middleware run inside the /v1 routes, after the request logger, so their
# instant 429s and 401s are recorded under real /v1 routes. Counted as good,
# a flood of them would make latency look best exactly when it is worst.
#
# /v1/identity/sign-in-link is left out because it always takes at least two
# seconds, so that the time doesn't show who has access. Anyone can call it, and
# five calls would page. SLO 4 still counts its failures.
#
# Without enable_application_metric_alerts the SLI reads Cloud Run's
# request_latencies instead, which has no route label and so counts every
# request. Creating an SLO fails while its metric has never been written in
# the project, so a new project starts there and switches once the apigateway
# has served /v1 traffic. Either way the SLO updates in place.

locals {
  # The burn-alert volume guard counts the same requests: the counter and the
  # histogram are recorded together, with the same labels.
  apigateway_latency_route_filter          = "metric.label.\"http.route\"!=\"/v1/identity/sign-in-link\""
  apigateway_v1_successful_requests_filter = "${local.apigateway_v1_requests_filter} ${local.apigateway_latency_route_filter} metric.label.\"http.status_code\"=monitoring.regex.full_match(\"[23]..\")"

  apigateway_latency_sli_filter = var.enable_application_metric_alerts ? join(" ", [
    "metric.type=\"prometheus.googleapis.com/desirelines.io/http/request.duration/histogram\"",
    "resource.type=\"prometheus_target\"",
    "resource.label.\"job\"=\"${local.apigateway_otel_job}\"",
    "metric.label.\"http.route\"=monitoring.regex.full_match(\"/v1(/.*)?\")",
    local.apigateway_latency_route_filter,
    "metric.label.\"http.status_code\"=monitoring.regex.full_match(\"[23]..\")",
    ]) : join(" ", [
    "metric.type=\"run.googleapis.com/request_latencies\"",
    "resource.type=\"cloud_run_revision\"",
    "resource.label.\"service_name\"=\"${google_cloud_run_v2_service.api_gateway.name}\"",
    "metric.label.\"response_code_class\"=monitoring.regex.full_match(\"[23]xx\")",
  ])
}

resource "google_monitoring_slo" "apigateway_latency" {
  service             = google_monitoring_service.apigateway.service_id
  slo_id              = "apigateway-latency"
  display_name        = "Apigateway latency — 95% under 1s over 30d"
  goal                = 0.95
  rolling_period_days = 30

  request_based_sli {
    distribution_cut {
      # Scoped by its own labels (job or service_name): the basic_service
      # binding is organizational only and does not restrict the SLI (see the
      # SLO 2 note below).
      distribution_filter = local.apigateway_latency_sli_filter
      range {
        # Both metrics report milliseconds; requests <= 1000ms are "good."
        max = 1000
      }
    }
  }
}

resource "google_monitoring_alert_policy" "slo_5_apigateway_latency_fast_burn" {
  display_name = "SLO 5 (apigateway latency) — fast burn (1h)"
  # Both burn windows, and the volume condition (apigateway_burn_guard) when
  # application metrics are on.
  combiner = "AND"

  conditions {
    display_name = "Fast burn: 14.4× rate over 1 hour"
    condition_threshold {
      filter          = "select_slo_burn_rate(\"${google_monitoring_slo.apigateway_latency.name}\", \"3600s\")"
      comparison      = "COMPARISON_GT"
      threshold_value = 14.4
      duration        = "0s"
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_MEAN"
      }
    }
  }

  conditions {
    display_name = "Fast burn: 14.4× rate over 5 minutes"
    condition_threshold {
      filter          = "select_slo_burn_rate(\"${google_monitoring_slo.apigateway_latency.name}\", \"300s\")"
      comparison      = "COMPARISON_GT"
      threshold_value = 14.4
      duration        = "0s"
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_MEAN"
      }
    }
  }

  dynamic "conditions" {
    for_each = var.enable_application_metric_alerts ? [local.apigateway_burn_guard.fast] : []
    content {
      display_name = "Volume: at least ${conditions.value.min_requests} successful /v1 requests in the window"
      condition_threshold {
        filter          = local.apigateway_v1_successful_requests_filter
        comparison      = "COMPARISON_GT"
        threshold_value = conditions.value.min_requests - 1
        duration        = "0s"
        aggregations {
          alignment_period     = conditions.value.window
          per_series_aligner   = "ALIGN_DELTA"
          cross_series_reducer = "REDUCE_SUM"
        }
      }
    }
  }

  notification_channels = local.notification_channels

  alert_strategy {
    auto_close = local.slo_burn_auto_close
  }

  documentation {
    content   = <<-EOT
      **Runbook**: docs/runbooks/slo-5-apigateway-latency.md

      The apigateway latency SLO is burning fast. Sustained slow responses
      are pushing /v1/* p95 above 1 second. At the current rate the 30-day
      error budget will be exhausted in ~2 days.

      **Targets**: 95% of `/v1/*` requests complete in < 1000ms over rolling 30d.
      **Error budget**: 5% of requests can be slow before the budget burns.

      **Investigate**:
      - Postgres query performance (look at
        `desirelines.io/postgres/query.duration` by operation label; the
        `list_routes` and `multi_sport_*` operations are typical hot spots)
      - Neon cold compute (postgres.session.acquire elevated → cold pool,
        first query slow)
      - Cloud Run cold-start frequency (high if traffic is bursty)
      - Recent code changes that added work to the request path

      **Spec**: `docs/slo.md` SLO 5.
      **Triage**: `docs/runbooks/reading-traces.md` slow-pattern table.
    EOT
    mime_type = "text/markdown"
  }
}

resource "google_monitoring_alert_policy" "slo_5_apigateway_latency_slow_burn" {
  display_name = "SLO 5 (apigateway latency) — slow burn (6h)"
  # Both burn windows, and the volume condition (apigateway_burn_guard) when
  # application metrics are on.
  combiner = "AND"

  conditions {
    display_name = "Slow burn: 6× rate over 6 hours"
    condition_threshold {
      filter          = "select_slo_burn_rate(\"${google_monitoring_slo.apigateway_latency.name}\", \"21600s\")"
      comparison      = "COMPARISON_GT"
      threshold_value = 6.0
      duration        = "0s"
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_MEAN"
      }
    }
  }

  conditions {
    display_name = "Slow burn: 6× rate over 30 minutes"
    condition_threshold {
      filter          = "select_slo_burn_rate(\"${google_monitoring_slo.apigateway_latency.name}\", \"1800s\")"
      comparison      = "COMPARISON_GT"
      threshold_value = 6.0
      duration        = "0s"
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_MEAN"
      }
    }
  }

  dynamic "conditions" {
    for_each = var.enable_application_metric_alerts ? [local.apigateway_burn_guard.slow] : []
    content {
      display_name = "Volume: at least ${conditions.value.min_requests} successful /v1 requests in the window"
      condition_threshold {
        filter          = local.apigateway_v1_successful_requests_filter
        comparison      = "COMPARISON_GT"
        threshold_value = conditions.value.min_requests - 1
        duration        = "0s"
        aggregations {
          alignment_period     = conditions.value.window
          per_series_aligner   = "ALIGN_DELTA"
          cross_series_reducer = "REDUCE_SUM"
        }
      }
    }
  }

  notification_channels = local.slack_only_notification_channels

  alert_strategy {
    auto_close = local.slo_burn_auto_close
  }

  documentation {
    content   = <<-EOT
      **Runbook**: docs/runbooks/slo-5-apigateway-latency.md

      The apigateway latency SLO is burning slowly — sustained mild
      latency degradation. Lower urgency than fast-burn; investigate
      next session.

      Same investigation steps as the fast-burn alert; see `docs/slo.md`
      SLO 5.
    EOT
    mime_type = "text/markdown"
  }
}

# ============================================================================
# SLO 2 — Webhook ingest success (target: 99% over 30 days)
# ============================================================================
# SLI: % of activity-events Pub/Sub messages NOT ending up in postgres-writer's
# DLQ.
#
# Different shape than SLOs 1, 4, 5: Pub/Sub subscriptions aren't a supported
# basic_service type for `google_monitoring_service`, so this SLO attaches to
# a custom (user-defined) service. The SLI uses Pub/Sub subscription metrics:
#   - good: subscription/ack_message_count on postgres-writer subscription
#   - bad: subscription/dead_letter_message_count on postgres-writer
#     subscription
# Every distinct activity event ends as either acked (delivered + persisted)
# or DLQ'd (max retries exhausted). good + bad = total messages naturally;
# the provider computes good / (good + bad) as the SLI.
#
# Why postgres-writer only: its DLQ failures break the dashboard, so it is the
# user-facing subscription and the only one that rolls into the SLO. The CDC
# path to BigQuery is archive-only — the user sees no impact when BigQuery is
# behind — and carries its own static-threshold alert instead.
#
# Why activity-events only, not deauth-events: deauth events are rare and
# off-platform; failures don't tie to user-noticed product behavior. Separate
# alert exists.

resource "google_monitoring_service" "postgres_writer" {
  service_id   = "${var.project_name}-postgres-writer-svc"
  display_name = "Desirelines Postgres Writer"

  # Bind to the Cloud Run service that consumes the activity-events
  # subscription. SLO 2 measures THIS service's ingest success (its
  # DLQ rate), so binding it here gives the SLO a meaningful home in
  # GCP's Services view alongside apigateway and dispatcher.
  #
  # The basic_service binding doesn't restrict which metrics the SLI
  # can filter on — the SLI below targets Pub/Sub subscription metrics,
  # not Cloud Run metrics, and that's fine. The binding is purely
  # organizational (where the SLO appears in the UI), not a filter
  # constraint.
  #
  # Earlier draft used a custom service (no basic_service block); the
  # GCP API rejected it with "Neither basic_service nor an identifier
  # case were set." Terraform's google_monitoring_service requires one
  # of the identifier blocks at apply time, so the "user-defined custom
  # service" path isn't actually available via this resource type.
  basic_service {
    service_type = "CLOUD_RUN"
    service_labels = {
      service_name = google_cloud_run_v2_service.postgres_writer.name
      location     = google_cloud_run_v2_service.postgres_writer.location
    }
  }
}

resource "google_monitoring_slo" "webhook_ingest_success" {
  service             = google_monitoring_service.postgres_writer.service_id
  slo_id              = "webhook-ingest-success"
  display_name        = "Webhook ingest success — 99% over 30d"
  goal                = 0.99
  rolling_period_days = 30

  request_based_sli {
    good_total_ratio {
      good_service_filter = "metric.type=\"pubsub.googleapis.com/subscription/ack_message_count\" resource.type=\"pubsub_subscription\" resource.label.\"subscription_id\"=\"${google_pubsub_subscription.postgres_writer.name}\""
      bad_service_filter  = "metric.type=\"pubsub.googleapis.com/subscription/dead_letter_message_count\" resource.type=\"pubsub_subscription\" resource.label.\"subscription_id\"=\"${google_pubsub_subscription.postgres_writer.name}\""
    }
  }
}

resource "google_monitoring_alert_policy" "slo_2_webhook_ingest_success_fast_burn" {
  display_name = "SLO 2 (webhook ingest success) — fast burn (1h)"
  combiner     = "AND"

  conditions {
    display_name = "Fast burn: 14.4× rate over 1 hour"
    condition_threshold {
      filter          = "select_slo_burn_rate(\"${google_monitoring_slo.webhook_ingest_success.name}\", \"3600s\")"
      comparison      = "COMPARISON_GT"
      threshold_value = 14.4
      duration        = "0s"
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_MEAN"
      }
    }
  }

  conditions {
    display_name = "Fast burn: 14.4× rate over 5 minutes"
    condition_threshold {
      filter          = "select_slo_burn_rate(\"${google_monitoring_slo.webhook_ingest_success.name}\", \"300s\")"
      comparison      = "COMPARISON_GT"
      threshold_value = 14.4
      duration        = "0s"
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_MEAN"
      }
    }
  }

  notification_channels = local.notification_channels

  alert_strategy {
    auto_close = local.slo_burn_auto_close
  }

  documentation {
    content   = <<-EOT
      **Runbook**: docs/runbooks/slo-2-webhook-ingest-success.md

      The webhook ingest success SLO is burning fast. Activity events are
      ending up in the postgres-writer DLQ at a sustained rate. At the
      current rate the 30-day error budget will be exhausted in ~2 days.

      **Targets**: 99% of activity-events messages ack successfully (don't
      hit DLQ) over rolling 30d.
      **Error budget**: ~1.5-6 lost events/month at typical volume.

      **Investigate**:
      - Postgres-writer service health (Cloud Run logs for the actual
        failure shape — schema mismatch? connection refused? timeout?)
      - postgres-writer DLQ subscription depth in the existing
        `DLQ: PostgreSQL Writer Has Messages` alert (likely also firing)
      - Recent postgres-writer deploys or DB schema migrations
      - Neon database availability / quota
      - Pub/Sub delivery health for the `postgres-writer` subscription

      **Spec**: `docs/slo.md` SLO 2.
      **Distinct from SLO 1**: dispatcher could be 100% healthy while this
      fires — the failure is downstream of publish.
    EOT
    mime_type = "text/markdown"
  }
}

resource "google_monitoring_alert_policy" "slo_2_webhook_ingest_success_slow_burn" {
  display_name = "SLO 2 (webhook ingest success) — slow burn (6h)"
  combiner     = "AND"

  conditions {
    display_name = "Slow burn: 6× rate over 6 hours"
    condition_threshold {
      filter          = "select_slo_burn_rate(\"${google_monitoring_slo.webhook_ingest_success.name}\", \"21600s\")"
      comparison      = "COMPARISON_GT"
      threshold_value = 6.0
      duration        = "0s"
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_MEAN"
      }
    }
  }

  conditions {
    display_name = "Slow burn: 6× rate over 30 minutes"
    condition_threshold {
      filter          = "select_slo_burn_rate(\"${google_monitoring_slo.webhook_ingest_success.name}\", \"1800s\")"
      comparison      = "COMPARISON_GT"
      threshold_value = 6.0
      duration        = "0s"
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_MEAN"
      }
    }
  }

  notification_channels = local.slack_only_notification_channels

  alert_strategy {
    auto_close = local.slo_burn_auto_close
  }

  documentation {
    content   = <<-EOT
      **Runbook**: docs/runbooks/slo-2-webhook-ingest-success.md

      The webhook ingest success SLO is burning slowly — sustained mild
      DLQ activity. Lower urgency than fast-burn; investigate next session.

      Same investigation steps as the fast-burn alert; see `docs/slo.md`
      SLO 2.
    EOT
    mime_type = "text/markdown"
  }
}
