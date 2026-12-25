locals {
  stage_guarded_analytics = var.environment == "dev" || var.enable_guarded_analytics_staging
  guarded_dev_fixtures    = var.environment == "dev" && var.developer_email != null
  guarded_row_retention   = "604800s" # 7 days
  guarded_state_columns = {
    activities_guarded_connections = {
      provider   = "STRING"
      subject    = "INTEGER"
      uid        = "STRING"
      generation = "STRING"
      active     = "BOOLEAN"
      revision   = "INTEGER"
      closed_at  = "TIMESTAMP"
    }
    activities_guarded_order = {
      id      = "INTEGER"
      subject = "INTEGER"
      seq     = "STRING"
    }
  }
}

resource "google_bigquery_table" "activities_guarded" {
  count = local.stage_guarded_analytics ? 1 : 0

  dataset_id          = google_bigquery_dataset.activities_dataset.dataset_id
  table_id            = "activities_guarded"
  description         = "${title(var.environment)} destination for the connection-guarded analytics writer."
  deletion_protection = var.environment == "prod"

  labels     = local.common_labels
  schema     = jsonencode(jsondecode(file("${path.module}/../../../schemas/bigquery/activities_live.json")).schema)
  clustering = ["id"]

  table_constraints {
    primary_key {
      columns = ["id"]
    }
  }
}

resource "google_bigquery_table" "guarded_state" {
  for_each = local.stage_guarded_analytics ? local.guarded_state_columns : {}

  dataset_id          = google_bigquery_dataset.activities_dataset.dataset_id
  table_id            = each.key
  deletion_protection = var.environment == "prod"
  labels              = local.common_labels
  schema = jsonencode([
    for name, type in each.value : {
      name = name
      type = type
      # Only a closed connection has a closing time.
      mode = name == "closed_at" ? "NULLABLE" : "REQUIRED"
    }
  ])
}

resource "google_pubsub_topic" "activity_rows_guarded" {
  count = local.stage_guarded_analytics ? 1 : 0

  name                       = "${var.project_name}-activity-rows-guarded-${var.environment}"
  labels                     = local.common_labels
  message_retention_duration = local.guarded_row_retention

  schema_settings {
    schema   = google_pubsub_schema.activity_rows.id
    encoding = "BINARY"
  }
}

resource "google_pubsub_subscription" "activity_rows_guarded" {
  count = local.stage_guarded_analytics ? 1 : 0

  name                       = "${var.project_name}-activity-rows-guarded-writer-${var.environment}"
  topic                      = google_pubsub_topic.activity_rows_guarded[0].name
  labels                     = local.common_labels
  message_retention_duration = local.guarded_row_retention

  # Match the job timeout, so rows a run holds aren't redelivered to that run.
  ack_deadline_seconds = 600

  # Each hourly run delivers a held row once, so this allows about ten hours to
  # repair a connection before the row moves to the dead-letter topic.
  dead_letter_policy {
    dead_letter_topic     = google_pubsub_topic.activity_rows_guarded_dead_letter[0].id
    max_delivery_attempts = 10
  }

  # Keep the staged queue available during idle periods.
  expiration_policy {
    ttl = ""
  }
}

# Separate from the native dead-letter topic: a replay must return these rows to
# the guarded topic.
resource "google_pubsub_topic" "activity_rows_guarded_dead_letter" {
  count = local.stage_guarded_analytics ? 1 : 0

  name                       = "${var.project_name}-activity-rows-guarded-dlq-${var.environment}"
  labels                     = local.common_labels
  message_retention_duration = "1209600s" # 14 days
}

resource "google_pubsub_subscription" "activity_rows_guarded_dlq_monitoring" {
  count = local.stage_guarded_analytics ? 1 : 0

  name                       = "${var.project_name}-activity-rows-guarded-dlq-monitoring-${var.environment}"
  topic                      = google_pubsub_topic.activity_rows_guarded_dead_letter[0].name
  labels                     = local.common_labels
  message_retention_duration = "1209600s" # 14 days
  ack_deadline_seconds       = 600

  expiration_policy {
    ttl = ""
  }
}

# Pub/Sub's own service agent forwards dead letters: it publishes to the
# dead-letter topic and acknowledges on the source subscription.
resource "google_pubsub_topic_iam_member" "activity_rows_guarded_dlq_publisher" {
  count = local.stage_guarded_analytics ? 1 : 0

  topic  = google_pubsub_topic.activity_rows_guarded_dead_letter[0].name
  role   = "roles/pubsub.publisher"
  member = "serviceAccount:service-${var.gcp_project_number}@gcp-sa-pubsub.iam.gserviceaccount.com"
}

resource "google_pubsub_subscription_iam_member" "activity_rows_guarded_dlq_subscriber" {
  count = local.stage_guarded_analytics ? 1 : 0

  subscription = google_pubsub_subscription.activity_rows_guarded[0].name
  role         = "roles/pubsub.subscriber"
  member       = "serviceAccount:service-${var.gcp_project_number}@gcp-sa-pubsub.iam.gserviceaccount.com"
}

# Stage the topic grant with the queue so IAM can propagate before a route change.
resource "google_pubsub_topic_iam_member" "dispatcher_guarded_activity_rows_publisher" {
  count = local.stage_guarded_analytics ? 1 : 0

  topic  = google_pubsub_topic.activity_rows_guarded[0].name
  role   = "roles/pubsub.publisher"
  member = "serviceAccount:${google_service_account.dispatcher.email}"
}

resource "google_service_account" "guarded_analytics_writer" {
  count = local.stage_guarded_analytics ? 1 : 0

  account_id   = "guarded-analytics-writer"
  display_name = "Guarded analytics ${var.environment} writer"
}

resource "google_project_iam_member" "guarded_analytics_jobs" {
  count = local.stage_guarded_analytics ? 1 : 0

  project = var.gcp_project_id
  role    = "roles/bigquery.jobUser"
  member  = "serviceAccount:${google_service_account.guarded_analytics_writer[0].email}"
}

resource "google_bigquery_table_iam_member" "guarded_analytics_rows" {
  for_each = local.stage_guarded_analytics ? merge(
    { activities_guarded = google_bigquery_table.activities_guarded[0].table_id },
    { for name, table in google_bigquery_table.guarded_state : name => table.table_id },
  ) : {}

  dataset_id = google_bigquery_dataset.activities_dataset.dataset_id
  table_id   = each.value
  role       = "roles/bigquery.dataEditor"
  member     = "serviceAccount:${google_service_account.guarded_analytics_writer[0].email}"
}

resource "google_pubsub_subscription_iam_member" "guarded_analytics_subscriber" {
  count = local.stage_guarded_analytics ? 1 : 0

  subscription = google_pubsub_subscription.activity_rows_guarded[0].name
  role         = "roles/pubsub.subscriber"
  member       = "serviceAccount:${google_service_account.guarded_analytics_writer[0].email}"
}

resource "google_cloud_run_v2_job" "guarded_analytics" {
  count = var.environment == "dev" || var.enable_guarded_analytics_prod_job ? 1 : 0

  name                = "${var.project_name}-guarded-analytics"
  location            = var.gcp_region
  deletion_protection = false
  labels              = local.common_labels

  template {
    task_count = 1

    template {
      service_account = google_service_account.guarded_analytics_writer[0].email
      max_retries     = 0
      timeout         = "600s"

      containers {
        image   = local.image_ref.stravapipe
        command = ["python"]
        # Keep the dev invocation compatible with images predating the environment flag.
        args = concat(
          ["-m", "stravapipe.cloudrun.guarded_analytics_job"],
          var.environment == "prod" ? ["--environment", "prod"] : []
        )

        resources {
          limits = {
            cpu    = "1"
            memory = "512Mi"
          }
        }
      }
    }
  }
}

# ---- Hourly schedule (off unless guarded_analytics_schedule is set) ----------
resource "google_service_account" "guarded_analytics_scheduler" {
  count = var.guarded_analytics_schedule == null ? 0 : 1

  account_id   = "guarded-analytics-scheduler"
  display_name = "Cloud Scheduler invoker for the guarded analytics job"
}

resource "google_cloud_run_v2_job_iam_member" "guarded_analytics_scheduler" {
  count = var.guarded_analytics_schedule == null ? 0 : 1

  name     = google_cloud_run_v2_job.guarded_analytics[0].name
  location = google_cloud_run_v2_job.guarded_analytics[0].location
  role     = "roles/run.invoker"
  member   = "serviceAccount:${google_service_account.guarded_analytics_scheduler[0].email}"
}

resource "google_cloud_scheduler_job" "guarded_analytics" {
  count = var.guarded_analytics_schedule == null ? 0 : 1

  name        = "${var.project_name}-guarded-analytics"
  description = "Run the guarded analytics writer"
  schedule    = var.guarded_analytics_schedule
  time_zone   = "UTC"
  region      = var.gcp_region

  http_target {
    http_method = "POST"
    uri         = "https://run.googleapis.com/v2/projects/${var.gcp_project_id}/locations/${var.gcp_region}/jobs/${google_cloud_run_v2_job.guarded_analytics[0].name}:run"

    oauth_token {
      service_account_email = google_service_account.guarded_analytics_scheduler[0].email
    }
  }

  depends_on = [google_project_service.required_apis]
}

resource "google_service_account_iam_member" "guarded_analytics_impersonation" {
  count = local.guarded_dev_fixtures ? 1 : 0

  service_account_id = google_service_account.guarded_analytics_writer[0].name
  role               = "roles/iam.serviceAccountTokenCreator"
  member             = "user:${var.developer_email}"
}

resource "google_pubsub_topic_iam_member" "guarded_analytics_fixture_publisher" {
  count = local.guarded_dev_fixtures ? 1 : 0

  topic  = google_pubsub_topic.activity_rows_guarded[0].name
  role   = "roles/pubsub.publisher"
  member = "user:${var.developer_email}"
}
