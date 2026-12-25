# Guarded activity rows must not expire quietly: docs/runbooks/guarded-activity-rows.md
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


run "guarded_row_alerts_repeat_until_resolved" {
  command = plan

  variables {
    slack_notification_channel_id = "projects/desirelines-test/notificationChannels/1"
  }

  assert {
    condition = alltrue([
      for policy in [
        google_monitoring_alert_policy.guarded_rows_waiting[0],
        google_monitoring_alert_policy.dlq_activity_rows_guarded[0],
      ] : policy.alert_strategy[0].notification_channel_strategy[0].renotify_interval == "86400s"
    ])
    error_message = "Both guarded row alerts must repeat daily while rows are at risk of expiring."
  }
}
