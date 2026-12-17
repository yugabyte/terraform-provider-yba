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

package storageconfig_test

import (
	"fmt"
	"os"
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/resource"

	"github.com/yugabyte/terraform-provider-yba/internal/acctest"
)

// TestAccGCSStorageConfig_Basic tests basic GCS storage config creation with credentials
func TestAccGCSStorageConfig_Basic(t *testing.T) {
	rName := acctest.RandomName("gcs")

	resource.Test(t, resource.TestCase{
		PreCheck:          func() { testAccPreCheckGCSCredentials(t) },
		ProviderFactories: acctest.ProviderFactories,
		CheckDestroy:      testAccCheckStorageConfigDestroy,
		Steps: []resource.TestStep{
			{
				Config: testAccGCSStorageConfigWithCredentials(rName),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckStorageConfigExists("yba_gcs_storage_config.test"),
					resource.TestCheckResourceAttr("yba_gcs_storage_config.test", "name", rName),
					resource.TestCheckResourceAttr(
						"yba_gcs_storage_config.test",
						"use_gcp_iam",
						"false",
					),
					resource.TestCheckResourceAttrSet("yba_gcs_storage_config.test", "config_uuid"),
				),
			},
		},
	})
}

// TestAccGCSStorageConfig_IAM tests GCS storage config with GCP IAM (workload identity)
func TestAccGCSStorageConfig_IAM(t *testing.T) {
	rName := acctest.RandomName("gcs-iam")

	resource.Test(t, resource.TestCase{
		// use_gcp_iam makes YBA reach GCS with the YBA host's own service account.
		PreCheck:          func() { testAccPreCheckGCS(t) },
		ProviderFactories: acctest.ProviderFactories,
		CheckDestroy:      testAccCheckStorageConfigDestroy,
		Steps: []resource.TestStep{
			{
				Config: testAccGCSStorageConfigWithIAM(rName),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckStorageConfigExists("yba_gcs_storage_config.test"),
					resource.TestCheckResourceAttr("yba_gcs_storage_config.test", "name", rName),
					resource.TestCheckResourceAttr(
						"yba_gcs_storage_config.test",
						"use_gcp_iam",
						"true",
					),
				),
			},
		},
	})
}

// TestAccGCSStorageConfig_Update tests updating a GCS storage config
func TestAccGCSStorageConfig_Update(t *testing.T) {
	rName := acctest.RandomName("gcs")
	rNameUpdated := acctest.RandomName("gcs-updated")

	resource.Test(t, resource.TestCase{
		PreCheck:          func() { testAccPreCheckGCS(t) },
		ProviderFactories: acctest.ProviderFactories,
		CheckDestroy:      testAccCheckStorageConfigDestroy,
		Steps: []resource.TestStep{
			{
				Config: testAccGCSStorageConfigWithIAM(rName),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckStorageConfigExists("yba_gcs_storage_config.test"),
					resource.TestCheckResourceAttr("yba_gcs_storage_config.test", "name", rName),
				),
			},
			{
				Config: testAccGCSStorageConfigWithIAM(rNameUpdated),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckStorageConfigExists("yba_gcs_storage_config.test"),
					resource.TestCheckResourceAttr(
						"yba_gcs_storage_config.test",
						"name",
						rNameUpdated,
					),
				),
			},
		},
	})
}

// testAccPreCheckGCS skips unless the GCP fixture YBA and its backup bucket are
// set. With use_gcp_iam, YBA reaches the bucket as its host's service account,
// so no key is needed.
func testAccPreCheckGCS(t *testing.T) {
	// GCS storage configs run against the GCP fixture YBA.
	acctest.TestAccPreCheckCloudYBA(t, "GCP")

	if os.Getenv("TF_VAR_GCS_BACKUP_LOCATION") == "" {
		t.Skip("TF_VAR_GCS_BACKUP_LOCATION not set; skipping GCS storage config acceptance tests")
	}
}

// testAccPreCheckGCSCredentials also skips unless a service account key is
// set, for tests of the key path. The acctest/gcp fixture has none.
func testAccPreCheckGCSCredentials(t *testing.T) {
	testAccPreCheckGCS(t)

	if os.Getenv("TF_VAR_GCP_CREDENTIALS") == "" {
		t.Skip("TF_VAR_GCP_CREDENTIALS not set; skipping GCS storage config tests of the key path")
	}
}

func testAccGCSStorageConfigWithCredentials(name string) string {
	return acctest.YBAProviderBlock("GCP") + fmt.Sprintf(`
variable "GCS_BACKUP_LOCATION" {
  type = string
}

variable "GCP_CREDENTIALS" {
  type      = string
  sensitive = true
}

resource "yba_gcs_storage_config" "test" {
  name            = "%s"
  backup_location = var.GCS_BACKUP_LOCATION
  credentials     = var.GCP_CREDENTIALS
}
`, name)
}

func testAccGCSStorageConfigWithIAM(name string) string {
	return acctest.YBAProviderBlock("GCP") + fmt.Sprintf(`
variable "GCS_BACKUP_LOCATION" {
  type = string
}

resource "yba_gcs_storage_config" "test" {
  name            = "%s"
  backup_location = var.GCS_BACKUP_LOCATION
  use_gcp_iam     = true
}
`, name)
}
