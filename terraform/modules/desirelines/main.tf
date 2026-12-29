# Desirelines Core Infrastructure Module
# This module creates all the core GCP resources needed for the desirelines project

terraform {
  required_version = ">= 1.12"
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 8.0"
    }
    google-beta = {
      source  = "hashicorp/google-beta"
      version = "~> 8.0"
    }
    external = {
      source  = "hashicorp/external"
      version = "~> 2.3"
    }
  }
}

# Local variables for resource naming
locals {
  # Consistent naming conventions using project ID for global uniqueness
  dataset_name = var.project_name

  # Common resource labels (GCP labels only allow lowercase letters, numbers, hyphens, underscores)
  common_labels = {
    project     = var.project_name
    environment = var.environment
    managed_by  = "terraform"
    component   = "desirelines"
    repository  = "andy-esch-desirelines"
    team        = "platform"
  }
}

# ==============================================================================
# API Enablement
# ==============================================================================

# Enable required Google Cloud APIs
resource "google_project_service" "required_apis" {
  for_each = var.enable_apis ? toset([
    "bigquery.googleapis.com",
    "storage.googleapis.com",
    "pubsub.googleapis.com",
    "secretmanager.googleapis.com",
    "cloudfunctions.googleapis.com",
    "run.googleapis.com",
    "artifactregistry.googleapis.com",
    "cloudbuild.googleapis.com",
    "firestore.googleapis.com",
    "iamcredentials.googleapis.com",
    "cloudtrace.googleapis.com",
    "monitoring.googleapis.com",
    "telemetry.googleapis.com",
    "cloudscheduler.googleapis.com",
  ]) : []

  project = var.gcp_project_id
  service = each.value

  disable_dependent_services = false
  disable_on_destroy         = false
}

# ==============================================================================
# CORE DATA RESOURCES (Created in all deployment modes)
# ==============================================================================

# BigQuery Dataset
# Available in both "full" and "data-only" modes for storing activity data
resource "google_bigquery_dataset" "activities_dataset" {
  dataset_id    = local.dataset_name
  friendly_name = "Desirelines Activities Dataset (${title(var.environment)})"
  description   = "Dataset for storing Strava activity data - ${var.environment} environment"
  location      = var.bigquery_location

  labels = local.common_labels

  # Enable deletion protection for production
  delete_contents_on_destroy = var.environment != "prod"

  depends_on = [google_project_service.required_apis]
}

# ==============================================================================
# FIRESTORE DATABASE
# ==============================================================================

# Firestore database for user configuration data
# Stores user-specific frontend configs (goals, annotations, preferences)
resource "google_firestore_database" "user_configs" {
  project     = var.gcp_project_id
  name        = "${var.project_name}-user-configs"
  location_id = var.firestore_location
  type        = "FIRESTORE_NATIVE"

  # Enable Point-in-Time Recovery for data protection
  point_in_time_recovery_enablement = var.environment == "prod" ? "POINT_IN_TIME_RECOVERY_ENABLED" : "POINT_IN_TIME_RECOVERY_DISABLED"

  # Deletion protection for production
  deletion_policy = var.environment == "prod" ? "DELETE_PROTECTION_STATE_ENABLED" : "DELETE_PROTECTION_STATE_DISABLED"

  # Depends on API being enabled
  depends_on = [google_project_service.required_apis]
}

# ==============================================================================
# PUBSUB RESOURCES
# ==============================================================================

# PubSub Topic for activity events
resource "google_pubsub_topic" "activity_events" {
  name = "${var.project_name}_activity_events"

  labels = local.common_labels

  # Message retention for 7 days
  message_retention_duration = "604800s"

  depends_on = [google_project_service.required_apis]
}

# PubSub Topic for deauth events (user disconnects from Strava)
# Separate from activity_events so deauth events route to the deletion service
# instead of postgres_writer, which only handles activities.
resource "google_pubsub_topic" "deauth_events" {
  name = "${var.project_name}_deauth_events"

  labels = local.common_labels

  # Message retention for 7 days
  message_retention_duration = "604800s"

  depends_on = [google_project_service.required_apis]
}

# Dead-letter topics — ONE PER SUBSCRIPTION, not per topic and not shared.
#
# A dead-letter topic fans out to every subscription attached to it, so sharing
# one means each service's DLQ inspection subscription receives every other
# service's failures, and the per-service depth alerts in alerts.tf all fire on
# any one service's failure. That misattribution is worst exactly where it
# matters most: the deletion-service DLQ is the compliance-sensitive one.
#
# Per SUBSCRIPTION is the rule to extend, even though today it happens to look
# like per topic — each application topic currently has exactly one subscriber.
# The moment a topic gains a second consumer it needs its own DLQ too, because
# attribution follows the consumer that failed, not the topic it read from.
#
# Retention is long on purpose. Clearing a DLQ is how its CRITICAL alert is
# silenced, and the only record of WHY a message failed is the
# CloudPubSubDeadLetterSourceDeliveryErrorMessage attribute on the message
# itself, so short retention means silencing the alert destroys the diagnosis.
#
# Naming matches the activity-rows DLQ in bigquery_subscription.tf: the topic
# takes `-dlq-`, its inspection subscription `-dlq-monitoring-`, so the two are
# distinguishable in gcloud output and runbooks.
resource "google_pubsub_topic" "postgres_writer_dead_letter" {
  name = "${var.project_name}-postgres-writer-dlq-${var.environment}"

  labels = local.common_labels

  message_retention_duration = "1209600s" # 14 days

  depends_on = [google_project_service.required_apis]
}

resource "google_pubsub_topic" "deletion_service_dead_letter" {
  name = "${var.project_name}-deletion-service-dlq-${var.environment}"

  labels = local.common_labels

  message_retention_duration = "1209600s" # 14 days

  depends_on = [google_project_service.required_apis]
}

# Grant PubSub service account permission to publish to the dead letter topics
resource "google_pubsub_topic_iam_member" "dead_letter_publisher" {
  for_each = toset([
    google_pubsub_topic.postgres_writer_dead_letter.name,
    google_pubsub_topic.deletion_service_dead_letter.name,
  ])

  topic  = each.value
  role   = "roles/pubsub.publisher"
  member = "serviceAccount:service-${var.gcp_project_number}@gcp-sa-pubsub.iam.gserviceaccount.com"
}

# Grant PubSub service account permission to ack messages from source subscriptions
# Required for dead letter forwarding: without this, DLQ delivery silently fails
# and messages retry indefinitely instead of being forwarded after max_delivery_attempts
resource "google_pubsub_subscription_iam_member" "dlq_subscriber" {
  for_each = toset([
    google_pubsub_subscription.postgres_writer.name,
    google_pubsub_subscription.deletion_service.name,
  ])

  subscription = each.value
  role         = "roles/pubsub.subscriber"
  member       = "serviceAccount:service-${var.gcp_project_number}@gcp-sa-pubsub.iam.gserviceaccount.com"
}

# ==============================================================================
# Service Accounts (per-service for least privilege)
# ==============================================================================

resource "google_service_account" "dispatcher" {
  account_id   = "dispatcher"
  display_name = "Desirelines Dispatcher (${title(var.environment)})"
  description  = "Service account for dispatcher function in ${var.environment} environment"
}

resource "google_service_account" "api_gateway" {
  account_id   = "api-gateway"
  display_name = "Desirelines API Gateway (${title(var.environment)})"
  description  = "Service account for API gateway function in ${var.environment} environment"
}

resource "google_service_account" "postgres_writer" {
  account_id   = "postgres-writer"
  display_name = "Desirelines PostgreSQL Writer (${title(var.environment)})"
  description  = "Service account for PostgreSQL writer function in ${var.environment} environment"
}

resource "google_service_account" "deletion_service" {
  account_id   = "deletion-service"
  display_name = "Desirelines Deletion Service (${title(var.environment)})"
  description  = "Service account for user data deletion service in ${var.environment} environment"
}

resource "google_service_account" "backfill" {
  account_id   = "backfill"
  display_name = "Desirelines Backfill Job (${title(var.environment)})"
  description  = "Service account for backfill Cloud Run Job in ${var.environment} environment"
}

# Infisical Integration Service Account
# Required for Secret Manager Sync. Suffix is determined by Infisical Project ID.
resource "google_service_account" "infisical_sync" {
  account_id   = "infisical-sync-${var.infisical_project_id}"
  display_name = "Infisical Secret Sync (${title(var.environment)})"
  description  = "Service account for Infisical to sync secrets to GCP Secret Manager"
}

locals {
  # Shared IAM condition restricting Infisical version/value access solely to
  # INFISICAL_-prefixed secrets in this project number.
  infisical_secret_iam_condition = "(resource.type == \"secretmanager.googleapis.com/Secret\" || resource.type == \"secretmanager.googleapis.com/SecretVersion\") && resource.name.startsWith(\"projects/${var.gcp_project_number}/secrets/INFISICAL_\")"
}

# Least-privilege Infisical sync IAM:
# - Project-level viewer so Infisical can list secrets/locations in the dashboard
#   without granting secretmanager.secrets.setIamPolicy or blanket payload access.
# - Prefix-conditioned version manager and accessor scoped solely to INFISICAL_*
#   secrets so Infisical can diff and publish new versions; Terraform owns secret
#   container creation and IAM bindings.
# - Read-only Service Usage viewer to verify enabled APIs on GCP App Connection setup.
resource "google_project_iam_member" "infisical_secret_viewer" {
  project = var.gcp_project_id
  role    = "roles/secretmanager.viewer"
  member  = "serviceAccount:${google_service_account.infisical_sync.email}"
}

resource "google_project_iam_member" "infisical_secret_version_manager" {
  project = var.gcp_project_id
  role    = "roles/secretmanager.secretVersionManager"
  member  = "serviceAccount:${google_service_account.infisical_sync.email}"

  condition {
    title       = "infisical-managed-secret-versions"
    description = "Manage versions only on INFISICAL_-prefixed secrets in this project."
    expression  = local.infisical_secret_iam_condition
  }
}

resource "google_project_iam_member" "infisical_secret_accessor" {
  project = var.gcp_project_id
  role    = "roles/secretmanager.secretAccessor"
  member  = "serviceAccount:${google_service_account.infisical_sync.email}"

  condition {
    title       = "infisical-managed-secret-accessor"
    description = "Read values only on INFISICAL_-prefixed secrets in this project during sync diffing."
    expression  = local.infisical_secret_iam_condition
  }
}

resource "google_project_iam_member" "infisical_service_usage_viewer" {
  project = var.gcp_project_id
  role    = "roles/serviceusage.serviceUsageViewer"
  member  = "serviceAccount:${google_service_account.infisical_sync.email}"
}

# Allow Infisical Cloud US to impersonate the sync service account
resource "google_service_account_iam_member" "infisical_cloud_impersonation" {
  service_account_id = google_service_account.infisical_sync.name
  role               = "roles/iam.serviceAccountTokenCreator"
  member             = "serviceAccount:infisical-us@infisical-us.iam.gserviceaccount.com"
}

# ==============================================================================
# Service-Specific IAM Permissions
# ==============================================================================
# Per-service least-privilege IAM grants. Each service gets only the permissions
# it needs. PubSub subscriber permissions for Cloud Run services are handled
# automatically by Eventarc triggers (not managed here).

# Dispatcher publishes activity events to PubSub for downstream processing
# Flow: Strava webhook → Dispatcher → activity_events → Postgres Writer.
# Activity rows reach BigQuery separately, through the activity_rows topic and
# its CDC subscription; that topic's publisher grant is in bigquery_subscription.tf.
resource "google_pubsub_topic_iam_member" "dispatcher_publisher" {
  topic  = google_pubsub_topic.activity_events.name
  role   = "roles/pubsub.publisher"
  member = "serviceAccount:${google_service_account.dispatcher.email}"
}

# Dispatcher publishes deauth events to the deauth_events topic
resource "google_pubsub_topic_iam_member" "dispatcher_deauth_publisher" {
  topic  = google_pubsub_topic.deauth_events.name
  role   = "roles/pubsub.publisher"
  member = "serviceAccount:${google_service_account.dispatcher.email}"
}

# The gateway publishes account deletion requests to the same topic. A message alone
# deletes nothing: the deletion service checks the stored account first.
resource "google_pubsub_topic_iam_member" "api_gateway_account_deletion_publisher" {
  count  = var.enable_account_deletion ? 1 : 0
  topic  = google_pubsub_topic.deauth_events.name
  role   = "roles/pubsub.publisher"
  member = "serviceAccount:${google_service_account.api_gateway.email}"
}

# Developer OWNER access for BigQuery console (optional)
# Allows developer to run ad-hoc queries, inspect tables, and manage data
# through the BigQuery console UI without using service accounts
resource "google_bigquery_dataset_iam_member" "developer_owner" {
  count      = var.developer_email != null ? 1 : 0
  dataset_id = google_bigquery_dataset.activities_dataset.dataset_id
  role       = "roles/bigquery.dataOwner"
  member     = "user:${var.developer_email}"
}

# ==============================================================================
# Developer Service Account Impersonation
# ==============================================================================
# Allows developer to impersonate service accounts for local development/testing.
# This enables running Cloud Run services locally with production credentials,
# debugging permission issues, and testing IAM configurations without deploying.

resource "google_service_account_iam_member" "dispatcher_impersonation" {
  count              = var.developer_email != null ? 1 : 0
  service_account_id = google_service_account.dispatcher.name
  role               = "roles/iam.serviceAccountTokenCreator"
  member             = "user:${var.developer_email}"
}

resource "google_service_account_iam_member" "api_gateway_impersonation" {
  count              = var.developer_email != null ? 1 : 0
  service_account_id = google_service_account.api_gateway.name
  role               = "roles/iam.serviceAccountTokenCreator"
  member             = "user:${var.developer_email}"
}

resource "google_service_account_iam_member" "postgres_writer_impersonation" {
  count              = var.developer_email != null ? 1 : 0
  service_account_id = google_service_account.postgres_writer.name
  role               = "roles/iam.serviceAccountTokenCreator"
  member             = "user:${var.developer_email}"
}

resource "google_service_account_iam_member" "backfill_impersonation" {
  count              = var.developer_email != null ? 1 : 0
  service_account_id = google_service_account.backfill.name
  role               = "roles/iam.serviceAccountTokenCreator"
  member             = "user:${var.developer_email}"
}

# ==============================================================================
# Infisical-Managed Secrets (Strava API)
# ==============================================================================
# Secret containers for Infisical sync. Terraform creates the container and IAM
# bindings; Infisical manages the secret values.
# Naming convention: INFISICAL_ prefix indicates provenance.

resource "google_secret_manager_secret" "strava_client_id" {
  secret_id = "INFISICAL_STRAVA_CLIENT_ID"
  project   = var.gcp_project_id
  replication {
    auto {}
  }
  labels = { environment = var.environment, purpose = "strava-api", managed_by = "infisical" }
}

resource "google_secret_manager_secret" "strava_client_secret" {
  secret_id = "INFISICAL_STRAVA_CLIENT_SECRET"
  project   = var.gcp_project_id
  replication {
    auto {}
  }
  labels = { environment = var.environment, purpose = "strava-api", managed_by = "infisical" }
}

resource "google_secret_manager_secret" "strava_webhook_verify_token" {
  secret_id = "INFISICAL_STRAVA_WEBHOOK_VERIFY_TOKEN"
  project   = var.gcp_project_id
  replication {
    auto {}
  }
  labels = { environment = var.environment, purpose = "strava-webhook", managed_by = "infisical" }
}

resource "google_secret_manager_secret" "strava_webhook_subscription_id" {
  secret_id = "INFISICAL_STRAVA_WEBHOOK_SUBSCRIPTION_ID"
  project   = var.gcp_project_id
  replication {
    auto {}
  }
  labels = { environment = var.environment, purpose = "strava-webhook", managed_by = "infisical" }
}

resource "google_secret_manager_secret" "strava_webhook_callback_capability" {
  secret_id = "INFISICAL_STRAVA_WEBHOOK_CALLBACK_CAPABILITY"
  project   = var.gcp_project_id
  replication {
    auto {}
  }
  labels = { environment = var.environment, purpose = "strava-webhook-callback", managed_by = "infisical" }
}

# Auth state secret for CSRF protection in OAuth flow
resource "google_secret_manager_secret" "auth_state_secret" {
  secret_id = "INFISICAL_AUTH_STATE_SECRET"
  project   = var.gcp_project_id
  replication {
    auto {}
  }
  labels = { environment = var.environment, purpose = "oauth-csrf", managed_by = "infisical" }
}

# IAM Permissions for Atomic Secrets

# Dispatcher needs Webhook tokens
resource "google_secret_manager_secret_iam_member" "dispatcher_webhook_tokens" {
  for_each = toset([
    google_secret_manager_secret.strava_webhook_verify_token.secret_id,
    google_secret_manager_secret.strava_webhook_subscription_id.secret_id,
    google_secret_manager_secret.strava_webhook_callback_capability.secret_id
  ])
  project   = var.gcp_project_id
  secret_id = each.value
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.dispatcher.email}"
}

# Dispatcher needs API tokens (to fetch activity data)
resource "google_secret_manager_secret_iam_member" "dispatcher_api_tokens" {
  for_each = toset([
    google_secret_manager_secret.strava_client_id.secret_id,
    google_secret_manager_secret.strava_client_secret.secret_id,
  ])
  project   = var.gcp_project_id
  secret_id = each.value
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.dispatcher.email}"
}

# ==============================================================================
# Infisical-Managed Secrets (PostgreSQL Connections)
# ==============================================================================
# Secret containers for Infisical sync. Terraform creates the container and IAM
# bindings; Infisical manages the secret values.
# Naming convention: INFISICAL_ prefix indicates provenance.

# Admin connection (for manual database management)
resource "google_secret_manager_secret" "postgres_conn_admin" {
  secret_id = "INFISICAL_POSTGRES_CONN_ADMIN"
  project   = var.gcp_project_id

  replication {
    auto {}
  }

  labels = {
    environment = var.environment
    purpose     = "postgres-admin"
    managed_by  = "infisical"
  }
}

# Flyway connection (for schema migrations)
resource "google_secret_manager_secret" "postgres_conn_flyway" {
  secret_id = "INFISICAL_POSTGRES_CONN_FLYWAY"
  project   = var.gcp_project_id

  replication {
    auto {}
  }

  labels = {
    environment = var.environment
    purpose     = "postgres-flyway"
    managed_by  = "infisical"
  }
}

# API Gateway connection (read-only access)
resource "google_secret_manager_secret" "postgres_conn_apigateway" {
  secret_id = "INFISICAL_POSTGRES_CONN_APIGATEWAY"
  project   = var.gcp_project_id

  replication {
    auto {}
  }

  labels = {
    environment = var.environment
    purpose     = "postgres-apigateway"
    managed_by  = "infisical"
  }
}

# PostgreSQL Writer connection (read/write access)
resource "google_secret_manager_secret" "postgres_conn_writer" {
  secret_id = "INFISICAL_POSTGRES_CONN_WRITER"
  project   = var.gcp_project_id

  replication {
    auto {}
  }

  labels = {
    environment = var.environment
    purpose     = "postgres-writer"
    managed_by  = "infisical"
  }
}

# Backfill job connection (read/write access)
resource "google_secret_manager_secret" "postgres_conn_backfill" {
  secret_id = "INFISICAL_POSTGRES_CONN_BACKFILL"
  project   = var.gcp_project_id

  replication {
    auto {}
  }

  labels = {
    environment = var.environment
    purpose     = "postgres-backfill"
    managed_by  = "infisical"
  }
}

# Deletion service connection (read/write access)
resource "google_secret_manager_secret" "postgres_conn_deletion" {
  secret_id = "INFISICAL_POSTGRES_CONN_DELETION"
  project   = var.gcp_project_id

  replication {
    auto {}
  }

  labels = {
    environment = var.environment
    purpose     = "postgres-deletion"
    managed_by  = "infisical"
  }
}

# Reader connection (generic read-only, for future services)
resource "google_secret_manager_secret" "postgres_conn_reader" {
  secret_id = "INFISICAL_POSTGRES_CONN_READER"
  project   = var.gcp_project_id

  replication {
    auto {}
  }

  labels = {
    environment = var.environment
    purpose     = "postgres-reader"
    managed_by  = "infisical"
  }
}

# ==============================================================================
# PostgreSQL Secret IAM Permissions
# ==============================================================================
# Each service has its own secret with least-privilege database role

# API Gateway access to Strava OAuth secrets (for token exchange in /auth/callback)
resource "google_secret_manager_secret_iam_member" "api_gateway_strava_oauth_secrets" {
  for_each = toset([
    google_secret_manager_secret.strava_client_id.secret_id,
    google_secret_manager_secret.strava_client_secret.secret_id,
    google_secret_manager_secret.auth_state_secret.secret_id,
  ])
  project   = var.gcp_project_id
  secret_id = each.value
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.api_gateway.email}"
}

# API Gateway needs to create Firebase Custom Tokens (sign JWTs as itself).
# This requires the serviceAccountTokenCreator role on its own service account.
resource "google_service_account_iam_member" "api_gateway_token_creator" {
  service_account_id = google_service_account.api_gateway.name
  role               = "roles/iam.serviceAccountTokenCreator"
  member             = "serviceAccount:${google_service_account.api_gateway.email}"
}

# The admission check for email sign-in reads the caller's current login. This is
# the narrowest predefined role that can, and it can't change logins.
resource "google_project_iam_member" "api_gateway_firebase_auth_viewer" {
  project = var.gcp_project_id
  role    = "roles/firebaseauth.viewer"
  member  = "serviceAccount:${google_service_account.api_gateway.email}"
}

# API Gateway needs Firestore access to check the athlete allowlist and
# store OAuth tokens/profiles during the Strava auth callback.
# Server SDK authorization uses IAM and bypasses client Security Rules.
# This existing grant spans all databases; IAM conditions can narrow it.
resource "google_project_iam_member" "api_gateway_firestore" {
  project = var.gcp_project_id
  role    = "roles/datastore.user"
  member  = "serviceAccount:${google_service_account.api_gateway.email}"
}

# API Gateway needs monitoring.metricWriter for OTel metrics export
resource "google_project_iam_member" "api_gateway_monitoring" {
  project = var.gcp_project_id
  role    = "roles/monitoring.metricWriter"
  member  = "serviceAccount:${google_service_account.api_gateway.email}"
}

# Dispatcher needs monitoring.metricWriter for OTel metrics export
resource "google_project_iam_member" "dispatcher_monitoring" {
  project = var.gcp_project_id
  role    = "roles/monitoring.metricWriter"
  member  = "serviceAccount:${google_service_account.dispatcher.email}"
}

# Read-only lookup access for the writer; runtime ownership routing ships later.
resource "google_project_iam_member" "postgres_writer_registry" {
  project = var.gcp_project_id
  role    = "roles/datastore.viewer"
  member  = "serviceAccount:${google_service_account.postgres_writer.email}"

  condition {
    title       = "writer-user-config-registry"
    description = "Read only the configured user-config database."
    expression  = "resource.name == \"projects/${var.gcp_project_id}/databases/${google_firestore_database.user_configs.name}\""
  }
}

# PostgreSQL Writer needs monitoring.metricWriter for OTel metrics export
resource "google_project_iam_member" "postgres_writer_monitoring" {
  project = var.gcp_project_id
  role    = "roles/monitoring.metricWriter"
  member  = "serviceAccount:${google_service_account.postgres_writer.email}"
}

# Deletion Service needs monitoring.metricWriter for OTel metrics export
resource "google_project_iam_member" "deletion_service_monitoring" {
  project = var.gcp_project_id
  role    = "roles/monitoring.metricWriter"
  member  = "serviceAccount:${google_service_account.deletion_service.email}"
}

# API Gateway needs cloudtrace.agent for OTel trace export
resource "google_project_iam_member" "api_gateway_tracing" {
  project = var.gcp_project_id
  role    = "roles/cloudtrace.agent"
  member  = "serviceAccount:${google_service_account.api_gateway.email}"
}

# Dispatcher needs cloudtrace.agent for OTel trace export
resource "google_project_iam_member" "dispatcher_tracing" {
  project = var.gcp_project_id
  role    = "roles/cloudtrace.agent"
  member  = "serviceAccount:${google_service_account.dispatcher.email}"
}

# PostgreSQL Writer needs cloudtrace.agent for OTel trace export
resource "google_project_iam_member" "postgres_writer_tracing" {
  project = var.gcp_project_id
  role    = "roles/cloudtrace.agent"
  member  = "serviceAccount:${google_service_account.postgres_writer.email}"
}

# Deletion Service needs cloudtrace.agent for OTel trace export
resource "google_project_iam_member" "deletion_service_tracing" {
  project = var.gcp_project_id
  role    = "roles/cloudtrace.agent"
  member  = "serviceAccount:${google_service_account.deletion_service.email}"
}

# Dispatcher needs Firestore access to read/write Strava OAuth tokens
resource "google_project_iam_member" "dispatcher_firestore" {
  project = var.gcp_project_id
  role    = "roles/datastore.user"
  member  = "serviceAccount:${google_service_account.dispatcher.email}"
}

# API Gateway access to its read-only PostgreSQL connection string
resource "google_secret_manager_secret_iam_member" "api_gateway_postgres_access" {
  project   = var.gcp_project_id
  secret_id = google_secret_manager_secret.postgres_conn_apigateway.secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.api_gateway.email}"
}

# PostgreSQL Writer access to its read/write PostgreSQL connection string
resource "google_secret_manager_secret_iam_member" "postgres_writer_postgres_access" {
  project   = var.gcp_project_id
  secret_id = google_secret_manager_secret.postgres_conn_writer.secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.postgres_writer.email}"
}

# ==============================================================================
# Deletion Service IAM
# ==============================================================================
# Deletion service needs: Firestore (delete user docs), PostgreSQL (delete activities),
# BigQuery (subject-scoped deletes) and Firebase Auth (delete the account's login).

# Deletion service needs Firestore access to delete user documents
resource "google_project_iam_member" "deletion_service_firestore" {
  project = var.gcp_project_id
  role    = "roles/datastore.user"
  member  = "serviceAccount:${google_service_account.deletion_service.email}"
}

# Google has no predefined role that only deletes logins, and the deploy identity
# can't create custom roles.
resource "google_project_iam_member" "deletion_service_firebase_auth" {
  project = var.gcp_project_id
  role    = "roles/firebaseauth.admin"
  member  = "serviceAccount:${google_service_account.deletion_service.email}"
}

# Keep dataset access for environments that have yet to stage the table grants.
resource "google_bigquery_dataset_iam_member" "deletion_service_data_editor" {
  count = var.stage_deletion_service_bigquery_table_grants ? 0 : 1

  dataset_id = google_bigquery_dataset.activities_dataset.dataset_id
  role       = "roles/bigquery.dataEditor"
  member     = "serviceAccount:${google_service_account.deletion_service.email}"
}

moved {
  from = google_bigquery_dataset_iam_member.deletion_service_data_editor
  to   = google_bigquery_dataset_iam_member.deletion_service_data_editor[0]
}

# Scope subject deletes to the live analytics table.
resource "google_bigquery_table_iam_member" "deletion_service_data_editor" {
  for_each = var.stage_deletion_service_bigquery_table_grants ? {
    activities_live = google_bigquery_table.activities_live.table_id
  } : {}

  dataset_id = google_bigquery_dataset.activities_dataset.dataset_id
  table_id   = each.value
  role       = "roles/bigquery.dataEditor"
  member     = "serviceAccount:${google_service_account.deletion_service.email}"
}

# Deletion service needs BigQuery jobUser to run DML queries
resource "google_project_iam_member" "deletion_service_bigquery_job_user" {
  project = var.gcp_project_id
  role    = "roles/bigquery.jobUser"
  member  = "serviceAccount:${google_service_account.deletion_service.email}"
}

# Deletion service access to its own PostgreSQL connection string
resource "google_secret_manager_secret_iam_member" "deletion_service_postgres_login_access" {
  project   = var.gcp_project_id
  secret_id = google_secret_manager_secret.postgres_conn_deletion.secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.deletion_service.email}"
}

# Developer impersonation for deletion service
resource "google_service_account_iam_member" "deletion_service_impersonation" {
  count              = var.developer_email != null ? 1 : 0
  service_account_id = google_service_account.deletion_service.name
  role               = "roles/iam.serviceAccountTokenCreator"
  member             = "user:${var.developer_email}"
}

# ==============================================================================
# Backfill Job IAM
# ==============================================================================
# Backfill needs Firestore for ownership lookups and OAuth token rotation,
# plus its own PostgreSQL login and Strava API secrets.

# Backfill reads credentials and conditionally persists refreshed tokens.
resource "google_project_iam_member" "backfill_firestore" {
  project = var.gcp_project_id
  role    = "roles/datastore.user"
  member  = "serviceAccount:${google_service_account.backfill.email}"
}

# Backfill access to its own PostgreSQL connection string
resource "google_secret_manager_secret_iam_member" "backfill_postgres_login_access" {
  project   = var.gcp_project_id
  secret_id = google_secret_manager_secret.postgres_conn_backfill.secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.backfill.email}"
}

# Backfill access to Strava API secrets (client_id, client_secret)
resource "google_secret_manager_secret_iam_member" "backfill_strava_api_secrets" {
  for_each = toset([
    google_secret_manager_secret.strava_client_id.secret_id,
    google_secret_manager_secret.strava_client_secret.secret_id,
  ])
  project   = var.gcp_project_id
  secret_id = each.value
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.backfill.email}"
}

# Grant developer access to admin PostgreSQL secret for local development
resource "google_secret_manager_secret_iam_member" "postgres_developer_access" {
  count     = var.developer_email != null ? 1 : 0
  project   = var.gcp_project_id
  secret_id = google_secret_manager_secret.postgres_conn_admin.secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "user:${var.developer_email}"
}

# ==============================================================================
# Artifact Registry
# ==============================================================================
# Container images are managed in the shared desirelines-artifacts project.
# See terraform/environments/artifacts/ for that configuration.
# The image URL is passed in via the external_artifact_registry variable.
