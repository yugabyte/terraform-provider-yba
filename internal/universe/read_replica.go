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
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	client "github.com/yugabyte/platform-go-client"

	"github.com/yugabyte/terraform-provider-yba/internal/utils"
)

// addReadReplica creates the read replica that the config adds to an existing
// universe, as the clusters block at index idx. YBA's configure step on this
// route picks the zones when the block has no cloud_list.
func addReadReplica(
	ctx context.Context,
	c *client.APIClient,
	cUUID string,
	d *schema.ResourceData,
	idx int,
) diag.Diagnostics {
	if err := resolveProviderTypes(ctx, c, cUUID, d); err != nil {
		return diag.FromErr(err)
	}
	if err := resolveCloudListUUIDs(ctx, c, cUUID, d); err != nil {
		return diag.FromErr(err)
	}
	live, response, err := c.UniverseManagementAPI.GetUniverse(ctx, cUUID, d.Id()).Execute()
	if err != nil {
		return diag.FromErr(utils.ErrorFromHTTPResponse(response, err, utils.ResourceEntity,
			"Universe", "Update - Fetch universe before Read Replica creation"))
	}
	req := readReplicaCreateParams(live.GetUniverseDetails(), buildUniverse(d).Clusters[idx])
	return utils.DispatchAndWait(ctx, "Create Read Replica Cluster", cUUID, c,
		d.Timeout(schema.TimeoutUpdate),
		utils.ResourceEntity, "Universe", "Update - Create Read Replica cluster",
		func() (string, *http.Response, error) {
			r, resp, e := c.UniverseClusterMutationsAPI.CreateReadOnlyCluster(
				ctx, cUUID, d.Id()).UniverseConfigureTaskParams(req).Execute()
			if e != nil {
				return "", resp, e
			}
			return r.GetTaskUUID(), resp, nil
		})
}

// readReplicaCreateParams is the request that adds rr to the universe that
// live describes. The new nodes join the universe as it is: its nodes, ports
// and certificates come from live. A cloud_list in the config is the exact
// placement (userAZSelected), as on create.
func readReplicaCreateParams(
	live client.UniverseDefinitionTaskParamsResp,
	rr client.Cluster,
) client.UniverseDefinitionTaskParams {
	return client.UniverseDefinitionTaskParams{
		UniverseUUID:   live.UniverseUUID,
		Clusters:       []client.Cluster{rr},
		NodeDetailsSet: buildNodeDetailsRespArrayToNodeDetailsArray(live.NodeDetailsSet),
		UserAZSelected: utils.GetBoolPointer(hasExplicitCloudList(
			[]client.Cluster{rr})),
		CommunicationPorts:      live.CommunicationPorts,
		AllowInsecure:           live.AllowInsecure,
		RootAndClientRootCASame: live.RootAndClientRootCASame,
		RootCA:                  live.RootCA,
		ClientRootCA:            live.ClientRootCA,
		NodePrefix:              live.NodePrefix,
		XclusterInfo:            live.XclusterInfo,
	}
}

// validateReadReplicaOrder rejects a read replica added before the PRIMARY
// block of an existing universe. Update pairs each cluster block with YBA's
// cluster at the same index, and YBA lists the primary first.
func validateReadReplicaOrder(_ context.Context, old, new, _ interface{}) error {
	oldList, _ := old.([]interface{})
	newList, _ := new.([]interface{})
	if len(oldList) == 0 || len(newList) <= len(oldList) {
		return nil
	}
	if first, _ := newList[0].(map[string]interface{}); first["cluster_type"] != "PRIMARY" {
		return fmt.Errorf("a read replica added to an existing universe must follow the "+
			"PRIMARY clusters block (clusters.0.cluster_type=%v)", first["cluster_type"])
	}
	return nil
}

// validateAwsArnUnchanged rejects a change of aws_arn_string on a cluster that
// exists. YBA replaces every node of a cluster whose aws_arn_string changes
// (UniverseCRUDHandler.isAwsArnChanged, then shouldReplaceNode), although EC2
// can change the instance profile in place. Keep the change out until YBA does
// that (PLAT-24238). A read replica added in this apply has no old cluster, so
// it can set its own aws_arn_string.
func validateAwsArnUnchanged(_ context.Context, old, new, _ interface{}) error {
	oldList, _ := old.([]interface{})
	newList, _ := new.([]interface{})
	for i, raw := range oldList {
		if i >= len(newList) {
			break
		}
		oldCl, _ := raw.(map[string]interface{})
		newCl, _ := newList[i].(map[string]interface{})
		oldArn, _ := userIntentMap(oldCl)["aws_arn_string"].(string)
		newArn, _ := userIntentMap(newCl)["aws_arn_string"].(string)
		if oldArn != newArn {
			return fmt.Errorf("aws_arn_string of the %v cluster cannot be changed after "+
				"universe creation: YBA replaces every node of the cluster for this change",
				oldCl["cluster_type"])
		}
	}
	return nil
}

// readReplicaMatchFields are the user_intent fields that YBA requires to be
// equal on the read replica and the primary (UniverseCRUDHandler
// validateConsistency, and the software version check of
// createReadReplicaCluster).
var readReplicaMatchFields = []string{
	"assign_public_ip",
	"enable_client_to_node_encrypt",
	"enable_node_to_node_encrypt",
	"enable_ycql",
	"enable_ycql_auth",
	"enable_yedis",
	"enable_ysql",
	"enable_ysql_auth",
	"yb_software_version",
}

// validateReadReplicaMatchesPrimary rejects at plan time a read replica that
// YBA would refuse to create, and names the field. It checks only a plan that
// creates the replica, so a universe that already has one plans as before.
func validateReadReplicaMatchesPrimary(
	_ context.Context, d *schema.ResourceDiff, _ interface{},
) error {
	old, planned := d.GetChange("clusters")
	clusters, _ := planned.([]interface{})
	if prior, _ := old.([]interface{}); d.Id() != "" && len(clusters) <= len(prior) {
		return nil
	}
	return readReplicaMismatch(clusters, d.NewValueKnown)
}

// readReplicaMismatch compares the fields of readReplicaMatchFields on the
// PRIMARY and ASYNC clusters. It skips a field that known reports as unknown
// on either cluster: its value comes at apply time.
func readReplicaMismatch(clusters []interface{}, known func(key string) bool) error {
	primary, async := -1, -1
	var pIntent, aIntent map[string]interface{}
	for i, raw := range clusters {
		cl, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		switch cl["cluster_type"] {
		case "PRIMARY":
			primary, pIntent = i, userIntentMap(cl)
		case "ASYNC":
			async, aIntent = i, userIntentMap(cl)
		}
	}
	if pIntent == nil || aIntent == nil {
		return nil
	}
	for _, f := range readReplicaMatchFields {
		pKey := fmt.Sprintf("clusters.%d.user_intent.0.%s", primary, f)
		aKey := fmt.Sprintf("clusters.%d.user_intent.0.%s", async, f)
		if !known(pKey) || !known(aKey) {
			continue
		}
		if pIntent[f] != aIntent[f] {
			return fmt.Errorf("the read replica (ASYNC) cluster must have the same "+
				"user_intent.%s as the PRIMARY cluster: got %v, the PRIMARY has %v",
				f, aIntent[f], pIntent[f])
		}
	}
	return nil
}
