# Verify least-privilege Infisical sync IAM, explicit project pinning on
# dispatcher secret bindings, and runtime service account export for scoped actAs.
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

run "infisical_sync_uses_scoped_secret_and_service_usage_roles" {
  command = apply

  assert {
    condition = (
      google_project_iam_member.infisical_secret_viewer.role == "roles/secretmanager.viewer" &&
      google_project_iam_member.infisical_secret_viewer.project == var.gcp_project_id &&
      google_project_iam_member.infisical_secret_viewer.member == "serviceAccount:infisical-sync-test-project@desirelines-test.iam.gserviceaccount.com" &&
      length(google_project_iam_member.infisical_secret_viewer.condition) == 0 &&
      google_project_iam_member.infisical_service_usage_viewer.role == "roles/serviceusage.serviceUsageViewer" &&
      google_project_iam_member.infisical_service_usage_viewer.project == var.gcp_project_id &&
      google_project_iam_member.infisical_service_usage_viewer.member == "serviceAccount:infisical-sync-test-project@desirelines-test.iam.gserviceaccount.com" &&
      length(google_project_iam_member.infisical_service_usage_viewer.condition) == 0
    )
    error_message = "Infisical sync SA must use project-level secretmanager.viewer and serviceusage.serviceUsageViewer bound to infisical_sync."
  }

  assert {
    condition = (
      google_project_iam_member.infisical_secret_version_manager.role == "roles/secretmanager.secretVersionManager" &&
      google_project_iam_member.infisical_secret_version_manager.project == var.gcp_project_id &&
      google_project_iam_member.infisical_secret_version_manager.member == "serviceAccount:infisical-sync-test-project@desirelines-test.iam.gserviceaccount.com" &&
      length(google_project_iam_member.infisical_secret_version_manager.condition) == 1 &&
      google_project_iam_member.infisical_secret_version_manager.condition[0].expression == "(resource.type == \"secretmanager.googleapis.com/Secret\" || resource.type == \"secretmanager.googleapis.com/SecretVersion\") && resource.name.startsWith(\"projects/123456789012/secrets/INFISICAL_\")" &&
      google_project_iam_member.infisical_secret_accessor.role == "roles/secretmanager.secretAccessor" &&
      google_project_iam_member.infisical_secret_accessor.project == var.gcp_project_id &&
      google_project_iam_member.infisical_secret_accessor.member == "serviceAccount:infisical-sync-test-project@desirelines-test.iam.gserviceaccount.com" &&
      length(google_project_iam_member.infisical_secret_accessor.condition) == 1 &&
      google_project_iam_member.infisical_secret_accessor.condition[0].expression == "(resource.type == \"secretmanager.googleapis.com/Secret\" || resource.type == \"secretmanager.googleapis.com/SecretVersion\") && resource.name.startsWith(\"projects/123456789012/secrets/INFISICAL_\")"
    )
    error_message = "Infisical secret version management and payload reads must bind infisical_sync and be conditioned on INFISICAL_-prefixed secrets in this project number."
  }
}

run "dispatcher_secret_iam_bindings_pin_project" {
  command = plan

  assert {
    condition = (
      length(google_secret_manager_secret_iam_member.dispatcher_webhook_tokens) == 3 &&
      alltrue([for _, g in google_secret_manager_secret_iam_member.dispatcher_webhook_tokens : g.project == var.gcp_project_id]) &&
      length(google_secret_manager_secret_iam_member.dispatcher_api_tokens) == 2 &&
      alltrue([for _, g in google_secret_manager_secret_iam_member.dispatcher_api_tokens : g.project == var.gcp_project_id])
    )
    error_message = "Every dispatcher secret IAM binding must explicitly set project = var.gcp_project_id."
  }
}

run "runtime_service_account_names_maps_each_prod_runtime_sa_and_excludes_infisical" {
  command = apply

  variables {
    environment    = "prod"
    gcp_project_id = "desirelines-prod-test"
  }

  assert {
    condition = output.runtime_service_account_names == {
      dispatcher       = "projects/desirelines-test/serviceAccounts/dispatcher@desirelines-test.iam.gserviceaccount.com"
      api_gateway      = "projects/desirelines-test/serviceAccounts/api-gateway@desirelines-test.iam.gserviceaccount.com"
      postgres_writer  = "projects/desirelines-test/serviceAccounts/postgres-writer@desirelines-test.iam.gserviceaccount.com"
      deletion_service = "projects/desirelines-test/serviceAccounts/deletion-service@desirelines-test.iam.gserviceaccount.com"
      backfill         = "projects/desirelines-test/serviceAccounts/backfill@desirelines-test.iam.gserviceaccount.com"
      scheduler        = "projects/desirelines-test/serviceAccounts/scheduler@desirelines-test.iam.gserviceaccount.com"
    }
    error_message = "runtime_service_account_names must map each core runtime key to its exact SA resource name."
  }

  assert {
    condition = (
      !contains(values(output.runtime_service_account_names), google_service_account.infisical_sync.name) &&
      alltrue([for sa in values(output.runtime_service_account_names) : can(regex("^projects/desirelines-test/serviceAccounts/[^/]+$", sa))])
    )
    error_message = "runtime_service_account_names must exclude infisical_sync and export full SA resource names."
  }
}

run "runtime_service_account_names_includes_guarded_analytics_when_prod_staged" {
  command = apply

  variables {
    environment                      = "prod"
    gcp_project_id                   = "desirelines-prod-test"
    enable_guarded_analytics_staging = true
  }

  override_resource {
    target = google_service_account.guarded_analytics_writer[0]
    values = { name = "projects/desirelines-test/serviceAccounts/guarded-analytics-writer@desirelines-test.iam.gserviceaccount.com" }
  }

  assert {
    condition = (
      contains(keys(output.runtime_service_account_names), "guarded_analytics_writer") &&
      output.runtime_service_account_names["guarded_analytics_writer"] == "projects/desirelines-test/serviceAccounts/guarded-analytics-writer@desirelines-test.iam.gserviceaccount.com"
    )
    error_message = "runtime_service_account_names must include guarded_analytics_writer when prod staging is enabled."
  }
}

run "rejects_non_numeric_gcp_project_number" {
  command = plan

  variables {
    gcp_project_number = "desirelines-dev-test"
  }

  expect_failures = [var.gcp_project_number]
}
