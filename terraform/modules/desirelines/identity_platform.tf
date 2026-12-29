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
