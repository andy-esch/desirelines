# Format all Terraform files recursively
tf-fmt:
    @echo "🎨 Formatting all Terraform files..."
    terraform fmt -recursive terraform/

# Validate Terraform configuration for environment
tf-validate env:
    @echo "🔍 Validating Terraform in {{env}}..."
    cd terraform/environments/{{env}} && terraform init -backend=false && terraform validate

# Validate ALL Terraform configurations (artifacts environment + modules)
tf-validate-all:
    just tf-validate artifacts
    @echo "🔍 Validating modules..."
    (cd terraform/modules/desirelines && terraform init -backend=false && terraform validate)
    (cd terraform/modules/github-actions-wif && terraform init -backend=false && terraform validate)
    @echo "✅ All Terraform configurations are valid!"

# Test module contracts and table lifecycle plans without cloud credentials
tf-test:
    terraform -chdir=terraform/modules/desirelines init -backend=false -lockfile=readonly
    terraform -chdir=terraform/modules/desirelines test
    terraform -chdir=terraform/modules/github-actions-wif init -backend=false -lockfile=readonly
    terraform -chdir=terraform/modules/github-actions-wif test
    python3 scripts/ci/activity_table_lifecycle.py

# Lint Terraform files with TFLint
tf-lint:
    @echo "🔍 Linting Terraform files..."
    (cd terraform/modules/desirelines && tflint --init --config=../../.tflint.hcl && tflint --config=../../.tflint.hcl)
    (cd terraform/modules/github-actions-wif && tflint --init --config=../../.tflint.hcl && tflint --config=../../.tflint.hcl)
    (cd terraform/environments/artifacts && tflint --init --config=../../.tflint.hcl && tflint --config=../../.tflint.hcl)
    @echo "✅ All Terraform files pass linting!"

# Generate Terraform module documentation
tf-docs:
    @echo "📝 Generating Terraform docs..."
    terraform-docs --config terraform/.terraform-docs.yml terraform/modules/desirelines
    terraform-docs --config terraform/.terraform-docs.yml terraform/modules/github-actions-wif
    @echo "✅ Terraform docs generated!"
