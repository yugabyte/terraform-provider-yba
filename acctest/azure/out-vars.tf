# Copyright 2026 YugabyteDB, Inc.
# SPDX-License-Identifier: MPL-2.0
#
# The acceptance-test env as KEY='value' lines, ready to source into a shell.
# Holds the base topology (TF_VAR_AZURE_*) and the YBA endpoint
# (TF_VAR_AZURE_YBA_HOST/TF_VAR_AZURE_YBA_API_KEY). `make -C acctest env` sources
# every fixture's test_env into the single, gitignored `env` file; CI writes that
# file back from the ACCTEST_ENV secret and sources it the same way.
#
# The yba_azure_provider resource takes the VNet and subnet by *name* (not full
# resource ID) — see internal/provider/azure/resource_azure_provider.go ("Virtual
# network name", "Subnet for this zone") — so the VNet/subnet vars are names. The
# subscription/RG/tenant/client values are what YBA uses to authenticate the SP.
#
# The YBA endpoint is tunnel-local: the VM has no public address. with-yba-tunnel.sh
# opens the tunnel with the same service principal and AZURE_YBA_SSH_*.

locals {
  backup_location = "https://${azurerm_storage_account.backups.name}.blob.core.windows.net/${azurerm_storage_container.backups.name}"

  test_env = <<-EOT
    TF_VAR_AZURE_SUBSCRIPTION_ID='${var.azure_subscription_id}'
    TF_VAR_AZURE_TENANT_ID='${var.azure_tenant_id}'
    TF_VAR_AZURE_RG='${azurerm_resource_group.main.name}'
    TF_VAR_AZURE_CLIENT_ID='${azuread_application.yba.client_id}'
    TF_VAR_AZURE_CLIENT_SECRET='${azuread_service_principal_password.yba.value}'
    TF_VAR_AZURE_NETWORK_SUBSCRIPTION_ID='${var.azure_subscription_id}'
    TF_VAR_AZURE_NETWORK_RG='${azurerm_resource_group.main.name}'
    TF_VAR_AZURE_VNET_ID='${azurerm_virtual_network.main.name}'
    TF_VAR_AZURE_SUBNET_ID='${azurerm_subnet.ybdb[0].name}'
    TF_VAR_AZURE_SUBNET_ID_1='${azurerm_subnet.ybdb[0].name}'
    TF_VAR_AZURE_SUBNET_ID_2='${azurerm_subnet.ybdb[1].name}'
    TF_VAR_AZURE_SUBNET_ID_3='${azurerm_subnet.ybdb[2].name}'
    TF_VAR_AZURE_BACKUP_LOCATION='${local.backup_location}'
    TF_VAR_AZURE_SAS_TOKEN='${data.azurerm_storage_account_sas.backups.sas}'
    TF_VAR_AZURE_EAR_VAULT_URL='${azurerm_key_vault.ear.vault_uri}'
    TF_VAR_AZURE_EAR_KEY_NAME='${azurerm_key_vault_key.ear.name}'
    TF_VAR_AZURE_YBA_IDENTITY_CLIENT_ID='${azurerm_user_assigned_identity.yba.client_id}'
    TF_VAR_AZURE_YBA_HOST='${local.yba_api_host}'
    TF_VAR_AZURE_YBA_API_KEY='${yba_customer_resource.customer.api_token}'
    AZURE_YBA_SSH_USER='${var.yba_admin_user}'
    AZURE_YBA_SSH_PRIVATE_KEY_B64='${base64encode(tls_private_key.yba.private_key_openssh)}'
    AZURE_SUBSCRIPTION_ID='${var.azure_subscription_id}'
    AZURE_TENANT_ID='${var.azure_tenant_id}'
    AZURE_RG='${azurerm_resource_group.main.name}'
    AZURE_CLIENT_ID='${azuread_application.yba.client_id}'
    AZURE_CLIENT_SECRET='${azuread_service_principal_password.yba.value}'
  EOT
}

# The acceptance-test env, read at run time by `make -C acctest env`.
output "test_env" {
  description = "Acceptance-test env (TF_VAR_AZURE_*) as KEY='value' lines."
  value       = local.test_env
  sensitive   = true # contains AZURE_CLIENT_SECRET, AZURE_SAS_TOKEN, the YBA API key and the YBA VM SSH key
}

output "yba_url" {
  description = "YBA UI/API endpoint; reachable only while a tunnel is up (acctest/with-yba-tunnel.sh)."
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

# with-yba-tunnel.sh -s azure reads it to open the tunnel during an apply or a
# destroy, before there is an acctest/env.
output "yba_ssh_private_key_b64" {
  description = "Private SSH key of the YBA VM, base64-encoded."
  value       = base64encode(tls_private_key.yba.private_key_openssh)
  sensitive   = true
}
