# ==============================================================================
# Account deletion requests: API gateway -> deletion service
# ==============================================================================
# These have their own topic because the gateway faces the internet. The deletion
# service trusts the Strava ownership in a deauth_events message, so publish access to
# that topic is enough to delete any connected account. A message here only names an
# account, and the service deletes nothing unless Firestore already marks it.
#
# The queue exists even when enable_account_deletion is off. Turning the endpoint off
# must not drop requests from people whose access has already ended.

resource "google_pubsub_topic" "account_deletion" {
  name = "${var.project_name}-account-deletion-${var.environment}"

  labels = local.common_labels

  message_retention_duration = "604800s" # 7 days

  depends_on = [google_project_service.required_apis]
}

resource "google_pubsub_topic" "account_deletion_dead_letter" {
  name = "${var.project_name}-account-deletion-dlq-${var.environment}"

  labels = local.common_labels

  message_retention_duration = "1209600s" # 14 days

  depends_on = [google_project_service.required_apis]
}

resource "google_pubsub_topic_iam_member" "api_gateway_account_deletion_publisher" {
  count  = var.enable_account_deletion ? 1 : 0
  topic  = google_pubsub_topic.account_deletion.name
  role   = "roles/pubsub.publisher"
  member = "serviceAccount:${google_service_account.api_gateway.email}"
}

resource "google_pubsub_subscription" "account_deletion" {
  name  = "${var.project_name}-account-deletion-${var.environment}"
  topic = google_pubsub_topic.account_deletion.name

  push_config {
    push_endpoint = "${google_cloud_run_v2_service.deletion_service.uri}/account-deletion?__GCP_CloudEventsMode=CUSTOM_PUBSUB_${google_pubsub_topic.account_deletion.id}"

    oidc_token {
      service_account_email = google_service_account.deletion_service.email
      audience              = google_cloud_run_v2_service.deletion_service.uri
    }

    attributes = {
      x-goog-version = "v1"
    }
  }

  dead_letter_policy {
    dead_letter_topic     = google_pubsub_topic.account_deletion_dead_letter.id
    max_delivery_attempts = 5
  }

  retry_policy {
    minimum_backoff = "10s"
    maximum_backoff = "600s"
  }

  # Same service and limits as the deletion_service subscription.
  ack_deadline_seconds       = 600
  message_retention_duration = "604800s"

  labels = merge(local.common_labels, {
    service = "deletion-service"
    type    = "push-subscription"
  })

  # Never expire: months can pass without a request.
  expiration_policy {
    ttl = ""
  }

  depends_on = [
    google_cloud_run_v2_service.deletion_service,
    # Must exist before delivery starts, or a failing message can't be dead-lettered.
    google_pubsub_topic_iam_member.dead_letter_publisher,
    google_project_service.required_apis
  ]
}

resource "google_pubsub_subscription" "account_deletion_dlq_monitoring" {
  name  = "${var.project_name}-account-deletion-dlq-monitoring-${var.environment}"
  topic = google_pubsub_topic.account_deletion_dead_letter.name

  message_retention_duration = "1209600s" # 14 days
  ack_deadline_seconds       = 600

  labels = merge(local.common_labels, {
    purpose = "dead-letter-queue"
    service = "deletion-service"
    type    = "dlq-monitoring"
  })

  expiration_policy {
    ttl = ""
  }

  depends_on = [google_project_service.required_apis]
}

# The gateway logs jsonPayload.account_deletion="incomplete" when it may have ended
# someone's access without queueing the cleanup. Nothing retries that by itself.
# No labels: alert emails outlive the logs, so keep user IDs out of them.
resource "google_logging_metric" "account_deletion_incomplete" {
  name        = "${var.project_name}_${var.environment}_account_deletion_incomplete"
  description = "Account deletion requests that may have ended access without queueing the cleanup."

  filter = <<-EOT
    resource.type="cloud_run_revision"
    resource.labels.service_name="${google_cloud_run_v2_service.api_gateway.name}"
    jsonPayload.account_deletion="incomplete"
  EOT

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

resource "google_monitoring_alert_policy" "account_deletion_incomplete" {
  display_name = "🚨 Account deletion: cleanup was not queued"
  combiner     = "OR"

  documentation {
    content = <<-EOT
      **Runbook**: docs/runbooks/dlq-deletion-service.md#recover-an-account-deletion

      Someone asked to delete their account and the gateway couldn't finish the request.
      They may have lost access while their data and login remain. Nothing retries this.
      Follow the runbook to find the account and queue the cleanup.
    EOT
  }

  conditions {
    display_name = "At least one unfinished request"

    condition_threshold {
      filter          = "metric.type=\"logging.googleapis.com/user/${google_logging_metric.account_deletion_incomplete.name}\" AND resource.type=\"cloud_run_revision\""
      duration        = "0s"
      comparison      = "COMPARISON_GT"
      threshold_value = 0

      aggregations {
        alignment_period     = "300s"
        per_series_aligner   = "ALIGN_SUM"
        cross_series_reducer = "REDUCE_SUM"
      }

      trigger {
        count = 1
      }
    }
  }

  notification_channels = local.notification_channels

  alert_strategy {
    auto_close = "1800s"
  }
}

resource "google_monitoring_alert_policy" "dlq_account_deletion" {
  display_name = "🚨 DLQ: Account Deletion Has Messages"
  combiner     = "OR"

  documentation {
    content = <<-EOT
      **Runbook**: docs/runbooks/dlq-deletion-service.md#recover-an-account-deletion

      Deleting an account failed on every attempt. The person has lost access, but some
      of their data or their login may remain.
    EOT
  }

  conditions {
    display_name = "Account deletion DLQ has messages"

    condition_threshold {
      filter          = "resource.type=\"pubsub_subscription\" AND resource.labels.subscription_id=\"${google_pubsub_subscription.account_deletion_dlq_monitoring.name}\" AND metric.type=\"pubsub.googleapis.com/subscription/num_undelivered_messages\""
      duration        = "60s"
      comparison      = "COMPARISON_GT"
      threshold_value = 0

      aggregations {
        alignment_period   = "60s"
        per_series_aligner = "ALIGN_MEAN"
      }
    }
  }

  notification_channels = local.notification_channels

  alert_strategy {
    auto_close = "1800s"
    dynamic "notification_channel_strategy" {
      for_each = length(local.notification_channels) > 0 ? [1] : []
      content {
        notification_channel_names = local.notification_channels
        renotify_interval          = local.critical_renotify_interval
      }
    }
  }
}
