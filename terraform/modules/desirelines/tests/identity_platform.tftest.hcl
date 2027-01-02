# The email bot check needs both APIs, and Google's own account with its own role.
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
  gcp_project_id                                        = "desirelines-dev-test"
  gcp_project_number                                    = "123456789012"
  deployment_version                                    = "0123456789abcdef0123456789abcdef01234567"
  external_artifact_registry                            = "us-central1-docker.pkg.dev/desirelines-test/services"
  infisical_project_id                                  = "test-project"
  dispatcher_webhook_callback_capability_secret_version = "1"
  image_digests = {
    dispatcher = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
    apigateway = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
    stravapipe = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
  }
}

run "bot_check_access" {
  command = plan

  variables {
    enable_apis = true
  }

  assert {
    condition = alltrue([
      for api in ["identitytoolkit.googleapis.com", "recaptchaenterprise.googleapis.com"] :
      contains(keys(google_project_service.required_apis), api)
    ])
    error_message = "The email bot check needs both APIs."
  }

  assert {
    condition = (
      google_project_service_identity.identity_platform.service == "identitytoolkit.googleapis.com" &&
      google_project_iam_member.identity_platform_agent.role == "roles/identitytoolkit.serviceAgent" &&
      google_project_iam_member.identity_platform_agent.member == "serviceAccount:service-${var.gcp_project_number}@gcp-sa-identitytoolkit.iam.gserviceaccount.com"
    )
    error_message = "Only Google's Identity Platform account gets the Identity Platform agent role."
  }
}

run "sign_up_protection_is_off_by_default" {
  command = plan

  assert {
    condition = (
      length(google_identity_platform_config.sign_ups) == 0 &&
      length(google_monitoring_alert_policy.login_created) == 0 &&
      length(google_monitoring_alert_policy.sign_in_refused_surge) == 0
    )
    error_message = "A project that hasn't imported its configuration would fail the apply."
  }
}

run "sign_up_protection" {
  command = plan

  variables {
    protect_sign_ups              = true
    slack_notification_channel_id = "projects/desirelines-dev-test/notificationChannels/1"
  }

  assert {
    condition = (
      google_identity_platform_config.sign_ups[0].client[0].permissions[0].disabled_user_signup == true &&
      google_identity_platform_config.sign_ups[0].monitoring[0].request_logging[0].enabled == true
    )
    error_message = "Protection must close sign-ups and log sign-in activity."
  }

  # The entries are in jsonPayload. A filter on protoPayload matches nothing.
  assert {
    condition = alltrue([
      for metric in [google_logging_metric.login_created[0], google_logging_metric.sign_in_refused[0]] :
      strcontains(metric.filter, "identitytoolkit.googleapis.com%2Frequests") &&
      strcontains(metric.filter, "jsonPayload.") && !strcontains(metric.filter, "protoPayload") &&
      length(metric.metric_descriptor[0].labels) == 0 && metric.label_extractors == null
    ])
    error_message = "Count the real log entries, and keep addresses out of metric labels."
  }

  assert {
    condition = (
      one(google_monitoring_alert_policy.login_created[0].conditions[0].condition_threshold).threshold_value == 0 &&
      one(google_monitoring_alert_policy.sign_in_refused_surge[0].conditions[0].condition_threshold).threshold_value == 9 &&
      contains(google_monitoring_alert_policy.login_created[0].notification_channels, var.slack_notification_channel_id)
    )
    error_message = "Every new login alerts. Refused attempts alert only in a burst."
  }
}

run "sign_ups_can_be_opened_without_losing_the_alerts" {
  command = plan

  variables {
    protect_sign_ups   = true
    allow_new_sign_ups = true
  }

  assert {
    condition = (
      google_identity_platform_config.sign_ups[0].client[0].permissions[0].disabled_user_signup == false &&
      google_identity_platform_config.sign_ups[0].monitoring[0].request_logging[0].enabled == true &&
      length(google_monitoring_alert_policy.login_created) == 1
    )
    error_message = "Letting someone in must keep logging and alerts on."
  }
}
