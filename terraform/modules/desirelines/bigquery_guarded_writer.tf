locals {
  # Stage the new writer's destination and queue in dev before routing traffic.
  guarded_analytics_enabled = var.environment == "dev"
  guarded_row_retention     = "604800s" # 7 days
}

resource "google_bigquery_table" "activities_guarded" {
  count = local.guarded_analytics_enabled ? 1 : 0

  dataset_id          = google_bigquery_dataset.activities_dataset.dataset_id
  table_id            = "activities_guarded"
  friendly_name       = "Strava Activities (guarded)"
  description         = "Dev destination for the connection-guarded analytics writer."
  deletion_protection = false

  labels     = local.common_labels
  schema     = jsonencode(jsondecode(file("${path.module}/../../../schemas/bigquery/activities_live.json")).schema)
  clustering = ["id"]

  table_constraints {
    primary_key {
      columns = ["id"]
    }
  }
}

resource "google_pubsub_topic" "activity_rows_guarded" {
  count = local.guarded_analytics_enabled ? 1 : 0

  name                       = "${var.project_name}-activity-rows-guarded-${var.environment}"
  labels                     = local.common_labels
  message_retention_duration = local.guarded_row_retention

  schema_settings {
    schema   = google_pubsub_schema.activity_rows.id
    encoding = "BINARY"
  }
}

resource "google_pubsub_subscription" "activity_rows_guarded" {
  count = local.guarded_analytics_enabled ? 1 : 0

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
