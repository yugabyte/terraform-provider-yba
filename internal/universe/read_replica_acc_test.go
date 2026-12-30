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

package universe_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/resource"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	client "github.com/yugabyte/platform-go-client"

	"github.com/yugabyte/terraform-provider-yba/internal/acctest"
	"github.com/yugabyte/terraform-provider-yba/internal/utils"
)

// readReplicaSteps add, delete and add again a read replica of the universe
// that config(false) created, and then import it. config(true) declares the
// replica that addReadReplicaOutOfBand adds.
//
// PreConfig adds the replica outside Terraform, as the YBA UI does. The plan
// of the config without the replica shows its delete, and the plan of the
// config with it is empty. The apply of the config without the replica
// deletes it, and the apply of the config with it adds it again through
// Terraform.
func readReplicaSteps(
	t *testing.T, cloud, res string, universe *client.UniverseResp,
	config func(withReplica bool) string,
) []resource.TestStep {
	t.Helper()
	steps := []resource.TestStep{
		{
			PreConfig:          func() { addReadReplicaOutOfBand(t, cloud, universe) },
			Config:             config(false),
			PlanOnly:           true,
			ExpectNonEmptyPlan: true,
		},
		{
			Config:   config(true),
			PlanOnly: true,
		},
		{
			Config: config(false),
			Check: resource.ComposeTestCheckFunc(
				testAccCheckUniverseExists(cloud, res, universe),
				testAccCheckNumClusters(universe, 1),
			),
		},
		{
			Config: config(true),
			Check: resource.ComposeTestCheckFunc(
				testAccCheckUniverseExists(cloud, res, universe),
				testAccCheckNumClusters(universe, 2),
			),
		},
	}
	return append(steps, acctest.ImportPlanSteps(t, res, config(true),
		acctest.ImportPlanOptions{})...)
}

// TestAccLong_Universe_AWS_CreateWithReadReplica creates a universe and its
// read replica in one apply, then imports it.
//
// The primary has a cloud_list and the read replica has none, so the request
// sends userAZSelected with an ASYNC cluster that has no placement. On create,
// YBA configures each cluster and makes the placement that a cluster lacks
// (UniverseClustersController.createAllClusters,
// PlacementInfoUtil.updateUniverseDefinition).
func TestAccLong_Universe_AWS_CreateWithReadReplica(t *testing.T) {
	var universe client.UniverseResp

	rName := acctest.RandomName("aws-rr-universe")
	config := universeAwsConfigCreateWithReadReplica(rName)
	resource.ParallelTest(t, resource.TestCase{
		PreCheck: func() {
			acctest.TestAccPreCheckAWS(t)
			acctest.TestAccPreCheckCloudYBA(t, "AWS")
		},
		ProviderFactories: acctest.ProviderFactories,
		CheckDestroy:      testAccCheckDestroyProviderAndUniverse("AWS"),
		Steps: append([]resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeTestCheckFunc(
					testAccCheckUniverseExists("AWS", "yba_universe.aws", &universe),
					testAccCheckNumClusters(&universe, 2),
				),
			},
		}, acctest.ImportPlanSteps(t, "yba_universe.aws", config,
			acctest.ImportPlanOptions{})...),
	})
}

// universeAwsConfigCreateWithReadReplica is universeAwsConfigWithNodes with a
// cloud_list on the primary and the read replica of readReplicaBlock.
func universeAwsConfigCreateWithReadReplica(name string) string {
	const primaryCloudList = `cluster_type = "PRIMARY"
			cloud_list {
				provider = yba_cloud_provider.aws.id
				region_list {
					code = "us-west-2"
					az_list {
						code               = "us-west-2a"
						num_nodes          = 3
						replication_factor = 3
					}
				}
			}`
	return acctest.YBAProviderBlock("AWS") + cloudProviderAWSConfig(name+"-provider") +
		strings.Replace(
			universeConfigWithProviderWithNodesAndExtra("aws", name, 3,
				readReplicaBlock("aws", name)),
			`cluster_type = "PRIMARY"`, primaryCloudList, 1)
}

func testAccCheckNumClusters(universe *client.UniverseResp, want int) resource.TestCheckFunc {
	return func(_ *terraform.State) error {
		if n := len(universe.UniverseDetails.Clusters); n != want {
			return fmt.Errorf("universe has %d clusters, want %d", n, want)
		}
		return nil
	}
}

// readReplicaBlock is an ASYNC clusters block for the universe of
// universeConfigWithSoftwareVersion on provider p. It matches the primary,
// as addReadReplicaOutOfBand does, with one node in one zone.
func readReplicaBlock(p, name string) string {
	return fmt.Sprintf(`
		clusters {
			cluster_type = "ASYNC"
			user_intent {
				universe_name      = "%[2]s"
				provider           = %[5]s.%[1]s.id
				region_list        = %[5]s.%[1]s.regions[*].uuid
				num_nodes          = 1
				replication_factor = 1
				instance_type      = "%[3]s"
				device_info {
					num_volumes  = 1
					volume_size  = 375
					storage_type = "%[4]s"
				}
				assign_public_ip              = false
				use_time_sync                 = true
				enable_ysql                   = true
				enable_node_to_node_encrypt   = true
				enable_client_to_node_encrypt = true
				yb_software_version           = data.yba_release_version.release_version.id
				access_key_code               = data.yba_provider_key.%[1]s_key.id
				instance_tags = {
					"yb_owner"  = "terraform_acctest"
					"yb_task"   = "dev"
					"yb_dept"   = "dev"
				}
			}
		}`, p, name, getUniverseInstanceType(p), getUniverseStorageType(p),
		getUniverseProviderResource(p))
}

// addReadReplicaOutOfBand adds a one-node read replica to universe through the
// v1 API, as the YBA UI does: the replica clones the primary's user intent and
// is placed in the primary's first zone.
func addReadReplicaOutOfBand(t *testing.T, cloud string, universe *client.UniverseResp) {
	t.Helper()
	apiClient, err := acctest.APIClientForCloud(cloud)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c := apiClient.YugawareClient
	cUUID := apiClient.CustomerID
	uUUID := universe.GetUniverseUUID()
	details := universe.GetUniverseDetails()
	primary := details.Clusters[0]

	intent := primary.UserIntent
	intent.NumNodes = utils.GetInt32Pointer(1)
	intent.ReplicationFactor = utils.GetInt32Pointer(1)
	intent.DedicatedNodes = utils.GetBoolPointer(false)
	intent.SpecificGFlags = &client.SpecificGFlags{
		InheritFromPrimary: utils.GetBoolPointer(true),
	}

	pc := primary.PlacementInfo.CloudList[0]
	region := pc.RegionList[0]
	az := region.AzList[0]
	az.NumNodesInAZ = utils.GetInt32Pointer(1)
	az.ReplicationFactor = utils.GetInt32Pointer(1)
	az.IsAffinitized = utils.GetBoolPointer(false)
	az.LeaderPreference = nil
	region.AzList = []client.PlacementAZ{az}
	pc.RegionList = []client.PlacementRegion{region}

	// YBA's configure step needs the existing nodes. The GET returns them as
	// NodeDetailsResp, and the create request takes NodeDetails.
	var nodes []client.NodeDetails
	raw, err := json.Marshal(details.NodeDetailsSet)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &nodes); err != nil {
		t.Fatal(err)
	}

	req := client.UniverseDefinitionTaskParams{
		UniverseUUID: utils.GetStringPointer(uUUID),
		Clusters: []client.Cluster{{
			ClusterType:   "ASYNC",
			UserIntent:    intent,
			PlacementInfo: &client.PlacementInfo{CloudList: []client.PlacementCloud{pc}},
		}},
		NodeDetailsSet:          nodes,
		CommunicationPorts:      details.CommunicationPorts,
		RootCA:                  details.RootCA,
		ClientRootCA:            details.ClientRootCA,
		RootAndClientRootCASame: details.RootAndClientRootCASame,
	}
	if diags := utils.DispatchAndWait(ctx, "Create Read Replica", cUUID, c, time.Hour,
		utils.TestEntity, "Universe", "Add read replica out of band",
		func() (string, *http.Response, error) {
			r, resp, e := c.UniverseClusterMutationsAPI.CreateReadOnlyCluster(
				ctx, cUUID, uUUID).UniverseConfigureTaskParams(req).Execute()
			if e != nil {
				return "", resp, e
			}
			return r.GetTaskUUID(), resp, nil
		}); diags.HasError() {
		t.Fatalf("add read replica: %v", diags)
	}
}
