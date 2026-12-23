# Copyright 2026 YugabyteDB, Inc.
# SPDX-License-Identifier: MPL-2.0
#
# The acceptance-test YBA: a control-plane VM, the YBA install (over SSH), and
# the initial customer. Applied once as part of the base; its endpoint
# (TF_VAR_AZURE_YBA_HOST/TF_VAR_AZURE_YBA_API_KEY) is exposed through the
# `test_env` output so `make acctest` just consumes it. Tear down with the base.
# Mirrors acctest/gcp.

locals {
  # The YBA VM has no public address. acctest/with-yba-tunnel.sh maps
  # 9445 -> VM:443 and (with -s azure, used by the apply-azure/destroy-azure
  # targets) 2224 -> VM:22. Each cloud has its own local ports, so one test run
  # holds all the tunnels.
  yba_ssh_host = "127.0.0.1"
  yba_ssh_port = 2224
  yba_api_host = "127.0.0.1:9445"
}

# Dedicated SSH keypair for the standing YBA VM, generated once and kept in the
# shared remote state (alongside random_password.customer). The public half goes
# on the VM and the private half is fed to the installer inline via
# ssh_private_key, so applies don't depend on (or drift against) any developer's
# ~/.ssh keypair. Passing it inline (not as a file path) sidesteps the
# installer's plan-time file-existence check, which a key generated in the same
# apply can't satisfy.
resource "tls_private_key" "yba" {
  algorithm = "RSA"
  rsa_bits  = 4096
}

resource "azurerm_network_interface" "yba" {
  name                = "${var.prefix}-yba"
  location            = azurerm_resource_group.main.location
  resource_group_name = azurerm_resource_group.main.name
  tags                = var.tags

  ip_configuration {
    name                          = "primary"
    subnet_id                     = azurerm_subnet.yba.id
    private_ip_address_allocation = "Dynamic"
  }
}

# Persistent state for YBA, mounted at /opt/yugabyte/data by the custom-data
# script. Kept on a separate disk as in byoc-setup.
resource "azurerm_managed_disk" "data" {
  name                 = "${var.prefix}-yba-data"
  location             = azurerm_resource_group.main.location
  resource_group_name  = azurerm_resource_group.main.name
  storage_account_type = "Premium_LRS"
  create_option        = "Empty"
  disk_size_gb         = 250
  tags                 = var.tags
}

# Single YBA control-plane VM (no HA).
resource "azurerm_linux_virtual_machine" "yba" {
  name                = "${var.prefix}-yba"
  location            = azurerm_resource_group.main.location
  resource_group_name = azurerm_resource_group.main.name
  size                = var.yba_vm_size
  admin_username      = var.yba_admin_user
  tags                = var.tags

  network_interface_ids = [azurerm_network_interface.yba.id]

  # The managed identity (iam.tf) that the encryption-at-rest test uses.
  identity {
    type         = "UserAssigned"
    identity_ids = [azurerm_user_assigned_identity.yba.id]
  }

  # custom_data runs the mount/preflight script on first boot (cloud-init runs
  # an executable custom_data payload directly).
  custom_data = base64encode(file("${path.module}/../resources/azure-mount-data-disk.sh"))

  admin_ssh_key {
    username   = var.yba_admin_user
    public_key = tls_private_key.yba.public_key_openssh
  }

  os_disk {
    caching              = "ReadWrite"
    storage_account_type = "Premium_LRS"
    disk_size_gb         = 100
  }

  source_image_reference {
    publisher = var.base_image.publisher
    offer     = var.base_image.offer
    sku       = var.base_image.sku
    version   = var.base_image.version
  }
}

# Attach the data disk at LUN 0; the custom-data script resolves it via the
# stable /dev/disk/azure/scsi1/lun0 symlink.
resource "azurerm_virtual_machine_data_disk_attachment" "data" {
  managed_disk_id    = azurerm_managed_disk.data.id
  virtual_machine_id = azurerm_linux_virtual_machine.yba.id
  lun                = 0
  caching            = "ReadWrite"
}

# Randomly generated password for the initial YBA superuser.
resource "random_password" "customer" {
  length           = 16
  min_upper        = 1
  min_lower        = 1
  min_numeric      = 1
  min_special      = 1
  override_special = "!#$%*-_"
}

# Install YugabyteDB Anywhere on the VM over SSH. The SSH key is the generated
# keypair (passed inline); the license file is at the repo root and yba-ctl.yml
# is in acctest/resources (both validated to exist at plan time). The installer
# connects as the VM admin user.
resource "yba_installer" "install" {
  provider = yba.bootstrap

  ssh_host_ip               = local.yba_ssh_host
  ssh_port                  = local.yba_ssh_port
  ssh_user                  = var.yba_admin_user
  ssh_private_key           = tls_private_key.yba.private_key_openssh
  yba_license_file          = "${path.module}/../../yugabyte_anywhere.lic"
  application_settings_file = "${path.module}/../resources/yba-ctl.yml"
  yba_version               = var.yba_version
  host_os                   = "linux"
  host_architecture         = "x86_64"

  # ssh_host_ip is tunnel-local, so nothing here implicitly depends on the VM,
  # its data disk, the Bastion host that the tunnel goes through, or the NAT
  # gateway that the install downloads YBA over.
  depends_on = [
    azurerm_linux_virtual_machine.yba,
    azurerm_virtual_machine_data_disk_attachment.data,
    azurerm_bastion_host.main,
    azurerm_subnet_network_security_group_association.yba,
    azurerm_subnet_nat_gateway_association.yba,
    azurerm_nat_gateway_public_ip_association.main,
  ]

  lifecycle {
    # ssh_host_ip stays the same across VM replacement, so nothing here would
    # change and terraform would keep this install record for a bare host.
    replace_triggered_by = [azurerm_linux_virtual_machine.yba.id]
  }
}

# The tunnel may reconnect while YBA starts, and the provider's API connection is
# one-shot, so wait until the API answers. See acctest/gcp/yba.tf.
resource "terraform_data" "wait_for_yba_api" {
  triggers_replace = yba_installer.install.id

  provisioner "local-exec" {
    command = "for i in $(seq 1 60); do curl -sk -o /dev/null https://${local.yba_api_host}/ && exit 0; sleep 5; done; echo 'YBA API never answered on ${local.yba_api_host}' >&2; exit 1"
  }

  depends_on = [yba_installer.install]
}

# Register the initial superuser; exposes the API token (published as
# TF_VAR_AZURE_YBA_API_KEY).
resource "yba_customer_resource" "customer" {
  provider = yba.bootstrap

  code     = "admin"
  email    = var.yba_username
  name     = "admin"
  password = random_password.customer.result

  lifecycle {
    ignore_changes = [password]
  }

  depends_on = [terraform_data.wait_for_yba_api]
}

# Custom hooks are off by default in YBA. The long-tier universe configs attach
# a PostNodeProvision hook to every universe they create, so the flag is set
# once here, on the fixture, rather than from test PreChecks: no test mutates
# the shared YBA, and the key survives test runs. The short hook tier sets the
# same key on its own.
resource "yba_runtime_config" "enable_custom_hooks" {
  provider = yba.admin

  key   = "yb.security.custom_hooks.enable_custom_hooks"
  value = "true"
}
