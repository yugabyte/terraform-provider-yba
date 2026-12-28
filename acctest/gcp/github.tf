# Copyright 2026 YugabyteDB, Inc.
# SPDX-License-Identifier: MPL-2.0
#
# How the acceptance-test workflows reach the standing YBA, with no key and no
# service account. GitHub signs a token for the job, Google exchanges it
# through the pool below, and the job's own federated identity opens the IAP
# tunnel to the YBA VM.
#
# One long test also creates load balancers itself. For that the job impersonates
# the keyless service account at the end of this file.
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

# The account that TestAccLong_UniverseLoadBalancerConfig_GCP creates its load
# balancers as. An organization policy denies Compute Engine admin roles to
# service accounts, so TestAccLong_YBA_GCP_OSImageUpgrade, which creates VMs,
# runs locally only.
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
