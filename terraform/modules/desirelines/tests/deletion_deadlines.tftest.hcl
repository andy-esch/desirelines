# Disconnect cleanup: docs/guides/deauthorization-cleanup.md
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

run "deadlines_fit_a_cold_start_and_the_full_cleanup" {
  command = plan

  assert {
    condition     = google_cloud_run_v2_service.deletion_service.template[0].timeout == "300s"
    error_message = "Cloud Run must outlast the slowest cleanup that can still succeed."
  }

  assert {
    condition = (
      google_pubsub_subscription.deletion_service.ack_deadline_seconds >=
      150 + tonumber(trimsuffix(google_cloud_run_v2_service.deletion_service.template[0].timeout, "s"))
    )
    error_message = "Pub/Sub must wait for a cold start and then Cloud Run's full timeout."
  }
}

run "login_deletion_is_enabled_with_its_grant" {
  command = plan

  assert {
    condition = (
      google_project_iam_member.deletion_service_firebase_auth.role == "roles/firebaseauth.admin" &&
      one([
        for env in google_cloud_run_v2_service.deletion_service.template[0].containers[0].env :
        env.value if env.name == "ENABLE_LEGACY_LOGIN_DELETION"
      ]) == "true"
    )
    error_message = "Login deletion needs both its flag and its Firebase Auth role."
  }
}
