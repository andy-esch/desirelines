# Make gcloud impersonate the Terraform service account (Terraform itself ignores this)
auth-impersonate:
    @current_project=$(gcloud config get-value project); \
    echo "🔑 Impersonating terraform-desirelines@$current_project.iam.gserviceaccount.com..."; \
    gcloud config set auth/impersonate_service_account terraform-desirelines@$current_project.iam.gserviceaccount.com

# Stop impersonation
auth-stop:
    @echo "🔑 Stopping impersonation..."
    gcloud config unset auth/impersonate_service_account

# Check auth status
auth-status:
    @echo "🔍 Current authentication status:"
    @echo "Active account: $(gcloud config get-value account)"
    @echo "Impersonating: $(gcloud config get-value auth/impersonate_service_account)"

# Webhook Management (create, view, delete)
webhook action env:
    ./scripts/ops/webhook-management.sh {{action}} {{env}}

# DLQ redrive (service: postgres-writer, deletion-service, account-deletion, activity-rows, activity-rows-guarded). Dry run unless --execute
dlq-replay service env *flags:
    ./scripts/ops/dlq-replay.sh {{service}} {{env}} {{flags}}

# Show or change the bot check on emailed sign-in links: --set OFF|AUDIT|ENFORCE
email-bot-check env *flags:
    @PYTHONPATH=scripts python3 -m ops.email_bot_check {{env}} {{flags}}

# Build and Publish Docker images (tag: optional git sha)
build-publish tag='':
    ./scripts/ops/deploy/build-and-publish.sh {{tag}}
