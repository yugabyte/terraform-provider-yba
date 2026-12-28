# Copyright 2026 YugabyteDB, Inc.
# SPDX-License-Identifier: MPL-2.0
#
# Per-cloud acceptance-test fixtures, run from this directory:
#   make apply-gcp     # apply the <cloud> fixture (VPC, IAM, YBA VM + install)
#   make env           # write the test env from fixture state
#   make destroy-gcp   # destroy the fixture
# The repo-root `make acctest` runs the test suite against these.

# Build and install the dev yba provider (delegates to the repo-root Makefile).
# The fixtures install YBA through it, so terraform needs it on PATH first.
.PHONY: install
install:
	@$(MAKE) -C .. install

# Log in to GCP, Azure and AWS for the byoc-dev project (idempotent).
.PHONY: auth
auth:
	@./auth.sh

# Keep terraform's cached state/lock around between runs (don't auto-delete).
.PRECIOUS: %/.terraform %/.terraform/terraform.tfstate

# Create the per-cloud terraform working directory (0700, it holds state cache).
%/.terraform:
	install -d -m 700 $@

# Run `terraform init` for a cloud, cached: re-runs only when providers.tf
# changes (not the lock file, which init itself rewrites).
%/.terraform/terraform.tfstate: %/providers.tf | %/.terraform install
	@echo "Initializing $* fixture"
	terraform -chdir=$* init -input=false -reconfigure

# Convenience alias: `make init-gcp` ensures the gcp working dir is initialized.
init-%: %/.terraform/terraform.tfstate ;

# Apply a cloud fixture: VPC, IAM, the YBA VM and its install. Run once, then
# reuse across many test runs. State lives in GCS (gs://tf-acctest-tfstate).
apply-%: init-%
	@echo "Applying $* fixture (creates real cloud + YBA resources)"
	terraform -chdir=$* apply -auto-approve

# Tear down a cloud fixture and everything it created.
destroy-%: init-%
	@echo "Destroying $* fixture"
	terraform -chdir=$* destroy # -auto-approve

# gcp overrides: the standing YBA accepts no direct ingress, so apply/destroy
# run under the tunnel script (-s gcp adds the SSH leg the installer and yba-ctl
# clean need), which waits for the API leg but proceeds on a fresh bootstrap.
# Uses your gcloud login (no SA key exists yet on first apply — hence the auth
# prerequisite): needs roles/iap.tunnelResourceAccessor or owner.
apply-gcp: auth init-gcp
	@echo "Applying gcp fixture (creates real cloud + YBA resources)"
	./with-yba-tunnel.sh -s gcp terraform -chdir=gcp apply -auto-approve

destroy-gcp: auth init-gcp
	@echo "Destroying gcp fixture"
	./with-yba-tunnel.sh -s gcp terraform -chdir=gcp destroy # -auto-approve

# aws and azure overrides: same, but these tunnels are SSH connections, so the
# VM's key must exist before the apply that creates the VM. ssh-key-% creates it
# (and its output) alone. Uses your aws and az logins.
ssh-key-%: init-%
	terraform -chdir=$* apply -auto-approve -target=tls_private_key.yba

apply-aws apply-azure: apply-%: auth init-% ssh-key-%
	@echo "Applying $* fixture (creates real cloud + YBA resources)"
	./with-yba-tunnel.sh -s $* terraform -chdir=$* apply -auto-approve

destroy-aws destroy-azure: destroy-%: auth init-% ssh-key-%
	@echo "Destroying $* fixture"
	./with-yba-tunnel.sh -s $* terraform -chdir=$* destroy # -auto-approve

# Write the test env (TF_VAR_*, plus YBA_HOST/YBA_API_KEY for the shared client)
# into the gitignored, 0600 `env` file. Concatenates each fixture's test_env
# output: gcp supplies the standing YBA endpoint and TF_VAR_GCP_*; azure supplies
# TF_VAR_AZURE_*; aws supplies TF_VAR_AWS_*/TF_VAR_S3_*. Each also exports the
# endpoint of its own YBA. Only gcp is required: azure, aws and oci
# (TF_VAR_OCI_*) are included once `make apply-<cloud>` has produced their
# test_env output, and their tests skip until then.
env: auth init-gcp init-azure init-aws init-oci
	@echo "Generating '$@' file from the Terraform state"
	@umask 077; : > $@; \
	for c in gcp $$(for o in azure aws oci; do \
		terraform -chdir=$$o output -raw test_env >/dev/null 2>&1 && echo $$o; \
	done); do \
		terraform -chdir=$$c output -raw test_env >> $@; \
		printf '\n' >> $@; \
	done
	@echo "Generated '$@' file"

# Publish the env to a single GitHub Actions secret (ACCTEST_ENV) for CI, and
# the names CI signs in to each cloud with to repository variables. Those are not
# secrets. A cloud whose fixture is not applied is left out. oci always is: its env
# holds a static API key, and its YBA accepts only the operator's addresses.
.PHONY: push-github-secrets
push-github-secrets: env
	@echo "Pushing env to GitHub secret ACCTEST_ENV"
	@for c in gcp azure aws; do \
		terraform -chdir=$$c output -raw test_env 2>/dev/null && printf '\n'; \
	done | gh secret set ACCTEST_ENV
	@set -e; \
	push() { \
		v=$$(terraform -chdir=$$2 output -raw $$3 2>/dev/null) || \
			{ echo "Skipping GitHub variable $$1: no $$2 fixture"; return 0; }; \
		echo "Pushing GitHub variable $$1"; \
		gh variable set $$1 --body "$$v"; \
	}; \
	push GCP_WORKLOAD_IDENTITY_PROVIDER gcp github_workload_identity_provider; \
	push AWS_ACCTEST_ROLE_ARN aws github_role_arn; \
	push AZURE_ACCTEST_CLIENT_ID azure github_client_id; \
	push AZURE_ACCTEST_TENANT_ID azure tenant_id; \
	push AZURE_ACCTEST_SUBSCRIPTION_ID azure subscription_id
