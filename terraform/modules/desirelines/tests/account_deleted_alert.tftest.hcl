# A finished deletion must reach the operator without naming the user:
# docs/runbooks/account-deleted.md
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

run "account_deleted_alert_counts_only_finished_deletions" {
  command = plan

  variables {
    slack_notification_channel_id = "projects/desirelines-test/notificationChannels/1"
  }

  assert {
    condition = (
      strcontains(google_logging_metric.account_deleted.filter, "resource.labels.service_name=\"desirelines-deletion-service\"") &&
      strcontains(google_logging_metric.account_deleted.filter, "jsonPayload.cleanup_scope=\"legacy_account\"")
    )
    error_message = "Count only the field the deletion service writes once every store has succeeded."
  }

  assert {
    condition = (
      length(google_logging_metric.account_deleted.metric_descriptor[0].labels) == 0 &&
      google_logging_metric.account_deleted.label_extractors == null
    )
    error_message = "The metric must carry no labels: a legacy UID is a Strava athlete ID."
  }

  assert {
    condition = (
      one(google_monitoring_alert_policy.account_deleted.conditions[0].condition_threshold).threshold_value == 0 &&
      one(google_monitoring_alert_policy.account_deleted.conditions[0].condition_threshold).duration == "0s" &&
      contains(google_monitoring_alert_policy.account_deleted.notification_channels, var.slack_notification_channel_id)
    )
    error_message = "The first deletion must notify the operator."
  }
}
