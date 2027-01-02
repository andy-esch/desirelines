# Firestore holds the only copy of access records, connections and Strava tokens.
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

run "production_database_cannot_be_deleted" {
  command = plan

  variables {
    environment = "prod"
  }

  assert {
    condition = (
      google_firestore_database.user_configs.delete_protection_state == "DELETE_PROTECTION_ENABLED" &&
      google_firestore_database.user_configs.point_in_time_recovery_enablement == "POINT_IN_TIME_RECOVERY_ENABLED"
    )
    error_message = "Production Firestore needs delete protection and point-in-time recovery."
  }
}

run "development_database_can_be_recreated" {
  command = plan

  assert {
    condition     = google_firestore_database.user_configs.delete_protection_state == "DELETE_PROTECTION_DISABLED"
    error_message = "Only production needs delete protection."
  }
}
