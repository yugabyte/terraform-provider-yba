# Copyright 2026 YugabyteDB, Inc.
# SPDX-License-Identifier: MPL-2.0
#
# Universe nodes run OS Login, which ignores SSH keys in instance metadata. YBA
# reaches them only through the instance template below and the runtime flag
# that makes it read the template: with both, it imports its access key into
# the OS Login profile of its own service account and logs in as that
# profile's user (TF_VAR_GCP_SSH_USER). The tests' GCP providers name the
# template on their region (TF_VAR_GCP_INSTANCE_TEMPLATE).

# YBA passes this template as sourceInstanceTemplate when it creates a node and
# overrides the machine type, disks, subnet and zone from the universe spec, so
# those are placeholders GCE requires. A template cannot change in place, so an
# edit replaces it. Running nodes are unaffected.
resource "google_compute_instance_template" "ybdb_node" {
  name         = "${var.prefix}-ybdb-node"
  machine_type = "n2-standard-2"

  # YBA sends its own metadata with every node, which replaces the template's.
  # It copies this one item across when yb.gcp.read_instance_template is set.
  metadata = {
    enable-oslogin = "TRUE"
  }

  disk {
    source_image = data.google_compute_image.ybdb.self_link
    auto_delete  = true
    boot         = true
  }

  network_interface {
    network    = google_compute_network.main.id
    subnetwork = google_compute_subnetwork.ybdb.id
  }

  service_account {
    email  = google_service_account.yba.email
    scopes = ["cloud-platform"]
  }
}

# Global, so every provider a test registers reads its template.
resource "yba_runtime_config" "read_instance_template" {
  provider = yba.admin

  key   = "yb.gcp.read_instance_template"
  value = "true"
}

# The SSH key every test GCP provider registers for its universe nodes
# (TF_VAR_GCP_NODE_SSH_KEY_B64). YBA imports a provider's key into the OS
# Login profile on every node it creates, in parallel for the nodes of one
# universe, and fails a node when two imports of a key the profile does not
# hold yet overlap (OS Login answers 409, which YBA does not retry). Importing
# a key the profile already holds changes nothing and never conflicts, so the
# fixture imports this one key up front and the tests all register it. RSA,
# since YBA reads the key as one.
resource "tls_private_key" "ybdb_node" {
  algorithm = "RSA"
  rsa_bits  = 4096
}

# Only the service account itself may write its OS Login profile, so the
# import runs on the YBA VM, which runs as that account, with a token from the
# metadata server. Reached through the tunnel's SSH leg, like the installer.
resource "terraform_data" "ybdb_node_key" {
  triggers_replace = [
    tls_private_key.ybdb_node.public_key_openssh,
    google_service_account.yba.unique_id,
  ]

  connection {
    type        = "ssh"
    host        = local.yba_ssh_host
    port        = local.yba_ssh_port
    user        = local.yba_ssh_user
    private_key = tls_private_key.yba.private_key_openssh
  }

  provisioner "remote-exec" {
    inline = [
      "set -eu",
      "md=http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default",
      "token=$(curl -sSf -H 'Metadata-Flavor: Google' $md/token | python3 -c 'import json,sys; print(json.load(sys.stdin)[\"access_token\"])')",
      "email=$(curl -sSf -H 'Metadata-Flavor: Google' $md/email)",
      "curl -sSf --retry 5 --retry-all-errors -o /dev/null -X POST -H \"Authorization: Bearer $token\" -H 'Content-Type: application/json' \"https://oslogin.googleapis.com/v1/users/$email:importSshPublicKey?projectId=${var.gcp_project_id}\" -d '{\"key\": \"${trimspace(tls_private_key.ybdb_node.public_key_openssh)}\"}'",
    ]
  }

  depends_on = [yba_installer.install]
}
