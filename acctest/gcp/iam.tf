# Copyright 2026 YugabyteDB, Inc.
# SPDX-License-Identifier: MPL-2.0
#
# IAM for the GCP acceptance-test fixture: the service account the YBA VM runs
# as. It has no key. YBA uses it as host credentials (use_host_credentials,
# use_gcp_iam), so the tests never hold a GCP credential of their own.
#
# Custom roles stand in for roles/compute.admin and roles/iam.serviceAccountUser,
# which grant far more than YBA uses. Their permission lists were derived from
# audit logs of a working YBA.

locals {
  # Custom role IDs allow letters, digits, underscores and periods only.
  role_prefix = replace(var.prefix, "-", "_")
}

# Attached to the YBA VM, and to the universe nodes YBA creates.
resource "google_service_account" "yba" {
  account_id   = "${var.prefix}-yba"
  display_name = "YBA acceptance-test control plane"
}

# Deploying and managing universe nodes, in place of roles/compute.admin.
# Networking is absent: Terraform owns the VPC and firewall rules here.
resource "google_project_iam_custom_role" "yba_nodes" {
  role_id     = "${local.role_prefix}.ybaNodes"
  title       = "YBA acceptance-test nodes"
  description = "Create, delete and modify the universe node VMs of the acceptance-test YBA"

  permissions = [
    # Project metadata, the zone and region catalogue, and the operation IDs
    # asynchronous compute calls return.
    "resourcemanager.projects.get",
    "compute.projects.get",
    "compute.globalOperations.get",
    "compute.regionOperations.get",
    "compute.zoneOperations.get",
    "compute.zoneOperations.list",
    "compute.zones.get",
    "compute.zones.list",
    "compute.regions.get",
    "compute.regions.list",
    "serviceusage.services.get",
    "serviceusage.services.list",

    # Node lifecycle.
    "compute.instances.create",
    "compute.instances.delete",
    "compute.instances.get",
    "compute.instances.list",
    "compute.instances.start",
    "compute.instances.stop",
    "compute.instances.setMetadata",
    "compute.instances.setLabels",
    "compute.instances.setMachineType",
    "compute.instances.setScheduling",
    "compute.instances.setDiskAutoDelete",
    "compute.instances.attachDisk",
    "compute.instances.detachDisk",
    "compute.instances.reset",

    # Nodes run OS Login (enable-oslogin=TRUE in byoc-dev's project metadata),
    # which ignores keys in instance metadata and checks these instead.
    # osAdminLogin is what allows sudo.
    "compute.instances.osLogin",
    "compute.instances.osAdminLogin",

    # Data disks.
    "compute.disks.create",
    "compute.disks.delete",
    "compute.disks.get",
    "compute.disks.list",
    "compute.disks.update",
    "compute.disks.resize",
    "compute.disks.setLabels",
    "compute.disks.use",
    "compute.disks.useReadOnly",

    # Machine, disk and image catalogue, and instance templates.
    "compute.machineTypes.get",
    "compute.machineTypes.list",
    "compute.diskTypes.get",
    "compute.diskTypes.list",
    "compute.images.get",
    "compute.images.list",
    "compute.images.useReadOnly",
    "compute.instanceTemplates.get",
    "compute.instanceTemplates.list",
    "compute.instanceTemplates.useReadOnly",

    # The fixture network. Read-only apart from the use permissions placing a
    # node checks. The firewall reads back the WithFirewallTags test.
    "compute.networks.get",
    "compute.networks.list",
    "compute.networks.use",
    "compute.subnetworks.get",
    "compute.subnetworks.list",
    "compute.subnetworks.use",
    "compute.firewalls.get",
    "compute.firewalls.list",

    # Registering a provider with use_host_credentials runs testIamPermissions
    # for all of YBA's min_permissions_sa and rejects the provider if any is
    # missing, whether or not the feature behind it is used.
    "compute.addresses.use",
    "compute.instances.setTags",
    "compute.instances.setServiceAccount",
  ]
}

# The instance groups behind the load balancer the long tier puts in front of
# a universe. The test builds the endpoint itself, YBA only registers nodes.
resource "google_project_iam_custom_role" "yba_load_balancers" {
  role_id     = "${local.role_prefix}.ybaLoadBalancers"
  title       = "YBA acceptance-test load balancers"
  description = "Manage the instance groups behind universe load balancers of the acceptance-test YBA"

  permissions = [
    "compute.instanceGroups.create",
    "compute.instanceGroups.delete",
    "compute.instanceGroups.get",
    "compute.instanceGroups.list",
    "compute.instanceGroups.update",
    "compute.instanceGroups.use",
    "compute.instances.use",
    "compute.regionBackendServices.get",
    "compute.regionBackendServices.list",
    "compute.regionBackendServices.update",
    "compute.regionHealthChecks.create",
    "compute.regionHealthChecks.get",
    "compute.regionHealthChecks.list",
    "compute.regionHealthChecks.use",
    "compute.regionHealthChecks.useReadOnly",
    "compute.forwardingRules.get",
    "compute.forwardingRules.list",
    "compute.addresses.get",
    "compute.addresses.list",
  ]
}

resource "google_project_iam_member" "yba" {
  for_each = {
    nodes          = google_project_iam_custom_role.yba_nodes.name
    load_balancers = google_project_iam_custom_role.yba_load_balancers.name
  }

  project = var.gcp_project_id
  role    = each.value
  member  = "serviceAccount:${google_service_account.yba.email}"
}

# Cloud KMS for the encryption-at-rest tests (kms.tf). YBA verifies these five
# permissions with projects.testIamPermissions when a KMS config is created,
# which only sees project-level bindings, so a key-ring-scoped grant would not
# pass. A custom role bound on the project keeps it to exactly what YBA asks
# for. The same SA is attached to the YBA VM, so this also covers the
# host-identity path once the standing YBA supports it.
resource "google_project_iam_custom_role" "yba_kms" {
  role_id = "${replace(var.prefix, "-", "_")}_yba_kms"
  title   = "YBA acceptance-test Cloud KMS access"
  permissions = [
    "cloudkms.keyRings.get",
    "cloudkms.cryptoKeys.get",
    "cloudkms.cryptoKeyVersions.useToEncrypt",
    "cloudkms.cryptoKeyVersions.useToDecrypt",
    "cloudkms.locations.generateRandomBytes",
  ]
}

resource "google_project_iam_member" "yba_kms" {
  project = var.gcp_project_id
  role    = google_project_iam_custom_role.yba_kms.id
  member  = "serviceAccount:${google_service_account.yba.email}"
}

# Scoped to the backups bucket only. YBA reads and writes backups there for the
# GCS storage-config tests.
resource "google_storage_bucket_iam_member" "backups_admin" {
  bucket = google_storage_bucket.backups.name
  role   = "roles/storage.admin"
  member = "serviceAccount:${google_service_account.yba.email}"
}

# YBA attaches its own account to the universe nodes it creates, which takes
# actAs on that account. A role of its own rather than
# roles/iam.serviceAccountUser, which also reads and lists service accounts.
# Granted on the account itself, not the project, so YBA cannot attach any
# other.
resource "google_project_iam_custom_role" "yba_act_as" {
  role_id     = "${local.role_prefix}.ybaActAs"
  title       = "YBA acceptance-test actAs"
  description = "Attach the acceptance-test YBA account to the universe nodes it creates"

  permissions = ["iam.serviceAccounts.actAs"]
}

resource "google_service_account_iam_member" "yba_acts_as_self" {
  service_account_id = google_service_account.yba.name
  role               = google_project_iam_custom_role.yba_act_as.name
  member             = "serviceAccount:${google_service_account.yba.email}"
}
