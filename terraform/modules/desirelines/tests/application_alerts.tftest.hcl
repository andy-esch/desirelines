# Application alert contracts for environments with different telemetry.
mock_provider "google" {
  mock_resource "google_service_account" {
    defaults = {
      name = "projects/desirelines-test/serviceAccounts/mock-account@desirelines-test.iam.gserviceaccount.com"
    }
  }
}
mock_provider "google-beta" {}
mock_provider "external" {
  mock_data "external" {
    defaults = {
      result = { exists = "true" }
    }
  }
}

variables {
  environment                                           = "dev"
  gcp_project_id                                        = "desirelines-test"
  gcp_project_number                                    = "123456789012"
  deployment_version                                    = "0123456789abcdef0123456789abcdef01234567"
  external_artifact_registry                            = "us-central1-docker.pkg.dev/desirelines-test/services"
  infisical_project_id                                  = "test-project"
  developer_email                                       = "fixture-operator@example.com"
  dispatcher_webhook_callback_capability_secret_version = "1"
  app_config = {
    log_level                        = "INFO"
    dispatcher_activity_row_encoding = "proto"
  }
  image_digests = {
    dispatcher = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
    apigateway = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
    stravapipe = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
  }
}

run "dev_application_alerts" {
  command = plan
  variables {
    environment                      = "dev"
    enable_application_metric_alerts = true
  }

  assert {
    condition = (
      length(google_monitoring_alert_policy.webhook_events_absent) == 0 &&
      length(google_monitoring_alert_policy.webhook_owner_check_orphan) == 0 &&
      length(google_monitoring_alert_policy.webhook_owner_check_auth_failed) == 0 &&
      length(google_monitoring_alert_policy.webhook_owner_check_error) == 0 &&
      length(google_monitoring_alert_policy.webhook_deauth_forged) == 0 &&
      length(google_monitoring_alert_policy.webhook_deauth_cleanup_failing) == 0 &&
      length(google_monitoring_alert_policy.webhook_deauth_incomplete) == 0
    )
    error_message = "Webhook health alerts belong in the environment that receives webhooks."
  }

  assert {
    condition = alltrue([
      for alert in [
        google_monitoring_alert_policy.strava_api_latency[0],
        google_monitoring_alert_policy.postgres_query_latency[0],
        google_monitoring_alert_policy.firestore_operation_latency[0],
        google_monitoring_alert_policy.pubsub_publish_latency[0],
      ] : one(one(alert.conditions).condition_prometheus_query_language).disable_metric_validation
    ])
    error_message = "Only dev may install sparse latency alerts before their metrics are emitted."
  }

  assert {
    condition = alltrue([
      for term in [
        "metric.type=\"prometheus.googleapis.com/desirelines.io/http/request.duration/histogram\"",
        "resource.type=\"prometheus_target\"",
        "resource.label.\"job\"=\"desirelines-api-gateway\"",
        "metric.label.\"http.route\"=monitoring.regex.full_match(\"/v1(/.*)?\")",
        "metric.label.\"http.route\"!=\"/v1/identity/sign-in-link\"",
        "metric.label.\"http.status_code\"=monitoring.regex.full_match(\"[23]..\")",
      ] : strcontains(one(one(google_monitoring_slo.apigateway_latency.request_based_sli).distribution_cut).distribution_filter, term)
    ])
    error_message = "With application metrics on, the latency SLO reads the apigateway's successful /v1 requests from its OTel histogram."
  }

  assert {
    condition = alltrue([
      for term in [
        "metric.type=\"prometheus.googleapis.com/desirelines.io/http/requests/counter\"",
        "resource.type=\"prometheus_target\"",
        "resource.label.\"job\"=\"desirelines-api-gateway\"",
        "metric.label.\"http.route\"=monitoring.regex.full_match(\"/v1(/.*)?\")",
      ] : strcontains(one(one(google_monitoring_slo.apigateway_availability.request_based_sli).good_total_ratio).total_service_filter, term)
    ])
    error_message = "With application metrics on, the availability SLO counts the apigateway's /v1 requests from its OTel counter."
  }

  assert {
    condition = (
      one(one(google_monitoring_slo.apigateway_availability.request_based_sli).good_total_ratio).bad_service_filter ==
      "${one(one(google_monitoring_slo.apigateway_availability.request_based_sli).good_total_ratio).total_service_filter} metric.label.\"http.status_code\"=monitoring.regex.full_match(\"5..\")"
    )
    error_message = "The availability SLO's bad requests are its /v1 requests that returned 5xx; 4xx and 429 stay good."
  }

  assert {
    condition = alltrue([
      for policy in [
        google_monitoring_alert_policy.slo_4_apigateway_availability_fast_burn,
        google_monitoring_alert_policy.slo_4_apigateway_availability_slow_burn,
        google_monitoring_alert_policy.slo_5_apigateway_latency_fast_burn,
        google_monitoring_alert_policy.slo_5_apigateway_latency_slow_burn,
      ] : policy.combiner == "AND" && length(policy.conditions) == 3
    ])
    error_message = "With application metrics on, each apigateway burn alert also requires a minimum request volume (AND)."
  }

  assert {
    condition = alltrue([
      for g in [
        { policy = google_monitoring_alert_policy.slo_4_apigateway_availability_fast_burn, window = "3600s", more_than = 4, status = "" },
        { policy = google_monitoring_alert_policy.slo_4_apigateway_availability_slow_burn, window = "21600s", more_than = 9, status = "" },
        { policy = google_monitoring_alert_policy.slo_5_apigateway_latency_fast_burn, window = "3600s", more_than = 4, status = " metric.label.\"http.route\"!=\"/v1/identity/sign-in-link\" metric.label.\"http.status_code\"=monitoring.regex.full_match(\"[23]..\")" },
        { policy = google_monitoring_alert_policy.slo_5_apigateway_latency_slow_burn, window = "21600s", more_than = 9, status = " metric.label.\"http.route\"!=\"/v1/identity/sign-in-link\" metric.label.\"http.status_code\"=monitoring.regex.full_match(\"[23]..\")" },
        ] : (
        one(g.policy.conditions[2].condition_threshold).filter == "${one(one(google_monitoring_slo.apigateway_availability.request_based_sli).good_total_ratio).total_service_filter}${g.status}" &&
        one(g.policy.conditions[2].condition_threshold).comparison == "COMPARISON_GT" &&
        one(g.policy.conditions[2].condition_threshold).threshold_value == g.more_than &&
        one(one(g.policy.conditions[2].condition_threshold).aggregations).alignment_period == g.window &&
        one(one(g.policy.conditions[2].condition_threshold).aggregations).per_series_aligner == "ALIGN_DELTA" &&
        one(one(g.policy.conditions[2].condition_threshold).aggregations).cross_series_reducer == "REDUCE_SUM"
      )
    ])
    error_message = "Each burn alert's volume guard counts its SLI's denominator over the burn window: more than 4 in 1h, more than 9 in 6h."
  }

  assert {
    condition = alltrue([
      for filter in [
        one(google_monitoring_alert_policy.service_5xx_errors.conditions[0].condition_threshold).filter,
        one(google_monitoring_alert_policy.service_5xx_errors.conditions[0].condition_threshold).denominator_filter,
        one(google_monitoring_alert_policy.service_5xx_errors.conditions[1].condition_threshold).filter,
      ] : strcontains(filter, "monitoring.regex.full_match(\"(desirelines-api-gateway|desirelines-deletion-service|desirelines-postgres-writer)\")")
    ])
    error_message = "With SLO 4 on the /v1 counter, the 5xx alert watches the apigateway's request_count too, so 5xx outside /v1 and ones Cloud Run returns still page."
  }

  assert {
    condition = (
      strcontains(google_logging_metric.postgres_tenant_rls_errors.filter, "resource.type=\"cloud_run_revision\"") &&
      strcontains(google_logging_metric.postgres_tenant_rls_errors.filter, "resource.labels.service_name=\"desirelines-api-gateway\"") &&
      strcontains(google_logging_metric.postgres_tenant_rls_errors.filter, "severity>=ERROR") &&
      strcontains(google_logging_metric.postgres_tenant_rls_errors.filter, "jsonPayload.event=\"postgres_tenant_rls_error\"") &&
      toset(keys(google_logging_metric.postgres_tenant_rls_errors.label_extractors)) == toset(["reason", "operation"])
    )
    error_message = "The RLS log-based metric must match apigateway's structured postgres_tenant_rls_error event and extract only PII-free reason and operation labels."
  }

  assert {
    condition = (
      strcontains(one(google_monitoring_alert_policy.postgres_tenant_rls_error.conditions[0].condition_threshold).filter, "metric.type=\"logging.googleapis.com/user/desirelines_dev_postgres_tenant_rls_errors\"") &&
      one(google_monitoring_alert_policy.postgres_tenant_rls_error.conditions[0].condition_threshold).comparison == "COMPARISON_GT" &&
      one(google_monitoring_alert_policy.postgres_tenant_rls_error.conditions[0].condition_threshold).threshold_value == 0 &&
      one(google_monitoring_alert_policy.postgres_tenant_rls_error.conditions[0].condition_threshold).duration == "0s" &&
      toset(one(one(google_monitoring_alert_policy.postgres_tenant_rls_error.conditions[0].condition_threshold).aggregations).group_by_fields) == toset(["metric.label.reason"]) &&
      one(one(google_monitoring_alert_policy.postgres_tenant_rls_error.alert_strategy).notification_channel_strategy).renotify_interval == "86400s" &&
      strcontains(one(google_monitoring_alert_policy.postgres_tenant_rls_error.documentation).content, "readiness_canary_empty")
    )
    error_message = "The RLS error alert must bind to the RLS log-based metric, page immediately (>0 in 5m) grouped by reason with the critical renotify cadence, and document readiness_canary_empty."
  }

  assert {
    condition = (
      strcontains(google_logging_metric.readiness_probe_healthy.filter, "resource.type=\"cloud_run_revision\"") &&
      strcontains(google_logging_metric.readiness_probe_healthy.filter, "severity=INFO") &&
      strcontains(google_logging_metric.readiness_probe_healthy.filter, "jsonPayload.event=\"readiness_canary_healthy\"") &&
      strcontains(google_logging_metric.readiness_probe_healthy.filter, "jsonPayload.event=\"readiness_ping_healthy\"") &&
      strcontains(google_logging_metric.readiness_probe_healthy.filter, "jsonPayload.event=\"readiness_probe_healthy\"") &&
      toset(keys(google_logging_metric.readiness_probe_healthy.label_extractors)) == toset(["event"])
    )
    error_message = "The healthy readiness log-based metric must capture apigateway canary/ping and Python readiness verdicts on cloud_run_revision with the bounded event label."
  }

  assert {
    condition = length([
      for e in one(one(google_cloud_run_v2_service.api_gateway.template).containers).env : e
      if e.name == "READINESS_CANARY_USER_ID"
    ]) == 0
    error_message = "When readiness_canary_user_id is empty, READINESS_CANARY_USER_ID must be omitted from api_gateway env vars."
  }
}

run "readiness_canary_configured" {
  command = plan
  variables {
    readiness_canary_user_id = "canary-fixture-user-1"
  }

  assert {
    condition = (
      one([
        for e in one(one(google_cloud_run_v2_service.api_gateway.template).containers).env : nonsensitive(e.value)
        if e.name == "READINESS_CANARY_USER_ID"
      ]) == "canary-fixture-user-1"
    )
    error_message = "When readiness_canary_user_id is set, api_gateway must receive READINESS_CANARY_USER_ID."
  }
}

run "readiness_canary_rejects_padded_uid" {
  command = plan
  variables {
    readiness_canary_user_id = " canary-fixture-user-1 "
  }
  expect_failures = [var.readiness_canary_user_id]
}

run "readiness_canary_rejects_control_chars" {
  command = plan
  variables {
    readiness_canary_user_id = "canary-user\nline2"
  }
  expect_failures = [var.readiness_canary_user_id]
}

run "readiness_canary_rejects_oversized_uid" {
  command = plan
  variables {
    readiness_canary_user_id = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
  }
  expect_failures = [var.readiness_canary_user_id]
}

run "readiness_canary_rejects_embedded_space" {
  command = plan
  variables {
    readiness_canary_user_id = "canary fixture uid"
  }
  expect_failures = [var.readiness_canary_user_id]
}

run "readiness_canary_rejects_non_ascii_uid" {
  command = plan
  variables {
    readiness_canary_user_id = "canary-uid-\u00e9"
  }
  expect_failures = [var.readiness_canary_user_id]
}

run "readiness_canary_lifecycle_empty_set_rotate_empty" {
  command = apply
  variables {
    readiness_canary_user_id = ""
  }

  assert {
    condition = length([
      for e in one(one(google_cloud_run_v2_service.api_gateway.template).containers).env : e
      if e.name == "READINESS_CANARY_USER_ID"
    ]) == 0
    error_message = "Initial empty state must omit READINESS_CANARY_USER_ID."
  }
}

run "readiness_canary_lifecycle_enable" {
  command = apply
  variables {
    readiness_canary_user_id = "canary-uid-v1"
  }

  assert {
    condition = one([
      for e in one(one(google_cloud_run_v2_service.api_gateway.template).containers).env : nonsensitive(e.value)
      if e.name == "READINESS_CANARY_USER_ID"
    ]) == "canary-uid-v1"
    error_message = "Enabling the canary must set READINESS_CANARY_USER_ID."
  }
}

run "readiness_canary_lifecycle_rotate" {
  command = apply
  variables {
    readiness_canary_user_id = "canary-uid-v2"
  }

  assert {
    condition = one([
      for e in one(one(google_cloud_run_v2_service.api_gateway.template).containers).env : nonsensitive(e.value)
      if e.name == "READINESS_CANARY_USER_ID"
    ]) == "canary-uid-v2"
    error_message = "Rotating the canary UID must update READINESS_CANARY_USER_ID in place."
  }
}

run "readiness_canary_lifecycle_disable" {
  command = apply
  variables {
    readiness_canary_user_id = ""
  }

  assert {
    condition = length([
      for e in one(one(google_cloud_run_v2_service.api_gateway.template).containers).env : e
      if e.name == "READINESS_CANARY_USER_ID"
    ]) == 0
    error_message = "Disabling the canary must remove READINESS_CANARY_USER_ID cleanly."
  }
}

run "slos_without_application_metrics" {
  command = plan
  variables {
    enable_application_metric_alerts = false
  }

  assert {
    condition     = strcontains(one(one(google_monitoring_slo.apigateway_latency.request_based_sli).distribution_cut).distribution_filter, "metric.type=\"run.googleapis.com/request_latencies\"")
    error_message = "Without application metrics, the latency SLO reads Cloud Run's request_latencies, which exists in a new project."
  }

  assert {
    condition = (
      strcontains(one(one(google_monitoring_slo.apigateway_availability.request_based_sli).good_total_ratio).total_service_filter, "metric.type=\"run.googleapis.com/request_count\"") &&
      strcontains(one(one(google_monitoring_slo.apigateway_availability.request_based_sli).good_total_ratio).bad_service_filter, "metric.label.\"response_code_class\"=\"5xx\"")
    )
    error_message = "Without application metrics, the availability SLO reads Cloud Run's request_count, which exists in a new project."
  }

  assert {
    condition = alltrue([
      for policy in [
        google_monitoring_alert_policy.slo_4_apigateway_availability_fast_burn,
        google_monitoring_alert_policy.slo_4_apigateway_availability_slow_burn,
        google_monitoring_alert_policy.slo_5_apigateway_latency_fast_burn,
        google_monitoring_alert_policy.slo_5_apigateway_latency_slow_burn,
      ] : policy.combiner == "AND" && length(policy.conditions) == 2
    ])
    error_message = "Without application metrics there is no /v1 counter to guard on, so the burn alerts keep only their two burn windows."
  }

  assert {
    condition = alltrue([
      for filter in [
        one(google_monitoring_alert_policy.service_5xx_errors.conditions[0].condition_threshold).filter,
        one(google_monitoring_alert_policy.service_5xx_errors.conditions[0].condition_threshold).denominator_filter,
        one(google_monitoring_alert_policy.service_5xx_errors.conditions[1].condition_threshold).filter,
      ] : strcontains(filter, "monitoring.regex.full_match(\"(desirelines-deletion-service|desirelines-postgres-writer)\")")
    ])
    error_message = "Without application metrics SLO 4 reads the apigateway's request_count itself, so the 5xx alert leaves the apigateway out rather than page twice."
  }
}

run "prod_application_alerts" {
  command = plan
  variables {
    environment                      = "prod"
    enable_application_metric_alerts = true
  }

  assert {
    condition = (
      length(google_monitoring_alert_policy.webhook_events_absent) == 1 &&
      length(google_monitoring_alert_policy.webhook_owner_check_orphan) == 1 &&
      length(google_monitoring_alert_policy.webhook_owner_check_auth_failed) == 1 &&
      length(google_monitoring_alert_policy.webhook_owner_check_error) == 1 &&
      length(google_monitoring_alert_policy.webhook_deauth_forged) == 1 &&
      length(google_monitoring_alert_policy.webhook_deauth_cleanup_failing) == 1 &&
      length(google_monitoring_alert_policy.webhook_deauth_incomplete) == 1
    )
    error_message = "Webhook health alerts belong in the environment that receives webhooks."
  }

  # one() also checks Cloud Monitoring's limit of one condition per PromQL
  # policy, which only the API enforces: a plan accepts more.
  assert {
    condition = alltrue([
      for alert in [
        google_monitoring_alert_policy.webhook_deauth_forged[0],
        google_monitoring_alert_policy.webhook_deauth_cleanup_failing[0],
        google_monitoring_alert_policy.webhook_deauth_incomplete[0],
      ] : one(one(alert.conditions).condition_prometheus_query_language).disable_metric_validation
    ])
    error_message = "Sparse zero-baseline deauth_cleanup alerts must disable metric validation so apply succeeds before the first deauth event."
  }

  assert {
    condition = (
      strcontains(
        one(google_monitoring_alert_policy.webhook_owner_check_auth_failed[0].conditions[0].condition_threshold).filter,
        "metric.labels.result=\"auth_failed\"",
      ) &&
      one(google_monitoring_alert_policy.webhook_owner_check_auth_failed[0].conditions[0].condition_threshold).duration == "0s"
    )
    error_message = "The auth_failed alert keys on the dispatcher's owner_check result label and fires on the first event: the dispatcher acks these, so the label is the only signal."
  }

  assert {
    condition = alltrue([
      for expected in [
        {
          alert    = google_monitoring_alert_policy.webhook_deauth_forged[0]
          duration = "300s"
          selector = "outcome=\"rejected_forged\""
        },
        {
          alert    = google_monitoring_alert_policy.webhook_deauth_cleanup_failing[0]
          duration = "300s"
          selector = "outcome=~\"unconfirmed_error|publish_failed\""
        },
        {
          alert    = google_monitoring_alert_policy.webhook_deauth_incomplete[0]
          duration = "0s"
          selector = "outcome=~\"delete_failed|unrecognized_authorized\""
        },
      ] :
      one(one(expected.alert.conditions).condition_prometheus_query_language).duration == expected.duration &&
      strcontains(one(one(expected.alert.conditions).condition_prometheus_query_language).query, expected.selector)
    ])
    error_message = "Deauth cleanup alerts must cover forged (300s), confirmation/handoff failure (300s), and delete failure / unrecognized authorized (0s)."
  }

  assert {
    condition = alltrue([
      for alert in [
        google_monitoring_alert_policy.strava_api_latency[0],
        google_monitoring_alert_policy.postgres_query_latency[0],
        google_monitoring_alert_policy.firestore_operation_latency[0],
        google_monitoring_alert_policy.pubsub_publish_latency[0],
      ] : !one(one(alert.conditions).condition_prometheus_query_language).disable_metric_validation
    ])
    error_message = "Only dev may install sparse latency alerts before their metrics are emitted."
  }
}

# Applied, because the burn-rate filters name SLOs that a plan doesn't know yet.
run "burn_alerts_require_a_long_and_a_short_window" {
  command = apply

  assert {
    condition = alltrue([
      for a in [
        { policy = google_monitoring_alert_policy.slo_1_dispatcher_availability_fast_burn, slo = google_monitoring_slo.dispatcher_availability.name, long = "3600s", short = "300s", rate = 14.4 },
        { policy = google_monitoring_alert_policy.slo_1_dispatcher_availability_slow_burn, slo = google_monitoring_slo.dispatcher_availability.name, long = "21600s", short = "1800s", rate = 6 },
        { policy = google_monitoring_alert_policy.slo_2_webhook_ingest_success_fast_burn, slo = google_monitoring_slo.webhook_ingest_success.name, long = "3600s", short = "300s", rate = 14.4 },
        { policy = google_monitoring_alert_policy.slo_2_webhook_ingest_success_slow_burn, slo = google_monitoring_slo.webhook_ingest_success.name, long = "21600s", short = "1800s", rate = 6 },
        { policy = google_monitoring_alert_policy.slo_4_apigateway_availability_fast_burn, slo = google_monitoring_slo.apigateway_availability.name, long = "3600s", short = "300s", rate = 14.4 },
        { policy = google_monitoring_alert_policy.slo_4_apigateway_availability_slow_burn, slo = google_monitoring_slo.apigateway_availability.name, long = "21600s", short = "1800s", rate = 6 },
        { policy = google_monitoring_alert_policy.slo_5_apigateway_latency_fast_burn, slo = google_monitoring_slo.apigateway_latency.name, long = "3600s", short = "300s", rate = 14.4 },
        { policy = google_monitoring_alert_policy.slo_5_apigateway_latency_slow_burn, slo = google_monitoring_slo.apigateway_latency.name, long = "21600s", short = "1800s", rate = 6 },
        ] : (
        a.policy.combiner == "AND" &&
        one(a.policy.alert_strategy).auto_close == "1800s" &&
        one(a.policy.conditions[0].condition_threshold).filter == "select_slo_burn_rate(\"${a.slo}\", \"${a.long}\")" &&
        one(a.policy.conditions[1].condition_threshold).filter == "select_slo_burn_rate(\"${a.slo}\", \"${a.short}\")" &&
        one(a.policy.conditions[0].condition_threshold).threshold_value == a.rate &&
        one(a.policy.conditions[1].condition_threshold).threshold_value == a.rate
      )
    ])
    error_message = "Every burn alert must exceed its burn rate over both its long window and one 1/12 as long, and close after 30 minutes without data."
  }
}
