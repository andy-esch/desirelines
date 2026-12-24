# GitHub Actions Workload Identity Federation - Variables

variable "project_id" {
  description = "GCP project ID"
  type        = string
}

variable "environment" {
  description = "Environment name (dev, prod, etc.)"
  type        = string
}

variable "github_repository" {
  description = "GitHub repository in format 'owner/repo' (e.g., 'andy-esch/desirelines')"
  type        = string

  validation {
    condition     = can(regex("^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$", var.github_repository))
    error_message = "GitHub repository must be in format 'owner/repo' with valid GitHub owner and repository characters."
  }
}

variable "github_repository_owner" {
  description = "GitHub repository owner (extracted from github_repository if not provided)"
  type        = string
  default     = ""

  validation {
    condition     = var.github_repository_owner == "" || can(regex("^[A-Za-z0-9-]+$", var.github_repository_owner))
    error_message = "github_repository_owner must be empty or a valid GitHub login/organization name."
  }
}

variable "github_repository_owner_id" {
  description = "Immutable numeric GitHub owner ID for the WIF provider attribute_condition (only valid when create_pool = true; preferred over mutable github_repository_owner)"
  type        = string
  default     = ""

  validation {
    condition     = var.github_repository_owner_id == "" || can(regex("^[0-9]+$", var.github_repository_owner_id))
    error_message = "github_repository_owner_id must be empty or a numeric GitHub owner ID."
  }

  validation {
    condition     = var.create_pool || var.github_repository_owner_id == ""
    error_message = "github_repository_owner_id only applies to the WIF provider when create_pool = true."
  }
}

variable "github_repository_id" {
  description = "Immutable numeric GitHub repository ID for workloadIdentityUser principalSet bindings (preferred over mutable github_repository)"
  type        = string
  default     = ""

  validation {
    condition     = var.github_repository_id == "" || can(regex("^[0-9]+$", var.github_repository_id))
    error_message = "github_repository_id must be empty or a numeric GitHub repository ID."
  }
}

variable "enable_extended_attribute_mapping" {
  description = "Explicitly add immutable repository_id and ref/environment compound attributes to the WIF provider (only valid when create_pool = true). Useful for a Phase 1 admin apply before callers bind the new attributes."
  type        = bool
  default     = false

  validation {
    condition     = var.create_pool || !var.enable_extended_attribute_mapping
    error_message = "enable_extended_attribute_mapping only applies to the WIF provider when create_pool = true."
  }
}

variable "allowed_refs" {
  description = "Exact Git refs allowed to impersonate this service account (e.g., ['refs/heads/main']). Mutually exclusive with allowed_environments. Wildcards are not supported by GCP principalSet matching."
  type        = set(string)
  default     = []

  validation {
    condition     = alltrue([for ref in var.allowed_refs : can(regex("^refs/[^\\s:*?]+$", ref))])
    error_message = "Each allowed_refs entry must be an exact ref starting with 'refs/' with no whitespace, colons, or wildcards."
  }

  validation {
    condition     = !(length(var.allowed_refs) > 0 && length(var.allowed_environments) > 0)
    error_message = "allowed_refs and allowed_environments are mutually exclusive (separate principalSet bindings would produce OR semantics instead of AND)."
  }
}

variable "allowed_environments" {
  description = "GitHub Actions deployment environment names allowed to impersonate this service account (e.g., ['prod']). Mutually exclusive with allowed_refs. Note: delegates branch/PR gating to GitHub Environment protection rules."
  type        = set(string)
  default     = []

  validation {
    condition     = alltrue([for env in var.allowed_environments : can(regex("^[A-Za-z0-9._-]+$", env))])
    error_message = "Each allowed_environments entry must contain only letters, digits, dots, underscores, or hyphens."
  }
}

# Workload Identity Pool configuration
variable "pool_id" {
  description = "Workload Identity Pool ID"
  type        = string
  default     = "github-actions"
}

variable "pool_display_name" {
  description = "Display name for Workload Identity Pool"
  type        = string
  default     = "GitHub Actions Pool"
}

# Workload Identity Provider configuration
variable "provider_id" {
  description = "Workload Identity Provider ID"
  type        = string
  default     = "github-oidc"
}

variable "provider_display_name" {
  description = "Display name for Workload Identity Provider"
  type        = string
  default     = "GitHub OIDC Provider"
}

# Service Account configuration
variable "service_account_id" {
  description = "Service account ID for GitHub Actions deployments"
  type        = string
  default     = "github-actions-deploy"
}

variable "service_account_display_name" {
  description = "Display name for deployment service account"
  type        = string
  default     = "GitHub Actions Deployment"
}

# Pool creation control (set false to reuse existing pool)
variable "create_pool" {
  description = "Whether to create the WIF pool and provider (set false to reuse existing)"
  type        = bool
  default     = true
}

variable "workload_identity_pool_name" {
  description = "Full resource name of existing WIF pool (required when create_pool=false, must be empty when create_pool=true)"
  type        = string
  default     = ""

  validation {
    condition = (
      var.create_pool
      ? var.workload_identity_pool_name == ""
      : can(regex("^projects/[0-9]+/locations/global/workloadIdentityPools/[a-z0-9-]+$", var.workload_identity_pool_name))
    )
    error_message = "workload_identity_pool_name must be empty when create_pool=true and a valid projects/{number}/locations/global/workloadIdentityPools/{id} resource name when create_pool=false."
  }
}

variable "grant_default_roles" {
  description = "Whether to grant the default set of project-level IAM roles (set false for build-only SAs)"
  type        = bool
  default     = true
}

variable "act_as_service_accounts" {
  description = "Map of static logical keys to full runtime service account resource names in var.project_id (projects/{project_id}/serviceAccounts/{email}) this SA may actAs via roles/iam.serviceAccountUser"
  type        = map(string)
  default     = {}

  validation {
    condition = alltrue([
      for sa in values(var.act_as_service_accounts) :
      can(regex("^projects/[^/]+/serviceAccounts/[^/]+$", sa)) &&
      startswith(sa, "projects/${var.project_id}/serviceAccounts/")
    ])
    error_message = "Each act_as_service_accounts value must be a full resource name in var.project_id: projects/{project_id}/serviceAccounts/{email}."
  }
}

variable "retain_project_service_account_user" {
  description = "Temporarily keep the legacy project-wide roles/iam.serviceAccountUser alongside act_as_service_accounts for a zero-race two-step cutover; set back to false after per-SA grants are applied"
  type        = bool
  default     = false
}

# Additional IAM roles
variable "additional_project_roles" {
  description = "Additional project-level IAM roles to grant the service account"
  type        = list(string)
  default     = []

  validation {
    condition = alltrue([
      for r in var.additional_project_roles :
      !contains(["roles/viewer", "roles/editor", "roles/owner", "roles/iam.serviceAccountUser"], r)
    ])
    error_message = "Primitive roles and project-wide roles/iam.serviceAccountUser are disallowed; grant scoped roles or use act_as_service_accounts instead."
  }
}
