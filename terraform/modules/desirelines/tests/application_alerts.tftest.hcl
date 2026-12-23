# Application alert contracts for environments with different telemetry.
mock_provider "google" {}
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
        "metric.label.\"http.status_code\"=monitoring.regex.full_match(\"[23]..\")",
      ] : strcontains(one(one(google_monitoring_slo.apigateway_latency.request_based_sli).distribution_cut).distribution_filter, term)
    ])
    error_message = "With application metrics on, the latency SLO reads the apigateway's successful /v1 requests from its OTel histogram."
  }
}

run "latency_slo_without_application_metrics" {
  command = plan
  variables {
    enable_application_metric_alerts = false
  }

  assert {
    condition     = strcontains(one(one(google_monitoring_slo.apigateway_latency.request_based_sli).distribution_cut).distribution_filter, "metric.type=\"run.googleapis.com/request_latencies\"")
    error_message = "Without application metrics, the latency SLO reads Cloud Run's request_latencies, which exists in a new project."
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
