# Copyright 2026 YugabyteDB, Inc.
# SPDX-License-Identifier: MPL-2.0
#
# The acceptance-test env as KEY='value' lines, ready to source into a shell.
# Holds the base topology (TF_VAR_GCP_*) and the YBA endpoint. `make acctest`
# sources it; `make -C acctest push-github-secrets` publishes it (CI writes it
# back to acctest/env and sources it the same way).
#
# The YBA endpoint is exported twice. Un-prefixed YBA_HOST/YBA_API_KEY is the
# shared client read by the package init and used by the non-provider tests
# (storage-config, cloud_provider, user, customer). The prefixed
# TF_VAR_GCP_YBA_HOST/TF_VAR_GCP_YBA_API_KEY points the GCP provider tests at
# this same YBA, mirroring how aws/azure target their own fixture YBAs.
#
# Both are the tunnel-local endpoint (local.yba_api_host): the standing YBA has
# no direct ingress. Every consumer tunnels via acctest/with-yba-tunnel.sh —
# `make acctest` (CI and local) and the apply-gcp/destroy-gcp fixture targets.
#
# YBA_SSH_USER/YBA_SSH_PRIVATE_KEY_B64 let with-yba-tunnel.sh carry the API leg
# as one multiplexed SSH connection instead of per-connection IAP forwards,
# which flake under test-suite connection churn (see that script). The key is
# the fixture keypair the installer already uses (tls_private_key.yba); it
# lives in the remote state either way — this line only transports it to CI
# through the ACCTEST_ENV secret, next to the API token it already holds.
# Base64 keeps the env one line per key.
#
# There is no TF_VAR_GCP_CREDENTIALS: the fixture has no service account key.
# Tests reach GCP through YBA's host credentials, and the tests of the key path
# skip.
#
# TF_VAR_GCP_SSH_USER is the OS Login user of the YBA service account and
# TF_VAR_GCP_INSTANCE_TEMPLATE the node template that turns OS Login on (see
# ybdb.tf). Universe nodes run OS Login, so YBA logs in to them as its own
# account. TF_VAR_GCP_SERVICE_ACCOUNT is that account, which the OS image
# upgrade test attaches to the throwaway YBA VM it creates.
# TF_VAR_GCP_OS_UPGRADE_ADDRESS is the internal address reserved for that VM.
# TF_VAR_GCP_NODE_SSH_KEY_B64 is the node key already on that account's OS Login
# profile, which the tests' GCP providers register (see ybdb.tf).

locals {
  test_env = <<-EOT
    TF_VAR_GCP_PROJECT_ID='${var.gcp_project_id}'
    TF_VAR_GCP_VPC_NETWORK='${google_compute_network.main.name}'
    TF_VAR_GCP_REGION='${var.gcp_region}'
    TF_VAR_GCP_SUBNETWORK='${google_compute_subnetwork.ybdb.name}'
    TF_VAR_GCP_IMAGE='${data.google_compute_image.ybdb.self_link}'
    TF_VAR_GCP_SSH_USER='sa_${google_service_account.yba.unique_id}'
    TF_VAR_GCP_INSTANCE_TEMPLATE='${google_compute_instance_template.ybdb_node.name}'
    TF_VAR_GCP_SERVICE_ACCOUNT='${google_service_account.yba.email}'
    TF_VAR_GCP_OS_UPGRADE_ADDRESS='${google_compute_address.os_upgrade.address}'
    GCP_CI_SERVICE_ACCOUNT='${google_service_account.github.email}'
    TF_VAR_GCP_NODE_SSH_KEY_B64='${base64encode(tls_private_key.ybdb_node.private_key_pem)}'
    TF_VAR_GCP_YBA_VERSION='${var.yba_version}'
    TF_VAR_GCS_BACKUP_LOCATION='gs://${google_storage_bucket.backups.name}'
    TF_VAR_GCP_EAR_LOCATION_ID='${google_kms_key_ring.ear.location}'
    TF_VAR_GCP_EAR_KEY_RING_ID='${google_kms_key_ring.ear.name}'
    TF_VAR_GCP_EAR_CRYPTO_KEY_ID='${google_kms_crypto_key.ear.name}'
    TF_VAR_VAULT_ADDRESS='http://${google_compute_instance.vault.network_interface[0].network_ip}:8200'
    TF_VAR_VAULT_TOKEN='${random_password.vault_token.result}'
    TF_VAR_VAULT_ROLE_ID='${random_uuid.vault_role_id.result}'
    TF_VAR_VAULT_SECRET_ID='${random_password.vault_secret_id.result}'
    TF_VAR_VAULT_MOUNT_PATH='${local.vault_mount_path}'
    TF_VAR_VAULT_KEY_NAME='${local.vault_key_name}'
    TF_VAR_GCP_YBA_HOST='${local.yba_api_host}'
    TF_VAR_GCP_YBA_API_KEY='${yba_customer_resource.customer.api_token}'
    YBA_HOST='${local.yba_api_host}'
    YBA_API_KEY='${yba_customer_resource.customer.api_token}'
    YBA_SSH_USER='yugabyte'
    YBA_SSH_PRIVATE_KEY_B64='${base64encode(tls_private_key.yba.private_key_openssh)}'
  EOT
}

# The acceptance-test env, read at run time by `make acctest`.
output "test_env" {
  description = "Acceptance-test env (TF_VAR_GCP_*, YBA endpoint) as KEY='value' lines."
  value       = local.test_env
  sensitive   = true # contains the YBA API token, the YBA VM and node SSH keys and Vault credentials
}

output "yba_url" {
  description = "YBA UI/API endpoint; reachable only while an IAP tunnel is up (acctest/with-yba-tunnel.sh)."
  value       = "https://${local.yba_api_host}"
}

output "yba_username" {
  description = "Username (email) of the initial YBA superuser."
  value       = var.yba_username
}

output "yba_password" {
  description = "Password of the initial YBA superuser."
  value       = random_password.customer.result
  sensitive   = true
}


# CI signs in with it, see github.tf. Published as the
# GCP_WORKLOAD_IDENTITY_PROVIDER repository variable by
# `make -C acctest push-github-secrets`.
output "github_workload_identity_provider" {
  description = "Workload identity provider the acceptance-test workflows authenticate through"
  value       = google_iam_workload_identity_pool_provider.github.name
}
