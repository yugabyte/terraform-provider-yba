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
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
)

// unknownValue is how a raw test config marks a value known only at apply.
const unknownValue = "74D93920-ED26-11E3-AC10-0800200C9A66"

// readReplicaTestResource has the clusters fields that
// validateReadReplicaMatchesPrimary reads.
func readReplicaTestResource() *schema.Resource {
	intent := map[string]*schema.Schema{
		"yb_software_version": {Type: schema.TypeString, Optional: true},
	}
	for _, f := range readReplicaMatchFields {
		if f != "yb_software_version" {
			intent[f] = &schema.Schema{Type: schema.TypeBool, Optional: true}
		}
	}
	return &schema.Resource{
		Schema: map[string]*schema.Schema{
			"clusters": {
				Type:     schema.TypeList,
				Required: true,
				Elem: &schema.Resource{Schema: map[string]*schema.Schema{
					"cluster_type": {Type: schema.TypeString, Required: true},
					"user_intent": {
						Type:     schema.TypeList,
						Required: true,
						MaxItems: 1,
						Elem:     &schema.Resource{Schema: intent},
					},
				}},
			},
		},
		CustomizeDiff: validateReadReplicaMatchesPrimary,
	}
}

// A read replica that differs from the primary on a field YBA requires to be
// equal fails the plan that creates it, at universe create or when it is
// added. A universe that already has a replica plans as before, and a value
// known only at apply is not compared.
func TestValidateReadReplicaMatchesPrimary(t *testing.T) {
	cluster := func(clusterType, version string, ysql bool) map[string]interface{} {
		return map[string]interface{}{
			"cluster_type": clusterType,
			"user_intent": []interface{}{map[string]interface{}{
				"yb_software_version": version,
				"enable_ysql":         ysql,
			}},
		}
	}
	primaryOnly := map[string]string{
		"id":                                   "u-1",
		"clusters.#":                           "1",
		"clusters.0.cluster_type":              "PRIMARY",
		"clusters.0.user_intent.#":             "1",
		"clusters.0.user_intent.0.enable_ysql": "true",
		"clusters.0.user_intent.0.yb_software_version": "2026.1.2.0-b1",
	}
	withReplica := map[string]string{
		"clusters.1.cluster_type":                      "ASYNC",
		"clusters.1.user_intent.#":                     "1",
		"clusters.1.user_intent.0.enable_ysql":         "false",
		"clusters.1.user_intent.0.yb_software_version": "2026.1.2.0-b1",
	}
	for k, v := range primaryOnly {
		if k != "clusters.#" {
			withReplica[k] = v
		}
	}
	withReplica["clusters.#"] = "2"

	cases := []struct {
		name    string
		state   map[string]string // nil: a new universe
		async   map[string]interface{}
		wantErr string
	}{
		{name: "create, ysql differs", async: cluster("ASYNC", "2026.1.2.0-b1", false),
			wantErr: "user_intent.enable_ysql"},
		{name: "add, version differs", state: primaryOnly,
			async:   cluster("ASYNC", "2026.1.3.0-b2", true),
			wantErr: "user_intent.yb_software_version"},
		{name: "add, matches", state: primaryOnly,
			async: cluster("ASYNC", "2026.1.2.0-b1", true)},
		{name: "add, version known at apply", state: primaryOnly,
			async: cluster("ASYNC", unknownValue, true)},
		// YBA created this replica; the provider does not judge it again.
		{name: "existing replica differs", state: withReplica,
			async: cluster("ASYNC", "2026.1.2.0-b1", false)},
	}
	res := readReplicaTestResource()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var state *terraform.InstanceState
			if tc.state != nil {
				state = &terraform.InstanceState{ID: "u-1", Attributes: tc.state}
			}
			cfg := terraform.NewResourceConfigRaw(map[string]interface{}{
				"clusters": []interface{}{
					cluster("PRIMARY", "2026.1.2.0-b1", true), tc.async,
				},
			})
			_, err := res.Diff(context.Background(), state, cfg, nil)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("err = %v, want one that names %s", err, tc.wantErr)
			}
		})
	}
}
