## v1.1.0 (January 2027)

This release adds resources for encryption in transit and certificate rotation, encryption at rest, log and metric export, YugabyteDB releases, custom hooks, runtime configuration, load balancers, Perf Advisor, and Oracle Cloud Infrastructure (OCI) providers and backup storage. It also adds inline inputs and a custom SSH port to `yba_installer`. The provider still requires YugabyteDB Anywhere 2024.2.0.0 or later. Some new resources need a later release; each page gives its minimum.

### New resources

- `yba_self_signed_certificate` - a self-signed root certificate for encryption in transit. YugabyteDB Anywhere generates the certificate, or you give your own certificate and private key.
- `yba_custom_server_certificate` - a root certificate from your organization's CA, with a server certificate and key, for client-to-node encryption.
- `yba_aws_ear_config` - an encryption at rest configuration that uses an AWS KMS key.
- `yba_azure_ear_config` - an encryption at rest configuration that uses an Azure Key Vault key.
- `yba_ciphertrust_ear_config` - an encryption at rest configuration that uses an AES key in CipherTrust Manager. Requires YugabyteDB Anywhere 2025.1.0.0 or later, with the global runtime config key `yb.kms.allow_ciphertrust` set to `true`.
- `yba_gcp_ear_config` - an encryption at rest configuration that uses a Google Cloud KMS key. The `use_gcp_iam` and `project_id` arguments use a preview YugabyteDB Anywhere API.
- `yba_hashicorp_vault_ear_config` - an encryption at rest configuration that uses a key of the HashiCorp Vault transit secrets engine.
- `yba_oci_ear_config` - an encryption at rest configuration that uses an OCI Vault key. Requires YugabyteDB Anywhere 2026.1.2.0 or later.
- `yba_ybdb_release` - a YugabyteDB release. Upload release packages from the machine that runs Terraform, or give package or Helm chart URLs.
- `yba_datadog_telemetry_provider`, `yba_otlp_telemetry_provider`, `yba_aws_cloudwatch_telemetry_provider`, `yba_gcp_cloud_monitoring_telemetry_provider`, `yba_splunk_telemetry_provider`, `yba_dynatrace_telemetry_provider`, `yba_s3_telemetry_provider` - a destination for universe logs or metrics.
- `yba_universe_telemetry_config` - the audit logs, query logs, server logs, and metrics that a universe exports, and the telemetry providers that receive them.
- `yba_universe_load_balancer_config` - attach existing AWS, GCP, or Azure load balancers to a universe. YugabyteDB Anywhere keeps the universe nodes in the load balancers.
- `yba_hook` - a custom hook: a Bash or Python script that YugabyteDB Anywhere runs on universe nodes when a trigger fires.
- `yba_runtime_config` - a runtime configuration key on the global, customer, provider, or universe scope. Set a secret key with `sensitive_value`, which hides the value in plan output.
- `yba_perf_advisor_endpoint` - an external Perf Advisor that receives universe data in `ONLINE` mode. Uses a preview YugabyteDB Anywhere API.
- `yba_universe_perf_advisor_registration` - register a universe with a Perf Advisor collector. Uses a preview YugabyteDB Anywhere API.
- `yba_oci_provider` - an OCI cloud provider, using an API signing key or the instance principal of the YugabyteDB Anywhere host. Requires YugabyteDB Anywhere 2026.1.2.0 or later.
- `yba_oci_storage_config` - an OCI Object Storage backup configuration, using a Customer Secret Key or instance principal. Requires YugabyteDB Anywhere 2026.1.2.0 or later.

YugabyteDB Anywhere marks the APIs of telemetry export, `yba_ybdb_release`, and `yba_universe_load_balancer_config` as preview. A later YugabyteDB Anywhere release can change them in ways that are not backward compatible.

### New data sources

- `yba_certificate` - find a certificate configuration by label.
- `yba_ear_config` - find an encryption at rest configuration by name, for any key management service.
- `yba_telemetry_provider` - find a telemetry provider by name.
- `yba_runtime_config` - read the value of a runtime configuration key on a scope.
- `yba_pa_collector` - find a Perf Advisor collector.

### Enhancements

- `yba_universe`: change `root_ca` or `client_root_ca` on an existing universe to rotate its certificates. v1.0.0 rejected these changes at plan time.
- `yba_universe`: new `cert_rotation` block. Change a trigger value to issue new server certificates from the current self-signed root certificate.
- `yba_universe`: new `encryption_at_rest` block. Enable encryption at rest when you create the universe or later, rotate the master key or the universe key, and disable encryption.
- `yba_universe`: `node_restart_settings` also controls how a certificate rotation restarts the nodes.
- `yba_universe`: add a read replica to an existing universe: add an `ASYNC` `clusters` block after the `PRIMARY` block. The read replica can set its own `aws_arn_string`. v1.0.0 rejected the new block at plan time. When the values are known at plan time, `terraform plan` rejects a read replica that it adds whose software version, API, authentication, encryption, or public IP settings differ from the primary.
- `yba_release_version`: new `deployment_type` filter (`x86_64`, `aarch64`, or `kubernetes`).
- `yba_provider_regions`: returns the regions of an OCI provider, with the VCN OCID in `vnet_name` and the instance configuration OCID in `instance_template`.
- `yba_installer`: new `ssh_port` argument, for a custom SSH port or an SSH tunnel.
- `yba_installer`: new inline arguments `ssh_private_key`, `yba_license`, `application_settings`, `tls_certificate`, and `tls_key`, as alternatives to the file path arguments. Terraform tracks the content of an inline argument, so a change to `application_settings`, `tls_certificate`, or `tls_key` reconfigures YugabyteDB Anywhere on the next apply without `reconfigure = true`.
- `yba_installer`: installs on a host whose `/opt/yugabyte/data` already holds YugabyteDB Anywhere data, for example on a persistent data disk, and starts YugabyteDB Anywhere on that data.
- `yba_installer`: a downgrade of `yba_version` fails at plan time.
- `yba_installer`: when an update fails, the state keeps the earlier values, so the next apply runs the update again.
- Provider: with `enable_https = true` (the default), connections to YugabyteDB Anywhere time out when the server does not answer, so a plan or apply no longer waits forever on a dead connection.
- Provider: updated the Go dependencies, among them the Terraform plugin SDK, `golang.org/x/crypto`, `golang.org/x/net`, and `google.golang.org/grpc`. The new versions contain the security fixes that these modules published after v1.0.0.

### Behavior changes

- `yba_installer`: destroy runs `yba-ctl clean` and keeps `/opt/yugabyte/data`. v1.0.0 also deleted `/opt/yugabyte`.
- `yba_installer`: when the host does not answer SSH for about 30 seconds, destroy removes the resource from state and does not clean up the host.
- `yba_installer`: after you upgrade from v1.0.0, the first plan shows an in-place update with no changed attributes for each `yba_installer`. This update only marks the new sensitive arguments in the state. It does not connect to the host.
- `yba_installer`: the resource can no longer be imported. The provider does not read the installation back from the host, so after an import the next plan replaced the installation.
- `yba_installer`: a TLS certificate or key without `application_settings` or `application_settings_file` now fails at plan time. Before, YugabyteDB Anywhere ignored the files on create, and a later change failed at apply time.
- `yba_universe`: after you upgrade from v1.0.0, the first plan for a universe that is in `PreFinalize` with `finalize = true` and `yb_software_version` set to the pending version shows `db_version_upgrade_state` changing from `PreFinalize` to `Ready`, and the apply finalizes the DB upgrade. A finalized upgrade cannot be rolled back. To keep such a universe in `PreFinalize`, set `finalize = false` before you apply.

### Bug fixes

- `yba_universe`: a DB version upgrade or a systemd upgrade no longer resets the load balancer and log export settings of the universe.
- `yba_universe`: with `finalize = true`, the next apply finalizes a DB upgrade that an earlier apply left in `PreFinalize`, for example because the apply was interrupted or timed out after the upgrade task. Before, no later plan showed a change and the upgrade stayed unfinalized.
- `yba_universe`: `specific_gflags` no longer shows a diff when YugabyteDB Anywhere holds the same flags in another form: a `per_process` block or a `per_az` entry that sets no flags, or `per_az` entries in another order. If the state already holds `per_az` in another form, the next plan shows the diff once more, and an apply clears it without a YugabyteDB Anywhere task. After `terraform import`, the first plan can show the same `per_az` diff once; see the Import section of the `yba_universe` page.
- `yba_universe`: `sleep_after_master_restart_millis = 0` and `sleep_after_tserver_restart_millis = 0` now wait 0 milliseconds. Before, the provider sent 180000 for an explicit `0`.
- `yba_universe`: `node_details_set` lists the nodes by `node_idx`. Before, the order changed on every refresh, so a reference such as `node_details_set[0]` could name a different node each time.
- `yba_universe`: a `communication_ports` change keeps the ports that the block has no argument for: the OpenTelemetry collector metrics port, the YB Controller HTTP port, and the internal YSQL RPC port. Before, the change reset these ports to their defaults.
- `yba_universe`: GFlags no longer show a diff when YugabyteDB Anywhere returns `REDACTED` in place of the LDAP secrets: the value of `ycql_ldap_bind_passwd`, and each `ldapbindpasswd` value in `ysql_hba_conf_csv`. Before, every plan showed these flags changing, and the apply failed because YugabyteDB Anywhere rejects a GFlags upgrade that changes nothing. After `terraform import`, or a refresh with an earlier provider release, the first plan can show the secrets changing once; see the Import section of the `yba_universe` page.
- `yba_user`, `yba_onprem_node_instance`: a refresh no longer fails with `400 Bad Request` when the resource was deleted outside Terraform. The provider removes the resource from state, and the next plan creates it again.
- `yba_cloud_provider` (deprecated): Azure regions now send and read `vnet_name`, `yb_image`, and `security_group_id`.
- `yba_cloud_provider` (deprecated): create no longer sends an empty access key, so YugabyteDB Anywhere generates a key pair when you give none.
- `yba_cloud_provider` (deprecated): GCP create no longer crashes when optional `gcp_config_settings` fields are not set.

### Documentation

- New guide: Managing a private YBA over an SSH tunnel.
- The Universe edit actions guide now covers certificate rotation, encryption at rest, and adding a read replica.

## v1.0.0 (May 2026)

The first major release of the YugabyteDB Anywhere Terraform Provider. It introduces typed, simplified replacements for the generic resources that shipped in the v0.1.x line, and removes two unsupported resources. The deprecated v0.1.x resources continue to work throughout v1.x; their planned removal is v2.0.0.

See the [Upgrading to v1.0.0](docs/guides/upgrading-to-v1.0.0.md) guide for migration steps.

### Breaking changes

- The provider now requires YugabyteDB Anywhere stable `2024.2.0.0` or later, or preview `2.23.1.0` or later.
- `yba_releases` resource removed. Manage YBDB releases through the YBA UI or API. The `yba_release_version` data source is unchanged.
- `yba_installation` resource (Replicated-based installer) removed. Use `yba_installer` for new YBA deployments.
- `yba_universe`: `universe_name` is now immutable post-create.
- `yba_universe`: access key rotation post-create is blocked; rotate keys through the cloud provider resource.
- `yba_universe`: full-move-triggering edits (volume_size decrease, num_volumes change, storage_type change) require an explicit `full_move { allow = true }` acknowledgment.
- `yba_universe`: `communication_ports` changes that would trigger a full move require the same acknowledgment.
- `yba_cloud_provider` (deprecated, still available): GCP `application_credentials` (Map of strings) replaced by `credentials` (String). The same field on the new `yba_gcp_provider` is `credentials` (String).
- `yba_cloud_provider` (deprecated, still available): GCP `create_vpc` boolean introduced and is now distinct from `use_host_vpc`. Set `use_host_vpc = false` and supply `network` to use an existing VPC. The same fields are present on `yba_gcp_provider`.
- Image-bundle-based provisioning replaces per-region `ssh_port`, `ssh_user`, and `yb_image` on the new typed providers; configure VM images through `image_bundles` blocks.
- The `dest_vpc_id`, `host_vpc_id`, and `host_vpc_region` fields on `yba_cloud_provider` are not carried over to the new typed providers; cloud-specific network settings live on each typed resource.

### Deprecations (kept through v1.x, planned removal in v2.0.0)

- `yba_cloud_provider` -> use `yba_aws_provider`, `yba_gcp_provider`, or `yba_azure_provider`.
- `yba_storage_config_resource` -> use `yba_s3_storage_config`, `yba_gcs_storage_config`, `yba_azure_storage_config`, or `yba_nfs_storage_config`.
- `yba_backups` -> use `yba_backup_schedule`. HCL fields changed (notably `keyspace` -> `keyspaces`); migrate via `terraform state rm` + re-import on `yba_backup_schedule`.
- Provider env vars `YB_HOST` / `YB_API_KEY` / `YB_ENABLE_HTTPS` are now fallbacks for `YBA_HOST` / `YBA_API_TOKEN` / `YBA_ENABLE_HTTPS`.

### New resources

- `yba_aws_provider`, `yba_gcp_provider`, `yba_azure_provider` - typed cloud provider resources with flat schemas.
- `yba_s3_storage_config`, `yba_gcs_storage_config`, `yba_azure_storage_config`, `yba_nfs_storage_config` - typed storage configuration resources.
- `yba_backup` - on-demand (non-scheduled) backup resource.
- `yba_backup_schedule` - replaces `yba_backups`.

### New data sources

- `yba_provider_image_bundles` - list image bundles for a provider.
- `yba_universe_schema` - inspect namespaces and tables on a universe.

### Enhancements

- `yba_universe`: smart-resize support when YBA reports it as an option (in-place rolling update for eligible edits).
- `yba_universe`: support for rollback and finalize during DB version upgrades; new `db_version_upgrade_options` block.
- `yba_universe`: support for OS upgrade via `image_bundle_uuid`.
- `yba_universe`: dedicated master placement, including device_info import.
- `yba_universe`: per-AZ replication factor placement on multi-AZ clusters.
- `yba_universe`: validate that `client_root_ca` works independently from `root_ca`.
- `yba_universe`: clearer plan-time validation for cloud_list and user_intent fields.
- `yba_universe`: node details (IP, state, AZ placement) are exposed on the resource for downstream consumption.
- `yba_restore`: prevent parallel restores on the same universe.
- `yba_backup_info`: incremental backups are now reported by the data source.
- `yba_cloud_provider`: support per-region `instance_template` for GCP regions.

### Documentation

- New "Upgrading to v1.0.0" guide consolidating breaking changes and migration steps.
- New "Universe edit actions" guide documenting which configuration changes map to which YBA tasks.
- All `Sensitive` schema fields now carry a consistent state-encryption note recommending an encrypted Terraform backend.
- Per-resource migration sections on each typed provider and storage config page.
- Universe import documentation now calls out that `ysql_password` and `ycql_password` are not imported, with the `lifecycle.ignore_changes` workaround.
- Provider index documents the `terraform plan -detailed-exitcode` CI pattern for managing drift from out-of-band UI / API changes.

## v0.1.11 (March 2024)

The following version of YugabyteDB Anywhere Terraform Provider includes support for:

### Enhancements

- Allow GCP shared VPC project and host project to be declared separately in yba_cloud_provider
- Support Azure Network Subscription ID and Azure Network Resource Group in yba_cloud_provider

### Data Sources

- Fetch regions of a provider (yba_provider_regions)

## v0.1.10 (January 2024)

The following version of YugabyteDB Anywhere Terraform Provider includes support for:

### Enhancements

- Allow credentials to be added as fields in yba_cloud_provider and yba_storage_config_resource
- Remove storing of node instances in state file if not provided inline in yba_onprem_provider

## v0.1.9 (October 2023)

The following version of YugabyteDB Anywhere Terraform Provider includes support for:

### Enhancements

- Remove check for GCP credentials if *use_host_credentials* is set
- Rename local development provider location and add path to makefile

### Resources

- Adding nodes to an on premises provider (yba_onprem_node_instance)

## v0.1.8 (September 2023)

The following version of YugabyteDB Anywhere Terraform Provider includes support for:

### Enhancements

- Increasing timeout for REST API calls to prevent Client Timeouts

## v0.1.7 (September 2023)

The following version of YugabyteDB Anywhere Terraform Provider includes support for:

### Enhancements

- Provider deletion task waits for completion.
- Deprecating YugabyteDB Anywhere Installation via Replicated resource (yba_installation)

### Data Sources

- Filters for Nodes in on-premises Providers (yba_onprem_nodes)
- Filters for Providers (yba_provider_filter)
- Filters for Universes (yba_universe_filter)

### Resources

- YugabyteDB Anywhere Installation via YBA Installer (yba_installer)

## v0.1.6 (August 2023)

The following version of YugabyteDB Anywhere Terraform Provider includes support for the following:

### Workflows

- Import On premises provider into terraform configuration

### Enhancements

- Use YugabyteDB Anywhere host IAM credentials to create AWS cloud providers and S3 storage configurations
- Restrict Schdeuled backups for YugabyteDB Anywhere versions == 2.19.0
- Guide for onprem provider and universes
- Provide error messages on task failures on the command line

## v0.1.5 (July 2023)

The following version of YugabyteDB Anywhere Terraform Provider includes support for the following:

### Resources

- On Premises Provider (yba_onprem_provider)

### Data Sources

- Preflight checks for Nodes used in On Premises Providers (yba_onprem_preflight)

### Workflows

- Create and Edit Incremental Backup Schedules

### Enhancements

- Insecure HTTPS connection to YugabyteDB Anywhere
- Detailed requirements for yba_universe resource fields

## v0.1.4 (May 2023)

BACKWARDS INCOMPATIBILITIES / NOTES:

The following version of YugabyteDB Anywhere Terraform Provider supports the following:

### Resources

- Backup Schedules (yba_backups)
- Cloud Providers (yba_cloud_provider), with support for
  - GCP
  - AWS
  - Azure
- Customer (yba_customer_resource)
- YugabyteDB Anywhere Installation via Replicated (yba_installation)
- YBDB Release Import (yba_releases)
- Restores (yba_restore)
- Storage Configuration (yba_storage_config_resource) referring to Backup Target Storage Configuration
- Universe (yba_universe)

### Data Sources

- Backup Information (yba_backup_info)
- Cloud Provider Access Key Information (yba_provider_key)
- Available YBDB Release Versions (yba_release_version)
- Storage Configuration Information (yba_storage_configs)

### Workflows

- YBA Installation
- Create Cloud Provider
- Create and Edit Universe
  - Upgrade software
  - Upgrade GFlags
  - Upgrade to Systemd
  - Toggle TLS settings
  - Edit cluster parameters:
    - Instance type
    - Number of Nodes
    - Number of Volumes per instance
    - Volume Size
    - User Tags
  - Delete Read Replicas (Adding Read Replica after universe creation currently not allowed)
- Create and Edit Backup Storage Configs
  - Edit storage configuration name
  - Edit credentials
- Create and Edit Backup Schedules
  - Edit cron expression
  - Edit frequency of backups
- Restore
