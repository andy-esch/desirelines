#!/usr/bin/env bash

# Create the custom IAM roles that the desirelines-deploy repo grants to ci-deploy.
# Only a project owner can do this: ci-deploy can't create roles. A role gives nobody
# access until the deploy repo grants it. Safe to re-run; bootstrap-environment.sh
# runs it too.
# Usage: ./scripts/ops/setup/bootstrap-custom-roles.sh <environment>
# Example: ./scripts/ops/setup/bootstrap-custom-roles.sh dev

set -euo pipefail

ENV_NAME="${1:-}"
if [[ ! "$ENV_NAME" =~ ^(dev|prod|local)$ ]]; then
  echo "❌ Error: Environment must be 'dev', 'prod', or 'local'"
  echo "Usage: $0 <environment>"
  exit 1
fi

PROJECT_ID="desirelines-$ENV_NAME"

# For google_identity_platform_config. The predefined roles that can change it can also
# delete users and read the password hash key, which Terraform would store in its state.
ROLE_ID="identityPlatformConfigEditor"
ROLE_ARGS=(
  --project="$PROJECT_ID"
  --title="Identity Platform Config Editor"
  --description="Read and change the sign-in configuration. No access to users, client secrets or password hash keys."
  --permissions="firebaseauth.configs.get,firebaseauth.configs.update"
  --stage=GA
  --quiet
)

echo "🔐 Preparing the $ROLE_ID role in $PROJECT_ID..."
if gcloud iam roles describe "$ROLE_ID" --project="$PROJECT_ID" >/dev/null 2>&1; then
  gcloud iam roles update "$ROLE_ID" "${ROLE_ARGS[@]}" >/dev/null
  echo "✅ Role already existed and matches this script"
else
  gcloud iam roles create "$ROLE_ID" "${ROLE_ARGS[@]}" >/dev/null
  echo "✅ Role created"
fi
