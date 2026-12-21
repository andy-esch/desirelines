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
    for name, type in each.value : { name = name, type = type, mode = "REQUIRED" }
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
  ack_deadline_seconds       = 120
  message_retention_duration = local.guarded_row_retention

  # Keep the staged queue available during idle periods.
  expiration_policy {
    ttl = ""
  }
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
      timeout         = "180s"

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
