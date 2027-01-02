# Setup Scripts

Scripts for bootstrapping the environment.

- `bootstrap-environment.sh`: Prepare a GCP project for Terraform. See the
  [bootstrap guide](../../../docs/guides/bootstrap.md).
- `bootstrap-terraform-sa.sh`: Create or reconcile the Terraform service account
  and its least-privilege project IAM roles.
- `bootstrap-custom-roles.sh`: Create or update the custom IAM roles that
  `ci-deploy` needs. Run it alone on an environment that already exists.
- `setup-local.sh`: Local development setup.
