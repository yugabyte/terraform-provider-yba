# Copyright 2026 YugabyteDB, Inc.
# SPDX-License-Identifier: MPL-2.0
#
# How the acceptance-test workflows sign in to Azure, with no secret. GitHub signs
# a token for the job, and Entra ID exchanges it for a session of the managed
# identity below. The identity opens the Bastion tunnel to the YBA VM and creates
# the load balancers of TestAccLong_UniverseLoadBalancerConfig_Azure. YBA uses its
# own identity (iam.tf).

resource "azurerm_user_assigned_identity" "github" {
  name                = "${var.prefix}-github"
  location            = azurerm_resource_group.main.location
  resource_group_name = azurerm_resource_group.main.name
  tags                = var.tags
}

# Azure matches the subject exactly, and a branch run and a pull request run have
# different subjects unless the job names an environment. Both workflows name
# `acctest`.
resource "azurerm_federated_identity_credential" "github" {
  name                      = "github-acctest"
  user_assigned_identity_id = azurerm_user_assigned_identity.github.id
  issuer                    = "https://token.actions.githubusercontent.com"
  audience                  = ["api://AzureADTokenExchange"]
  subject                   = "repo:yugabyte/terraform-provider-yba:environment:acctest"
}

# Reader covers the VM, its NIC and the Bastion host, which `az network bastion
# tunnel` reads. Network Contributor covers the load balancers.
resource "azurerm_role_assignment" "github" {
  for_each = toset(["Reader", "Network Contributor"])

  scope                = azurerm_resource_group.main.id
  role_definition_name = each.value
  principal_id         = azurerm_user_assigned_identity.github.principal_id
  principal_type       = "ServicePrincipal"
}
