# Desirelines Infrastructure Module

Main Terraform module for the Desirelines project. Provisions all GCP resources for a single environment (dev or prod).

## Layout

One Terraform file per concern, named for it — `cloud_run.tf`, `alerts.tf`,
`slos.tf`, `readiness_probes.tf`, and so on; `main.tf` holds the shared
foundations (Pub/Sub topics, BigQuery, Firestore, enabled APIs).

For what the module actually provisions, read the auto-generated
[Resources](#resources) table below. It is generated from the code by
terraform-docs (`just tf-docs`); regenerate it after changing the module's
resources, inputs or outputs.

## Usage

This module is referenced by the private `desirelines-deploy` repo via git tags:

```hcl
module "desirelines" {
  source = "git::https://github.com/andy-esch/desirelines.git//terraform/modules/desirelines?ref=tf-N"

  gcp_project_id                                        = var.gcp_project_id
  gcp_project_number                                    = var.gcp_project_number
  environment                                           = "dev"
  infisical_project_id                                  = var.infisical_project_id
  external_artifact_registry                            = var.external_artifact_registry
  dispatcher_webhook_callback_capability_secret_version = var.dispatcher_webhook_callback_capability_secret_version
}
```

## Same-image backend rollouts

Set `backend_redeploy_token` to a new lowercase label value to create fresh
revisions of dispatcher, API gateway and postgres-writer with their existing
declared image digests. The token changes only those three revision templates;
it does not replace services or disable their deletion protection. Deletion
service, backfill and data resources do not receive the token. Empty (the
default) adds no rollout label, so existing module callers retain their behavior.
An explicit `null` uses that empty default as well.

Persist the token in the environment's Terraform configuration and retain it on
normal deployments. Passing a one-off value and then removing it would roll
another revision on the next apply. Do not derive it from `timestamp()` or the
application version: it changes only when an operator requests a fresh rollout.
This input is a module capability; callers must still enforce their provenance,
migration, serialization, readiness and result-publication gates.

[Cloud Run revisions](https://docs.cloud.google.com/run/docs/managing/revisions)
are immutable snapshots of the revision template. The Google provider updates
the template in place; its [deletion protection](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloud_run_v2_service)
guards service destruction, including Terraform `-replace`. A fresh revision
does not guarantee that startup or application health checks pass.

Run `just tf-test` for the module contract tests. Cloud/image operations are
mocked with real provider schemas; these checks do not establish hosted rollout,
service-identity or health evidence.

<!-- BEGIN_TF_DOCS -->
## Requirements

| Name | Version |
| ---- | ------- |
| <a name="requirement_terraform"></a> [terraform](#requirement\_terraform) | >= 1.12 |
| <a name="requirement_external"></a> [external](#requirement\_external) | ~> 2.3 |
| <a name="requirement_google"></a> [google](#requirement\_google) | ~> 8.0 |
| <a name="requirement_google-beta"></a> [google-beta](#requirement\_google-beta) | ~> 8.0 |

## Providers

| Name | Version |
| ---- | ------- |
| <a name="provider_external"></a> [external](#provider\_external) | 2.4.2 |
| <a name="provider_google"></a> [google](#provider\_google) | 8.12.0 |
| <a name="provider_google-beta"></a> [google-beta](#provider\_google-beta) | 8.12.0 |
| <a name="provider_terraform"></a> [terraform](#provider\_terraform) | n/a |

## Resources

| Name | Type |
| ---- | ---- |
| [google-beta_google_firebase_hosting_custom_domain.app_subdomain](https://registry.terraform.io/providers/hashicorp/google-beta/latest/docs/resources/google_firebase_hosting_custom_domain) | resource |
| [google-beta_google_firebase_hosting_site.web_app](https://registry.terraform.io/providers/hashicorp/google-beta/latest/docs/resources/google_firebase_hosting_site) | resource |
| [google-beta_google_firebase_web_app.web_app](https://registry.terraform.io/providers/hashicorp/google-beta/latest/docs/resources/google_firebase_web_app) | resource |
| [google-beta_google_project_service_identity.identity_platform](https://registry.terraform.io/providers/hashicorp/google-beta/latest/docs/resources/google_project_service_identity) | resource |
| [google_bigquery_dataset.activities_dataset](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/bigquery_dataset) | resource |
| [google_bigquery_dataset_iam_member.deletion_service_data_editor](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/bigquery_dataset_iam_member) | resource |
| [google_bigquery_dataset_iam_member.developer_owner](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/bigquery_dataset_iam_member) | resource |
| [google_bigquery_table.activities_guarded](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/bigquery_table) | resource |
| [google_bigquery_table.activities_live](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/bigquery_table) | resource |
| [google_bigquery_table.guarded_state](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/bigquery_table) | resource |
| [google_bigquery_table_iam_member.activities_live_pubsub_writer](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/bigquery_table_iam_member) | resource |
| [google_bigquery_table_iam_member.deletion_service_data_editor](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/bigquery_table_iam_member) | resource |
| [google_bigquery_table_iam_member.guarded_analytics_rows](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/bigquery_table_iam_member) | resource |
| [google_cloud_run_v2_job.backfill](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloud_run_v2_job) | resource |
| [google_cloud_run_v2_job.guarded_analytics](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloud_run_v2_job) | resource |
| [google_cloud_run_v2_job_iam_member.guarded_analytics_scheduler](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloud_run_v2_job_iam_member) | resource |
| [google_cloud_run_v2_service.api_gateway](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloud_run_v2_service) | resource |
| [google_cloud_run_v2_service.deletion_service](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloud_run_v2_service) | resource |
| [google_cloud_run_v2_service.dispatcher](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloud_run_v2_service) | resource |
| [google_cloud_run_v2_service.postgres_writer](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloud_run_v2_service) | resource |
| [google_cloud_run_v2_service_iam_member.api_gateway_public_access](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloud_run_v2_service_iam_member) | resource |
| [google_cloud_run_v2_service_iam_member.deletion_service_invoker](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloud_run_v2_service_iam_member) | resource |
| [google_cloud_run_v2_service_iam_member.dispatcher_public_access](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloud_run_v2_service_iam_member) | resource |
| [google_cloud_run_v2_service_iam_member.postgres_writer_invoker](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloud_run_v2_service_iam_member) | resource |
| [google_cloud_run_v2_service_iam_member.scheduler_python_invoker](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloud_run_v2_service_iam_member) | resource |
| [google_cloud_scheduler_job.apigateway_readiness](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloud_scheduler_job) | resource |
| [google_cloud_scheduler_job.guarded_analytics](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloud_scheduler_job) | resource |
| [google_cloud_scheduler_job.python_readiness](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloud_scheduler_job) | resource |
| [google_firestore_database.user_configs](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/firestore_database) | resource |
| [google_identity_platform_config.sign_ups](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/identity_platform_config) | resource |
| [google_logging_metric.account_deleted](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/logging_metric) | resource |
| [google_logging_metric.account_deletion_incomplete](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/logging_metric) | resource |
| [google_logging_metric.apigateway_readiness_failures](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/logging_metric) | resource |
| [google_logging_metric.login_created](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/logging_metric) | resource |
| [google_logging_metric.postgres_tenant_rls_errors](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/logging_metric) | resource |
| [google_logging_metric.python_readiness_failures](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/logging_metric) | resource |
| [google_logging_metric.readiness_probe_healthy](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/logging_metric) | resource |
| [google_logging_metric.sign_in_email_failed](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/logging_metric) | resource |
| [google_logging_metric.sign_in_refused](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/logging_metric) | resource |
| [google_logging_metric.unknown_sport_type](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/logging_metric) | resource |
| [google_logging_project_exclusion.dispatcher_webhook_callback_capability](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/logging_project_exclusion) | resource |
| [google_monitoring_alert_policy.account_deleted](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.account_deletion_incomplete](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.activity_row_publish_errors](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.apigateway_auth_failure_surge](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.apigateway_not_found_surge](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.apigateway_rate_limited_surge](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.apigateway_readiness_failing](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.apigateway_uptime](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.dispatcher_bad_request_surge](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.dlq_account_deletion](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.dlq_activity_rows](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.dlq_activity_rows_guarded](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.dlq_deletion_service](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.dlq_postgres_writer](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.firestore_operation_latency](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.frontend_uptime](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.guarded_rows_waiting](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.http_request_latency](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.login_created](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.old_messages](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.postgres_pool_exhaustion](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.postgres_query_latency](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.postgres_tenant_rls_error](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.pubsub_publish_latency](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.python_readiness_failing](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.service_5xx_errors](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.sign_in_email_failed](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.sign_in_refused_surge](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.slo_1_dispatcher_availability_fast_burn](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.slo_1_dispatcher_availability_slow_burn](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.slo_2_webhook_ingest_success_fast_burn](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.slo_2_webhook_ingest_success_slow_burn](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.slo_4_apigateway_availability_fast_burn](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.slo_4_apigateway_availability_slow_burn](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.slo_5_apigateway_latency_fast_burn](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.slo_5_apigateway_latency_slow_burn](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.strava_api_latency](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.unknown_sport_type_detected](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.webhook_deauth_cleanup_failing](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.webhook_deauth_forged](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.webhook_deauth_incomplete](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.webhook_events_absent](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.webhook_owner_check_auth_failed](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.webhook_owner_check_error](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_alert_policy.webhook_owner_check_orphan](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_alert_policy) | resource |
| [google_monitoring_dashboard.desirelines_observability](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_dashboard) | resource |
| [google_monitoring_notification_channel.email_alerts](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_notification_channel) | resource |
| [google_monitoring_service.apigateway](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_service) | resource |
| [google_monitoring_service.dispatcher](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_service) | resource |
| [google_monitoring_service.postgres_writer](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_service) | resource |
| [google_monitoring_slo.apigateway_availability](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_slo) | resource |
| [google_monitoring_slo.apigateway_latency](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_slo) | resource |
| [google_monitoring_slo.dispatcher_availability](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_slo) | resource |
| [google_monitoring_slo.webhook_ingest_success](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_slo) | resource |
| [google_monitoring_uptime_check_config.apigateway_health](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_uptime_check_config) | resource |
| [google_monitoring_uptime_check_config.frontend_root](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/monitoring_uptime_check_config) | resource |
| [google_project_iam_member.api_gateway_firebase_auth_viewer](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_iam_member) | resource |
| [google_project_iam_member.api_gateway_firestore](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_iam_member) | resource |
| [google_project_iam_member.api_gateway_monitoring](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_iam_member) | resource |
| [google_project_iam_member.api_gateway_sign_in_links](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_iam_member) | resource |
| [google_project_iam_member.api_gateway_tracing](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_iam_member) | resource |
| [google_project_iam_member.backfill_firestore](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_iam_member) | resource |
| [google_project_iam_member.deletion_service_bigquery_job_user](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_iam_member) | resource |
| [google_project_iam_member.deletion_service_firebase_auth](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_iam_member) | resource |
| [google_project_iam_member.deletion_service_firestore](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_iam_member) | resource |
| [google_project_iam_member.deletion_service_monitoring](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_iam_member) | resource |
| [google_project_iam_member.deletion_service_tracing](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_iam_member) | resource |
| [google_project_iam_member.dispatcher_firestore](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_iam_member) | resource |
| [google_project_iam_member.dispatcher_monitoring](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_iam_member) | resource |
| [google_project_iam_member.dispatcher_tracing](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_iam_member) | resource |
| [google_project_iam_member.guarded_analytics_jobs](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_iam_member) | resource |
| [google_project_iam_member.identity_platform_agent](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_iam_member) | resource |
| [google_project_iam_member.infisical_secret_accessor](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_iam_member) | resource |
| [google_project_iam_member.infisical_secret_version_manager](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_iam_member) | resource |
| [google_project_iam_member.infisical_secret_viewer](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_iam_member) | resource |
| [google_project_iam_member.infisical_service_usage_viewer](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_iam_member) | resource |
| [google_project_iam_member.postgres_writer_monitoring](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_iam_member) | resource |
| [google_project_iam_member.postgres_writer_registry](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_iam_member) | resource |
| [google_project_iam_member.postgres_writer_tracing](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_iam_member) | resource |
| [google_project_service.firebase](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_service) | resource |
| [google_project_service.firebase_hosting](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_service) | resource |
| [google_project_service.required_apis](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/project_service) | resource |
| [google_pubsub_schema.activity_rows](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_schema) | resource |
| [google_pubsub_subscription.account_deletion](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_subscription) | resource |
| [google_pubsub_subscription.account_deletion_dlq_monitoring](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_subscription) | resource |
| [google_pubsub_subscription.activities_live_writer](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_subscription) | resource |
| [google_pubsub_subscription.activity_rows_dlq_monitoring](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_subscription) | resource |
| [google_pubsub_subscription.activity_rows_guarded](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_subscription) | resource |
| [google_pubsub_subscription.activity_rows_guarded_dlq_monitoring](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_subscription) | resource |
| [google_pubsub_subscription.deletion_service](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_subscription) | resource |
| [google_pubsub_subscription.deletion_service_dlq_monitoring](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_subscription) | resource |
| [google_pubsub_subscription.postgres_writer](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_subscription) | resource |
| [google_pubsub_subscription.postgres_writer_dlq_monitoring](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_subscription) | resource |
| [google_pubsub_subscription_iam_member.activities_live_writer_dlq_subscriber](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_subscription_iam_member) | resource |
| [google_pubsub_subscription_iam_member.dlq_subscriber](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_subscription_iam_member) | resource |
| [google_pubsub_subscription_iam_member.guarded_analytics_subscriber](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_subscription_iam_member) | resource |
| [google_pubsub_topic.account_deletion](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_topic) | resource |
| [google_pubsub_topic.account_deletion_dead_letter](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_topic) | resource |
| [google_pubsub_topic.activity_events](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_topic) | resource |
| [google_pubsub_topic.activity_rows](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_topic) | resource |
| [google_pubsub_topic.activity_rows_dead_letter](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_topic) | resource |
| [google_pubsub_topic.activity_rows_guarded](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_topic) | resource |
| [google_pubsub_topic.activity_rows_guarded_dead_letter](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_topic) | resource |
| [google_pubsub_topic.deauth_events](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_topic) | resource |
| [google_pubsub_topic.deletion_service_dead_letter](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_topic) | resource |
| [google_pubsub_topic.postgres_writer_dead_letter](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_topic) | resource |
| [google_pubsub_topic_iam_member.activity_rows_dlq_publisher](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_topic_iam_member) | resource |
| [google_pubsub_topic_iam_member.activity_rows_guarded_dlq_publisher](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_topic_iam_member) | resource |
| [google_pubsub_topic_iam_member.api_gateway_account_deletion_publisher](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_topic_iam_member) | resource |
| [google_pubsub_topic_iam_member.dead_letter_publisher](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_topic_iam_member) | resource |
| [google_pubsub_topic_iam_member.dispatcher_activity_rows_publisher](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_topic_iam_member) | resource |
| [google_pubsub_topic_iam_member.dispatcher_deauth_publisher](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_topic_iam_member) | resource |
| [google_pubsub_topic_iam_member.dispatcher_guarded_activity_rows_publisher](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_topic_iam_member) | resource |
| [google_pubsub_topic_iam_member.dispatcher_publisher](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_topic_iam_member) | resource |
| [google_pubsub_topic_iam_member.guarded_analytics_fixture_publisher](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/pubsub_topic_iam_member) | resource |
| [google_secret_manager_secret.auth_state_secret](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret) | resource |
| [google_secret_manager_secret.postgres_conn_admin](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret) | resource |
| [google_secret_manager_secret.postgres_conn_apigateway](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret) | resource |
| [google_secret_manager_secret.postgres_conn_backfill](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret) | resource |
| [google_secret_manager_secret.postgres_conn_deletion](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret) | resource |
| [google_secret_manager_secret.postgres_conn_flyway](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret) | resource |
| [google_secret_manager_secret.postgres_conn_writer](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret) | resource |
| [google_secret_manager_secret.smtp_password](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret) | resource |
| [google_secret_manager_secret.strava_client_id](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret) | resource |
| [google_secret_manager_secret.strava_client_secret](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret) | resource |
| [google_secret_manager_secret.strava_webhook_callback_capability](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret) | resource |
| [google_secret_manager_secret.strava_webhook_subscription_id](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret) | resource |
| [google_secret_manager_secret.strava_webhook_verify_token](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret) | resource |
| [google_secret_manager_secret_iam_member.api_gateway_postgres_access](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret_iam_member) | resource |
| [google_secret_manager_secret_iam_member.api_gateway_smtp_password](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret_iam_member) | resource |
| [google_secret_manager_secret_iam_member.api_gateway_strava_oauth_secrets](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret_iam_member) | resource |
| [google_secret_manager_secret_iam_member.backfill_postgres_login_access](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret_iam_member) | resource |
| [google_secret_manager_secret_iam_member.backfill_strava_api_secrets](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret_iam_member) | resource |
| [google_secret_manager_secret_iam_member.deletion_service_postgres_login_access](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret_iam_member) | resource |
| [google_secret_manager_secret_iam_member.dispatcher_api_tokens](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret_iam_member) | resource |
| [google_secret_manager_secret_iam_member.dispatcher_webhook_tokens](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret_iam_member) | resource |
| [google_secret_manager_secret_iam_member.postgres_developer_access](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret_iam_member) | resource |
| [google_secret_manager_secret_iam_member.postgres_writer_postgres_access](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret_iam_member) | resource |
| [google_service_account.api_gateway](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/service_account) | resource |
| [google_service_account.backfill](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/service_account) | resource |
| [google_service_account.deletion_service](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/service_account) | resource |
| [google_service_account.dispatcher](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/service_account) | resource |
| [google_service_account.guarded_analytics_scheduler](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/service_account) | resource |
| [google_service_account.guarded_analytics_writer](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/service_account) | resource |
| [google_service_account.infisical_sync](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/service_account) | resource |
| [google_service_account.postgres_writer](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/service_account) | resource |
| [google_service_account.scheduler](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/service_account) | resource |
| [google_service_account_iam_member.api_gateway_impersonation](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/service_account_iam_member) | resource |
| [google_service_account_iam_member.api_gateway_token_creator](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/service_account_iam_member) | resource |
| [google_service_account_iam_member.backfill_impersonation](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/service_account_iam_member) | resource |
| [google_service_account_iam_member.deletion_service_impersonation](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/service_account_iam_member) | resource |
| [google_service_account_iam_member.dispatcher_impersonation](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/service_account_iam_member) | resource |
| [google_service_account_iam_member.guarded_analytics_impersonation](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/service_account_iam_member) | resource |
| [google_service_account_iam_member.infisical_cloud_impersonation](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/service_account_iam_member) | resource |
| [google_service_account_iam_member.postgres_writer_impersonation](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/service_account_iam_member) | resource |
| [terraform_data.image_validation](https://registry.terraform.io/providers/hashicorp/terraform/latest/docs/resources/data) | resource |

## Inputs

| Name | Description | Type | Default | Required |
| ---- | ----------- | ---- | ------- | :------: |
| <a name="input_dispatcher_webhook_callback_capability_secret_version"></a> [dispatcher\_webhook\_callback\_capability\_secret\_version](#input\_dispatcher\_webhook\_callback\_capability\_secret\_version) | Numeric Google Secret Manager version mounted for the dispatcher webhook callback capability. This exceptional pin coordinates capability rotation with Strava subscription recreation; ordinary runtime secrets continue to use latest. | `string` | n/a | yes |
| <a name="input_environment"></a> [environment](#input\_environment) | Environment name (dev, prod) | `string` | n/a | yes |
| <a name="input_external_artifact_registry"></a> [external\_artifact\_registry](#input\_external\_artifact\_registry) | Artifact Registry URL for container images. Format: REGION-docker.pkg.dev/PROJECT\_ID/REPO\_NAME | `string` | n/a | yes |
| <a name="input_gcp_project_id"></a> [gcp\_project\_id](#input\_gcp\_project\_id) | Google Cloud Project ID | `string` | n/a | yes |
| <a name="input_gcp_project_number"></a> [gcp\_project\_number](#input\_gcp\_project\_number) | Google Cloud Project Number (needed for service account and Secret Manager IAM conditions) | `string` | n/a | yes |
| <a name="input_infisical_project_id"></a> [infisical\_project\_id](#input\_infisical\_project\_id) | Infisical Project ID (used as suffix for integration Service Account) | `string` | n/a | yes |
| <a name="input_allow_new_sign_ups"></a> [allow\_new\_sign\_ups](#input\_allow\_new\_sign\_ups) | Let people create a login while protect\_sign\_ups is on, for example someone who was just invited. Logging and alerts stay on. | `bool` | `false` | no |
| <a name="input_api_gateway_allowed_origins"></a> [api\_gateway\_allowed\_origins](#input\_api\_gateway\_allowed\_origins) | Comma-separated list of allowed CORS origins for API Gateway | `string` | `""` | no |
| <a name="input_app_config"></a> [app\_config](#input\_app\_config) | Application configuration values from Infisical | <pre>object({<br/>    log_level         = string<br/>    frontend_url      = optional(string, "")<br/>    auth_callback_url = optional(string, "")<br/>    # Positive-only API authorization cache. Short by design: this turns a map<br/>    # tile burst into one Firestore read while bounding allowlist revocation<br/>    # staleness. "0" disables it for incident diagnosis.<br/>    api_allowlist_cache_ttl = optional(string, "30s")<br/>    # Dispatcher Firestore-lookup cache TTLs (Go duration strings, e.g. "5m").<br/>    # "0" disables the respective cache — the incident kill switch for a suspected<br/>    # staleness bug, settable via GitOps with no code change.<br/>    dispatcher_allowlist_cache_ttl = optional(string, "5m")<br/>    dispatcher_token_cache_ttl     = optional(string, "5m")<br/>    # Enables best-effort activity-row publishing to the selected topic.<br/>    # The incident kill switch pauses analytics publishing while primary<br/>    # webhook delivery continues. See docs/runbooks/activity-row-publish-failing.md.<br/>    dispatcher_activity_row_publish_enabled = optional(bool, false)<br/>    # Wire format for activity rows. Native CDC uses this value for the<br/>    # producer, topic schema and subscription mapping. The guarded route<br/>    # requires "proto".<br/>    dispatcher_activity_row_encoding = optional(string, "json")<br/>  })</pre> | <pre>{<br/>  "log_level": "INFO"<br/>}</pre> | no |
| <a name="input_backend_redeploy_token"></a> [backend\_redeploy\_token](#input\_backend\_redeploy\_token) | Persistent rollout token for dispatcher, API gateway and postgres-writer revision templates. Change it to roll those three services in place without replacing them; retain it on subsequent applies. Empty adds no rollout label. | `string` | `""` | no |
| <a name="input_bigquery_location"></a> [bigquery\_location](#input\_bigquery\_location) | BigQuery dataset location | `string` | `"US"` | no |
| <a name="input_deployment_version"></a> [deployment\_version](#input\_deployment\_version) | Desired application version for observability and tag-based Cloud Run image fallback. Hosted releases use a full git commit SHA; image\_digests select the deployed bytes. This value alone does not verify image provenance. | `string` | `"latest"` | no |
| <a name="input_developer_email"></a> [developer\_email](#input\_developer\_email) | Email of the developer account for BigQuery console access (optional) | `string` | `null` | no |
| <a name="input_enable_account_deletion"></a> [enable\_account\_deletion](#input\_enable\_account\_deletion) | Let people without a connected provider delete their own account through the API gateway. Grants the gateway publish access to the account deletion topic. Requires a deletion service release that handles these requests. | `bool` | `false` | no |
| <a name="input_enable_activity_row_publish_alert"></a> [enable\_activity\_row\_publish\_alert](#input\_enable\_activity\_row\_publish\_alert) | Enable the activity-row publish-failure alert after the dispatcher emits its row-publish counter in this project. | `bool` | `false` | no |
| <a name="input_enable_apis"></a> [enable\_apis](#input\_enable\_apis) | Whether to enable required GCP APIs | `bool` | `true` | no |
| <a name="input_enable_application_metric_alerts"></a> [enable\_application\_metric\_alerts](#input\_enable\_application\_metric\_alerts) | Enable the OTel application-metric alert policies, point the apigateway availability and latency SLOs at the OTel request counter and histogram on /v1 routes, add a minimum-volume condition to their burn-rate alerts, and add the apigateway to the 5xx alert as a backstop for what the /v1 SLI can't see. Creating a policy or SLO fails when its metric has never been written in the project. In dev, policies on metrics dev may never write skip metric validation or are prod-only. | `bool` | `false` | no |
| <a name="input_enable_guarded_analytics_prod_job"></a> [enable\_guarded\_analytics\_prod\_job](#input\_enable\_guarded\_analytics\_prod\_job) | Provision the manual production job when guarded analytics staging is enabled. | `bool` | `false` | no |
| <a name="input_enable_guarded_analytics_staging"></a> [enable\_guarded\_analytics\_staging](#input\_enable\_guarded\_analytics\_staging) | Stage production's guarded analytics tables, pull queue, writer identity and scoped Pub/Sub grants before cutover. Dev stages these resources by default. | `bool` | `false` | no |
| <a name="input_firestore_location"></a> [firestore\_location](#input\_firestore\_location) | Firestore database location (region ID, e.g., 'us-central1') | `string` | `"us-central1"` | no |
| <a name="input_gcp_region"></a> [gcp\_region](#input\_gcp\_region) | Default GCP region | `string` | `"us-central1"` | no |
| <a name="input_guarded_analytics_schedule"></a> [guarded\_analytics\_schedule](#input\_guarded\_analytics\_schedule) | UTC cron schedule for the guarded analytics job, no more often than hourly. Null leaves the job on demand. Set it only after connection bindings are seeded. | `string` | `null` | no |
| <a name="input_image_digests"></a> [image\_digests](#input\_image\_digests) | Map of service name (dispatcher/apigateway/stravapipe) to the image digest that environment runs, e.g. {dispatcher = "sha256:abc..."}. Committed to tfvars by the deploy pipeline. Empty falls back to tag-based references (bootstrap only). | `map(string)` | `{}` | no |
| <a name="input_project_name"></a> [project\_name](#input\_project\_name) | Name of the project (used for resource naming) | `string` | `"desirelines"` | no |
| <a name="input_protect_sign_ups"></a> [protect\_sign\_ups](#input\_protect\_sign\_ups) | Stop people creating their own logins, log sign-in activity and alert on new logins. Import the project's Identity Platform configuration before turning this on. The log holds email and IP addresses. | `bool` | `false` | no |
| <a name="input_readiness_canary_user_id"></a> [readiness\_canary\_user\_id](#input\_readiness\_canary\_user\_id) | Optional tenant user ID probed by apigateway's authenticated /api/ready endpoint to detect silently empty activity, route/region, or external-ID reads under active PostgreSQL RLS. Leave empty to skip the canary. Marked sensitive so standard Terraform plan output redacts it; Terraform state and Cloud Run revision env metadata still retain the configured value. | `string` | `""` | no |
| <a name="input_readiness_probe_schedule"></a> [readiness\_probe\_schedule](#input\_readiness\_probe\_schedule) | Cron schedule (UTC) for the Cloud Scheduler /api/ready probe against apigateway. Default is hourly. Each invocation wakes Neon's compute for the 5-min idle window, so this is the dominant DB-active driver after stealth wakes are removed. NOTE: dropping below hourly requires retuning google\_monitoring\_alert\_policy.apigateway\_readiness\_failing — its 4h alignment window assumes ≥3 hourly samples per evaluation; reducing cadence balloons alert latency. | `string` | `"0 * * * *"` | no |
| <a name="input_route_activity_rows_to_guarded"></a> [route\_activity\_rows\_to\_guarded](#input\_route\_activity\_rows\_to\_guarded) | Route the dev dispatcher's protobuf activity rows to the guarded pull queue for rehearsal. | `bool` | `false` | no |
| <a name="input_sign_in_email"></a> [sign\_in\_email](#input\_sign\_in\_email) | Send our own sign-in email, through any provider that takes SMTP over TLS. Null turns it off. First create the signInLinkSender role and put the provider's key in INFISICAL\_SMTP\_PASSWORD. | <pre>object({<br/>    from          = string # "Desirelines <signin@mail.example.com>"<br/>    smtp_address  = optional(string, "smtp.resend.com:465")<br/>    smtp_username = optional(string, "resend")<br/>  })</pre> | `null` | no |
| <a name="input_slack_notification_channel_id"></a> [slack\_notification\_channel\_id](#input\_slack\_notification\_channel\_id) | Full resource ID of an externally-managed Slack notification channel (format: projects/<project>/notificationChannels/<id>). Created once via GCP Console → Monitoring → Notification Channels → Slack OAuth flow; the channel is not managed by Terraform because the OAuth token is issued through the Console and kept out of state. Leave null to skip Slack notifications for this environment. | `string` | `null` | no |
| <a name="input_stage_deletion_service_bigquery_table_grants"></a> [stage\_deletion\_service\_bigquery\_table\_grants](#input\_stage\_deletion\_service\_bigquery\_table\_grants) | Limit deletion service Data Editor access to the live analytics table. Stage the direct grants before revoking dataset access. | `bool` | `false` | no |

## Outputs

| Name | Description |
| ---- | ----------- |
| <a name="output_activity_rows_topic"></a> [activity\_rows\_topic](#output\_activity\_rows\_topic) | Pub/Sub topic carrying activity ROW messages for the BigQuery CDC subscription |
| <a name="output_alert_policy_ids"></a> [alert\_policy\_ids](#output\_alert\_policy\_ids) | Alert policy IDs by name, with null for policies absent from this environment. |
| <a name="output_application_config"></a> [application\_config](#output\_application\_config) | Configuration values needed by the applications |
| <a name="output_bigquery_dataset_id"></a> [bigquery\_dataset\_id](#output\_bigquery\_dataset\_id) | ID of the BigQuery dataset |
| <a name="output_cloud_run_urls"></a> [cloud\_run\_urls](#output\_cloud\_run\_urls) | Cloud Run service URLs (stable, do not change on redeploy) |
| <a name="output_deployment_info"></a> [deployment\_info](#output\_deployment\_info) | Deployment provenance: image registry, version tag, and the exact image reference deployed per service |
| <a name="output_firebase_custom_domain"></a> [firebase\_custom\_domain](#output\_firebase\_custom\_domain) | Custom domain for Firebase Hosting (production only) |
| <a name="output_firebase_hosting_site_id"></a> [firebase\_hosting\_site\_id](#output\_firebase\_hosting\_site\_id) | Firebase Hosting site ID for web application |
| <a name="output_firebase_hosting_url"></a> [firebase\_hosting\_url](#output\_firebase\_hosting\_url) | Default Firebase Hosting URL for web application |
| <a name="output_firebase_web_app_config"></a> [firebase\_web\_app\_config](#output\_firebase\_web\_app\_config) | Firebase Web App configuration for frontend .env files |
| <a name="output_firestore_database_location"></a> [firestore\_database\_location](#output\_firestore\_database\_location) | Location of the Firestore database |
| <a name="output_firestore_database_name"></a> [firestore\_database\_name](#output\_firestore\_database\_name) | Name of the Firestore database |
| <a name="output_monitoring_dashboard_url"></a> [monitoring\_dashboard\_url](#output\_monitoring\_dashboard\_url) | URL to the GCP Monitoring Dashboard |
| <a name="output_pubsub_dead_letter_topic_names"></a> [pubsub\_dead\_letter\_topic\_names](#output\_pubsub\_dead\_letter\_topic\_names) | Per-service dead letter PubSub topic names |
| <a name="output_pubsub_subscription_names"></a> [pubsub\_subscription\_names](#output\_pubsub\_subscription\_names) | Names of Pub/Sub subscriptions for event processing |
| <a name="output_pubsub_topic_name"></a> [pubsub\_topic\_name](#output\_pubsub\_topic\_name) | Name of the main PubSub topic for activity events |
| <a name="output_resource_names"></a> [resource\_names](#output\_resource\_names) | Map of all resource names for easy reference |
| <a name="output_runtime_service_account_names"></a> [runtime\_service\_account\_names](#output\_runtime\_service\_account\_names) | Static-key map of runtime service account resource names that deploy CI must actAs (excludes non-runtime accounts such as infisical\_sync) |
| <a name="output_service_accounts"></a> [service\_accounts](#output\_service\_accounts) | Service account emails for each service |
| <a name="output_service_names"></a> [service\_names](#output\_service\_names) | Names of deployed services and jobs (Cloud Run) |
<!-- END_TF_DOCS -->

## Related

- [Terraform README](../../README.md) - Module versioning and tagging workflow
- [Bootstrap Guide](../../../docs/guides/bootstrap.md) - Initial environment setup
- [Deployment Guide](../../../docs/guides/deployment.md) - Deployment procedures
- [GitHub Actions WIF Module](../github-actions-wif/README.md) - CI/CD authentication
