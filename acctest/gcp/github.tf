# Copyright 2026 YugabyteDB, Inc.
# SPDX-License-Identifier: MPL-2.0
#
# How the acceptance-test workflows reach the standing YBA, with no key and no
# service account. GitHub signs a token for the job, Google exchanges it
# through the pool below, and the job's own federated identity opens the IAP
# tunnel to the YBA VM.
#
# Two long tests also create Google resources themselves. For that the job
# impersonates the keyless service account below.
#
# Every job of the repository holds the same access: a pull request, a push to
# main and a manual dispatch on any branch all run the suite. That is the reach
# the ACCTEST_ENV secret already has. Fork pull requests never run, see
# .github/workflows/acctest.yml.

locals {
  # Numeric IDs survive a rename or transfer of the repository, its name does
  # not. gh api repos/yugabyte/terraform-provider-yba --jq '.id, .owner.id'
  github_repository_id       = "454110851"
  github_repository_owner_id = "17074854"

  github_principal_set = "principalSet://iam.googleapis.com/${google_iam_workload_identity_pool.github.name}/attribute.repository_id/${local.github_repository_id}"
}

resource "google_iam_workload_identity_pool" "github" {
  workload_identity_pool_id = "${var.prefix}-github"
  display_name              = "${var.prefix} GitHub Actions"
  description               = "Acceptance-test jobs of yugabyte/terraform-provider-yba"
}

resource "google_iam_workload_identity_pool_provider" "github" {
  workload_identity_pool_id          = google_iam_workload_identity_pool.github.workload_identity_pool_id
  workload_identity_pool_provider_id = "github"
  display_name                       = "GitHub"

  attribute_mapping = {
    "google.subject"          = "assertion.sub"
    "attribute.repository_id" = "assertion.repository_id"
  }

  # Refuses a token from any other repository.
  attribute_condition = "assertion.repository_id == '${local.github_repository_id}' && assertion.repository_owner_id == '${local.github_repository_owner_id}'"

  oidc {
    issuer_uri = "https://token.actions.githubusercontent.com"
  }
}

# Opening the tunnel, on the YBA VM alone.
resource "google_iap_tunnel_instance_iam_member" "github" {
  project  = var.gcp_project_id
  zone     = google_compute_instance.yba.zone
  instance = google_compute_instance.yba.name
  role     = "roles/iap.tunnelResourceAccessor"
  member   = local.github_principal_set
}

# gcloud compute start-iap-tunnel reads the instance to find its network
# interface before it connects. roles/compute.viewer would also read every
# VM's serial console in the project, so this role holds the one permission
# and is granted on the YBA VM alone.
resource "google_project_iam_custom_role" "tunnel_target" {
  role_id     = "${local.role_prefix}.tunnelTarget"
  title       = "Acceptance-test tunnel target"
  description = "Read the acceptance-test YBA VM, which gcloud does before opening an IAP tunnel to it"

  permissions = ["compute.instances.get"]
}

resource "google_compute_instance_iam_member" "github_tunnel_target" {
  project       = var.gcp_project_id
  zone          = google_compute_instance.yba.zone
  instance_name = google_compute_instance.yba.name
  role          = google_project_iam_custom_role.tunnel_target.name
  member        = local.github_principal_set
}

# Used by TestAccLong_UniverseLoadBalancerConfig_GCP and
# TestAccLong_YBA_GCP_OSImageUpgrade. Custom roles, because an organization policy
# denies Compute Engine admin roles to service accounts.
resource "google_service_account" "github" {
  account_id   = "${var.prefix}-github"
  display_name = "Acceptance-test GitHub jobs"
}

resource "google_service_account_iam_member" "github_impersonates" {
  service_account_id = google_service_account.github.name
  role               = "roles/iam.workloadIdentityUser"
  member             = local.github_principal_set
}

resource "google_project_iam_custom_role" "github_load_balancers" {
  role_id     = "${local.role_prefix}.githubLoadBalancers"
  title       = "Acceptance-test GitHub load balancers"
  description = "Create and delete the internal load balancers of the acceptance tests"

  permissions = [
    "compute.projects.get",
    "compute.regionOperations.get",
    "compute.networks.use",
    "compute.subnetworks.use",
    "compute.regionHealthChecks.create",
    "compute.regionHealthChecks.delete",
    "compute.regionHealthChecks.get",
    "compute.regionHealthChecks.useReadOnly",
    "compute.regionBackendServices.create",
    "compute.regionBackendServices.delete",
    "compute.regionBackendServices.get",
    "compute.regionBackendServices.use",
    "compute.forwardingRules.create",
    "compute.forwardingRules.delete",
    "compute.forwardingRules.get",
    "compute.forwardingRules.setLabels",
  ]
}

# Project-wide: the test generates the names of what it creates.
resource "google_project_iam_member" "github" {
  project = var.gcp_project_id
  role    = google_project_iam_custom_role.github_load_balancers.name
  member  = "serviceAccount:${google_service_account.github.email}"
}

# TestAccLong_YBA_GCP_OSImageUpgrade. The name conditions limit direct calls only,
# they are not a security boundary: the VM runs as the YBA account
# (github_attaches_yba), and its yba_nodes role covers every VM and disk in the
# project. The job already reaches that account through the YBA VM's SSH key in
# ACCTEST_ENV.
locals {
  os_upgrade_name_prefix = "acc-osupgrade-"
  os_upgrade_zone_path   = "projects/${var.gcp_project_id}/zones/${var.gcp_region}-a"

  os_upgrade_vm_condition = "resource.name.startsWith(\"${local.os_upgrade_zone_path}/instances/${local.os_upgrade_name_prefix}\")"
}

resource "google_project_iam_custom_role" "github_os_upgrade_vm" {
  role_id     = "${local.role_prefix}.githubOsUpgradeVm"
  title       = "Acceptance-test GitHub OS upgrade VM"
  description = "Create and delete the throwaway YBA VM and disks of the OS image upgrade test"

  permissions = [
    "compute.instances.create",
    "compute.instances.delete",
    "compute.instances.get",
    "compute.instances.setMetadata",
    "compute.instances.setLabels",
    "compute.instances.setServiceAccount",
    "compute.instances.attachDisk",
    "compute.instances.detachDisk",
    "compute.disks.create",
    "compute.disks.delete",
    "compute.disks.get",
    "compute.disks.setLabels",
    "compute.disks.use",
  ]
}

resource "google_project_iam_member" "github_os_upgrade_vm" {
  project = var.gcp_project_id
  role    = google_project_iam_custom_role.github_os_upgrade_vm.name
  member  = "serviceAccount:${google_service_account.github.email}"

  condition {
    title      = "os-upgrade-test-vm-only"
    expression = "${local.os_upgrade_vm_condition} || resource.name.startsWith(\"${local.os_upgrade_zone_path}/disks/${local.os_upgrade_name_prefix}\")"
  }
}

# Separate role: zones, operations and addresses take no name condition.
resource "google_project_iam_custom_role" "github_os_upgrade_shared" {
  role_id     = "${local.role_prefix}.githubOsUpgradeShared"
  title       = "Acceptance-test GitHub OS upgrade lookups"
  description = "Read zones and operations, and place the OS image upgrade test VM on its reserved address"

  permissions = [
    "compute.zones.get",
    "compute.zoneOperations.get",
    "compute.addresses.useInternal",
  ]
}

resource "google_project_iam_member" "github_os_upgrade_shared" {
  project = var.gcp_project_id
  role    = google_project_iam_custom_role.github_os_upgrade_shared.name
  member  = "serviceAccount:${google_service_account.github.email}"
}

# The throwaway YBA uses this account as host credentials.
resource "google_service_account_iam_member" "github_attaches_yba" {
  service_account_id = google_service_account.yba.name
  role               = google_project_iam_custom_role.yba_act_as.name
  member             = "serviceAccount:${google_service_account.github.email}"
}

# Reserved here because the tunnel grant must name it before the VM exists.
resource "google_compute_address" "os_upgrade" {
  name         = "${var.prefix}-os-upgrade"
  region       = var.gcp_region
  address_type = "INTERNAL"
  subnetwork   = google_compute_subnetwork.ybdb.id
}

resource "google_project_iam_member" "github_os_upgrade_tunnel" {
  project = var.gcp_project_id
  role    = "roles/iap.tunnelResourceAccessor"
  member  = local.github_principal_set

  condition {
    title      = "os-upgrade-test-vm-only"
    expression = "destination.ip == \"${google_compute_address.os_upgrade.address}\" && (destination.port == 22 || destination.port == 443)"
  }
}

resource "google_project_iam_member" "github_os_upgrade_tunnel_target" {
  project = var.gcp_project_id
  role    = google_project_iam_custom_role.tunnel_target.name
  member  = local.github_principal_set

  condition {
    title      = "os-upgrade-test-vm-only"
    expression = local.os_upgrade_vm_condition
  }
}
