// Licensed to YugabyteDB, Inc. under one or more contributor license
// agreements. See the NOTICE file distributed with this work for
// additional information regarding copyright ownership. Yugabyte
// licenses this file to you under the Mozilla License, Version 2.0
// (the "License"); you may not use this file except in compliance
// with the License.  You may obtain a copy of the License at
// http://mozilla.org/MPL/2.0/.
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package universe

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/hashicorp/go-cty/cty"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/customdiff"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/validation"
	client "github.com/yugabyte/platform-go-client"

	"github.com/yugabyte/terraform-provider-yba/internal/api"
	"github.com/yugabyte/terraform-provider-yba/internal/provider/providerutil"
	"github.com/yugabyte/terraform-provider-yba/internal/utils"
)

// storage types that require disk_iops > 0 to be provisioned.
var storageTypesRequireIops = map[string]bool{
	"IO1": true, "IO2": true, "GP3": true,
	"UltraSSD_LRS": true, "PremiumV2_LRS": true,
	"Hyperdisk_Balanced": true, "Hyperdisk_Extreme": true,
}

// storage types that require throughput > 0 to be provisioned.
var storageTypesRequireThroughput = map[string]bool{
	"GP3": true, "UltraSSD_LRS": true,
	"PremiumV2_LRS": true, "Hyperdisk_Balanced": true,
}

// storageTypeIopsRange is the [min, max] allowed disk_iops per storage type,
// matching PublicCloudConstants.StorageType in the YBA server.
// Storage types absent from this map either don't provision iops or are
// unlimited (no upper bound enforced by YBA).
var storageTypeIopsRange = map[string][2]int32{
	"IO1":                {100, 64000},
	"IO2":                {100, 256000},
	"GP3":                {3000, 16000},
	"Hyperdisk_Balanced": {3000, 160000},
	"Hyperdisk_Extreme":  {2, 350000},
	"PremiumV2_LRS":      {3000, 80000},
	"UltraSSD_LRS":       {100, 160000},
}

// storageTypeThroughputRange is the [min, max] allowed throughput (MB/s) per
// storage type, matching PublicCloudConstants.StorageType in the YBA server.
var storageTypeThroughputRange = map[string][2]int32{
	"GP3":                {125, 1000},
	"Hyperdisk_Balanced": {250, 2400},
	"PremiumV2_LRS":      {1, 1200},
	"UltraSSD_LRS":       {1, 3814},
}

// storageTypesNoSmartResize are Azure storage types that the ResizeNode API
// refuses to resize without downtime (ResizeNodeParams.java line 271).
// Volume size changes on these types are rejected at the apply stage by YBA,
// so we surface the error at plan time to give a clearer message.
var storageTypesNoSmartResize = map[string]bool{
	"UltraSSD_LRS": true, "PremiumV2_LRS": true,
}

// validateDeviceInfoIopsThroughput checks disk_iops and throughput for
// presence and range validity against the storage_type constraints.
// label is a human-readable prefix for error messages (e.g. "PRIMARY cluster device_info").
func validateDeviceInfoIopsThroughput(st string, iops, throughput int32, label string) []string {
	var errs []string
	if storageTypesRequireIops[st] {
		if iops <= 0 {
			errs = append(errs, fmt.Sprintf(
				"%s: disk_iops is required for storage_type %s", label, st))
		} else if r, ok := storageTypeIopsRange[st]; ok && (iops < r[0] || iops > r[1]) {
			errs = append(errs, fmt.Sprintf(
				"%s: disk_iops %d is out of range [%d, %d] for storage_type %s",
				label, iops, r[0], r[1], st))
		}
	}
	if storageTypesRequireThroughput[st] {
		if throughput <= 0 {
			errs = append(errs, fmt.Sprintf(
				"%s: throughput is required for storage_type %s", label, st))
		} else if r, ok := storageTypeThroughputRange[st]; ok &&
			(throughput < r[0] || throughput > r[1]) {
			errs = append(errs, fmt.Sprintf(
				"%s: throughput %d is out of range [%d, %d] for storage_type %s",
				label, throughput, r[0], r[1], st))
		}
	}
	return errs
}

// validateOnPremUserIntent rejects an on-prem cluster that sets instance tags
// or a storage type, or that has no mount points. Other provider types pass.
func validateOnPremUserIntent(ui client.UserIntent, clusterLabel string) error {
	if ui.GetProviderType() != "onprem" {
		return nil
	}
	var errs []string
	if len(ui.GetInstanceTags()) > 0 {
		errs = append(errs, "cannot add instance tags to onprem "+clusterLabel+" clusters")
	}
	if len(ui.DeviceInfo.GetMountPoints()) == 0 {
		errs = append(errs, "mount points are compulsory for onprem clusters")
	}
	if len(ui.DeviceInfo.GetStorageType()) > 0 {
		errs = append(errs, "cannot specify storage type for onprem clusters")
	}
	if len(errs) > 0 {
		return fmt.Errorf("error in onprem %s cluster definition: %s",
			clusterLabel, strings.Join(errs, "; "))
	}
	return nil
}

// storage types grouped by cloud provider. Cross-cloud storage_type transitions
// are structurally impossible (the provider UUID cannot change on a universe),
// so a same-universe storage_type change that crosses groups is always a user
// error. On-prem and k8s do not use storage_type and are not listed.
var storageTypesByCloud = map[string][]string{
	"aws": {"IO1", "IO2", "GP2", "GP3"},
	"gcp": {"Scratch", "Persistent", "Hyperdisk_Balanced", "Hyperdisk_Extreme"},
	"azu": {"StandardSSD_LRS", "Premium_LRS", "PremiumV2_LRS", "UltraSSD_LRS"},
}

// storageTypeCloud returns the cloud code ("aws"|"gcp"|"azu") for a given
// storage_type, or "" if not recognized (including empty string for on-prem/k8s).
func storageTypeCloud(st string) string {
	for cloud, types := range storageTypesByCloud {
		for _, t := range types {
			if t == st {
				return cloud
			}
		}
	}
	return ""
}

// ResourceUniverse creates and maintains resource for universes
func ResourceUniverse() *schema.Resource {
	return &schema.Resource{
		Description: "Manages a YugabyteDB universe in YugabyteDB Anywhere: its primary " +
			"and read replica clusters, software version, encryption and other settings.",

		CreateContext: resourceUniverseCreate,
		ReadContext:   resourceUniverseRead,
		UpdateContext: resourceUniverseUpdate,
		DeleteContext: resourceUniverseDelete,

		Importer: &schema.ResourceImporter{
			StateContext: schema.ImportStatePassthroughContext,
		},

		Timeouts: &schema.ResourceTimeout{
			Create: schema.DefaultTimeout(60 * time.Minute),
			Update: schema.DefaultTimeout(60 * time.Minute),
			Delete: schema.DefaultTimeout(30 * time.Minute),
		},

		CustomizeDiff: resourceUniverseDiff(),
		Schema: map[string]*schema.Schema{
			// Universe Delete Options
			"delete_options": {
				Type:     schema.TypeList,
				Optional: true,
				MaxItems: 1,
				Description: "Options that YugabyteDB Anywhere applies when Terraform " +
					"destroys the universe.",
				Elem: &schema.Resource{
					Schema: map[string]*schema.Schema{
						"delete_certs": {
							Type:     schema.TypeBool,
							Optional: true,
							Default:  false,
							Description: "Flag indicating whether the certificates should be " +
								"deleted with the universe. False by default.",
						},
						"delete_backups": {
							Type:     schema.TypeBool,
							Optional: true,
							Default:  false,
							Description: "Flag indicating whether the backups should be " +
								"deleted with the universe. False by default.",
						},
						"force_delete": {
							Type:        schema.TypeBool,
							Optional:    true,
							Default:     false,
							Description: "Force delete universe with errors. False by default.",
						},
					},
				},
			},
			// Universe Fields
			"root_ca": {
				Type:     schema.TypeString,
				Optional: true,
				Computed: true,
				DiffSuppressFunc: func(k, old, new string, d *schema.ResourceData) bool {
					// When TLS is enabled and this field is not set in the config, YBA creates
					// and assigns a root CA automatically. Suppress the diff so that the
					// auto-assigned UUID does not appear as a change on subsequent plans.
					// An explicit value in config always takes effect.
					return len(old) > 0 && new == ""
				},
				Description: "The UUID of the rootCA used for node-to-node TLS encryption." +
					" When not set, YBA creates and assigns a root CA automatically." +
					" A change on an existing universe rotates node-to-node encryption to the" +
					" new certificate, and also client-to-node encryption when one root" +
					" certificate serves both and `client_root_ca` is not set. Nodes restart" +
					" according to `node_restart_settings`. When the certificate is a Terraform" +
					" resource, set `lifecycle { create_before_destroy = true }` on it, so" +
					" that the new certificate exists before Terraform deletes the old one.",
			},
			"client_root_ca": {
				Type:     schema.TypeString,
				Optional: true,
				Computed: true,
				DiffSuppressFunc: func(k, old, new string, d *schema.ResourceData) bool {
					// When TLS is enabled and this field is not set in the config, YBA creates
					// and assigns a root CA automatically. Suppress the diff so that the
					// auto-assigned UUID does not appear as a change on subsequent plans.
					// An explicit value in config always takes effect.
					return len(old) > 0 && new == ""
				},
				Description: "The UUID of the clientRootCA to be used to generate client" +
					" certificates and facilitate TLS communication between server and client." +
					" When set to a different value than root_ca, separate certificates are used" +
					" for node-to-node and client-to-node TLS. May be set without root_ca" +
					" (e.g. when node-to-node encryption is disabled but client-to-node" +
					" encryption is enabled); in that case YBA auto-generates a root CA for" +
					" node-to-node if needed and uses the provided value for client-to-node." +
					" When not set, root_ca is reused for client-to-node TLS." +
					" A change on an existing universe rotates client-to-node encryption to" +
					" the new certificate. Nodes restart according to `node_restart_settings`." +
					" When the certificate is a Terraform resource, set" +
					" `lifecycle { create_before_destroy = true }` on it, as for `root_ca`.",
			},
			"cert_rotation": {
				Type:     schema.TypeList,
				Optional: true,
				MaxItems: 1,
				Description: "Triggers that re-issue the server certificates of each node " +
					"from the current root certificate, which must be a self-signed " +
					"certificate. YugabyteDB Anywhere issues these server certificates with a " +
					"1-year lifetime by default. A change of a trigger from one non-empty " +
					"value to another rotates the certificates on the next apply. The first " +
					"value of a trigger, at creation, on an existing universe or after an " +
					"import, does not rotate: to rotate a universe that has no trigger yet, " +
					"add the trigger, apply, and then change it. Removing a trigger does " +
					"nothing. Nodes restart according to " +
					"`node_restart_settings`. To move to another root certificate, change " +
					"`root_ca` or `client_root_ca` instead, and do not change a trigger in the " +
					"same apply: that runs a second rotation, with a second restart of every node.",
				Elem: &schema.Resource{
					Schema: map[string]*schema.Schema{
						"server_cert_trigger": {
							Type:     schema.TypeString,
							Optional: true,
							Description: "Change it to re-issue the node-to-node server " +
								"certificates from the current `root_ca`, which must be a " +
								"self-signed certificate. Requires " +
								"`enable_node_to_node_encrypt`. When one root certificate serves " +
								"node-to-node and client-to-node encryption, the same task also " +
								"re-issues the client-to-node server certificates.",
						},
						"client_cert_trigger": {
							Type:     schema.TypeString,
							Optional: true,
							Description: "Change it to re-issue the client-to-node server " +
								"certificates from the current `client_root_ca`, which must be a " +
								"self-signed certificate. Requires " +
								"`enable_client_to_node_encrypt`. When one root certificate " +
								"serves node-to-node and client-to-node encryption, the same " +
								"task also re-issues the node-to-node server certificates.",
						},
					},
				},
			},
			"encryption_at_rest": encryptionAtRestSchema(),
			"arch": {
				Type:     schema.TypeString,
				Optional: true,
				Default:  "x86_64",
				ValidateFunc: validation.StringInSlice(
					[]string{"x86_64", "aarch64"}, false),
				Description: "The architecture of the universe nodes." +
					" Allowed values are x86_64 and aarch64.",
			},
			"full_move": {
				Type:     schema.TypeList,
				Optional: true,
				MaxItems: 1,
				Description: "Block controlling whether and how full-move-triggering " +
					"edits are permitted. A full move provisions new nodes with the " +
					"new configuration, migrates data from the old nodes, and " +
					"decommissions the old nodes; it requires temporary 2x node " +
					"capacity during migration and takes significantly longer than " +
					"in-place operations.",
				Elem: &schema.Resource{
					Schema: map[string]*schema.Schema{
						"allow": {
							Type:     schema.TypeBool,
							Optional: true,
							Default:  false,
							Description: "Explicit acknowledgment required to perform " +
								"operations that trigger a FULL MOVE on the Primary or " +
								"Read Replica Cluster: volume_size decrease (any " +
								"instance type); num_volumes change with same instance " +
								"type; storage_type change (any instance type). False " +
								"by default; set to true when the full-move " +
								"implications have been reviewed and accepted. " +
								"Plan-time validation rejects full-move-triggering " +
								"edits when allow = false, and apply-time pre-flight " +
								"aborts when YBA returns FULL_MOVE as the only valid " +
								"update option.",
						},
						"force": {
							Type:     schema.TypeBool,
							Optional: true,
							Default:  false,
							Description: "When true, perform a FULL MOVE even when YBA " +
								"reports that smart resize (in-place rolling update) " +
								"is also available for the planned edit. Intended for " +
								"specific one-off operations where the operator wants " +
								"the stronger guarantees of a full rebuild (fresh " +
								"nodes, no lingering state) over the speed and lower " +
								"cost of smart resize. Requires allow = true; setting " +
								"force = true with allow = false is rejected at plan " +
								"time. Has no effect when YBA does not return " +
								"FULL_MOVE as an option for the planned edit. " +
								"Recommended usage: revert to force = false after the " +
								"targeted operation completes. Leaving force = true " +
								"in configuration routes every subsequent eligible " +
								"edit through FULL MOVE, which requires 2x node " +
								"capacity during migration and takes significantly " +
								"longer than smart resize.",
						},
					},
				},
			},
			"clusters": {
				Type:     schema.TypeList,
				Required: true,
				Description: "Clusters of the universe: one `PRIMARY` cluster, and " +
					"optionally one `ASYNC` (read replica) cluster.",
				Elem: &schema.Resource{
					Schema: map[string]*schema.Schema{
						"uuid": {
							Type:        schema.TypeString,
							Computed:    true,
							Description: "Cluster UUID.",
						},
						"cluster_type": {
							Type:     schema.TypeString,
							Required: true,
							ValidateDiagFunc: validation.ToDiagFunc(validation.StringInSlice(
								[]string{"PRIMARY", "ASYNC"}, false)),
							Description: "The type of cluster, primary or read replica (async)." +
								" Allowed values are PRIMARY or ASYNC.",
						},
						"user_intent": {
							Type:     schema.TypeList,
							MaxItems: 1,
							Required: true,
							Elem:     userIntentSchema(),
							Description: "Configuration values used in universe creation. Only " +
								"these values can be updated.",
						},
						// When cloud_list is present the provider sets userAZSelected=true
						// on the request (mirroring the UI). With userAZSelected=true YBA
						// treats the per-AZ node counts as the source of truth and derives
						// user_intent.numNodes from their sum
						// (PlacementInfoUtil.java lines 574-598). Without cloud_list
						// userAZSelected stays false and user_intent.numNodes drives the
						// placement instead.
						"cloud_list": {
							Type:     schema.TypeList,
							Optional: true,
							Computed: true,
							Elem:     cloudListSchema(),
							Description: "Explicit per-zone placement for the universe. " +
								"When omitted, YBA distributes nodes across zones automatically.",
							// The SDK v2 may spuriously report HasChange=true for an
							// Optional+Computed TypeList nested inside a Required TypeList
							// parent when the user does not configure it: the SDK resets
							// the unconfigured child to its zero value (empty) instead of
							// carrying forward the prior Computed state. Suppress diffs that
							// reduce the list to zero elements so that unauthored cloud_list
							// blocks never produce a plan diff or trigger placement changes.
							DiffSuppressFunc: func(k, old, new string, d *schema.ResourceData) bool {
								return strings.HasSuffix(k, "cloud_list.#") && new == "0" &&
									old != "0"
							},
						},
					},
				},
			},
			"communication_ports": {
				Type:     schema.TypeList,
				Optional: true,
				Computed: true,
				MaxItems: 1,
				Description: "Communication ports. " +
					"See the universe edit actions guide for which ports can be changed " +
					"after creation and which trigger a full move when edited.",
				Elem: &schema.Resource{
					Schema: map[string]*schema.Schema{
						"master_http_port": {
							Type:        schema.TypeInt,
							Optional:    true,
							Computed:    true,
							Description: "Master HTTP port.",
						},
						"master_rpc_port": {
							Type:        schema.TypeInt,
							Optional:    true,
							Computed:    true,
							Description: "Master RPC port.",
						},
						"node_exporter_port": {
							Type:        schema.TypeInt,
							Optional:    true,
							Computed:    true,
							Description: "Node exporter port.",
						},
						"redis_server_http_port": {
							Type:        schema.TypeInt,
							Optional:    true,
							Computed:    true,
							Description: "Redis (YEDIS) server HTTP port. Cannot be changed after universe creation.",
						},
						"redis_server_rpc_port": {
							Type:        schema.TypeInt,
							Optional:    true,
							Computed:    true,
							Description: "Redis (YEDIS) server RPC port. Cannot be changed after universe creation.",
						},
						"tserver_http_port": {
							Type:        schema.TypeInt,
							Optional:    true,
							Computed:    true,
							Description: "TServer HTTP port.",
						},
						"tserver_rpc_port": {
							Type:        schema.TypeInt,
							Optional:    true,
							Computed:    true,
							Description: "TServer RPC port.",
						},
						"yql_server_http_port": {
							Type:        schema.TypeInt,
							Optional:    true,
							Computed:    true,
							Description: "YCQL server HTTP port. Cannot be changed after universe creation.",
						},
						"yql_server_rpc_port": {
							Type:        schema.TypeInt,
							Optional:    true,
							Computed:    true,
							Description: "YCQL server RPC port. Cannot be changed after universe creation.",
						},
						"ysql_server_http_port": {
							Type:        schema.TypeInt,
							Optional:    true,
							Computed:    true,
							Description: "YSQL server HTTP port. Cannot be changed after universe creation.",
						},
						"ysql_server_rpc_port": {
							Type:        schema.TypeInt,
							Optional:    true,
							Computed:    true,
							Description: "YSQL server RPC port. Cannot be changed after universe creation.",
						},
						"yb_controller_rpc_port": {
							Type:        schema.TypeInt,
							Optional:    true,
							Computed:    true,
							Description: "YB Controller RPC port. Cannot be changed after universe creation.",
						},
					},
				},
			},
			"node_details_set": {
				Type:     schema.TypeList,
				Computed: true,
				Elem:     nodeDetailsSetSchema(),
				Description: "Nodes of the universe, with their placement, addresses and state, " +
					"listed by `node_idx`.",
			},
			"db_version_upgrade_options": {
				Type:     schema.TypeList,
				Optional: true,
				MaxItems: 1,
				Description: "Options controlling the DB version upgrade path (UpgradeDBVersion). " +
					"By default finalize = false pauses the upgrade in PreFinalize state for a " +
					"monitoring phase; flip to true and re-apply to commit, or set " +
					"rollback = true to revert to the previous DB version.",
				Elem: &schema.Resource{
					Schema: map[string]*schema.Schema{
						"finalize": {
							Type:     schema.TypeBool,
							Optional: true,
							Default:  false,
							Description: "Whether to finalize the DB version upgrade. When false " +
								"(default), the upgrade pauses at PreFinalize state for a monitoring " +
								"phase; set to true and re-apply to commit when ready. When true, " +
								"FinalizeUpgrade is called automatically after the upgrade task " +
								"completes, and on the next apply for a universe still in " +
								"PreFinalize (for example after an interrupted apply).",
						},
						"rollback": {
							Type:     schema.TypeBool,
							Optional: true,
							Default:  false,
							Description: "Set to true to roll back a pending DB version upgrade " +
								"when db_version_upgrade_state is PreFinalize. Mutually exclusive " +
								"with finalize = true. After rollback the universe returns to Ready " +
								"state running the previous DB version. The provider automatically " +
								"resets this field to false in state after a successful rollback.",
						},
					},
				},
			},
			"node_restart_settings": utils.NodeRestartSettingsSchema(
				"Controls how node restarts are performed during upgrade operations "+
					"(DB version, GFlags, Systemd, Finalize, Rollback, certificate rotation). "+
					"When omitted, "+
					"YugabyteDB Anywhere platform defaults apply: Rolling strategy with "+
					"180000 ms (3 minutes) sleep after each master and TServer restart.",
				"Node restart strategy applied to all upgrade operations. "+
					"Allowed values: Rolling, Non-Rolling, Non-Restart. Defaults to "+
					"Rolling (YugabyteDB Anywhere platform default). TLS toggle always "+
					"uses Non-Rolling; ResizeNode and VMImageUpgrade always use Rolling, "+
					"regardless of this setting.",
				utils.UpgradeOptionRolling, utils.UpgradeOptionNonRolling,
				utils.UpgradeOptionNonRestart),
			"db_version_upgrade_state": {
				Type:     schema.TypeString,
				Computed: true,
				Description: "Current DB version upgrade state reported by YugabyteDB Anywhere. " +
					"Possible values: Ready, Upgrading, UpgradeFailed, PreFinalize, Finalizing, " +
					"FinalizeFailed, RollingBack, RollbackFailed.",
			},
		},
	}
}

// accessKeyCodeUnknownInPlan returns true when the access_key_code for the
// given clusterType is unknown in the raw plan -- meaning its value comes from
// a data source that Terraform has deferred to after apply (e.g. because the
// provider resource it depends on is being modified in the same apply).
//
// An unknown raw-plan value (cty.UnknownVal) must be distinguished from an
// explicitly-null value (cty.NullVal), which is what Terraform produces when
// the user removes the field from their config entirely. Only the unknown case
// should suppress the plan-time validation; the null case is a real omission
// and must still be rejected.
func accessKeyCodeUnknownInPlan(d *schema.ResourceDiff, clusterType string) bool {
	rawPlan := d.GetRawPlan()
	if rawPlan == cty.NilVal || !rawPlan.IsKnown() || rawPlan.IsNull() {
		return false
	}
	clusters := rawPlan.GetAttr("clusters")
	if !clusters.IsKnown() || clusters.IsNull() {
		return false
	}
	for _, clusterVal := range clusters.AsValueSlice() {
		if !clusterVal.IsKnown() || clusterVal.IsNull() {
			continue
		}
		ct := clusterVal.GetAttr("cluster_type")
		if !ct.IsKnown() || ct.IsNull() || ct.AsString() != clusterType {
			continue
		}
		ui := clusterVal.GetAttr("user_intent")
		if !ui.IsKnown() || ui.IsNull() {
			return false
		}
		uiSlice := ui.AsValueSlice()
		if len(uiSlice) == 0 {
			return false
		}
		akc := uiSlice[0].GetAttr("access_key_code")
		return !akc.IsKnown()
	}
	return false
}

// cloudListInRawConfig returns true when cloud_list is explicitly authored in
// the HCL config for cluster i. For a TypeList nested inside another TypeList,
// an absent block can surface as either a null value or a zero-length list in
// the raw cty config depending on SDK internals, so we reject both.
func cloudListInRawConfig(d *schema.ResourceDiff, i int) bool {
	rawConfig := d.GetRawConfig()
	if rawConfig == cty.NilVal || !rawConfig.IsKnown() || rawConfig.IsNull() {
		return false
	}
	clusters := rawConfig.GetAttr("clusters")
	if !clusters.IsKnown() || clusters.IsNull() {
		return false
	}
	clusterSlice := clusters.AsValueSlice()
	if i >= len(clusterSlice) {
		return false
	}
	clusterVal := clusterSlice[i]
	if !clusterVal.IsKnown() || clusterVal.IsNull() {
		return false
	}
	cloudListVal := clusterVal.GetAttr("cloud_list")
	if cloudListVal == cty.NilVal || !cloudListVal.IsKnown() || cloudListVal.IsNull() {
		return false
	}
	t := cloudListVal.Type()
	if !t.IsListType() && !t.IsTupleType() && !t.IsSetType() {
		return false
	}
	return cloudListVal.LengthInt() > 0
}

func getClusterByType(clusters []client.Cluster, clusterType string) (client.Cluster, bool) {

	for _, v := range clusters {
		if v.ClusterType == clusterType {
			return v, true
		}
	}
	return client.Cluster{}, false
}

func resourceUniverseDiff() schema.CustomizeDiffFunc {
	return customdiff.All(
		validateEncryptionAtRestDiff,
		validateReadReplicaMatchesPrimary,
		customdiff.ValidateValue("clusters", func(ctx context.Context, value,
			meta interface{}) error {
			// Exactly one PRIMARY cluster and at most one ASYNC cluster are allowed.
			// The YBA API enforces both constraints server-side; catch them at plan time.
			primaryCount := 0
			asyncCount := 0
			for _, clRaw := range value.([]interface{}) {
				cl, ok := clRaw.(map[string]interface{})
				if !ok {
					continue
				}
				switch cl["cluster_type"] {
				case "PRIMARY":
					primaryCount++
				case "ASYNC":
					asyncCount++
				}
			}
			if primaryCount != 1 {
				return fmt.Errorf(
					"exactly one cluster with cluster_type \"PRIMARY\" is required, got %d",
					primaryCount,
				)
			}
			if asyncCount > 1 {
				return fmt.Errorf(
					"at most one cluster with cluster_type \"ASYNC\" is allowed, got %d",
					asyncCount,
				)
			}
			return nil
		}),
		customdiff.ValidateChange(
			"clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				// Update pairs each cluster block with YBA's cluster at the
				// same index, and YBA lists the primary first. A read replica
				// added to an existing universe therefore goes after PRIMARY.
				oldList, newList := old.([]interface{}), new.([]interface{})
				if len(oldList) == 0 || len(newList) <= len(oldList) {
					return nil
				}
				if buildClusters(newList)[0].ClusterType != "PRIMARY" {
					return errors.New("to add a read replica to an existing universe, " +
						"put the ASYNC clusters block after the PRIMARY clusters block")
				}
				return nil
			},
		),
		customdiff.ValidateChange(
			"clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				// if not a new universe, prevent systemD disablement
				newClusterSet := buildClusters(new.([]interface{}))
				if len(old.([]interface{})) != 0 {
					oldClusterSet := buildClusters(old.([]interface{}))
					oldPrimaryCluster, isPresent := getClusterByType(oldClusterSet, "PRIMARY")
					if isPresent {
						newPrimaryCluster, isNewPresent := getClusterByType(
							newClusterSet,
							"PRIMARY",
						)
						if isNewPresent {
							if oldPrimaryCluster.UserIntent.GetUseSystemd() &&
								!newPrimaryCluster.UserIntent.GetUseSystemd() {
								return errors.New("Cannot disable Systemd")
							}
						}
					}
				}
				return nil
			},
		),
		customdiff.IfValue("full_move.0.allow",
			func(ctx context.Context, value, meta interface{}) bool {
				return !value.(bool)
			},
			customdiff.ValidateChange(
				"clusters",
				func(ctx context.Context, old, new, m interface{}) error {
					// if not a new universe, prevent decrease in volume size in primary
					// unless full_move { allow = true } (outer IfValue gate). Shrink triggers
					// a FULL MOVE: new nodes are provisioned with
					// the smaller volume, data is migrated, and old nodes are
					// decommissioned. Requires 2x capacity and takes significantly
					// longer than smart resize; the flag is the user's explicit
					// acknowledgment.
					newClusterSet := buildClusters(new.([]interface{}))
					if len(old.([]interface{})) != 0 {
						oldClusterSet := buildClusters(old.([]interface{}))
						oldPrimaryCluster, isPresent := getClusterByType(oldClusterSet, "PRIMARY")
						if isPresent {
							newPrimaryCluster, isNewPresent := getClusterByType(
								newClusterSet,
								"PRIMARY",
							)
							if isNewPresent {
								if oldPrimaryCluster.UserIntent.DeviceInfo.GetVolumeSize() >
									newPrimaryCluster.UserIntent.DeviceInfo.GetVolumeSize() {
									return errors.New(
										"volume_size decrease on the Primary Cluster " +
											"triggers a FULL MOVE (new nodes provisioned " +
											"with the smaller volume, data migrated, old " +
											"nodes decommissioned; requires 2x capacity " +
											"and takes significantly longer than smart " +
											"resize); to proceed, set full_move { allow = " +
											"true } on the universe resource to acknowledge " +
											"these implications")
								}
							}
						}
					}
					return nil
				},
			),
		),
		customdiff.IfValue("full_move.0.allow",
			func(ctx context.Context, value, meta interface{}) bool {
				return !value.(bool)
			},
			customdiff.ValidateChange(
				"clusters",
				func(ctx context.Context, old, new, m interface{}) error {
					// num_volumes change with same instance type: full move via
					// UpdatePrimaryCluster or UpdateReadOnlyCluster. Plan-time IfValue
					// gate on full_move.allow has already enforced user consent for both
					// PRIMARY and RR paths.
					newClusterSet := buildClusters(new.([]interface{}))
					if len(old.([]interface{})) != 0 {
						oldClusterSet := buildClusters(old.([]interface{}))
						oldPrimaryCluster, isPresent := getClusterByType(oldClusterSet, "PRIMARY")
						if isPresent {
							newPrimaryCluster, isNewPresent := getClusterByType(
								newClusterSet,
								"PRIMARY",
							)
							if isNewPresent {
								if (oldPrimaryCluster.UserIntent.GetInstanceType() ==
									newPrimaryCluster.UserIntent.GetInstanceType()) &&
									(oldPrimaryCluster.UserIntent.DeviceInfo.GetNumVolumes() !=
										newPrimaryCluster.UserIntent.DeviceInfo.GetNumVolumes()) {
									return errors.New(
										"num_volumes change on the Primary Cluster " +
											"with same instance type triggers a FULL " +
											"MOVE (new nodes provisioned with the new " +
											"volume count, data migrated, old nodes " +
											"decommissioned; requires 2x capacity and " +
											"takes significantly longer than in-place " +
											"operations); to proceed, set " +
											"full_move { allow = true } on the universe " +
											"resource to acknowledge these implications")
								}
							}
						}
					}
					return nil
				},
			),
		),
		customdiff.IfValue("full_move.0.allow",
			func(ctx context.Context, value, meta interface{}) bool {
				return !value.(bool)
			},
			customdiff.ValidateChange(
				"clusters",
				func(ctx context.Context, old, new, m interface{}) error {
					// PRIMARY storage_type change: YBA handles this via full move
					// only (no cloud-provider in-place conversion path is wired).
					// Gated on full_move.allow for the same reasons as volume_size
					// shrink and num_volumes change.
					if len(old.([]interface{})) == 0 {
						return nil
					}
					oldClusterSet := buildClusters(old.([]interface{}))
					newClusterSet := buildClusters(new.([]interface{}))
					oldPrimary, oldOK := getClusterByType(oldClusterSet, "PRIMARY")
					newPrimary, newOK := getClusterByType(newClusterSet, "PRIMARY")
					if !oldOK || !newOK {
						return nil
					}
					oldST := oldPrimary.UserIntent.DeviceInfo.GetStorageType()
					newST := newPrimary.UserIntent.DeviceInfo.GetStorageType()
					if oldST == newST {
						return nil
					}
					return fmt.Errorf(
						"storage_type change from %s to %s on the Primary Cluster "+
							"triggers a FULL MOVE (new nodes provisioned with the "+
							"new storage type, data migrated, old nodes "+
							"decommissioned; requires 2x capacity and takes "+
							"significantly longer than in-place operations); to "+
							"proceed, set full_move { allow = true } on the universe "+
							"resource to acknowledge these implications",
						oldST, newST)
				},
			),
		),
		customdiff.ValidateChange(
			"clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				// Validate storage_type transitions for shape, independent of
				// full_move.allow. Always runs because these are config errors that
				// would fail at YBA anyway, catching them at plan time gives the
				// user a clearer message than a YBA 400.
				if len(old.([]interface{})) == 0 {
					return nil
				}
				oldClusterSet := buildClusters(old.([]interface{}))
				newClusterSet := buildClusters(new.([]interface{}))
				oldPrimary, oldOK := getClusterByType(oldClusterSet, "PRIMARY")
				newPrimary, newOK := getClusterByType(newClusterSet, "PRIMARY")
				if !oldOK || !newOK {
					return nil
				}
				oldST := oldPrimary.UserIntent.DeviceInfo.GetStorageType()
				newST := newPrimary.UserIntent.DeviceInfo.GetStorageType()
				if oldST == newST {
					return nil
				}

				// Reject cross-cloud transitions. Both values must be non-empty;
				// empty-to-non-empty is legitimate on the create path (no old state).
				if oldST != "" && newST != "" {
					oldCloud := storageTypeCloud(oldST)
					newCloud := storageTypeCloud(newST)
					if oldCloud != "" && newCloud != "" && oldCloud != newCloud {
						return fmt.Errorf(
							"storage_type cannot change from %s (cloud: %s) to %s "+
								"(cloud: %s) on the Primary Cluster: a universe's "+
								"provider cannot change after creation, so cross-cloud "+
								"storage_type transitions are not possible; check that "+
								"the new storage_type is valid for the configured "+
								"provider",
							oldST, oldCloud, newST, newCloud)
					}
				}

				// Enforce iops/throughput presence and range for the new storage_type.
				// The old storage_type's requirements don't apply; we're transitioning
				// away from them.
				di := newPrimary.UserIntent.DeviceInfo
				if errs := validateDeviceInfoIopsThroughput(
					newST, di.GetDiskIops(), di.GetThroughput(),
					"Primary Cluster device_info",
				); len(errs) > 0 {
					return fmt.Errorf("%s", strings.Join(errs, "; "))
				}
				return nil
			},
		),
		customdiff.ValidateChange(
			"clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				// Validate dedicated master storage_type transitions for shape,
				// independent of full_move.allow. Mirrors the TServer validator above.
				if len(old.([]interface{})) == 0 {
					return nil
				}
				oldClusters := buildClusters(old.([]interface{}))
				newClusters := buildClusters(new.([]interface{}))
				oldPrimary, oldOK := getClusterByType(oldClusters, "PRIMARY")
				newPrimary, newOK := getClusterByType(newClusters, "PRIMARY")
				if !oldOK || !newOK || !newPrimary.UserIntent.GetDedicatedNodes() {
					return nil
				}
				oldMDI := oldPrimary.UserIntent.MasterDeviceInfo
				newMDI := newPrimary.UserIntent.MasterDeviceInfo
				if oldMDI == nil || newMDI == nil {
					return nil
				}
				oldST := oldMDI.GetStorageType()
				newST := newMDI.GetStorageType()
				if oldST == newST {
					return nil
				}
				// Reject cross-cloud transitions on master storage_type.
				if oldST != "" && newST != "" {
					oldCloud := storageTypeCloud(oldST)
					newCloud := storageTypeCloud(newST)
					if oldCloud != "" && newCloud != "" && oldCloud != newCloud {
						return fmt.Errorf(
							"dedicated_masters.device_info.storage_type cannot change "+
								"from %s (cloud: %s) to %s (cloud: %s): a universe's "+
								"provider cannot change after creation, so cross-cloud "+
								"storage_type transitions are not possible",
							oldST, oldCloud, newST, newCloud)
					}
				}
				// Enforce iops/throughput presence and range for the new master storage_type.
				if errs := validateDeviceInfoIopsThroughput(
					newST, newMDI.GetDiskIops(), newMDI.GetThroughput(),
					"dedicated_masters.device_info",
				); len(errs) > 0 {
					return fmt.Errorf("%s", strings.Join(errs, "; "))
				}
				return nil
			},
		),
		customdiff.IfValue("full_move.0.allow",
			func(ctx context.Context, value, meta interface{}) bool {
				return !value.(bool)
			},
			customdiff.ValidateChange(
				"clusters",
				func(ctx context.Context, old, new, m interface{}) error {
					// RR storage_type change: YBA handles this via full move only,
					// routed through UpdateReadOnlyCluster. Gated on full_move.allow,
					// consistent with PRIMARY storage_type behavior.
					if len(old.([]interface{})) == 0 {
						return nil
					}
					oldClusterSet := buildClusters(old.([]interface{}))
					newClusterSet := buildClusters(new.([]interface{}))
					oldRR, oldOK := getClusterByType(oldClusterSet, "ASYNC")
					newRR, newOK := getClusterByType(newClusterSet, "ASYNC")
					if !oldOK || !newOK {
						return nil
					}
					oldST := oldRR.UserIntent.DeviceInfo.GetStorageType()
					newST := newRR.UserIntent.DeviceInfo.GetStorageType()
					if oldST == newST {
						return nil
					}
					return fmt.Errorf(
						"storage_type change from %s to %s on the Read Replica "+
							"Cluster triggers a FULL MOVE (new nodes provisioned "+
							"with the new storage type, data migrated, old nodes "+
							"decommissioned; requires 2x capacity and takes "+
							"significantly longer than in-place operations); to "+
							"proceed, set full_move { allow = true } on the universe "+
							"resource to acknowledge these implications",
						oldST, newST)
				},
			),
		),
		customdiff.ValidateChange(
			"clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				// Validate RR storage_type transitions for shape, independent of
				// full_move.allow. Same logic as PRIMARY shape validator: reject
				// cross-cloud transitions and enforce iops/throughput requirements
				// on the new storage_type.
				if len(old.([]interface{})) == 0 {
					return nil
				}
				oldClusterSet := buildClusters(old.([]interface{}))
				newClusterSet := buildClusters(new.([]interface{}))
				oldRR, oldOK := getClusterByType(oldClusterSet, "ASYNC")
				newRR, newOK := getClusterByType(newClusterSet, "ASYNC")
				if !oldOK || !newOK {
					return nil
				}
				oldST := oldRR.UserIntent.DeviceInfo.GetStorageType()
				newST := newRR.UserIntent.DeviceInfo.GetStorageType()
				if oldST == newST {
					return nil
				}

				// Reject cross-cloud transitions.
				if oldST != "" && newST != "" {
					oldCloud := storageTypeCloud(oldST)
					newCloud := storageTypeCloud(newST)
					if oldCloud != "" && newCloud != "" && oldCloud != newCloud {
						return fmt.Errorf(
							"storage_type cannot change from %s (cloud: %s) to %s "+
								"(cloud: %s) on the Read Replica Cluster: a "+
								"universe's provider cannot change after creation, "+
								"so cross-cloud storage_type transitions are not "+
								"possible",
							oldST, oldCloud, newST, newCloud)
					}
				}

				// Enforce iops/throughput presence and range for the new storage_type.
				di := newRR.UserIntent.DeviceInfo
				if errs := validateDeviceInfoIopsThroughput(
					newST, di.GetDiskIops(), di.GetThroughput(),
					"Read Replica Cluster device_info",
				); len(errs) > 0 {
					return fmt.Errorf("%s", strings.Join(errs, "; "))
				}
				return nil
			},
		),
		customdiff.IfValue("full_move.0.allow",
			func(ctx context.Context, value, meta interface{}) bool {
				return !value.(bool)
			},
			customdiff.ValidateChange(
				"clusters",
				func(ctx context.Context, old, new, m interface{}) error {
					// RR volume_size decrease triggers a FULL MOVE via
					// UpdateReadOnlyCluster (YBA's smart resize cannot shrink
					// volumes). Gated on full_move.allow for the same reasons as
					// PRIMARY shrink. Fires regardless of instance_type change,
					// since shrink is always a full move.
					newClusterSet := buildClusters(new.([]interface{}))
					if len(old.([]interface{})) == 0 {
						return nil
					}
					oldClusterSet := buildClusters(old.([]interface{}))
					oldRR, isPresent := getClusterByType(oldClusterSet, "ASYNC")
					if !isPresent {
						return nil
					}
					newRR, isNewPresent := getClusterByType(newClusterSet, "ASYNC")
					if !isNewPresent {
						return nil
					}
					if oldRR.UserIntent.DeviceInfo.GetVolumeSize() <=
						newRR.UserIntent.DeviceInfo.GetVolumeSize() {
						return nil
					}
					return errors.New(
						"volume_size decrease on the Read Replica Cluster " +
							"triggers a FULL MOVE (new nodes provisioned with the " +
							"smaller volume, data migrated from primary, old nodes " +
							"decommissioned; requires 2x capacity and takes " +
							"significantly longer than smart resize); to proceed, " +
							"set full_move { allow = true } on the universe resource " +
							"to acknowledge these implications")
				},
			),
		),
		customdiff.IfValue("full_move.0.allow",
			func(ctx context.Context, value, meta interface{}) bool {
				return !value.(bool)
			},
			customdiff.ValidateChange(
				"clusters",
				func(ctx context.Context, old, new, m interface{}) error {
					// RR num_volumes change with same instance type triggers a
					// FULL MOVE via UpdateReadOnlyCluster (no in-place path for
					// disk count changes). Gated on full_move.allow for the same
					// reasons as PRIMARY num_volumes change. With instance-type
					// change, the full move is already happening via the existing
					// path and this validator does not fire. Volume_size changes
					// are handled by the dedicated RR volume_size validator above.
					newClusterSet := buildClusters(new.([]interface{}))
					if len(old.([]interface{})) == 0 {
						return nil
					}
					oldClusterSet := buildClusters(old.([]interface{}))
					oldRR, isPresent := getClusterByType(oldClusterSet, "ASYNC")
					if !isPresent {
						return nil
					}
					newRR, isNewPresent := getClusterByType(newClusterSet, "ASYNC")
					if !isNewPresent {
						return nil
					}
					if (oldRR.UserIntent.GetInstanceType() ==
						newRR.UserIntent.GetInstanceType()) &&
						(oldRR.UserIntent.DeviceInfo.GetNumVolumes() !=
							newRR.UserIntent.DeviceInfo.GetNumVolumes()) {
						return errors.New(
							"num_volumes change on the Read Replica Cluster " +
								"with same instance type triggers a FULL MOVE " +
								"(new nodes provisioned with the new volume " +
								"count, data migrated, old nodes decommissioned; " +
								"requires 2x capacity and takes significantly " +
								"longer than in-place operations); to proceed, " +
								"set full_move { allow = true } on the universe " +
								"resource to acknowledge these implications")
					}
					return nil
				},
			),
		),
		customdiff.IfValue("full_move.0.allow",
			func(ctx context.Context, value, meta interface{}) bool {
				return !value.(bool)
			},
			customdiff.ValidateChange(
				"clusters",
				func(ctx context.Context, old, new, m interface{}) error {
					// dedicated_masters volume_size decrease: YBA handles this via a
					// FULL MOVE on master nodes (same mechanics as TServer volume_size
					// decrease). Gated on full_move.allow for the same reasons.
					if len(old.([]interface{})) == 0 {
						return nil
					}
					oldClusters := buildClusters(old.([]interface{}))
					newClusters := buildClusters(new.([]interface{}))
					oldPrimary, oldOK := getClusterByType(oldClusters, "PRIMARY")
					newPrimary, newOK := getClusterByType(newClusters, "PRIMARY")
					if !oldOK || !newOK {
						return nil
					}
					if !newPrimary.UserIntent.GetDedicatedNodes() {
						return nil
					}
					oldMDI := oldPrimary.UserIntent.MasterDeviceInfo
					newMDI := newPrimary.UserIntent.MasterDeviceInfo
					if oldMDI == nil || newMDI == nil {
						return nil
					}
					if oldMDI.GetVolumeSize() > newMDI.GetVolumeSize() {
						return errors.New(
							"dedicated_masters.device_info.volume_size decrease " +
								"triggers a FULL MOVE on master nodes (new master " +
								"nodes provisioned with the smaller volume, data " +
								"migrated, old master nodes decommissioned; requires " +
								"2x capacity and takes significantly longer than smart " +
								"resize); to proceed, set full_move { allow = true } on " +
								"the universe resource to acknowledge these implications")
					}
					return nil
				},
			),
		),
		customdiff.IfValue("full_move.0.allow",
			func(ctx context.Context, value, meta interface{}) bool {
				return !value.(bool)
			},
			customdiff.ValidateChange(
				"clusters",
				func(ctx context.Context, old, new, m interface{}) error {
					// dedicated_masters num_volumes change with the same master
					// instance_type triggers a FULL MOVE on master nodes. Gated on
					// full_move.allow for the same reasons as TServer num_volumes change.
					if len(old.([]interface{})) == 0 {
						return nil
					}
					oldClusters := buildClusters(old.([]interface{}))
					newClusters := buildClusters(new.([]interface{}))
					oldPrimary, oldOK := getClusterByType(oldClusters, "PRIMARY")
					newPrimary, newOK := getClusterByType(newClusters, "PRIMARY")
					if !oldOK || !newOK {
						return nil
					}
					if !newPrimary.UserIntent.GetDedicatedNodes() {
						return nil
					}
					oldMDI := oldPrimary.UserIntent.MasterDeviceInfo
					newMDI := newPrimary.UserIntent.MasterDeviceInfo
					if oldMDI == nil || newMDI == nil {
						return nil
					}
					if oldMDI.GetNumVolumes() != newMDI.GetNumVolumes() {
						return errors.New(
							"dedicated_masters.device_info.num_volumes change " +
								"triggers a FULL MOVE on master nodes (new master " +
								"nodes provisioned with the new volume count, data " +
								"migrated, old master nodes decommissioned; requires " +
								"2x capacity and takes significantly longer than " +
								"in-place operations); to proceed, set full_move { allow" +
								" = true } on the universe resource to acknowledge " +
								"these implications")
					}
					return nil
				},
			),
		),
		customdiff.IfValue("full_move.0.allow",
			func(ctx context.Context, value, meta interface{}) bool {
				return !value.(bool)
			},
			customdiff.ValidateChange(
				"clusters",
				func(ctx context.Context, old, new, m interface{}) error {
					// dedicated_masters storage_type change triggers a FULL MOVE on
					// master nodes (same mechanics as TServer storage_type change).
					// Gated on full_move.allow for the same reasons.
					if len(old.([]interface{})) == 0 {
						return nil
					}
					oldClusters := buildClusters(old.([]interface{}))
					newClusters := buildClusters(new.([]interface{}))
					oldPrimary, oldOK := getClusterByType(oldClusters, "PRIMARY")
					newPrimary, newOK := getClusterByType(newClusters, "PRIMARY")
					if !oldOK || !newOK {
						return nil
					}
					if !newPrimary.UserIntent.GetDedicatedNodes() {
						return nil
					}
					oldMDI := oldPrimary.UserIntent.MasterDeviceInfo
					newMDI := newPrimary.UserIntent.MasterDeviceInfo
					if oldMDI == nil || newMDI == nil {
						return nil
					}
					oldST := oldMDI.GetStorageType()
					newST := newMDI.GetStorageType()
					if oldST == newST {
						return nil
					}
					return fmt.Errorf(
						"dedicated_masters.device_info.storage_type change from %s "+
							"to %s triggers a FULL MOVE on master nodes (new master "+
							"nodes provisioned with the new storage type, data "+
							"migrated, old master nodes decommissioned; requires 2x "+
							"capacity and takes significantly longer than in-place "+
							"operations); to proceed, set full_move { allow = true } on "+
							"the universe resource to acknowledge these implications",
						oldST, newST)
				},
			),
		),
		customdiff.ValidateChange(
			"clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				// UltraSSD_LRS and PremiumV2_LRS (Azure) cannot be smart-resized
				// without downtime. The ResizeNode API rejects volume-size increases
				// on these types. Surface this at plan time for both TServer and
				// dedicated master so users get a clear error before apply.
				if len(old.([]interface{})) == 0 {
					return nil
				}
				oldClusters := buildClusters(old.([]interface{}))
				newClusters := buildClusters(new.([]interface{}))
				oldPrimary, oldOK := getClusterByType(oldClusters, "PRIMARY")
				newPrimary, newOK := getClusterByType(newClusters, "PRIMARY")
				if !oldOK || !newOK {
					return nil
				}
				// TServer check.
				tserverST := oldPrimary.UserIntent.DeviceInfo.GetStorageType()
				if storageTypesNoSmartResize[tserverST] &&
					oldPrimary.UserIntent.DeviceInfo.GetVolumeSize() <
						newPrimary.UserIntent.DeviceInfo.GetVolumeSize() {
					return fmt.Errorf(
						"storage_type %s does not support online volume resize "+
							"(Azure limitation); to expand volume size on this "+
							"storage type, destroy and recreate the universe",
						tserverST)
				}
				// Dedicated master check.
				oldMDI := oldPrimary.UserIntent.MasterDeviceInfo
				newMDI := newPrimary.UserIntent.MasterDeviceInfo
				if oldMDI != nil && newMDI != nil {
					masterST := oldMDI.GetStorageType()
					if storageTypesNoSmartResize[masterST] &&
						oldMDI.GetVolumeSize() < newMDI.GetVolumeSize() {
						return fmt.Errorf(
							"dedicated_masters.device_info.storage_type %s does "+
								"not support online volume resize (Azure limitation); "+
								"to expand master volume size on this storage type, "+
								"destroy and recreate the universe",
							masterST)
					}
				}
				return nil
			},
		),
		customdiff.ValidateChange(
			"clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				// check if universe name of the clusters are the same
				newClusterSet := buildClusters(new.([]interface{}))
				newPrimary, isPresent := getClusterByType(newClusterSet, "PRIMARY")
				newReadOnly, isRRPresnt := getClusterByType(newClusterSet, "ASYNC")
				if isPresent && isRRPresnt {
					if newPrimary.UserIntent.UniverseName == nil {
						return errors.New("Universe name cannot be empty")
					}
					if newReadOnly.UserIntent.UniverseName == nil {
						return errors.New("Universe name cannot be empty")
					}
					if newPrimary.UserIntent.GetUniverseName() !=
						newReadOnly.UserIntent.GetUniverseName() {
						return errors.New("Cannot have different universe names for Primary " +
							"and Read Only clusters")
					}
				}
				return nil
			},
		),
		customdiff.ValidateChange(
			"clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				// check if software version of the clusters are the same
				newClusterSet := buildClusters(new.([]interface{}))
				newPrimary, isPresent := getClusterByType(newClusterSet, "PRIMARY")
				newReadOnly, isRRPresnt := getClusterByType(newClusterSet, "ASYNC")
				if len(old.([]interface{})) != 0 {
					if isPresent && isRRPresnt {
						if newPrimary.UserIntent.GetYbSoftwareVersion() !=
							newReadOnly.UserIntent.GetYbSoftwareVersion() {
							return errors.New(
								"cannot have different software versions for Primary " +
									"and Read Only clusters",
							)
						}
					}
				}
				return nil
			},
		),
		customdiff.ValidateChange(
			"clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				// check if systemD setting of the clusters are the same
				newClusterSet := buildClusters(new.([]interface{}))
				newPrimary, isPresent := getClusterByType(newClusterSet, "PRIMARY")
				newReadOnly, isRRPresnt := getClusterByType(newClusterSet, "ASYNC")
				if isPresent && isRRPresnt {
					if newPrimary.UserIntent.GetUseSystemd() !=
						newReadOnly.UserIntent.GetUseSystemd() {
						return errors.New("Cannot have different systemD settings for Primary " +
							"and Read Only clusters")
					}
				}
				return nil
			},
		),
		func(ctx context.Context, d *schema.ResourceDiff, m interface{}) error {
			// Reject HCL that sets both specific_gflags and the deprecated
			// flat master_gflags / tserver_gflags maps. Check raw HCL only;
			// merged state is unreliable here because YBA always populates
			// SpecificGFlags on Read.
			rawConfig := d.GetRawConfig()
			if rawConfig == cty.NilVal || !rawConfig.IsKnown() || rawConfig.IsNull() {
				return nil
			}
			clusters := rawConfig.GetAttr("clusters")
			if !clusters.IsKnown() || clusters.IsNull() {
				return nil
			}
			for i, clusterVal := range clusters.AsValueSlice() {
				if !clusterVal.IsKnown() || clusterVal.IsNull() {
					continue
				}
				uiVal := clusterVal.GetAttr("user_intent")
				if uiVal == cty.NilVal || !uiVal.IsKnown() || uiVal.IsNull() {
					continue
				}
				uiType := uiVal.Type()
				if (!uiType.IsListType() && !uiType.IsTupleType()) ||
					uiVal.LengthInt() == 0 {
					continue
				}
				ui := uiVal.AsValueSlice()[0]
				if !ui.IsKnown() || ui.IsNull() {
					continue
				}
				if !ctyHasNonEmptyBlock(ui, "specific_gflags") {
					continue
				}
				if ctyHasNonEmptyMap(ui, "master_gflags") ||
					ctyHasNonEmptyMap(ui, "tserver_gflags") {
					return fmt.Errorf(
						"clusters[%d]: specific_gflags and the deprecated "+
							"master_gflags / tserver_gflags fields are mutually "+
							"exclusive. Remove master_gflags / tserver_gflags "+
							"and place all flags under "+
							"specific_gflags.per_process",
						i,
					)
				}
			}
			return nil
		},
		func(ctx context.Context, d *schema.ResourceDiff, m interface{}) error {
			// inherit_from_primary is only valid on a Read Replica (ASYNC).
			// YBA rejects it on PRIMARY in both the universe-create validator
			// (UniverseDefinitionTaskParams.validateUserIntent) and the
			// UpgradeGFlags task (UpgradeWithGFlags.verifySpecificGFlags).
			// Catch it at plan time so the error surfaces before any API call.
			rawConfig := d.GetRawConfig()
			if rawConfig == cty.NilVal || !rawConfig.IsKnown() || rawConfig.IsNull() {
				return nil
			}
			clusters := rawConfig.GetAttr("clusters")
			if !clusters.IsKnown() || clusters.IsNull() {
				return nil
			}
			for i, clusterVal := range clusters.AsValueSlice() {
				if !clusterVal.IsKnown() || clusterVal.IsNull() {
					continue
				}
				ctVal := clusterVal.GetAttr("cluster_type")
				if !ctVal.IsKnown() || ctVal.IsNull() {
					continue
				}
				if ctVal.AsString() != "PRIMARY" {
					continue
				}
				uiVal := clusterVal.GetAttr("user_intent")
				if uiVal == cty.NilVal || !uiVal.IsKnown() || uiVal.IsNull() {
					continue
				}
				uiType := uiVal.Type()
				if (!uiType.IsListType() && !uiType.IsTupleType()) ||
					uiVal.LengthInt() == 0 {
					continue
				}
				ui := uiVal.AsValueSlice()[0]
				if !ui.IsKnown() || ui.IsNull() {
					continue
				}
				sgVal := ui.GetAttr("specific_gflags")
				if sgVal == cty.NilVal || !sgVal.IsKnown() || sgVal.IsNull() {
					continue
				}
				sgType := sgVal.Type()
				if (!sgType.IsListType() && !sgType.IsTupleType()) ||
					sgVal.LengthInt() == 0 {
					continue
				}
				sg := sgVal.AsValueSlice()[0]
				if !sg.IsKnown() || sg.IsNull() {
					continue
				}
				inh := sg.GetAttr("inherit_from_primary")
				if inh == cty.NilVal || !inh.IsKnown() || inh.IsNull() {
					continue
				}
				if inh.True() {
					return fmt.Errorf(
						"clusters[%d]: inherit_from_primary is only valid on a "+
							"Read Replica (ASYNC) cluster; set it on the ASYNC "+
							"cluster or remove it from the PRIMARY",
						i,
					)
				}
			}
			return nil
		},
		func(ctx context.Context, d *schema.ResourceDiff, m interface{}) error {
			// gflag_groups is universe-wide. YBA force-overwrites every
			// cluster's gflag_groups with the Primary's on every create,
			// add-RR, and UpgradeGFlags task (see UniverseCRUDHandler and
			// UpdateAndPersistGFlags). Reject HCL that declares a different
			// set on the Read Replica; the apply would silently land with
			// the Primary's value.
			rawConfig := d.GetRawConfig()
			if rawConfig == cty.NilVal || !rawConfig.IsKnown() || rawConfig.IsNull() {
				return nil
			}
			clusters := rawConfig.GetAttr("clusters")
			if !clusters.IsKnown() || clusters.IsNull() {
				return nil
			}
			var primaryGroups, asyncGroups []string
			var primaryFound, asyncFound, asyncAuthored bool
			for _, clusterVal := range clusters.AsValueSlice() {
				if !clusterVal.IsKnown() || clusterVal.IsNull() {
					continue
				}
				ctVal := clusterVal.GetAttr("cluster_type")
				if !ctVal.IsKnown() || ctVal.IsNull() {
					continue
				}
				groups, authored := gflagGroupsFromClusterHCL(clusterVal)
				switch ctVal.AsString() {
				case "PRIMARY":
					primaryGroups, primaryFound = groups, true
				case "ASYNC":
					asyncGroups, asyncFound, asyncAuthored = groups, true, authored
				}
			}
			if !primaryFound || !asyncFound {
				return nil
			}
			// Omitting gflag_groups on ASYNC is fine: YBA mirrors the
			// Primary's set onto it. But authoring it (including as an
			// empty list) on ASYNC declares an intent that YBA will silently
			// overwrite -- reject so the customer notices.
			if !asyncAuthored {
				return nil
			}
			if !utils.SameStringSet(primaryGroups, asyncGroups) {
				return errors.New(
					"specific_gflags.gflag_groups is universe-wide and must " +
						"match between PRIMARY and Read Replica (ASYNC). YBA " +
						"overwrites the Read Replica's gflag_groups with the " +
						"Primary's on every apply, so a divergent setting in " +
						"HCL (including an explicit empty list) is silently " +
						"lost. Either set the same gflag_groups on both " +
						"clusters, or omit the gflag_groups field on the " +
						"Read Replica entirely.")
			}
			return nil
		},
		func(ctx context.Context, d *schema.ResourceDiff, m interface{}) error {
			// Read Replica restrictions: master_gflags (no masters on RRs),
			// and overrides alongside inherit_from_primary = true (ignored).
			rawConfig := d.GetRawConfig()
			if rawConfig == cty.NilVal || !rawConfig.IsKnown() || rawConfig.IsNull() {
				return nil
			}
			clusters := rawConfig.GetAttr("clusters")
			if !clusters.IsKnown() || clusters.IsNull() {
				return nil
			}
			for i, clusterVal := range clusters.AsValueSlice() {
				if !clusterVal.IsKnown() || clusterVal.IsNull() {
					continue
				}
				ctVal := clusterVal.GetAttr("cluster_type")
				if !ctVal.IsKnown() || ctVal.IsNull() {
					continue
				}
				if ctVal.AsString() != "ASYNC" {
					continue
				}
				sg, ok := asyncSpecificGFlagsBlock(clusterVal)
				if !ok {
					continue
				}
				if asyncPerProcessHasMasterGFlags(sg) {
					return fmt.Errorf(
						"clusters[%d]: specific_gflags.per_process."+
							"master_gflags is not valid on a Read Replica "+
							"(ASYNC) cluster -- read replicas have no master "+
							"processes. Move the master gflags to the PRIMARY "+
							"cluster or remove them from the ASYNC cluster.",
						i,
					)
				}
				inh := sg.GetAttr("inherit_from_primary")
				if inh != cty.NilVal && inh.IsKnown() && !inh.IsNull() && inh.True() {
					if asyncHasGflagOverrides(sg) {
						return fmt.Errorf(
							"clusters[%d]: specific_gflags."+
								"inherit_from_primary = true on a Read "+
								"Replica disables per_process, per_az, and "+
								"gflag_groups (YBA inherits everything from "+
								"the PRIMARY). Either drop the overrides or "+
								"set inherit_from_primary = false (or omit "+
								"it).",
							i,
						)
					}
				}
			}
			return nil
		},
		customdiff.ValidateChange(
			"clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				// Flat master_gflags / tserver_gflags are universe-level and
				// must match between Primary and RR. specific_gflags supports
				// per-cluster divergence, so only guard the flat-only path.
				newClusterSet := buildClusters(new.([]interface{}))
				newPrimary, isPresent := getClusterByType(newClusterSet, "PRIMARY")
				newReadOnly, isRRPresnt := getClusterByType(newClusterSet, "ASYNC")
				if !isPresent || !isRRPresnt {
					return nil
				}
				if newPrimary.UserIntent.SpecificGFlags != nil ||
					newReadOnly.UserIntent.SpecificGFlags != nil {
					return nil
				}
				if !reflect.DeepEqual(newPrimary.UserIntent.GetMasterGFlags(),
					newReadOnly.UserIntent.GetMasterGFlags()) ||
					!reflect.DeepEqual(newPrimary.UserIntent.GetTserverGFlags(),
						newReadOnly.UserIntent.GetTserverGFlags()) {
					return errors.New("Read Replica master_gflags / " +
						"tserver_gflags must match the Primary. To set " +
						"per-cluster gflags, move to specific_gflags.")
				}
				return nil
			},
		),
		customdiff.ValidateChange(
			"clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				// check if TLS setting of the clusters are the same
				newClusterSet := buildClusters(new.([]interface{}))
				newPrimary, isPresent := getClusterByType(newClusterSet, "PRIMARY")
				newReadOnly, isRRPresnt := getClusterByType(newClusterSet, "ASYNC")
				if isPresent && isRRPresnt {
					if newPrimary.UserIntent.GetEnableClientToNodeEncrypt() !=
						newReadOnly.UserIntent.GetEnableClientToNodeEncrypt() ||
						newPrimary.UserIntent.GetEnableNodeToNodeEncrypt() !=
							newReadOnly.UserIntent.GetEnableNodeToNodeEncrypt() {
						return errors.New("Cannot have different TLS settings for Primary " +
							"and Read Only clusters")
					}
				}
				return nil
			},
		),
		customdiff.ValidateChange(
			"clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				// if not a new universe, prevent VM image upgrade on unsupported providers
				newClusterSet := buildClusters(new.([]interface{}))
				if len(old.([]interface{})) != 0 {
					oldClusterSet := buildClusters(old.([]interface{}))
					oldPrimaryCluster, isPresent := getClusterByType(oldClusterSet, "PRIMARY")
					if isPresent {
						newPrimaryCluster, isNewPresent := getClusterByType(
							newClusterSet,
							"PRIMARY",
						)
						if isNewPresent {
							if oldPrimaryCluster.UserIntent.GetImageBundleUUID() !=
								newPrimaryCluster.UserIntent.GetImageBundleUUID() {
								providerType := newPrimaryCluster.UserIntent.GetProviderType()
								if providerType != "aws" && providerType != "gcp" &&
									providerType != "azu" {
									return errors.New("VM Image upgrade is only supported " +
										"for aws, gcp, and azu providers")
								}
							}
						}
					}
				}
				return nil
			},
		),
		customdiff.ValidateChange(
			"clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				// if not a new universe, prevent VM image upgrade on unsupported
				// providers for read replica
				newClusterSet := buildClusters(new.([]interface{}))
				if len(old.([]interface{})) != 0 {
					oldClusterSet := buildClusters(old.([]interface{}))
					oldRRCluster, isPresent := getClusterByType(oldClusterSet, "ASYNC")
					if isPresent {
						newRRCluster, isNewPresent := getClusterByType(
							newClusterSet,
							"ASYNC",
						)
						if isNewPresent {
							if oldRRCluster.UserIntent.GetImageBundleUUID() !=
								newRRCluster.UserIntent.GetImageBundleUUID() {
								providerType := newRRCluster.UserIntent.GetProviderType()
								if providerType != "aws" && providerType != "gcp" &&
									providerType != "azu" {
									return errors.New("VM Image upgrade is only supported " +
										"for aws, gcp, and azu providers in Read Replica Cluster")
								}
							}
						}
					}
				}
				return nil
			},
		),
		customdiff.ValidateValue("clusters", func(ctx context.Context, value,
			meta interface{}) error {
			clusterSet := buildClusters(value.([]interface{}))
			if primary, ok := getClusterByType(clusterSet, "PRIMARY"); ok {
				if err := validateOnPremUserIntent(primary.GetUserIntent(), "primary"); err != nil {
					return err
				}
			}
			if readOnly, ok := getClusterByType(clusterSet, "ASYNC"); ok {
				return validateOnPremUserIntent(readOnly.GetUserIntent(), "read replica")
			}
			return nil
		}),
		customdiff.ValidateValue("clusters", func(ctx context.Context, value,
			meta interface{}) error {
			validateDeviceInfo := func(
				di *client.DeviceInfo,
				providerType string,
				clusterLabel string,
			) error {
				var errs []string
				storageType := di.GetStorageType()
				if len(di.GetMountPoints()) > 0 && providerType != "onprem" {
					errs = append(errs,
						"mount_points can only be specified for on-prem provider clusters")
				}
				if len(storageType) > 0 {
					errs = append(errs, validateDeviceInfoIopsThroughput(
						storageType, di.GetDiskIops(), di.GetThroughput(), "")...)
				}
				if len(errs) > 0 {
					return fmt.Errorf("Error in %s cluster device_info: %s",
						clusterLabel, strings.Join(errs, "; "))
				}
				return nil
			}
			clusterSet := buildClusters(value.([]interface{}))
			primary, isPresent := getClusterByType(clusterSet, "PRIMARY")
			readOnly, isRRPresent := getClusterByType(clusterSet, "ASYNC")
			if isPresent {
				primaryUI := primary.GetUserIntent()
				if err := validateDeviceInfo(
					primaryUI.DeviceInfo,
					primaryUI.GetProviderType(),
					"PRIMARY",
				); err != nil {
					return err
				}
			}
			if isRRPresent {
				readUI := readOnly.GetUserIntent()
				if err := validateDeviceInfo(
					readUI.DeviceInfo,
					readUI.GetProviderType(),
					"READ REPLICA",
				); err != nil {
					return err
				}
			}

			return nil
		}),
		customdiff.ValidateValue("clusters", func(ctx context.Context, value,
			meta interface{}) error {
			// dedicated_masters block is only valid on the PRIMARY cluster.
			// When present on PRIMARY, validate the explicit device_info (if any)
			// for storage type constraints. The fallback case (empty block) inherits
			// device_info which was already validated by the tserver validator above.
			for _, cl := range value.([]interface{}) {
				clMap, ok := cl.(map[string]interface{})
				if !ok {
					continue
				}
				clusterType, _ := clMap["cluster_type"].(string)
				uiList, _ := clMap["user_intent"].([]interface{})
				if len(uiList) == 0 {
					continue
				}
				uiMap, _ := uiList[0].(map[string]interface{})
				if uiMap == nil {
					continue
				}
				dmList, _ := uiMap["dedicated_masters"].([]interface{})
				if len(dmList) == 0 {
					continue
				}
				if clusterType == "ASYNC" {
					return fmt.Errorf(
						"cannot set dedicated_masters for a Read Replica cluster")
				}
			}
			clusterSet := buildClusters(value.([]interface{}))
			primary, isPresent := getClusterByType(clusterSet, "PRIMARY")
			if !isPresent {
				return nil
			}
			primaryUI := primary.GetUserIntent()
			if !primaryUI.GetDedicatedNodes() {
				return nil
			}
			// dedicated_masters present: validate dedicated_masters.device_info when
			// it differs from the TServer device_info (i.e. the user provided an
			// explicit dedicated_masters.device_info block). The fallback case (empty
			// block, or no device_info sub-block) copies the TServer device_info pointer
			// and was already validated by the tserver device_info validator above.
			if deviceInfoEqual(primaryUI.MasterDeviceInfo, primaryUI.DeviceInfo) {
				return nil
			}
			mdi := primaryUI.MasterDeviceInfo
			if mdi == nil {
				return nil
			}
			providerType := primaryUI.GetProviderType()
			var mdiErrs []string
			masterST := mdi.GetStorageType()
			if len(mdi.GetMountPoints()) > 0 && providerType != "onprem" {
				mdiErrs = append(
					mdiErrs,
					"dedicated_masters.device_info.mount_points can only be specified for on-prem clusters",
				)
			}
			if len(masterST) > 0 {
				if providerType == "onprem" {
					mdiErrs = append(
						mdiErrs,
						"dedicated_masters.device_info.storage_type cannot be specified for on-prem clusters",
					)
				} else {
					mdiErrs = append(mdiErrs, validateDeviceInfoIopsThroughput(
						masterST, mdi.GetDiskIops(), mdi.GetThroughput(),
						"dedicated_masters.device_info")...)
				}
			}
			if len(mdiErrs) > 0 {
				return fmt.Errorf("Error in PRIMARY cluster dedicated_masters.device_info: %s",
					strings.Join(mdiErrs, "; "))
			}
			return nil
		}),
		customdiff.ValidateChange(
			"db_version_upgrade_options",
			func(ctx context.Context, old, new, m interface{}) error {
				newOpts := new.([]interface{})
				if len(newOpts) == 0 {
					return nil
				}
				opt := newOpts[0].(map[string]interface{})
				if opt["rollback"].(bool) && opt["finalize"].(bool) {
					return errors.New(
						"rollback and finalize are mutually exclusive: " +
							"set finalize = false when using rollback = true, " +
							"and set rollback = false when using finalize = true")
				}
				return nil
			},
		),
		planPendingFinalize,
		customdiff.ValidateValue(
			"full_move",
			func(ctx context.Context, value, meta interface{}) error {
				list := value.([]interface{})
				if len(list) == 0 {
					return nil
				}
				fm, ok := list[0].(map[string]interface{})
				if !ok {
					return nil
				}
				if fm["force"].(bool) && !fm["allow"].(bool) {
					return errors.New(
						"full_move.force = true requires full_move.allow = true: " +
							"force has no meaning without first allowing full moves, " +
							"and any full-move-triggering edit would be blocked by " +
							"the plan-time full-move gates regardless")
				}
				return nil
			},
		),
		func(ctx context.Context, d *schema.ResourceDiff, m interface{}) error {
			if d.Id() == "" || d.Get("full_move.0.allow").(bool) ||
				!d.HasChange("communication_ports") {
				return nil
			}
			oldRaw, newRaw := d.GetChange("communication_ports")
			oldList, _ := oldRaw.([]interface{})
			newList, _ := newRaw.([]interface{})
			if len(oldList) == 0 || len(newList) == 0 {
				return nil
			}
			oldCP, _ := oldList[0].(map[string]interface{})
			newCP, _ := newList[0].(map[string]interface{})
			if oldCP == nil || newCP == nil {
				return nil
			}
			for _, p := range []string{
				"master_http_port", "master_rpc_port", "node_exporter_port",
				"tserver_http_port", "tserver_rpc_port",
			} {
				if oldCP[p] != newCP[p] {
					return fmt.Errorf(
						"communication_ports change (%s) triggers a FULL MOVE; "+
							"set full_move { allow = true } on the universe resource "+
							"to acknowledge", p)
				}
			}
			return nil
		},
		// When rollback is true, require that yb_software_version in the PRIMARY
		// cluster config matches the universe's previous DB version. This prevents a
		// spurious upgrade diff on the next plan after rollback (since after rollback the
		// state will reflect the previous version), and prevents accidental re-upgrade
		// if the user forgets to remove rollback = true from their config.
		func(ctx context.Context, d *schema.ResourceDiff, m interface{}) error {
			if d.Id() == "" {
				return nil
			}
			newOptsRaw := d.Get("db_version_upgrade_options").([]interface{})
			if len(newOptsRaw) == 0 || newOptsRaw[0] == nil {
				return nil
			}
			opt := newOptsRaw[0].(map[string]interface{})
			if !opt["rollback"].(bool) {
				return nil
			}
			c := m.(*api.APIClient).YugawareClient
			cUUID := m.(*api.APIClient).CustomerID
			uni, _, err := c.UniverseManagementAPI.GetUniverse(ctx, cUUID, d.Id()).Execute()
			if err != nil {
				//nolint:nilerr // Plan-time validator: do not block plan on transient API errors.
				return nil
			}
			prevCfg := uni.UniverseDetails.PrevYBSoftwareConfig
			if prevCfg == nil || prevCfg.SoftwareVersion == nil || *prevCfg.SoftwareVersion == "" {
				return fmt.Errorf(
					"rollback is true but the universe has no previous software " +
						"version to roll back to (prevYBSoftwareConfig is absent)")
			}
			prevVersion := prevCfg.GetSoftwareVersion()
			clustersRaw := d.Get("clusters").([]interface{})
			for _, clRaw := range clustersRaw {
				cl, ok := clRaw.(map[string]interface{})
				if !ok {
					continue
				}
				if cl["cluster_type"] != "PRIMARY" {
					continue
				}
				uiRaw, ok := cl["user_intent"].([]interface{})
				if !ok || len(uiRaw) == 0 {
					continue
				}
				ui, ok := uiRaw[0].(map[string]interface{})
				if !ok {
					continue
				}
				configVersion, _ := ui["yb_software_version"].(string)
				if configVersion != prevVersion {
					return fmt.Errorf(
						"when rollback is true, yb_software_version must be set "+
							"to the universe's previous DB version %q (currently %q); "+
							"update yb_software_version = %q in your configuration to "+
							"prevent a spurious upgrade diff after rollback",
						prevVersion, configVersion, prevVersion)
				}
			}
			return nil
		},
		customdiff.ValidateValue(
			"clusters",
			func(ctx context.Context, value, meta interface{}) error {
				clusterSet := buildClusters(value.([]interface{}))
				primary, isPresent := getClusterByType(clusterSet, "PRIMARY")
				if !isPresent {
					return nil
				}
				ui := primary.GetUserIntent()
				if !ui.GetUseSystemd() {
					return errors.New(
						"use_systemd must be true: non-systemd universes are not supported")
				}
				if ui.GetEnableYSQLAuth() && ui.GetYsqlPassword() == "" {
					return errors.New(
						"ysql_password is required when enable_ysql_auth is true")
				}
				if ui.GetEnableYCQLAuth() && ui.GetYcqlPassword() == "" {
					return errors.New(
						"ycql_password is required when enable_ycql_auth is true")
				}
				return nil
			},
		),
		func(ctx context.Context, d *schema.ResourceDiff, meta interface{}) error {
			// Validate per-cluster provider-dependent constraints. provider_type is
			// Computed and not known at plan time, so GetProvider is called once per
			// cluster to resolve the provider code and run all checks together:
			//   1. access_key_code is required for cloud providers (aws, gcp, azu).
			//   2. image_bundle_uuid is not applicable for on-prem providers.
			//   3. When image_bundle_uuid is omitted for a cloud provider, the
			//      provider must have a default image bundle for the configured arch
			//      so the YBA API auto-resolution will succeed.
			// API errors are silenced and deferred to the real create/update call
			// so plan does not fail on connectivity issues alone.
			c := meta.(*api.APIClient).YugawareClient
			cUUID := meta.(*api.APIClient).CustomerID
			arch := d.Get("arch").(string)
			cloudProviders := map[string]bool{"aws": true, "gcp": true, "azu": true}

			// checkCluster validates provider-dependent constraints for one cluster.
			// clusterType is "PRIMARY" or "ASYNC" and is needed to locate the
			// correct cluster in the raw plan for Check 1.
			checkCluster := func(cl client.Cluster, clusterType, label string) error {
				ui := cl.GetUserIntent()
				providerUUID := ui.GetProvider()
				if providerUUID == "" {
					return nil
				}
				p, err := providerutil.GetProvider(ctx, c, cUUID, providerUUID)
				if err != nil {
					//nolint:nilerr // Plan-time validator: API errors deferred to create/update.
					return nil
				}
				code := p.GetCode()

				// Check 1: access_key_code required for cloud providers.
				//
				// When access_key_code is sourced from a data source (e.g.
				// data.yba_provider_key) and the upstream provider resource is
				// being modified in the same apply, Terraform marks the data
				// source output as "known after apply". ResourceDiff.Get returns
				// an empty string for such unknown values, which would cause a
				// false validation failure here.
				//
				// The raw plan distinguishes the two cases:
				//   - Unknown value (!IsKnown): data source deferred; skip and
				//     let the API enforce this constraint on apply.
				//   - Null/empty value: user explicitly removed the field; fail.
				if cloudProviders[code] && ui.GetAccessKeyCode() == "" {
					if !accessKeyCodeUnknownInPlan(d, clusterType) {
						return fmt.Errorf(
							"access_key_code is required for cloud providers "+
								"(aws, gcp, azu) in the %s cluster", label)
					}
				}

				// Check 2: image_bundle_uuid not applicable for on-prem.
				if code == "onprem" && ui.GetImageBundleUUID() != "" {
					return fmt.Errorf(
						"image_bundle_uuid is not applicable for on-prem providers "+
							"in the %s cluster", label)
				}

				// Check 3: when image_bundle_uuid is explicitly set for a cloud
				// provider, its arch must match the universe arch field.
				if cloudProviders[code] && ui.GetImageBundleUUID() != "" {
					bundleUUID := ui.GetImageBundleUUID()
					for _, b := range p.GetImageBundles() {
						if b.GetUuid() == bundleUUID {
							if bArch := b.Details.GetArch(); bArch != "" && bArch != arch {
								return fmt.Errorf(
									"image_bundle_uuid %q has arch %q but universe arch is %q "+
										"in the %s cluster; choose a bundle whose arch matches",
									bundleUUID, bArch, arch, label)
							}
							break
						}
					}
				}

				// Check 4: cloud provider with no image_bundle_uuid must have a
				// default bundle for the configured arch so API auto-resolution works.
				if cloudProviders[code] && ui.GetImageBundleUUID() == "" {
					for _, b := range p.GetImageBundles() {
						if b.GetUseAsDefault() && b.Details.GetArch() == arch {
							return nil
						}
					}
					return fmt.Errorf(
						"image_bundle_uuid is not set for the %s cluster and provider %s "+
							"has no default image bundle for arch %q: set image_bundle_uuid "+
							"explicitly or mark a bundle as default for this architecture",
						label, providerUUID, arch)
				}

				return nil
			}

			clusterSet := buildClusters(d.Get("clusters").([]interface{}))
			if primary, ok := getClusterByType(clusterSet, "PRIMARY"); ok {
				if err := checkCluster(primary, "PRIMARY", "primary"); err != nil {
					return err
				}
			}
			if readOnly, ok := getClusterByType(clusterSet, "ASYNC"); ok {
				if err := checkCluster(readOnly, "ASYNC", "read replica"); err != nil {
					return err
				}
			}
			return nil
		},
		// Validate cloud_list for duplicate region/AZ codes at plan time.
		// Duplicate codes produce the cryptic BE error:
		// "Duplicate key <uuid> (attempted merging values N and M)".
		// This check is purely structural (no API call) so it runs for both
		// new and existing resources.
		customdiff.ValidateValue("clusters",
			func(ctx context.Context, value, meta interface{}) error {
				return validateCloudListDuplicates(value.([]interface{}))
			},
		),
		// Validate cloud_list AZ codes and region cross-reference at plan time
		// for new resources only. For updates the same checks run in
		// resourceUniverseUpdate (apply time), which guarantees they never fire
		// during terraform destroy.
		func(ctx context.Context, d *schema.ResourceDiff, meta interface{}) error {
			if d.Id() != "" {
				return nil // existing resource: validated at apply time in resourceUniverseUpdate
			}
			c := meta.(*api.APIClient).YugawareClient
			cUUID := meta.(*api.APIClient).CustomerID
			clusters := d.Get("clusters").([]interface{})
			// Validate that every AZ code belongs to the region it is listed under.
			for _, clRaw := range clusters {
				cl, ok := clRaw.(map[string]interface{})
				if !ok {
					continue
				}
				if err := validateCloudListAZCodes(
					ctx, c, cUUID, cl["cloud_list"].([]interface{})); err != nil {
					return err
				}
			}
			// Validate that every region in cloud_list is also in user_intent.region_list.
			return validateCloudListRegionsInUserIntent(ctx, c, cUUID, clusters)
		},
		// Validate that preferred_region, when set, is listed in region_list.
		// Neither YBA nor the provider previously enforced this; a universe can
		// be created with preferred_region pointing to a region outside the
		// placement, which silently has no effect.
		customdiff.ValidateValue("clusters",
			func(ctx context.Context, value, meta interface{}) error {
				for i, clRaw := range value.([]interface{}) {
					cl, ok := clRaw.(map[string]interface{})
					if !ok {
						continue
					}
					uiList, _ := cl["user_intent"].([]interface{})
					if len(uiList) == 0 {
						continue
					}
					ui, ok := uiList[0].(map[string]interface{})
					if !ok {
						continue
					}
					preferred, _ := ui["preferred_region"].(string)
					if preferred == "" {
						continue
					}
					// preferred_region and region_list both hold region UUIDs.
					inList := false
					for _, v := range ui["region_list"].([]interface{}) {
						if s, ok := v.(string); ok && s == preferred {
							inList = true
							break
						}
					}
					if !inList {
						return fmt.Errorf(
							"clusters[%d].user_intent.preferred_region %q "+
								"is not present in clusters[%d].user_intent.region_list; "+
								"the preferred region must be one of the regions "+
								"used for placement",
							i, preferred, i)
					}
				}
				return nil
			},
		),
		// --- PENDING UPDATE SUPPORT ---
		// The validators in this block prevent in-place changes to fields that
		// are present in the schema and have a corresponding YBA API update path
		// but for which the provider does not yet call that API.  Each validator
		// is self-contained so it can be deleted independently once the matching
		// update logic is wired into resourceUniverseUpdate.

		// YBA ToggleProtocol API: enable_ycql, enable_ysql, enable_yedis.
		// Remove this block when ToggleProtocol is implemented.
		customdiff.ValidateChange("clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				if len(old.([]interface{})) == 0 {
					return nil
				}
				oldClusters := buildClusters(old.([]interface{}))
				newClusters := buildClusters(new.([]interface{}))
				for i, oldCl := range oldClusters {
					if i >= len(newClusters) {
						continue
					}
					newCl := newClusters[i]
					if oldCl.UserIntent.GetEnableYCQL() != newCl.UserIntent.GetEnableYCQL() {
						return errors.New(
							"enable_ycql cannot be changed after universe creation: " +
								"ToggleProtocol update support is not yet implemented in " +
								"this provider version")
					}
					if oldCl.UserIntent.GetEnableYSQL() != newCl.UserIntent.GetEnableYSQL() {
						return errors.New(
							"enable_ysql cannot be changed after universe creation: " +
								"ToggleProtocol update support is not yet implemented in " +
								"this provider version")
					}
					if oldCl.UserIntent.GetEnableYEDIS() != newCl.UserIntent.GetEnableYEDIS() {
						return errors.New(
							"enable_yedis cannot be changed after universe creation: " +
								"ToggleProtocol update support is not yet implemented in " +
								"this provider version")
					}
				}
				return nil
			},
		),

		// YBA YSQL/YCQL auth update APIs: enable_ysql_auth, enable_ycql_auth.
		// Remove this block when auth toggle is implemented.
		customdiff.ValidateChange("clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				if len(old.([]interface{})) == 0 {
					return nil
				}
				oldClusters := buildClusters(old.([]interface{}))
				newClusters := buildClusters(new.([]interface{}))
				for i, oldCl := range oldClusters {
					if i >= len(newClusters) {
						continue
					}
					newCl := newClusters[i]
					if oldCl.UserIntent.GetEnableYSQLAuth() !=
						newCl.UserIntent.GetEnableYSQLAuth() {
						return errors.New(
							"enable_ysql_auth cannot be changed after universe creation: " +
								"auth toggle update support is not yet implemented in " +
								"this provider version")
					}
					if oldCl.UserIntent.GetEnableYCQLAuth() !=
						newCl.UserIntent.GetEnableYCQLAuth() {
						return errors.New(
							"enable_ycql_auth cannot be changed after universe creation: " +
								"auth toggle update support is not yet implemented in " +
								"this provider version")
					}
				}
				return nil
			},
		),

		// The YBA server only blocks PRIMARY RF changes (unless the enableRFChange
		// runtime flag is on). Read replica (ASYNC) RF changes are supported and
		// are handled by UpdateReadOnlyCluster. Block PRIMARY-only here.
		// Remove this block when PRIMARY RF change is supported by this provider.
		customdiff.ValidateChange("clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				if len(old.([]interface{})) == 0 {
					return nil
				}
				oldClusters := buildClusters(old.([]interface{}))
				newClusters := buildClusters(new.([]interface{}))
				for i, oldCl := range oldClusters {
					if i >= len(newClusters) {
						continue
					}
					newCl := newClusters[i]
					if oldCl.ClusterType != "PRIMARY" {
						continue
					}
					if oldCl.UserIntent.GetReplicationFactor() !=
						newCl.UserIntent.GetReplicationFactor() {
						return errors.New(
							"replication_factor cannot be changed on the PRIMARY cluster " +
								"after universe creation: in-place RF change is not " +
								"supported by this provider version")
					}
				}
				return nil
			},
		),

		// root_ca requires enable_node_to_node_encrypt=true; client_root_ca requires
		// enable_client_to_node_encrypt=true.  Setting a CA when the corresponding
		// TLS mode is off is silently ignored by YBA, causing perpetual plan drift
		// (YBA never stores the value, so state stays empty and the plan never
		// converges).
		//
		// Two detection paths are needed:
		//   1. Known UUID in config: d.HasChange + d.GetChange catches it because
		//      the SDK v2 surfaces the string value directly.
		//   2. Deferred reference (known after apply): d.GetChange returns "" for
		//      the new side when the value is cty.UnknownVal, so we must inspect
		//      d.GetRawConfig() which preserves the unknown marker.
		func(ctx context.Context, d *schema.ResourceDiff, m interface{}) error {
			// Extract encryption flags from the PRIMARY cluster's user_intent.
			// Default to true to match the schema Default values; only override
			// when we find an explicit value set by the user.
			n2nEnabled := true
			c2nEnabled := true
			for _, clRaw := range d.Get("clusters").([]interface{}) {
				cl, ok := clRaw.(map[string]interface{})
				if !ok {
					continue
				}
				if cl["cluster_type"] != "PRIMARY" {
					continue
				}
				uiRaw, ok := cl["user_intent"].([]interface{})
				if !ok || len(uiRaw) == 0 {
					continue
				}
				ui, ok := uiRaw[0].(map[string]interface{})
				if !ok {
					continue
				}
				if v, ok := ui["enable_node_to_node_encrypt"].(bool); ok {
					n2nEnabled = v
				}
				if v, ok := ui["enable_client_to_node_encrypt"].(bool); ok {
					c2nEnabled = v
				}
				break
			}

			// Path 1: known UUID -- d.GetChange returns the real string.
			if d.HasChange("root_ca") {
				_, newVal := d.GetChange("root_ca")
				if newVal.(string) != "" && !n2nEnabled {
					return errors.New(
						"root_ca cannot be set when enable_node_to_node_encrypt is false: " +
							"YBA ignores root_ca when node-to-node encryption is disabled")
				}
			}
			if d.HasChange("client_root_ca") {
				_, newVal := d.GetChange("client_root_ca")
				if newVal.(string) != "" && !c2nEnabled {
					return errors.New(
						"client_root_ca cannot be set when enable_client_to_node_encrypt is false: " +
							"YBA ignores client_root_ca when client-to-node encryption is disabled",
					)
				}
			}

			// Path 2: deferred reference (known after apply) -- rawConfig preserves
			// cty.UnknownVal so we can detect that the field is being set even
			// though the final UUID is not resolved yet.
			rawConfig := d.GetRawConfig()
			if rawConfig == cty.NilVal || !rawConfig.IsKnown() || rawConfig.IsNull() {
				return nil
			}
			checkUnknown := func(attr string, enabled bool, flag string) error {
				val := rawConfig.GetAttr(attr)
				// Null means the user did not set the field in config at all.
				// Known means it was already evaluated by path 1 above.
				if val.IsNull() || val.IsKnown() {
					return nil
				}
				// Unknown (cty.UnknownVal): user wired a reference whose value is
				// deferred. The CA is being set regardless of the final UUID.
				if !enabled {
					return fmt.Errorf(
						"%s cannot be set when %s is false: "+
							"YBA ignores %s when the corresponding encryption is disabled",
						attr, flag, attr)
				}
				return nil
			}
			if err := checkUnknown(
				"root_ca",
				n2nEnabled,
				"enable_node_to_node_encrypt",
			); err != nil {
				return err
			}
			return checkUnknown("client_root_ca", c2nEnabled, "enable_client_to_node_encrypt")
		},

		// provider UUID is immutable after universe creation; no migration API exists.
		// Remove this block when provider migration is supported.
		customdiff.ValidateChange("clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				if len(old.([]interface{})) == 0 {
					return nil
				}
				oldClusters := buildClusters(old.([]interface{}))
				newClusters := buildClusters(new.([]interface{}))
				for i, oldCl := range oldClusters {
					if i >= len(newClusters) {
						continue
					}
					newCl := newClusters[i]
					if oldCl.UserIntent.GetProvider() != newCl.UserIntent.GetProvider() {
						return errors.New(
							"provider cannot be changed after universe creation: " +
								"provider migration is not supported by this provider version")
					}
				}
				return nil
			},
		),

		// Universe name is immutable after universe creation.
		// Remove this block when universe name update is implemented.
		customdiff.ValidateChange("clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				if len(old.([]interface{})) == 0 {
					return nil
				}
				oldClusters := buildClusters(old.([]interface{}))
				newClusters := buildClusters(new.([]interface{}))
				for i, oldCl := range oldClusters {
					if i >= len(newClusters) {
						continue
					}
					newCl := newClusters[i]
					if oldCl.UserIntent.GetUniverseName() != newCl.UserIntent.GetUniverseName() {
						return errors.New(
							"universe_name cannot be changed after universe creation: " +
								"universe name update is not supported by this provider version")
					}
				}
				return nil
			},
		),

		// Access key code is immutable after universe creation.
		// Remove this block when access key code update is implemented.
		customdiff.ValidateChange("clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				if len(old.([]interface{})) == 0 {
					return nil
				}
				oldClusters := buildClusters(old.([]interface{}))
				newClusters := buildClusters(new.([]interface{}))
				for i, oldCl := range oldClusters {
					if i >= len(newClusters) {
						continue
					}
					newCl := newClusters[i]
					if oldCl.UserIntent.GetAccessKeyCode() != newCl.UserIntent.GetAccessKeyCode() {
						return errors.New(
							"access_key_code cannot be changed after universe creation: " +
								"access key code update is not supported by this provider version")
					}
				}
				return nil
			},
		),

		// assign_public_ip is a create-time networking setting with no update API.
		// Remove this block when assign_public_ip update is implemented.
		customdiff.ValidateChange("clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				if len(old.([]interface{})) == 0 {
					return nil
				}
				oldClusters := buildClusters(old.([]interface{}))
				newClusters := buildClusters(new.([]interface{}))
				for i, oldCl := range oldClusters {
					if i >= len(newClusters) {
						continue
					}
					newCl := newClusters[i]
					if oldCl.UserIntent.GetAssignPublicIP() != newCl.UserIntent.GetAssignPublicIP() {
						return errors.New(
							"assign_public_ip cannot be changed after universe creation: " +
								"update support is not yet implemented in this provider version")
					}
				}
				return nil
			},
		),

		// assign_static_ip is a create-time networking setting with no update API.
		// Remove this block when assign_static_ip update is implemented.
		customdiff.ValidateChange("clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				if len(old.([]interface{})) == 0 {
					return nil
				}
				oldClusters := buildClusters(old.([]interface{}))
				newClusters := buildClusters(new.([]interface{}))
				for i, oldCl := range oldClusters {
					if i >= len(newClusters) {
						continue
					}
					newCl := newClusters[i]
					if oldCl.UserIntent.GetAssignStaticPublicIP() !=
						newCl.UserIntent.GetAssignStaticPublicIP() {
						return errors.New(
							"assign_static_ip cannot be changed after universe creation: " +
								"update support is not yet implemented in this provider version")
					}
				}
				return nil
			},
		),

		// enable_ipv6 is a create-time networking setting; the YBA server rejects
		// IPv6 changes on VM universes.
		// Remove this block when enable_ipv6 update is implemented.
		customdiff.ValidateChange("clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				if len(old.([]interface{})) == 0 {
					return nil
				}
				oldClusters := buildClusters(old.([]interface{}))
				newClusters := buildClusters(new.([]interface{}))
				for i, oldCl := range oldClusters {
					if i >= len(newClusters) {
						continue
					}
					newCl := newClusters[i]
					if oldCl.UserIntent.GetEnableIPV6() != newCl.UserIntent.GetEnableIPV6() {
						return errors.New(
							"enable_ipv6 cannot be changed after universe creation: " +
								"update support is not yet implemented in this provider version")
					}
				}
				return nil
			},
		),

		// use_host_name is deprecated in the YBA server and has no update API.
		// Remove this block when use_host_name update is implemented.
		customdiff.ValidateChange("clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				if len(old.([]interface{})) == 0 {
					return nil
				}
				oldClusters := buildClusters(old.([]interface{}))
				newClusters := buildClusters(new.([]interface{}))
				for i, oldCl := range oldClusters {
					if i >= len(newClusters) {
						continue
					}
					newCl := newClusters[i]
					if oldCl.UserIntent.GetUseHostname() != newCl.UserIntent.GetUseHostname() {
						return errors.New(
							"use_host_name cannot be changed after universe creation: " +
								"this field is deprecated in the YBA server and has no " +
								"update path in this provider version")
					}
				}
				return nil
			},
		),

		// use_time_sync is a create-time node setting with no update API.
		// Remove this block when use_time_sync update is implemented.
		customdiff.ValidateChange("clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				if len(old.([]interface{})) == 0 {
					return nil
				}
				oldClusters := buildClusters(old.([]interface{}))
				newClusters := buildClusters(new.([]interface{}))
				for i, oldCl := range oldClusters {
					if i >= len(newClusters) {
						continue
					}
					newCl := newClusters[i]
					if oldCl.UserIntent.GetUseTimeSync() != newCl.UserIntent.GetUseTimeSync() {
						return errors.New(
							"use_time_sync cannot be changed after universe creation: " +
								"update support is not yet implemented in this provider version")
					}
				}
				return nil
			},
		),

		// YBA replaces every node of a universe whose aws_arn_string changes
		// (PlacementInfoUtil.shouldReplaceNode), although EC2 can change the
		// instance profile in place. Keep the change out until YBA does that
		// (PLAT-24238). A read replica added in this apply has no old cluster,
		// so it can set its own aws_arn_string.
		customdiff.ValidateChange("clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				if len(old.([]interface{})) == 0 {
					return nil
				}
				oldClusters := buildClusters(old.([]interface{}))
				newClusters := buildClusters(new.([]interface{}))
				for i, oldCl := range oldClusters {
					if i >= len(newClusters) {
						continue
					}
					newCl := newClusters[i]
					if oldCl.UserIntent.GetAwsArnString() != newCl.UserIntent.GetAwsArnString() {
						return fmt.Errorf(
							"aws_arn_string of the %s cluster cannot be changed after "+
								"universe creation: YBA applies the change by replacing "+
								"every node of the universe", oldCl.ClusterType)
					}
				}
				return nil
			},
		),

		// YBA ConfigureYSQL/ConfigureYCQL APIs: ysql_password, ycql_password.
		// The provider does not call those APIs, so a password change in config
		// would be written to state without affecting the live universe.
		// Remove this block when password-change update is implemented.
		customdiff.ValidateChange("clusters",
			func(ctx context.Context, old, new, m interface{}) error {
				if len(old.([]interface{})) == 0 {
					return nil
				}
				oldClusters := buildClusters(old.([]interface{}))
				newClusters := buildClusters(new.([]interface{}))
				for i, oldCl := range oldClusters {
					if i >= len(newClusters) {
						continue
					}
					newCl := newClusters[i]
					oldYSQL := oldCl.UserIntent.GetYsqlPassword()
					newYSQL := newCl.UserIntent.GetYsqlPassword()
					if oldYSQL != "" && newYSQL != oldYSQL {
						return errors.New(
							"ysql_password cannot be changed after universe creation: " +
								"password update support is not yet implemented in " +
								"this provider version")
					}
					oldYCQL := oldCl.UserIntent.GetYcqlPassword()
					newYCQL := newCl.UserIntent.GetYcqlPassword()
					if oldYCQL != "" && newYCQL != oldYCQL {
						return errors.New(
							"ycql_password cannot be changed after universe creation: " +
								"password update support is not yet implemented in " +
								"this provider version")
					}
				}
				return nil
			},
		),
		// --- END PENDING UPDATE SUPPORT ---
		// Plan-time placement validator. Mirrors YBA's
		// PlacementInfoUtil.checkReplicasDistributionIsCorrect so an invalid
		// per-AZ replication_factor distribution is rejected before apply.
		//
		// Why this matters: the EditUniverse pre-flight (UniverseConfigure
		// EDIT) calls PlacementInfoUtil.updateUniverseDefinition, which in turn
		// calls checkAndSetPerAZRF(..., throwIfIncorrect=false). That helper
		// silently rewrites any distribution it considers invalid for the
		// topology. After rewriting, getUpdateOptions compares the normalised
		// request against the current placement via areReplicasChanged - which
		// now sees no per-AZ RF diff - and returns an empty UpdateOptions set.
		// The provider's safety guard then aborts the apply with the confusing
		// "no update options" error, after the user has already waited
		// through a round-trip.
		//
		// The per-AZ RF rules enforced below match what YBA accepts as-is.
		// For some topologies (notably zoneCount == clusterRF, e.g. the 3 AZ
		// RF=3 case in PLAT-20740) the rules leave only one acceptable
		// distribution, so no per-AZ-RF-only edit can take effect - the user
		// must change clusterRF or add zones to make a real change.
		//
		// Fires when cloud_list changed, or when num_nodes changed and
		// cloud_list is explicitly in the config (cloudListInRawConfig). When
		// cloud_list is Computed (not authored), neither path applies, leaving
		// YBA free to redistribute on a plain num_nodes change.
		func(ctx context.Context, d *schema.ResourceDiff, meta interface{}) error {
			// Skip validation on destroy. CustomizeDiff fires for destroy plans
			// too. GetRawConfig stays populated during `terraform destroy`
			// (HCL is still on disk), so check GetRawPlan, which is null for
			// destroy plans. HasChange would otherwise return true for every
			// field and trip the AZ-sum check against state values the user
			// never intends to keep.
			if rp := d.GetRawPlan(); rp == cty.NilVal || rp.IsNull() {
				return nil
			}
			clusters := d.Get("clusters").([]interface{})
			for i, clRaw := range clusters {
				// Gate everything on cloud_list being explicitly authored in HCL.
				// HasChange("cloud_list") spuriously returns true for an
				// Optional+Computed TypeList absent from config (the SDK quirk
				// documented on the cloud_list schema), which would otherwise
				// fire this validator on universes that don't author cloud_list
				// at all. cloudListInRawConfig reads from the raw HCL config
				// and is the authoritative signal.
				if !cloudListInRawConfig(d, i) {
					continue
				}
				cloudListChanged := d.HasChange(fmt.Sprintf("clusters.%d.cloud_list", i))
				numNodesChanged := d.HasChange(
					fmt.Sprintf("clusters.%d.user_intent.0.num_nodes", i))
				if !cloudListChanged && !numNodesChanged {
					continue
				}
				cl, ok := clRaw.(map[string]interface{})
				if !ok {
					continue
				}
				cloudList, ok := cl["cloud_list"].([]interface{})
				if !ok || len(cloudList) == 0 {
					continue
				}
				uiRaw, ok := cl["user_intent"].([]interface{})
				if !ok || len(uiRaw) == 0 {
					continue
				}
				ui, ok := uiRaw[0].(map[string]interface{})
				if !ok {
					continue
				}
				wantNodes := ui["num_nodes"].(int)
				wantRF := ui["replication_factor"].(int)

				var sumNodes, sumRF, zoneCount, zeroRFZones int
				allNodesKnown := true
				for _, pcRaw := range cloudList {
					pc, ok := pcRaw.(map[string]interface{})
					if !ok {
						continue
					}
					for _, prRaw := range pc["region_list"].([]interface{}) {
						pr, ok := prRaw.(map[string]interface{})
						if !ok {
							continue
						}
						for _, pazRaw := range pr["az_list"].([]interface{}) {
							paz, ok := pazRaw.(map[string]interface{})
							if !ok {
								continue
							}
							zoneCount++
							n := paz["num_nodes"].(int)
							r := paz["replication_factor"].(int)
							if n == 0 {
								allNodesKnown = false
							} else {
								sumNodes += n
							}
							if r == 0 {
								zeroRFZones++
							} else {
								sumRF += r
							}
						}
					}
				}

				if allNodesKnown && sumNodes > 0 && wantNodes != sumNodes {
					return fmt.Errorf(
						"user_intent.num_nodes (%d) must equal the sum of "+
							"cloud_list az_list num_nodes (%d): "+
							"when cloud_list is set, YBA ignores user_intent.num_nodes "+
							"and uses the AZ sum as the authoritative node count",
						wantNodes, sumNodes)
				}

				// Per-AZ replication_factor checks. Skip when every AZ has RF=0
				// (sumRF == 0): that signals the user has not authored any
				// per-AZ RF and is asking YBA to compute the default
				// distribution, which is supported on Create.
				if zoneCount == 0 || sumRF == 0 {
					continue
				}
				if sumRF > wantRF {
					return fmt.Errorf(
						"sum of cloud_list az_list replication_factor (%d) exceeds "+
							"user_intent.replication_factor (%d)",
						sumRF, wantRF)
				}
				// YBA-supported exception: 2 AZs with cluster RF=3, distributed
				// [1,1] (sum=2). See PlacementInfoUtil.checkReplicasDistributionIsCorrect.
				if zoneCount == 2 && wantRF == 3 && sumRF == 2 && zeroRFZones == 0 {
					continue
				}
				if zeroRFZones > 0 && zoneCount <= wantRF {
					return fmt.Errorf(
						"cloud_list has %d zone(s) with replication_factor=0 but "+
							"zone count (%d) is <= user_intent.replication_factor (%d): "+
							"every zone must hold at least one replica when there are "+
							"no excess zones. Set replication_factor >= 1 on every "+
							"az_list entry, or add more zones so zone count exceeds "+
							"user_intent.replication_factor",
						zeroRFZones, zoneCount, wantRF)
				}
				if sumRF != wantRF {
					return fmt.Errorf(
						"sum of cloud_list az_list replication_factor (%d) must equal "+
							"user_intent.replication_factor (%d). Adjust the per-AZ "+
							"values so they sum to user_intent.replication_factor, or "+
							"remove replication_factor from every az_list entry to let "+
							"YBA compute the distribution",
						sumRF, wantRF)
				}
			}
			return nil
		},
		// --- END PENDING UPDATE SUPPORT ---
	)
}

// resolveCloudListUUIDs fills in the uuid field for every region and AZ inside
// each cluster's cloud_list by looking them up from the live provider data.
//
// On create the practitioner specifies codes (e.g. "us-west-2a") but the
// schema marks uuid as Computed-only, so it is an empty string at plan time.
// YBA's PlacementInfoUtil.setPerAZRF matches AZs by UUID; without valid UUIDs
// the request fails with "Unable to place replicas, no zones available."
func resolveCloudListUUIDs(
	ctx context.Context,
	c *client.APIClient,
	cUUID string,
	d *schema.ResourceData,
) error {
	clusters := d.Get("clusters").([]interface{})
	changed := false
	for _, clRaw := range clusters {
		cl, ok := clRaw.(map[string]interface{})
		if !ok {
			continue
		}
		cloudList, ok := cl["cloud_list"].([]interface{})
		if !ok || len(cloudList) == 0 {
			continue
		}

		// uuid is Required in the schema so always present per cloud entry.
		// Still call GetProvider to resolve region/AZ UUIDs and backfill code.
		type azAttrs struct {
			uuid            string
			subnet          string
			secondarySubnet string
		}
		for _, pcRaw := range cloudList {
			pc, ok := pcRaw.(map[string]interface{})
			if !ok {
				continue
			}

			p, err := providerutil.GetProvider(ctx, c, cUUID, pc["provider"].(string))
			if err != nil {
				return err
			}

			regionUUIDByCode := make(map[string]string)
			azByCode := make(map[string]azAttrs)
			for _, region := range p.GetRegions() {
				if region.GetCode() != "" && region.GetUuid() != "" {
					regionUUIDByCode[region.GetCode()] = region.GetUuid()
				}
				for _, az := range region.GetZones() {
					if az.GetCode() != "" && az.GetUuid() != "" {
						azByCode[az.GetCode()] = azAttrs{
							uuid:            az.GetUuid(),
							subnet:          az.GetSubnet(),
							secondarySubnet: az.GetSecondarySubnet(),
						}
					}
				}
			}

			if cur, _ := pc["code"].(string); cur == "" {
				if providerCode := p.GetCode(); providerCode != "" {
					pc["code"] = providerCode
					changed = true
				}
			}

			regionList, ok := pc["region_list"].([]interface{})
			if !ok {
				continue
			}
			for _, prRaw := range regionList {
				pr, ok := prRaw.(map[string]interface{})
				if !ok {
					continue
				}
				if uuid, found := regionUUIDByCode[pr["code"].(string)]; found {
					pr["uuid"] = uuid
					changed = true
				}
				azList, ok := pr["az_list"].([]interface{})
				if !ok {
					continue
				}
				for _, pazRaw := range azList {
					paz, ok := pazRaw.(map[string]interface{})
					if !ok {
						continue
					}
					attrs, found := azByCode[paz["code"].(string)]
					if !found {
						continue
					}
					paz["uuid"] = attrs.uuid
					changed = true
					if cur, _ := paz["subnet"].(string); cur == "" && attrs.subnet != "" {
						paz["subnet"] = attrs.subnet
					}
					if cur, _ := paz["secondary_subnet"].(string); cur == "" &&
						attrs.secondarySubnet != "" {
						paz["secondary_subnet"] = attrs.secondarySubnet
					}
				}
			}
		}
	}
	if changed {
		if err := d.Set("clusters", clusters); err != nil {
			return fmt.Errorf("failed to set resolved cloud list UUIDs: %w", err)
		}
	}
	return nil
}

// resolveProviderTypes fills in provider_type in each cluster's user_intent
// by calling GetProvider for that cluster's provider UUID.
// Returns an error only if a required lookup actually fails; missing / empty
// provider UUIDs are skipped silently.
func resolveProviderTypes(
	ctx context.Context,
	c *client.APIClient,
	cUUID string,
	d *schema.ResourceData,
) error {
	clusters := d.Get("clusters").([]interface{})
	changed := false
	for _, clRaw := range clusters {
		cl, ok := clRaw.(map[string]interface{})
		if !ok {
			continue
		}
		uiRaw, ok := cl["user_intent"].([]interface{})
		if !ok || len(uiRaw) == 0 {
			continue
		}
		ui, ok := uiRaw[0].(map[string]interface{})
		if !ok {
			continue
		}
		providerUUID := ui["provider"].(string)
		if providerUUID == "" {
			continue
		}
		p, err := providerutil.GetProvider(ctx, c, cUUID, providerUUID)
		if err != nil {
			return err
		}
		ui["provider_type"] = p.GetCode()
		changed = true
	}
	if changed {
		if err := d.Set("clusters", clusters); err != nil {
			return fmt.Errorf("failed to set resolved provider_type: %w", err)
		}
	}
	return nil
}

func resourceUniverseCreate(
	ctx context.Context,
	d *schema.ResourceData,
	meta interface{}) diag.Diagnostics {
	c := meta.(*api.APIClient).YugawareClient
	cUUID := meta.(*api.APIClient).CustomerID

	if err := resolveProviderTypes(ctx, c, cUUID, d); err != nil {
		return diag.FromErr(err)
	}
	if err := resolveCloudListUUIDs(ctx, c, cUUID, d); err != nil {
		return diag.FromErr(err)
	}
	req := buildUniverse(d)
	earConfig, err := encryptionAtRestCreateConfig(d)
	if err != nil {
		return diag.FromErr(err)
	}
	req.EncryptionAtRestConfig = earConfig
	r, response, err := c.UniverseClusterMutationsAPI.CreateAllClusters(ctx, cUUID).
		UniverseConfigureTaskParams(req).Execute()
	if err != nil {
		errMessage := utils.ErrorFromHTTPResponse(response, err, utils.ResourceEntity,
			"Universe", "Create")
		return diag.FromErr(errMessage)
	}
	d.SetId(*r.ResourceUUID)
	tflog.Debug(ctx, fmt.Sprintf("Waiting for universe %s to be active", d.Id()))
	if err = utils.WaitForTask(ctx, r.GetTaskUUID(), cUUID, c,
		d.Timeout(schema.TimeoutCreate)); err != nil {
		return diag.FromErr(err)
	}
	return resourceUniverseRead(ctx, d, meta)
}

func resourceUniverseRead(
	ctx context.Context,
	d *schema.ResourceData,
	meta interface{}) diag.Diagnostics {
	return readUniverse(ctx, d, meta, d.Get("clusters").([]interface{}))
}

// readUniverse is resourceUniverseRead with knownGFlags, the clusters whose
// gflags stand in for the values that YBA returns as REDACTED.
func readUniverse(
	ctx context.Context,
	d *schema.ResourceData,
	meta interface{},
	knownGFlags []interface{},
) diag.Diagnostics {
	var diags diag.Diagnostics

	c := meta.(*api.APIClient).YugawareClient
	cUUID := meta.(*api.APIClient).CustomerID

	r, response, err := c.UniverseManagementAPI.GetUniverse(ctx, cUUID, d.Id()).Execute()
	if err != nil {
		// If the universe was deleted outside of Terraform, remove it from state
		// so that Terraform can recreate it on the next apply.
		// YBA returns 400 Bad Request with "Cannot find" for deleted universes.
		if utils.IsResourceGone(response, err, d.Id()) {
			tflog.Warn(
				ctx,
				fmt.Sprintf("Universe %s not found, removing from state: %v", d.Id(), err),
			)
			d.SetId("")
			return diags
		}
		errMessage := utils.ErrorFromHTTPResponse(response, err, utils.ResourceEntity,
			"Universe", "Read")
		return diag.FromErr(errMessage)
	}

	u := r.UniverseDetails
	if err = d.Set("root_ca", u.RootCA); err != nil {
		return diag.FromErr(err)
	}
	if err = d.Set("client_root_ca", u.ClientRootCA); err != nil {
		return diag.FromErr(err)
	}
	if err = d.Set("arch", u.GetArch()); err != nil {
		return diag.FromErr(err)
	}
	if err = d.Set("encryption_at_rest",
		flattenEncryptionAtRest(d, u.EncryptionAtRestConfig)); err != nil {
		return diag.FromErr(err)
	}
	oldClusters := d.Get("clusters").([]interface{})
	apiClusters := restoreClustersRedactedGFlags(u.Clusters, knownGFlags)
	newClusters := flattenClusters(apiClusters)
	diags = append(diags, restoreRedactedPasswords(ctx, newClusters, oldClusters)...)
	alignClustersCloudList(newClusters, oldClusters)
	restoreDedicatedMasterFields(newClusters, oldClusters, u.Clusters, d.GetRawConfig())
	keepEquivalentSpecificGFlags(newClusters, oldClusters, apiClusters)
	pruneSpecificGFlagsByConfig(newClusters, d.GetRawConfig())
	if err = d.Set("clusters", newClusters); err != nil {
		return diag.FromErr(err)
	}
	err = d.Set("communication_ports", flattenCommunicationPorts(u.CommunicationPorts))
	if err != nil {
		return diag.FromErr(err)
	}
	err = d.Set("node_details_set", flattenNodeDetailsSet(u.GetNodeDetailsSet()))
	if err != nil {
		return diag.FromErr(err)
	}
	if err = d.Set("db_version_upgrade_state", u.GetSoftwareUpgradeState()); err != nil {
		return diag.FromErr(err)
	}
	return diags
}

// restrictedCommPorts lists the ports that cannot be changed after universe creation.
// YSQL, YCQL, and YEDIS ports require dedicated universe actions to change; the YB
// Controller port is set at creation time only.
var restrictedCommPorts = []string{
	"yql_server_http_port",
	"yql_server_rpc_port",
	"ysql_server_http_port",
	"ysql_server_rpc_port",
	"redis_server_http_port",
	"redis_server_rpc_port",
	"yb_controller_rpc_port",
}

// validateCommPortsNotRestricted returns an error if any port that cannot be changed
// after universe creation differs between old and new state.
func validateCommPortsNotRestricted(d *schema.ResourceData) error {
	if !d.HasChange("communication_ports") {
		return nil
	}
	oldRaw, newRaw := d.GetChange("communication_ports")
	oldList, ok1 := oldRaw.([]interface{})
	newList, ok2 := newRaw.([]interface{})
	if !ok1 || !ok2 || len(oldList) == 0 || len(newList) == 0 {
		return nil
	}
	oldCP, ok1 := oldList[0].(map[string]interface{})
	newCP, ok2 := newList[0].(map[string]interface{})
	if !ok1 || !ok2 {
		return nil
	}
	var changed []string
	for _, port := range restrictedCommPorts {
		if oldCP[port] != newCP[port] {
			changed = append(changed, port)
		}
	}
	if len(changed) > 0 {
		return fmt.Errorf(
			"the following communication ports cannot be changed after universe creation: %s; "+
				"remove these fields from your configuration or reset them to their current values",
			strings.Join(changed, ", "),
		)
	}
	return nil
}

// gflagsChanged returns true when newUI's gflags differ from oldUI's.
// Compares the user-clean MASTER/TSERVER view; non-flat fields
// (gflag_groups, inherit_from_primary, per_az) are only compared when the
// customer authored specific_gflags in HCL (newUI.SpecificGFlags != nil).
// All comparisons treat nil and empty as equivalent.
func gflagsChanged(oldUI, newUI client.UserIntent) bool {
	if !utils.SameStringMap(masterFromIntent(oldUI), masterFromIntent(newUI)) {
		return true
	}
	if !utils.SameStringMap(tserverFromIntent(oldUI), tserverFromIntent(newUI)) {
		return true
	}
	if newUI.SpecificGFlags == nil {
		return false
	}
	var oldGroups []string
	var oldInherit bool
	var oldPerAZ map[string]client.PerProcessFlags
	if oldUI.SpecificGFlags != nil {
		oldGroups = oldUI.SpecificGFlags.GetGflagGroups()
		oldInherit = oldUI.SpecificGFlags.GetInheritFromPrimary()
		if oldUI.SpecificGFlags.PerAZ != nil {
			oldPerAZ = *oldUI.SpecificGFlags.PerAZ
		}
	}
	newGroups := newUI.SpecificGFlags.GetGflagGroups()
	newInherit := newUI.SpecificGFlags.GetInheritFromPrimary()
	var newPerAZ map[string]client.PerProcessFlags
	if newUI.SpecificGFlags.PerAZ != nil {
		newPerAZ = *newUI.SpecificGFlags.PerAZ
	}
	if !utils.SameStringSet(oldGroups, newGroups) {
		return true
	}
	if oldInherit != newInherit {
		return true
	}
	return !samePerAZ(oldPerAZ, newPerAZ)
}

// samePerAZ reports whether a and b set the same flags in each AZ. An AZ entry
// or a process map that sets no flags equals a missing one.
func samePerAZ(a, b map[string]client.PerProcessFlags) bool {
	for _, p := range [][2]map[string]client.PerProcessFlags{{a, b}, {b, a}} {
		for az, f := range p[0] {
			for proc, m := range f.Value {
				if !utils.SameStringMap(m, p[1][az].Value[proc]) {
					return false
				}
			}
		}
	}
	return true
}

// applyGFlagsOnto overlays src's gflag fields onto dst without touching the
// rest. If src has specific_gflags, dst.SpecificGFlags is fully replaced;
// otherwise the legacy flat maps are mirrored into dst.SpecificGFlags.
// PerProcessFlags so UI-set gflag_groups / inherit / per_az survive.
func applyGFlagsOnto(dst *client.UserIntent, src client.UserIntent) {
	if src.SpecificGFlags != nil {
		dst.SpecificGFlags = src.SpecificGFlags
	} else if dst.SpecificGFlags != nil {
		ppfValue := map[string]map[string]string{}
		if dst.SpecificGFlags.PerProcessFlags != nil {
			for k, v := range dst.SpecificGFlags.PerProcessFlags.Value {
				ppfValue[k] = v
			}
		}
		if m := src.GetMasterGFlags(); len(m) > 0 {
			ppfValue["MASTER"] = m
		} else {
			delete(ppfValue, "MASTER")
		}
		if t := src.GetTserverGFlags(); len(t) > 0 {
			ppfValue["TSERVER"] = t
		} else {
			delete(ppfValue, "TSERVER")
		}
		if len(ppfValue) > 0 {
			dst.SpecificGFlags.SetPerProcessFlags(*client.NewPerProcessFlags(ppfValue))
		} else {
			dst.SpecificGFlags.PerProcessFlags = nil
		}
	}
	dst.MasterGFlags = src.MasterGFlags
	dst.TserverGFlags = src.TserverGFlags
}

// masterFromIntent returns the user-set MASTER gflag map. Prefers
// SpecificGFlags.PerProcessFlags (user-clean view) over the deprecated flat
// map, which YBA pollutes with group-derived and per-AZ flags. Falls back
// to the flat map only when SpecificGFlags is absent (pre-2.18.6 universes).
func masterFromIntent(ui client.UserIntent) map[string]string {
	if ui.SpecificGFlags != nil {
		if ui.SpecificGFlags.PerProcessFlags != nil {
			if m, ok := ui.SpecificGFlags.PerProcessFlags.Value["MASTER"]; ok {
				return m
			}
		}
		return map[string]string{}
	}
	return ui.GetMasterGFlags()
}

// tserverFromIntent mirrors masterFromIntent for the TSERVER bucket.
func tserverFromIntent(ui client.UserIntent) map[string]string {
	if ui.SpecificGFlags != nil {
		if ui.SpecificGFlags.PerProcessFlags != nil {
			if t, ok := ui.SpecificGFlags.PerProcessFlags.Value["TSERVER"]; ok {
				return t
			}
		}
		return map[string]string{}
	}
	return ui.GetTserverGFlags()
}

// masterDeviceInfoChanged returns true when any editable master device field
// differs between old and new intents, assuming both MasterDeviceInfo are non-nil.
func masterDeviceInfoChanged(old, new client.UserIntent) bool {
	if old.MasterDeviceInfo == nil || new.MasterDeviceInfo == nil {
		return false
	}
	return old.MasterDeviceInfo.GetNumVolumes() != new.MasterDeviceInfo.GetNumVolumes() ||
		old.MasterDeviceInfo.GetVolumeSize() != new.MasterDeviceInfo.GetVolumeSize() ||
		old.MasterDeviceInfo.GetStorageType() != new.MasterDeviceInfo.GetStorageType() ||
		old.MasterDeviceInfo.GetDiskIops() != new.MasterDeviceInfo.GetDiskIops() ||
		old.MasterDeviceInfo.GetThroughput() != new.MasterDeviceInfo.GetThroughput()
}

// applyDedicatedMasterResizeIntent overlays dedicated-master fields that must flow
// through ResizeNode (smart resize) rather than UpdatePrimaryCluster. Called only
// when the full set of user-intent changes needs to be simulated (pre-flight and
// apply); do NOT use in the post-smart-resize re-check that feeds UpdatePrimaryCluster.
func applyDedicatedMasterResizeIntent(
	oldUserIntent client.UserIntent,
	newUserIntent client.UserIntent,
) (bool, client.UserIntent) {
	if !newUserIntent.GetDedicatedNodes() {
		return false, oldUserIntent
	}
	changed := false
	if oldUserIntent.GetMasterInstanceType() != newUserIntent.GetMasterInstanceType() {
		oldUserIntent.MasterInstanceType = newUserIntent.MasterInstanceType
		changed = true
	}
	return changed, oldUserIntent
}

// simulateAllUserIntentChanges combines editUniverseParameters and
// applyDedicatedMasterResizeIntent for call sites that need the full simulation
// (pre-flight and apply). The two functions are kept separate so that the
// post-smart-resize re-check can call editUniverseParameters alone and avoid
// injecting ResizeNode-only fields (e.g. masterInstanceType) into the subsequent
// UpdatePrimaryCluster request.
func simulateAllUserIntentChanges(
	ctx context.Context,
	oldUserIntent client.UserIntent,
	newUserIntent client.UserIntent,
) (bool, client.UserIntent) {
	changed, intent := editUniverseParameters(ctx, oldUserIntent, newUserIntent)
	dedicatedChanged, intent := applyDedicatedMasterResizeIntent(intent, newUserIntent)
	return changed || dedicatedChanged, intent
}

func editUniverseParameters(ctx context.Context, oldUserIntent client.UserIntent,
	newUserIntent client.UserIntent) (bool, client.UserIntent) {
	// masterInstanceType changes are applied via ResizeNode (same API path the
	// YBA CLI's "resizenode" command uses). They must NOT be included here
	// because UniverseConfigureOptions validates the new intent against existing
	// node instance types and rejects a changed masterInstanceType with a 400
	// ("Instance type X mismatch for node Y, expected Z"). Only device-info
	// field changes (num_volumes, volume_size, storage_type, etc.) that require
	// a full move go through UpdatePrimaryCluster.
	//
	// Exception: when dedicatedNodes itself is being toggled (false->true or true->false)
	// there are no existing dedicated master nodes, so masterInstanceType and
	// masterDeviceInfo must be included in the EditUniverse (UpdatePrimaryCluster)
	// request to provision or deprovision them correctly.
	dedicatedNodesToggled := oldUserIntent.GetDedicatedNodes() != newUserIntent.GetDedicatedNodes()
	dedicatedMasterChanged := dedicatedNodesToggled ||
		(newUserIntent.GetDedicatedNodes() && masterDeviceInfoChanged(oldUserIntent, newUserIntent))

	if !reflect.DeepEqual(oldUserIntent.GetInstanceTags(), newUserIntent.GetInstanceTags()) ||
		!reflect.DeepEqual(oldUserIntent.GetRegionList(), newUserIntent.GetRegionList()) ||
		oldUserIntent.GetNumNodes() != newUserIntent.GetNumNodes() ||
		oldUserIntent.GetReplicationFactor() != newUserIntent.GetReplicationFactor() ||
		oldUserIntent.GetInstanceType() != newUserIntent.GetInstanceType() ||
		oldUserIntent.DeviceInfo.GetNumVolumes() != newUserIntent.DeviceInfo.GetNumVolumes() ||
		oldUserIntent.DeviceInfo.GetVolumeSize() != newUserIntent.DeviceInfo.GetVolumeSize() ||
		oldUserIntent.DeviceInfo.GetStorageType() != newUserIntent.DeviceInfo.GetStorageType() ||
		dedicatedMasterChanged {

		// Full-move warnings. Plan-time full_move.allow gates have already
		// enforced user consent; these just surface which specific change is
		// triggering the full move so operators see it in the logs.
		if (oldUserIntent.DeviceInfo.GetNumVolumes() !=
			newUserIntent.DeviceInfo.GetNumVolumes()) &&
			(oldUserIntent.GetInstanceType() == newUserIntent.GetInstanceType()) {
			tflog.Warn(ctx, "num_volumes change will trigger a FULL MOVE")
		}
		if oldUserIntent.DeviceInfo.GetVolumeSize() >
			newUserIntent.DeviceInfo.GetVolumeSize() {
			tflog.Warn(ctx, "TServer volume size decrease will trigger a FULL MOVE")
		}
		if oldUserIntent.DeviceInfo.GetStorageType() !=
			newUserIntent.DeviceInfo.GetStorageType() {
			tflog.Warn(ctx, fmt.Sprintf(
				"Storage type change from %s to %s will trigger a FULL MOVE",
				oldUserIntent.DeviceInfo.GetStorageType(),
				newUserIntent.DeviceInfo.GetStorageType()))

			newST := newUserIntent.DeviceInfo.GetStorageType()
			if !storageTypesRequireIops[newST] &&
				newUserIntent.DeviceInfo.GetDiskIops() > 0 {
				tflog.Warn(ctx, fmt.Sprintf(
					"disk_iops = %d is set but storage_type %s does not use "+
						"user-provisioned iops; the value will be ignored by YBA.",
					newUserIntent.DeviceInfo.GetDiskIops(), newST))
			}
			if !storageTypesRequireThroughput[newST] &&
				newUserIntent.DeviceInfo.GetThroughput() > 0 {
				tflog.Warn(ctx, fmt.Sprintf(
					"throughput = %d is set but storage_type %s does not use "+
						"user-provisioned throughput; the value will be ignored by YBA.",
					newUserIntent.DeviceInfo.GetThroughput(), newST))
			}
		}
		if newUserIntent.GetDedicatedNodes() &&
			oldUserIntent.MasterDeviceInfo != nil && newUserIntent.MasterDeviceInfo != nil &&
			oldUserIntent.MasterDeviceInfo.GetVolumeSize() >
				newUserIntent.MasterDeviceInfo.GetVolumeSize() {
			tflog.Warn(ctx, "Master volume size decrease will trigger a FULL MOVE")
		}

		// Field-by-field overwrite onto oldUserIntent (current YBA state). Only
		// the fields UpdatePrimaryCluster / UpdateReadOnlyCluster (EditUniverse
		// on the server side) is responsible for are touched.
		oldUserIntent.InstanceTags = newUserIntent.InstanceTags
		oldUserIntent.RegionList = newUserIntent.RegionList
		oldUserIntent.NumNodes = newUserIntent.NumNodes
		oldUserIntent.ReplicationFactor = newUserIntent.ReplicationFactor
		oldUserIntent.InstanceType = newUserIntent.InstanceType
		oldUserIntent.DeviceInfo.NumVolumes = newUserIntent.DeviceInfo.NumVolumes
		oldUserIntent.DeviceInfo.VolumeSize = newUserIntent.DeviceInfo.VolumeSize
		oldUserIntent.DeviceInfo.StorageType = newUserIntent.DeviceInfo.StorageType
		oldUserIntent.DeviceInfo.DiskIops = newUserIntent.DeviceInfo.DiskIops
		oldUserIntent.DeviceInfo.Throughput = newUserIntent.DeviceInfo.Throughput
		// When dedicatedNodes is being toggled on or off, propagate the full set of
		// master fields (DedicatedNodes flag, MasterInstanceType, MasterDeviceInfo)
		// into the UpdatePrimaryCluster request. There are no existing dedicated master
		// nodes at toggle time, so the "Instance type X mismatch" rejection that
		// prevents a standalone masterInstanceType change does not apply here.
		if dedicatedNodesToggled {
			oldUserIntent.DedicatedNodes = newUserIntent.DedicatedNodes
			oldUserIntent.MasterInstanceType = newUserIntent.MasterInstanceType
			oldUserIntent.MasterDeviceInfo = newUserIntent.MasterDeviceInfo
		} else if newUserIntent.GetDedicatedNodes() {
			// MasterInstanceType is intentionally excluded: it is applied via
			// ResizeNode, not UpdatePrimaryCluster.
			if oldUserIntent.MasterDeviceInfo != nil && newUserIntent.MasterDeviceInfo != nil {
				oldUserIntent.MasterDeviceInfo.NumVolumes = newUserIntent.MasterDeviceInfo.NumVolumes
				oldUserIntent.MasterDeviceInfo.VolumeSize = newUserIntent.MasterDeviceInfo.VolumeSize
				oldUserIntent.MasterDeviceInfo.StorageType = newUserIntent.MasterDeviceInfo.StorageType
				oldUserIntent.MasterDeviceInfo.DiskIops = newUserIntent.MasterDeviceInfo.DiskIops
				oldUserIntent.MasterDeviceInfo.Throughput = newUserIntent.MasterDeviceInfo.Throughput
			}
		}

		return true, oldUserIntent
	}
	return false, oldUserIntent
}

// primaryYBSoftwareVersion returns the PRIMARY cluster's yb_software_version.
func primaryYBSoftwareVersion(clusters []client.Cluster) string {
	primary, ok := getClusterByType(clusters, "PRIMARY")
	if !ok {
		return ""
	}
	return primary.UserIntent.GetYbSoftwareVersion()
}

// planPendingFinalize plans the finalize of an upgrade that a refresh found in
// PreFinalize while finalize = true. An apply that ends between the upgrade
// task and its finalize (interrupt, timeout, network error) leaves the universe
// there; without this the config matches the refreshed state and no later plan
// finalizes it. Update then runs the finalize. Only the version the config asks
// for is finalized: a config that changes yb_software_version (e.g. back to the
// version before the pending upgrade) leaves the universe in PreFinalize.
func planPendingFinalize(_ context.Context, d *schema.ResourceDiff, _ interface{}) error {
	if d.Id() == "" ||
		d.Get("db_version_upgrade_state").(string) != "PreFinalize" ||
		!d.Get("db_version_upgrade_options.0.finalize").(bool) {
		return nil
	}
	oldClusters, newClusters := d.GetChange("clusters")
	if primaryYBSoftwareVersion(buildClusters(oldClusters.([]interface{}))) !=
		primaryYBSoftwareVersion(buildClusters(newClusters.([]interface{}))) {
		return nil
	}
	return d.SetNew("db_version_upgrade_state", "Ready")
}

func runFinalizeUpgrade(
	ctx context.Context,
	c *client.APIClient,
	cUUID string,
	uniUUID string,
	clusters []client.Cluster,
	upgradeOption string,
	sleepAfterMasterMs int32,
	sleepAfterTServerMs int32,
	timeout time.Duration,
) diag.Diagnostics {
	finalizeReq := client.FinalizeUpgradeParams{
		Clusters:                       clusters,
		UpgradeOption:                  upgradeOption,
		UpgradeSystemCatalog:           true,
		SleepAfterMasterRestartMillis:  &sleepAfterMasterMs,
		SleepAfterTServerRestartMillis: &sleepAfterTServerMs,
	}
	return utils.DispatchAndWait(ctx, "Finalize Upgrade", cUUID, c, timeout,
		utils.ResourceEntity, "Universe", "Update - Finalize Upgrade",
		func() (string, *http.Response, error) {
			r, resp, err := c.UniverseUpgradesManagementAPI.FinalizeUpgrade(
				ctx, cUUID, uniUUID).FinalizeUpgradeParams(finalizeReq).Execute()
			if err != nil {
				return "", resp, err
			}
			return r.GetTaskUUID(), resp, nil
		},
	)
}

func resourceUniverseUpdate(
	ctx context.Context,
	d *schema.ResourceData,
	meta interface{}) (diags diag.Diagnostics) {
	// Only updates user intent for each cluster
	// cloud Info can have changes in zones
	c := meta.(*api.APIClient).YugawareClient
	cUUID := meta.(*api.APIClient).CustomerID

	// Certificate rotation and encryption at rest run last; until each has,
	// keep its planned block out of the state the deferred Read writes (see
	// revertCertRotation and revertEncryptionAtRest).
	certsRotated := false
	earApplied := false
	// gflagsSent holds the index of each cluster whose planned gflags YBA has
	// applied or confirmed unchanged.
	gflagsSent := map[int]bool{}
	defer func() {
		if !certsRotated {
			revertCertRotation(d)
		}
		if !earApplied {
			revertEncryptionAtRest(d)
		}
		prior, planned := d.GetChange("clusters")
		known := gflagsKnownAfterUpdate(
			prior.([]interface{}), planned.([]interface{}), gflagsSent)
		diags = append(readUniverse(ctx, d, meta, known), diags...)
	}()

	// Reject any attempt to change ports that are immutable after universe creation.
	if err := validateCommPortsNotRestricted(d); err != nil {
		return diag.FromErr(err)
	}

	// Validate cloud_list before any API mutations. These checks are skipped in
	// CustomizeDiff for existing resources to avoid firing during terraform
	// destroy; they run here instead (apply time, update path only).
	if d.HasChange("clusters") {
		clusters := d.Get("clusters").([]interface{})

		// Structural duplicate check (no API call needed).
		if err := validateCloudListDuplicates(clusters); err != nil {
			return diag.FromErr(err)
		}

		for i, clRaw := range clusters {
			if !d.HasChange(fmt.Sprintf("clusters.%d.cloud_list", i)) {
				continue
			}
			cl, ok := clRaw.(map[string]interface{})
			if !ok {
				continue
			}
			// Validate that every AZ code belongs to the region it is listed under.
			if err := validateCloudListAZCodes(
				ctx, c, cUUID, cl["cloud_list"].([]interface{})); err != nil {
				return diag.FromErr(err)
			}
		}

		// Validate that every region in cloud_list is also in user_intent.region_list.
		if err := validateCloudListRegionsInUserIntent(
			ctx, c, cUUID, clusters); err != nil {
			return diag.FromErr(err)
		}
	}

	// =========================================================================
	// --- PRE-FLIGHT CHECK FOR FULL MOVE ---
	// We run a simulation of the cluster edits before executing ANY mutating operations
	// (like Rollbacks, Upgrades, or Toggles) to prevent partial applies if a Full Move
	// is required but not authorized.
	// =========================================================================
	clusterUpdateOpts := make(map[int][]string) // Cache to avoid redundant API calls below

	if d.HasChange("clusters") {
		preflightUni, response, err := c.UniverseManagementAPI.GetUniverse(ctx, cUUID, d.Id()).
			Execute()
		if err != nil {
			errMessage := utils.ErrorFromHTTPResponse(response, err, utils.ResourceEntity,
				"Universe", "Update - Fetch universe for pre-flight check")
			return diag.FromErr(errMessage)
		}
		newUniForPreflight := buildUniverse(d)
		vc := meta.(*api.APIClient).VanillaClient
		token := meta.(*api.APIClient).APIKey

		for i, v := range d.Get("clusters").([]interface{}) {
			if !d.HasChange(fmt.Sprintf("clusters.%d", i)) {
				continue
			}
			cluster := v.(map[string]interface{})
			clusterType := cluster["cluster_type"].(string)

			// Safely skip if indices don't align (e.g. invalid state or mid-creation)
			if i >= len(preflightUni.UniverseDetails.Clusters) ||
				i >= len(newUniForPreflight.Clusters) {
				continue
			}

			oldUserIntent := preflightUni.UniverseDetails.Clusters[i].UserIntent
			newUserIntent := newUniForPreflight.Clusters[i].UserIntent

			editAllowed, simulatedIntent := simulateAllUserIntentChanges(
				ctx,
				oldUserIntent,
				newUserIntent,
			)
			preflightUni.UniverseDetails.Clusters[i].UserIntent = simulatedIntent

			var userAZExplicit bool
			editZoneAllowed := false
			if d.HasChange(fmt.Sprintf("clusters.%d.cloud_list", i)) {
				newPI := newUniForPreflight.Clusters[i].PlacementInfo
				if newPI != nil && len(newPI.CloudList) > 0 {
					var oldCloudList []client.PlacementCloud
					if preflightUni.UniverseDetails.Clusters[i].PlacementInfo != nil {
						oldCloudList = preflightUni.UniverseDetails.Clusters[i].PlacementInfo.CloudList
					}
					fallbackByRegion, fallbackByAZ, fallbackByAZAttrs :=
						fetchProviderZoneFallback(ctx, c, cUUID, oldCloudList, newPI.CloudList)
					resolveAZUUIDs(
						newPI,
						oldCloudList,
						fallbackByRegion,
						fallbackByAZ,
						fallbackByAZAttrs,
					)
					oldAZUUIDs := collectAZUUIDs(oldCloudList)
					newAZUUIDs := collectAZUUIDs(newPI.CloudList)
					clusterUUID := preflightUni.UniverseDetails.Clusters[i].GetUuid()
					for j := range preflightUni.UniverseDetails.NodeDetailsSet {
						n := &preflightUni.UniverseDetails.NodeDetailsSet[j]
						if n.GetPlacementUuid() == clusterUUID && oldAZUUIDs[n.GetAzUuid()] &&
							!newAZUUIDs[n.GetAzUuid()] {
							n.SetState("ToBeRemoved")
						}
					}
					preflightUni.UniverseDetails.Clusters[i].PlacementInfo = newPI
					userAZExplicit = true
					editZoneAllowed = true
				}
			}
			// When cloud_list is configured but unchanged, assert UserAZSelected=true AND
			// overwrite the live cluster PlacementInfo with the user-specified cloud_list.
			//
			// Setting UserAZSelected=true alone is not sufficient: the live PlacementInfo
			// (from the API fetch) may differ from the user's desired placement if a
			// previous FULL_MOVE placed nodes in the wrong regions. Sending the live
			// PlacementInfo with UserAZSelected=true would tell YBA to honour THAT
			// (incorrect) placement. Instead we must send the user's cloud_list-derived
			// PlacementInfo so that FULL_MOVE new nodes land in the correct AZs.
			//
			// AZ UUIDs are resolved from the live state (same logic as the cloud_list
			// changed path) to ensure the placement UUIDs are valid for this universe.
			if !userAZExplicit {
				if pi := newUniForPreflight.Clusters[i].PlacementInfo; pi != nil &&
					len(pi.CloudList) > 0 {
					var oldCL []client.PlacementCloud
					if preflightUni.UniverseDetails.Clusters[i].PlacementInfo != nil {
						oldCL = preflightUni.UniverseDetails.Clusters[i].PlacementInfo.CloudList
					}
					fbr, fba, fbaa := fetchProviderZoneFallback(
						ctx, c, cUUID, oldCL, pi.CloudList)
					resolveAZUUIDs(pi, oldCL, fbr, fba, fbaa)
					preflightUni.UniverseDetails.Clusters[i].PlacementInfo = pi
					userAZExplicit = true
				}
			}

			// When num_nodes changes but the per-AZ NumNodesInAZ sums still equal
			// the old total, redistribute so the placement sent to YBA reflects the
			// new total. Required for dedicatedNodes=true: YBA's isNewUI configure
			// path (PlacementInfoUtil.updateUniverseDefinitionV2) re-derives
			// userIntent.numNodes from sum(numNodesInAZ) before getUpdateOptions
			// runs. Without this, the submitted numNodes is overwritten back to
			// the old total and YBA returns 400 "No changes that could be applied
			// by EditUniverse". The non-dedicated path skips that normalization, so
			// it happens to work even with stale per-AZ counts. Idempotent: a no-op
			// when the user already updated cloud_list to sum to the new total.
			if pi := preflightUni.UniverseDetails.Clusters[i].PlacementInfo; pi != nil &&
				oldUserIntent.GetNumNodes() != newUserIntent.GetNumNodes() &&
				totalNodesInAZs(pi) != int(newUserIntent.GetNumNodes()) {
				redistributeNodesInAZs(pi, int(newUserIntent.GetNumNodes()))
			}

			if editAllowed || editZoneAllowed {
				effectiveCommPorts := effectiveCommunicationPorts(
					d, preflightUni.UniverseDetails.CommunicationPorts)

				configureTaskParams := client.UniverseConfigureTaskParams{
					UniverseUUID:       utils.GetStringPointer(d.Id()),
					ClusterOperation:   utils.GetStringPointer("EDIT"),
					CurrentClusterType: utils.GetStringPointer(clusterType),
					Clusters:           preflightUni.UniverseDetails.Clusters,
					NodeDetailsSet: buildNodeDetailsRespArrayToNodeDetailsArray(
						preflightUni.UniverseDetails.NodeDetailsSet,
					),
					CommunicationPorts:      effectiveCommPorts,
					UserAZSelected:          utils.GetBoolPointer(userAZExplicit),
					AllowInsecure:           preflightUni.UniverseDetails.AllowInsecure,
					RootAndClientRootCASame: preflightUni.UniverseDetails.RootAndClientRootCASame,
					RootCA:                  preflightUni.UniverseDetails.RootCA,
					ClientRootCA:            preflightUni.UniverseDetails.ClientRootCA,
					NodePrefix:              preflightUni.UniverseDetails.NodePrefix,
					XclusterInfo:            preflightUni.UniverseDetails.XclusterInfo,
				}

				opts, err := vc.UniverseUpdateOptions(ctx, cUUID, configureTaskParams, token)
				if err != nil {
					return diag.FromErr(err)
				}

				// Cache the options for this cluster index so we don't have to fetch them again later
				clusterUpdateOpts[i] = opts

				isOnlyFullMove := len(opts) == 1 && opts[0] == "FULL_MOVE"
				if isOnlyFullMove && !d.Get("full_move.0.allow").(bool) {
					return diag.Errorf(
						"Pre-flight safety check: YBA determined the planned edit on the %s Cluster "+
							"requires a FULL MOVE (updateOptions=[\"FULL_MOVE\"]). "+
							"To proceed, set full_move { allow = true } on the universe resource. "+
							"Execution aborted before any changes were made.",
						clusterType,
					)
				}
			}
		}
	}
	// =========================================================================
	// --- END PRE-FLIGHT CHECK ---
	// =========================================================================

	restart, _ := utils.GetNodeRestartSettings(d)
	upgradeOption := restart.UpgradeOption
	sleepAfterMasterMs := restart.SleepAfterMasterMillis
	sleepAfterTServerMs := restart.SleepAfterTServerMillis

	// Rollback is a universe-level operation (not per-cluster): the YBA handler reads
	// prevYBSoftwareConfig from universe-wide details to determine the version to revert to,
	// and rolls back all clusters simultaneously. It must run before the cluster-change loop
	// so that a rollback + other cluster edits in the same apply are both processed.
	if d.HasChange("db_version_upgrade_options") &&
		d.Get("db_version_upgrade_options.0.rollback").(bool) {
		currentUni, response, err := c.UniverseManagementAPI.GetUniverse(ctx, cUUID, d.Id()).
			Execute()
		if err != nil {
			errMessage := utils.ErrorFromHTTPResponse(response, err, utils.ResourceEntity,
				"Universe", "Update - Fetch for rollback")
			return diag.FromErr(errMessage)
		}
		upgradeState := currentUni.UniverseDetails.GetSoftwareUpgradeState()
		if upgradeState != "PreFinalize" {
			tflog.Warn(ctx, fmt.Sprintf(
				"rollback is true but universe db_version_upgrade_state is %q "+
					"(not PreFinalize); skipping rollback. Reset rollback = false "+
					"in your configuration.", upgradeState))
		} else {
			rollbackReq := client.RollbackUpgradeParams{
				Clusters:                       currentUni.UniverseDetails.Clusters,
				UpgradeOption:                  upgradeOption,
				SleepAfterMasterRestartMillis:  &sleepAfterMasterMs,
				SleepAfterTServerRestartMillis: &sleepAfterTServerMs,
			}
			if diags := utils.DispatchAndWait(ctx, "Rollback Upgrade", cUUID, c,
				d.Timeout(schema.TimeoutUpdate),
				utils.ResourceEntity, "Universe", "Update - Rollback Upgrade",
				func() (string, *http.Response, error) {
					r, resp, err := c.UniverseUpgradesManagementAPI.RollbackUpgrade(
						ctx, cUUID, d.Id()).RollbackUpgradeParams(rollbackReq).Execute()
					if err != nil {
						return "", resp, err
					}
					return r.GetTaskUUID(), resp, nil
				},
			); diags != nil {
				return diags
			}
			// Reset rollback to false in state after a successful rollback.
			// This intentionally creates a plan diff (state=false vs config=true) on the
			// next run, which signals to the user that they must set rollback = false
			// in their configuration to reach a steady state. Without this reset, state
			// would stay true and no diff would appear, leaving a stale value in state that
			// silently re-triggers the rollback logic on every apply until the user changes
			// their config anyway.
			if opts, ok := d.GetOk("db_version_upgrade_options"); ok {
				optList := opts.([]interface{})
				if len(optList) > 0 && optList[0] != nil {
					opt := optList[0].(map[string]interface{})
					opt["rollback"] = false
					if err := d.Set("db_version_upgrade_options", optList); err != nil {
						return diag.FromErr(err)
					}
				}
			}
		}
	}

	// Finalize a pending upgrade before anything else: with finalize = true the
	// universe must not stay in PreFinalize. This covers flipping finalize from
	// false to true after a monitoring phase, and an upgrade whose apply ended
	// before its own finalize ran (planPendingFinalize plans that case). A
	// universe that is Ready, e.g. ahead of an upgrade in this apply, is skipped,
	// and so is a pending upgrade to a version other than the configured one:
	// finalizing it would commit the version the config moves away from.
	if d.Get("db_version_upgrade_options.0.finalize").(bool) {
		currentUni, response, err := c.UniverseManagementAPI.GetUniverse(ctx, cUUID, d.Id()).
			Execute()
		if err != nil {
			errMessage := utils.ErrorFromHTTPResponse(response, err, utils.ResourceEntity,
				"Universe", "Update - Fetch for finalize")
			return diag.FromErr(errMessage)
		}
		configVersion := primaryYBSoftwareVersion(
			buildClusters(d.Get("clusters").([]interface{})))
		if currentUni.UniverseDetails.GetSoftwareUpgradeState() == "PreFinalize" &&
			primaryYBSoftwareVersion(currentUni.UniverseDetails.Clusters) == configVersion {
			if diags := runFinalizeUpgrade(ctx, c, cUUID, d.Id(),
				currentUni.UniverseDetails.Clusters,
				upgradeOption,
				sleepAfterMasterMs, sleepAfterTServerMs,
				d.Timeout(schema.TimeoutUpdate)); diags != nil {
				return diags
			}
		}
	}

	// True once a cluster edit dispatches with communication_ports bundled in.
	portsBundledInClusterEdit := false
	if d.HasChange("clusters") {
		clusters := d.Get("clusters").([]interface{})
		priorRaw, _ := d.GetChange("clusters")
		priorClusters, _ := priorRaw.([]interface{})
		// Gflag values that YBA returns with REDACTED compare as the state value
		// they stand for, so that a secret changed in the config sends an
		// upgrade. Where state holds REDACTED too (after an import, or from an
		// earlier release), they stay REDACTED, and the upgrade sends the
		// configured value (see dispatchGFlagsUpgrade).
		restoredGFlags := func(u *client.UniverseResp) []client.Cluster {
			return restoreClustersRedactedGFlags(u.UniverseDetails.Clusters, priorClusters)
		}
		updateUni, response, err := c.UniverseManagementAPI.GetUniverse(ctx, cUUID, d.Id()).
			Execute()
		if err != nil {
			errMessage := utils.ErrorFromHTTPResponse(response, err, utils.ResourceEntity,
				"Universe", "Update - Fetch universe")
			return diag.FromErr(errMessage)
		}
		newUni := buildUniverse(d)

		// Detect image bundle changes and scale direction across all clusters
		var imageBundleUpgrades []client.ImageBundleUpgradeInfo
		hasScaleOut := false
		for j, cl := range updateUni.UniverseDetails.Clusters {
			if j >= len(newUni.Clusters) {
				continue
			}
			oldIB := cl.UserIntent.GetImageBundleUUID()
			newIB := newUni.Clusters[j].UserIntent.GetImageBundleUUID()
			// Skip when newIB is empty: the user omitted image_bundle_uuid in config
			// (DiffSuppressFunc handles the no-diff case in state). Dispatching a
			// VMImageUpgrade with an empty bundle UUID would fail or corrupt the universe.
			if newIB != "" && oldIB != newIB {
				imageBundleUpgrades = append(imageBundleUpgrades,
					*client.NewImageBundleUpgradeInfo(cl.GetUuid(), newIB))
			}
			if newUni.Clusters[j].UserIntent.GetNumNodes() >
				cl.UserIntent.GetNumNodes() {
				hasScaleOut = true
			}
		}

		// Pick the gflag upgrade path from raw HCL (state is unreliable).
		// specific_gflags -> collect per-cluster deltas, dispatch once after
		// the loop. Flat-only -> legacy in-loop dispatch from the Primary.
		usingSpecificGFlags := false
		rawConfig := d.GetRawConfig()
		for j := range newUni.Clusters {
			if rawConfigHasSpecificGFlags(rawConfig, j) {
				usingSpecificGFlags = true
				break
			}
		}

		// VM Image Upgrade BEFORE cluster operations if scaling out.
		// New nodes will be provisioned with the new image directly.
		if len(imageBundleUpgrades) > 0 && hasScaleOut {
			if diagErr := performVMImageUpgrade(
				ctx, c, cUUID, d, updateUni, imageBundleUpgrades,
				sleepAfterMasterMs, sleepAfterTServerMs,
			); diagErr != nil {
				return diagErr
			}
			imageBundleUpgrades = nil

			updateUni, response, err = c.UniverseManagementAPI.GetUniverse(
				ctx, cUUID, d.Id()).Execute()
			if err != nil {
				errMessage := utils.ErrorFromHTTPResponse(
					response, err, utils.ResourceEntity,
					"Universe", "Update - Fetch universe")
				return diag.FromErr(errMessage)
			}
			newUni = buildUniverse(d)
		}

		// addedCluster is the index of the read replica that this apply adds,
		// or -1. It is created after the edits of the existing clusters, so
		// that it joins the primary as the config leaves it (YBA requires the
		// same software version and the same API and encryption settings).
		addedCluster := -1
		if len(clusters) > 2 {
			tflog.Error(ctx, "Cannot have more than 1 Read only cluster")
		} else {
			if len(updateUni.UniverseDetails.Clusters) < len(clusters) {
				addedCluster = len(clusters) - 1
			} else if len(updateUni.UniverseDetails.Clusters) > len(clusters) {
				var clusterUUID string
				for _, v := range updateUni.UniverseDetails.Clusters {
					if v.ClusterType == "ASYNC" {
						clusterUUID = *v.Uuid
					}
				}

				if diags := utils.DispatchAndWait(ctx, "Delete Read Replica Cluster", cUUID, c,
					d.Timeout(schema.TimeoutUpdate),
					utils.ResourceEntity, "Universe", "Update - Delete Read Replica cluster",
					func() (string, *http.Response, error) {
						r, resp, delErr := c.UniverseClusterMutationsAPI.DeleteReadonlyCluster(
							ctx, cUUID, d.Id(), clusterUUID).IsForceDelete(
							d.Get("delete_options.0.force_delete").(bool)).Execute()
						if delErr != nil {
							return "", resp, delErr
						}
						return r.GetTaskUUID(), resp, nil
					},
				); diags != nil {
					return diags
				}
				// Re-fetch after deletion so that subsequent cluster operations
				// (upgrades, resizes, etc.) do not send the deleted ASYNC cluster
				// in their Clusters payload, which would cause YBA to reject or
				// mishandle the request.
				updateUni, response, err = c.UniverseManagementAPI.GetUniverse(
					ctx, cUUID, d.Id()).Execute()
				if err != nil {
					diagErr := diag.FromErr(utils.ErrorFromHTTPResponse(response, err,
						utils.ResourceEntity, "Universe",
						"Update - Fetch universe after Read Replica deletion"))
					return diagErr
				}
			}
		}
		for i, v := range clusters {
			if i == addedCluster || !d.HasChange(fmt.Sprintf("clusters.%d", i)) {
				continue
			}
			cluster := v.(map[string]interface{})

			oldUserIntent := updateUni.UniverseDetails.Clusters[i].UserIntent
			newUserIntent := newUni.Clusters[i].UserIntent
			if cluster["cluster_type"] == "PRIMARY" {

				// Software Upgrade
				if oldUserIntent.GetYbSoftwareVersion() != newUserIntent.GetYbSoftwareVersion() {
					// Stamp only the upgraded field onto the live intent (the
					// editUniverseParameters whitelist idiom): swapping in
					// newUserIntent wholesale nils fields managed out-of-band
					// (enableLB, audit log config).
					updateUni.UniverseDetails.Clusters[i].UserIntent.YbSoftwareVersion =
						newUserIntent.YbSoftwareVersion

					finalize := d.Get("db_version_upgrade_options.0.finalize").(bool)

					req := client.SoftwareUpgradeParams{
						YbSoftwareVersion:              newUserIntent.GetYbSoftwareVersion(),
						Clusters:                       updateUni.UniverseDetails.Clusters,
						UpgradeOption:                  upgradeOption,
						UpgradeSystemCatalog:           true,
						SleepAfterMasterRestartMillis:  &sleepAfterMasterMs,
						SleepAfterTServerRestartMillis: &sleepAfterTServerMs,
					}

					if diags := utils.DispatchAndWait(ctx, "DB Version Upgrade", cUUID, c,
						d.Timeout(schema.TimeoutUpdate),
						utils.ResourceEntity, "Universe", "Update - DB Version Upgrade",
						func() (string, *http.Response, error) {
							r, resp, e := c.UniverseUpgradesManagementAPI.UpgradeDBVersion(
								ctx, cUUID, d.Id()).SoftwareUpgradeParams(req).Execute()
							if e != nil {
								return "", resp, e
							}
							return r.GetTaskUUID(), resp, nil
						},
					); diags != nil {
						return diags
					}

					// Finalize after upgrade if configured
					if finalize {
						updateUni, response, err = c.UniverseManagementAPI.GetUniverse(
							ctx, cUUID, d.Id()).Execute()
						if err != nil {
							errMessage := utils.ErrorFromHTTPResponse(
								response, err, utils.ResourceEntity,
								"Universe", "Update - Fetch post-upgrade state",
							)
							return diag.FromErr(errMessage)
						}
						upgradeState := updateUni.UniverseDetails.GetSoftwareUpgradeState()
						if upgradeState == "PreFinalize" {
							tflog.Info(ctx, "Universe is in PreFinalize state, finalizing upgrade")
							if diags := runFinalizeUpgrade(ctx, c, cUUID, d.Id(),
								updateUni.UniverseDetails.Clusters,
								upgradeOption,
								sleepAfterMasterMs, sleepAfterTServerMs,
								d.Timeout(schema.TimeoutUpdate)); diags != nil {
								return diags
							}
						} else {
							tflog.Info(ctx, fmt.Sprintf(
								"Universe db_version_upgrade_state is %q, skipping finalize",
								upgradeState))
						}
					}
				}

				updateUni, response, err = c.UniverseManagementAPI.GetUniverse(ctx, cUUID, d.Id()).
					Execute()
				if err != nil {
					errMessage := utils.ErrorFromHTTPResponse(response, err, utils.ResourceEntity,
						"Universe", "Update - Fetch universe")
					return diag.FromErr(errMessage)
				}
				oldUserIntent = restoredGFlags(updateUni)[i].UserIntent

				// Legacy flat-only gflag dispatch. specific_gflags path is
				// handled by performGFlagsUpgrade after the loop.
				if !usingSpecificGFlags && gflagsChanged(oldUserIntent, newUserIntent) {
					redacted := hasRedactedGFlags(updateUni.UniverseDetails.Clusters[i].UserIntent)
					applyGFlagsOnto(
						&updateUni.UniverseDetails.Clusters[i].UserIntent,
						newUserIntent,
					)
					req := client.GFlagsUpgradeParams{
						MasterGFlags:                   masterFromIntent(newUserIntent),
						TserverGFlags:                  tserverFromIntent(newUserIntent),
						Clusters:                       updateUni.UniverseDetails.Clusters,
						UpgradeOption:                  upgradeOption,
						SleepAfterMasterRestartMillis:  &sleepAfterMasterMs,
						SleepAfterTServerRestartMillis: &sleepAfterTServerMs,
					}
					if diags := utils.DispatchAndWait(ctx, "GFlags Upgrade", cUUID, c,
						d.Timeout(schema.TimeoutUpdate),
						utils.ResourceEntity, "Universe", "Update - GFlags",
						dispatchGFlagsUpgrade(ctx, c, cUUID, d.Id(), req, redacted),
					); diags != nil {
						return diags
					}
					gflagsSent[i] = true
				}

				updateUni, response, err = c.UniverseManagementAPI.GetUniverse(ctx, cUUID,
					d.Id()).Execute()
				if err != nil {
					errMessage := utils.ErrorFromHTTPResponse(response, err, utils.ResourceEntity,
						"Universe", "Update - Fetch universe")
					return diag.FromErr(errMessage)
				}
				oldUserIntent = updateUni.UniverseDetails.Clusters[i].UserIntent

				// TLS Toggle
				if (oldUserIntent.GetEnableClientToNodeEncrypt() !=
					newUserIntent.GetEnableClientToNodeEncrypt()) ||
					(oldUserIntent.GetEnableNodeToNodeEncrypt() !=
						newUserIntent.GetEnableNodeToNodeEncrypt()) {
					if newUserIntent.EnableClientToNodeEncrypt != nil {
						updateUni.UniverseDetails.Clusters[i].UserIntent.EnableClientToNodeEncrypt =
							newUserIntent.EnableClientToNodeEncrypt
					}
					if newUserIntent.EnableNodeToNodeEncrypt != nil {
						updateUni.UniverseDetails.Clusters[i].UserIntent.EnableNodeToNodeEncrypt =
							newUserIntent.EnableNodeToNodeEncrypt
					}
					// updateUni.UniverseDetails.Clusters[i].UserIntent = newUserIntent

					// When re-enabling TLS, pass the cert UUIDs that were used at create
					// time so YBA reuses them instead of auto-generating new certificates.
					// We prefer the Terraform plan value (d.Get) because it always reflects
					// the user's intent: an explicitly-configured UUID is returned directly,
					// and an auto-generated UUID stored in state is returned via the
					// DiffSuppressFunc when the config field is left empty.
					// Fall back to the live universe value for each field that is still
					// empty after consulting the plan (e.g. when YBA cleared the field
					// during a previous TLS disable).
					tlsRootCA := d.Get("root_ca").(string)
					if tlsRootCA == "" {
						tlsRootCA = updateUni.UniverseDetails.GetRootCA()
					}
					tlsClientRootCA := d.Get("client_root_ca").(string)
					if tlsClientRootCA == "" {
						tlsClientRootCA = updateUni.UniverseDetails.GetClientRootCA()
					}
					// Mirror the same rootAndClientRootCASame logic used at create time.
					// nil means "let the server default to true (same cert for both)".
					// false means "use separate certs for node-to-node and client-to-node".
					var tlsRootAndClientSame *bool
					if tlsClientRootCA != "" &&
						(tlsRootCA == "" || tlsClientRootCA != tlsRootCA) {
						tlsRootAndClientSame = utils.GetBoolPointer(false)
					}

					req := client.TlsToggleParams{
						EnableClientToNodeEncrypt:      newUserIntent.GetEnableClientToNodeEncrypt(),
						EnableNodeToNodeEncrypt:        newUserIntent.GetEnableNodeToNodeEncrypt(),
						Clusters:                       updateUni.UniverseDetails.Clusters,
						UpgradeOption:                  "Non-Rolling",
						SleepAfterMasterRestartMillis:  &sleepAfterMasterMs,
						SleepAfterTServerRestartMillis: &sleepAfterTServerMs,
						RootAndClientRootCASame:        tlsRootAndClientSame,
					}
					if tlsRootCA != "" {
						req.RootCA = utils.GetStringPointer(tlsRootCA)
					}
					if tlsClientRootCA != "" {
						req.ClientRootCA = utils.GetStringPointer(tlsClientRootCA)
					}
					if diags := utils.DispatchAndWait(ctx, "TLS Toggle", cUUID, c,
						d.Timeout(schema.TimeoutUpdate),
						utils.ResourceEntity, "Universe", "Update - TLS Toggle",
						func() (string, *http.Response, error) {
							r, resp, e := c.UniverseUpgradesManagementAPI.UpgradeTls(
								ctx, cUUID, d.Id()).TlsToggleParams(req).Execute()
							if e != nil {
								return "", resp, e
							}
							return r.GetTaskUUID(), resp, nil
						},
					); diags != nil {
						return diags
					}
				}

				updateUni, response, err = c.UniverseManagementAPI.GetUniverse(ctx, cUUID, d.Id()).
					Execute()
				if err != nil {
					errMessage := utils.ErrorFromHTTPResponse(response, err, utils.ResourceEntity,
						"Universe", "Update - Fetch universe")
					return diag.FromErr(errMessage)
				}
				oldUserIntent = updateUni.UniverseDetails.Clusters[i].UserIntent

				// Systemd upgrade
				if !oldUserIntent.GetUseSystemd() &&
					newUserIntent.GetUseSystemd() {
					// Live-intent stamp; see Software Upgrade above.
					updateUni.UniverseDetails.Clusters[i].UserIntent.UseSystemd =
						newUserIntent.UseSystemd
					req := client.SystemdUpgradeParams{
						Clusters:                       updateUni.UniverseDetails.Clusters,
						UpgradeOption:                  upgradeOption,
						SleepAfterMasterRestartMillis:  &sleepAfterMasterMs,
						SleepAfterTServerRestartMillis: &sleepAfterTServerMs,
					}
					if diags := utils.DispatchAndWait(ctx, "Systemd Upgrade", cUUID, c,
						d.Timeout(schema.TimeoutUpdate),
						utils.ResourceEntity, "Universe", "Update - Systemd",
						func() (string, *http.Response, error) {
							r, resp, e := c.UniverseUpgradesManagementAPI.UpgradeSystemd(
								ctx, cUUID, d.Id()).SystemdUpgradeParams(req).Execute()
							if e != nil {
								return "", resp, e
							}
							return r.GetTaskUUID(), resp, nil
						},
					); diags != nil {
						return diags
					}
				} else if oldUserIntent.GetUseSystemd() &&
					!newUserIntent.GetUseSystemd() {
					tflog.Error(ctx, "Cannot disable Systemd")
				}

				updateUni, response, err = c.UniverseManagementAPI.GetUniverse(ctx, cUUID, d.Id()).
					Execute()
				if err != nil {
					errMessage := utils.ErrorFromHTTPResponse(response, err, utils.ResourceEntity,
						"Universe", "Update - Fetch universe")
					return diag.FromErr(errMessage)
				}
				oldUserIntent = updateUni.UniverseDetails.Clusters[i].UserIntent

				// Num of nodes, Instance Type, Num of Volumes, Volume Size, User Tags changes
				var editAllowed, editZoneAllowed bool
				editAllowed, updateUni.UniverseDetails.Clusters[i].UserIntent =
					simulateAllUserIntentChanges(
						ctx,
						oldUserIntent,
						newUserIntent,
					)

				// Placement (cloud_list) changes: update PlacementInfo and mark removed-AZ
				// nodes as ToBeRemoved so the backend detects the placement diff.
				//
				// We only act when the new cloud_list is non-empty. If the new value is
				// empty, we do nothing. This handles two cases safely:
				//
				//   1. User never configured cloud_list: the SDK v2 may spuriously report
				//      HasChange=true for an Optional+Computed TypeList nested inside a
				//      Required TypeList parent (it resets the unconfigured child to its
				//      zero value instead of using prior Computed state). Acting on an
				//      empty newPI here would incorrectly clear placement on a live
				//      universe the user never touched.
				//
				//   2. User intentionally removes cloud_list from their config: switching
				//      back to auto-placement is not supported via a config change alone
				//      because we cannot distinguish this from case 1. Destroy and
				//      recreate the universe to reset placement.
				var userAZExplicit bool
				if d.HasChange(fmt.Sprintf("clusters.%d.cloud_list", i)) {
					newPI := newUni.Clusters[i].PlacementInfo
					if newPI != nil && len(newPI.CloudList) > 0 {
						var oldCloudList []client.PlacementCloud
						if updateUni.UniverseDetails.Clusters[i].PlacementInfo != nil {
							oldCloudList = updateUni.UniverseDetails.Clusters[i].PlacementInfo.CloudList
						}
						fallbackByRegion, fallbackByAZ, fallbackByAZAttrs := fetchProviderZoneFallback(
							ctx,
							c,
							cUUID,
							oldCloudList,
							newPI.CloudList,
						)
						resolveAZUUIDs(
							newPI,
							oldCloudList,
							fallbackByRegion,
							fallbackByAZ,
							fallbackByAZAttrs,
						)
						oldAZUUIDs := collectAZUUIDs(oldCloudList)
						newAZUUIDs := collectAZUUIDs(newPI.CloudList)
						clusterUUID := updateUni.UniverseDetails.Clusters[i].GetUuid()
						for j := range updateUni.UniverseDetails.NodeDetailsSet {
							n := &updateUni.UniverseDetails.NodeDetailsSet[j]
							if n.GetPlacementUuid() == clusterUUID &&
								oldAZUUIDs[n.GetAzUuid()] && !newAZUUIDs[n.GetAzUuid()] {
								n.SetState("ToBeRemoved")
							}
						}
						updateUni.UniverseDetails.Clusters[i].PlacementInfo = newPI
						userAZExplicit = true
						editZoneAllowed = true
					}
				}
				// When cloud_list is configured but unchanged, assert UserAZSelected=true AND
				// overwrite the live cluster PlacementInfo with the user-specified cloud_list.
				// See the identical block in the pre-flight path above for the full rationale:
				// sending the live PlacementInfo alone is not sufficient because a previous
				// bad FULL_MOVE may have left nodes in the wrong regions. Overwriting ensures
				// the UpdatePrimaryCluster request contains the user's intended placement.
				if !userAZExplicit {
					if pi := newUni.Clusters[i].PlacementInfo; pi != nil &&
						len(pi.CloudList) > 0 {
						var oldCL []client.PlacementCloud
						if updateUni.UniverseDetails.Clusters[i].PlacementInfo != nil {
							oldCL = updateUni.UniverseDetails.Clusters[i].PlacementInfo.CloudList
						}
						fbr, fba, fbaa := fetchProviderZoneFallback(
							ctx, c, cUUID, oldCL, pi.CloudList)
						resolveAZUUIDs(pi, oldCL, fbr, fba, fbaa)
						updateUni.UniverseDetails.Clusters[i].PlacementInfo = pi
						userAZExplicit = true
					}
				}

				// When num_nodes changes but the per-AZ NumNodesInAZ sums in PlacementInfo
				// still equal the old total, redistribute so the request sent to YBA
				// reflects the new total. Two cases require this:
				//   1. cloud_list absent from the config: YBA's EditUniverse handler
				//      calls isSamePlacement() on the unchanged PlacementInfo and
				//      returns "No changes that could be applied by EditUniverse" (HTTP 400).
				//   2. dedicatedNodes=true: YBA's isNewUI configure path re-derives
				//      userIntent.numNodes from sum(numNodesInAZ) before computing
				//      update options, erasing the submitted numNodes diff.
				// The totalNodesInAZs check makes this a no-op when the user already
				// supplied a cloud_list whose AZ counts sum to the new total.
				if pi := updateUni.UniverseDetails.Clusters[i].PlacementInfo; pi != nil &&
					oldUserIntent.GetNumNodes() != newUserIntent.GetNumNodes() &&
					totalNodesInAZs(pi) != int(newUserIntent.GetNumNodes()) {
					redistributeNodesInAZs(pi, int(newUserIntent.GetNumNodes()))
				}

				if editAllowed || editZoneAllowed {
					effectiveCommPorts := effectiveCommunicationPorts(
						d, updateUni.UniverseDetails.CommunicationPorts)

					// Retrieve the cached options from our pre-flight check! No API call needed.
					opts := clusterUpdateOpts[i]

					smartResize := false
					smartResizeOption := "Rolling"
					hasUpdate := false
					hasFullMove := false
					isOnlyFullMove := len(opts) == 1 && opts[0] == "FULL_MOVE"

					for _, o := range opts {
						if o == "SMART_RESIZE_NON_RESTART" || o == "SMART_RESIZE" {
							smartResize = true
						}
						if o == "UPDATE" {
							hasUpdate = true
						}
						if o == "FULL_MOVE" {
							hasFullMove = true
						}
					}

					// full_move.force = true: when YBA reports both smart resize and FULL
					// MOVE as available, route this edit through FULL MOVE instead of smart
					// resize. Setting smartResize = false and isOnlyFullMove = true diverts
					// the dispatcher below into UpdatePrimaryCluster without touching the
					// rest of the routing logic. The plan-time consistency validator has
					// already enforced allow = true when force = true, so the pre-flight
					// gate above is not re-checked here.
					if d.Get("full_move.0.force").(bool) && hasFullMove && smartResize {
						smartResize = false
						isOnlyFullMove = true
						tflog.Info(ctx, fmt.Sprintf(
							"full_move.force = true: routing PRIMARY cluster %d edit through "+
								"FULL MOVE instead of smart resize", i))
					}

					// 1. Execute Smart Resize if flagged
					if smartResize {
						resizeReq := client.ResizeNodeParams{
							UpgradeOption: smartResizeOption,
							Clusters:      updateUni.UniverseDetails.Clusters,
							NodeDetailsSet: buildNodeDetailsRespArrayToNodeDetailsArray(
								updateUni.UniverseDetails.NodeDetailsSet),
							SleepAfterMasterRestartMillis:  &sleepAfterMasterMs,
							SleepAfterTServerRestartMillis: &sleepAfterTServerMs,
						}
						if diags := utils.DispatchAndWait(ctx, "Resize Nodes", cUUID, c,
							d.Timeout(schema.TimeoutUpdate),
							utils.ResourceEntity, "Universe", "Update - Resize Nodes",
							func() (string, *http.Response, error) {
								r, resp, e := c.UniverseUpgradesManagementAPI.ResizeNode(
									ctx, cUUID, d.Id()).ResizeNodeParams(resizeReq).Execute()
								if e != nil {
									return "", resp, e
								}
								return r.GetTaskUUID(), resp, nil
							},
						); diags != nil {
							return diags
						}

						// Re-fetch after smart resize so that the UpdatePrimaryCluster call
						// below receives an accurate NodeDetailsSet. The rolling resize
						// updated the nodes in-place on the server, but the in-memory
						// updateUni.NodeDetailsSet still reflects the pre-resize state (e.g.
						// old instance types). Without a refresh, YBA interprets the
						// intent/node mismatch as a full-move trigger: it provisions new
						// nodes with the new instance type and decommissions the already-
						// resized ones.
						updateUni, response, err = c.UniverseManagementAPI.GetUniverse(
							ctx, cUUID, d.Id()).Execute()
						if err != nil {
							diagErr := diag.FromErr(utils.ErrorFromHTTPResponse(response, err,
								utils.ResourceEntity, "Universe",
								"Update - Fetch universe after smart resize"))
							return diagErr
						} // Re-check whether any user-intent fields still need
						// UpdatePrimaryCluster after the smart resize has been applied.
						// If smart resize handled every pending change, suppress UPDATE so
						// no stale-nodeset UpdatePrimaryCluster request is sent.
						if hasUpdate {
							freshOld := updateUni.UniverseDetails.Clusters[i].UserIntent
							var stillNeeded bool
							stillNeeded, updateUni.UniverseDetails.Clusters[i].UserIntent =
								editUniverseParameters(ctx, freshOld, newUserIntent)
							if !stillNeeded {
								hasUpdate = false
							}
						}
						// Re-apply the desired PlacementInfo and re-mark removed-AZ nodes
						// on the freshly fetched NodeDetailsSet (the pre-resize AZ markings
						// are stale after the universe re-fetch).
						if editZoneAllowed {
							resolvedNewPI := newUni.Clusters[i].PlacementInfo
							if resolvedNewPI != nil && len(resolvedNewPI.CloudList) > 0 {
								var freshOldCloudList []client.PlacementCloud
								if updateUni.UniverseDetails.Clusters[i].PlacementInfo != nil {
									freshOldCloudList =
										updateUni.UniverseDetails.Clusters[i].PlacementInfo.CloudList
								}
								freshOldAZUUIDs := collectAZUUIDs(freshOldCloudList)
								resolvedAZUUIDs := collectAZUUIDs(resolvedNewPI.CloudList)
								clusterUUID := updateUni.UniverseDetails.Clusters[i].GetUuid()
								for j := range updateUni.UniverseDetails.NodeDetailsSet {
									n := &updateUni.UniverseDetails.NodeDetailsSet[j]
									if n.GetPlacementUuid() == clusterUUID &&
										freshOldAZUUIDs[n.GetAzUuid()] &&
										!resolvedAZUUIDs[n.GetAzUuid()] {
										n.SetState("ToBeRemoved")
									}
								}
								updateUni.UniverseDetails.Clusters[i].PlacementInfo = resolvedNewPI
							}
						}
					}

					// 2. Execute Update if flagged (or if minor config changes with empty opts).
					// Defense-in-depth: the plan-time validator (resourceUniverseDiff)
					// rejects per-AZ replication_factor distributions YBA would
					// normalise. If somehow we still reach apply with editZoneAllowed
					// but no update options, an RF-only change that survives the
					// plan check is the most likely culprit; LP-only diffs are sent
					// directly to UpdatePrimaryCluster via the len(opts)==0 branch.
					if !editAllowed && editZoneAllowed && !hasUpdate && !isOnlyFullMove &&
						!smartResize {
						if d.HasChange(fmt.Sprintf("clusters.%d.cloud_list", i)) {
							oldCLRaw, newCLRaw := d.GetChange(
								fmt.Sprintf("clusters.%d.cloud_list", i))
							oldCL, _ := oldCLRaw.([]interface{})
							newCL, _ := newCLRaw.([]interface{})
							if reflect.DeepEqual(
								cloudListWithoutLeaderPreferenceAndRF(oldCL),
								cloudListWithoutLeaderPreferenceAndRF(newCL),
							) {
								// RF changed but YBA returned no options. LP-only
								// (RF unchanged) falls through to UpdatePrimaryCluster.
								if !reflect.DeepEqual(
									cloudListWithoutLeaderPreference(oldCL),
									cloudListWithoutLeaderPreference(newCL),
								) {
									return diag.Errorf(
										"clusters[%d]: the per-AZ replication_factor "+
											"distribution is invalid for this topology and was "+
											"discarded by YBA. Set per-AZ replication_factor "+
											"values that sum to user_intent.replication_factor "+
											"(with no zone at 0 unless the number of zones "+
											"exceeds user_intent.replication_factor), or change "+
											"user_intent.replication_factor / add zones in the "+
											"same apply (YBA returned no update options: %v)",
										i, opts)
								}
							}
						}
					}
					if isOnlyFullMove || hasUpdate || len(opts) == 0 {
						req := client.UniverseConfigureTaskParams{
							UniverseUUID:       utils.GetStringPointer(d.Id()),
							CurrentClusterType: utils.GetStringPointer("PRIMARY"),
							Clusters:           updateUni.UniverseDetails.Clusters,
							NodeDetailsSet: buildNodeDetailsRespArrayToNodeDetailsArray(
								updateUni.UniverseDetails.NodeDetailsSet,
							),
							CommunicationPorts:      effectiveCommPorts,
							UserAZSelected:          utils.GetBoolPointer(userAZExplicit),
							AllowInsecure:           updateUni.UniverseDetails.AllowInsecure,
							RootAndClientRootCASame: updateUni.UniverseDetails.RootAndClientRootCASame,
							RootCA:                  updateUni.UniverseDetails.RootCA,
							ClientRootCA:            updateUni.UniverseDetails.ClientRootCA,
							NodePrefix:              updateUni.UniverseDetails.NodePrefix,
							XclusterInfo:            updateUni.UniverseDetails.XclusterInfo,
						}

						if diags := utils.DispatchAndWait(ctx, "Update Primary Cluster", cUUID, c,
							d.Timeout(schema.TimeoutUpdate),
							utils.ResourceEntity, "Universe", "Update - Primary Cluster",
							func() (string, *http.Response, error) {
								r, resp, e := c.UniverseClusterMutationsAPI.UpdatePrimaryCluster(
									ctx, cUUID, d.Id()).UniverseConfigureTaskParams(req).Execute()
								if e != nil {
									return "", resp, e
								}
								return r.GetTaskUUID(), resp, nil
							},
						); diags != nil {
							return diags
						}
						portsBundledInClusterEdit = true
					} else if !smartResize {
						// 3. Fallback abort: Only trigger if NO valid action was taken across both blocks
						return diag.Errorf(
							"Safety abort: YBA returned unexpected update options %v for the planned edit. "+
								"Execution aborted.",
							opts,
						)
					}
				}

			} else {

				// Ignore Software, GFlags, Systemd, TLS Upgrade changes to Read-Only Cluster
				rrUni, rrResp, rrErr := c.UniverseManagementAPI.GetUniverse(ctx, cUUID, d.Id()).
					Execute()
				if rrErr != nil {
					errMessage := utils.ErrorFromHTTPResponse(rrResp, rrErr, utils.ResourceEntity,
						"Universe", "Update - Fetch universe")
					if rrResp != nil {
						_ = rrResp.Body.Close()
					}
					return diag.FromErr(errMessage)
				}
				if rrResp != nil {
					_ = rrResp.Body.Close()
				}
				updateUni = rrUni
				oldUserIntent := updateUni.UniverseDetails.Clusters[i].UserIntent
				if oldUserIntent.GetYbSoftwareVersion() != newUserIntent.GetYbSoftwareVersion() {
					tflog.Info(ctx, "Software Upgrade is applied only via change in Primary "+
						"Cluster User Intent, ignoring")
				}
				if !usingSpecificGFlags && gflagsChanged(oldUserIntent, newUserIntent) {
					tflog.Info(ctx, "GFlags Upgrade is applied only via change in Primary "+
						"Cluster User Intent, ignoring")
				}
				if oldUserIntent.GetUseSystemd() != newUserIntent.GetUseSystemd() {
					tflog.Info(ctx, "System Upgrade is applied only via change in Primary "+
						"Cluster User Intent, ignoring")
				}
				if (oldUserIntent.GetEnableClientToNodeEncrypt() !=
					newUserIntent.GetEnableClientToNodeEncrypt()) ||
					oldUserIntent.GetEnableNodeToNodeEncrypt() != newUserIntent.GetEnableNodeToNodeEncrypt() {
					tflog.Info(ctx, "TLS Toggle is applied only via change in Primary Cluster"+
						" User Intent, ignoring")
				}

				// Num of nodes, Instance Type, Num of Volumes, Volume Size User Tags changes
				var editAllowed, editZoneAllowed bool
				editAllowed, updateUni.UniverseDetails.Clusters[i].UserIntent = editUniverseParameters(
					ctx,
					oldUserIntent,
					newUserIntent,
				)

				// Placement (cloud_list) changes for read replica.
				// See PRIMARY path comment above for why empty newPI is ignored.
				var userAZExplicit bool
				if d.HasChange(fmt.Sprintf("clusters.%d.cloud_list", i)) {
					newPI := newUni.Clusters[i].PlacementInfo
					if newPI != nil && len(newPI.CloudList) > 0 {
						var oldCloudList []client.PlacementCloud
						if updateUni.UniverseDetails.Clusters[i].PlacementInfo != nil {
							oldCloudList = updateUni.UniverseDetails.Clusters[i].PlacementInfo.CloudList
						}
						// Same fallback strategy as the PRIMARY path: use live
						// placement (oldCloudList) as the source of provider UUIDs
						// so accidental config changes and multi-cloud universes
						// are handled correctly.
						rrFallbackByRegion, rrFallbackByAZ, rrFallbackByAZAttrs := fetchProviderZoneFallback(
							ctx,
							c,
							cUUID,
							oldCloudList,
							newPI.CloudList,
						)
						resolveAZUUIDs(
							newPI,
							oldCloudList,
							rrFallbackByRegion,
							rrFallbackByAZ,
							rrFallbackByAZAttrs,
						)
						oldAZUUIDs := collectAZUUIDs(oldCloudList)
						newAZUUIDs := collectAZUUIDs(newPI.CloudList)
						clusterUUID := updateUni.UniverseDetails.Clusters[i].GetUuid()
						for j := range updateUni.UniverseDetails.NodeDetailsSet {
							n := &updateUni.UniverseDetails.NodeDetailsSet[j]
							if n.GetPlacementUuid() == clusterUUID &&
								oldAZUUIDs[n.GetAzUuid()] && !newAZUUIDs[n.GetAzUuid()] {
								n.SetState("ToBeRemoved")
							}
						}
						updateUni.UniverseDetails.Clusters[i].PlacementInfo = newPI
						userAZExplicit = true
						editZoneAllowed = true
					}
				}
				// When cloud_list is configured but unchanged, assert UserAZSelected=true AND
				// overwrite the live cluster PlacementInfo with the user-specified cloud_list.
				// See the identical block in the pre-flight path above for the full rationale:
				// sending the live PlacementInfo alone is not sufficient because a previous
				// bad FULL_MOVE may have left nodes in the wrong regions. Overwriting ensures
				// the UpdateReadOnlyCluster request contains the user's intended placement.
				if !userAZExplicit {
					if pi := newUni.Clusters[i].PlacementInfo; pi != nil &&
						len(pi.CloudList) > 0 {
						var oldCL []client.PlacementCloud
						if updateUni.UniverseDetails.Clusters[i].PlacementInfo != nil {
							oldCL = updateUni.UniverseDetails.Clusters[i].PlacementInfo.CloudList
						}
						fbr, fba, fbaa := fetchProviderZoneFallback(
							ctx, c, cUUID, oldCL, pi.CloudList)
						resolveAZUUIDs(pi, oldCL, fbr, fba, fbaa)
						updateUni.UniverseDetails.Clusters[i].PlacementInfo = pi
						userAZExplicit = true
					}
				}

				if editAllowed || editZoneAllowed {
					effectiveCommPorts := effectiveCommunicationPorts(
						d, updateUni.UniverseDetails.CommunicationPorts)

					// Retrieve the cached options from our pre-flight check! No API call needed.
					opts := clusterUpdateOpts[i]

					smartResize := false
					smartResizeOption := "Rolling"
					hasUpdate := false
					hasFullMove := false
					isOnlyFullMove := len(opts) == 1 && opts[0] == "FULL_MOVE"

					for _, o := range opts {
						if o == "SMART_RESIZE_NON_RESTART" || o == "SMART_RESIZE" {
							smartResize = true
						}
						if o == "UPDATE" {
							hasUpdate = true
						}
						if o == "FULL_MOVE" {
							hasFullMove = true
						}
					}

					// full_move.force = true: when YBA reports both smart resize and FULL
					// MOVE as available, route this edit through FULL MOVE instead of smart
					// resize. Setting smartResize = false and isOnlyFullMove = true diverts
					// the dispatcher below into UpdateReadOnlyCluster without touching the
					// rest of the routing logic. The plan-time consistency validator has
					// already enforced allow = true when force = true, so the pre-flight
					// gate above is not re-checked here.
					if d.Get("full_move.0.force").(bool) && hasFullMove && smartResize {
						smartResize = false
						isOnlyFullMove = true
						tflog.Info(ctx, fmt.Sprintf(
							"full_move.force = true: routing READ REPLICA cluster %d edit through "+
								"FULL MOVE instead of smart resize", i))
					}

					// 1. Execute Smart Resize if flagged
					if smartResize {
						resizeReq := client.ResizeNodeParams{
							UpgradeOption: smartResizeOption,
							Clusters:      updateUni.UniverseDetails.Clusters,
							NodeDetailsSet: buildNodeDetailsRespArrayToNodeDetailsArray(
								updateUni.UniverseDetails.NodeDetailsSet),
							SleepAfterMasterRestartMillis:  &sleepAfterMasterMs,
							SleepAfterTServerRestartMillis: &sleepAfterTServerMs,
						}
						if diags := utils.DispatchAndWait(
							ctx,
							"Resize Nodes (Read Replica)",
							cUUID,
							c,
							d.Timeout(schema.TimeoutUpdate),
							utils.ResourceEntity,
							"Universe",
							"Update - Resize Nodes (Read Replica)",
							func() (string, *http.Response, error) {
								r, resp, e := c.UniverseUpgradesManagementAPI.ResizeNode(
									ctx, cUUID, d.Id()).ResizeNodeParams(resizeReq).Execute()
								if e != nil {
									return "", resp, e
								}
								return r.GetTaskUUID(), resp, nil
							},
						); diags != nil {
							return diags
						}

						// Re-fetch after smart resize (same rationale as PRIMARY path):
						// stale NodeDetailsSet triggers a spurious full-move in the
						// subsequent UpdateReadOnlyCluster call.
						updateUni, response, err = c.UniverseManagementAPI.GetUniverse(
							ctx, cUUID, d.Id()).Execute()
						if err != nil {
							diagErr := diag.FromErr(utils.ErrorFromHTTPResponse(response, err,
								utils.ResourceEntity, "Universe",
								"Update - Fetch universe after smart resize (Read Replica)"))
							return diagErr
						}
						if hasUpdate {
							freshOld := updateUni.UniverseDetails.Clusters[i].UserIntent
							var stillNeeded bool
							stillNeeded, updateUni.UniverseDetails.Clusters[i].UserIntent =
								editUniverseParameters(ctx, freshOld, newUserIntent)
							if !stillNeeded {
								hasUpdate = false
							}
						}
						if editZoneAllowed {
							resolvedNewPI := newUni.Clusters[i].PlacementInfo
							if resolvedNewPI != nil && len(resolvedNewPI.CloudList) > 0 {
								var freshOldCloudList []client.PlacementCloud
								if updateUni.UniverseDetails.Clusters[i].PlacementInfo != nil {
									freshOldCloudList =
										updateUni.UniverseDetails.Clusters[i].PlacementInfo.CloudList
								}
								freshOldAZUUIDs := collectAZUUIDs(freshOldCloudList)
								resolvedAZUUIDs := collectAZUUIDs(resolvedNewPI.CloudList)
								clusterUUID := updateUni.UniverseDetails.Clusters[i].GetUuid()
								for j := range updateUni.UniverseDetails.NodeDetailsSet {
									n := &updateUni.UniverseDetails.NodeDetailsSet[j]
									if n.GetPlacementUuid() == clusterUUID &&
										freshOldAZUUIDs[n.GetAzUuid()] &&
										!resolvedAZUUIDs[n.GetAzUuid()] {
										n.SetState("ToBeRemoved")
									}
								}
								updateUni.UniverseDetails.Clusters[i].PlacementInfo = resolvedNewPI
							}
						}
					}

					// 2. Execute Update if flagged (or if minor config changes with empty opts)
					if isOnlyFullMove || hasUpdate || len(opts) == 0 {
						req := client.UniverseConfigureTaskParams{
							UniverseUUID: utils.GetStringPointer(d.Id()),
							CurrentClusterType: utils.GetStringPointer(
								"ASYNC",
							), // Read Replica cluster type
							Clusters: updateUni.UniverseDetails.Clusters,
							NodeDetailsSet: buildNodeDetailsRespArrayToNodeDetailsArray(
								updateUni.UniverseDetails.NodeDetailsSet,
							),
							CommunicationPorts:      effectiveCommPorts,
							UserAZSelected:          utils.GetBoolPointer(userAZExplicit),
							AllowInsecure:           updateUni.UniverseDetails.AllowInsecure,
							RootAndClientRootCASame: updateUni.UniverseDetails.RootAndClientRootCASame,
							RootCA:                  updateUni.UniverseDetails.RootCA,
							ClientRootCA:            updateUni.UniverseDetails.ClientRootCA,
							NodePrefix:              updateUni.UniverseDetails.NodePrefix,
							XclusterInfo:            updateUni.UniverseDetails.XclusterInfo,
						}

						if diags := utils.DispatchAndWait(
							ctx,
							"Update Read Replica Cluster",
							cUUID,
							c,
							d.Timeout(schema.TimeoutUpdate),
							utils.ResourceEntity,
							"Universe",
							"Update - Read Replica Cluster",
							func() (string, *http.Response, error) {
								r, resp, e := c.UniverseClusterMutationsAPI.UpdateReadOnlyCluster(
									ctx, cUUID, d.Id()).UniverseConfigureTaskParams(req).Execute()
								if e != nil {
									return "", resp, e
								}
								return r.GetTaskUUID(), resp, nil
							},
						); diags != nil {
							return diags
						}
						portsBundledInClusterEdit = true
					} else if !smartResize {
						// 3. Fallback abort: Only trigger if NO valid action was taken across both blocks
						return diag.Errorf(
							"Safety abort: YBA returned unexpected update options %v for the planned edit on the Read Replica Cluster. "+
								"Execution aborted.",
							opts,
						)
					}
				}
			}
		}
		// specific_gflags path: one UpgradeGFlags call after the loop with
		// per-cluster deltas. Mirrors the VMImageUpgrade pattern below.
		if usingSpecificGFlags {
			updateUni, response, err = c.UniverseManagementAPI.GetUniverse(
				ctx, cUUID, d.Id()).Execute()
			if err != nil {
				errMessage := utils.ErrorFromHTTPResponse(
					response, err, utils.ResourceEntity,
					"Universe", "Update - Fetch universe before GFlags")
				return diag.FromErr(errMessage)
			}
			newUni = buildUniverse(d)
			gflagChanges := map[int]client.UserIntent{}
			for j, cl := range restoredGFlags(updateUni) {
				if j >= len(newUni.Clusters) {
					continue
				}
				if gflagsChanged(cl.UserIntent, newUni.Clusters[j].UserIntent) {
					gflagChanges[j] = newUni.Clusters[j].UserIntent
				}
			}
			if len(gflagChanges) > 0 {
				if diagErr := performGFlagsUpgrade(
					ctx, c, cUUID, d, updateUni, gflagChanges,
					upgradeOption, sleepAfterMasterMs, sleepAfterTServerMs,
				); diagErr != nil {
					return diagErr
				}
				for j := range gflagChanges {
					gflagsSent[j] = true
				}
			}
		}

		// VM Image Upgrade AFTER cluster operations if scaling in or no scale change.
		// Avoids upgrading nodes that are about to be removed.
		// imageBundleUpgrades is nil if already executed before the loop (scale-out case).
		if len(imageBundleUpgrades) > 0 {
			updateUni, response, err = c.UniverseManagementAPI.GetUniverse(
				ctx, cUUID, d.Id()).Execute()
			if err != nil {
				errMessage := utils.ErrorFromHTTPResponse(
					response, err, utils.ResourceEntity,
					"Universe", "Update - Fetch universe")
				return diag.FromErr(errMessage)
			}
			if diagErr := performVMImageUpgrade(
				ctx, c, cUUID, d, updateUni, imageBundleUpgrades,
				sleepAfterMasterMs, sleepAfterTServerMs,
			); diagErr != nil {
				return diagErr
			}
		}

		if addedCluster >= 0 {
			if diagErr := addReadReplica(ctx, c, cUUID, d, addedCluster); diagErr != nil {
				return diagErr
			}
		}
	}

	// Apply port changes not already bundled into a cluster edit (gflag /
	// software / TLS-only edits route elsewhere and don't carry ports).
	if d.HasChange("communication_ports") && !portsBundledInClusterEdit {
		fetchedUni, response, err := c.UniverseManagementAPI.GetUniverse(ctx, cUUID, d.Id()).
			Execute()
		if err != nil {
			errMessage := utils.ErrorFromHTTPResponse(response, err, utils.ResourceEntity,
				"Universe", "Update - Fetch universe for port update")
			return diag.FromErr(errMessage)
		}
		newCommPorts := effectiveCommunicationPorts(
			d, fetchedUni.UniverseDetails.CommunicationPorts)

		// Communication port changes trigger shouldReplaceNode=true on the YBA side,
		// which marks all current nodes ToBeRemoved and does a FULL_MOVE. When the
		// user has cloud_list configured, enforce the user's desired placement by
		// overwriting the live cluster PlacementInfo entries and setting
		// UserAZSelected=true. This prevents the FULL_MOVE from spreading new nodes
		// to unintended regions (the same root-cause fix as the cluster-update paths).
		portClusters := fetchedUni.UniverseDetails.Clusters
		portUserAZSelected := false
		configClusters := buildClusters(d.Get("clusters").([]interface{}))
		for j := range portClusters {
			if j >= len(configClusters) {
				break
			}
			if configClusters[j].PlacementInfo == nil ||
				len(configClusters[j].PlacementInfo.CloudList) == 0 {
				continue
			}
			var oldCL []client.PlacementCloud
			if portClusters[j].PlacementInfo != nil {
				oldCL = portClusters[j].PlacementInfo.CloudList
			}
			pi := configClusters[j].PlacementInfo
			fbr, fba, fbaa := fetchProviderZoneFallback(
				ctx, c, cUUID, oldCL, pi.CloudList)
			resolveAZUUIDs(pi, oldCL, fbr, fba, fbaa)
			portClusters[j].PlacementInfo = pi
			portUserAZSelected = true
		}

		req := client.UniverseConfigureTaskParams{
			UniverseUUID: utils.GetStringPointer(d.Id()),
			Clusters:     portClusters,
			NodeDetailsSet: buildNodeDetailsRespArrayToNodeDetailsArray(
				fetchedUni.UniverseDetails.NodeDetailsSet),
			CommunicationPorts:      newCommPorts,
			UserAZSelected:          utils.GetBoolPointer(portUserAZSelected),
			AllowInsecure:           fetchedUni.UniverseDetails.AllowInsecure,
			RootAndClientRootCASame: fetchedUni.UniverseDetails.RootAndClientRootCASame,
			RootCA:                  fetchedUni.UniverseDetails.RootCA,
			ClientRootCA:            fetchedUni.UniverseDetails.ClientRootCA,
			NodePrefix:              fetchedUni.UniverseDetails.NodePrefix,
			XclusterInfo:            fetchedUni.UniverseDetails.XclusterInfo,
		}
		if diags := utils.DispatchAndWait(ctx, "Update Communication Ports", cUUID, c,
			d.Timeout(schema.TimeoutUpdate),
			utils.ResourceEntity, "Universe", "Update - Communication Ports",
			func() (string, *http.Response, error) {
				r, resp, err := c.UniverseClusterMutationsAPI.UpdatePrimaryCluster(
					ctx, cUUID, d.Id()).UniverseConfigureTaskParams(req).Execute()
				if err != nil {
					return "", resp, err
				}
				return r.GetTaskUUID(), resp, nil
			},
		); diags != nil {
			return diags
		}
	}

	// Certificate rotation runs last: TLS toggles and cluster edits above may
	// already have applied CA changes (making the rotation a no-op), and YBA
	// rejects rotations that race other universe mutations.
	if certDiags := performCertRotations(ctx, d, meta, upgradeOption,
		sleepAfterMasterMs, sleepAfterTServerMs); certDiags != nil {
		return certDiags
	}
	certsRotated = true

	// Encryption-at-rest changes take the universe lock like any other task
	// and never restart nodes, so they run after every restarting operation.
	if earDiags := performEncryptionAtRest(ctx, d, meta); earDiags != nil {
		return earDiags
	}
	earApplied = true

	return
}

func performVMImageUpgrade(
	ctx context.Context,
	c *client.APIClient,
	cUUID string,
	d *schema.ResourceData,
	updateUni *client.UniverseResp,
	imageBundleUpgrades []client.ImageBundleUpgradeInfo,
	sleepAfterMasterMs int32,
	sleepAfterTServerMs int32,
) diag.Diagnostics {
	for _, ibUpgrade := range imageBundleUpgrades {
		for k := range updateUni.UniverseDetails.Clusters {
			if updateUni.UniverseDetails.Clusters[k].GetUuid() ==
				ibUpgrade.ClusterUuid {
				ib := ibUpgrade.ImageBundleUuid
				updateUni.UniverseDetails.Clusters[k].UserIntent.ImageBundleUUID = &ib
			}
		}
	}
	req := client.VMImageUpgradeParams{
		Clusters:                       updateUni.UniverseDetails.Clusters,
		UpgradeOption:                  "Rolling",
		ImageBundles:                   imageBundleUpgrades,
		SleepAfterMasterRestartMillis:  &sleepAfterMasterMs,
		SleepAfterTServerRestartMillis: &sleepAfterTServerMs,
	}
	return utils.DispatchAndWait(ctx, "VM Image Upgrade", cUUID, c,
		d.Timeout(schema.TimeoutUpdate),
		utils.ResourceEntity, "Universe", "Update - VM Image",
		func() (string, *http.Response, error) {
			r, resp, err := c.UniverseUpgradesManagementAPI.UpgradeVMImage(
				ctx, cUUID, d.Id()).VmimageUpgradeParams(req).Execute()
			if err != nil {
				return "", resp, err
			}
			return r.GetTaskUUID(), resp, nil
		},
	)
}

// performGFlagsUpgrade dispatches a single UpgradeGFlags task. changedByIdx
// maps cluster index in updateUni to the new UserIntent to apply.
func performGFlagsUpgrade(
	ctx context.Context,
	c *client.APIClient,
	cUUID string,
	d *schema.ResourceData,
	updateUni *client.UniverseResp,
	changedByIdx map[int]client.UserIntent,
	upgradeOption string,
	sleepAfterMasterMs int32,
	sleepAfterTServerMs int32,
) diag.Diagnostics {
	if len(changedByIdx) == 0 {
		return nil
	}
	redacted := false
	for idx, newUI := range changedByIdx {
		redacted = redacted ||
			hasRedactedGFlags(updateUni.UniverseDetails.Clusters[idx].UserIntent)
		applyGFlagsOnto(
			&updateUni.UniverseDetails.Clusters[idx].UserIntent,
			newUI,
		)
	}
	// Universe-level flat maps come from the Primary cluster.
	var primaryUI client.UserIntent
	for _, cl := range updateUni.UniverseDetails.Clusters {
		if cl.GetClusterType() == "PRIMARY" {
			primaryUI = cl.UserIntent
			break
		}
	}
	req := client.GFlagsUpgradeParams{
		MasterGFlags:                   masterFromIntent(primaryUI),
		TserverGFlags:                  tserverFromIntent(primaryUI),
		Clusters:                       updateUni.UniverseDetails.Clusters,
		UpgradeOption:                  upgradeOption,
		SleepAfterMasterRestartMillis:  &sleepAfterMasterMs,
		SleepAfterTServerRestartMillis: &sleepAfterTServerMs,
	}
	return utils.DispatchAndWait(ctx, "GFlags Upgrade", cUUID, c,
		d.Timeout(schema.TimeoutUpdate),
		utils.ResourceEntity, "Universe", "Update - GFlags",
		dispatchGFlagsUpgrade(ctx, c, cUUID, d.Id(), req, redacted),
	)
}

// ybaNoGFlagChanges starts YBA's 400 message for a GFlags upgrade that changes
// nothing (GFlagsUpgradeParams.verifyParams). YBA merges the secrets it stores
// into the request before that check (UpgradeUniverseHandler.upgradeGFlags).
const ybaNoGFlagChanges = "No changes in gflags"

// dispatchGFlagsUpgrade is the DispatchAndWait call for a GFlags upgrade.
// redacted reports whether YBA returned a gflag of a cluster that req changes
// as REDACTED. Terraform cannot compare such a flag with the config, so it
// sends the configured value, and YBA's rejection of an upgrade that changes
// nothing means YBA already holds it: the dispatch then completes with no task.
func dispatchGFlagsUpgrade(
	ctx context.Context,
	c *client.APIClient,
	cUUID, uUUID string,
	req client.GFlagsUpgradeParams,
	redacted bool,
) func() (string, *http.Response, error) {
	return func() (string, *http.Response, error) {
		r, resp, err := c.UniverseUpgradesManagementAPI.UpgradeGFlags(
			ctx, cUUID, uUUID).GflagsUpgradeParams(req).Execute()
		if err != nil {
			if redacted && resp != nil && resp.StatusCode == http.StatusBadRequest &&
				strings.Contains(utils.OpenAPIErrorBody(err), ybaNoGFlagChanges) {
				tflog.Info(ctx, "GFlags Upgrade: YBA already holds the configured gflags")
				return "", resp, nil
			}
			return "", resp, err
		}
		return r.GetTaskUUID(), resp, nil
	}
}

// unrecoverableFailedTasks are the YBA task names where a failed task leaves the
// universe in a state that requires force-delete to clean up.
var unrecoverableFailedTasks = map[string]bool{
	"Create": true,
	"Delete": true,
	"Update": true,
}

// requiresForceDelete returns true when the universe is stuck after a failed create/destroy
// flow (primary or read replica). Signaled by: no update currently running, last update
// did not succeed, and the previous task can lead to deletion failure. In this state a normal
// delete will typically fail, so escalating to force-delete is safe, there's no
// data to preserve. This corresponds to the scenario where a user would have
// marked the resource tainted in Terraform state.
func requiresForceDelete(ctx context.Context,
	c *client.APIClient,
	cUUID string, details *client.UniverseDefinitionTaskParamsResp) bool {
	if details == nil {
		return false
	}
	if details.GetUpdateInProgress() || details.GetUpdateSucceeded() {
		return false
	}
	taskUUID := details.GetUpdatingTaskUUID()
	if taskUUID == "" {
		return false
	}
	task, taskResp, err := c.CustomerTasksAPI.TaskStatus(ctx, cUUID, taskUUID).Execute()
	if taskResp != nil {
		defer func() { _ = taskResp.Body.Close() }()
	}
	if err != nil {
		tflog.Warn(ctx, fmt.Sprintf(
			"could not fetch task %s: %v",
			taskUUID, err))
		return false
	}
	// 1. Check if Title contains "cluster" or "universe" (case-insensitive)
	title, _ := task["title"].(string)
	lowerTitle := strings.ToLower(title)
	titleMatches := strings.Contains(lowerTitle, "cluster") ||
		strings.Contains(lowerTitle, "universe")

	// 2. Check if Task Type is in the unrecoverable map
	taskType, _ := task["type"].(string)
	typeMatches := unrecoverableFailedTasks[taskType]

	// Must satisfy BOTH conditions
	return titleMatches && typeMatches
}

func resourceUniverseDelete(
	ctx context.Context,
	d *schema.ResourceData,
	meta interface{}) diag.Diagnostics {

	c := meta.(*api.APIClient).YugawareClient
	cUUID := meta.(*api.APIClient).CustomerID
	universeID := d.Id()

	forceDeleteConfig := d.Get("delete_options.0.force_delete").(bool)
	deleteBackups := d.Get("delete_options.0.delete_backups").(bool)
	deleteCerts := d.Get("delete_options.0.delete_certs").(bool)

	// runDelete dispatches DeleteUniverse with the given force value and waits for
	// the task to complete. Returned as a local helper so the escalation path can
	// call it a second time without duplicating the boilerplate.
	runDelete := func(force bool) diag.Diagnostics {
		return utils.DispatchAndWait(ctx, "Delete Universe", cUUID, c,
			d.Timeout(schema.TimeoutDelete),
			utils.ResourceEntity, "Universe", "Delete",
			func() (string, *http.Response, error) {
				r, resp, err := c.UniverseManagementAPI.DeleteUniverse(ctx, cUUID, universeID).
					IsForceDelete(force).
					IsDeleteBackups(deleteBackups).
					IsDeleteAssociatedCerts(deleteCerts).
					Execute()
				if err != nil {
					return "", resp, err
				}
				return r.GetTaskUUID(), resp, nil
			},
		)
	}

	// First attempt: honor the user's force_delete preference as-is. On a healthy
	// universe this succeeds and we return. On a transient failure (YBA briefly
	// unreachable, CSP throttling, etc.) this also returns an error, we surface
	// that to the user rather than masking it, unless the failure looks like the
	// specific failed fingerprint described below.
	diags := runDelete(forceDeleteConfig)
	if !diags.HasError() {
		d.SetId("")
		return diags
	}

	// First attempt failed. If the user already asked for force_delete, there's
	// nothing further to try, the escalation path would be a no-op.
	if forceDeleteConfig {
		return diags
	}

	// Check whether the universe is in a failed state. If yes, retry with
	// force=true: there is no data to preserve, and a normal delete will never
	// succeed against this fingerprint (primary or RR create left half-provisioned).
	// If the fingerprint does not match, return the original error, the user's
	// force_delete=false preference stands and the failure is treated as legitimate.
	uni, uniRespFetch, fetchErr := c.UniverseManagementAPI.GetUniverse(ctx, cUUID, universeID).
		Execute()
	if uniRespFetch != nil {
		defer func() { _ = uniRespFetch.Body.Close() }()
	}
	if fetchErr != nil {
		tflog.Warn(ctx, fmt.Sprintf(
			"Universe %s delete failed; could not fetch universe to check for "+
				"failed state (%v). Returning the original delete error "+
				"without escalating.", universeID, fetchErr))
		return diags
	}
	if uni == nil || !requiresForceDelete(ctx, c, cUUID, uni.UniverseDetails) {
		return diags
	}

	tflog.Warn(ctx, fmt.Sprintf(
		"Universe %s delete failed and the universe is in a failed state "+
			"(updateInProgress=false, updateSucceeded=false, updatingTaskUUID=%q); "+
			"retrying with force_delete=true to clean up half-provisioned resources.",
		universeID, uni.UniverseDetails.GetUpdatingTaskUUID()))

	diags = runDelete(true)
	if !diags.HasError() {
		d.SetId("")
	}
	return diags
}
