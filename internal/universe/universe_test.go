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
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/resource"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	client "github.com/yugabyte/platform-go-client"

	"github.com/yugabyte/terraform-provider-yba/internal/acctest"
	"github.com/yugabyte/terraform-provider-yba/internal/api"
	"github.com/yugabyte/terraform-provider-yba/internal/utils"
)

// The universe runs on a yba_ybdb_release that the test registers. Only this test
// may use tfManagedReleaseVersion: YBA allows one release per version.
//
// The third step covers an apply that ended between the DB upgrade task and its
// finalize (Ctrl-C, timeout, network error): the universe is in PreFinalize
// while state holds the new version and finalize = true. PreConfig runs that
// upgrade outside Terraform, to the fixture's own build (preview, like
// tfManagedReleaseVersion: YBA refuses an upgrade across the stable and preview
// tracks), and the apply must finalize it.
//
// The config declares an empty per_process block and a per_az entry with no
// flags, which never reach YBA. The plan after each apply checks that state
// keeps both. Import cannot recover the per_az entry, so the import step
// ignores per_az.
func TestAccLong_Universe_GCP_UpdatePrimaryNodes(t *testing.T) {
	var universe client.UniverseResp

	rName := acctest.RandomName("gcp-universe")
	resource.ParallelTest(t, resource.TestCase{
		PreCheck: func() {
			acctest.TestAccPreCheckGCPUniverse(t)
			acctest.TestAccPreCheckCloudYBA(t, "GCP")
			deleteLeftoverRelease(t, "GCP", tfManagedReleaseVersion)
		},
		ProviderFactories: acctest.ProviderFactories,
		CheckDestroy:      testAccCheckDestroyProviderAndUniverse("GCP"),
		Steps: []resource.TestStep{
			{
				Config: universeGcpConfigWithTFRelease(rName, 3, tfManagedReleaseExpr),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckUniverseExists("GCP", "yba_universe.gcp", &universe),
					testAccCheckNumNodes(&universe, 3),
					testAccCheckCreateTaskRanHooks("GCP", &universe),
				),
			},
			{
				Config: universeGcpConfigWithTFRelease(rName, 4, tfManagedReleaseExpr),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckUniverseExists("GCP", "yba_universe.gcp", &universe),
					testAccCheckNumNodes(&universe, 4),
				),
			},
			{
				PreConfig: func() { upgradeUniverseOutOfBand(t, "GCP", &universe) },
				Config: universeGcpConfigWithTFRelease(rName, 4,
					"data.yba_release_version.release_version.id"),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckUniverseExists("GCP", "yba_universe.gcp", &universe),
					resource.TestCheckResourceAttr("yba_universe.gcp",
						"db_version_upgrade_state", "Ready"),
					func(_ *terraform.State) error {
						if s := universe.UniverseDetails.GetSoftwareUpgradeState(); s != "Ready" {
							return fmt.Errorf("YBA db_version_upgrade_state is %q, want Ready", s)
						}
						return nil
					},
				),
			},
			{
				// Read on import has no raw config and no prior state, and must
				// still write the per_process block. db_version_upgrade_options
				// is config-only, YBA returns the passwords redacted, and the
				// per_az entry sets no flags, so it never reaches YBA.
				ResourceName:      "yba_universe.gcp",
				ImportState:       true,
				ImportStateVerify: true,
				ImportStateVerifyIgnore: []string{
					"db_version_upgrade_options",
					"clusters.0.user_intent.0.ysql_password",
					"clusters.0.user_intent.0.ycql_password",
					"clusters.0.user_intent.0.specific_gflags.0.per_az",
				},
				ImportStateCheck: func(s []*terraform.InstanceState) error {
					k := "clusters.0.user_intent.0.specific_gflags.0.per_process.#"
					if n := s[0].Attributes[k]; n != "1" {
						return fmt.Errorf("imported %s = %q, want 1", k, n)
					}
					return nil
				},
			},
		},
	})
}

// A communication_ports edit keeps the ports that the block does not set. The provider's
// runtime config gives the universe a non-default OTel collector port (8899) at create.
// The edit then changes only master_http_port (a FULL_MOVE); YBA resets every port that the
// request leaves out, so the OTel port stays 8899 only if the provider sends it.
func TestAccLong_Universe_GCP_PortEditKeepsUnmodeledPorts(t *testing.T) {
	var universe client.UniverseResp

	rName := acctest.RandomName("gcp-ports")
	resource.ParallelTest(t, resource.TestCase{
		PreCheck: func() {
			acctest.TestAccPreCheckGCPUniverse(t)
			acctest.TestAccPreCheckCloudYBA(t, "GCP")
		},
		ProviderFactories: acctest.ProviderFactories,
		CheckDestroy:      testAccCheckDestroyProviderAndUniverse("GCP"),
		Steps: []resource.TestStep{
			{
				Config: universeGcpPortsConfig(rName, ""),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckUniverseExists("GCP", "yba_universe.gcp", &universe),
					testAccCheckUniversePorts(&universe, 7000, 8899),
				),
			},
			{
				Config: universeGcpPortsConfig(rName, "master_http_port = 7011"),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckUniverseExists("GCP", "yba_universe.gcp", &universe),
					testAccCheckUniversePorts(&universe, 7011, 8899),
				),
			},
		},
	})
}

// universeGcpPortsConfig is the GCP universe with a provider-scoped OTel collector port and
// ports set in the communication_ports block.
func universeGcpPortsConfig(name, ports string) string {
	universe := universeConfigWithProviderWithNodesAndExtra("gcp", name, 3,
		"full_move {\n\t\tallow = true\n\t}")
	universe = strings.Replace(universe,
		"depends_on = [yba_hook.gcp_post_provision]",
		"depends_on = [yba_hook.gcp_post_provision, yba_runtime_config.otel_port]", 1)
	universe = strings.Replace(universe, "communication_ports {}",
		"communication_ports {\n\t\t"+ports+"\n\t}", 1)
	return acctest.YBAProviderBlock("GCP") + cloudProviderGCPConfig(name+"-provider") + `
	resource "yba_runtime_config" "otel_port" {
		scope = yba_cloud_provider.gcp.id
		key   = "yb.universe.otel_collector_metrics_port"
		value = "8899"
	}
` + universe
}

// testAccCheckUniversePorts checks the master HTTP port, the OTel collector port, and that
// the YB Controller HTTP and internal YSQL RPC ports keep YBA's defaults.
func testAccCheckUniversePorts(
	universe *client.UniverseResp, masterHTTP, otel int32,
) resource.TestCheckFunc {
	return func(_ *terraform.State) error {
		cp := universe.UniverseDetails.GetCommunicationPorts()
		got := []int32{
			cp.GetMasterHttpPort(), cp.GetOtelCollectorMetricsPort(),
			cp.GetYbControllerHttpPort(), cp.GetInternalYsqlServerRpcPort(),
		}
		want := []int32{masterHTTP, otel, 14000, 6433}
		for i := range want {
			if got[i] != want[i] {
				return fmt.Errorf("ports (master HTTP, OTel, YBC HTTP, internal YSQL RPC) = "+
					"%v, want %v", got, want)
			}
		}
		return nil
	}
}

// The universe sets LDAP secrets in its gflags, which YBA returns as REDACTED
// (RedactingService.filterSecretFields): the whole ycql_ldap_bind_passwd, and
// the ldapbindpasswd value in ysql_hba_conf_csv, quoted around a space and a
// comma. The plan after each apply checks that Read keeps the configured
// values.
func TestAccLong_Universe_AWS_UpdatePrimaryNodes(t *testing.T) {
	var universe client.UniverseResp

	rName := acctest.RandomName("aws-universe")
	resource.ParallelTest(t, resource.TestCase{
		PreCheck: func() {
			acctest.TestAccPreCheckAWS(t)
			acctest.TestAccPreCheckCloudYBA(t, "AWS")
		},
		ProviderFactories: acctest.ProviderFactories,
		CheckDestroy:      testAccCheckDestroyProviderAndUniverse("AWS"),
		Steps: []resource.TestStep{
			{
				Config: universeAwsConfigWithLDAPGFlags(rName, 3),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckUniverseExists("AWS", "yba_universe.aws", &universe),
					testAccCheckNumNodes(&universe, 3),
					testAccCheckCreateTaskRanHooks("AWS", &universe),
				),
			},
			{
				Config: universeAwsConfigWithLDAPGFlags(rName, 4),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckUniverseExists("AWS", "yba_universe.aws", &universe),
					testAccCheckNumNodes(&universe, 4),
				),
			},
		},
	})
}

func TestAccLong_Universe_Azure_UpdatePrimaryNodes(t *testing.T) {
	var universe client.UniverseResp

	rName := acctest.RandomName("azu-universe")
	resource.ParallelTest(t, resource.TestCase{
		PreCheck: func() {
			acctest.TestAccPreCheckAzure(t)
			acctest.TestAccPreCheckCloudYBA(t, "AZURE")
		},
		ProviderFactories: acctest.ProviderFactories,
		CheckDestroy:      testAccCheckDestroyProviderAndUniverse("AZURE"),
		Steps: append([]resource.TestStep{
			{
				Config: universeAzureConfigWithNodes(rName, 3),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckUniverseExists("AZURE", "yba_universe.azu", &universe),
					testAccCheckNumNodes(&universe, 3),
					testAccCheckCreateTaskRanHooks("AZURE", &universe),
				),
			},
			{
				Config: universeAzureConfigWithNodes(rName, 4),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckUniverseExists("AZURE", "yba_universe.azu", &universe),
					testAccCheckNumNodes(&universe, 4),
				),
			},
		}, readReplicaSteps(t, "AZURE", "yba_universe.azu", &universe,
			func(withReplica bool) string {
				return universeAzureConfigWithReadReplica(rName, 4, withReplica)
			})...),
	})
}

func testAccCheckDestroyProviderAndUniverse(cloud string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		apiClient, err := acctest.APIClientForCloud(cloud)
		if err != nil {
			return err
		}
		conn := apiClient.YugawareClient
		cUUID := apiClient.CustomerID

		for _, r := range s.RootModule().Resources {
			switch r.Type {
			case "yba_universe":
				_, _, err := conn.UniverseManagementAPI.GetUniverse(context.Background(), cUUID,
					r.Primary.ID).Execute()
				// A 404 means the universe is gone (destroyed) — that is the success
				// case. Only a successful GET means it still exists.
				if err == nil {
					return errors.New("Universe resource is not destroyed")
				}
			case "yba_hook":
				_, err := apiClient.VanillaClient.GetHook(context.Background(), cUUID,
					r.Primary.ID, apiClient.APIKey)
				if err == nil {
					return fmt.Errorf("hook %s is not destroyed", r.Primary.ID)
				}
				if !errors.Is(err, api.ErrHookMissing) {
					return fmt.Errorf("checking destroyed hook %s: %w", r.Primary.ID, err)
				}
			case "yba_ybdb_release":
				_, response, err := conn.NewReleaseManagementAPI.GetNewRelease(
					context.Background(), cUUID, r.Primary.ID).Execute()
				if err == nil {
					return fmt.Errorf("release %s is not destroyed", r.Primary.ID)
				}
				if !utils.IsReleaseNotFound(response, err) {
					return utils.ErrorFromHTTPResponse(response, err, utils.TestEntity,
						r.Primary.ID, "Destroy Check")
				}
			case "yba_cloud_provider", "yba_aws_provider", "yba_azure_provider":
				// Provider deletion is async; poll until it disappears rather than
				// sleeping a fixed interval (which can false-fail and leak the
				// provider if deletion runs long).
				deadline := time.Now().Add(5 * time.Minute)
				for {
					res, response, err := conn.CloudProvidersAPI.GetListOfProviders(
						context.Background(), cUUID).Execute()
					if err != nil {
						return utils.ErrorFromHTTPResponse(response, err, utils.TestEntity,
							"Universe", "Read - Cloud Provider")
					}
					found := false
					for _, p := range res {
						if *p.Uuid == r.Primary.ID {
							found = true
							break
						}
					}
					if !found {
						break
					}
					if time.Now().After(deadline) {
						return errors.New("Cloud provider is not destroyed")
					}
					time.Sleep(10 * time.Second)
				}
			}
		}

		return nil
	}
}

// testAccCheckCreateTaskRanHooks asserts from the task record on YBA that the
// universe's Create task ran its "Running Hooks" subtask group to Success: the
// provider-scoped PostNodeProvision hook in the config executed on the new
// nodes. A disabled flag or an unbound hook leaves the group out of the task
// entirely; a failing script fails the create itself.
func testAccCheckCreateTaskRanHooks(
	cloud string, universe *client.UniverseResp) resource.TestCheckFunc {
	return func(_ *terraform.State) error {
		apiClient, err := acctest.APIClientForCloud(cloud)
		if err != nil {
			return err
		}
		conn := apiClient.YugawareClient
		cUUID := apiClient.CustomerID
		tasks, response, err := conn.CustomerTasksAPI.
			TasksList(context.Background(), cUUID).
			UUUID(universe.GetUniverseUUID()).Execute()
		if err != nil {
			return utils.ErrorFromHTTPResponse(response, err, utils.TestEntity,
				"Universe", "Read - Tasks")
		}
		createTask := ""
		for i := range tasks {
			if tasks[i].GetType() == "Create" {
				createTask = tasks[i].GetId()
				break
			}
		}
		if createTask == "" {
			return fmt.Errorf("no Create task found for universe %s",
				universe.GetUniverseUUID())
		}
		status, response, err := conn.CustomerTasksAPI.
			TaskStatus(context.Background(), cUUID, createTask).Execute()
		if err != nil {
			return utils.ErrorFromHTTPResponse(response, err, utils.TestEntity,
				"Universe", "Read - Task Status")
		}
		details, _ := status["details"].(map[string]interface{})
		groups, _ := details["taskDetails"].([]interface{})
		seen := make([]string, 0, len(groups))
		for _, g := range groups {
			group, _ := g.(map[string]interface{})
			title, _ := group["title"].(string)
			state, _ := group["state"].(string)
			seen = append(seen, title+"="+state)
			if title != "Running Hooks" {
				continue
			}
			if state != "Success" {
				return fmt.Errorf("Create task %s ran hooks but the group is %q, want Success",
					createTask, state)
			}
			return nil
		}
		return fmt.Errorf("Create task %s has no \"Running Hooks\" subtask group, so the "+
			"PostNodeProvision hook did not run (groups: %v)", createTask, seen)
	}
}

func testAccCheckUniverseExists(
	cloud, name string, universe *client.UniverseResp) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		r, ok := s.RootModule().Resources[name]
		if !ok {
			return fmt.Errorf("resource not found: %s", name)
		}
		if r.Primary.ID == "" {
			return errors.New("no ID is set for universe resource")
		}

		apiClient, err := acctest.APIClientForCloud(cloud)
		if err != nil {
			return err
		}
		conn := apiClient.YugawareClient
		cUUID := apiClient.CustomerID
		res, response, err := conn.UniverseManagementAPI.GetUniverse(context.Background(), cUUID,
			r.Primary.ID).Execute()
		if err != nil {
			errMessage := utils.ErrorFromHTTPResponse(response, err, utils.TestEntity,
				"Universe", "Read - Universe")
			return errMessage
		}
		*universe = *res
		return nil
	}
}

func testAccCheckNumNodes(universe *client.UniverseResp, expected int32) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		found := universe.UniverseDetails.Clusters[0].UserIntent.GetNumNodes()
		if found != expected {
			return fmt.Errorf("expected %d nodes; found %d", expected, found)
		}
		return nil
	}
}

func universeGcpConfigWithNodes(name string, nodes int) string {
	return acctest.YBAProviderBlock("GCP") + cloudProviderGCPConfig(name+"-provider") +
		universeConfigWithProviderWithNodes("gcp", name, nodes)
}

func universeAwsConfigWithNodes(name string, nodes int) string {
	return acctest.YBAProviderBlock("AWS") + cloudProviderAWSConfig(name+"-provider") +
		universeConfigWithProviderWithNodes("aws", name, nodes)
}

// ldapProbeHBA is a ysql_hba_conf_csv value whose LDAP rule matches only a role
// that nothing connects as. YugabyteDB appends its own rules after it.
const ldapProbeHBA = `"host all tf_ldap_probe 0.0.0.0/0 ldap ldapserver=ldap.example.com ` +
	`ldapbasedn=""dc=example,dc=com"" ldapbindpasswd=""dummy pw,x"" ldapsearchattribute=uid"`

// universeAwsConfigWithLDAPGFlags is universeAwsConfigWithNodes with LDAP secrets
// in the TServer gflags.
func universeAwsConfigWithLDAPGFlags(name string, nodes int) string {
	return acctest.YBAProviderBlock("AWS") + cloudProviderAWSConfig(name+"-provider") +
		universeConfigWithSoftwareVersion("aws", name, nodes, "", fmt.Sprintf(`
				specific_gflags {
					per_process {
						tserver_gflags = {
							ycql_ldap_bind_passwd = "dummy-bind-pw"
							ysql_hba_conf_csv     = %q
						}
					}
				}`, ldapProbeHBA), "data.yba_release_version.release_version.id")
}

func universeAzureConfigWithNodes(name string, nodes int) string {
	return acctest.YBAProviderBlock("AZURE") + cloudProviderAzureConfig(name+"-provider") +
		universeConfigWithProviderWithNodes("azu", name, nodes)
}

// universeAzureConfigWithReadReplica is universeAzureConfigWithNodes with the
// read replica of readReplicaBlock when withReplica is true.
func universeAzureConfigWithReadReplica(name string, nodes int, withReplica bool) string {
	if !withReplica {
		return universeAzureConfigWithNodes(name, nodes)
	}
	return acctest.YBAProviderBlock("AZURE") + cloudProviderAzureConfig(name+"-provider") +
		universeConfigWithProviderWithNodesAndExtra("azu", name, nodes,
			readReplicaBlock("azu", name))
}

// An older preview build than the fixture's own, so tests that read
// yba_release_version without a filter still pick the fixture build.
const (
	tfManagedReleaseVersion = "2.25.2.0-b359"
	tfManagedReleaseURL     = "https://software.yugabyte.com/releases/2.25.2.0/" +
		"yugabyte-2.25.2.0-b359-linux-x86_64.tar.gz"
)

const tfManagedReleaseExpr = "yba_ybdb_release.gcp.version"

// universeGcpConfigWithTFRelease is universeGcpConfigWithNodes with the
// yba_ybdb_release registered and the universe on softwareVersion, with
// finalize = true, an empty per_process block, and a per_az entry with no flags.
// The nodes download package_url themselves.
//
// YSQL is off: the out-of-band upgrade goes from tfManagedReleaseVersion to the
// fixture's build, and from 2.33 on that crosses a PostgreSQL major version
// (15 to 19), which a rolling upgrade cannot do. YSQL would never come back on
// the first upgraded tserver.
func universeGcpConfigWithTFRelease(name string, nodes int, softwareVersion string) string {
	return acctest.YBAProviderBlock("GCP") + cloudProviderGCPConfig(name+"-provider") +
		fmt.Sprintf(`
	resource "yba_ybdb_release" "gcp" {
		version      = %q
		release_type = "PREVIEW"
		artifact {
			platform     = "LINUX"
			architecture = "x86_64"
			package_url  = %q
		}
	}
`, tfManagedReleaseVersion, tfManagedReleaseURL) +
		strings.Replace(universeConfigWithSoftwareVersion("gcp", name, nodes, `
  		db_version_upgrade_options {
  			finalize = true
  		}
`, `
				specific_gflags {
					per_process {
						master_gflags  = {}
						tserver_gflags = {}
					}
					per_az {
						az_uuid = yba_cloud_provider.gcp.regions[0].zones[0].uuid
					}
				}`, softwareVersion), "enable_ysql                   = true",
			"enable_ysql                   = false", 1)
}

// upgradeUniverseOutOfBand upgrades the universe to the fixture's own build
// outside Terraform and leaves it in PreFinalize, as an interrupted apply would.
func upgradeUniverseOutOfBand(t *testing.T, cloud string, universe *client.UniverseResp) {
	t.Helper()
	apiClient, err := acctest.APIClientForCloud(cloud)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c := apiClient.YugawareClient
	cUUID := apiClient.CustomerID
	target, err := apiClient.AppVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	uUUID := universe.GetUniverseUUID()
	clusters := universe.UniverseDetails.Clusters
	for i := range clusters {
		clusters[i].UserIntent.YbSoftwareVersion = utils.GetStringPointer(target)
	}
	req := client.SoftwareUpgradeParams{
		YbSoftwareVersion:              target,
		Clusters:                       clusters,
		UpgradeOption:                  "Rolling",
		UpgradeSystemCatalog:           true,
		SleepAfterMasterRestartMillis:  utils.GetInt32Pointer(30000),
		SleepAfterTServerRestartMillis: utils.GetInt32Pointer(30000),
	}
	if diags := utils.DispatchAndWait(ctx, "DB Version Upgrade", cUUID, c, time.Hour,
		utils.TestEntity, "Universe", "Upgrade out of band",
		func() (string, *http.Response, error) {
			r, resp, e := c.UniverseUpgradesManagementAPI.UpgradeDBVersion(
				ctx, cUUID, uUUID).SoftwareUpgradeParams(req).Execute()
			if e != nil {
				return "", resp, e
			}
			return r.GetTaskUUID(), resp, nil
		}); diags.HasError() {
		t.Fatalf("upgrade to %s: %v", target, diags)
	}
	u, _, err := c.UniverseManagementAPI.GetUniverse(ctx, cUUID, uUUID).Execute()
	if err != nil {
		t.Fatal(err)
	}
	if s := u.UniverseDetails.GetSoftwareUpgradeState(); s != "PreFinalize" {
		t.Fatalf("after upgrade to %s the universe is %q, want PreFinalize "+
			"(the upgrade needs no finalize, so the step proves nothing)", target, s)
	}
}

// deleteLeftoverRelease is a best-effort cleanup of what an aborted run left
// on version: the universes that use it, then the release, which would
// otherwise fail the next create. A run in progress on the same fixture loses
// its universe and release too.
func deleteLeftoverRelease(t *testing.T, cloud, version string) {
	t.Helper()
	apiClient, err := acctest.APIClientForCloud(cloud)
	if err != nil {
		t.Logf("leftover release cleanup skipped: %v", err)
		return
	}
	ctx := context.Background()
	c := apiClient.YugawareClient
	cUUID := apiClient.CustomerID
	releases, _, err := c.NewReleaseManagementAPI.ListNewReleases(ctx, cUUID).Execute()
	if err != nil {
		t.Logf("leftover release cleanup skipped: %v", err)
		return
	}
	for _, r := range releases {
		if r.Version != version {
			continue
		}
		for _, u := range r.Universes {
			t.Logf("deleting leftover universe %s (%s) on release %s", u.Name, u.Uuid, version)
			diags := utils.DispatchAndWait(ctx, "Delete Universe", cUUID, c, 30*time.Minute,
				utils.TestEntity, "Universe", "Delete",
				func() (string, *http.Response, error) {
					task, resp, err := c.UniverseManagementAPI.DeleteUniverse(ctx, cUUID, u.Uuid).
						IsForceDelete(true).Execute()
					if err != nil {
						return "", resp, err
					}
					return task.GetTaskUUID(), resp, nil
				})
			if diags.HasError() {
				t.Logf("delete leftover universe %s: %v", u.Uuid, diags)
			}
		}
		t.Logf("deleting leftover release %s (%s)", version, r.ReleaseUuid)
		if _, _, err := c.NewReleaseManagementAPI.DeleteNewRelease(
			ctx, cUUID, r.ReleaseUuid).Execute(); err != nil {
			t.Logf("delete leftover release %s: %v", r.ReleaseUuid, err)
		}
	}
}

// universeConfigWithProviderWithNodes declares the universe plus a
// provider-scoped PostNodeProvision hook it depends on. The hook rides along so
// every long test that provisions nodes also proves custom hooks execute on
// them, without a universe of its own: a no-op Bash script, run as the yugabyte
// user (no sudo), scoped to this test's provider so it never fires on another
// test's nodes. depends_on makes Terraform create the hook before provisioning
// starts; testAccCheckCreateTaskRanHooks verifies it ran. Custom hooks are
// enabled on each fixture YBA by yba_runtime_config.enable_custom_hooks in
// acctest/<cloud>/yba.tf, not by the tests.
func universeConfigWithProviderWithNodes(p string, name string, nodes int) string {
	return universeConfigWithProviderWithNodesAndExtra(p, name, nodes, "")
}

// universeConfigWithProviderWithNodesAndExtra is universeConfigWithProviderWithNodes
// with extra top-level universe HCL placed before communication_ports.
func universeConfigWithProviderWithNodesAndExtra(
	p string, name string, nodes int, extra string,
) string {
	return universeConfigWithSoftwareVersion(p, name, nodes, extra, "",
		"data.yba_release_version.release_version.id")
}

// universeConfigWithSoftwareVersion is universeConfigWithProviderWithNodesAndExtra
// with yb_software_version set to the HCL expression softwareVersion, and
// userIntentExtra placed inside user_intent.
func universeConfigWithSoftwareVersion(
	p string, name string, nodes int, extra string, userIntentExtra string,
	softwareVersion string,
) string {
	return fmt.Sprintf(`
	data "yba_provider_key" "%[1]s_key" {
  		provider_id = %[9]s.%[1]s.id
	}

	# deployment_type reads YBA's release list without refreshing it. A refresh
	# makes YBA re-copy its YB Controller packages, which fails any universe
	# that uploads one to a node at that moment, in parallel tests.
	data "yba_release_version" "release_version"{
		deployment_type = "x86_64"
		depends_on = [
			data.yba_provider_key.%[1]s_key
  		]
	}

	resource "yba_hook" "%[1]s_post_provision" {
		name           = "%[2]s-post-provision.sh"
		execution_lang = "Bash"
		hook_text      = "#!/bin/bash\necho yba-acctest-post-node-provision\n"
		trigger_type   = "PostNodeProvision"
		provider_uuid  = %[9]s.%[1]s.id
	}

	resource "yba_universe" "%[1]s" {
		depends_on = [yba_hook.%[1]s_post_provision]

  		clusters {
    		cluster_type = "PRIMARY"
    		user_intent {
      			universe_name      = "%[2]s"
      			provider           = %[9]s.%[1]s.id
      			region_list        = %[9]s.%[1]s.regions[*].uuid
      			num_nodes          = %[3]d
      			replication_factor = 3
      			instance_type      = "%[4]s"
      			device_info {
        			num_volumes  = 1
        			volume_size  = 375
        			storage_type = "%[5]s"
      			}
				assign_public_ip              = false
				use_time_sync                 = true
				enable_ysql                   = true
				enable_node_to_node_encrypt   = true
				enable_client_to_node_encrypt = true
				yb_software_version           = %[7]s
				access_key_code               = data.yba_provider_key.%[1]s_key.id
				instance_tags = {
					"yb_owner"  = "terraform_acctest"
					"yb_task"   = "dev"
					"yb_dept"   = "dev"
				}
				%[8]s
    		}
  		}
  		%[6]s
  		communication_ports {}
	}
`, p, name, nodes, getUniverseInstanceType(p), getUniverseStorageType(p), extra,
		softwareVersion, userIntentExtra, getUniverseProviderResource(p))
}

func getUniverseProviderResource(p string) string {
	if p == "azu" {
		return "yba_azure_provider"
	}
	return "yba_cloud_provider"
}

func getUniverseStorageType(p string) string {
	switch p {
	case "gcp":
		return "Persistent"
	case "aws":
		return "GP2"
	}
	return "Premium_LRS"
}

func getUniverseInstanceType(p string) string {
	// All clouds use a current-gen, 2-vCPU instance — YugabyteDB's documented
	// minimum is 2 cores / 2 GB RAM, and these tests only need a node to come up.
	switch p {
	case "gcp":
		return "n2-standard-2"
	case "aws":
		return "c6i.large"
	}
	return "Standard_D2s_v4"
}

func cloudProviderGCPConfig(name string) string {
	return fmt.Sprintf(`
	variable "GCP_VPC_NETWORK" {
		type        = string
		description = "GCP VPC network to run acceptance testing"
	}

	variable "GCP_REGION" {
		type        = string
		description = "GCP region to run acceptance testing"
	}

	variable "GCP_PROJECT_ID" {
		type        = string
		description = "GCP project ID"
	}

	variable "GCP_SUBNETWORK" {
		type        = string
		description = "GCP shared subnet for universe nodes"
	}

	variable "GCP_IMAGE" {
		type        = string
		description = "GCP image for universe nodes"
	}

	variable "GCP_SSH_USER" {
		type        = string
		description = "OS Login user YBA logs in to universe nodes as"
	}

	variable "GCP_INSTANCE_TEMPLATE" {
		type        = string
		description = "Instance template that turns OS Login on for universe nodes"
	}

	variable "GCP_NODE_SSH_KEY_B64" {
		type        = string
		sensitive   = true
		description = "Node SSH key already on the OS Login profile YBA logs in with"
	}

	resource "yba_cloud_provider" "gcp" {
  		code = "gcp"
  		name = "%s"
  		gcp_config_settings {
  			network              = var.GCP_VPC_NETWORK
  			use_host_vpc         = false
  			use_host_credentials = true
  			project_id           = var.GCP_PROJECT_ID
  		}
  		image_bundles {
  			name           = "x86"
  			use_as_default = true
  			details {
  				arch            = "x86_64"
  				global_yb_image = var.GCP_IMAGE
  				ssh_user        = var.GCP_SSH_USER
  				ssh_port        = 22
  			}
  		}
  		regions {
    		code              = var.GCP_REGION
    		name              = var.GCP_REGION
    		instance_template = var.GCP_INSTANCE_TEMPLATE
    		zones {
    			subnet = var.GCP_SUBNETWORK
    		}
  		}
  		ssh_port        = 22
  		air_gap_install = false

  		# The fixture's key, already on the OS Login profile: YBA's per-node import
  		# of a new key fails when the nodes of one universe import it at once.
  		key_pair_name           = "tf-acctest-ybdb-node"
  		ssh_private_key_content = base64decode(var.GCP_NODE_SSH_KEY_B64)

  		# YBA never returns the private key, so a refresh reads it back empty and
  		# would replace the provider under its universe.
  		lifecycle {
  			ignore_changes = [ssh_private_key_content]
  		}
	}
`, name)
}

func cloudProviderAWSConfig(name string) string {
	return fmt.Sprintf(`
	variable "AWS_SG_ID" {
		type        = string
		description = "AWS sg-id to run acceptance testing"
	}

	variable "AWS_VPC_ID" {
		type        = string
		description = "AWS VPC ID to run acceptance testing"
	}

	variable "AWS_ZONE_SUBNET_ID" {
		type        = string
		description = "AWS zonal subnet ID to run acceptance testing"
	}

	resource "yba_cloud_provider" "aws" {
		code = "aws"
		name = "%s"
		aws_config_settings {
			use_iam_instance_profile = true
		}
		regions {
			code              = "us-west-2"
			name              = "us-west-2"
		  	security_group_id = var.AWS_SG_ID
		  	vnet_name         = var.AWS_VPC_ID
		  	zones {
				code   = "us-west-2a"
				name   = "us-west-2a"
				subnet = var.AWS_ZONE_SUBNET_ID
		  	}
		}
		air_gap_install = false
	}
`, name)
}

// cloudProviderAzureConfig uses yba_azure_provider: yba_cloud_provider requires a
// client secret for Azure, and the fixture has only a managed identity.
func cloudProviderAzureConfig(name string) string {
	return fmt.Sprintf(`
	variable "AZURE_SUBNET_ID" {
		type        = string
		description = "Azure subnet ID to run acceptance testing"
	}

	variable "AZURE_VNET_ID" {
		type        = string
		description = "Azure vnet ID to run acceptance testing"
	}

	variable "AZURE_SUBSCRIPTION_ID" {
		type = string
	}

	variable "AZURE_TENANT_ID" {
		type = string
	}

	variable "AZURE_RG" {
		type = string
	}

	variable "AZURE_YBA_IDENTITY_CLIENT_ID" {
		type = string
	}

	resource "yba_azure_provider" "azu" {
		name                 = "%s"
		subscription_id      = var.AZURE_SUBSCRIPTION_ID
		tenant_id            = var.AZURE_TENANT_ID
		resource_group       = var.AZURE_RG
		client_id            = var.AZURE_YBA_IDENTITY_CLIENT_ID
		use_managed_identity = true
		regions {
			code = "westus2"
			vnet = var.AZURE_VNET_ID
			zones {
				code   = "westus2-1"
				subnet = var.AZURE_SUBNET_ID
			}
		}
		yba_managed_image_bundles {
			arch = "x86_64"
		}
		air_gap_install = false
	}
`, name)
}

// TestAccLong_Universe_AWS_VMImageUpgrade creates a universe and its read
// replica in one apply, upgrades the VM image of both clusters, and imports the
// universe.
//
// The primary has a cloud_list and the read replica has none, so the create
// request sends userAZSelected with an ASYNC cluster that has no placement. On
// create, YBA configures each cluster and makes the placement that a cluster
// lacks (UniverseClustersController.createAllClusters,
// PlacementInfoUtil.updateUniverseDefinition).
func TestAccLong_Universe_AWS_VMImageUpgrade(t *testing.T) {
	var universeBefore, universeAfter client.UniverseResp

	rName := acctest.RandomName("aws-universe")
	upgraded := universeAwsConfigWithImageBundle(rName,
		"${yba_aws_provider.aws.image_bundles[1].uuid}")
	resource.ParallelTest(t, resource.TestCase{
		PreCheck: func() {
			acctest.TestAccPreCheckAWS(t)
			acctest.TestAccPreCheckCloudYBA(t, "AWS")
		},
		ProviderFactories: acctest.ProviderFactories,
		CheckDestroy:      testAccCheckDestroyProviderAndUniverse("AWS"),
		Steps: append([]resource.TestStep{
			{
				Config: universeAwsConfigWithImageBundle(rName,
					"${yba_aws_provider.aws.image_bundles[0].uuid}"),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckUniverseExists("AWS", "yba_universe.aws", &universeBefore),
				),
			},
			{
				Config: upgraded,
				Check: resource.ComposeTestCheckFunc(
					testAccCheckUniverseExists("AWS", "yba_universe.aws", &universeAfter),
					testAccCheckImageBundleUpdated(&universeBefore, &universeAfter),
				),
			},
		}, acctest.ImportPlanSteps(t, "yba_universe.aws", upgraded,
			acctest.ImportPlanOptions{})...),
	})
}

func testAccCheckImageBundleUpdated(before *client.UniverseResp,
	after *client.UniverseResp) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		// Validate Primary Cluster (Index 0)
		oldBundleP := before.UniverseDetails.Clusters[0].UserIntent.GetImageBundleUUID()
		newBundleP := after.UniverseDetails.Clusters[0].UserIntent.GetImageBundleUUID()

		if oldBundleP == newBundleP {
			return fmt.Errorf("PRIMARY: expected image_bundle_uuid to change, but both are %s",
				oldBundleP)
		}

		// Validate Async Cluster (Index 1)
		if len(before.UniverseDetails.Clusters) < 2 || len(after.UniverseDetails.Clusters) < 2 {
			return errors.New(
				"universe must have at least 2 clusters (Primary and Async) for this test",
			)
		}

		oldBundleA := before.UniverseDetails.Clusters[1].UserIntent.GetImageBundleUUID()
		newBundleA := after.UniverseDetails.Clusters[1].UserIntent.GetImageBundleUUID()

		if oldBundleA == newBundleA {
			return fmt.Errorf("ASYNC: expected image_bundle_uuid to change, but both are %s",
				oldBundleA)
		}

		if newBundleP == "" || newBundleA == "" {
			return errors.New("image_bundle_uuid is empty after VM Image upgrade")
		}

		return nil
	}
}

func universeAwsConfigWithImageBundle(name string, imageBundleUUID string) string {
	return acctest.YBAProviderBlock("AWS") +
		cloudProviderAWSConfigForVMImageUpgrade(name+"-provider") +
		universeConfigWithProviderWithImageBundle("aws", name, imageBundleUUID)
}

func cloudProviderAWSConfigForVMImageUpgrade(name string) string {
	return fmt.Sprintf(`
	variable "AWS_SG_ID" {
		type        = string
		description = "AWS sg-id to run acceptance testing"
	}

	variable "AWS_VPC_ID" {
		type        = string
		description = "AWS VPC ID to run acceptance testing"
	}

	variable "AWS_ZONE_SUBNET_ID" {
		type        = string
		description = "AWS zonal subnet ID to run acceptance testing"
	}

	variable "AWS_AMI_ID_OLD" {
		type        = string
		description = "AMI ID for the first image bundle"
	}

	variable "AWS_AMI_ID_NEW" {
		type        = string
		description = "AMI ID for the second image bundle"
	}

	resource "yba_aws_provider" "aws" {
		name                     = "%s"
		use_iam_instance_profile = true
		regions {
			code              = "us-west-2"
			security_group_id = var.AWS_SG_ID
			vpc_id            = var.AWS_VPC_ID
			zones {
				code   = "us-west-2a"
				subnet = var.AWS_ZONE_SUBNET_ID
			}
		}
		image_bundles {
			name           = "test-bundle-old"
			use_as_default = true
			details {
				arch     = "x86_64"
				ssh_user = "ec2-user"
				ssh_port = 22
				region_overrides = {
					"us-west-2" = var.AWS_AMI_ID_OLD
				}
			}
		}
		image_bundles {
			name           = "test-bundle-new"
			use_as_default = false
			details {
				arch     = "x86_64"
				ssh_user = "ec2-user"
				ssh_port = 22
				region_overrides = {
					"us-west-2" = var.AWS_AMI_ID_NEW
				}
			}
		}
	}
`, name)
}

func universeConfigWithProviderWithImageBundle(p string, name string,
	imageBundleUUID string) string {
	return fmt.Sprintf(`
    data "yba_release_version" "release_version"{
        depends_on = [
            yba_aws_provider.%s
        ]
    }

    resource "yba_universe" "%s" {
        clusters {
            cluster_type = "PRIMARY"
            cloud_list {
                provider = yba_aws_provider.%s.id
                region_list {
                    code = "us-west-2"
                    az_list {
                        code               = "us-west-2a"
                        num_nodes          = 1
                        replication_factor = 1
                    }
                }
            }
            user_intent {
                universe_name      = "%s"
                provider           = yba_aws_provider.%s.id
                region_list        = yba_aws_provider.%s.regions[*].uuid
                num_nodes          = 1
                replication_factor = 1
                instance_type      = "%s"
                image_bundle_uuid  = "%s"
                device_info {
                    num_volumes  = 1
                    volume_size  = 375
                    storage_type = "%s"
                }
                assign_public_ip              = false
                use_time_sync                 = true
                enable_ysql                   = true
                enable_node_to_node_encrypt   = true
                enable_client_to_node_encrypt = true
                yb_software_version           = data.yba_release_version.release_version.id
                access_key_code               = yba_aws_provider.%s.access_key_code
                instance_tags = {
                    "yb_owner"  = "terraform_acctest"
                    "yb_task"   = "dev"
                    "yb_dept"   = "dev"
                }
            }
        }
        # Added ASYNC Cluster Block
        clusters {
            cluster_type = "ASYNC"
            user_intent {
                universe_name      = "%s"
                provider           = yba_aws_provider.%s.id
                region_list        = yba_aws_provider.%s.regions[*].uuid
                num_nodes          = 1
                replication_factor = 1
                instance_type      = "%s"
                image_bundle_uuid  = "%s"
                device_info {
                    num_volumes  = 1
                    volume_size  = 375
                    storage_type = "%s"
                }
                assign_public_ip              = false
                enable_ysql                   = true
                yb_software_version           = data.yba_release_version.release_version.id
                access_key_code               = yba_aws_provider.%s.access_key_code
            }
        }
        communication_ports {}
    }
`,
		// PRIMARY cluster
		p, p, p, name, p, p, getUniverseInstanceType(p), imageBundleUUID,
		getUniverseStorageType(p), p,
		// ASYNC cluster
		name, p, p, getUniverseInstanceType(p), imageBundleUUID,
		getUniverseStorageType(p), p)
}
