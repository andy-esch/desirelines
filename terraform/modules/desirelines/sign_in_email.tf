# ==============================================================================
# Sign-in email
# ==============================================================================
# The gateway makes each link and sends it through a mail provider. See
# docs/architecture/authentication.md#sign-in-email.

# The narrowest role that can make a sign-in link. It can also make password-reset and
# address-change links, so it can take over any login. bootstrap-custom-roles.sh creates
# it: deploys can grant a custom role but can't make one.
resource "google_project_iam_member" "api_gateway_sign_in_links" {
  count   = var.sign_in_email == null ? 0 : 1
  project = var.gcp_project_id
  role    = "projects/${var.gcp_project_id}/roles/signInLinkSender"
  member  = "serviceAccount:${google_service_account.api_gateway.email}"
}

resource "google_secret_manager_secret_iam_member" "api_gateway_smtp_password" {
  count     = var.sign_in_email == null ? 0 : 1
  project   = var.gcp_project_id
  secret_id = google_secret_manager_secret.smtp_password.secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.api_gateway.email}"
}

# The day's counts hold hashed addresses. This deletes them if no email follows. It's on
# even without sign_in_email, so that turning the email off leaves nothing behind.
resource "google_firestore_field" "sign_in_emails_expiry" {
  project    = var.gcp_project_id
  database   = google_firestore_database.user_configs.name
  collection = "sign_in_emails"
  field      = "expires_at"

  ttl_config {}
}

resource "google_logging_metric" "sign_in_email_failed" {
  count       = var.sign_in_email == null ? 0 : 1
  name        = "${var.project_name}_${var.environment}_sign_in_email_failed"
  description = "Sign-in emails that the gateway should have sent but couldn't."

  filter = <<-EOT
    resource.type="cloud_run_revision"
    resource.labels.service_name="${google_cloud_run_v2_service.api_gateway.name}"
    jsonPayload.sign_in_email="failed"
  EOT

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

resource "google_monitoring_alert_policy" "sign_in_email_failed" {
  count        = var.sign_in_email == null ? 0 : 1
  display_name = "⚠️ Sign-in email not sent"
  combiner     = "OR"

  documentation {
    content = <<-EOT
      **Runbook**: docs/runbooks/sign-in-email-failing.md

      **HIGH**: Someone who has access, or an open invitation, asked for a sign-in link and
      didn't get it. They can't sign in by email until this is fixed.
    EOT
  }

  conditions {
    display_name = "At least one failed email"

    condition_threshold {
      filter          = "metric.type=\"logging.googleapis.com/user/${google_logging_metric.sign_in_email_failed[0].name}\" AND resource.type=\"cloud_run_revision\""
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
