# Copyright 2026 YugabyteDB, Inc.
# SPDX-License-Identifier: MPL-2.0
#
# Resource group, one VNet with four subnets for VMs (one for the YBA
# control-plane VM, three for the YBDB universe nodes YBA provisions, one per
# westus2 zone) and the Bastion subnet, and a network security group. No VM has a
# public address: egress goes through the NAT gateway, ingress through Azure
# Bastion (acctest/with-yba-tunnel.sh). One VNet means no peering needed.

# Dedicated resource group for the whole fixture.
resource "azurerm_resource_group" "main" {
  name     = "${var.prefix}-rg"
  location = var.azure_region
  tags     = var.tags
}

resource "azurerm_virtual_network" "main" {
  name                = "${var.prefix}-vnet"
  location            = azurerm_resource_group.main.location
  resource_group_name = azurerm_resource_group.main.name
  address_space       = [var.vnet_cidr]
  tags                = var.tags
}

# Subnet hosting the YBA control-plane VM.
resource "azurerm_subnet" "yba" {
  name                 = "${var.prefix}-yba"
  resource_group_name  = azurerm_resource_group.main.name
  virtual_network_name = azurerm_virtual_network.main.name
  address_prefixes     = [var.yba_subnet_cidr]

  default_outbound_access_enabled = false
}

# Three subnets hosting YBDB universe nodes, one per westus2 zone. The Azure
# MultipleZones acceptance test references all three (AZURE_SUBNET_ID_1/2/3) and
# the single-zone tests use the first (AZURE_SUBNET_ID).
resource "azurerm_subnet" "ybdb" {
  count                = length(var.ybdb_subnet_cidrs)
  name                 = "${var.prefix}-ybdb-${count.index + 1}"
  resource_group_name  = azurerm_resource_group.main.name
  virtual_network_name = azurerm_virtual_network.main.name
  address_prefixes     = [var.ybdb_subnet_cidrs[count.index]]

  default_outbound_access_enabled = false
}

# Network security group, kept minimal: allow everything inside the VNet, which
# includes Bastion. Azure's default rules deny the rest.
resource "azurerm_network_security_group" "main" {
  name                = "${var.prefix}-nsg"
  location            = azurerm_resource_group.main.location
  resource_group_name = azurerm_resource_group.main.name
  tags                = var.tags

  # Allow all traffic between nodes inside the VNet (YBA <-> YBDB, YBDB <-> YBDB).
  security_rule {
    name                       = "allow-intra-vnet"
    priority                   = 100
    direction                  = "Inbound"
    access                     = "Allow"
    protocol                   = "*"
    source_port_range          = "*"
    destination_port_range     = "*"
    source_address_prefix      = "VirtualNetwork"
    destination_address_prefix = "VirtualNetwork"
  }
}

# Associate the NSG with every subnet so the rules apply uniformly.
resource "azurerm_subnet_network_security_group_association" "yba" {
  subnet_id                 = azurerm_subnet.yba.id
  network_security_group_id = azurerm_network_security_group.main.id
}

resource "azurerm_subnet_network_security_group_association" "ybdb" {
  count                     = length(azurerm_subnet.ybdb)
  subnet_id                 = azurerm_subnet.ybdb[count.index].id
  network_security_group_id = azurerm_network_security_group.main.id
}

# Egress for VMs with no public address: the YBA install downloads its
# packages, and universe nodes reach package mirrors and YBA's release store.
resource "azurerm_public_ip" "nat" {
  name                = "${var.prefix}-nat"
  location            = azurerm_resource_group.main.location
  resource_group_name = azurerm_resource_group.main.name
  allocation_method   = "Static"
  sku                 = "Standard"
  tags                = var.tags
}

resource "azurerm_nat_gateway" "main" {
  name                = "${var.prefix}-nat"
  location            = azurerm_resource_group.main.location
  resource_group_name = azurerm_resource_group.main.name
  sku_name            = "Standard"
  tags                = var.tags
}

resource "azurerm_nat_gateway_public_ip_association" "main" {
  nat_gateway_id       = azurerm_nat_gateway.main.id
  public_ip_address_id = azurerm_public_ip.nat.id
}

resource "azurerm_subnet_nat_gateway_association" "yba" {
  subnet_id      = azurerm_subnet.yba.id
  nat_gateway_id = azurerm_nat_gateway.main.id
}

resource "azurerm_subnet_nat_gateway_association" "ybdb" {
  count          = length(azurerm_subnet.ybdb)
  subnet_id      = azurerm_subnet.ybdb[count.index].id
  nat_gateway_id = azurerm_nat_gateway.main.id
}

# The only way in from outside the VNet. The public address belongs to Azure's
# Bastion service, which checks the caller's Entra ID login and role on the VM
# before it forwards anything. Tunnels from the az CLI need the Standard SKU.
# Azure requires the subnet name AzureBastionSubnet and a /26 or larger.
resource "azurerm_subnet" "bastion" {
  name                 = "AzureBastionSubnet"
  resource_group_name  = azurerm_resource_group.main.name
  virtual_network_name = azurerm_virtual_network.main.name
  address_prefixes     = [var.bastion_subnet_cidr]
}

resource "azurerm_public_ip" "bastion" {
  name                = "${var.prefix}-bastion"
  location            = azurerm_resource_group.main.location
  resource_group_name = azurerm_resource_group.main.name
  allocation_method   = "Static"
  sku                 = "Standard"
  tags                = var.tags
}

resource "azurerm_bastion_host" "main" {
  name                = "${var.prefix}-bastion"
  location            = azurerm_resource_group.main.location
  resource_group_name = azurerm_resource_group.main.name
  sku                 = "Standard"
  tunneling_enabled   = true
  tags                = var.tags

  ip_configuration {
    name                 = "primary"
    subnet_id            = azurerm_subnet.bastion.id
    public_ip_address_id = azurerm_public_ip.bastion.id
  }
}
