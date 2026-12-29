# The gateway gets the deletion topic and permission to publish to it together, or
# neither.
mock_provider "google" {
  mock_resource "google_service_account" {
    defaults = {
      name  = "projects/desirelines-test/serviceAccounts/mock-account@desirelines-test.iam.gserviceaccount.com"
      email = "mock-account@desirelines-test.iam.gserviceaccount.com"
    }
  }
}
mock_provider "google-beta" {}
mock_provider "external" {
  mock_data "external" {
    defaults = {
      result = { exists = "true" }
    }
  }
}

override_resource {
  target = google_service_account.dispatcher
  values = {
    name  = "projects/desirelines-test/serviceAccounts/dispatcher@desirelines-test.iam.gserviceaccount.com"
    email = "dispatcher@desirelines-test.iam.gserviceaccount.com"
  }
}
override_resource {
  target = google_service_account.api_gateway
  values = {
    name  = "projects/desirelines-test/serviceAccounts/api-gateway@desirelines-test.iam.gserviceaccount.com"
    email = "api-gateway@desirelines-test.iam.gserviceaccount.com"
  }
}
override_resource {
  target = google_service_account.postgres_writer
  values = {
    name  = "projects/desirelines-test/serviceAccounts/postgres-writer@desirelines-test.iam.gserviceaccount.com"
    email = "postgres-writer@desirelines-test.iam.gserviceaccount.com"
  }
}
override_resource {
  target = google_service_account.deletion_service
  values = {
    name  = "projects/desirelines-test/serviceAccounts/deletion-service@desirelines-test.iam.gserviceaccount.com"
    email = "deletion-service@desirelines-test.iam.gserviceaccount.com"
  }
}
override_resource {
  target = google_service_account.backfill
  values = {
    name  = "projects/desirelines-test/serviceAccounts/backfill@desirelines-test.iam.gserviceaccount.com"
    email = "backfill@desirelines-test.iam.gserviceaccount.com"
  }
}
override_resource {
  target = google_service_account.scheduler
  values = {
    name  = "projects/desirelines-test/serviceAccounts/scheduler@desirelines-test.iam.gserviceaccount.com"
    email = "scheduler@desirelines-test.iam.gserviceaccount.com"
  }
}
override_resource {
  target = google_service_account.infisical_sync
  values = {
    name  = "projects/desirelines-test/serviceAccounts/infisical-sync-test-project@desirelines-test.iam.gserviceaccount.com"
    email = "infisical-sync-test-project@desirelines-test.iam.gserviceaccount.com"
  }
}

variables {
  environment                                           = "dev"
  gcp_project_id                                        = "desirelines-dev-test"
  gcp_project_number                                    = "123456789012"
  deployment_version                                    = "0123456789abcdef0123456789abcdef01234567"
  external_artifact_registry                            = "us-central1-docker.pkg.dev/desirelines-test/services"
  infisical_project_id                                  = "test-project"
  dispatcher_webhook_callback_capability_secret_version = "1"
  image_digests = {
    dispatcher = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
    apigateway = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
    stravapipe = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
  }
}

run "off_by_default" {
  command = plan

  assert {
    condition = (
      length(google_pubsub_topic_iam_member.api_gateway_account_deletion_publisher) == 0 &&
      !contains(google_cloud_run_v2_service.api_gateway.template[0].containers[0].env[*].name, "ACCOUNT_DELETION_TOPIC")
    )
    error_message = "Account deletion must stay off, with no publish access, until it is enabled."
  }
}

run "enabled" {
  command = apply

  variables {
    enable_account_deletion = true
  }

  assert {
    condition = (
      google_pubsub_topic_iam_member.api_gateway_account_deletion_publisher[0].topic == google_pubsub_topic.deauth_events.name &&
      google_pubsub_topic_iam_member.api_gateway_account_deletion_publisher[0].role == "roles/pubsub.publisher" &&
      google_pubsub_topic_iam_member.api_gateway_account_deletion_publisher[0].member == "serviceAccount:api-gateway@desirelines-test.iam.gserviceaccount.com"
    )
    error_message = "The gateway must be able to publish to the deauthorization topic, and only that."
  }

  assert {
    condition = one([
      for env in google_cloud_run_v2_service.api_gateway.template[0].containers[0].env : env.value if env.name == "ACCOUNT_DELETION_TOPIC"
    ]) == google_pubsub_topic.deauth_events.name
    error_message = "The gateway must publish to the topic the deletion service consumes."
  }
}
