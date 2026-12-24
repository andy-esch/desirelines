# Verify default and additional role grants exclude primitive roles (including
# roles/viewer, which grants cloudtrace.traces.get) and Cloud Trace roles.
mock_provider "google" {}

variables {
  project_id        = "desirelines-test"
  environment       = "dev"
  github_repository = "example/desirelines-deploy"
}

run "default_roles_exclude_primitive_and_trace_roles" {
  command = plan
  variables {
    grant_default_roles = true
  }

  assert {
    condition = toset(concat(
      google_project_iam_member.run_developer[*].role,
      google_project_iam_member.artifact_registry_writer[*].role,
      google_project_iam_member.service_account_user[*].role,
      google_project_iam_member.firebase_hosting_admin[*].role,
      values(google_project_iam_member.default_read_roles)[*].role,
      )) == toset([
      "roles/run.developer",
      "roles/artifactregistry.writer",
      "roles/iam.serviceAccountUser",
      "roles/firebasehosting.admin",
      "roles/datastore.viewer",
      "roles/firebaserules.viewer",
      "roles/iam.workloadIdentityPoolViewer",
      "roles/serviceusage.serviceUsageViewer",
    ])
    error_message = "Default deploy roles must match the scoped deploy and read-only role set."
  }

  assert {
    condition = alltrue([
      for r in concat(
        google_project_iam_member.run_developer[*].role,
        google_project_iam_member.artifact_registry_writer[*].role,
        google_project_iam_member.service_account_user[*].role,
        google_project_iam_member.firebase_hosting_admin[*].role,
        values(google_project_iam_member.default_read_roles)[*].role,
      ) : !contains(["roles/viewer", "roles/editor", "roles/owner"], r) && !startswith(r, "roles/cloudtrace.")
    ])
    error_message = "Default deploy roles must never include primitive roles or Cloud Trace roles."
  }
}

run "build_only_sa_grants_no_default_roles" {
  command = plan
  variables {
    grant_default_roles = false
  }

  assert {
    condition = (
      length(google_project_iam_member.run_developer) == 0 &&
      length(google_project_iam_member.artifact_registry_writer) == 0 &&
      length(google_project_iam_member.service_account_user) == 0 &&
      length(google_project_iam_member.firebase_hosting_admin) == 0 &&
      length(google_project_iam_member.default_read_roles) == 0
    )
    error_message = "Build-only SAs with grant_default_roles=false must receive zero default project roles."
  }
}

run "additional_project_roles_rejects_primitive_viewer" {
  command = plan
  variables {
    additional_project_roles = ["roles/viewer"]
  }

  expect_failures = [var.additional_project_roles]
}
