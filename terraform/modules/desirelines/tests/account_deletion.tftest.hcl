# The gateway can publish account deletion requests only when enabled, and never to the
# Strava deauthorization topic.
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

  assert {
    condition     = google_pubsub_subscription.account_deletion.topic == "desirelines-account-deletion-dev"
    error_message = "The queue must exist while the endpoint is off, so that turning it off drops nothing."
  }
}

run "enabled" {
  command = apply

  variables {
    enable_account_deletion = true
  }

  assert {
    condition = (
      google_pubsub_topic_iam_member.api_gateway_account_deletion_publisher[0].topic == google_pubsub_topic.account_deletion.name &&
      google_pubsub_topic_iam_member.api_gateway_account_deletion_publisher[0].topic != google_pubsub_topic.deauth_events.name &&
      google_pubsub_topic_iam_member.api_gateway_account_deletion_publisher[0].role == "roles/pubsub.publisher" &&
      google_pubsub_topic_iam_member.api_gateway_account_deletion_publisher[0].member == "serviceAccount:api-gateway@desirelines-test.iam.gserviceaccount.com"
    )
    error_message = "The gateway must publish only to the account deletion topic. The deauthorization topic can delete any connected account."
  }

  assert {
    condition = one([
      for env in google_cloud_run_v2_service.api_gateway.template[0].containers[0].env : env.value if env.name == "ACCOUNT_DELETION_TOPIC"
    ]) == google_pubsub_topic.account_deletion.name
    error_message = "The gateway must publish to the topic it has access to."
  }

  assert {
    condition = (
      google_pubsub_subscription.account_deletion.topic == google_pubsub_topic.account_deletion.name &&
      strcontains(google_pubsub_subscription.account_deletion.push_config[0].push_endpoint, "/account-deletion?") &&
      !strcontains(google_pubsub_subscription.deletion_service.push_config[0].push_endpoint, "/account-deletion")
    )
    error_message = "Each topic must reach only its own route. The root route trusts ownership in the message."
  }
}
