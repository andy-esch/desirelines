# GitHub Actions Workload Identity Federation
# Enables GitHub Actions to authenticate to GCP without service account keys
# Reference: https://cloud.google.com/iam/docs/workload-identity-federation

terraform {
  required_version = ">= 1.12"

  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 8.0"
    }
  }
}

# ==============================================================================
# Local Variables
# ==============================================================================

locals {
  # Extract repository owner from "owner/repo" format
  repository_owner = var.github_repository_owner != "" ? var.github_repository_owner : split("/", var.github_repository)[0]

  # Use created pool name or provided existing pool name
  pool_name = var.create_pool ? google_iam_workload_identity_pool.github_actions[0].name : var.workload_identity_pool_name

  # Keep the provider's attribute_mapping unchanged on in-place module tag bumps
  # (ci-deploy has workloadIdentityPoolViewer, not workloadIdentityPoolAdmin)
  # until a human admin opts in or enables numeric ID / ref / environment scoping.
  enable_extended_mapping = (
    var.enable_extended_attribute_mapping ||
    var.github_repository_owner_id != "" ||
    var.github_repository_id != "" ||
    length(var.allowed_refs) > 0 ||
    length(var.allowed_environments) > 0
  )

  base_attribute_mapping = {
    "google.subject"             = "assertion.sub"
    "attribute.actor"            = "assertion.actor"
    "attribute.repository"       = "assertion.repository"
    "attribute.repository_owner" = "assertion.repository_owner"
  }

  # Compound attributes guard optional claims with has() + non-empty check and
  # a ':unscoped' sentinel (colon is invalid in repo/env names, preventing any
  # collision with valid '<repo>:<ref|env>' bindings).
  extended_attribute_mapping = {
    "attribute.repository_id"     = "assertion.repository_id"
    "attribute.repository_ref"    = "has(assertion.ref) && assertion.ref != '' ? assertion.repository + ':' + assertion.ref : ':unscoped'"
    "attribute.repository_id_ref" = "has(assertion.ref) && assertion.ref != '' ? assertion.repository_id + ':' + assertion.ref : ':unscoped'"
    "attribute.repository_env"    = "has(assertion.environment) && assertion.environment != '' ? assertion.repository + ':' + assertion.environment : ':unscoped'"
    "attribute.repository_id_env" = "has(assertion.environment) && assertion.environment != '' ? assertion.repository_id + ':' + assertion.environment : ':unscoped'"
  }

  provider_attribute_mapping = (
    local.enable_extended_mapping
    ? merge(local.base_attribute_mapping, local.extended_attribute_mapping)
    : local.base_attribute_mapping
  )

  # Prefer immutable numeric GitHub owner ID over mutable login string when provided.
  provider_attribute_condition = (
    var.github_repository_owner_id != ""
    ? "assertion.repository_owner_id == '${var.github_repository_owner_id}'"
    : "assertion.repository_owner == '${local.repository_owner}'"
  )

  repo_attr_prefix = var.github_repository_id != "" ? "attribute.repository_id" : "attribute.repository"
  repo_identifier  = var.github_repository_id != "" ? var.github_repository_id : var.github_repository

  # When allowed_refs or allowed_environments is set (mutually exclusive),
  # restrict SA impersonation to those exact ref or environment claims.
  workload_identity_members = (
    length(var.allowed_refs) > 0
    ? {
      for ref in var.allowed_refs :
      "ref:${ref}" => "principalSet://iam.googleapis.com/${local.pool_name}/${local.repo_attr_prefix}_ref/${local.repo_identifier}:${ref}"
    }
    : length(var.allowed_environments) > 0
    ? {
      for env in var.allowed_environments :
      "env:${env}" => "principalSet://iam.googleapis.com/${local.pool_name}/${local.repo_attr_prefix}_env/${local.repo_identifier}:${env}"
    }
    : {
      repository = "principalSet://iam.googleapis.com/${local.pool_name}/${local.repo_attr_prefix}/${local.repo_identifier}"
    }
  )

  # Scoped read-only roles replacing primitive `roles/viewer` (which includes
  # `cloudtrace.traces.get` and exposes Cloud Run platform trace spans carrying
  # webhook URL credentials).
  default_read_roles = toset([
    "roles/datastore.viewer",
    "roles/firebaserules.viewer",
    "roles/iam.workloadIdentityPoolViewer",
    "roles/serviceusage.serviceUsageViewer",
  ])
}

# ==============================================================================
# Workload Identity Pool
# ==============================================================================

resource "google_iam_workload_identity_pool" "github_actions" {
  count                     = var.create_pool ? 1 : 0
  project                   = var.project_id
  workload_identity_pool_id = var.pool_id
  display_name              = var.pool_display_name
  description               = "Workload Identity Pool for GitHub Actions CI/CD"
  disabled                  = false
}

# ==============================================================================
# Workload Identity Provider (GitHub OIDC)
# ==============================================================================

resource "google_iam_workload_identity_pool_provider" "github" {
  count                              = var.create_pool ? 1 : 0
  project                            = var.project_id
  workload_identity_pool_id          = google_iam_workload_identity_pool.github_actions[0].workload_identity_pool_id
  workload_identity_pool_provider_id = var.provider_id
  display_name                       = var.provider_display_name
  description                        = "GitHub OIDC provider for ${var.github_repository}"

  attribute_mapping   = local.provider_attribute_mapping
  attribute_condition = local.provider_attribute_condition

  oidc {
    issuer_uri = "https://token.actions.githubusercontent.com"
  }
}

# ==============================================================================
# Service Account for Deployments
# ==============================================================================

resource "google_service_account" "github_actions_deploy" {
  project      = var.project_id
  account_id   = var.service_account_id
  display_name = var.service_account_display_name
  description  = "Service account for GitHub Actions deployments to ${var.environment}"
}

# ==============================================================================
# IAM Bindings - Allow GitHub Actions to impersonate service account
# ==============================================================================

# Preserve existing state on in-place upgrades from singleton to for_each so
# Terraform does not destroy the live workloadIdentityUser binding in GCP.
moved {
  from = google_service_account_iam_member.workload_identity_user
  to   = google_service_account_iam_member.workload_identity_user["repository"]
}

# Allow matching GitHub Actions workflows to impersonate this service account.
# depends_on ensures provider attribute_mapping updates land before bindings
# reference new attributes. create_before_destroy avoids a gap on same-key
# member replacements (cross-key mode switches destroy/create independently).
resource "google_service_account_iam_member" "workload_identity_user" {
  for_each           = local.workload_identity_members
  service_account_id = google_service_account.github_actions_deploy.name
  role               = "roles/iam.workloadIdentityUser"
  member             = each.value

  depends_on = [google_iam_workload_identity_pool_provider.github]

  lifecycle {
    create_before_destroy = true
  }
}

# ==============================================================================
# GCP Permissions for Deployment Service Account
#
# SECURITY PRINCIPLE: CI/CD deploys applications, NOT infrastructure
# - GitHub Actions can deploy new code versions
# - GitHub Actions CANNOT modify IAM policies or actAs arbitrary project SAs
# - Infrastructure changes require Terraform apply via the deploy repo's
#   ci-deploy SA, which gets broader roles via additional_project_roles and
#   scoped actAs grants via act_as_service_accounts
# ==============================================================================

# Cloud Run Developer - Deploy new revisions of existing services
resource "google_project_iam_member" "run_developer" {
  count   = var.grant_default_roles ? 1 : 0
  project = var.project_id
  role    = "roles/run.developer"
  member  = "serviceAccount:${google_service_account.github_actions_deploy.email}"
}

# Artifact Registry Writer - Push Docker images
resource "google_project_iam_member" "artifact_registry_writer" {
  count   = var.grant_default_roles ? 1 : 0
  project = var.project_id
  role    = "roles/artifactregistry.writer"
  member  = "serviceAccount:${google_service_account.github_actions_deploy.email}"
}

# Legacy project-wide Service Account User - retained ONLY while callers have
# not yet wired act_as_service_accounts (or during a two-step zero-race cutover
# with retain_project_service_account_user = true). Dropped automatically once
# act_as_service_accounts is populated and retain_project_service_account_user
# is false, closing the run.developer + project-wide actAs escalation path.
resource "google_project_iam_member" "service_account_user" {
  count   = var.grant_default_roles && (var.retain_project_service_account_user || length(var.act_as_service_accounts) == 0) ? 1 : 0
  project = var.project_id
  role    = "roles/iam.serviceAccountUser"
  member  = "serviceAccount:${google_service_account.github_actions_deploy.email}"
}

# Scoped per-SA Service Account User grants for runtime service accounts only.
resource "google_service_account_iam_member" "scoped_service_account_user" {
  for_each           = var.act_as_service_accounts
  service_account_id = each.value
  role               = "roles/iam.serviceAccountUser"
  member             = "serviceAccount:${google_service_account.github_actions_deploy.email}"
}

# Scoped read-only roles for deploy verification and Terraform refresh.
resource "google_project_iam_member" "default_read_roles" {
  for_each = var.grant_default_roles ? local.default_read_roles : toset([])
  project  = var.project_id
  role     = each.value
  member   = "serviceAccount:${google_service_account.github_actions_deploy.email}"
}

# Firebase Hosting Admin - Deploy web frontend to Firebase Hosting
resource "google_project_iam_member" "firebase_hosting_admin" {
  count   = var.grant_default_roles ? 1 : 0
  project = var.project_id
  role    = "roles/firebasehosting.admin"
  member  = "serviceAccount:${google_service_account.github_actions_deploy.email}"
}

# ==============================================================================
# Additional Project-Level Roles (configurable per invocation)
# ==============================================================================

resource "google_project_iam_member" "additional_roles" {
  for_each = toset(var.additional_project_roles)
  project  = var.project_id
  role     = each.value
  member   = "serviceAccount:${google_service_account.github_actions_deploy.email}"
}
