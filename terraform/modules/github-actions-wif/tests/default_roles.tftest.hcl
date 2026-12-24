# Verify WIF trust tightening (immutable IDs, ref/environment scoping, Renovate-safe
# defaults, provider-before-IAM ordering), default role hygiene, and per-SA actAs.
mock_provider "google" {
  mock_resource "google_iam_workload_identity_pool" {
    defaults = {
      name = "projects/123456789012/locations/global/workloadIdentityPools/github-actions"
    }
  }
  mock_resource "google_service_account" {
    defaults = {
      name  = "projects/desirelines-test/serviceAccounts/github-actions-deploy@desirelines-test.iam.gserviceaccount.com"
      email = "github-actions-deploy@desirelines-test.iam.gserviceaccount.com"
    }
  }
}

variables {
  project_id        = "desirelines-test"
  environment       = "dev"
  github_repository = "example/desirelines-deploy"
}

run "legacy_defaults_are_renovate_safe_on_inplace_upgrade" {
  command = apply
  variables {
    grant_default_roles = true
  }

  assert {
    condition = (
      toset(keys(google_iam_workload_identity_pool_provider.github[0].attribute_mapping)) == toset([
        "attribute.actor",
        "attribute.repository",
        "attribute.repository_owner",
        "google.subject",
      ]) &&
      google_iam_workload_identity_pool_provider.github[0].attribute_condition == "assertion.repository_owner == 'example'" &&
      google_service_account_iam_member.workload_identity_user["repository"].member == "principalSet://iam.googleapis.com/projects/123456789012/locations/global/workloadIdentityPools/github-actions/attribute.repository/example/desirelines-deploy"
    )
    error_message = "Default module inputs must keep base attribute_mapping and mutable repository binding so automated ref bumps do not fail with 403 on provider updates."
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
    error_message = "Unmigrated callers with empty act_as_service_accounts must retain legacy project serviceAccountUser alongside scoped read roles (no primitive roles)."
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
      length(google_project_iam_member.default_read_roles) == 0 &&
      length(google_service_account_iam_member.scoped_service_account_user) == 0
    )
    error_message = "Build-only SAs with grant_default_roles=false must receive zero default project roles or actAs grants."
  }
}

run "immutable_ids_and_main_ref_pinning" {
  command = apply
  variables {
    create_pool                = true
    github_repository_owner_id = "1111111"
    github_repository_id       = "222222222"
    allowed_refs               = ["refs/heads/main"]
    grant_default_roles        = false
  }

  assert {
    condition = (
      google_iam_workload_identity_pool_provider.github[0].attribute_condition == "assertion.repository_owner_id == '1111111'" &&
      google_iam_workload_identity_pool_provider.github[0].attribute_mapping["attribute.repository_id"] == "assertion.repository_id" &&
      google_iam_workload_identity_pool_provider.github[0].attribute_mapping["attribute.repository_id_ref"] == "has(assertion.ref) && assertion.ref != '' ? assertion.repository_id + ':' + assertion.ref : ':unscoped'" &&
      google_iam_workload_identity_pool_provider.github[0].attribute_mapping["attribute.repository_id_env"] == "has(assertion.environment) && assertion.environment != '' ? assertion.repository_id + ':' + assertion.environment : ':unscoped'" &&
      !contains(keys(google_iam_workload_identity_pool_provider.github[0].attribute_mapping), "attribute.ref") &&
      !contains(keys(google_iam_workload_identity_pool_provider.github[0].attribute_mapping), "attribute.repository_owner_id")
    )
    error_message = "Provider must enable guarded compound ID mappings without exposing unused standalone ref/owner_id attributes."
  }

  assert {
    condition = (
      length(google_service_account_iam_member.workload_identity_user) == 1 &&
      google_service_account_iam_member.workload_identity_user["ref:refs/heads/main"].member == "principalSet://iam.googleapis.com/projects/123456789012/locations/global/workloadIdentityPools/github-actions/attribute.repository_id_ref/222222222:refs/heads/main"
    )
    error_message = "Main-pinned SA must bind workloadIdentityUser on attribute.repository_id_ref with immutable repository_id."
  }
}

run "environment_scoped_deploy_sa_drops_project_act_as_when_scoped" {
  command = apply
  variables {
    create_pool                 = false
    workload_identity_pool_name = "projects/123456789012/locations/global/workloadIdentityPools/github-actions-cicd"
    github_repository_id        = "333333333"
    allowed_environments        = ["prod"]
    act_as_service_accounts = {
      dispatcher  = "projects/desirelines-test/serviceAccounts/dispatcher@desirelines-test.iam.gserviceaccount.com"
      api_gateway = "projects/desirelines-test/serviceAccounts/api-gateway@desirelines-test.iam.gserviceaccount.com"
    }
  }

  assert {
    condition = (
      length(google_iam_workload_identity_pool.github_actions) == 0 &&
      length(google_iam_workload_identity_pool_provider.github) == 0 &&
      length(google_service_account_iam_member.workload_identity_user) == 1 &&
      google_service_account_iam_member.workload_identity_user["env:prod"].member == "principalSet://iam.googleapis.com/projects/123456789012/locations/global/workloadIdentityPools/github-actions-cicd/attribute.repository_id_env/333333333:prod"
    )
    error_message = "create_pool=false must create zero pool/provider resources and bind workloadIdentityUser on attribute.repository_id_env."
  }

  assert {
    condition = (
      length(google_project_iam_member.service_account_user) == 0 &&
      length(google_service_account_iam_member.scoped_service_account_user) == 2 &&
      alltrue([for _, g in google_service_account_iam_member.scoped_service_account_user :
        g.role == "roles/iam.serviceAccountUser" &&
        g.member == "serviceAccount:github-actions-deploy@desirelines-test.iam.gserviceaccount.com"
      ]) &&
      google_service_account_iam_member.scoped_service_account_user["dispatcher"].service_account_id == "projects/desirelines-test/serviceAccounts/dispatcher@desirelines-test.iam.gserviceaccount.com" &&
      google_service_account_iam_member.scoped_service_account_user["api_gateway"].service_account_id == "projects/desirelines-test/serviceAccounts/api-gateway@desirelines-test.iam.gserviceaccount.com"
    )
    error_message = "Populating act_as_service_accounts must drop project-wide serviceAccountUser and bind per-SA roles to the deploy SA."
  }
}

run "staged_act_as_cutover_retains_project_binding_temporarily" {
  command = plan
  variables {
    create_pool                         = false
    workload_identity_pool_name         = "projects/123456789012/locations/global/workloadIdentityPools/github-actions-cicd"
    retain_project_service_account_user = true
    act_as_service_accounts = {
      dispatcher = "projects/desirelines-test/serviceAccounts/dispatcher@desirelines-test.iam.gserviceaccount.com"
    }
  }

  assert {
    condition = (
      length(google_project_iam_member.service_account_user) == 1 &&
      length(google_service_account_iam_member.scoped_service_account_user) == 1
    )
    error_message = "retain_project_service_account_user=true must keep the project binding alongside per-SA grants for zero-race cutover."
  }
}

run "phase1_extended_mapping_opt_in_without_changing_bindings" {
  command = apply
  variables {
    create_pool                       = true
    enable_extended_attribute_mapping = true
    grant_default_roles               = false
  }

  assert {
    condition = (
      contains(keys(google_iam_workload_identity_pool_provider.github[0].attribute_mapping), "attribute.repository_id_ref") &&
      contains(keys(google_iam_workload_identity_pool_provider.github[0].attribute_mapping), "attribute.repository_id_env") &&
      google_service_account_iam_member.workload_identity_user["repository"].member == "principalSet://iam.googleapis.com/projects/123456789012/locations/global/workloadIdentityPools/github-actions/attribute.repository/example/desirelines-deploy"
    )
    error_message = "enable_extended_attribute_mapping=true must stage provider mappings without altering existing repository bindings."
  }
}

run "repo_id_without_ref_or_env_binds_repository_id" {
  command = apply
  variables {
    create_pool                 = false
    workload_identity_pool_name = "projects/123456789012/locations/global/workloadIdentityPools/github-actions-cicd"
    github_repository_id        = "333333333"
  }

  assert {
    condition     = google_service_account_iam_member.workload_identity_user["repository"].member == "principalSet://iam.googleapis.com/projects/123456789012/locations/global/workloadIdentityPools/github-actions-cicd/attribute.repository_id/333333333"
    error_message = "github_repository_id without allowed_refs/allowed_environments must bind attribute.repository_id."
  }
}

run "additional_project_roles_rejects_primitive_viewer" {
  command = plan
  variables {
    additional_project_roles = ["roles/viewer"]
  }

  expect_failures = [var.additional_project_roles]
}

run "additional_project_roles_rejects_project_service_account_user" {
  command = plan
  variables {
    additional_project_roles = ["roles/iam.serviceAccountUser"]
  }

  expect_failures = [var.additional_project_roles]
}

run "rejects_non_numeric_repository_owner_id" {
  command = plan
  variables {
    github_repository_owner_id = "not-a-number"
  }

  expect_failures = [var.github_repository_owner_id]
}

run "rejects_non_numeric_repository_id" {
  command = plan
  variables {
    github_repository_id = "example/repo"
  }

  expect_failures = [var.github_repository_id]
}

run "rejects_owner_id_when_create_pool_false" {
  command = plan
  variables {
    create_pool                 = false
    workload_identity_pool_name = "projects/123456789012/locations/global/workloadIdentityPools/github-actions-cicd"
    github_repository_owner_id  = "1111111"
  }

  expect_failures = [var.github_repository_owner_id]
}

run "rejects_missing_pool_name_when_create_pool_false" {
  command = plan
  variables {
    create_pool                 = false
    workload_identity_pool_name = ""
  }

  expect_failures = [var.workload_identity_pool_name]
}

run "rejects_mutually_exclusive_refs_and_environments" {
  command = plan
  variables {
    allowed_refs         = ["refs/heads/main"]
    allowed_environments = ["prod"]
  }

  expect_failures = [var.allowed_refs]
}

run "rejects_wildcard_allowed_ref" {
  command = plan
  variables {
    allowed_refs = ["refs/heads/*"]
  }

  expect_failures = [var.allowed_refs]
}

run "rejects_invalid_allowed_environment" {
  command = plan
  variables {
    allowed_environments = ["prod:invalid"]
  }

  expect_failures = [var.allowed_environments]
}

run "rejects_cross_project_act_as_service_account" {
  command = plan
  variables {
    act_as_service_accounts = {
      dispatcher = "projects/other-project/serviceAccounts/dispatcher@other-project.iam.gserviceaccount.com"
    }
  }

  expect_failures = [var.act_as_service_accounts]
}
