# Variables for the Desirelines module

variable "project_name" {
  description = "Name of the project (used for resource naming)"
  type        = string
  default     = "desirelines"

  validation {
    condition     = can(regex("^[a-z][a-z0-9_]*[a-z0-9]$", var.project_name))
    error_message = "Project name must start with a letter, contain only lowercase letters, numbers, and underscores, and end with a letter or number."
  }
}

variable "environment" {
  description = "Environment name (dev, prod)"
  type        = string

  # The api-gateway refuses ENVIRONMENT=local on Cloud Run, so a "local"
  # deploy would only produce a revision that never boots.
  validation {
    condition     = contains(["dev", "prod"], var.environment)
    error_message = "Environment must be one of: dev, prod."
  }
}

variable "gcp_project_id" {
  description = "Google Cloud Project ID"
  type        = string
}

variable "gcp_project_number" {
  description = "Google Cloud Project Number (needed for service account and Secret Manager IAM conditions)"
  type        = string

  validation {
    condition     = can(regex("^[0-9]+$", var.gcp_project_number))
    error_message = "gcp_project_number must be a numeric Google Cloud project number."
  }
}

variable "gcp_region" {
  description = "Default GCP region"
  type        = string
  default     = "us-central1"
}

variable "bigquery_location" {
  description = "BigQuery dataset location"
  type        = string
  default     = "US"
}

variable "firestore_location" {
  description = "Firestore database location (region ID, e.g., 'us-central1')"
  type        = string
  default     = "us-central1"
}

variable "developer_email" {
  description = "Email of the developer account for BigQuery console access (optional)"
  type        = string
  default     = null
}

variable "slack_notification_channel_id" {
  description = "Full resource ID of an externally-managed Slack notification channel (format: projects/<project>/notificationChannels/<id>). Created once via GCP Console → Monitoring → Notification Channels → Slack OAuth flow; the channel is not managed by Terraform because the OAuth token is issued through the Console and kept out of state. Leave null to skip Slack notifications for this environment."
  type        = string
  default     = null

  validation {
    condition     = var.slack_notification_channel_id == null || can(regex("^projects/[^/]+/notificationChannels/[0-9]+$", var.slack_notification_channel_id))
    error_message = "slack_notification_channel_id must be a full resource ID in the format: projects/<project>/notificationChannels/<id>."
  }
}

# Optional variables with sensible defaults

variable "enable_apis" {
  description = "Whether to enable required GCP APIs"
  type        = bool
  default     = true
}

variable "enable_application_metric_alerts" {
  description = "Enable the OTel application-metric alert policies, point the apigateway availability and latency SLOs at the OTel request counter and histogram on /v1 routes, add a minimum-volume condition to their burn-rate alerts, and add the apigateway to the 5xx alert as a backstop for what the /v1 SLI can't see. Creating a policy or SLO fails when its metric has never been written in the project. In dev, policies on metrics dev may never write skip metric validation or are prod-only."
  type        = bool
  default     = false
}

variable "enable_activity_row_publish_alert" {
  description = "Enable the activity-row publish-failure alert after the dispatcher emits its row-publish counter in this project."
  type        = bool
  default     = false
}

variable "enable_guarded_analytics_staging" {
  description = "Stage production's guarded analytics tables, pull queue, writer identity and scoped Pub/Sub grants before cutover. Dev stages these resources by default."
  type        = bool
  default     = false
  nullable    = false
}

variable "enable_guarded_analytics_prod_job" {
  description = "Provision the manual production job when guarded analytics staging is enabled."
  type        = bool
  default     = false
  nullable    = false

  validation {
    condition     = !var.enable_guarded_analytics_prod_job || (var.environment == "prod" && var.enable_guarded_analytics_staging)
    error_message = "The guarded production job requires guarded analytics staging in production."
  }
}

variable "guarded_analytics_schedule" {
  description = "UTC cron schedule for the guarded analytics job, no more often than hourly. Null leaves the job on demand. Set it only after connection bindings are seeded."
  type        = string
  default     = null

  validation {
    condition     = var.guarded_analytics_schedule == null || var.environment == "dev" || var.enable_guarded_analytics_prod_job
    error_message = "The guarded analytics schedule requires the guarded production job."
  }
}

variable "route_activity_rows_to_guarded" {
  description = "Route the dev dispatcher's protobuf activity rows to the guarded pull queue for rehearsal."
  type        = bool
  default     = false
  nullable    = false

  validation {
    condition     = !var.route_activity_rows_to_guarded || var.environment == "dev"
    error_message = "The guarded activity-row route is available only in dev until the production handoff is ready."
  }

  validation {
    condition     = !var.route_activity_rows_to_guarded || var.app_config.dispatcher_activity_row_encoding == "proto"
    error_message = "The guarded activity-row route requires dispatcher_activity_row_encoding = \"proto\"."
  }
}

variable "stage_deletion_service_bigquery_table_grants" {
  description = "Limit deletion service Data Editor access to the live analytics table. Stage the direct grants before revoking dataset access."
  type        = bool
  default     = false
  nullable    = false
}

variable "enable_account_deletion" {
  description = "Let people without a connected provider delete their own account through the API gateway. Grants the gateway publish access to the account deletion topic. Requires a deletion service release that handles these requests."
  type        = bool
  default     = false
  nullable    = false
}

variable "protect_sign_ups" {
  description = "Stop people creating their own logins, log sign-in activity and alert on new logins. Import the project's Identity Platform configuration before turning this on. The log holds email and IP addresses."
  type        = bool
  default     = false
  nullable    = false
}

variable "allow_new_sign_ups" {
  description = "Let people create a login while protect_sign_ups is on, for example someone who was just invited. Logging and alerts stay on."
  type        = bool
  default     = false
  nullable    = false
}

variable "sign_in_email" {
  description = "Send our own sign-in email, through any provider that takes SMTP over TLS. Null turns it off. First create the signInLinkSender role and put the provider's key in INFISICAL_SMTP_PASSWORD."
  type = object({
    from          = string # "Desirelines <signin@mail.example.com>"
    smtp_address  = optional(string, "smtp.resend.com:465")
    smtp_username = optional(string, "resend")
  })
  default = null

  # The gateway turns the feature off when the sender is empty.
  validation {
    condition = var.sign_in_email == null || (
      can(regex("^[^@]*[^@\\s<]+@[^@\\s]+$", try(var.sign_in_email.from, ""))) &&
      can(regex("^[^:\\s]+:[1-9][0-9]*$", try(var.sign_in_email.smtp_address, ""))) &&
      try(length(var.sign_in_email.smtp_username) > 0, false)
    )
    error_message = "sign_in_email needs a sender address, an smtp_address like smtp.example.com:465 and a username."
  }
}

# Deployment version tracking for code provenance and observability
variable "deployment_version" {
  description = "Desired application version for observability and tag-based Cloud Run image fallback. Hosted releases use a full git commit SHA; image_digests select the deployed bytes. This value alone does not verify image provenance."
  type        = string
  default     = "latest"

  validation {
    condition     = can(regex("^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$", var.deployment_version))
    error_message = "deployment_version must be a valid Docker tag: start with alphanumeric, contain only alphanumeric/dots/hyphens/underscores, max 128 characters."
  }
}

# Persist this with the environment's declared configuration. A transient value
# would cause the next normal apply to remove the label and roll another revision.
variable "backend_redeploy_token" {
  description = "Persistent rollout token for dispatcher, API gateway and postgres-writer revision templates. Change it to roll those three services in place without replacing them; retain it on subsequent applies. Empty adds no rollout label."
  type        = string
  default     = ""
  nullable    = false

  validation {
    condition     = var.backend_redeploy_token == "" || can(regex("^[a-z0-9][a-z0-9_-]{0,62}$", var.backend_redeploy_token))
    error_message = "backend_redeploy_token must be empty or a lowercase label value of 1-63 letters, digits, underscores or hyphens, starting with a letter or digit."
  }
}

# Per-service image digests — the images this environment actually runs.
#
# WHY THIS EXISTS: `deployment_version` is a git SHA, so a tag reference changes on every
# commit even when the built bytes are identical. Terraform diffs the string and creates
# a new Cloud Run revision for every service on every push — a real traffic-shifting
# rollout for a service that did not change. Referencing an immutable digest instead
# makes Terraform's own diff engine the guard: same bytes, no diff, no revision.
#
# WHY IT IS COMMITTED per environment rather than passed only at apply time: a value
# supplied by one code path makes the rendered image reference depend on who ran the
# plan, so every other plan — scheduled drift detection, a local `terraform plan`, a
# promotion PR — renders the tag form instead and reports every Cloud Run service and
# job as changed. Committing the digests also means git records the exact bytes each
# environment runs: a revert restores an image, a promotion PR shows the image change in
# its diff, and drift detection compares live infrastructure against declared intent
# rather than against whatever a mutable tag happens to point at today.
#
# This is about deploy churn and provenance, not supply-chain immutability — Cloud Run
# already resolves a tag to a digest and pins each revision to it.
#
# Empty (the default) falls back to tag-based references. That is a bootstrap path, for
# the first apply in an environment whose tfvars has no digests yet; the deploy pipeline
# writes them on success. If it stops, the no-op revisions come back.
variable "image_digests" {
  description = "Map of service name (dispatcher/apigateway/stravapipe) to the image digest that environment runs, e.g. {dispatcher = \"sha256:abc...\"}. Committed to tfvars by the deploy pipeline. Empty falls back to tag-based references (bootstrap only)."
  type        = map(string)
  default     = {}

  validation {
    condition     = alltrue([for d in values(var.image_digests) : can(regex("^sha256:[a-f0-9]{64}$", d))])
    error_message = "Each image digest must be a full sha256 digest, e.g. 'sha256:' followed by 64 lowercase hex characters."
  }

  validation {
    condition     = alltrue([for k in keys(var.image_digests) : contains(["dispatcher", "apigateway", "stravapipe"], k)])
    error_message = "image_digests keys must be one of: dispatcher, apigateway, stravapipe."
  }
}

variable "external_artifact_registry" {
  description = "Artifact Registry URL for container images. Format: REGION-docker.pkg.dev/PROJECT_ID/REPO_NAME"
  type        = string

  validation {
    condition     = can(regex("^[a-z0-9-]+-docker\\.pkg\\.dev/.+/.+$", var.external_artifact_registry))
    error_message = "external_artifact_registry is required and must match REGION-docker.pkg.dev/PROJECT_ID/REPO_NAME format."
  }
}

variable "api_gateway_allowed_origins" {
  description = "Comma-separated list of allowed CORS origins for API Gateway"
  type        = string
  default     = ""
}

variable "readiness_probe_schedule" {
  description = "Cron schedule (UTC) for the Cloud Scheduler /api/ready probe against apigateway. Default is hourly. Each invocation wakes Neon's compute for the 5-min idle window, so this is the dominant DB-active driver after stealth wakes are removed. NOTE: dropping below hourly requires retuning google_monitoring_alert_policy.apigateway_readiness_failing — its 4h alignment window assumes ≥3 hourly samples per evaluation; reducing cadence balloons alert latency."
  type        = string
  default     = "0 * * * *"
}

variable "readiness_canary_user_id" {
  description = "Optional tenant user ID probed by apigateway's authenticated /api/ready endpoint to detect silently empty activity, route/region, or external-ID reads under active PostgreSQL RLS. Leave empty to skip the canary. Marked sensitive so standard Terraform plan output redacts it; Terraform state and Cloud Run revision env metadata still retain the configured value."
  type        = string
  default     = ""
  nullable    = false
  sensitive   = true

  validation {
    condition     = var.readiness_canary_user_id == "" || can(regex("^[!-~]{1,128}$", var.readiness_canary_user_id))
    error_message = "readiness_canary_user_id must be empty or 1-128 printable non-whitespace ASCII characters."
  }
}

variable "infisical_project_id" {
  description = "Infisical Project ID (used as suffix for integration Service Account)"
  type        = string
}

variable "dispatcher_webhook_callback_capability_secret_version" {
  description = "Numeric Google Secret Manager version mounted for the dispatcher webhook callback capability. This exceptional pin coordinates capability rotation with Strava subscription recreation; ordinary runtime secrets continue to use latest."
  # Required: the capability is mounted unconditionally now that the plain
  # /webhook route is retired, and the dispatcher fails startup without it.
  type     = string
  nullable = false

  validation {
    condition     = can(regex("^[1-9][0-9]*$", var.dispatcher_webhook_callback_capability_secret_version))
    error_message = "dispatcher_webhook_callback_capability_secret_version must be a numeric Secret Manager version."
  }
}

# ==============================================================================
# Application Config (sourced from Infisical at deploy time)
# ==============================================================================
# These values are fetched from Infisical by the calling environment and passed
# to the module. This keeps Infisical as the single source of truth for app config.

variable "app_config" {
  description = "Application configuration values from Infisical"
  type = object({
    log_level         = string
    frontend_url      = optional(string, "")
    auth_callback_url = optional(string, "")
    # Positive-only API authorization cache. Short by design: this turns a map
    # tile burst into one Firestore read while bounding allowlist revocation
    # staleness. "0" disables it for incident diagnosis.
    api_allowlist_cache_ttl = optional(string, "30s")
    # Dispatcher Firestore-lookup cache TTLs (Go duration strings, e.g. "5m").
    # "0" disables the respective cache — the incident kill switch for a suspected
    # staleness bug, settable via GitOps with no code change.
    dispatcher_allowlist_cache_ttl = optional(string, "5m")
    dispatcher_token_cache_ttl     = optional(string, "5m")
    # Enables best-effort activity-row publishing to the selected topic.
    # The incident kill switch pauses analytics publishing while primary
    # webhook delivery continues. See docs/runbooks/activity-row-publish-failing.md.
    dispatcher_activity_row_publish_enabled = optional(bool, false)
    # Wire format for activity rows. Native CDC uses this value for the
    # producer, topic schema and subscription mapping. The guarded route
    # requires "proto".
    dispatcher_activity_row_encoding = optional(string, "json")
  })
  default = {
    log_level = "INFO"
  }

}
