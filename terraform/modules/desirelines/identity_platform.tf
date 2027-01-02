# ==============================================================================
# Email sign-in bot check
# ==============================================================================
# Identity Platform creates a reCAPTCHA key and scores requests as its own service
# account, so that account must exist and hold this role before the check is turned on.
#
# The google provider can't set the mode. scripts/ops/email_bot_check.py does that, and
# nothing here turns the check on. The one-time Identity Platform upgrade is manual: see
# docs/guides/bootstrap.md.

resource "google_project_service_identity" "identity_platform" {
  provider = google-beta

  project = var.gcp_project_id
  service = "identitytoolkit.googleapis.com"

  depends_on = [google_project_service.required_apis]
}

resource "google_project_iam_member" "identity_platform_agent" {
  project = var.gcp_project_id
  role    = "roles/identitytoolkit.serviceAgent"
  member  = "serviceAccount:service-${var.gcp_project_number}@gcp-sa-identitytoolkit.iam.gserviceaccount.com"

  # The account must exist before it can be granted a role.
  depends_on = [google_project_service_identity.identity_platform]
}

# ==============================================================================
# New sign-ups
# ==============================================================================
# While email sign-in is on, anyone with the public web key can create a login. It
# reaches no data, but nobody new should appear unless someone was invited.
#
# Import this resource before its first apply: creating it fails on a project that
# already has Identity Platform. Don't set sign_in here. The email switches are managed
# in the Firebase console and the bot check by scripts/ops/email_bot_check.py.
# Turning protect_sign_ups off stops managing both settings but doesn't reset them.
resource "google_identity_platform_config" "sign_ups" {
  count   = var.protect_sign_ups ? 1 : 0
  project = var.gcp_project_id

  client {
    permissions {
      disabled_user_signup = !var.allow_new_sign_ups
    }
  }

  monitoring {
    request_logging {
      enabled = true
    }
  }
}

# Entries are in jsonPayload, although Google's guide says protoPayload. They hold email
# addresses, so the metrics have no labels: alert emails outlive the logs.
locals {
  sign_in_log = <<-EOT
    logName="projects/${var.gcp_project_id}/logs/identitytoolkit.googleapis.com%2Frequests"
    resource.type="identitytoolkit_project"
  EOT
}

resource "google_logging_metric" "login_created" {
  count       = var.protect_sign_ups ? 1 : 0
  name        = "${var.project_name}_${var.environment}_login_created"
  description = "Logins created by someone signing in or signing up. Logins that an administrator creates aren't counted."

  # A password sign-up doesn't say isNewUser, so any that succeeds counts.
  filter = <<-EOT
    ${local.sign_in_log}
    (jsonPayload.response.isNewUser=true OR (jsonPayload.methodName:"AuthenticationService.SignUp" AND severity<ERROR))
  EOT

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

resource "google_logging_metric" "sign_in_refused" {
  count       = var.protect_sign_ups ? 1 : 0
  name        = "${var.project_name}_${var.environment}_sign_in_refused"
  description = "Email sign-ins, sign-ups and link requests that Google refused, for any reason."

  filter = <<-EOT
    ${local.sign_in_log}
    jsonPayload.methodName=~"\.(SignUp|SignInWithEmailLink|GetOobCode)$"
    severity>=ERROR
  EOT

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

resource "google_monitoring_alert_policy" "login_created" {
  count        = var.protect_sign_ups ? 1 : 0
  display_name = "👤 New login created"
  combiner     = "OR"

  documentation {
    content = <<-EOT
      **Runbook**: docs/runbooks/unexpected-sign-ups.md

      Someone created a login. It reaches no data without an invitation, but it is
      unexpected unless you just let someone in. Follow the runbook to check it.
      Don't copy the address into chat.
    EOT
  }

  conditions {
    display_name = "At least one new login"

    condition_threshold {
      filter          = "metric.type=\"logging.googleapis.com/user/${google_logging_metric.login_created[0].name}\" AND resource.type=\"identitytoolkit_project\""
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
    # The shortest allowed. Another login while this is open sends nothing new.
    auto_close = "1800s"
  }
}

resource "google_monitoring_alert_policy" "sign_in_refused_surge" {
  count        = var.protect_sign_ups ? 1 : 0
  display_name = "Sign-in attempts refused repeatedly"
  combiner     = "OR"

  documentation {
    content = <<-EOT
      **Runbook**: docs/runbooks/unexpected-sign-ups.md#many-refused-attempts

      Google refused 10 or more email sign-ins, sign-ups or link requests in 10 minutes.
      They were blocked. Check whether it's a bot or a real person who can't get in.
    EOT
  }

  conditions {
    display_name = "10 or more refused in 10 minutes"

    condition_threshold {
      filter          = "metric.type=\"logging.googleapis.com/user/${google_logging_metric.sign_in_refused[0].name}\" AND resource.type=\"identitytoolkit_project\""
      duration        = "0s"
      comparison      = "COMPARISON_GT"
      threshold_value = 9

      aggregations {
        alignment_period     = "600s"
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
    auto_close = "3600s"
  }
}
