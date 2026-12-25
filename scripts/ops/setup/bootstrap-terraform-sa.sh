#!/usr/bin/env bash

# Create the Terraform service account, grant its least-privilege project roles,
# prune retired broad/unused roles, and let the current gcloud user impersonate
# it. Safe to re-run; bootstrap-environment.sh runs it too.
# Usage: ./scripts/ops/setup/bootstrap-terraform-sa.sh <environment>
# Example: ./scripts/ops/setup/bootstrap-terraform-sa.sh dev

set -euo pipefail

ENV_NAME="${1:-}"
if [[ -z "$ENV_NAME" ]]; then
  echo "❌ Error: Environment name required"
  echo "Usage: $0 <environment>"
  echo "Example: $0 dev"
  exit 1
fi

if [[ ! "$ENV_NAME" =~ ^(dev|prod|local)$ ]]; then
  echo "❌ Error: Environment must be 'dev', 'prod', or 'local'"
  exit 1
fi

PROJECT_ID="desirelines-$ENV_NAME"
SA_NAME="terraform-desirelines"
SA_EMAIL="$SA_NAME@$PROJECT_ID.iam.gserviceaccount.com"

# Minimum predefined roles required to apply terraform/setup-remote-state.tf,
# terraform/modules/desirelines, and terraform/modules/github-actions-wif from
# scratch without primitive roles/editor (which grants 6,400+ permissions
# including cloudtrace.traces.get).
#
# Resource-to-role mapping (each entry corresponds to managed TF resources):
# - roles/storage.admin                  : state bucket (setup-remote-state.tf) + GCS backend
# - roles/serviceusage.serviceUsageAdmin : API enablement (google_project_service)
# - roles/iam.serviceAccountAdmin        : service accounts + per-SA IAM bindings
# - roles/iam.serviceAccountUser         : actAs runtime SAs on Cloud Run, Scheduler, Pub/Sub push
# - roles/iam.workloadIdentityPoolAdmin  : GitHub Actions WIF pools and OIDC providers
# - roles/resourcemanager.projectIamAdmin: project IAM bindings + data.google_project
# - roles/run.admin                      : Cloud Run v2 services, jobs, and invoker IAM
# - roles/bigquery.admin                 : BigQuery datasets, tables, and IAM bindings
# - roles/pubsub.admin                   : Pub/Sub topics, schemas, subscriptions, and IAM
# - roles/secretmanager.admin            : INFISICAL_* secret containers + per-secret setIamPolicy
# - roles/datastore.admin                : Firestore database lifecycle (narrower than datastore.owner)
# - roles/firebase.editor                : Firebase web app (firebase.clients.create) + Hosting sites/domains
# - roles/cloudscheduler.admin           : Cloud Scheduler readiness probe jobs
# - roles/monitoring.admin               : alert policies, dashboards, SLOs, services, uptime checks
# - roles/logging.configWriter           : log-based metrics and _Default sink exclusions
REQUIRED_ROLES=(
  "roles/storage.admin"
  "roles/serviceusage.serviceUsageAdmin"
  "roles/iam.serviceAccountAdmin"
  "roles/iam.serviceAccountUser"
  "roles/iam.workloadIdentityPoolAdmin"
  "roles/resourcemanager.projectIamAdmin"
  "roles/run.admin"
  "roles/bigquery.admin"
  "roles/pubsub.admin"
  "roles/secretmanager.admin"
  "roles/datastore.admin"
  "roles/firebase.editor"
  "roles/cloudscheduler.admin"
  "roles/monitoring.admin"
  "roles/logging.configWriter"
)

# Roles previously granted on older environments that are now unused or replaced:
# - roles/editor                     : primitive over-grant replaced by scoped roles above
# - roles/cloudfunctions.admin       : retired (all services run on Cloud Run v2)
# - roles/artifactregistry.admin     : unused here (images live in the shared artifacts project)
# - roles/secretmanager.secretAccessor: redundant with roles/secretmanager.admin
RETIRED_ROLES=(
  "roles/editor"
  "roles/cloudfunctions.admin"
  "roles/artifactregistry.admin"
  "roles/secretmanager.secretAccessor"
)

echo "🚀 Bootstrapping Terraform Service Account for $ENV_NAME environment"
echo "   Project: $PROJECT_ID"
echo "   Service Account: $SA_EMAIL"

# Verify we're in the correct project
CURRENT_PROJECT=$(gcloud config get-value project)
if [[ "$CURRENT_PROJECT" != "$PROJECT_ID" ]]; then
  echo "❌ Error: Current gcloud project ($CURRENT_PROJECT) doesn't match expected ($PROJECT_ID)"
  echo "   Run: gcloud config set project $PROJECT_ID"
  exit 1
fi

echo "📝 Creating service account..."
if gcloud iam service-accounts describe "$SA_EMAIL" --project="$PROJECT_ID" >/dev/null 2>&1; then
  echo "   Already exists"
else
  gcloud iam service-accounts create "$SA_NAME" \
    --project="$PROJECT_ID" \
    --display-name="Terraform Desirelines $ENV_NAME Environment" \
    --description="Service account for managing Terraform infrastructure in $ENV_NAME environment" \
    --quiet
fi

echo "🔐 Granting scoped IAM roles..."
for role in "${REQUIRED_ROLES[@]}"; do
  echo "   Adding role: $role"
  # A deployed project has conditional bindings, so gcloud requires --condition.
  gcloud projects add-iam-policy-binding "$PROJECT_ID" \
    --member="serviceAccount:$SA_EMAIL" \
    --role="$role" --condition=None --quiet >/dev/null
done

# Prune retired unconditional roles only after scoped replacements are in place
# so re-running on an existing environment has zero permission gap.
CURRENT_ROLES=$(gcloud projects get-iam-policy "$PROJECT_ID" \
  --flatten="bindings[].members" \
  --filter="bindings.members=\"serviceAccount:$SA_EMAIL\" AND -bindings.condition:*" \
  --format="value(bindings.role)")

for role in "${RETIRED_ROLES[@]}"; do
  if grep -Fxq "$role" <<<"$CURRENT_ROLES"; then
    echo "   Removing retired role: $role"
    gcloud projects remove-iam-policy-binding "$PROJECT_ID" \
      --member="serviceAccount:$SA_EMAIL" \
      --role="$role" --condition=None --quiet >/dev/null
  fi
done

CURRENT_USER=$(gcloud config get-value account)
echo "🔐 Letting $CURRENT_USER impersonate the service account..."
for role in "roles/iam.serviceAccountTokenCreator" "roles/iam.serviceAccountUser"; do
  gcloud iam service-accounts add-iam-policy-binding "$SA_EMAIL" \
    --project="$PROJECT_ID" \
    --member="user:$CURRENT_USER" \
    --role="$role" --quiet >/dev/null
done

echo "✅ Terraform service account ready: $SA_EMAIL"
