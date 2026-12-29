# The email bot check needs both APIs, and Google's own account with its own role.
mock_provider "google" {
  mock_resource "google_service_account" {
    defaults = {
      name  = "projects/desirelines-test/serviceAccounts/mock-account@desirelines-test.iam.gserviceaccount.com"
      email = "mock-account@desirelines-test.iam.gserviceaccount.com"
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

override_resource {
  target = google_service_account.dispatcher
  values = {
    name  = "projects/desirelines-test/serviceAccounts/dispatcher@desirelines-test.iam.gserviceaccount.com"
    email = "dispatcher@desirelines-test.iam.gserviceaccount.com"
  }
}
override_resource {
  target = google_service_account.api_gateway
  values = {
    name  = "projects/desirelines-test/serviceAccounts/api-gateway@desirelines-test.iam.gserviceaccount.com"
    email = "api-gateway@desirelines-test.iam.gserviceaccount.com"
  }
}
override_resource {
  target = google_service_account.postgres_writer
  values = {
    name  = "projects/desirelines-test/serviceAccounts/postgres-writer@desirelines-test.iam.gserviceaccount.com"
    email = "postgres-writer@desirelines-test.iam.gserviceaccount.com"
  }
}
override_resource {
  target = google_service_account.deletion_service
  values = {
    name  = "projects/desirelines-test/serviceAccounts/deletion-service@desirelines-test.iam.gserviceaccount.com"
    email = "deletion-service@desirelines-test.iam.gserviceaccount.com"
  }
}
override_resource {
  target = google_service_account.backfill
  values = {
    name  = "projects/desirelines-test/serviceAccounts/backfill@desirelines-test.iam.gserviceaccount.com"
    email = "backfill@desirelines-test.iam.gserviceaccount.com"
  }
}
override_resource {
  target = google_service_account.scheduler
  values = {
    name  = "projects/desirelines-test/serviceAccounts/scheduler@desirelines-test.iam.gserviceaccount.com"
    email = "scheduler@desirelines-test.iam.gserviceaccount.com"
  }
}
override_resource {
  target = google_service_account.infisical_sync
  values = {
    name  = "projects/desirelines-test/serviceAccounts/infisical-sync-test-project@desirelines-test.iam.gserviceaccount.com"
    email = "infisical-sync-test-project@desirelines-test.iam.gserviceaccount.com"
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
  command = apply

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
