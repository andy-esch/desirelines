#!/usr/bin/env bash

# Create the custom IAM roles that deploys grant. Only a project owner can do this:
# ci-deploy can't create roles. A role gives nobody access until a deploy grants it.
# Safe to re-run; bootstrap-environment.sh runs it too.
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

create_or_update_role() {
  local role_id="$1" title="$2" description="$3" permissions="$4"
  local args=(
    --project="$PROJECT_ID"
    --title="$title"
    --description="$description"
    --permissions="$permissions"
    --stage=GA
    --quiet
  )

  echo "🔐 Preparing the $role_id role in $PROJECT_ID..."
  if gcloud iam roles describe "$role_id" --project="$PROJECT_ID" >/dev/null 2>&1; then
    gcloud iam roles update "$role_id" "${args[@]}" >/dev/null
    echo "✅ Role already existed and matches this script"
  else
    gcloud iam roles create "$role_id" "${args[@]}" >/dev/null
    echo "✅ Role created"
  fi
}

# For ci-deploy, to manage google_identity_platform_config. The predefined roles that can
# change it can also delete users and read the password hash key, which Terraform would
# store in its state.
create_or_update_role identityPlatformConfigEditor "Identity Platform Config Editor" \
  "Read and change the sign-in configuration. No access to users, client secrets or password hash keys." \
  "firebaseauth.configs.get,firebaseauth.configs.update"

# For the gateway, to put a sign-in link in our own email. The predefined roles that can
# do this can also read, change and delete logins. This permission covers every kind of
# login link, including password reset and address change, so treat it as full sign-in power.
create_or_update_role signInLinkSender "Sign-In Link Sender" \
  "Make email links for logins: sign-in, password reset and address change. No access to list logins or read the sign-in configuration." \
  "firebaseauth.users.sendEmail"
