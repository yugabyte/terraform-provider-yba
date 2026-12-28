# Copyright 2026 YugabyteDB, Inc.
# SPDX-License-Identifier: MPL-2.0
#
# Backup storage account + container for the Azure storage-config acceptance
# tests. YBA reaches it as its managed identity (iam.tf).

# Storage account names are globally unique, 3-24 chars, lowercase alphanumeric
# only (no hyphens), so derive one from the de-hyphenated prefix plus a random
# suffix rather than reusing var.prefix verbatim.
resource "random_string" "storage_suffix" {
  length  = 8
  upper   = false
  special = false
}

locals {
  storage_account_name = substr(
    "${replace(var.prefix, "-", "")}${random_string.storage_suffix.result}", 0, 24
  )
}

resource "azurerm_storage_account" "backups" {
  name                     = local.storage_account_name
  resource_group_name      = azurerm_resource_group.main.name
  location                 = azurerm_resource_group.main.location
  account_tier             = "Standard"
  account_replication_type = "LRS"
  min_tls_version          = "TLS1_2"
  tags                     = var.tags

  # Terraform records the account keys in its state. This makes them useless.
  shared_access_key_enabled = false
}

resource "azurerm_storage_container" "backups" {
  name                  = "backups"
  storage_account_id    = azurerm_storage_account.backups.id
  container_access_type = "private"
}
