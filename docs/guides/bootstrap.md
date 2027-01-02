# Environment Bootstrap Guide

This guide shows how to bootstrap a complete desirelines environment (dev or prod) from scratch.

## Prerequisites

1. **Create GCP project** (manual):

   ```bash
   gcloud projects create desirelines-dev  # or desirelines-prod
   ```

2. **Enable billing** (manual):
   - Go to <https://console.cloud.google.com/billing>
   - Link the project to your billing account

3. **Set up Infisical** (manual):
   - Ensure you have access to the Desirelines Infisical project
   - Install the CLI: `brew install infisical/tap/infisical`
   - Log in: `infisical login`
   - Populate secrets in `/backend/secrets` and config in `/backend/config` for your environment
   - After `terraform apply` creates `infisical-sync` and the `INFISICAL_*` secret containers, configure GCP Secret Manager sync in the Infisical dashboard
   - See [secrets.md](./secrets.md) for details

4. **Sign in to Google Cloud** (manual):

   ```bash
   gcloud config set project desirelines-dev
   gcloud auth application-default login  # used by Terraform
   ```

## Bootstrap the Project

```bash
./scripts/ops/setup/bootstrap-environment.sh dev
```

The script will:

1. Validate prerequisites (project exists, billing enabled)
2. Create the Terraform service account and grant its permissions
3. Create the [custom role](#custom-roles) that deploys need
4. Create the Terraform state bucket, running Terraform as that service account.
   For prod, Terraform shows its plan and waits for you to type `yes`.

Then publish the images and deploy everything else:

```bash
just build-publish

# From the desirelines-deploy repo
cd desirelines-deploy/environments/dev
terraform init
infisical run --env=dev --path=/ci/deploy -- terraform apply
```

## Upgrade to Identity Platform (Optional)

Only the [bot check](../architecture/authentication.md#bot-check) for email sign-in needs this. In the
Firebase console, open **Authentication** and choose the upgrade. Do this once per project.
It changes how Authentication is billed, so set a budget alert first, and treat it as
permanent. Then [turn on the check](operations.md#change-the-email-bot-check).

## Close New Sign-ups (Optional)

Do this before you turn on email sign-in, so that strangers can't create logins. In an environment that
already has people, first create any new login they need, such as for an
[account move](activity-connection-registry.md#move-an-account). It needs the upgrade above. See [how it works](../architecture/authentication.md#new-sign-ups).

1. Check that the environment has its [custom role](#custom-roles).
2. In the deploy repo, grant that role to `ci-deploy` and apply it.
3. In a second deploy change, import the configuration as
   `google_identity_platform_config.sign_ups[0]` and set `protect_sign_ups = true`. The plan should change only
   sign-ups and the log, and add two log metrics and two alert policies. Creating the policies can fail with
   "Cannot find metric" until Google registers the new metrics. The deploy retries once. If that fails
   too, run it again.
4. Delete the import block in another deploy change. If it stays, every plan fails once
   `protect_sign_ups` is turned off.
5. Check that an existing email login and an existing Strava login can both still sign in. If either can't, set
   `allow_new_sign_ups = true`.
6. Test the alert. Turn on "Enable create (sign-up)" in the Identity Platform settings, sign in with a new
   address, then turn it off and delete that login. The alert can take ten minutes.

## Custom Roles

Deploys run as `ci-deploy`, which can't create IAM roles. The bootstrap script makes the
custom role it needs, `identityPlatformConfigEditor`. An environment bootstrapped before the
script did this, or after the role changes, needs a project owner to run:

```bash
./scripts/ops/setup/bootstrap-custom-roles.sh dev
```

It is safe to repeat. The role gives nobody access until the deploy repo grants it.

## What Gets Created

### Infrastructure

- **BigQuery datasets**: Raw activities (analytics/archival)
- **PubSub topics**: Activity processing pipeline with dead letter queues
- **Cloud Run services**: dispatcher, api-gateway, postgres-writer, deletion-service
- **Firestore database**: User configuration storage (goals, annotations)
- **Firebase Hosting**: Web frontend hosting with custom domain (prod)
- **Secret Manager**: Secret containers (values synced from Infisical)
- **Cloud Storage**: Terraform state bucket
- **Monitoring**: Dashboard and alert policies for DLQ, errors, latency

### Service Accounts

- **terraform-desirelines**: For infrastructure management
- **Dedicated service account per Cloud Run service** (dispatcher, api-gateway, postgres-writer, deletion-service)
- **infisical-sync**: For Infisical to sync secrets to GCP

## Updating the Environment

Merging to main deploys to dev. For prod and manual recovery, see the
[deployment guide](./deployment.md).

## Troubleshooting

### Common Issues

1. **"Project not found"**
   - Ensure project exists: `gcloud projects list`
   - Check you have access: `gcloud projects describe desirelines-dev`

2. **"Billing not enabled"**
   - Enable billing in console: <https://console.cloud.google.com/billing>

3. **Secrets not found**
   - Verify Infisical sync is configured and working
   - Check secrets exist: `gcloud secrets list --project=desirelines-dev`
   - See [secrets.md](./secrets.md) for setup instructions

4. **Permission errors while creating the state bucket**
   - The permissions the script has just granted usually take a few minutes to apply
   - Wait, then run the script again. It is safe to repeat.

## Environment Cleanup

```bash
# From the desirelines-deploy repo
cd desirelines-deploy/environments/dev
infisical run --env=dev --path=/ci/deploy -- terraform destroy
```

This fails until you remove the protection on some resources. Look for
`prevent_destroy` and `deletion_protection` in
[the module](../../terraform/modules/desirelines/).

It also deletes the Secret Manager secrets, though their values stay in Infisical. The
state bucket and the Terraform service account come from the bootstrap script, so they
remain.

## Related

- [secrets.md](./secrets.md) - Secrets management with Infisical
- [deployment.md](./deployment.md) - Deployment procedures
