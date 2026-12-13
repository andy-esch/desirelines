#!/usr/bin/env bash

# Create the Terraform service account, grant its roles and let the current gcloud
# user impersonate it. Safe to re-run; bootstrap-environment.sh runs it too.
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
if gcloud iam service-accounts describe "$SA_EMAIL" >/dev/null 2>&1; then
  echo "   Already exists"
else
  gcloud iam service-accounts create "$SA_NAME" \
    --display-name="Terraform Desirelines $ENV_NAME Environment" \
    --description="Service account for managing Terraform infrastructure in $ENV_NAME environment"
fi

echo "🔐 Granting IAM roles..."
for role in \
  "roles/artifactregistry.admin" \
  "roles/bigquery.admin" \
  "roles/cloudfunctions.admin" \
  "roles/pubsub.admin" \
  "roles/iam.serviceAccountAdmin" \
  "roles/resourcemanager.projectIamAdmin" \
  "roles/storage.admin" \
  "roles/editor" \
  "roles/secretmanager.admin"; do
  echo "   Adding role: $role"
  # A deployed project has a conditional binding, and gcloud then needs --condition.
  gcloud projects add-iam-policy-binding "$PROJECT_ID" \
    --member="serviceAccount:$SA_EMAIL" \
    --role="$role" --condition=None
done

CURRENT_USER=$(gcloud config get-value account)
echo "🔐 Letting $CURRENT_USER impersonate the service account..."
for role in "roles/iam.serviceAccountTokenCreator" "roles/iam.serviceAccountUser"; do
  gcloud iam service-accounts add-iam-policy-binding "$SA_EMAIL" \
    --member="user:$CURRENT_USER" \
    --role="$role"
done

echo "✅ Terraform service account ready: $SA_EMAIL"
