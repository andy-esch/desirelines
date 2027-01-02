# Cloud Run Services (Go services deployed as Docker images)
# These replace the previous Cloud Functions v2 deployments for dispatcher and apigateway

# Image base URL from shared artifacts project
locals {
  image_base_url = var.external_artifact_registry

  # A changed revision label rolls fresh instances without deleting the service.
  # Keep this opt-in token separate from image identity and service-wide labels.
  backend_revision_labels = var.backend_redeploy_token == "" ? null : {
    "desirelines-redeploy" = var.backend_redeploy_token
  }

  # Image reference per service, by immutable digest.
  #
  # A digest reference is byte-identical across commits that did not change the image, so
  # Terraform sees no diff and creates no Cloud Run revision — which is the whole point.
  # A tag reference carries the git SHA, so it changes on every commit and rolls a new
  # revision for every service whether or not that service changed.
  #
  # `image_digests` is committed per environment rather than passed only at apply time.
  # That matters beyond provenance: a digest supplied solely by the deploy pipeline makes
  # this expression render differently depending on who runs it, so drift detection, a
  # local plan, and a promotion PR all report every service as changed — the same image,
  # spelled two ways.
  #
  # The tag form is a bootstrap fallback, for the first apply in an environment whose
  # tfvars has no digests yet. Steady state should always take the digest branch.
  #
  # Defined once and reused by all six container blocks below; previously each one
  # interpolated the tag inline, so a change had to be made in six places.
  image_ref = {
    for name in local.cloud_run_images :
    name => (
      lookup(var.image_digests, name, "") != ""
      ? "${local.image_base_url}/${name}@${var.image_digests[name]}"
      : "${local.image_base_url}/${name}:${var.deployment_version}"
    )
  }

  # Secrets for API Gateway OAuth flow
  api_gateway_oauth_secrets = {
    "INFISICAL_STRAVA_CLIENT_ID"     = google_secret_manager_secret.strava_client_id.secret_id
    "INFISICAL_STRAVA_CLIENT_SECRET" = google_secret_manager_secret.strava_client_secret.secret_id
    "INFISICAL_AUTH_STATE_SECRET"    = google_secret_manager_secret.auth_state_secret.secret_id
  }

  api_gateway_secrets = merge(
    local.api_gateway_oauth_secrets,
    var.sign_in_email == null ? {} : { "INFISICAL_SMTP_PASSWORD" = google_secret_manager_secret.smtp_password.secret_id },
  )

  # Secret definitions for dynamic blocks
  # Keys use INFISICAL_ prefix to match Infisical-managed secret names
  strava_webhook_secrets = {
    "INFISICAL_STRAVA_WEBHOOK_VERIFY_TOKEN"    = google_secret_manager_secret.strava_webhook_verify_token.secret_id
    "INFISICAL_STRAVA_WEBHOOK_SUBSCRIPTION_ID" = google_secret_manager_secret.strava_webhook_subscription_id.secret_id
    # Mounted unconditionally: the capability route is the only webhook route,
    # and the dispatcher fails startup when it cannot read this value.
    "INFISICAL_STRAVA_WEBHOOK_CALLBACK_CAPABILITY" = google_secret_manager_secret.strava_webhook_callback_capability.secret_id
  }

  strava_api_secrets = {
    "INFISICAL_STRAVA_CLIENT_ID"     = google_secret_manager_secret.strava_client_id.secret_id
    "INFISICAL_STRAVA_CLIENT_SECRET" = google_secret_manager_secret.strava_client_secret.secret_id
  }

  # Combined secrets for dispatcher service
  dispatcher_secrets = merge(local.strava_webhook_secrets, local.strava_api_secrets)
}

# ==============================================================================
# Dispatcher - Cloud Run Service
# ==============================================================================

resource "google_cloud_run_v2_service" "dispatcher" {
  name     = "${var.project_name}-dispatcher"
  location = var.gcp_region
  ingress  = "INGRESS_TRAFFIC_ALL" # Required for Strava webhooks

  deletion_protection = true

  labels = local.common_labels

  template {
    labels          = local.backend_revision_labels
    service_account = google_service_account.dispatcher.email

    scaling {
      max_instance_count = 1
      min_instance_count = 0
    }

    # Serialize webhook processing. Two independent reasons depend on this:
    #   1. avoids token-refresh races (the original reason), and
    #   2. makes the in-process allowlist/token caches' read-through-then-Put
    #      pattern race-free (see adapters/cache/token_store.go DefaultTokenCacheTTL).
    #
    # Both reasons are now handled in-process, so this is a tuning knob rather
    # than a correctness constraint:
    #   1. the Strava client collapses refreshes for the same captured UID/subject
    #      pair (adapters/strava/client.go refreshAndPersist), and
    #   2. the caches fill via ttlcache.PutIfUnchanged, which refuses a
    #      read-through Put that raced an Invalidate.
    #
    # max_instance_request_concurrency can therefore be raised on its own.
    #
    # max_instance_count is NOT equivalent: both guards are per-process state.
    # Two instances have two singleflight groups and two caches, so raising the
    # instance count reopens the refresh-token replay window against Strava.
    # That would need cross-instance coordination, which does not exist. Keep
    # this at 1 unless someone builds it.
    max_instance_request_concurrency = 1

    containers {
      image = local.image_ref.dispatcher

      resources {
        limits = {
          cpu    = "0.25" # 1/4 vCPU - minimal for cost savings
          memory = "128Mi"
        }
        cpu_idle          = true  # Scale to zero when idle
        startup_cpu_boost = false # Disable CPU boost for cost savings
      }

      env {
        name  = "GCP_PROJECT_ID"
        value = var.gcp_project_id
      }

      env {
        name  = "GCP_PUBSUB_TOPIC"
        value = google_pubsub_topic.activity_events.name
      }

      env {
        name  = "GCP_PUBSUB_DEAUTH_TOPIC"
        value = google_pubsub_topic.deauth_events.name
      }

      env {
        name  = "ENVIRONMENT"
        value = var.environment
      }

      env {
        name  = "LOG_LEVEL"
        value = var.app_config.log_level
      }

      env {
        name  = "FIRESTORE_DATABASE"
        value = google_firestore_database.user_configs.name
      }

      # Firestore-lookup cache kill switches. Default "5m"; set to "0" to disable a
      # cache in place during a suspected-staleness incident (GitOps apply, no code
      # change). See packages/dispatcher/config/config.go.
      env {
        name  = "ALLOWLIST_CACHE_TTL"
        value = var.app_config.dispatcher_allowlist_cache_ttl
      }

      env {
        name  = "TOKEN_CACHE_TTL"
        value = var.app_config.dispatcher_token_cache_ttl
      }

      # Best-effort analytics publish alongside the primary activity event.
      # The incident kill switch is independent of the selected topic.
      env {
        name  = "ACTIVITY_ROW_PUBLISH_ENABLED"
        value = tostring(var.app_config.dispatcher_activity_row_publish_enabled)
      }

      env {
        name  = "GCP_PUBSUB_ACTIVITY_ROWS_TOPIC"
        value = var.route_activity_rows_to_guarded ? one(google_pubsub_topic.activity_rows_guarded[*].name) : google_pubsub_topic.activity_rows.name
      }

      env {
        name  = "ACTIVITY_ROW_ENCODING"
        value = var.app_config.dispatcher_activity_row_encoding
      }

      # Cloud Run serves no traffic until this probe passes, so the poll period
      # is a floor on cold-start latency — and Strava retries any webhook not
      # answered within 2s. The app binds its port in ~290ms, so a 1s period
      # catches it on the second poll.
      #
      # period_seconds and failure_threshold multiply into the total startup
      # budget (~10s here). Change them together: shrinking the period alone
      # starts killing containers whose image pull runs long.
      startup_probe {
        http_get {
          path = "/health"
        }
        initial_delay_seconds = 0
        period_seconds        = 1
        failure_threshold     = 10
      }

      # Mount Strava Webhook secrets as atomic volumes
      dynamic "volume_mounts" {
        for_each = local.dispatcher_secrets
        content {
          name       = lower(replace(volume_mounts.key, "_", "-"))
          mount_path = "/etc/secrets/${volume_mounts.key}"
        }
      }
    }

    dynamic "volumes" {
      for_each = local.dispatcher_secrets
      content {
        name = lower(replace(volumes.key, "_", "-"))
        secret {
          secret       = volumes.value
          default_mode = 292 # 0444
          items {
            # Unlike the routinely refreshed secrets, the callback capability
            # must rotate only with a deliberate subscription recreation.
            version = volumes.key == "INFISICAL_STRAVA_WEBHOOK_CALLBACK_CAPABILITY" ? var.dispatcher_webhook_callback_capability_secret_version : "latest"
            path    = "value"
            mode    = 292
          }
        }
      }
    }

    timeout = "60s"
  }

  traffic {
    type    = "TRAFFIC_TARGET_ALLOCATION_TYPE_LATEST"
    percent = 100
  }

  depends_on = [
    google_secret_manager_secret_iam_member.dispatcher_webhook_tokens,
    google_secret_manager_secret_iam_member.dispatcher_api_tokens,
    google_project_iam_member.dispatcher_firestore,
    google_pubsub_subscription.activity_rows_guarded,
    google_pubsub_topic_iam_member.dispatcher_guarded_activity_rows_publisher
  ]
}

# Allow unauthenticated access to dispatcher (required for Strava webhooks)
resource "google_cloud_run_v2_service_iam_member" "dispatcher_public_access" {
  project  = var.gcp_project_id
  location = var.gcp_region
  name     = google_cloud_run_v2_service.dispatcher.name
  role     = "roles/run.invoker"
  member   = "allUsers"
}

# ==============================================================================
# API Gateway - Cloud Run Service
# ==============================================================================

resource "google_cloud_run_v2_service" "api_gateway" {
  name     = "${var.project_name}-api-gateway"
  location = var.gcp_region
  ingress  = "INGRESS_TRAFFIC_ALL" # Required: Firebase Hosting rewrites are external traffic — ingress lockdown requires GCLB

  deletion_protection = true

  labels = local.common_labels

  template {
    labels          = local.backend_revision_labels
    service_account = google_service_account.api_gateway.email

    scaling {
      max_instance_count = 1
      min_instance_count = 0
    }

    containers {
      image = local.image_ref.apigateway

      resources {
        limits = {
          cpu    = "0.25" # 1/4 vCPU - minimal for cost savings
          memory = "128Mi"
        }
        cpu_idle          = true
        startup_cpu_boost = false # Disable CPU boost for cost savings
      }

      env {
        name  = "GCP_PROJECT_ID"
        value = var.gcp_project_id
      }

      env {
        name  = "ENVIRONMENT"
        value = var.environment
      }

      env {
        name  = "ALLOWED_ORIGINS"
        value = var.api_gateway_allowed_origins
      }

      env {
        name  = "FRONTEND_URL"
        value = var.app_config.frontend_url
      }

      env {
        name  = "AUTH_CALLBACK_URL"
        value = var.app_config.auth_callback_url
      }

      env {
        name  = "FIRESTORE_DATABASE"
        value = google_firestore_database.user_configs.name
      }

      # Positive-only authorization cache for the per-request allowlist check.
      # Keep this short: it coalesces map-tile bursts while bounding how long a
      # removed athlete can continue using an already-issued Firebase ID token.
      env {
        name  = "API_ALLOWLIST_CACHE_TTL"
        value = var.app_config.api_allowlist_cache_ttl
      }

      # Without a topic the gateway doesn't serve the account deletion endpoint.
      dynamic "env" {
        for_each = var.enable_account_deletion ? [google_pubsub_topic.account_deletion.name] : []
        content {
          name  = "ACCOUNT_DELETION_TOPIC"
          value = env.value
        }
      }

      # Without a sender the gateway doesn't serve the sign-in link endpoint.
      dynamic "env" {
        for_each = var.sign_in_email == null ? {} : {
          SIGN_IN_EMAIL_FROM = var.sign_in_email.from
          SMTP_ADDRESS       = var.sign_in_email.smtp_address
          SMTP_USERNAME      = var.sign_in_email.smtp_username
        }
        content {
          name  = env.key
          value = env.value
        }
      }

      # /api/ready performs a real Postgres probe. The service must remain
      # public for Firebase Hosting, so the application validates a Google-signed
      # Cloud Scheduler OIDC token and pins its audience and immutable SA subject.
      env {
        name  = "READINESS_AUDIENCE"
        value = local.apigateway_readiness_uri
      }

      env {
        name  = "READINESS_CALLER_SUBJECT"
        value = google_service_account.scheduler.unique_id
      }

      # Optional tenant-read canary for /api/ready: detects silently empty
      # activity or route reads under active PostgreSQL RLS (the silent-200
      # failure mode). Omitted when empty to avoid empty-string env drift;
      # nonsensitive() exposes only presence while keeping the UID redacted.
      dynamic "env" {
        for_each = nonsensitive(var.readiness_canary_user_id != "") ? [1] : []
        content {
          name  = "READINESS_CANARY_USER_ID"
          value = var.readiness_canary_user_id
        }
      }

      # Startup probe hits /api/health (process-alive only, no DB ping). A deep
      # probe against /api/ready would wake Neon's compute on every cold start
      # for the full 5-min idle window — burns the free-tier CU-hour budget.
      # The hourly Cloud Scheduler /api/ready probe is the canary that catches
      # a broken DB connection.
      startup_probe {
        http_get {
          path = "/api/health"
        }
        initial_delay_seconds = 0
        period_seconds        = 3
        failure_threshold     = 3
      }

      # Mount PostgreSQL secrets as volume (read-only apigateway role)
      volume_mounts {
        name       = "infisical-postgres-conn-apigateway"
        mount_path = "/etc/secrets/INFISICAL_POSTGRES_CONN_APIGATEWAY"
      }

      # Mount the OAuth secrets and the mail key as atomic volumes
      dynamic "volume_mounts" {
        for_each = local.api_gateway_secrets
        content {
          name       = lower(replace(volume_mounts.key, "_", "-"))
          mount_path = "/etc/secrets/${volume_mounts.key}"
        }
      }
    }

    volumes {
      name = "infisical-postgres-conn-apigateway"
      secret {
        secret       = google_secret_manager_secret.postgres_conn_apigateway.secret_id
        default_mode = 292 # 0444 in octal (read-only)
        items {
          version = "latest"
          path    = "value"
          mode    = 292 # 0444
        }
      }
    }

    dynamic "volumes" {
      for_each = local.api_gateway_secrets
      content {
        name = lower(replace(volumes.key, "_", "-"))
        secret {
          secret       = volumes.value
          default_mode = 292 # 0444
          items {
            version = "latest"
            path    = "value"
            mode    = 292
          }
        }
      }
    }

    timeout = "60s"
  }

  traffic {
    type    = "TRAFFIC_TARGET_ALLOCATION_TYPE_LATEST"
    percent = 100
  }

  depends_on = [
    google_secret_manager_secret_iam_member.api_gateway_postgres_access,
    google_secret_manager_secret_iam_member.api_gateway_strava_oauth_secrets,
    google_service_account_iam_member.api_gateway_token_creator,
    google_project_iam_member.api_gateway_firestore,
    # A request that can't be published leaves an account without access and with its data.
    google_pubsub_topic_iam_member.api_gateway_account_deletion_publisher,
    # A missing key stops the gateway from starting.
    google_secret_manager_secret_iam_member.api_gateway_smtp_password,
    google_project_iam_member.api_gateway_sign_in_links
  ]
}

# Allow unauthenticated access to API Gateway (required for web app access)
resource "google_cloud_run_v2_service_iam_member" "api_gateway_public_access" {
  project  = var.gcp_project_id
  location = var.gcp_region
  name     = google_cloud_run_v2_service.api_gateway.name
  role     = "roles/run.invoker"
  member   = "allUsers"
}

# ==============================================================================
# PostgreSQL Writer - Cloud Run Service (Python/FastAPI)
# ==============================================================================
# Replaces the Cloud Functions v2 deployment for postgres_writer
# Uses FastAPI + Uvicorn for better performance and CloudEvent support

resource "google_cloud_run_v2_service" "postgres_writer" {
  name     = "${var.project_name}-postgres-writer"
  location = var.gcp_region
  ingress  = "INGRESS_TRAFFIC_INTERNAL_ONLY" # Only Eventarc can call this

  deletion_protection = true

  labels = local.common_labels

  template {
    labels          = local.backend_revision_labels
    service_account = google_service_account.postgres_writer.email

    # Request concurrency stays at Cloud Run's default of 80. With one instance,
    # that is at most 80 database clients at once. Neon's pooled endpoint queues
    # transactions past its pool instead of refusing them, and a direct endpoint
    # is capped at 5 connections by the client-side pool (PoolConfig in the
    # stravapipe Postgres adapter). Raising max_instance_count multiplies both
    # numbers, so revisit concurrency before doing that.
    scaling {
      max_instance_count = 1
      min_instance_count = 0
    }

    containers {
      image = local.image_ref.stravapipe

      command = ["uvicorn"]
      args    = ["stravapipe.cloudrun.postgres_writer_app:app", "--host", "0.0.0.0", "--port", "8080"]

      resources {
        limits = {
          cpu    = "1"
          memory = "256Mi"
        }
        cpu_idle          = true
        startup_cpu_boost = true
      }

      env {
        name  = "GCP_PROJECT_ID"
        value = var.gcp_project_id
      }

      env {
        name  = "FIRESTORE_DATABASE"
        value = google_firestore_database.user_configs.name
      }

      env {
        name  = "LOG_LEVEL"
        value = var.app_config.log_level
      }

      env {
        name  = "ENABLE_CLOUD_LOGGING"
        value = "true"
      }

      env {
        name  = "ENABLE_OTEL_METRICS"
        value = "true"
      }

      env {
        name  = "ENABLE_OTEL_TRACING"
        value = "true"
      }

      # Python/Uvicorn cold start is import-heavy (uvicorn -> app ->
      # sqlalchemy + otel instrumentation + google-cloud + grpc) and the
      # port isn't bound until that finishes — /health (process-alive only)
      # can't answer before then. lifespan does NOT open a DB connection
      # (engine construction is lazy; see create_session_factory), so the
      # delay is import + OTel init, not Neon. Observed time-to-listen
      # varies widely on cold starts (~12s typical, occasionally >55s), so
      # the budget must absorb the tail or Cloud Run kills the instance and
      # the hourly /ready probe 503s. Budget ~= initial_delay +
      # failure_threshold x period = 10 + 24x5 = 130s. timeout_seconds is
      # set explicitly: the default is 1s, which a slow cold /health can
      # exceed, wasting an attempt.
      startup_probe {
        http_get {
          path = "/health"
        }
        initial_delay_seconds = 10
        period_seconds        = 5
        failure_threshold     = 24
        timeout_seconds       = 3
      }

      # Mount PostgreSQL secrets as volume (read/write writer role)
      volume_mounts {
        name       = "infisical-postgres-conn-writer"
        mount_path = "/etc/secrets/INFISICAL_POSTGRES_CONN_WRITER"
      }
    }

    volumes {
      name = "infisical-postgres-conn-writer"
      secret {
        secret       = google_secret_manager_secret.postgres_conn_writer.secret_id
        default_mode = 292 # 0444 in octal (read-only)
        items {
          version = "latest"
          path    = "value"
          mode    = 292 # 0444
        }
      }
    }

    timeout = "60s"
  }

  traffic {
    type    = "TRAFFIC_TARGET_ALLOCATION_TYPE_LATEST"
    percent = 100
  }

  depends_on = [
    google_secret_manager_secret_iam_member.postgres_writer_postgres_access,
  ]
}

# ==============================================================================
# Backfill - Cloud Run Job (Python batch job)
# ==============================================================================
# Runs to completion (not a web server). Triggered manually via:
#   gcloud run jobs execute desirelines-backfill --set-env-vars ATHLETE_ID=...

resource "google_cloud_run_v2_job" "backfill" {
  name     = "${var.project_name}-backfill"
  location = var.gcp_region

  deletion_protection = false # Batch job, safe to recreate

  labels = local.common_labels

  template {
    template {
      service_account = google_service_account.backfill.email

      max_retries = 0 # Batch job — don't retry on failure

      timeout = "3600s" # 1 hour max for large backfills

      containers {
        image = local.image_ref.stravapipe

        command = ["python"]
        args    = ["-m", "stravapipe.cloudrun.backfill_job"]

        resources {
          limits = {
            cpu    = "1"
            memory = "512Mi"
          }
        }

        env {
          name  = "GCP_PROJECT_ID"
          value = var.gcp_project_id
        }

        env {
          name  = "FIRESTORE_DATABASE"
          value = google_firestore_database.user_configs.name
        }

        env {
          name  = "LOG_LEVEL"
          value = var.app_config.log_level
        }

        # ATHLETE_ID and BACKFILL_YEARS are set at execution time via:
        #   gcloud run jobs execute ... --set-env-vars ATHLETE_ID=12345,BACKFILL_YEARS=2024,2025

        # Mount this workload's own PostgreSQL secret. The stravapipe image reads
        # every workload's connection string from the writer secret's path.
        volume_mounts {
          name       = "infisical-postgres-conn-writer"
          mount_path = "/etc/secrets/INFISICAL_POSTGRES_CONN_WRITER"
        }

        # Mount Strava API secrets
        dynamic "volume_mounts" {
          for_each = local.strava_api_secrets
          content {
            name       = lower(replace(volume_mounts.key, "_", "-"))
            mount_path = "/etc/secrets/${volume_mounts.key}"
          }
        }
      }

      volumes {
        name = "infisical-postgres-conn-writer"
        secret {
          secret       = google_secret_manager_secret.postgres_conn_backfill.secret_id
          default_mode = 292 # 0444
          items {
            version = "latest"
            path    = "value"
            mode    = 292
          }
        }
      }

      dynamic "volumes" {
        for_each = local.strava_api_secrets
        content {
          name = lower(replace(volumes.key, "_", "-"))
          secret {
            secret       = volumes.value
            default_mode = 292 # 0444
            items {
              version = "latest"
              path    = "value"
              mode    = 292
            }
          }
        }
      }
    }
  }

  depends_on = [
    google_secret_manager_secret_iam_member.backfill_postgres_login_access,
    google_secret_manager_secret_iam_member.backfill_strava_api_secrets,
    google_project_iam_member.backfill_firestore,
  ]
}

# ==============================================================================
# Deletion Service - Cloud Run Service (Python/FastAPI)
# ==============================================================================
# Receives deauth events from deauth_events Pub/Sub topic and deletes all user
# data from PostgreSQL, BigQuery, Firebase Auth and Firestore.

resource "google_cloud_run_v2_service" "deletion_service" {
  name     = "${var.project_name}-deletion-service"
  location = var.gcp_region
  ingress  = "INGRESS_TRAFFIC_INTERNAL_ONLY" # Only Pub/Sub push can call this

  deletion_protection = false

  labels = local.common_labels

  template {
    service_account = google_service_account.deletion_service.email

    # Default request concurrency is safe only while this stays at one instance;
    # see the scaling note on postgres_writer.
    scaling {
      max_instance_count = 1
      min_instance_count = 0
    }

    containers {
      image = local.image_ref.stravapipe

      command = ["uvicorn"]
      args    = ["stravapipe.cloudrun.deletion_service_app:app", "--host", "0.0.0.0", "--port", "8080"]

      resources {
        limits = {
          cpu    = "1"
          memory = "256Mi"
        }
        cpu_idle          = true
        startup_cpu_boost = true
      }

      env {
        name  = "GCP_PROJECT_ID"
        value = var.gcp_project_id
      }

      env {
        name  = "GCP_BIGQUERY_DATASET"
        value = google_bigquery_dataset.activities_dataset.dataset_id
      }

      env {
        name  = "FIRESTORE_DATABASE"
        value = google_firestore_database.user_configs.name
      }

      env {
        name  = "LOG_LEVEL"
        value = var.app_config.log_level
      }

      # Until people can sign in without Strava, disconnecting deletes the account.
      # Account deletion requests always delete the login, whatever this is set to.
      env {
        name  = "ENABLE_LEGACY_LOGIN_DELETION"
        value = "true"
      }

      # Match postgres-writer: without this, setup_logging falls back
      # to unstructured basicConfig, so this service's deletion audit trail loses
      # severity mapping and queryable jsonPayload fields in Cloud Logging.
      env {
        name  = "ENABLE_CLOUD_LOGGING"
        value = "true"
      }

      env {
        name  = "ENABLE_OTEL_METRICS"
        value = "true"
      }

      env {
        name  = "ENABLE_OTEL_TRACING"
        value = "true"
      }

      # Cold-start budget matches the other Python services: import-heavy
      # boot (~12s typical, occasionally >55s) must finish before /health
      # binds, so widen the budget to ~130s (10 + 24x5) and set
      # timeout_seconds explicitly (default 1s is too tight for a cold
      # /health). See the postgres_writer startup_probe for the full rationale.
      startup_probe {
        http_get {
          path = "/health"
        }
        initial_delay_seconds = 10
        period_seconds        = 5
        failure_threshold     = 24
        timeout_seconds       = 3
      }

      # Mount this workload's own PostgreSQL secret. The stravapipe image reads
      # every workload's connection string from the writer secret's path.
      volume_mounts {
        name       = "infisical-postgres-conn-writer"
        mount_path = "/etc/secrets/INFISICAL_POSTGRES_CONN_WRITER"
      }
    }

    volumes {
      name = "infisical-postgres-conn-writer"
      secret {
        secret       = google_secret_manager_secret.postgres_conn_deletion.secret_id
        default_mode = 292 # 0444 in octal (read-only)
        items {
          version = "latest"
          path    = "value"
          mode    = 292 # 0444
        }
      }
    }

    # Cleanup runs its stores in sequence. BigQuery's purge can wait well over a
    # minute, so a shorter limit would drop a request that is still working.
    timeout = "300s"
  }

  traffic {
    type    = "TRAFFIC_TARGET_ALLOCATION_TYPE_LATEST"
    percent = 100
  }

  depends_on = [
    google_secret_manager_secret_iam_member.deletion_service_postgres_login_access,
    google_project_iam_member.deletion_service_firestore,
    google_project_iam_member.deletion_service_firebase_auth,
  ]
}

# ==============================================================================
# IAM Bindings for Pub/Sub Push → Cloud Run Invocation
# ==============================================================================
# Push subscriptions use OIDC tokens signed by service accounts to authenticate.
# These service accounts need permission to invoke their respective Cloud Run services.
# These are internal-only services, so we grant run.invoker to the specific
# service accounts (not allUsers).

# Allow Deletion Service's service account to invoke the Cloud Run service
# (used by Pub/Sub push subscription OIDC authentication)
resource "google_cloud_run_v2_service_iam_member" "deletion_service_invoker" {
  project  = var.gcp_project_id
  location = var.gcp_region
  name     = google_cloud_run_v2_service.deletion_service.name
  role     = "roles/run.invoker"
  member   = "serviceAccount:${google_service_account.deletion_service.email}"
}

# These are Pub/Sub push invokers, not Eventarc; the old name predates the
# move off Eventarc triggers. Keep this moved block until every environment's
# state has applied it — without it the rename plans as destroy + recreate.
moved {
  from = google_cloud_run_v2_service_iam_member.postgres_writer_eventarc_invoker
  to   = google_cloud_run_v2_service_iam_member.postgres_writer_invoker
}

# Allow PostgreSQL Writer's service account to invoke the Cloud Run service
# (used by Pub/Sub push subscription OIDC authentication)
resource "google_cloud_run_v2_service_iam_member" "postgres_writer_invoker" {
  project  = var.gcp_project_id
  location = var.gcp_region
  name     = google_cloud_run_v2_service.postgres_writer.name
  role     = "roles/run.invoker"
  member   = "serviceAccount:${google_service_account.postgres_writer.email}"
}
