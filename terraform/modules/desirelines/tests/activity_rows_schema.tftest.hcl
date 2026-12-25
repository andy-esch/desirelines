# Schema, table and subscription contracts for analytics ingestion.
# Native CDC verification: docs/runbooks/activity-row-schema-changes.md#verify-delivery-and-rollback
mock_provider "google" {}
mock_provider "google-beta" {}
mock_provider "external" {
  mock_data "external" {
    defaults = {
      result = { exists = "true" }
    }
  }
}

override_resource {
  target          = google_service_account.dispatcher
  override_during = plan
  values = {
    email = "dispatcher@desirelines-test.iam.gserviceaccount.com"
    name  = "projects/desirelines-test/serviceAccounts/dispatcher@desirelines-test.iam.gserviceaccount.com"
  }
}

variables {
  environment                                           = "dev"
  gcp_project_id                                        = "desirelines-test"
  gcp_project_number                                    = "123456789012"
  deployment_version                                    = "0123456789abcdef0123456789abcdef01234567"
  external_artifact_registry                            = "us-central1-docker.pkg.dev/desirelines-test/services"
  infisical_project_id                                  = "test-project"
  developer_email                                       = "fixture-operator@example.com"
  dispatcher_webhook_callback_capability_secret_version = "1"
  app_config = {
    log_level                        = "INFO"
    dispatcher_activity_row_encoding = "proto"
  }
  image_digests = {
    dispatcher = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
    apigateway = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
    stravapipe = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
  }
}

run "dev_preserves_deployed_schema" {
  command = plan

  override_resource {
    target          = google_pubsub_schema.activity_rows
    override_during = plan
    values = {
      id = "projects/desirelines-test/schemas/activity-rows"
    }
  }

  override_resource {
    target          = google_service_account.guarded_analytics_writer[0]
    override_during = plan
    values = {
      email = "guarded-analytics-writer@desirelines-test.iam.gserviceaccount.com"
      name  = "projects/desirelines-test/serviceAccounts/guarded-analytics-writer@desirelines-test.iam.gserviceaccount.com"
    }
  }

  assert {
    condition = (
      google_pubsub_schema.activity_rows.name == "desirelines-activity-rows-dev-693d93a6" &&
      google_pubsub_schema.activity_rows.type == "PROTOCOL_BUFFER" &&
      google_pubsub_schema.activity_rows.definition == file("../../../schemas/proto/desirelines/bigquery/cdc/v1/bq_activity_rows.proto") &&
      google_pubsub_schema.activity_rows.deletion_policy == "PREVENT"
    )
    error_message = "Adoption must preserve the deployed schema name and definition while protecting its stored lifecycle."
  }

  assert {
    condition = (
      google_bigquery_table.activities_live.dataset_id == "desirelines" &&
      google_bigquery_table.activities_live.table_id == "activities_live" &&
      google_bigquery_table.activities_live.schema == jsonencode(jsondecode(file("../../../schemas/bigquery/activities_live.json")).schema) &&
      google_bigquery_table.activities_live.clustering == tolist(["id"]) &&
      google_bigquery_table.activities_live.table_constraints[0].primary_key[0].columns == tolist(["id"]) &&
      !google_bigquery_table.activities_live.deletion_protection
    )
    error_message = "Dev must preserve the existing table address, source schema, CDC key and clustering without changing its stored deletion policy."
  }

  assert {
    condition = (
      google_pubsub_subscription.activities_live_writer.topic == google_pubsub_topic.activity_rows.name &&
      google_pubsub_topic_iam_member.dispatcher_activity_rows_publisher.topic == google_pubsub_topic.activity_rows.name &&
      length(google_pubsub_topic_iam_member.dispatcher_guarded_activity_rows_publisher) == 1 &&
      one([
        for env in google_cloud_run_v2_service.dispatcher.template[0].containers[0].env : env.value
        if env.name == "GCP_PUBSUB_ACTIVITY_ROWS_TOPIC"
      ]) == google_pubsub_topic.activity_rows.name &&
      google_pubsub_topic.activity_rows.schema_settings[0].encoding == "BINARY" &&
      coalesce(google_pubsub_topic.activity_rows.schema_settings[0].first_revision_id, "unbounded") == "unbounded" &&
      coalesce(google_pubsub_topic.activity_rows.schema_settings[0].last_revision_id, "unbounded") == "unbounded"
    )
    error_message = "Native CDC must keep its publisher, binary topic and open schema revision range."
  }

  assert {
    condition = (
      google_bigquery_table.activities_guarded[0].table_id == "activities_guarded" &&
      google_bigquery_table.activities_guarded[0].dataset_id == google_bigquery_table.activities_live.dataset_id &&
      google_bigquery_table.activities_guarded[0].schema == google_bigquery_table.activities_live.schema &&
      google_bigquery_table.activities_guarded[0].clustering == google_bigquery_table.activities_live.clustering &&
      google_bigquery_table.activities_guarded[0].table_constraints == google_bigquery_table.activities_live.table_constraints
    )
    error_message = "The guarded table must preserve the analytics schema, primary key and clustering at a distinct table address."
  }

  assert {
    condition = [
      for column in jsondecode(google_bigquery_table.guarded_state["activities_guarded_connections"].schema) :
      "${column.name} ${column.type}" if column.mode == "NULLABLE"
    ] == ["closed_at TIMESTAMP"]
    error_message = "Only a connection's closing time may be empty. BigQuery can't add a required column to an existing table."
  }

  assert {
    condition = (
      google_pubsub_topic.activity_rows_guarded[0].name != google_pubsub_topic.activity_rows.name &&
      google_pubsub_topic.activity_rows_guarded[0].schema_settings[0].schema == google_pubsub_schema.activity_rows.id &&
      google_pubsub_topic.activity_rows_guarded[0].schema_settings[0].encoding == "BINARY" &&
      google_pubsub_topic.activity_rows_guarded[0].message_retention_duration == "604800s" &&
      google_pubsub_subscription.activity_rows_guarded[0].topic == google_pubsub_topic.activity_rows_guarded[0].name &&
      google_pubsub_subscription.activity_rows_guarded[0].message_retention_duration == "604800s" &&
      google_pubsub_subscription.activity_rows_guarded[0].expiration_policy[0].ttl == "" &&
      length(google_pubsub_subscription.activity_rows_guarded[0].bigquery_config) == 0 &&
      length(google_pubsub_subscription.activity_rows_guarded[0].push_config) == 0
    )
    error_message = "The guarded pull queue must use a separate binary topic bound to the existing activity-row schema."
  }

  assert {
    condition = (
      google_service_account.guarded_analytics_writer[0].account_id == "guarded-analytics-writer" &&
      google_project_iam_member.guarded_analytics_jobs[0].role == "roles/bigquery.jobUser" &&
      google_project_iam_member.guarded_analytics_jobs[0].member == "serviceAccount:${google_service_account.guarded_analytics_writer[0].email}" &&
      toset([for grant in google_bigquery_table_iam_member.guarded_analytics_rows : grant.table_id]) == toset([
        "activities_guarded", "activities_guarded_connections", "activities_guarded_order"
      ]) &&
      alltrue([for grant in google_bigquery_table_iam_member.guarded_analytics_rows :
        grant.role == "roles/bigquery.dataEditor" && grant.dataset_id == "desirelines" &&
        grant.member == "serviceAccount:${google_service_account.guarded_analytics_writer[0].email}"
      ]) &&
      google_pubsub_subscription_iam_member.guarded_analytics_subscriber[0].subscription == google_pubsub_subscription.activity_rows_guarded[0].name &&
      google_pubsub_subscription_iam_member.guarded_analytics_subscriber[0].role == "roles/pubsub.subscriber" &&
      google_pubsub_subscription_iam_member.guarded_analytics_subscriber[0].member == "serviceAccount:${google_service_account.guarded_analytics_writer[0].email}"
    )
    error_message = "The dev writer needs job creation and row access to the three guarded tables, and consume access to the guarded subscription."
  }

  assert {
    condition = (
      google_cloud_run_v2_job.guarded_analytics[0].template[0].task_count == 1 &&
      google_cloud_run_v2_job.guarded_analytics[0].template[0].template[0].max_retries == 0 &&
      google_cloud_run_v2_job.guarded_analytics[0].template[0].template[0].service_account == google_service_account.guarded_analytics_writer[0].email &&
      google_cloud_run_v2_job.guarded_analytics[0].template[0].template[0].containers[0].image == google_cloud_run_v2_job.backfill.template[0].template[0].containers[0].image &&
      google_cloud_run_v2_job.guarded_analytics[0].template[0].template[0].containers[0].args == tolist(["-m", "stravapipe.cloudrun.guarded_analytics_job"])
    )
    error_message = "The on-demand job must run one task using the pinned pipeline image and scoped writer identity."
  }

  assert {
    condition = (
      google_service_account_iam_member.guarded_analytics_impersonation[0].role == "roles/iam.serviceAccountTokenCreator" &&
      google_service_account_iam_member.guarded_analytics_impersonation[0].service_account_id == google_service_account.guarded_analytics_writer[0].name &&
      google_service_account_iam_member.guarded_analytics_impersonation[0].member == "user:${var.developer_email}" &&
      google_pubsub_topic_iam_member.guarded_analytics_fixture_publisher[0].topic == google_pubsub_topic.activity_rows_guarded[0].name &&
      google_pubsub_topic_iam_member.guarded_analytics_fixture_publisher[0].role == "roles/pubsub.publisher" &&
      google_pubsub_topic_iam_member.guarded_analytics_fixture_publisher[0].member == "user:${var.developer_email}"
    )
    error_message = "The operator must be able to impersonate the writer and publish to the guarded fixture topic."
  }
}

run "guarded_rows_dead_letter_to_their_own_queue" {
  command = plan
  variables {
    environment                      = "prod"
    enable_guarded_analytics_staging = true
  }

  override_resource {
    target          = google_pubsub_topic.activity_rows_guarded_dead_letter[0]
    override_during = plan
    values = {
      id = "projects/desirelines-test/topics/guarded-dlq"
    }
  }

  assert {
    condition = (
      google_pubsub_subscription.activity_rows_guarded[0].dead_letter_policy[0].dead_letter_topic == "projects/desirelines-test/topics/guarded-dlq" &&
      google_pubsub_topic.activity_rows_guarded_dead_letter[0].name != google_pubsub_topic.activity_rows_dead_letter.name &&
      google_pubsub_subscription.activity_rows_guarded_dlq_monitoring[0].topic == google_pubsub_topic.activity_rows_guarded_dead_letter[0].name &&
      google_pubsub_subscription.activity_rows_guarded_dlq_monitoring[0].expiration_policy[0].ttl == "" &&
      google_pubsub_topic_iam_member.activity_rows_guarded_dlq_publisher[0].topic == google_pubsub_topic.activity_rows_guarded_dead_letter[0].name &&
      google_pubsub_topic_iam_member.activity_rows_guarded_dlq_publisher[0].member == "serviceAccount:service-123456789012@gcp-sa-pubsub.iam.gserviceaccount.com" &&
      google_pubsub_subscription_iam_member.activity_rows_guarded_dlq_subscriber[0].subscription == google_pubsub_subscription.activity_rows_guarded[0].name &&
      google_pubsub_subscription_iam_member.activity_rows_guarded_dlq_subscriber[0].member == "serviceAccount:service-123456789012@gcp-sa-pubsub.iam.gserviceaccount.com"
    )
    error_message = "Held guarded rows must reach a separate dead-letter queue that Pub/Sub can write to."
  }

  assert {
    condition     = length(google_cloud_scheduler_job.guarded_analytics) == 0 && length(google_service_account.guarded_analytics_scheduler) == 0
    error_message = "The guarded job must stay on demand until a schedule is set."
  }
}

run "schedule_runs_only_the_guarded_job" {
  command = plan
  variables {
    environment                       = "prod"
    enable_guarded_analytics_staging  = true
    enable_guarded_analytics_prod_job = true
    guarded_analytics_schedule        = "20 * * * *"
  }

  override_resource {
    target          = google_service_account.guarded_analytics_scheduler[0]
    override_during = plan
    values = {
      email = "guarded-analytics-scheduler@desirelines-test.iam.gserviceaccount.com"
    }
  }

  assert {
    condition = (
      google_cloud_scheduler_job.guarded_analytics[0].schedule == "20 * * * *" &&
      google_cloud_scheduler_job.guarded_analytics[0].http_target[0].uri == "https://run.googleapis.com/v2/projects/desirelines-test/locations/${var.gcp_region}/jobs/desirelines-guarded-analytics:run" &&
      google_cloud_scheduler_job.guarded_analytics[0].http_target[0].oauth_token[0].service_account_email == google_service_account.guarded_analytics_scheduler[0].email &&
      google_cloud_run_v2_job_iam_member.guarded_analytics_scheduler[0].name == google_cloud_run_v2_job.guarded_analytics[0].name &&
      google_cloud_run_v2_job_iam_member.guarded_analytics_scheduler[0].role == "roles/run.invoker" &&
      google_cloud_run_v2_job_iam_member.guarded_analytics_scheduler[0].member == "serviceAccount:${google_service_account.guarded_analytics_scheduler[0].email}"
    )
    error_message = "The scheduler must run the guarded job with an identity that can do nothing else."
  }
}

run "schedule_requires_the_prod_job" {
  command = plan
  variables {
    environment                      = "prod"
    enable_guarded_analytics_staging = true
    guarded_analytics_schedule       = "20 * * * *"
  }
  expect_failures = [var.guarded_analytics_schedule]
}

run "dev_routes_activity_rows_to_the_guarded_queue" {
  command = plan
  variables {
    route_activity_rows_to_guarded = true
    app_config = {
      log_level                               = "INFO"
      dispatcher_activity_row_encoding        = "proto"
      dispatcher_activity_row_publish_enabled = true
    }
  }

  assert {
    condition = alltrue([
      for name, value in {
        GCP_PUBSUB_ACTIVITY_ROWS_TOPIC = google_pubsub_topic.activity_rows_guarded[0].name
        ACTIVITY_ROW_ENCODING          = "proto"
        ACTIVITY_ROW_PUBLISH_ENABLED   = "true"
        } : one([
          for env in google_cloud_run_v2_service.dispatcher.template[0].containers[0].env : env.value
          if env.name == name
      ]) == value
    ])
    error_message = "The dev dispatcher must publish protobuf activity rows to the guarded topic."
  }

  assert {
    condition = (
      google_pubsub_topic_iam_member.dispatcher_guarded_activity_rows_publisher[0].topic == google_pubsub_topic.activity_rows_guarded[0].name &&
      google_pubsub_topic_iam_member.dispatcher_guarded_activity_rows_publisher[0].role == "roles/pubsub.publisher" &&
      google_pubsub_topic_iam_member.dispatcher_guarded_activity_rows_publisher[0].member == "serviceAccount:${google_service_account.dispatcher.email}" &&
      google_pubsub_topic_iam_member.dispatcher_activity_rows_publisher.topic == google_pubsub_topic.activity_rows.name &&
      google_pubsub_subscription.activities_live_writer.topic == google_pubsub_topic.activity_rows.name
    )
    error_message = "The dispatcher needs topic-scoped publisher access to both routes while the native sink remains attached to its own topic."
  }
}

run "dev_can_select_the_guarded_route_without_enabling_publishing" {
  command = plan
  variables {
    route_activity_rows_to_guarded = true
  }

  assert {
    condition = alltrue([
      for name, value in {
        GCP_PUBSUB_ACTIVITY_ROWS_TOPIC = google_pubsub_topic.activity_rows_guarded[0].name
        ACTIVITY_ROW_PUBLISH_ENABLED   = "false"
        } : one([
          for env in google_cloud_run_v2_service.dispatcher.template[0].containers[0].env : env.value
          if env.name == name
      ]) == value
    ])
    error_message = "Selecting the guarded route must preserve the default publishing-off setting."
  }
}

run "dev_rejects_json_on_the_guarded_route" {
  command = plan
  variables {
    route_activity_rows_to_guarded = true
    app_config = {
      log_level = "INFO"
    }
  }
  expect_failures = [var.route_activity_rows_to_guarded]
}

run "prod_rejects_guarded_routing_during_staging" {
  command = plan
  variables {
    environment                       = "prod"
    enable_guarded_analytics_staging  = true
    enable_guarded_analytics_prod_job = true
    route_activity_rows_to_guarded    = true
  }
  expect_failures = [var.route_activity_rows_to_guarded]
}

run "prod_preserves_deployed_schema" {
  command = plan
  variables {
    environment = "prod"
  }

  assert {
    condition = (
      google_pubsub_schema.activity_rows.name == "desirelines-activity-rows-prod-693d93a6" &&
      google_pubsub_schema.activity_rows.deletion_policy == "PREVENT"
    )
    error_message = "Production must preserve its deployed schema identity and prevent deletion."
  }

  assert {
    condition = (
      google_bigquery_table.activities_live.dataset_id == "desirelines" &&
      google_bigquery_table.activities_live.table_id == "activities_live" &&
      google_bigquery_table.activities_live.deletion_protection &&
      google_bigquery_table.activities_live.clustering == tolist(["id"]) &&
      google_bigquery_table.activities_live.table_constraints[0].primary_key[0].columns == tolist(["id"])
    )
    error_message = "Production must preserve table identity, CDC key, clustering and stored deletion protection."
  }

  assert {
    condition = (
      length(google_bigquery_table.activities_guarded) == 0 &&
      length(google_bigquery_table.guarded_state) == 0 &&
      length(google_pubsub_topic.activity_rows_guarded) == 0 &&
      length(google_pubsub_subscription.activity_rows_guarded) == 0 &&
      length(google_service_account.guarded_analytics_writer) == 0 &&
      length(google_project_iam_member.guarded_analytics_jobs) == 0 &&
      length(google_bigquery_table_iam_member.guarded_analytics_rows) == 0 &&
      length(google_pubsub_subscription_iam_member.guarded_analytics_subscriber) == 0 &&
      length(google_service_account_iam_member.guarded_analytics_impersonation) == 0 &&
      length(google_pubsub_topic_iam_member.guarded_analytics_fixture_publisher) == 0 &&
      length(google_pubsub_topic_iam_member.dispatcher_guarded_activity_rows_publisher) == 0
    )
    error_message = "Production must explicitly opt in to guarded analytics staging."
  }

  assert {
    condition = (
      length(google_bigquery_table_iam_member.deletion_service_data_editor) == 0 &&
      one(google_bigquery_dataset_iam_member.deletion_service_data_editor).role == "roles/bigquery.dataEditor"
    )
    error_message = "The default keeps dataset access for the legacy purge."
  }
}

run "prod_stages_guarded_analytics_without_switching_writers" {
  command = plan
  variables {
    environment                      = "prod"
    enable_guarded_analytics_staging = true
    app_config = {
      log_level                               = "INFO"
      dispatcher_activity_row_encoding        = "proto"
      dispatcher_activity_row_publish_enabled = true
    }
  }

  assert {
    condition = (
      google_bigquery_table.activities_guarded[0].schema == google_bigquery_table.activities_live.schema &&
      google_bigquery_table.activities_guarded[0].deletion_protection &&
      length(google_bigquery_table.guarded_state) == 2 &&
      alltrue([for table in google_bigquery_table.guarded_state : table.deletion_protection])
    )
    error_message = "Production staging must preserve the analytics schema and protect the copy and fence tables from destruction."
  }

  assert {
    condition = (
      google_pubsub_subscription.activities_live_writer.topic == google_pubsub_topic.activity_rows.name &&
      google_pubsub_subscription.activities_live_writer.bigquery_config[0].table == "${var.gcp_project_id}.desirelines.activities_live" &&
      one([
        for env in google_cloud_run_v2_service.dispatcher.template[0].containers[0].env : env.value
        if env.name == "GCP_PUBSUB_ACTIVITY_ROWS_TOPIC"
      ]) == google_pubsub_topic.activity_rows.name &&
      one([
        for env in google_cloud_run_v2_service.dispatcher.template[0].containers[0].env : env.value
        if env.name == "ACTIVITY_ROW_PUBLISH_ENABLED"
      ]) == "true" &&
      google_pubsub_topic.activity_rows_guarded[0].name != google_pubsub_topic.activity_rows.name &&
      google_pubsub_subscription.activity_rows_guarded[0].topic == google_pubsub_topic.activity_rows_guarded[0].name &&
      length(google_pubsub_subscription.activity_rows_guarded[0].bigquery_config) == 0 &&
      length(google_pubsub_subscription.activity_rows_guarded[0].push_config) == 0
    )
    error_message = "Production must keep publishing to native CDC and stage a separate pull queue."
  }

  assert {
    condition = (
      length(google_service_account.guarded_analytics_writer) == 1 &&
      length(google_bigquery_table_iam_member.guarded_analytics_rows) == 3 &&
      google_pubsub_subscription_iam_member.guarded_analytics_subscriber[0].subscription == google_pubsub_subscription.activity_rows_guarded[0].name &&
      length(google_cloud_run_v2_job.guarded_analytics) == 0 &&
      length(google_service_account_iam_member.guarded_analytics_impersonation) == 0 &&
      length(google_pubsub_topic_iam_member.guarded_analytics_fixture_publisher) == 0
    )
    error_message = "Production stages the writer identity. The job requires a separate opt-in, and fixture grants stay in dev."
  }

  assert {
    condition = (
      google_pubsub_topic_iam_member.dispatcher_guarded_activity_rows_publisher[0].topic == google_pubsub_topic.activity_rows_guarded[0].name &&
      google_pubsub_topic_iam_member.dispatcher_guarded_activity_rows_publisher[0].role == "roles/pubsub.publisher" &&
      google_pubsub_topic_iam_member.dispatcher_guarded_activity_rows_publisher[0].member == "serviceAccount:${google_service_account.dispatcher.email}"
    )
    error_message = "Production staging must give the dispatcher publisher access on the guarded topic."
  }
}

run "prod_stages_idle_guarded_job" {
  command = plan
  variables {
    environment                       = "prod"
    enable_guarded_analytics_staging  = true
    enable_guarded_analytics_prod_job = true
  }

  override_resource {
    target          = google_service_account.guarded_analytics_writer[0]
    override_during = plan
    values = {
      email = "guarded-analytics-writer@desirelines-test.iam.gserviceaccount.com"
    }
  }

  assert {
    condition = (
      google_cloud_run_v2_job.guarded_analytics[0].template[0].task_count == 1 &&
      google_cloud_run_v2_job.guarded_analytics[0].template[0].template[0].max_retries == 0 &&
      google_cloud_run_v2_job.guarded_analytics[0].template[0].template[0].service_account == google_service_account.guarded_analytics_writer[0].email &&
      google_cloud_run_v2_job.guarded_analytics[0].template[0].template[0].containers[0].image == google_cloud_run_v2_job.backfill.template[0].template[0].containers[0].image &&
      google_cloud_run_v2_job.guarded_analytics[0].template[0].template[0].containers[0].args == tolist([
        "-m", "stravapipe.cloudrun.guarded_analytics_job", "--environment", "prod"
      ])
    )
    error_message = "The prod job must run one task with the guarded identity and verified pipeline image."
  }

  assert {
    condition = (
      google_pubsub_subscription.activities_live_writer.topic == google_pubsub_topic.activity_rows.name &&
      google_pubsub_subscription.activities_live_writer.bigquery_config[0].table == "${var.gcp_project_id}.desirelines.activities_live" &&
      length(google_service_account_iam_member.guarded_analytics_impersonation) == 0 &&
      length(google_pubsub_topic_iam_member.guarded_analytics_fixture_publisher) == 0
    )
    error_message = "The prod job must leave native CDC in place and keep fixture privileges in dev."
  }
}

run "prod_job_requires_staging" {
  command = plan
  variables {
    environment                       = "prod"
    enable_guarded_analytics_prod_job = true
  }
  expect_failures = [var.enable_guarded_analytics_prod_job]
}

run "scope_deletion_service_to_purge_tables" {
  command = plan
  variables {
    environment                                  = "prod"
    enable_guarded_analytics_staging             = true
    stage_deletion_service_bigquery_table_grants = true
  }

  override_resource {
    target          = google_service_account.deletion_service
    override_during = plan
    values = {
      email = "deletion-service@desirelines-test.iam.gserviceaccount.com"
      name  = "projects/desirelines-test/serviceAccounts/deletion-service@desirelines-test.iam.gserviceaccount.com"
    }
  }

  assert {
    condition = (
      length(google_bigquery_dataset_iam_member.deletion_service_data_editor) == 0 &&
      google_project_iam_member.deletion_service_bigquery_job_user.role == "roles/bigquery.jobUser" &&
      toset([for grant in google_bigquery_table_iam_member.deletion_service_data_editor : grant.table_id]) == toset([
        "activities_live"
      ]) &&
      alltrue([for grant in google_bigquery_table_iam_member.deletion_service_data_editor :
        grant.dataset_id == "desirelines" && grant.role == "roles/bigquery.dataEditor" &&
        grant.member == "serviceAccount:${google_service_account.deletion_service.email}"
      ])
    )
    error_message = "Keep job submission and a direct grant on only the live analytics table."
  }
}
