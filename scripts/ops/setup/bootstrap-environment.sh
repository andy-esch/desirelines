#!/usr/bin/env bash

# Bootstrap a GCP project for Terraform: APIs, the Terraform service account, custom
# roles and the state bucket. The desirelines-deploy repo deploys everything else.
# Prerequisites: Set your gcloud project to match the environment first
# Usage:
#   gcloud config set project desirelines-<environment>
#   ./scripts/ops/setup/bootstrap-environment.sh <environment>
# Example:
#   gcloud config set project desirelines-dev
#   ./scripts/ops/setup/bootstrap-environment.sh dev

set -euo pipefail

# Default expansion keeps `set -u` from short-circuiting before the
# helpful usage message below when no argument is supplied.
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

echo "🚀 Bootstrapping $ENV_NAME environment for desirelines"
echo "   Project: $PROJECT_ID"
echo ""

# =============================================================================
# Step 1: Validate Prerequisites
# =============================================================================
echo "1️⃣ Validating prerequisites..."

# Check if project exists and we can access it
if ! gcloud projects describe "$PROJECT_ID" >/dev/null 2>&1; then
  echo "❌ Error: Project $PROJECT_ID does not exist or you don't have access"
  echo "   Please create the project first: gcloud projects create $PROJECT_ID"
  exit 1
fi

# Validate current project matches requested environment
CURRENT_PROJECT=$(gcloud config get-value project 2>/dev/null)
if [[ "$CURRENT_PROJECT" != "$PROJECT_ID" ]]; then
  echo "❌ Error: Current gcloud project ($CURRENT_PROJECT) doesn't match requested environment ($ENV_NAME)"
  echo "   Please switch to the correct project first:"
  echo "   gcloud config set project $PROJECT_ID"
  echo ""
  echo "   Then run this script again:"
  echo "   $0 $ENV_NAME"
  exit 1
fi

echo "✅ Current project ($CURRENT_PROJECT) matches requested environment ($ENV_NAME)"

# Check billing
if ! gcloud billing projects describe "$PROJECT_ID" >/dev/null 2>&1; then
  echo "❌ Error: Billing not enabled for $PROJECT_ID"
  echo "   Please enable billing: https://console.cloud.google.com/billing"
  exit 1
fi

echo "✅ Prerequisites validated"

# =============================================================================
# Step 2: Enable APIs and create the Terraform service account
# =============================================================================
echo ""
echo "2️⃣ Enabling APIs and creating the Terraform service account..."

# Terraform needs iamcredentials to impersonate the service account.
gcloud services enable \
  iam.googleapis.com \
  iamcredentials.googleapis.com \
  cloudresourcemanager.googleapis.com \
  artifactregistry.googleapis.com \
  run.googleapis.com \
  pubsub.googleapis.com \
  bigquery.googleapis.com \
  secretmanager.googleapis.com \
  storage.googleapis.com \
  --quiet

"$(dirname "${BASH_SOURCE[0]}")/bootstrap-terraform-sa.sh" "$ENV_NAME"
"$(dirname "${BASH_SOURCE[0]}")/bootstrap-custom-roles.sh" "$ENV_NAME"

# =============================================================================
# Step 3: Create the state bucket
# =============================================================================
echo ""
echo "3️⃣ Creating the Terraform state bucket..."

# Terraform uses application default credentials and ignores the impersonation that
# `just auth-impersonate` sets for gcloud. With this variable it acts as the service
# account or fails, so it can't create resources under a personal account.
export GOOGLE_IMPERSONATE_SERVICE_ACCOUNT="$SA_EMAIL"
if ! gcloud auth application-default print-access-token >/dev/null 2>&1; then
  echo "❌ Error: Terraform needs application default credentials"
  echo "   Run: gcloud auth application-default login"
  exit 1
fi
echo "   ✅ Terraform will run as $SA_EMAIL"

APPLY_ARGS=(-var="gcp_project_id=$PROJECT_ID")
if [ "$ENV_NAME" != "prod" ]; then
  # Prod omits this, so Terraform shows its plan and waits for a typed "yes".
  APPLY_ARGS+=(-auto-approve)
fi
cd terraform
terraform init
terraform apply "${APPLY_ARGS[@]}"
cd ..

echo "✅ Terraform state bucket created"

# =============================================================================
# Summary
# =============================================================================
echo ""
echo "🎉 Bootstrap complete for $ENV_NAME environment!"
echo ""
echo "📋 Summary:"
echo "   Project: $PROJECT_ID"
echo "   Terraform SA: $SA_EMAIL"
echo "   State bucket: $PROJECT_ID-terraform-state"
echo ""
echo "🔄 Next steps (see docs/guides/bootstrap.md):"
echo "   1. Populate Infisical secrets and config for $ENV_NAME"
echo "   2. Build and publish images: just build-publish"
echo "   3. Deploy the infrastructure from the desirelines-deploy repo, then configure Infisical sync to GCP"
