# Off by default. Turning it on needs the key, the role and the alert together.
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

run "off_by_default" {
  command = plan

  assert {
    condition = (
      length(google_project_iam_member.api_gateway_sign_in_links) == 0 &&
      length(google_secret_manager_secret_iam_member.api_gateway_smtp_password) == 0 &&
      length(google_monitoring_alert_policy.sign_in_email_failed) == 0 &&
      !contains(google_cloud_run_v2_service.api_gateway.template[0].containers[0].env[*].name, "SIGN_IN_EMAIL_FROM") &&
      !contains(google_cloud_run_v2_service.api_gateway.template[0].volumes[*].name, "infisical-smtp-password")
    )
    error_message = "An unset sender must grant nothing and mount no empty secret, which would stop the gateway starting."
  }

  assert {
    condition     = google_secret_manager_secret.smtp_password.secret_id == "INFISICAL_SMTP_PASSWORD"
    error_message = "The secret must exist first, so the key can be added before this is turned on."
  }

  assert {
    condition = (
      google_firestore_field.sign_in_emails_expiry.collection == "sign_in_emails" &&
      google_firestore_field.sign_in_emails_expiry.field == "expires_at" &&
      length(google_firestore_field.sign_in_emails_expiry.ttl_config) == 1
    )
    error_message = "Hashed addresses must expire, even after this is turned off."
  }
}

run "on" {
  command = plan

  variables {
    sign_in_email                 = { from = "Desirelines <signin@mail.example.com>" }
    slack_notification_channel_id = "projects/desirelines-dev-test/notificationChannels/1"
  }

  assert {
    condition = {
      for env in google_cloud_run_v2_service.api_gateway.template[0].containers[0].env : env.name => env.value
      if contains(["SIGN_IN_EMAIL_FROM", "SMTP_ADDRESS", "SMTP_USERNAME"], env.name)
      } == {
      SIGN_IN_EMAIL_FROM = "Desirelines <signin@mail.example.com>"
      SMTP_ADDRESS       = "smtp.resend.com:465"
      SMTP_USERNAME      = "resend"
    }
    error_message = "The gateway needs all three settings to start."
  }

  assert {
    condition = contains([
      for mount in google_cloud_run_v2_service.api_gateway.template[0].containers[0].volume_mounts : mount.mount_path
    ], "/etc/secrets/INFISICAL_SMTP_PASSWORD")
    error_message = "The gateway reads the key from this path."
  }

  assert {
    condition     = google_project_iam_member.api_gateway_sign_in_links[0].role == "projects/desirelines-dev-test/roles/signInLinkSender"
    error_message = "Grant only the role that makes links. Predefined roles can also change logins."
  }

  assert {
    condition = (
      strcontains(google_logging_metric.sign_in_email_failed[0].filter, "jsonPayload.sign_in_email=\"failed\"") &&
      contains(google_monitoring_alert_policy.sign_in_email_failed[0].notification_channels, var.slack_notification_channel_id)
    )
    error_message = "A failed email must reach the alert channel."
  }
}

run "rejects_an_empty_sender" {
  command = plan
  variables {
    sign_in_email = { from = "" }
  }
  expect_failures = [var.sign_in_email]
}

run "rejects_an_address_without_a_port" {
  command = plan
  variables {
    sign_in_email = { from = "signin@mail.example.com", smtp_address = "smtp.example.com" }
  }
  expect_failures = [var.sign_in_email]
}
