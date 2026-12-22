# Mocked secret wiring; each environment must also verify its live credentials.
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

run "shared_stage_prepares_access_without_switching" {
  command = apply

  assert {
    condition = (
      local.activity_postgres_secrets.backfill == "INFISICAL_POSTGRES_CONN_WRITER" &&
      local.activity_postgres_secrets.deletion == "INFISICAL_POSTGRES_CONN_WRITER"
    )
    error_message = "The default stage must keep mounting the writer secret."
  }

  assert {
    condition = (
      google_secret_manager_secret_iam_member.backfill_postgres_login_access.secret_id == "INFISICAL_POSTGRES_CONN_BACKFILL" &&
      google_secret_manager_secret_iam_member.backfill_postgres_login_access.member == "serviceAccount:${google_service_account.backfill.email}" &&
      google_secret_manager_secret_iam_member.deletion_service_postgres_login_access.secret_id == "INFISICAL_POSTGRES_CONN_DELETION" &&
      google_secret_manager_secret_iam_member.deletion_service_postgres_login_access.member == "serviceAccount:${google_service_account.deletion_service.email}"
    )
    error_message = "Each workload must be able to read its own secret before the switch."
  }
}

run "dedicated_stage_switches_and_keeps_rollback" {
  command = apply

  variables {
    activity_postgres_login_stage = "dedicated"
  }

  assert {
    condition = (
      one([for v in google_cloud_run_v2_job.backfill.template[0].template[0].volumes :
      v.secret[0].secret if v.name == "infisical-postgres-conn-writer"]) == "INFISICAL_POSTGRES_CONN_BACKFILL" &&
      one([for v in google_cloud_run_v2_service.deletion_service.template[0].volumes :
      v.secret[0].secret if v.name == "infisical-postgres-conn-writer"]) == "INFISICAL_POSTGRES_CONN_DELETION" &&
      one([for v in google_cloud_run_v2_service.postgres_writer.template[0].volumes :
      v.secret[0].secret if v.name == "infisical-postgres-conn-writer"]) == "INFISICAL_POSTGRES_CONN_WRITER"
    )
    error_message = "Each workload must mount its own secret."
  }

  assert {
    condition = (
      length(google_secret_manager_secret_iam_member.backfill_postgres_access) == 1 &&
      length(google_secret_manager_secret_iam_member.deletion_service_postgres_access) == 1
    )
    error_message = "Writer-secret access must remain while older revisions can start."
  }
}

run "isolated_stage_revokes_shared_access" {
  command = apply

  variables {
    activity_postgres_login_stage = "isolated"
  }

  assert {
    condition = (
      length(google_secret_manager_secret_iam_member.backfill_postgres_access) == 0 &&
      length(google_secret_manager_secret_iam_member.deletion_service_postgres_access) == 0 &&
      local.activity_postgres_secrets.backfill == "INFISICAL_POSTGRES_CONN_BACKFILL" &&
      local.activity_postgres_secrets.deletion == "INFISICAL_POSTGRES_CONN_DELETION" &&
      google_secret_manager_secret_iam_member.postgres_writer_postgres_access.secret_id == "INFISICAL_POSTGRES_CONN_WRITER"
    )
    error_message = "Only postgres-writer may keep writer-secret access."
  }
}

run "unknown_stage_is_rejected" {
  command = plan

  variables {
    activity_postgres_login_stage = "split"
  }

  expect_failures = [var.activity_postgres_login_stage]
}
