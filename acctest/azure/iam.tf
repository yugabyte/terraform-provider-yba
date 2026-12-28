# Copyright 2026 YugabyteDB, Inc.
# SPDX-License-Identifier: MPL-2.0
#
# Identity of the Azure acceptance-test YBA: a user-assigned managed identity on
# the YBA VM (yba.tf). YBA authenticates as it for providers
# (use_managed_identity), backups (use_azure_iam) and encryption at rest. It has no
# secret, so neither the Terraform state nor the test env holds an Azure
# credential. Its permission on the key vault key is in kms.tf.

resource "azurerm_user_assigned_identity" "yba" {
  name                = "${var.prefix}-yba"
  location            = azurerm_resource_group.main.location
  resource_group_name = azurerm_resource_group.main.name
  tags                = var.tags
}

# What YBA needs to provision universe VMs (with disks and NICs) and use the
# network, in this fixture's resource group only. An organization policy denies
# the Contributor role itself to service principals.
resource "azurerm_role_assignment" "yba" {
  for_each = toset(["Reader", "Virtual Machine Contributor", "Network Contributor"])

  scope                = azurerm_resource_group.main.id
  role_definition_name = each.value
  principal_id         = azurerm_user_assigned_identity.yba.principal_id
  principal_type       = "ServicePrincipal"
}

# The roles above do not cover blob data.
resource "azurerm_role_assignment" "yba_backups" {
  scope                = azurerm_storage_account.backups.id
  role_definition_name = "Storage Blob Data Contributor"
  principal_id         = azurerm_user_assigned_identity.yba.principal_id
  principal_type       = "ServicePrincipal"
}
