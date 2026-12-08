/*
Copyright 2026 The Cockroach Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package provider

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/cockroachdb/cockroach-cloud-sdk-go/v11/pkg/client"
	mock_client "github.com/cockroachdb/terraform-provider-cockroach/mock"
	"github.com/golang/mock/gomock"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
	"github.com/stretchr/testify/require"
)

// wantSAAllowlistSeeDocs matches Create's error for a CIDR that an entry in
// the configuration still holds. Terraform wraps the message, so allow any
// whitespace.
var wantSAAllowlistSeeDocs = regexp.MustCompile(`(?s)already\s+on\s+the\s+allowlist.*see\s+the\s+resource\s+documentation`)

const (
	saAllowlistIPv4ResourceName = "cockroach_service_account_allow_list_entry.ipv4"
	saAllowlistIPv6ResourceName = "cockroach_service_account_allow_list_entry.ipv6"
	saAllowlistSAResourceName   = "cockroach_service_account.test_sa"
	saAllowlistMockSAID         = "1f69fdd2-600a-4cfc-a9ba-16995df0d77d"
	saAllowlistMockSAID2        = "6b2f0e1c-3a4d-4e5f-8a9b-0c1d2e3f4a5b"
)

// TestAccServiceAccountAllowlistEntryResource creates, updates, imports, replaces
// and destroys real entries on a new service account. The organization of
// COCKROACH_API_KEY must have the service account IP allowlist feature
// enabled, so the test also needs COCKROACH_SA_IP_ALLOWLIST_ENABLED.
func TestAccServiceAccountAllowlistEntryResource(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("TF_ACC must be set to run live acceptance tests")
	}
	if os.Getenv("COCKROACH_SA_IP_ALLOWLIST_ENABLED") == "" {
		t.Skip("COCKROACH_SA_IP_ALLOWLIST_ENABLED must be set for an organization with the service account IP allowlist feature")
	}
	t.Parallel()
	serviceAccountName := fmt.Sprintf("%s-sa-allowlist-%s", tfTestPrefix, GenerateRandomString(4))
	testServiceAccountAllowlistEntryResource(t, serviceAccountName, false /* useMock */)
}

// TestIntegrationServiceAccountAllowlistEntryResource runs the same steps against
// a mocked API that keeps entries in memory.
func TestIntegrationServiceAccountAllowlistEntryResource(t *testing.T) {
	// Unmanaged entries share an IP with a managed one but differ in mask, and
	// List returns them first, so Read has to match on both.
	api := newSAAllowlistFakeAPI(t,
		client.ServiceAccountIPAllowlistEntry{CidrIp: "192.0.2.0", CidrMask: 23, Name: ptr("console")},
		client.ServiceAccountIPAllowlistEntry{CidrIp: "2001:db8::", CidrMask: 31},
	)

	testServiceAccountAllowlistEntryResource(t, "", true /* useMock */)

	// Renaming sends the new name and removing name from the config clears
	// it; setting name = "" afterwards changes nothing, so no third update.
	require.Equal(t, []string{"office-2", ""}, api.updatedNames)
	require.ElementsMatch(t, []string{"192.0.2.0/23", "2001:db8::/31"}, api.keys(saAllowlistMockSAID),
		"only the unmanaged entries should remain")
}

// TestIntegrationServiceAccountAllowlistEntryErrors covers API failures, drift,
// and import errors against the mocked API.
func TestIntegrationServiceAccountAllowlistEntryErrors(t *testing.T) {
	// An unrelated entry sorts before the managed one, so finding the managed
	// entry needs List's second page.
	api := newSAAllowlistFakeAPI(t,
		client.ServiceAccountIPAllowlistEntry{CidrIp: "10.0.0.0", CidrMask: 8},
	)
	key := saAllowlistKey(saAllowlistMockSAID, "192.0.2.0", 24)
	config := func(name string) string { return saAllowlistMockConfig(saAllowlistMockSAID, "192.0.2.0", 24, &name) }
	onServer := testServiceAccountAllowlistEntryOnServer(saAllowlistMockSAID, "192.0.2.0/24", true)
	importStep := func(id, wantErr string) resource.TestStep {
		return resource.TestStep{
			ResourceName:  saAllowlistIPv4ResourceName,
			ImportState:   true,
			ImportStateId: id,
			ExpectError:   regexp.MustCompile(wantErr),
		}
	}

	runSAAllowlistMockTest(t,
		resource.TestStep{
			// The feature is not enabled for the organization: every call fails
			// with HTTP 400, so Create stops at its existence check.
			PreConfig:   api.set(func() { api.listStatus = http.StatusBadRequest }),
			Config:      config("office"),
			ExpectError: regexp.MustCompile("Couldn't retrieve service account allowlist entries"),
		},
		resource.TestStep{
			// The existence check passes but Add fails.
			PreConfig: api.set(func() {
				api.listStatus = 0
				api.addStatus = http.StatusInternalServerError
			}),
			Config:      config("office"),
			ExpectError: regexp.MustCompile("Error adding service account allowlist entry"),
		},
		resource.TestStep{
			PreConfig: api.set(func() { api.addStatus = 0 }),
			Config:    config("office"),
			Check:     onServer,
		},
		importStep(saAllowlistMockSAID+":203.0.113.0/24", "Cannot import non-existent remote object"),
		importStep("not-a-uuid:192.0.2.0/24", "Invalid service account allowlist entry ID format"),
		resource.TestStep{
			// Name changed outside Terraform: the plan updates it back in place.
			PreConfig: api.set(func() {
				e := api.entries[key]
				e.Name = ptr("outside")
				api.entries[key] = e
			}),
			Config:           config("office"),
			ConfigPlanChecks: saAllowlistExpectAction(saAllowlistIPv4ResourceName, plancheck.ResourceActionUpdate),
			Check:            resource.TestCheckResourceAttr(saAllowlistIPv4ResourceName, "name", "office"),
		},
		resource.TestStep{
			// Entry deleted outside Terraform: the plan creates it again.
			PreConfig:        api.set(func() { delete(api.entries, key) }),
			Config:           config("office"),
			ConfigPlanChecks: saAllowlistExpectAction(saAllowlistIPv4ResourceName, plancheck.ResourceActionCreate),
			Check:            onServer,
		},
		resource.TestStep{
			// Update fails with 404.
			PreConfig:   api.set(func() { api.updateStatus = http.StatusNotFound }),
			Config:      config("renamed"),
			ExpectError: regexp.MustCompile("Error updating service account allowlist entry"),
		},
		resource.TestStep{
			// The failed Update changed neither state nor the server, so the
			// original config has no diff.
			PreConfig: api.set(func() {
				api.updateStatus = 0
				if n := api.entries[key]; n.GetName() != "office" {
					t.Errorf("server name is %q after a failed update, want %q", n.GetName(), "office")
				}
			}),
			Config:   config("office"),
			PlanOnly: true,
		},
	)
}

// TestIntegrationServiceAccountAllowlistEntryReplaceAndExisting covers refusing
// to create over an existing entry, importing it instead, moving an entry to
// another service account, and storing what the server returns.
func TestIntegrationServiceAccountAllowlistEntryReplaceAndExisting(t *testing.T) {
	api := newSAAllowlistFakeAPI(t,
		client.ServiceAccountIPAllowlistEntry{CidrIp: "203.0.113.0", CidrMask: 24, Name: ptr("console")},
	)
	existingID := saAllowlistKey(saAllowlistMockSAID, "203.0.113.0", 24)
	runSAAllowlistMockTest(t,
		resource.TestStep{
			// Add would overwrite the existing entry's name, so Create refuses
			// and points at import.
			Config: saAllowlistMockConfig(saAllowlistMockSAID, "203.0.113.0", 24, nil),
			// Terraform wraps the message, so allow any whitespace.
			ExpectError: regexp.MustCompile(`(?s)already\s+on\s+the\s+allowlist.*terraform\s+import\s+<resource\s+address>\s+` +
				regexp.QuoteMeta(existingID)),
		},
		resource.TestStep{
			// The failed create sent no Add and left the entry untouched.
			PreConfig: api.set(func() {
				if len(api.addBodies) != 0 {
					t.Errorf("Create sent %d Add calls for an existing entry, want 0", len(api.addBodies))
				}
				if e := api.entries[existingID]; e.GetName() != "console" {
					t.Errorf("existing entry's name is %q, want %q", e.GetName(), "console")
				}
			}),
			Config:             saAllowlistMockConfig(saAllowlistMockSAID, "203.0.113.0", 24, ptr("console")),
			ResourceName:       saAllowlistIPv4ResourceName,
			ImportState:        true,
			ImportStateId:      existingID,
			ImportStatePersist: true,
		},
		resource.TestStep{
			// Once imported, the entry is managed: no diff.
			Config:   saAllowlistMockConfig(saAllowlistMockSAID, "203.0.113.0", 24, ptr("console")),
			PlanOnly: true,
		},
		resource.TestStep{
			// Leaving name out of the config of an imported entry clears its
			// label, as the name attribute documents.
			Config:           saAllowlistMockConfig(saAllowlistMockSAID, "203.0.113.0", 24, nil),
			ConfigPlanChecks: saAllowlistExpectAction(saAllowlistIPv4ResourceName, plancheck.ResourceActionUpdate),
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr(saAllowlistIPv4ResourceName, "name", ""),
				func(*terraform.State) error {
					api.mu.Lock()
					defer api.mu.Unlock()
					if e := api.entries[existingID]; e.GetName() != "" {
						n := e.GetName()
						return fmt.Errorf("server name is %q, want it cleared", n)
					}
					return nil
				},
			),
		},
		resource.TestStep{
			// Update stores what the server returns, so a server that changes
			// the name is reported.
			PreConfig:   api.set(func() { api.updateNameOverride = ptr("server-name") }),
			Config:      saAllowlistMockConfig(saAllowlistMockSAID, "203.0.113.0", 24, ptr("console")),
			ExpectError: regexp.MustCompile("Provider produced inconsistent result after apply"),
		},
		resource.TestStep{
			PreConfig: api.set(func() { api.updateNameOverride = nil }),
			Config:    saAllowlistMockConfig(saAllowlistMockSAID, "203.0.113.0", 24, ptr("console")),
		},
		resource.TestStep{
			// Changing service_account_id replaces the entry.
			Config:           saAllowlistMockConfig(saAllowlistMockSAID2, "203.0.113.0", 24, ptr("console")),
			ConfigPlanChecks: saAllowlistExpectAction(saAllowlistIPv4ResourceName, plancheck.ResourceActionReplace),
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr(saAllowlistIPv4ResourceName, "service_account_id", saAllowlistMockSAID2),
				testServiceAccountAllowlistIDMatches(saAllowlistIPv4ResourceName),
				testServiceAccountAllowlistEntryOnServer(saAllowlistMockSAID2, "203.0.113.0/24", true),
				testServiceAccountAllowlistEntryOnServer(saAllowlistMockSAID, "203.0.113.0/24", false),
			),
		},
		resource.TestStep{
			// State comes from the server's response, not the plan, so a
			// server that changes the name is reported.
			PreConfig:   api.set(func() { api.addNameOverride = ptr("server-name") }),
			Config:      saAllowlistMockConfig(saAllowlistMockSAID2, "198.51.100.0", 24, ptr("tf")),
			ExpectError: regexp.MustCompile("Provider produced inconsistent result after apply"),
		},
	)
}

// TestIntegrationServiceAccountAllowlistEntryTaintCreateBeforeDestroy checks
// that replacing an entry without changing its CIDR fails under
// create_before_destroy and leaves the entry on the server.
func TestIntegrationServiceAccountAllowlistEntryTaintCreateBeforeDestroy(t *testing.T) {
	api := newSAAllowlistFakeAPI(t)
	key := saAllowlistKey(saAllowlistMockSAID, "192.0.2.0", 24)
	config := fmt.Sprintf(`
resource "cockroach_service_account_allow_list_entry" "ipv4" {
  service_account_id = %q
  cidr_ip            = "192.0.2.0"
  cidr_mask          = 24
  lifecycle {
    create_before_destroy = true
  }
}
`, saAllowlistMockSAID)
	runSAAllowlistMockTest(t,
		resource.TestStep{
			Config: config,
			Check:  testServiceAccountAllowlistEntryOnServer(saAllowlistMockSAID, "192.0.2.0/24", true),
		},
		resource.TestStep{
			Taint:       []string{saAllowlistIPv4ResourceName},
			Config:      config,
			ExpectError: wantSAAllowlistSeeDocs,
		},
		resource.TestStep{
			// The failed replacement deleted nothing, and the resource is
			// still tainted, so the plan still replaces it.
			PreConfig: api.set(func() {
				if _, ok := api.entries[key]; !ok {
					t.Errorf("entry %s was deleted by the failed replacement", key)
				}
			}),
			Config:             config,
			PlanOnly:           true,
			ExpectNonEmptyPlan: true,
			ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPreRefresh: []plancheck.PlanCheck{
				plancheck.ExpectResourceAction(saAllowlistIPv4ResourceName, plancheck.ResourceActionReplace),
			}},
		},
	)
}

// TestIntegrationServiceAccountAllowlistEntryPlanValidation checks that each
// validator is wired into the schema and stops a bad config before any API
// call. Values only known at apply time are covered by
// TestIntegrationServiceAccountAllowlistEntryLifecycle, and the validators'
// logic by the unit tests below.
func TestIntegrationServiceAccountAllowlistEntryPlanValidation(t *testing.T) {
	api := newSAAllowlistFakeAPI(t)
	step := func(saID, ip string, mask int, name, wantErr string) resource.TestStep {
		s := resource.TestStep{Config: saAllowlistMockConfig(saID, ip, mask, &name), PlanOnly: true}
		if wantErr == "" {
			s.ExpectNonEmptyPlan = true
		} else {
			s.ExpectError = regexp.MustCompile(wantErr)
		}
		return s
	}
	sa := saAllowlistMockSAID
	runSAAllowlistMockTest(t,
		step(sa, "2001:DB8::", 32, "", "not in canonical form"),
		step(sa, "10.20.30.40", 16, "", `use cidr_ip "10.20.0.0"`),
		step(sa, "10.0.0.0", -1, "", "between 0 and 128"),
		step(sa, "10.0.0.0", 8, strings.Repeat("n", 51), "at most 50"),
		step(sa, "10.0.0.0", 8, strings.Repeat("n", 50), ""),
		// The server counts bytes: 26 two-byte runes are 52 bytes.
		step(sa, "10.0.0.0", 8, strings.Repeat("é", 26), "at most 50"),
		step(strings.ToUpper(sa), "192.0.2.0", 24, "", "must be a service account ID"),
	)
	require.Zero(t, api.calls, "validation errors must stop before any API call")
}

func TestServiceAccountAllowlistEntryImportID(t *testing.T) {
	for _, tc := range []struct {
		id      string
		wantIP  string
		wantLen int
		wantErr string
	}{
		{id: saAllowlistMockSAID + ":192.0.2.0/24", wantIP: "192.0.2.0", wantLen: 24},
		// The ID is cut at the first colon, so IPv6 addresses keep theirs.
		{id: saAllowlistMockSAID + ":2001:db8::/32", wantIP: "2001:db8::", wantLen: 32},
		{id: saAllowlistMockSAID + ":0.0.0.0/0", wantIP: "0.0.0.0", wantLen: 0},
		{id: saAllowlistMockSAID, wantErr: "missing ':'"},
		{id: "not-a-uuid:192.0.2.0/24", wantErr: "not a valid service account ID"},
		{id: strings.ToUpper(saAllowlistMockSAID) + ":192.0.2.0/24", wantErr: "not a valid service account ID"},
		{id: saAllowlistMockSAID + ":192.0.2.0", wantErr: "missing '/<CIDR mask>'"},
		{id: saAllowlistMockSAID + ":192.0.2.0/24/1", wantErr: "not a valid CIDR range"},
		{id: saAllowlistMockSAID + ":192.0.2.0/33", wantErr: "not a valid CIDR range"},
		// The same IP and range checks as the config.
		{id: saAllowlistMockSAID + ":2001:DB8::/32", wantErr: "not in canonical form"},
		{id: saAllowlistMockSAID + ":192.0.2.5/24", wantErr: "host bits set"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			saID, prefix, err := parseServiceAccountAllowlistID(tc.id)
			requireErrorContains(t, err, tc.wantErr)
			if tc.wantErr != "" {
				return
			}
			require.Equal(t, saAllowlistMockSAID, saID)
			require.Equal(t, tc.wantIP, prefix.Addr().String())
			require.Equal(t, tc.wantLen, prefix.Bits())
		})
	}
}

func TestServiceAccountAllowlistEntryCIDRIPValidator(t *testing.T) {
	for _, tc := range []struct {
		ip      string
		wantErr string
	}{
		{ip: "192.0.2.0"},
		{ip: "2001:db8::"},
		// RFC 5952 forms: the first of equal zero runs is compressed, a
		// single zero group is not, and an embedded IPv4 address outside
		// ::ffff:0:0/96 is written in hex, as the server's net.IP.String does.
		{ip: "2001:db8::1:0:0:1"},
		{ip: "2001:db8:0:1:1:1:1:1"},
		{ip: "::102:304"},
		{ip: "2001:DB8::", wantErr: "not in canonical form"},
		{ip: "2001:db8:0:0::", wantErr: "not in canonical form"},
		{ip: "2001:db8::1:1:1:1:1", wantErr: "not in canonical form"},
		{ip: "::1.2.3.4", wantErr: "not in canonical form"},
		{ip: "::ffff:10.0.0.1", wantErr: "IPv4-mapped"},
		{ip: "fe80::1%eth0", wantErr: "IPv6 zone"},
		{ip: "192.000.2.0", wantErr: "not a valid IPv4 or IPv6 address"},
		{ip: "192.0.2.0/24", wantErr: "not a valid IPv4 or IPv6 address"},
		{ip: "", wantErr: "not a valid IPv4 or IPv6 address"},
	} {
		t.Run(tc.ip, func(t *testing.T) {
			requireErrorContains(t, checkServiceAccountAllowlistIP(tc.ip), tc.wantErr)
		})
	}
}

func TestServiceAccountAllowlistEntryRange(t *testing.T) {
	for _, tc := range []struct {
		ip       string
		mask     int64
		wantAttr string
		wantErr  string
	}{
		{ip: "192.0.2.0", mask: 24},
		{ip: "192.0.2.7", mask: 32},
		{ip: "0.0.0.0", mask: 0},
		{ip: "::", mask: 0},
		{ip: "2001:db8::1", mask: 128},
		// An out-of-range mask is fixed in cidr_mask; host bits in cidr_ip.
		{ip: "10.0.0.0", mask: 33, wantAttr: "cidr_mask", wantErr: "out of range"},
		// Masks outside 0-128 are left to the cidr_mask validator, so the
		// error is reported once.
		{ip: "10.0.0.0", mask: -1},
		{ip: "2001:db8::", mask: 129},
		{ip: "192.0.2.5", mask: 24, wantAttr: "cidr_ip", wantErr: `use cidr_ip "192.0.2.0"`},
		{ip: "0.0.0.1", mask: 0, wantAttr: "cidr_ip", wantErr: `use cidr_ip "0.0.0.0"`},
		{ip: "2001:db8::1", mask: 64, wantAttr: "cidr_ip", wantErr: `use cidr_ip "2001:db8::"`},
		// IPs the cidr_ip validator rejects are left to it, so each problem
		// is reported once.
		{ip: "not-an-ip", mask: 24},
		{ip: "fe80::1%eth0", mask: 64},
		{ip: "::ffff:1.2.3.4", mask: 24},
	} {
		t.Run(fmt.Sprintf("%s/%d", tc.ip, tc.mask), func(t *testing.T) {
			attr, err := checkServiceAccountAllowlistRange(tc.ip, tc.mask)
			requireErrorContains(t, err, tc.wantErr)
			require.Equal(t, tc.wantAttr, attr)
		})
	}
}

func testServiceAccountAllowlistEntryResource(t *testing.T, serviceAccountName string, useMock bool) {
	saID := ""
	if useMock {
		saID = saAllowlistMockSAID
	}
	config := func(name *string, ipv4IP string, ipv4Mask int, withIPv6 bool) string {
		return getTestServiceAccountAllowlistEntryResourceConfig(serviceAccountName, useMock, name, ipv4IP, ipv4Mask, withIPv6)
	}
	onServer := func(cidr string, want bool) resource.TestCheckFunc {
		return testServiceAccountAllowlistEntryOnServer(saID, cidr, want)
	}
	resource.Test(t, resource.TestCase{
		IsUnitTest:               useMock,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: config(ptr("office"), "192.0.2.0", 24, true),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(saAllowlistIPv4ResourceName, "cidr_ip", "192.0.2.0"),
					resource.TestCheckResourceAttr(saAllowlistIPv4ResourceName, "cidr_mask", "24"),
					resource.TestCheckResourceAttr(saAllowlistIPv4ResourceName, "name", "office"),
					resource.TestCheckResourceAttr(saAllowlistIPv6ResourceName, "cidr_ip", "2001:db8::"),
					resource.TestCheckResourceAttr(saAllowlistIPv6ResourceName, "name", ""),
					testServiceAccountAllowlistIDMatches(saAllowlistIPv4ResourceName),
					testServiceAccountAllowlistIDMatches(saAllowlistIPv6ResourceName),
					onServer("192.0.2.0/24", true),
					onServer("2001:db8::/32", true),
				),
			},
			{
				// A rename updates in place and keeps id known in the plan.
				Config: config(ptr("office-2"), "192.0.2.0", 24, true),
				ConfigPlanChecks: saAllowlistExpectAction(saAllowlistIPv4ResourceName, plancheck.ResourceActionUpdate,
					plancheck.ExpectKnownValue(saAllowlistIPv4ResourceName, tfjsonpath.New("id"), knownvalue.NotNull())),
				Check: resource.TestCheckResourceAttr(saAllowlistIPv4ResourceName, "name", "office-2"),
			},
			{
				// Removing name from the config clears the label.
				Config:           config(nil, "192.0.2.0", 24, true),
				ConfigPlanChecks: saAllowlistExpectAction(saAllowlistIPv4ResourceName, plancheck.ResourceActionUpdate),
				Check:            resource.TestCheckResourceAttr(saAllowlistIPv4ResourceName, "name", ""),
			},
			{
				// An explicit empty name matches the default, so there is no diff.
				Config:   config(ptr(""), "192.0.2.0", 24, true),
				PlanOnly: true,
			},
			{
				ResourceName:      saAllowlistIPv4ResourceName,
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				ResourceName:      saAllowlistIPv6ResourceName,
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				// Changing the mask replaces the entry.
				Config:           config(nil, "192.0.2.0", 25, true),
				ConfigPlanChecks: saAllowlistExpectAction(saAllowlistIPv4ResourceName, plancheck.ResourceActionReplace),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(saAllowlistIPv4ResourceName, "cidr_mask", "25"),
					testServiceAccountAllowlistIDMatches(saAllowlistIPv4ResourceName),
					onServer("192.0.2.0/25", true),
					onServer("192.0.2.0/24", false),
				),
			},
			{
				// Changing only the IP replaces the entry too.
				Config:           config(nil, "192.0.2.128", 25, true),
				ConfigPlanChecks: saAllowlistExpectAction(saAllowlistIPv4ResourceName, plancheck.ResourceActionReplace),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(saAllowlistIPv4ResourceName, "cidr_ip", "192.0.2.128"),
					testServiceAccountAllowlistIDMatches(saAllowlistIPv4ResourceName),
					onServer("192.0.2.128/25", true),
					onServer("192.0.2.0/25", false),
				),
			},
			{
				// Destroying an entry while the service account remains deletes
				// it on the server.
				Config: config(nil, "192.0.2.128", 25, false),
				Check: resource.ComposeTestCheckFunc(
					onServer("2001:db8::/32", false),
					onServer("192.0.2.128/25", true),
				),
			},
		},
	})
}

func getTestServiceAccountAllowlistEntryResourceConfig(
	serviceAccountName string, useMock bool, name *string, ipv4IP string, ipv4Mask int, withIPv6 bool,
) string {
	serviceAccount := ""
	serviceAccountID := fmt.Sprintf("%q", saAllowlistMockSAID)
	if !useMock {
		serviceAccount = fmt.Sprintf(`
resource "cockroach_service_account" "test_sa" {
  name = "%s"
}
`, serviceAccountName)
		serviceAccountID = saAllowlistSAResourceName + ".id"
	}
	config := serviceAccount + saAllowlistResourceConfig("ipv4", serviceAccountID, ipv4IP, ipv4Mask, name)
	if withIPv6 {
		config += saAllowlistResourceConfig("ipv6", serviceAccountID, "2001:db8::", 32, nil)
	}
	return config
}

// saAllowlistResourceConfig returns one cockroach_service_account_allow_list_entry
// block. serviceAccountID is an HCL expression, quoted if literal. A nil name
// leaves the attribute out.
func saAllowlistResourceConfig(label, serviceAccountID, ip string, mask int, name *string) string {
	nameAttr := ""
	if name != nil {
		nameAttr = fmt.Sprintf("name = %q", *name)
	}
	return fmt.Sprintf(`
resource "cockroach_service_account_allow_list_entry" %q {
  service_account_id = %s
  cidr_ip            = %q
  cidr_mask          = %d
  %s
}
`, label, serviceAccountID, ip, mask, nameAttr)
}

// saAllowlistMockConfig is saAllowlistResourceConfig for the "ipv4" resource on
// a literal service account ID.
func saAllowlistMockConfig(saID, ip string, mask int, name *string) string {
	return saAllowlistResourceConfig("ipv4", fmt.Sprintf("%q", saID), ip, mask, name)
}

// saAllowlistExpectAction checks the planned action for resourceName before
// apply, plus any extra checks.
func saAllowlistExpectAction(
	resourceName string, action plancheck.ResourceActionType, extra ...plancheck.PlanCheck,
) resource.ConfigPlanChecks {
	return resource.ConfigPlanChecks{PreApply: append(
		[]plancheck.PlanCheck{plancheck.ExpectResourceAction(resourceName, action)}, extra...)}
}

// runSAAllowlistMockTest runs steps against the mocked API.
func runSAAllowlistMockTest(t *testing.T, steps ...resource.TestStep) {
	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps:                    steps,
	})
}

// testServiceAccountAllowlistIDMatches checks id is
// "<service account ID>:<cidr_ip>/<cidr_mask>".
func testServiceAccountAllowlistIDMatches(resourceName string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[resourceName]
		if !ok {
			return fmt.Errorf("not found: %s", resourceName)
		}
		a := rs.Primary.Attributes
		want := fmt.Sprintf("%s:%s/%s", a["service_account_id"], a["cidr_ip"], a["cidr_mask"])
		if a["id"] != want {
			return fmt.Errorf("id is %q, want %q", a["id"], want)
		}
		return nil
	}
}

// testServiceAccountAllowlistEntryOnServer lists the service account's
// allowlist through the API and checks whether cidr is on it. An empty saID
// means the ID of the service account resource in state.
func testServiceAccountAllowlistEntryOnServer(saID, cidr string, want bool) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		if saID == "" {
			rs, ok := s.RootModule().Resources[saAllowlistSAResourceName]
			if !ok {
				return fmt.Errorf("not found: %s", saAllowlistSAResourceName)
			}
			saID = rs.Primary.ID
		}
		p := testAccProvider.(*provider)
		p.service = NewService(cl)

		found := false
		var page string
		for {
			resp, _, err := p.service.ListServiceAccountIPAllowlistEntries(context.TODO(), saID,
				&client.ListServiceAccountIPAllowlistEntriesOptions{PaginationPage: &page})
			if err != nil {
				return err
			}
			for _, e := range resp.GetEntries() {
				found = found || fmt.Sprintf("%s/%d", e.GetCidrIp(), e.GetCidrMask()) == cidr
			}
			next := resp.GetPagination().NextPage
			if next == nil || *next == "" {
				break
			}
			page = *next
		}
		if found != want {
			return fmt.Errorf("entry %s on service account %s: present = %t, want %t", cidr, saID, found, want)
		}
		return nil
	}
}

// saAllowlistFakeAPI keeps allowlist entries for any number of service
// accounts in memory behind the mocked client. List returns one entry per
// page so Read's pagination loop runs. A non-zero *Status makes those calls
// fail with that HTTP status; addNameOverride and updateNameOverride make Add
// and Update return a different name than they were sent; repeatPage makes
// List return the same next-page cursor forever; transportError makes List
// and Delete fail without an HTTP response.
type saAllowlistFakeAPI struct {
	mu sync.Mutex
	// Keyed by "<service account ID>:<ip>/<mask>", the resource ID format.
	entries                                           map[string]client.ServiceAccountIPAllowlistEntry
	addBodies                                         []client.AddServiceAccountIPAllowlistEntryBody
	updatedNames                                      []string
	addStatus, listStatus, updateStatus, deleteStatus int
	// calls counts every API call.
	calls              int
	addNameOverride    *string
	updateNameOverride *string
	repeatPage         bool
	// transportError makes List and Delete fail with no HTTP response.
	transportError bool
	service        *mock_client.MockService
}

func saAllowlistKey(saID, ip string, mask int32) string {
	return fmt.Sprintf(serviceAccountAllowlistIDFmt, saID, ip, mask)
}

// saAllowlistAPIError is what the fake returns for a failing call.
func saAllowlistAPIError[T any](status int) (*T, *http.Response, error) {
	return nil, &http.Response{StatusCode: status}, fmt.Errorf("HTTP %d from fake API", status)
}

// newSAAllowlistFakeAPI seeds saAllowlistMockSAID with initial.
func newSAAllowlistFakeAPI(t *testing.T, initial ...client.ServiceAccountIPAllowlistEntry) *saAllowlistFakeAPI {
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}
	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	t.Cleanup(HookGlobal(&NewService, func(c *client.Client) client.Service { return s }))

	api := &saAllowlistFakeAPI{entries: map[string]client.ServiceAccountIPAllowlistEntry{}, service: s}
	for _, e := range initial {
		api.entries[saAllowlistKey(saAllowlistMockSAID, e.CidrIp, e.CidrMask)] = e
	}

	s.EXPECT().AddServiceAccountIPAllowlistEntry(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(
			_ context.Context, saID string, body *client.AddServiceAccountIPAllowlistEntryBody,
		) (*client.ServiceAccountIPAllowlistEntry, *http.Response, error) {
			api.mu.Lock()
			defer api.mu.Unlock()
			api.calls++
			api.addBodies = append(api.addBodies, *body)
			if api.addStatus != 0 {
				return saAllowlistAPIError[client.ServiceAccountIPAllowlistEntry](api.addStatus)
			}
			// Adding an existing CIDR overwrites its name, like the server.
			entry := client.ServiceAccountIPAllowlistEntry{CidrIp: body.CidrIp, CidrMask: body.CidrMask, Name: body.Name}
			if api.addNameOverride != nil {
				entry.Name = api.addNameOverride
			}
			api.entries[saAllowlistKey(saID, entry.CidrIp, entry.CidrMask)] = entry
			return &entry, nil, nil
		}).AnyTimes()
	s.EXPECT().ListServiceAccountIPAllowlistEntries(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(
			_ context.Context, saID string, opts *client.ListServiceAccountIPAllowlistEntriesOptions,
		) (*client.ListServiceAccountIPAllowlistEntriesResponse, *http.Response, error) {
			api.mu.Lock()
			defer api.mu.Unlock()
			api.calls++
			if api.transportError {
				return nil, nil, fmt.Errorf("connection reset")
			}
			if api.listStatus != 0 {
				return saAllowlistAPIError[client.ListServiceAccountIPAllowlistEntriesResponse](api.listStatus)
			}
			// Like pkg/serverutils/pagination.go on the server.
			if opts != nil && opts.PaginationLimit != nil && (*opts.PaginationLimit < 1 || *opts.PaginationLimit > 500) {
				return saAllowlistAPIError[client.ListServiceAccountIPAllowlistEntriesResponse](http.StatusBadRequest)
			}
			if api.repeatPage {
				return &client.ListServiceAccountIPAllowlistEntriesResponse{
					Pagination: &client.KeysetPaginationResponse{NextPage: ptr("again")},
				}, nil, nil
			}
			keys := api.sortedKeys(saID)
			i := 0
			if opts != nil && opts.PaginationPage != nil && *opts.PaginationPage != "" {
				var err error
				if i, err = strconv.Atoi(*opts.PaginationPage); err != nil {
					return saAllowlistAPIError[client.ListServiceAccountIPAllowlistEntriesResponse](http.StatusBadRequest)
				}
			}
			resp := &client.ListServiceAccountIPAllowlistEntriesResponse{}
			if i < len(keys) {
				resp.Entries = []client.ServiceAccountIPAllowlistEntry{api.entries[saID+":"+keys[i]]}
			}
			if i+1 < len(keys) {
				resp.Pagination = &client.KeysetPaginationResponse{NextPage: ptr(strconv.Itoa(i + 1))}
			} else if i > 0 {
				// Like the server, the last of several pages has a previous
				// page and an empty next page rather than no pagination.
				resp.Pagination = &client.KeysetPaginationResponse{
					NextPage: ptr(""), PreviousPage: ptr(strconv.Itoa(i - 1)),
				}
			}
			return resp, nil, nil
		}).AnyTimes()
	s.EXPECT().UpdateServiceAccountIPAllowlistEntry(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(
			_ context.Context, saID string, ip string, mask int32, body *client.UpdateServiceAccountIPAllowlistEntryBody,
		) (*client.ServiceAccountIPAllowlistEntry, *http.Response, error) {
			api.mu.Lock()
			defer api.mu.Unlock()
			api.calls++
			key := saAllowlistKey(saID, ip, mask)
			entry, ok := api.entries[key]
			if api.updateStatus != 0 {
				return saAllowlistAPIError[client.ServiceAccountIPAllowlistEntry](api.updateStatus)
			}
			if !ok {
				return saAllowlistAPIError[client.ServiceAccountIPAllowlistEntry](http.StatusNotFound)
			}
			if body.Name != nil {
				entry.Name = body.Name
				api.updatedNames = append(api.updatedNames, *body.Name)
			}
			api.entries[key] = entry
			if api.updateNameOverride != nil {
				resp := entry
				resp.Name = api.updateNameOverride
				return &resp, nil, nil
			}
			return &entry, nil, nil
		}).AnyTimes()
	s.EXPECT().DeleteServiceAccountIPAllowlistEntry(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(
			_ context.Context, saID string, ip string, mask int32,
		) (*client.ServiceAccountIPAllowlistEntry, *http.Response, error) {
			api.mu.Lock()
			defer api.mu.Unlock()
			api.calls++
			if api.transportError {
				return nil, nil, fmt.Errorf("connection reset")
			}
			if api.deleteStatus != 0 {
				return saAllowlistAPIError[client.ServiceAccountIPAllowlistEntry](api.deleteStatus)
			}
			// Deleting a missing entry succeeds, like the server.
			key := saAllowlistKey(saID, ip, mask)
			entry := api.entries[key]
			delete(api.entries, key)
			return &entry, nil, nil
		}).AnyTimes()
	return api
}

// sortedKeys returns "<ip>/<mask>" for each entry of saID, sorted.
func (api *saAllowlistFakeAPI) sortedKeys(saID string) []string {
	var keys []string
	for k := range api.entries {
		if cidr, ok := strings.CutPrefix(k, saID+":"); ok {
			keys = append(keys, cidr)
		}
	}
	sort.Strings(keys)
	return keys
}

func (api *saAllowlistFakeAPI) keys(saID string) []string {
	api.mu.Lock()
	defer api.mu.Unlock()
	return api.sortedKeys(saID)
}

// set returns a func that runs f with the lock held, for a step's PreConfig.
func (api *saAllowlistFakeAPI) set(f func()) func() {
	return func() {
		api.mu.Lock()
		defer api.mu.Unlock()
		f()
	}
}

// TestServiceAccountAllowlistEntryDiagnostics calls the resource methods directly
// to check the diagnostics they leave, which acceptance-style tests cannot see.
func TestServiceAccountAllowlistEntryDiagnostics(t *testing.T) {
	ctx := context.Background()
	api := newSAAllowlistFakeAPI(t)
	r := &serviceAccountAllowlistEntryResource{provider: &provider{service: api.service, configured: true}}
	var schemaResp fwresource.SchemaResponse
	r.Schema(ctx, fwresource.SchemaRequest{}, &schemaResp)
	stateFor := func(ip string, mask int64) tfsdk.State {
		st := tfsdk.State{
			Schema: schemaResp.Schema,
			Raw:    tftypes.NewValue(schemaResp.Schema.Type().TerraformType(ctx), nil),
		}
		require.False(t, st.Set(ctx, &ServiceAccountAllowlistEntry{
			ServiceAccountId: types.StringValue(saAllowlistMockSAID),
			CidrIp:           types.StringValue(ip),
			CidrMask:         types.Int64Value(mask),
			Name:             types.StringValue(""),
			ID:               types.StringValue(fmt.Sprintf("%s:%s/%d", saAllowlistMockSAID, ip, mask)),
		}).HasError())
		return st
	}
	newState := func() tfsdk.State { return stateFor("192.0.2.0", 24) }

	// ValidateConfig points at the attribute to fix.
	for _, tc := range []struct {
		ip       string
		mask     int64
		wantPath path.Path
	}{
		{ip: "10.0.0.0", mask: 33, wantPath: path.Root("cidr_mask")},
		{ip: "192.0.2.5", mask: 24, wantPath: path.Root("cidr_ip")},
	} {
		t.Run(fmt.Sprintf("ValidateConfig/%s/%d", tc.ip, tc.mask), func(t *testing.T) {
			st := stateFor(tc.ip, tc.mask)
			resp := &fwresource.ValidateConfigResponse{}
			r.ValidateConfig(ctx, fwresource.ValidateConfigRequest{
				Config: tfsdk.Config(st),
			}, resp)
			errs := resp.Diagnostics.Errors()
			requireDiagSummary(t, errs, "Invalid CIDR range")
			withPath, ok := errs[0].(diag.DiagnosticWithPath)
			require.True(t, ok, "error has no attribute path")
			require.Equal(t, tc.wantPath, withPath.Path())
		})
	}

	for _, tc := range []struct {
		name        string
		listStatus  int
		wantWarning string
		wantError   string
		wantRemoved bool
		repeatPage  bool
	}{
		{name: "entry missing", wantWarning: "Couldn't find entry.", wantRemoved: true},
		{name: "service account gone", listStatus: http.StatusNotFound, wantWarning: "Service account not found", wantRemoved: true},
		// The feature is off: refresh fails and keeps the entry in state.
		{name: "feature off", listStatus: http.StatusBadRequest, wantError: "Couldn't retrieve service account allowlist entries"},
		{name: "cursor repeats", repeatPage: true, wantError: "Couldn't retrieve service account allowlist entries"},
	} {
		t.Run("Read/"+tc.name, func(t *testing.T) {
			api.set(func() {
				api.listStatus = tc.listStatus
				api.repeatPage = tc.repeatPage
			})()
			resp := &fwresource.ReadResponse{State: newState()}
			r.Read(ctx, fwresource.ReadRequest{State: newState()}, resp)
			requireDiagSummary(t, resp.Diagnostics.Warnings(), tc.wantWarning)
			requireDiagSummary(t, resp.Diagnostics.Errors(), tc.wantError)
			require.Equal(t, tc.wantRemoved, resp.State.Raw.IsNull())
		})
	}
	api.set(func() {
		api.listStatus = 0
		api.repeatPage = false
	})()

	t.Run("no HTTP response", func(t *testing.T) {
		api.set(func() { api.transportError = true })()
		defer api.set(func() { api.transportError = false })()
		read := &fwresource.ReadResponse{State: newState()}
		r.Read(ctx, fwresource.ReadRequest{State: newState()}, read)
		requireDiagSummary(t, read.Diagnostics.Errors(), "Couldn't retrieve service account allowlist entries")
		require.False(t, read.State.Raw.IsNull(), "a failed read must keep the entry in state")
		del := &fwresource.DeleteResponse{State: newState()}
		r.Delete(ctx, fwresource.DeleteRequest{State: newState()}, del)
		requireDiagSummary(t, del.Diagnostics.Errors(), "Error deleting service account allowlist entry")
		require.False(t, del.State.Raw.IsNull(), "a failed delete must keep the entry in state")
	})

	t.Run("Delete/feature off", func(t *testing.T) {
		api.set(func() { api.deleteStatus = http.StatusBadRequest })()
		resp := &fwresource.DeleteResponse{State: newState()}
		r.Delete(ctx, fwresource.DeleteRequest{State: newState()}, resp)
		requireDiagSummary(t, resp.Diagnostics.Errors(), "Error deleting service account allowlist entry")
		require.False(t, resp.State.Raw.IsNull(), "a failed delete must keep the entry in state")
	})

	t.Run("Delete/service account gone", func(t *testing.T) {
		api.set(func() { api.deleteStatus = http.StatusNotFound })()
		resp := &fwresource.DeleteResponse{State: newState()}
		r.Delete(ctx, fwresource.DeleteRequest{State: newState()}, resp)
		requireDiagSummary(t, resp.Diagnostics.Warnings(), "Service account not found")
		requireDiagSummary(t, resp.Diagnostics.Errors(), "")
		require.True(t, resp.State.Raw.IsNull())
	})
	api.set(func() { api.deleteStatus = 0 })()

	// Create's errors point at the attribute to fix.
	for _, tc := range []struct {
		name     string
		setup    func()
		wantErr  string
		wantPath path.Path
	}{
		{
			name:     "service account gone",
			setup:    func() { api.listStatus = http.StatusNotFound },
			wantErr:  "Service account not found",
			wantPath: path.Root("service_account_id"),
		},
		{
			name: "entry exists",
			setup: func() {
				api.listStatus = 0
				api.entries[saAllowlistKey(saAllowlistMockSAID, "192.0.2.0", 24)] =
					client.ServiceAccountIPAllowlistEntry{CidrIp: "192.0.2.0", CidrMask: 24}
			},
			wantErr:  "Service account allowlist entry already exists",
			wantPath: path.Root("cidr_ip"),
		},
	} {
		t.Run("Create/"+tc.name, func(t *testing.T) {
			api.set(tc.setup)()
			st := newState()
			resp := &fwresource.CreateResponse{State: st}
			r.Create(ctx, fwresource.CreateRequest{Plan: tfsdk.Plan(st)}, resp)
			errs := resp.Diagnostics.Errors()
			requireDiagSummary(t, errs, tc.wantErr)
			withPath, ok := errs[0].(diag.DiagnosticWithPath)
			require.True(t, ok, "error has no attribute path")
			require.Equal(t, tc.wantPath, withPath.Path())
		})
	}
}

// requireDiagSummary checks diags holds exactly one diagnostic with summary
// want, or none when want is empty.
func requireDiagSummary[D interface{ Summary() string }](t *testing.T, diags []D, want string) {
	t.Helper()
	if want == "" {
		require.Empty(t, diags)
		return
	}
	require.Len(t, diags, 1)
	require.Equal(t, want, diags[0].Summary())
}

// requireErrorContains checks err contains want, or is nil when want is empty.
func requireErrorContains(t *testing.T, err error, want string) {
	t.Helper()
	if want == "" {
		require.NoError(t, err)
	} else {
		require.ErrorContains(t, err, want)
	}
}

// TestIntegrationServiceAccountAllowlistEntryLifecycle covers the lifecycle
// advice in the resource description and a few address shapes: a CIDR change
// under create_before_destroy adds the new entry before removing the old one,
// a moved block changes nothing on the server, boundary CIDRs round-trip, and
// values unknown at plan time are validated at apply.
func TestIntegrationServiceAccountAllowlistEntryLifecycle(t *testing.T) {
	t.Run("create_before_destroy adds before delete", func(t *testing.T) {
		api := newSAAllowlistFakeAPI(t)
		config := func(ip string) string {
			return fmt.Sprintf(`
resource "cockroach_service_account_allow_list_entry" "ipv4" {
  service_account_id = %q
  cidr_ip            = %q
  cidr_mask          = 24
  lifecycle {
    create_before_destroy = true
  }
}
`, saAllowlistMockSAID, ip)
		}
		runSAAllowlistMockTest(t,
			resource.TestStep{Config: config("192.0.2.0")},
			resource.TestStep{
				// Delete fails, so whatever is on the server shows what ran
				// before it.
				PreConfig:   api.set(func() { api.deleteStatus = http.StatusInternalServerError }),
				Config:      config("198.51.100.0"),
				ExpectError: regexp.MustCompile("Error deleting service account allowlist entry"),
			},
			resource.TestStep{
				PreConfig: api.set(func() {
					if got := api.sortedKeys(saAllowlistMockSAID); len(got) != 2 {
						t.Errorf("want the new and old entries on the server before the delete, got %v", got)
					}
					api.deleteStatus = 0
				}),
				Config: config("198.51.100.0"),
				Check: resource.ComposeTestCheckFunc(
					testServiceAccountAllowlistEntryOnServer(saAllowlistMockSAID, "198.51.100.0/24", true),
					testServiceAccountAllowlistEntryOnServer(saAllowlistMockSAID, "192.0.2.0/24", false),
				),
			},
		)
	})

	t.Run("moved block", func(t *testing.T) {
		api := newSAAllowlistFakeAPI(t)
		entry := func(label string) string {
			return saAllowlistResourceConfig(label, fmt.Sprintf("%q", saAllowlistMockSAID), "192.0.2.0", 24, nil)
		}
		var addsBefore int
		runSAAllowlistMockTest(t,
			resource.TestStep{Config: entry("a")},
			resource.TestStep{
				PreConfig: api.set(func() { addsBefore = len(api.addBodies) }),
				Config: entry("b") + `
moved {
  from = cockroach_service_account_allow_list_entry.a
  to   = cockroach_service_account_allow_list_entry.b
}
`,
				ConfigPlanChecks: saAllowlistExpectAction(
					"cockroach_service_account_allow_list_entry.b", plancheck.ResourceActionNoop),
				Check: func(*terraform.State) error {
					api.mu.Lock()
					defer api.mu.Unlock()
					if len(api.addBodies) != addsBefore || len(api.entries) != 1 {
						return fmt.Errorf("moved block changed the server: %d new Add calls, %d entries",
							len(api.addBodies)-addsBefore, len(api.entries))
					}
					return nil
				},
			},
		)
	})

	t.Run("boundary CIDRs", func(t *testing.T) {
		newSAAllowlistFakeAPI(t)
		sa := fmt.Sprintf("%q", saAllowlistMockSAID)
		config := saAllowlistResourceConfig("v4all", sa, "0.0.0.0", 0, ptr("all")) +
			saAllowlistResourceConfig("v6all", sa, "::", 0, nil) +
			saAllowlistResourceConfig("v4host", sa, "203.0.113.7", 32, nil) +
			saAllowlistResourceConfig("v6host", sa, "2001:db8::1", 128, nil)
		steps := []resource.TestStep{{Config: config}, {Config: config, PlanOnly: true}}
		for _, label := range []string{"v4all", "v6all", "v4host", "v6host"} {
			steps = append(steps, resource.TestStep{
				ResourceName:      "cockroach_service_account_allow_list_entry." + label,
				ImportState:       true,
				ImportStateVerify: true,
			})
		}
		runSAAllowlistMockTest(t, steps...)
	})

	t.Run("values unknown at plan time", func(t *testing.T) {
		api := newSAAllowlistFakeAPI(t)
		config := func(ip string, mask int) string {
			return fmt.Sprintf(`
resource "terraform_data" "ip" {
  input = %q
}

resource "terraform_data" "mask" {
  input = %d
}

resource "terraform_data" "sa" {
  input = %q
}

resource "cockroach_service_account_allow_list_entry" "ipv4" {
  service_account_id = terraform_data.sa.output
  cidr_ip            = terraform_data.ip.output
  cidr_mask          = terraform_data.mask.output
}
`, ip, mask, saAllowlistMockSAID)
		}
		runSAAllowlistMockTest(t,
			resource.TestStep{Config: config("10.20.0.0", 33), ExpectError: regexp.MustCompile("out of range")},
			resource.TestStep{
				PreConfig: api.set(func() {
					if api.calls != 0 {
						t.Errorf("an invalid mask known only at apply made %d API calls, want 0", api.calls)
					}
				}),
				Config: config("10.20.0.0", 16),
				Check:  testServiceAccountAllowlistEntryOnServer(saAllowlistMockSAID, "10.20.0.0/16", true),
			},
			resource.TestStep{Config: config("10.20.0.0", 16), PlanOnly: true},
		)
	})
}

// TestServiceAccountAllowlistEntryNotConfigured checks that every CRUD method
// fails cleanly when the provider is missing or not configured.
func TestServiceAccountAllowlistEntryNotConfigured(t *testing.T) {
	ctx := context.Background()
	for _, p := range []*provider{nil, {}} {
		r := &serviceAccountAllowlistEntryResource{provider: p}
		var schemaResp fwresource.SchemaResponse
		r.Schema(ctx, fwresource.SchemaRequest{}, &schemaResp)
		st := tfsdk.State{
			Schema: schemaResp.Schema,
			Raw:    tftypes.NewValue(schemaResp.Schema.Type().TerraformType(ctx), nil),
		}
		require.False(t, st.Set(ctx, &ServiceAccountAllowlistEntry{
			ServiceAccountId: types.StringValue(saAllowlistMockSAID),
			CidrIp:           types.StringValue("192.0.2.0"),
			CidrMask:         types.Int64Value(24),
			Name:             types.StringValue(""),
			ID:               types.StringValue(saAllowlistMockSAID + ":192.0.2.0/24"),
		}).HasError())
		plan := tfsdk.Plan(st)

		create := &fwresource.CreateResponse{State: st}
		r.Create(ctx, fwresource.CreateRequest{Plan: plan}, create)
		require.True(t, create.Diagnostics.HasError(), "Create")
		read := &fwresource.ReadResponse{State: st}
		r.Read(ctx, fwresource.ReadRequest{State: st}, read)
		require.True(t, read.Diagnostics.HasError(), "Read")
		update := &fwresource.UpdateResponse{State: st}
		r.Update(ctx, fwresource.UpdateRequest{Plan: plan, State: st}, update)
		require.True(t, update.Diagnostics.HasError(), "Update")
		del := &fwresource.DeleteResponse{State: st}
		r.Delete(ctx, fwresource.DeleteRequest{State: st}, del)
		require.True(t, del.Diagnostics.HasError(), "Delete")
	}
}

// TestIntegrationServiceAccountAllowlistEntryCreateBeforeDestroyConflicts
// covers the create_before_destroy cases the existence check refuses, and the
// two-apply workaround the error message gives for them.
func TestIntegrationServiceAccountAllowlistEntryCreateBeforeDestroyConflicts(t *testing.T) {
	entry := func(label, ip string) string {
		return fmt.Sprintf(`
resource "cockroach_service_account_allow_list_entry" %q {
  service_account_id = %q
  cidr_ip            = %q
  cidr_mask          = 24
  lifecycle {
    create_before_destroy = true
  }
}
`, label, saAllowlistMockSAID, ip)
	}

	t.Run("return to a CIDR whose old entry was not deleted", func(t *testing.T) {
		api := newSAAllowlistFakeAPI(t)
		runSAAllowlistMockTest(t,
			resource.TestStep{Config: entry("ipv4", "192.0.2.0")},
			resource.TestStep{
				// The new entry is created, but deleting the old one fails, so
				// it stays on the server.
				PreConfig:   api.set(func() { api.deleteStatus = http.StatusInternalServerError }),
				Config:      entry("ipv4", "198.51.100.0"),
				ExpectError: regexp.MustCompile("Error deleting service account allowlist entry"),
			},
			resource.TestStep{
				PreConfig:   api.set(func() { api.deleteStatus = 0 }),
				Config:      entry("ipv4", "192.0.2.0"),
				ExpectError: wantSAAllowlistSeeDocs,
			},
			resource.TestStep{
				// The workaround: first apply a configuration without that
				// CIDR, which deletes the old entry ...
				Config: entry("ipv4", "198.51.100.0"),
				Check:  testServiceAccountAllowlistEntryOnServer(saAllowlistMockSAID, "192.0.2.0/24", false),
			},
			resource.TestStep{
				// ... then the one with it.
				Config: entry("ipv4", "192.0.2.0"),
				Check: resource.ComposeTestCheckFunc(
					testServiceAccountAllowlistEntryOnServer(saAllowlistMockSAID, "192.0.2.0/24", true),
					testServiceAccountAllowlistEntryOnServer(saAllowlistMockSAID, "198.51.100.0/24", false),
				),
			},
		)
	})

	t.Run("two entries swap CIDRs", func(t *testing.T) {
		newSAAllowlistFakeAPI(t)
		onServer := func(cidrs ...string) resource.TestCheckFunc {
			var checks []resource.TestCheckFunc
			for _, c := range cidrs {
				checks = append(checks, testServiceAccountAllowlistEntryOnServer(saAllowlistMockSAID, c, true))
			}
			return resource.ComposeTestCheckFunc(checks...)
		}
		runSAAllowlistMockTest(t,
			resource.TestStep{Config: entry("a", "192.0.2.0") + entry("b", "198.51.100.0")},
			resource.TestStep{
				Config:      entry("a", "198.51.100.0") + entry("b", "192.0.2.0"),
				ExpectError: wantSAAllowlistSeeDocs,
			},
			// The workaround: through a temporary CIDR, one apply per step,
			// with both CIDRs on the allowlist throughout.
			resource.TestStep{
				Config: entry("a", "203.0.113.0") + entry("b", "198.51.100.0"),
				Check:  onServer("203.0.113.0/24", "198.51.100.0/24"),
			},
			resource.TestStep{
				Config: entry("a", "203.0.113.0") + entry("b", "192.0.2.0"),
				Check:  onServer("203.0.113.0/24", "192.0.2.0/24"),
			},
			resource.TestStep{
				Config: entry("a", "198.51.100.0") + entry("b", "192.0.2.0"),
				Check: resource.ComposeTestCheckFunc(
					onServer("198.51.100.0/24", "192.0.2.0/24"),
					testServiceAccountAllowlistEntryOnServer(saAllowlistMockSAID, "203.0.113.0/24", false),
				),
			},
		)
	})
}
