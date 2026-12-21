/*
 Copyright 2023 The Cockroach Authors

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
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/cockroach-cloud-sdk-go/v12/pkg/client"
	"github.com/cockroachdb/terraform-provider-cockroach/internal/validators"
	mock_client "github.com/cockroachdb/terraform-provider-cockroach/mock"
	"github.com/golang/mock/gomock"
	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	framework_resource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
	"github.com/stretchr/testify/require"
)

const (
	// The patch versions are just for mocks. They don't need to be the actual
	// latest available patch versions; they just need to resolve to the correct
	// major versions.
	minSupportedClusterMajorVersion = "v25.1"
	minSupportedClusterPatchVersion = "v25.1.0"
	latestClusterMajorVersion       = "v25.2"
	latestClusterPatchVersion       = "v25.2.0"

	serverlessResourceName   = "cockroach_cluster.test"
	serverlessDataSourceName = "data.cockroach_cluster.test"

	defaultPlanType = ""

	// CockroachHeterogeneousEnabled gates acceptance tests for per-region
	// (heterogeneous) machine types, which require a limited-access feature flag on
	// the test organization.
	CockroachHeterogeneousEnabled string = "COCKROACH_HETEROGENEOUS_ENABLED"

	// CockroachTLSPolicyEnabled gates the live cluster TLS policy acceptance
	// test, which needs a feature flag on the test organization.
	CockroachTLSPolicyEnabled string = "COCKROACH_TLS_POLICY_ENABLED"

	// CockroachHostWarmPoolEnabled gates the live warm_sql_pods acceptance test.
	CockroachHostWarmPoolEnabled string = "COCKROACH_HOST_WARM_POOL_ENABLED"

	// cockroachContinuumAPIKey holds an API key for a Cockroach Continuum-enabled
	// organization. Continuum acceptance tests authenticate with it instead of
	// COCKROACH_API_KEY, and are skipped when it is unset.
	cockroachContinuumAPIKey string = "COCKROACH_CONTINUUM_API_KEY"
)

var httpOk = &http.Response{Status: http.StatusText(http.StatusOK)}
var httpFail = &http.Response{Status: http.StatusText(http.StatusBadRequest)}

// TestAccServerlessClusterResource attempts to create, check, update, and
// destroy a real cluster. It will be skipped if TF_ACC isn't set.
func TestAccServerlessClusterResource(t *testing.T) {
	accTestSetup(t)
	clusterName := fmt.Sprintf("%s-serverless-%s", tfTestPrefix, GenerateRandomString(2))
	resource.Test(t, resource.TestCase{
		IsUnitTest:               false,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			onDemandSingleRegionClusterWithLimitsStep(clusterName, defaultPlanType, 10_000_000_000, 102_400),
			onDemandSingleRegionClusterWithLimitsStep(clusterName, "BASIC", 1_000_000, 1024),
			onDemandSingleRegionClusterNoLimitsStep(clusterName, defaultPlanType),
			onDemandSingleRegionClusterWithLimitsStep(clusterName, "BASIC", 10_000_000_000, 102_400),
			onDemandSingleRegionClusterWithUnlimitedStep(clusterName, defaultPlanType),
			onDemandSingleRegionClusterNoLimitsStep(clusterName, "BASIC"),
			legacyServerlessClusterWithSpendLimitStep(clusterName, 10_00),
			onDemandSingleRegionClusterWithUnlimitedStep(clusterName, defaultPlanType),
			// Upgrade to STANDARD.
			provisionedSingleRegionClusterStep(clusterName, "STANDARD", 6),
			// Downgrade to BASIC.
			onDemandSingleRegionClusterWithUnlimitedStep(clusterName, "BASIC"),
		},
	})
}

// TestAccServerlessUpgradeType is an acceptance test focused only on testing
// upgrade_type.  Since the serverless tests are relatively quick, no
// integration test version of this is added.  It will be skipped if TF_ACC
// isn't set.
func TestAccServerlessUpgradeType(t *testing.T) {
	accTestSetup(t)
	clusterName := fmt.Sprintf("%s-serverless-%s", tfTestPrefix, GenerateRandomString(2))
	checkUpgradeTypeResources := func(upgradeType client.UpgradeTypeType) resource.TestCheckFunc {
		return resource.ComposeTestCheckFunc(
			resource.TestCheckResourceAttr(serverlessResourceName, "serverless.upgrade_type", string(upgradeType)),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "serverless.upgrade_type", string(upgradeType)),
		)
	}
	resource.Test(t, resource.TestCase{
		IsUnitTest:               false,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			// Create a provisioned cluster with the default value for upgrade_type
			{
				Config: serverlessClusterStep(clusterName, client.PLANTYPE_STANDARD, slsConfig{vcpus: ptr(6)}).Config,
				Check:  checkUpgradeTypeResources(client.UPGRADETYPETYPE_AUTOMATIC),
			},
			// Explicitly updating the value to MANUAL performs the update
			{
				Config: serverlessClusterStep(clusterName, client.PLANTYPE_STANDARD, slsConfig{
					vcpus:       ptr(6),
					upgradeType: ptr(client.UPGRADETYPETYPE_MANUAL),
				}).Config,
				Check: checkUpgradeTypeResources(client.UPGRADETYPETYPE_MANUAL),
			},
			// Removal of the optional value from the config makes no change
			{
				Config: serverlessClusterStep(clusterName, client.PLANTYPE_STANDARD, slsConfig{vcpus: ptr(6)}).Config,
				Check:  checkUpgradeTypeResources(client.UPGRADETYPETYPE_MANUAL),
			},
			// Change it back to automatic so we can downgrade the cluster to
			// BASIC.  Currently the ccapi doesn't allow downgrading to BASIC
			// unless upgrade_type is AUTOMATIC already.
			{
				Config: serverlessClusterStep(clusterName, client.PLANTYPE_STANDARD, slsConfig{
					vcpus:       ptr(6),
					upgradeType: ptr(client.UPGRADETYPETYPE_AUTOMATIC),
				}).Config,
				Check: checkUpgradeTypeResources(client.UPGRADETYPETYPE_AUTOMATIC),
			},
			// Downgrade to Basic, the upgrade_type remains AUTOMATIC
			{
				Config: serverlessClusterStep(clusterName, client.PLANTYPE_BASIC, slsConfig{}).Config,
				Check:  checkUpgradeTypeResources(client.UPGRADETYPETYPE_AUTOMATIC),
			},
			// Setting the value to MANUAL is not allowed for Basic
			{
				Config:      serverlessClusterStep(clusterName, client.PLANTYPE_BASIC, slsConfig{upgradeType: ptr(client.UPGRADETYPETYPE_MANUAL)}).Config,
				ExpectError: regexp.MustCompile("plan type BASIC does not allow upgrade_type MANUAL"),
				Check:       checkUpgradeTypeResources(client.UPGRADETYPETYPE_AUTOMATIC),
			},
			// Setting completely invalid value for upgrade_type
			{
				Config:      serverlessClusterStep(clusterName, client.PLANTYPE_BASIC, slsConfig{upgradeType: ptr(client.UpgradeTypeType("hi"))}).Config,
				ExpectError: regexp.MustCompile("Attribute serverless.upgrade_type value must be one of"),
				Check:       checkUpgradeTypeResources(client.UPGRADETYPETYPE_AUTOMATIC),
			},
			// Basic clusters can also accept a value of AUTOMATIC.
			{
				Config: serverlessClusterStep(clusterName, client.PLANTYPE_BASIC, slsConfig{upgradeType: ptr(client.UPGRADETYPETYPE_AUTOMATIC)}).Config,
				Check:  checkUpgradeTypeResources(client.UPGRADETYPETYPE_AUTOMATIC),
			},
			// Destroy the cluster so we can create it again in the next step
			{
				Config:  " ",
				Destroy: true,
			},
			// Basic clusters can also be created with a value of AUTOMATIC
			{
				Config: serverlessClusterStep(clusterName, client.PLANTYPE_BASIC, slsConfig{upgradeType: ptr(client.UPGRADETYPETYPE_AUTOMATIC)}).Config,
				Check:  checkUpgradeTypeResources(client.UPGRADETYPETYPE_AUTOMATIC),
			},
		},
	})
}

// TestAccServerlessWithEmptyIpAllowlist is an acceptance test focused only on
// testing with_empty_ip_allowlist. It will be skipped if TF_ACC isn't set.
func TestAccServerlessWithEmptyIpAllowlist(t *testing.T) {
	accTestSetup(t)
	clusterName := fmt.Sprintf("%s-serverless-%s", tfTestPrefix, GenerateRandomString(2))
	resource.Test(t, resource.TestCase{
		IsUnitTest:               false,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: serverlessClusterStep(clusterName, client.PLANTYPE_BASIC, slsConfig{
					withEmptyIpAllowlist: ptr(true),
				}).Config,
				Check: resource.TestCheckResourceAttr(
					serverlessResourceName, "serverless.with_empty_ip_allowlist", "true",
				),
			},
			{
				Config: serverlessClusterStep(clusterName, client.PLANTYPE_BASIC, slsConfig{}).Config,
				Check: resource.TestCheckResourceAttr(
					serverlessResourceName, "serverless.with_empty_ip_allowlist", "true",
				),
			},
			{
				Config:  " ",
				Destroy: true,
			},
			{
				Config: serverlessClusterStep(clusterName, client.PLANTYPE_BASIC, slsConfig{}).Config,
				Check: resource.TestCheckNoResourceAttr(
					serverlessResourceName, "serverless.with_empty_ip_allowlist",
				),
			},
		},
	})
}

// Shared Test objects
var initialBackupConfig = &client.BackupConfiguration{
	Enabled:          true,
	FrequencyMinutes: 60,
	RetentionDays:    30,
}

var initialSecuritySettings = &client.ClusterSecuritySettings{
	TlsPolicy: client.TLSPOLICYTYPE_DEFAULT,
}

var initialBackupConfigDisabled = &client.BackupConfiguration{
	Enabled:          false,
	FrequencyMinutes: initialBackupConfig.FrequencyMinutes,
	RetentionDays:    initialBackupConfig.RetentionDays,
}

var updatedBackupConfig = &client.BackupConfiguration{
	Enabled:          true,
	RetentionDays:    7,
	FrequencyMinutes: 5,
}

var secondUpdatedBackupConfig = &client.BackupConfiguration{
	Enabled:          updatedBackupConfig.Enabled,
	RetentionDays:    updatedBackupConfig.RetentionDays,
	FrequencyMinutes: 1440,
}

// TestAccClusterWithBackupConfig is an acceptance test focused only on testing
// the backup_config parameter. It will be skipped if TF_ACC isn't set.
func TestAccClusterWithBackupConfig(t *testing.T) {
	accTestSetup(t)
	clusterName := fmt.Sprintf("%s-serverless-%s", tfTestPrefix, GenerateRandomString(2))
	testClusterWithBackupConfig(t, clusterName, false /* useMock */)
}

// TestIntegrationClusterWithBackupConfig is an integration test focused only on
// testing the backup_config parameter.
func TestIntegrationClusterWithBackupConfig(t *testing.T) {
	clusterName := fmt.Sprintf("%s-serverless-%s", tfTestPrefix, GenerateRandomString(2))
	clusterID := uuid.Nil.String()
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	cluster := client.Cluster{
		Id:               uuid.Nil.String(),
		Name:             clusterName,
		CockroachVersion: latestClusterPatchVersion,
		CloudProvider:    "GCP",
		State:            "CREATED",
		Plan:             ptr(client.PLANTYPE_STANDARD),
		Config: client.ClusterConfig{
			Serverless: &client.ServerlessClusterConfig{
				UpgradeType: client.UPGRADETYPETYPE_AUTOMATIC,
				UsageLimits: &client.UsageLimits{
					ProvisionedVirtualCpus: ptr(int64(2)),
				},
				RoutingId: "routing-id",
			},
		},
		Regions: []client.Region{
			{
				Name: testRegion,
			},
		},
	}

	expectUpdateSequence := func(update *client.UpdateBackupConfigurationSpec, before, after *client.BackupConfiguration) {
		// Pre-update read
		s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).Return(before, httpOk, nil)
		// Actual update
		s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).Return(&cluster, httpOk, nil)
		s.EXPECT().UpdateBackupConfiguration(gomock.Any(), clusterID, update).Return(after, httpOk, nil)
		// checkBackupConfig
		s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).Return(after, httpOk, nil)
		// post update read
		s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).Return(after, httpOk, nil)
	}

	expectStateMatchesServerSequence := func(backupConfig *client.BackupConfiguration) {
		s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).Return(backupConfig, httpOk, nil).Times(3)
	}

	expectErrorSequence := func(update *client.UpdateBackupConfigurationSpec, before *client.BackupConfiguration, err error) {
		// Pre-update read
		s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).Return(before, httpOk, nil)
		// Actual update
		s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).Return(&cluster, httpOk, nil)
		s.EXPECT().UpdateBackupConfiguration(gomock.Any(), clusterID, update).Return(before, httpFail, err)
	}

	// Our cluster never changes so to avoid complexity, we'll just return it
	// as many times as its asked for.
	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&cluster, httpOk, nil).AnyTimes()

	// Step: a cluster without a backup config block still has a default config
	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).Return(&cluster, nil, nil)
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).Return(initialBackupConfig, httpOk, nil).Times(3)

	// Step: a backup config with an empty block
	expectStateMatchesServerSequence(initialBackupConfig)

	// Step: a backup config with just the enabled field
	expectStateMatchesServerSequence(initialBackupConfig)

	// Step: disabling backups without specifying any other fields
	expectUpdateSequence(&client.UpdateBackupConfigurationSpec{
		Enabled: ptr(false),
	}, initialBackupConfig, initialBackupConfigDisabled)

	// Step: reenable passing in the default values
	expectUpdateSequence(&client.UpdateBackupConfigurationSpec{
		Enabled: ptr(true),
	}, initialBackupConfigDisabled, initialBackupConfig)

	// Step: update frequency and retention
	expectUpdateSequence(&client.UpdateBackupConfigurationSpec{
		RetentionDays:    ptr(updatedBackupConfig.RetentionDays),
		FrequencyMinutes: ptr(updatedBackupConfig.FrequencyMinutes),
	}, initialBackupConfig, updatedBackupConfig)

	// Step: error case: invalid retention_days
	expectErrorSequence(&client.UpdateBackupConfigurationSpec{
		RetentionDays: ptr(int32(12345)),
	}, updatedBackupConfig, fmt.Errorf("retention_days must be one of []"))

	// Step: error case: invalid frequency_minutes
	expectErrorSequence(&client.UpdateBackupConfigurationSpec{
		FrequencyMinutes: ptr(int32(12345)),
	}, updatedBackupConfig, fmt.Errorf("frequency_minutes must be one of []"))

	// Step: remove the backup configuration block, cluster still has the last one that was set
	expectStateMatchesServerSequence(updatedBackupConfig)

	// Step: destroy cluster in prep for next step
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).Return(initialBackupConfig, httpOk, nil)
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID)

	// Step: test setting backup config values during the create
	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).Return(&cluster, nil, nil)
	s.EXPECT().UpdateBackupConfiguration(gomock.Any(), clusterID, &client.UpdateBackupConfigurationSpec{
		Enabled:          ptr(true),
		FrequencyMinutes: ptr(int32(secondUpdatedBackupConfig.FrequencyMinutes)),
		RetentionDays:    ptr(int32(secondUpdatedBackupConfig.RetentionDays)),
	}).Return(secondUpdatedBackupConfig, httpOk, nil)
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).Return(secondUpdatedBackupConfig, httpOk, nil)

	// Delete phase
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).Return(secondUpdatedBackupConfig, httpOk, nil)
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID)

	testClusterWithBackupConfig(t, clusterName, true /* useMock */)
}

func testClusterWithBackupConfig(t *testing.T, clusterName string, useMock bool) {
	resource.Test(t, resource.TestCase{
		IsUnitTest:               useMock,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				PreConfig: func() {
					traceMessageStep("a cluster without a backup config block still has a default config")
				},
				Config: getTestClusterWithBackupConfig(clusterName, backupCreateConfig{
					includeBackupConfig: false,
				}),
				Check: checkBackupConfig(serverlessResourceName, initialBackupConfig),
			},
			{
				PreConfig: func() {
					traceMessageStep("a backup config with an empty block")
				},
				Config: getTestClusterWithBackupConfig(clusterName, backupCreateConfig{
					includeBackupConfig: true,
				}),
				Check: checkBackupConfig(serverlessResourceName, initialBackupConfig),
			},
			{
				PreConfig: func() {
					traceMessageStep("a backup config with just the enabled field")
				},
				Config: getTestClusterWithBackupConfig(clusterName, backupCreateConfig{
					includeBackupConfig: true,
					enabled:             ptr(true),
				}),
				Check: checkBackupConfig(serverlessResourceName, initialBackupConfig),
			},
			{
				PreConfig: func() {
					traceMessageStep("disabling backups without specifying any other fields")
				},
				Config: getTestClusterWithBackupConfig(clusterName, backupCreateConfig{
					includeBackupConfig: true,
					enabled:             ptr(false),
				}),
				Check: checkBackupConfig(serverlessResourceName, initialBackupConfigDisabled),
			},
			{
				PreConfig: func() {
					traceMessageStep("reenable passing in the default values")
				},
				Config: getTestClusterWithBackupConfig(clusterName, backupCreateConfig{
					includeBackupConfig: true,
					enabled:             ptr(true),
					retention:           ptr(initialBackupConfig.RetentionDays),
					frequency:           ptr(initialBackupConfig.FrequencyMinutes),
				}),
				Check: checkBackupConfig(serverlessResourceName, initialBackupConfig),
			},
			{
				PreConfig: func() {
					traceMessageStep("update frequency and retention")
				},
				Config: getTestClusterWithBackupConfig(clusterName, backupCreateConfig{
					includeBackupConfig: true,
					enabled:             ptr(true),
					retention:           ptr(updatedBackupConfig.RetentionDays),
					frequency:           ptr(updatedBackupConfig.FrequencyMinutes),
				}),
				Check: checkBackupConfig(serverlessResourceName, updatedBackupConfig),
			},
			{
				PreConfig: func() {
					traceMessageStep("error case: invalid retention_days")
				},
				Config: getTestClusterWithBackupConfig(clusterName, backupCreateConfig{
					includeBackupConfig: true,
					enabled:             ptr(true),
					retention:           ptr(int32(12345)),
				}),
				Check: checkBackupConfig(serverlessResourceName, updatedBackupConfig),
				// Setting single line mode because error is broken across lines.
				ExpectError: regexp.MustCompile(`(?s)retention_days.*must.*be.*one.*of`),
			},
			{
				PreConfig: func() {
					traceMessageStep("error case: invalid frequency_minutes")
				},
				Config: getTestClusterWithBackupConfig(clusterName, backupCreateConfig{
					includeBackupConfig: true,
					enabled:             ptr(true),
					frequency:           ptr(int32(12345)),
				}),
				Check: checkBackupConfig(serverlessResourceName, updatedBackupConfig),
				// Setting single line mode because error is broken across lines.
				ExpectError: regexp.MustCompile(`(?s)frequency_minutes.*must.*be.*one.*of`),
			},
			{
				PreConfig: func() {
					traceMessageStep("remove the backup configuration block, cluster still has the last one that was set")
				},
				Config: getTestClusterWithBackupConfig(clusterName, backupCreateConfig{
					includeBackupConfig: false,
				}),
				Check: checkBackupConfig(serverlessResourceName, updatedBackupConfig),
			},
			{
				PreConfig: func() {
					traceMessageStep("destroy cluster in prep for next step")
				},
				Config:  " ",
				Destroy: true,
			},
			{
				PreConfig: func() {
					traceMessageStep("test setting backup config values during the create")
				},
				Config: getTestClusterWithBackupConfig(clusterName, backupCreateConfig{
					includeBackupConfig: true,
					enabled:             ptr(true),
					frequency:           ptr(secondUpdatedBackupConfig.FrequencyMinutes),
					retention:           ptr(secondUpdatedBackupConfig.RetentionDays),
				}),
				Check: resource.ComposeTestCheckFunc(
					checkBackupConfig(serverlessResourceName, secondUpdatedBackupConfig),
					traceEndOfPlan(),
				),
			},
		},
	})
}

func checkBackupConfig(
	clusterResourceName string, expected *client.BackupConfiguration,
) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		p := testAccProvider.(*provider)
		p.service = NewService(cl)

		clusterRs, ok := s.RootModule().Resources[clusterResourceName]
		if !ok {
			return fmt.Errorf("not found: %s", clusterResourceName)
		}

		clusterID := clusterRs.Primary.Attributes["id"]

		traceAPICall("GetBackupConfiguration")
		resp, _, err := p.service.GetBackupConfiguration(context.TODO(), clusterID)
		if err != nil {
			return fmt.Errorf("unexpected error during config lookup: %w", err)
		}

		if *resp != *expected {
			return fmt.Errorf("expected backup configuration did not match actual. expected: %v, actual %v", expected, resp)
		}

		return nil
	}
}

// TestAccClusterWithSecuritySettings is an acceptance test focused only on
// the security_settings attribute. Setting TLS_1_3_ONLY needs a feature flag on
// the organization, so a live or record run skips unless
// COCKROACH_TLS_POLICY_ENABLED is set. A replay needs no flag.
func TestAccClusterWithSecuritySettings(t *testing.T) {
	accTestSetup(t)
	if !replaying() && os.Getenv(CockroachTLSPolicyEnabled) == "" {
		t.Skipf("%s is not set; skipping cluster TLS policy acceptance test", CockroachTLSPolicyEnabled)
	}
	clusterName := fmt.Sprintf("%s-dedicated-%s", tfTestPrefix, GenerateRandomString(3))
	testClusterWithSecuritySettings(t, clusterName, false /* useMock */)
}

// TestIntegrationClusterWithSecuritySettings is an integration test focused
// only on the security_settings attribute.
func TestIntegrationClusterWithSecuritySettings(t *testing.T) {
	clusterName := fmt.Sprintf("%s-dedicated-%s", tfTestPrefix, GenerateRandomString(3))
	clusterID := uuid.Nil.String()
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	cluster := securitySettingsTestCluster(clusterName)
	remote := client.ClusterSecuritySettings{TlsPolicy: client.TLSPOLICYTYPE_TLS_1_3_ONLY}

	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&cluster, httpOk, nil).AnyTimes()
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().GetClusterSecuritySettings(gomock.Any(), clusterID).DoAndReturn(
		func(context.Context, string) (*client.ClusterSecuritySettings, *http.Response, error) {
			settings := remote
			return &settings, httpOk, nil
		}).AnyTimes()

	// Step: create with TLS_1_3_ONLY
	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, req *client.CreateClusterRequest) (*client.Cluster, *http.Response, error) {
			if got := req.Spec.GetSecuritySettings().TlsPolicy; got == nil || *got != client.TLSPOLICYTYPE_TLS_1_3_ONLY {
				t.Errorf("expected CreateCluster to request TLS_1_3_ONLY, got %v", got)
			}
			return &cluster, nil, nil
		})

	// Steps: relax to DEFAULT, then tighten back to TLS_1_3_ONLY. Relaxing
	// patches before UpdateCluster and tightening patches after it, so
	// UpdateCluster only ever runs while the policy is DEFAULT. Removing the
	// block in between sends nothing.
	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).DoAndReturn(
		func(context.Context, string, *client.UpdateClusterSpecification) (*client.Cluster, *http.Response, error) {
			if remote.TlsPolicy != client.TLSPOLICYTYPE_DEFAULT {
				t.Errorf("UpdateCluster ran while tls_policy was %s", remote.TlsPolicy)
			}
			return &cluster, httpOk, nil
		}).Times(2)
	for _, policy := range []client.TLSPolicyType{client.TLSPOLICYTYPE_DEFAULT, client.TLSPOLICYTYPE_TLS_1_3_ONLY} {
		s.EXPECT().UpdateClusterSecuritySettings(gomock.Any(), clusterID,
			&client.ClusterSecuritySettingsUpdate{TlsPolicy: ptr(policy)}).DoAndReturn(
			func(context.Context, string, *client.ClusterSecuritySettingsUpdate) (*client.ClusterSecuritySettings, *http.Response, error) {
				remote.TlsPolicy = policy
				return &client.ClusterSecuritySettings{TlsPolicy: policy}, httpOk, nil
			})
	}

	s.EXPECT().DeleteCluster(gomock.Any(), clusterID)

	testClusterWithSecuritySettings(t, clusterName, true /* useMock */)
}

func testClusterWithSecuritySettings(t *testing.T, clusterName string, useMock bool) {
	const (
		resourceName   = "cockroach_cluster.test"
		dataSourceName = "data.cockroach_cluster.test"
	)
	resource.Test(t, resource.TestCase{
		IsUnitTest:               useMock,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				PreConfig: func() {
					traceMessageStep("create with TLS_1_3_ONLY")
				},
				Config: getTestClusterWithSecuritySettings(clusterName, "TLS_1_3_ONLY"),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(resourceName, "security_settings.tls_policy", "TLS_1_3_ONLY"),
					resource.TestCheckResourceAttr(dataSourceName, "security_settings.tls_policy", "TLS_1_3_ONLY"),
				),
			},
			{
				PreConfig: func() {
					traceMessageStep("relax to DEFAULT")
				},
				Config: getTestClusterWithSecuritySettings(clusterName, "DEFAULT"),
				Check:  resource.TestCheckResourceAttr(resourceName, "security_settings.tls_policy", "DEFAULT"),
			},
			{
				PreConfig: func() {
					traceMessageStep("remove the block, cluster keeps DEFAULT")
				},
				Config: getTestClusterWithSecuritySettings(clusterName, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: resource.TestCheckResourceAttr(resourceName, "security_settings.tls_policy", "DEFAULT"),
			},
			{
				PreConfig: func() {
					traceMessageStep("tighten to TLS_1_3_ONLY")
				},
				Config: getTestClusterWithSecuritySettings(clusterName, "TLS_1_3_ONLY"),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(resourceName, "security_settings.tls_policy", "TLS_1_3_ONLY"),
					traceEndOfPlan(),
				),
			},
			{
				PreConfig: func() {
					traceMessageStep("test import")
				},
				ResourceName:      resourceName,
				ImportState:       true,
				ImportStateVerify: true,
				// Import has no plan to compare against, so it surfaces the
				// per-region machine type and vCPU count a real cluster reports.
				// A cluster sized through the cluster-wide dedicated block leaves
				// them null. See CC-37253.
				ImportStateVerifyIgnore: []string{
					"regions.0.machine_type",
					"regions.0.num_virtual_cpus",
				},
			},
		},
	})
}

// TestIntegrationClusterSecuritySettingsDrift verifies that a TLS policy
// changed outside Terraform shows up as a diff.
func TestIntegrationClusterSecuritySettingsDrift(t *testing.T) {
	clusterName := fmt.Sprintf("%s-dedicated-%s", tfTestPrefix, GenerateRandomString(3))
	clusterID := uuid.Nil.String()
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	cluster := securitySettingsTestCluster(clusterName)
	remote := client.ClusterSecuritySettings{TlsPolicy: client.TLSPOLICYTYPE_DEFAULT}

	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).Return(&cluster, nil, nil)
	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&cluster, httpOk, nil).AnyTimes()
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().GetClusterSecuritySettings(gomock.Any(), clusterID).DoAndReturn(
		func(context.Context, string) (*client.ClusterSecuritySettings, *http.Response, error) {
			settings := remote
			return &settings, httpOk, nil
		}).AnyTimes()
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID)

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: getTestClusterWithSecuritySettings(clusterName, "DEFAULT"),
				Check:  resource.TestCheckResourceAttr("cockroach_cluster.test", "security_settings.tls_policy", "DEFAULT"),
			},
			{
				PreConfig: func() {
					remote.TlsPolicy = client.TLSPOLICYTYPE_TLS_1_3_ONLY
				},
				Config:             getTestClusterWithSecuritySettings(clusterName, "DEFAULT"),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

func TestIntegrationClusterSecuritySettingsConfigValidation(t *testing.T) {
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	for _, tc := range []struct {
		name        string
		config      string
		expectError *regexp.Regexp
	}{
		{
			name: "serverless",
			config: `
resource "cockroach_cluster" "test" {
    name              = "security-settings-validation"
    cloud_provider    = "GCP"
    serverless        = {}
    regions           = [{ name = "` + testRegion + `" }]
    security_settings = { tls_policy = "DEFAULT" }
}
`,
			expectError: regexp.MustCompile(`(?s)Invalid Attribute Combination`),
		},
		{
			name: "host",
			config: `
resource "cockroach_cluster" "test" {
    name              = "security-settings-validation"
    cloud_provider    = "GCP"
    edition           = "MISSION_CRITICAL"
    host              = { num_virtual_cpus = 4, storage_gib = 15 }
    regions           = [{ name = "` + testRegion + `", node_count = 3 }]
    security_settings = { tls_policy = "DEFAULT" }
}
`,
			expectError: regexp.MustCompile(`(?s)Invalid Attribute Combination`),
		},
		{
			name:        "invalid tls_policy",
			config:      getTestClusterWithSecuritySettings("security-settings-validation", "TLS_1_2"),
			expectError: regexp.MustCompile(`(?s)value must be one of`),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			s := mock_client.NewMockService(ctrl)
			defer HookGlobal(&NewService, func(c *client.Client) client.Service {
				return s
			})()

			resource.Test(t, resource.TestCase{
				IsUnitTest:               true,
				PreCheck:                 func() { testAccPreCheck(t) },
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{
					{
						Config:      tc.config,
						ExpectError: tc.expectError,
					},
				},
			})
		})
	}
}

// securitySettingsFake serves one dedicated cluster and its security settings
// from memory, and logs the calls that change them so tests can check order.
type securitySettingsFake struct {
	t         *testing.T
	cluster   client.Cluster
	policy    client.TLSPolicyType
	createReq *client.CreateClusterRequest
	calls     []string
	// restartPolls is how many GetCluster calls after each PATCH report the
	// cluster as locked by the rolling restart.
	restartPolls int
	lockedPolls  int
	// failGets makes the next failGets GETs of the security settings fail.
	failGets  int
	failPatch bool
	// failWait makes the polls during the rolling restart fail.
	failWait bool
	// restartKeepsState reports the rolling restart only through the operation
	// status, leaving the cluster's state CREATED.
	restartKeepsState bool
}

func newSecuritySettingsFake(
	t *testing.T, clusterName string, policy client.TLSPolicyType,
) *securitySettingsFake {
	if os.Getenv(CockroachAPIKey) == "" {
		t.Setenv(CockroachAPIKey, "fake")
	}
	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	t.Cleanup(HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	}))

	f := &securitySettingsFake{t: t, cluster: securitySettingsTestCluster(clusterName), policy: policy}
	id := f.cluster.Id
	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, req *client.CreateClusterRequest) (*client.Cluster, *http.Response, error) {
			f.createReq = req
			c := f.cluster
			return &c, httpOk, nil
		})
	s.EXPECT().GetCluster(gomock.Any(), id).DoAndReturn(f.getCluster).AnyTimes()
	s.EXPECT().GetBackupConfiguration(gomock.Any(), id).Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().GetClusterSecuritySettings(gomock.Any(), id).DoAndReturn(
		func(context.Context, string) (*client.ClusterSecuritySettings, *http.Response, error) {
			if f.failGets > 0 {
				f.failGets--
				return nil, &http.Response{StatusCode: http.StatusInternalServerError}, errors.New("security settings unavailable")
			}
			return &client.ClusterSecuritySettings{TlsPolicy: f.policy}, httpOk, nil
		}).AnyTimes()
	s.EXPECT().UpdateClusterSecuritySettings(gomock.Any(), id, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, req *client.ClusterSecuritySettingsUpdate) (*client.ClusterSecuritySettings, *http.Response, error) {
			f.calls = append(f.calls, "patch "+string(*req.TlsPolicy))
			if f.lockedPolls > 0 {
				t.Errorf("UpdateClusterSecuritySettings ran during a rolling restart")
			}
			if f.failPatch {
				return nil, &http.Response{StatusCode: http.StatusBadRequest}, errors.New("tls policy rejected")
			}
			f.policy = *req.TlsPolicy
			f.lockedPolls = f.restartPolls
			return &client.ClusterSecuritySettings{TlsPolicy: f.policy}, httpOk, nil
		}).AnyTimes()
	s.EXPECT().UpdateCluster(gomock.Any(), id, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, spec *client.UpdateClusterSpecification) (*client.Cluster, *http.Response, error) {
			if f.lockedPolls > 0 {
				t.Errorf("UpdateCluster ran during a rolling restart")
			}
			if spec.CockroachVersion != nil {
				f.calls = append(f.calls, "upgrade "+*spec.CockroachVersion)
				f.cluster.CockroachVersion = *spec.CockroachVersion + ".0"
				f.cluster.UpgradeStatus = client.CLUSTERUPGRADESTATUSTYPE_PENDING_FINALIZATION
			} else {
				f.calls = append(f.calls, "update")
			}
			c := f.cluster
			return &c, httpOk, nil
		}).AnyTimes()
	s.EXPECT().DeleteCluster(gomock.Any(), id)
	return f
}

func (f *securitySettingsFake) getCluster(
	context.Context, string,
) (*client.Cluster, *http.Response, error) {
	c := f.cluster
	if f.lockedPolls > 0 {
		f.lockedPolls--
		if f.failWait {
			return nil, &http.Response{StatusCode: http.StatusBadRequest}, errors.New("cluster unavailable")
		}
		if !f.restartKeepsState {
			c.State = client.CLUSTERSTATETYPE_LOCKED
		}
		c.OperationStatus = client.CLUSTERSTATUSTYPE_SECURITY_SETTINGS_UPDATE_RUNNING
	}
	return &c, httpOk, nil
}

// checkCalls checks the calls that changed the cluster since the last check.
func (f *securitySettingsFake) checkCalls(want ...string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		got := f.calls
		f.calls = nil
		if !slices.Equal(got, want) {
			return fmt.Errorf("expected calls %q, got %q", want, got)
		}
		return nil
	}
}

func (f *securitySettingsFake) test(steps ...resource.TestStep) {
	resource.Test(f.t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(f.t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps:                    steps,
	})
}

// TestIntegrationClusterSecuritySettingsCreateWithoutBlock verifies that a
// dedicated cluster created without a policy, with the block left out or
// empty, sends none and records the cluster's own.
func TestIntegrationClusterSecuritySettingsCreateWithoutBlock(t *testing.T) {
	clusterName := fmt.Sprintf("%s-dedicated-%s", tfTestPrefix, GenerateRandomString(3))
	for name, config := range map[string]string{
		"block omitted": getTestClusterWithSecuritySettings(clusterName, ""),
		"empty block":   emptySecuritySettingsConfig(clusterName),
	} {
		t.Run(name, func(t *testing.T) {
			f := newSecuritySettingsFake(t, clusterName, client.TLSPOLICYTYPE_DEFAULT)
			f.test(resource.TestStep{
				Config: config,
				Check: resource.ComposeTestCheckFunc(
					func(*terraform.State) error {
						if f.createReq.Spec.SecuritySettings != nil {
							return fmt.Errorf("expected no security settings in the create request, got %v",
								f.createReq.Spec.SecuritySettings)
						}
						return nil
					},
					resource.TestCheckResourceAttr("cockroach_cluster.test", "security_settings.tls_policy", "DEFAULT"),
					resource.TestCheckResourceAttr("data.cockroach_cluster.test", "security_settings.tls_policy", "DEFAULT"),
					f.checkCalls(),
				),
			})
		})
	}
}

// emptySecuritySettingsConfig is the test cluster with security_settings = {}.
func emptySecuritySettingsConfig(clusterName string) string {
	return strings.Replace(getTestClusterWithSecuritySettings(clusterName, "DEFAULT"),
		`security_settings = { tls_policy = "DEFAULT" }`, `security_settings = {}`, 1)
}

// TestIntegrationClusterSecuritySettingsWaitsForRestart verifies that each
// policy change waits out the rolling restart it starts before moving on.
func TestIntegrationClusterSecuritySettingsWaitsForRestart(t *testing.T) {
	clusterName := fmt.Sprintf("%s-dedicated-%s", tfTestPrefix, GenerateRandomString(3))
	for name, keepsState := range map[string]bool{
		"cluster locked":            false,
		"only the operation status": true,
	} {
		t.Run(name, func(t *testing.T) {
			testSecuritySettingsWaitsForRestart(t, clusterName, keepsState)
		})
	}
}

func testSecuritySettingsWaitsForRestart(t *testing.T, clusterName string, restartKeepsState bool) {
	f := newSecuritySettingsFake(t, clusterName, client.TLSPOLICYTYPE_TLS_1_3_ONLY)
	f.restartPolls = 3
	f.restartKeepsState = restartKeepsState
	restartDone := func(*terraform.State) error {
		if f.lockedPolls != 0 {
			return fmt.Errorf("apply finished with %d restart polls left", f.lockedPolls)
		}
		return nil
	}
	f.test(
		resource.TestStep{
			Config: getTestClusterWithSecuritySettings(clusterName, "TLS_1_3_ONLY"),
			Check:  f.checkCalls(),
		},
		// The fake fails the test if UpdateCluster runs before the restart ends.
		resource.TestStep{
			Config: getTestClusterWithSecuritySettings(clusterName, "DEFAULT"),
			Check: resource.ComposeTestCheckFunc(
				f.checkCalls("patch DEFAULT", "update"),
				restartDone,
			),
		},
		resource.TestStep{
			Config: getTestClusterWithSecuritySettings(clusterName, "TLS_1_3_ONLY"),
			Check: resource.ComposeTestCheckFunc(
				f.checkCalls("update", "patch TLS_1_3_ONLY"),
				restartDone,
				resource.TestCheckResourceAttr("cockroach_cluster.test", "state", string(client.CLUSTERSTATETYPE_CREATED)),
				resource.TestCheckResourceAttr("cockroach_cluster.test", "security_settings.tls_policy", "TLS_1_3_ONLY"),
			),
		},
	)
}

// TestIntegrationClusterSecuritySettingsWithVersionChange verifies how a
// policy change combines with a version change: relaxing in the same apply
// goes before the version change, and tightening is refused at plan time
// with a version change or while an upgrade awaits finalization.
func TestIntegrationClusterSecuritySettingsWithVersionChange(t *testing.T) {
	clusterName := fmt.Sprintf("%s-dedicated-%s", tfTestPrefix, GenerateRandomString(3))
	f := newSecuritySettingsFake(t, clusterName, client.TLSPOLICYTYPE_TLS_1_3_ONLY)
	f.cluster.CockroachVersion = latestClusterPatchVersion
	refused := regexp.MustCompile(`Cannot set TLS_1_3_ONLY during a major version upgrade`)
	f.test(
		resource.TestStep{
			Config: getTestClusterWithVersionAndSecuritySettings(clusterName, latestClusterMajorVersion, "TLS_1_3_ONLY"),
			Check:  f.checkCalls(),
		},
		resource.TestStep{
			Config: getTestClusterWithVersionAndSecuritySettings(clusterName, minSupportedClusterMajorVersion, "DEFAULT"),
			Check: resource.ComposeTestCheckFunc(
				f.checkCalls("patch DEFAULT", "upgrade "+minSupportedClusterMajorVersion, "update"),
				resource.TestCheckResourceAttr("cockroach_cluster.test", "cockroach_version", minSupportedClusterMajorVersion),
			),
		},
		resource.TestStep{
			PreConfig:   func() { f.cluster.UpgradeStatus = client.CLUSTERUPGRADESTATUSTYPE_FINALIZED },
			Config:      getTestClusterWithVersionAndSecuritySettings(clusterName, latestClusterMajorVersion, "TLS_1_3_ONLY"),
			ExpectError: refused,
		},
		// A version that is unknown at plan time may be a change, so it is
		// refused too, even though it would resolve to the current version.
		resource.TestStep{
			Config: strings.Replace(
				getTestClusterWithVersionAndSecuritySettings(clusterName, minSupportedClusterMajorVersion, "TLS_1_3_ONLY"),
				fmt.Sprintf(`cockroach_version = "%s"`, minSupportedClusterMajorVersion),
				"cockroach_version = terraform_data.version.output", 1) + fmt.Sprintf(`
resource "terraform_data" "version" {
    input = "%s"
}
`, minSupportedClusterMajorVersion),
			ExpectError: refused,
		},
		resource.TestStep{
			Config: getTestClusterWithVersionAndSecuritySettings(clusterName, latestClusterMajorVersion, "DEFAULT"),
			Check: resource.ComposeTestCheckFunc(
				f.checkCalls("upgrade "+latestClusterMajorVersion, "update"),
				resource.TestCheckResourceAttr("cockroach_cluster.test", "upgrade_status",
					string(client.CLUSTERUPGRADESTATUSTYPE_PENDING_FINALIZATION)),
			),
		},
		resource.TestStep{
			Config:      getTestClusterWithVersionAndSecuritySettings(clusterName, latestClusterMajorVersion, "TLS_1_3_ONLY"),
			ExpectError: refused,
		},
		resource.TestStep{
			PreConfig: func() { f.cluster.UpgradeStatus = client.CLUSTERUPGRADESTATUSTYPE_FINALIZED },
			Config:    getTestClusterWithVersionAndSecuritySettings(clusterName, latestClusterMajorVersion, "TLS_1_3_ONLY"),
			Check: resource.ComposeTestCheckFunc(
				f.checkCalls("update", "patch TLS_1_3_ONLY"),
				resource.TestCheckResourceAttr("cockroach_cluster.test", "security_settings.tls_policy", "TLS_1_3_ONLY"),
			),
		},
	)
}

// TestIntegrationClusterSecuritySettingsMissionCritical verifies that a
// Mission Critical dedicated cluster in a Continuum organization, configured
// through edition rather than plan, sets and changes its TLS policy.
func TestIntegrationClusterSecuritySettingsMissionCritical(t *testing.T) {
	clusterName := fmt.Sprintf("%s-mc-%s", tfTestPrefix, GenerateRandomString(3))
	f := newSecuritySettingsFake(t, clusterName, client.TLSPOLICYTYPE_TLS_1_3_ONLY)
	f.cluster = editionCluster(clusterName, client.EDITIONTYPE_MISSION_CRITICAL)
	config := func(tlsPolicy string) string {
		securitySettings := ""
		if tlsPolicy != "" {
			securitySettings = fmt.Sprintf(`security_settings = { tls_policy = "%s" }`, tlsPolicy)
		}
		return fmt.Sprintf(`
resource "cockroach_cluster" "test" {
    name           = "%s"
    cloud_provider = "GCP"
    edition        = "MISSION_CRITICAL"
    dedicated = {
        machine_type = "n2-standard-2"
        storage_gib  = 15
    }
    regions = [{
        name       = "%s"
        node_count = 1
    }]
    %s
}
`, clusterName, testRegion, securitySettings)
	}
	f.test(
		resource.TestStep{
			Config: config("TLS_1_3_ONLY"),
			Check: resource.ComposeTestCheckFunc(
				func(*terraform.State) error {
					if got := f.createReq.Spec.GetSecuritySettings().TlsPolicy; got == nil || *got != client.TLSPOLICYTYPE_TLS_1_3_ONLY {
						return fmt.Errorf("expected CreateCluster to request TLS_1_3_ONLY, got %v", got)
					}
					return nil
				},
				resource.TestCheckResourceAttr("cockroach_cluster.test", "edition", "MISSION_CRITICAL"),
				resource.TestCheckResourceAttr("cockroach_cluster.test", "security_settings.tls_policy", "TLS_1_3_ONLY"),
				f.checkCalls(),
			),
		},
		resource.TestStep{
			Config: config("DEFAULT"),
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr("cockroach_cluster.test", "security_settings.tls_policy", "DEFAULT"),
				f.checkCalls("patch DEFAULT", "update"),
			),
		},
		resource.TestStep{
			Config: config(""),
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
			},
		},
	)
}

// TestIntegrationClusterSecuritySettingsAPIErrors verifies that failed calls to
// the security settings API fail the operation with the API's message.
func TestIntegrationClusterSecuritySettingsAPIErrors(t *testing.T) {
	clusterName := fmt.Sprintf("%s-dedicated-%s", tfTestPrefix, GenerateRandomString(3))
	defaultConfig := getTestClusterWithSecuritySettings(clusterName, "DEFAULT")
	strictConfig := getTestClusterWithSecuritySettings(clusterName, "TLS_1_3_ONLY")

	// A failed read after create only warns, so the new cluster isn't tainted
	// and replaced: the next plan is empty and CreateCluster, which the fake
	// expects once, isn't called again.
	for name, config := range map[string]string{
		"get fails after create":                  defaultConfig,
		"get fails after create without a block":  getTestClusterWithSecuritySettings(clusterName, ""),
		"get fails after create with empty block": emptySecuritySettingsConfig(clusterName),
	} {
		t.Run(name, func(t *testing.T) {
			f := newSecuritySettingsFake(t, clusterName, client.TLSPOLICYTYPE_DEFAULT)
			f.failGets = 1
			f.test(
				resource.TestStep{Config: config},
				resource.TestStep{
					Config: config,
					ConfigPlanChecks: resource.ConfigPlanChecks{
						PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
					},
					Check: resource.TestCheckResourceAttr("cockroach_cluster.test", "security_settings.tls_policy", "DEFAULT"),
				},
			)
		})
	}

	t.Run("get fails on refresh", func(t *testing.T) {
		f := newSecuritySettingsFake(t, clusterName, client.TLSPOLICYTYPE_DEFAULT)
		f.test(
			resource.TestStep{Config: defaultConfig},
			resource.TestStep{
				PreConfig:   func() { f.failGets = 1 },
				Config:      defaultConfig,
				ExpectError: regexp.MustCompile(`Could not get security settings: security settings unavailable`),
			},
		)
	})

	t.Run("patch fails", func(t *testing.T) {
		f := newSecuritySettingsFake(t, clusterName, client.TLSPOLICYTYPE_DEFAULT)
		f.test(
			resource.TestStep{Config: defaultConfig},
			resource.TestStep{
				PreConfig:   func() { f.failPatch = true },
				Config:      strictConfig,
				ExpectError: regexp.MustCompile(`Error updating security settings`),
			},
		)
	})

	t.Run("restart fails", func(t *testing.T) {
		f := newSecuritySettingsFake(t, clusterName, client.TLSPOLICYTYPE_DEFAULT)
		f.restartPolls = 1
		f.failWait = true
		f.test(
			resource.TestStep{Config: defaultConfig},
			resource.TestStep{
				Config:      strictConfig,
				ExpectError: regexp.MustCompile(`Security settings update failed`),
			},
		)
	})

	t.Run("data source get fails", func(t *testing.T) {
		if os.Getenv(CockroachAPIKey) == "" {
			os.Setenv(CockroachAPIKey, "fake")
		}
		ctrl := gomock.NewController(t)
		s := mock_client.NewMockService(ctrl)
		defer HookGlobal(&NewService, func(c *client.Client) client.Service {
			return s
		})()
		cluster := securitySettingsTestCluster(clusterName)
		s.EXPECT().GetCluster(gomock.Any(), cluster.Id).Return(&cluster, httpOk, nil).AnyTimes()
		s.EXPECT().GetBackupConfiguration(gomock.Any(), cluster.Id).Return(initialBackupConfig, httpOk, nil).AnyTimes()
		s.EXPECT().GetClusterSecuritySettings(gomock.Any(), cluster.Id).Return(
			nil, &http.Response{StatusCode: http.StatusInternalServerError}, errors.New("security settings unavailable"))

		resource.Test(t, resource.TestCase{
			IsUnitTest:               true,
			PreCheck:                 func() { testAccPreCheck(t) },
			ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
			Steps: []resource.TestStep{{
				Config:      fmt.Sprintf(`data "cockroach_cluster" "test" { id = "%s" }`, cluster.Id),
				ExpectError: regexp.MustCompile(`Could not get security settings: security settings unavailable`),
			}},
		})
	})
}

func securitySettingsTestCluster(clusterName string) client.Cluster {
	return client.Cluster{
		Id:               uuid.Nil.String(),
		Name:             clusterName,
		CockroachVersion: latestClusterPatchVersion,
		Plan:             ptr(client.PLANTYPE_ADVANCED),
		CloudProvider:    client.CLOUDPROVIDERTYPE_GCP,
		State:            client.CLUSTERSTATETYPE_CREATED,
		Config: client.ClusterConfig{
			Dedicated: &client.DedicatedHardwareConfig{
				NumVirtualCpus: 4,
				StorageGib:     15,
				MemoryGib:      8,
			},
		},
		Regions: []client.Region{
			{
				Name:      testRegion,
				NodeCount: 1,
			},
		},
	}
}

// getTestClusterWithSecuritySettings omits cockroach_version so the cluster
// gets the latest version, which supports TLS_1_3_ONLY. An empty tlsPolicy
// omits the security_settings block.
func getTestClusterWithSecuritySettings(clusterName, tlsPolicy string) string {
	return getTestClusterWithVersionAndSecuritySettings(clusterName, "", tlsPolicy)
}

// getTestClusterWithVersionAndSecuritySettings omits cockroach_version when
// version is empty, and the security_settings block when tlsPolicy is empty.
func getTestClusterWithVersionAndSecuritySettings(clusterName, version, tlsPolicy string) string {
	securitySettings := ""
	if tlsPolicy != "" {
		securitySettings = fmt.Sprintf(`security_settings = { tls_policy = "%s" }`, tlsPolicy)
	}
	cockroachVersion := ""
	if version != "" {
		cockroachVersion = fmt.Sprintf(`cockroach_version = "%s"`, version)
	}
	return fmt.Sprintf(`
resource "cockroach_cluster" "test" {
    name           = "%s"
    cloud_provider = "GCP"
    %s
    dedicated = {
        storage_gib      = 15
        num_virtual_cpus = 4
    }
    regions = [{
        name       = "%s"
        node_count = 1
    }]
    %s
}

data "cockroach_cluster" "test" {
    id = cockroach_cluster.test.id
}
`, clusterName, cockroachVersion, testRegion, securitySettings)
}

var notFoundResourceId = "00000000-0000-0000-0000-000000000002"

// TestAccClusterWithParentID is an acceptance test focused only on testing the
// parent_id parameter. It will be skipped if TF_ACC isn't set.
func TestAccClusterWithParentID(t *testing.T) {
	accTestSetup(t)
	clusterName := fmt.Sprintf("%s-parent-c-%s", tfTestPrefix, GenerateRandomString(2))
	folderName := fmt.Sprintf("%s-parent-f-%s", tfTestPrefix, GenerateRandomString(2))
	testClusterWithParentID(t, clusterName, folderName, false /* useMock */)
}

// TestIntegrationClusterWithParentID is an integration test focused only on
// testing the parent_id parameter.
func TestIntegrationClusterWithParentID(t *testing.T) {
	clusterName := fmt.Sprintf("%s-serverless-%s", tfTestPrefix, GenerateRandomString(2))
	clusterID := uuid.Nil.String()
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	cluster := client.Cluster{
		Id:               uuid.Nil.String(),
		Name:             clusterName,
		CockroachVersion: latestClusterPatchVersion,
		CloudProvider:    "GCP",
		State:            "CREATED",
		Plan:             ptr(client.PLANTYPE_STANDARD),
		Config: client.ClusterConfig{
			Serverless: &client.ServerlessClusterConfig{
				UpgradeType: client.UPGRADETYPETYPE_AUTOMATIC,
				UsageLimits: &client.UsageLimits{
					ProvisionedVirtualCpus: ptr(int64(2)),
				},
				RoutingId: "routing-id",
			},
		},
		Regions: []client.Region{
			{
				Name: testRegion,
			},
		},
		ParentId: ptr("root"),
	}

	folder := client.FolderResource{
		Name:         "folder123",
		ResourceId:   "00000000-0000-0000-0000-000000000001",
		ParentId:     "root",
		ResourceType: client.FOLDERRESOURCETYPETYPE_FOLDER,
	}

	updatedCluster := cluster
	updatedCluster.ParentId = ptr(folder.ResourceId)

	// Step: a cluster without a backup config block still has a default config
	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).Return(&cluster, nil, nil)
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&cluster, httpOk, nil).Times(3)

	// Step: updating to explicit root is a no op
	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&cluster, httpOk, nil).Times(3)

	// Step: error case: values besides root and uuid are not allowed
	// No API calls expected

	// Step: error case: valid uuid but not found results in reasonable error
	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&cluster, httpOk, nil)
	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).Return(nil, httpFail, fmt.Errorf("invalid argument: the parent must exist"))

	// Step: move a cluster under a non-root folder
	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&cluster, httpOk, nil)
	s.EXPECT().CreateFolder(gomock.Any(), gomock.Any()).Return(&folder, httpOk, nil)
	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).Return(&updatedCluster, httpOk, nil)
	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&updatedCluster, httpOk, nil).Times(2)
	s.EXPECT().ListFolders(gomock.Any(), gomock.Any()).Return(&client.ListFoldersResponse{
		Folders: []client.FolderResource{folder},
	}, httpOk, nil)
	s.EXPECT().GetFolder(gomock.Any(), folder.ResourceId).Return(&folder, httpOk, nil)

	// Delete phase
	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&updatedCluster, httpOk, nil)
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID)
	s.EXPECT().DeleteFolder(gomock.Any(), folder.ResourceId)

	testClusterWithParentID(t, clusterName, folder.Name, true /* useMock */)
}

func testClusterWithParentID(t *testing.T, clusterName, folderName string, useMock bool) {
	resource.Test(t, resource.TestCase{
		IsUnitTest:               useMock,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				PreConfig: func() {
					traceMessageStep("a cluster without a parent_id is allowed and gets the default of root")
				},
				Config: getTestClusterWithParentFolder(clusterName, parentIDTestConfig{}),
				Check:  checkParentID(serverlessResourceName, "root"),
			},
			{
				PreConfig: func() {
					traceMessageStep("updating to explicit root is a no op")
				},
				Config: getTestClusterWithParentFolder(clusterName, parentIDTestConfig{folderID: ptr("root")}),
				Check:  checkParentID(serverlessResourceName, "root"),
			},
			{
				// Don't run error cases as the last step, or else it leave's the config in a bad state.
				PreConfig: func() {
					traceMessageStep("error case: values besides root and uuid are not allowed")
				},
				Config:      getTestClusterWithParentFolder(clusterName, parentIDTestConfig{folderID: ptr("123")}),
				Check:       checkParentID(serverlessResourceName, "root"),
				ExpectError: regexp.MustCompile(`Attribute parent_id value must be a UUID or the string "root", got:`),
			},
			{
				// Don't run error cases as the last step, or else it leave's the config in a bad state.
				PreConfig: func() {
					traceMessageStep("error case: valid uuid but not found results in reasonable error")
				},
				Config:      getTestClusterWithParentFolder(clusterName, parentIDTestConfig{folderID: &notFoundResourceId}),
				Check:       checkParentID(serverlessResourceName, "root"),
				ExpectError: regexp.MustCompile(`invalid argument: the parent must exist`),
			},
			{
				PreConfig: func() {
					traceMessageStep("move a cluster under a non-root folder")
				},
				Config: getTestClusterWithParentFolder(clusterName, parentIDTestConfig{folderName: &folderName}),
				Check: resource.ComposeTestCheckFunc(
					checkParentID(serverlessResourceName, folderName),
					traceEndOfPlan(),
				),
			},
		},
	})
}

func checkParentID(clusterResourceName, parentFolderName string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		p := testAccProvider.(*provider)
		p.service = NewService(cl)

		clusterRs, ok := s.RootModule().Resources[clusterResourceName]
		if !ok {
			return fmt.Errorf("not found: %s", clusterResourceName)
		}

		clusterID := clusterRs.Primary.Attributes["id"]

		traceAPICall("GetCluster")
		cluster, _, err := p.service.GetCluster(context.TODO(), clusterID)
		if err != nil {
			return fmt.Errorf("unexpected error during cluster lookup: %w", err)
		}
		clusterParentID := *cluster.ParentId

		if parentFolderName == "root" {
			if clusterParentID != "root" {
				return fmt.Errorf("expect parentID to be root but was: %s", clusterParentID)
			}
			return nil
		}

		folderPath := fmt.Sprintf("/%s", parentFolderName)
		traceAPICall("ListFolders")
		foldersResp, _, err := p.service.ListFolders(context.TODO(), &client.ListFoldersOptions{
			Path: &folderPath,
		})
		if err != nil {
			return fmt.Errorf("unexpected error during folder lookup: %w", err)
		}
		if len(foldersResp.Folders) > 0 {
			folder := foldersResp.Folders[0]
			if folder.ResourceId != clusterParentID {
				return fmt.Errorf("expect parentID to be %s but was: %s", folder.ResourceId, clusterParentID)
			}
		} else {
			return fmt.Errorf("folder with path %s not found", folderPath)
		}

		return nil
	}
}

// TestAccMultiRegionServerlessClusterResource attempts to create, update, check,
// and destroy a real multi-region serverless cluster. It will be skipped if
// TF_ACC isn't set.
func TestAccMultiRegionServerlessClusterResource(t *testing.T) {
	accTestSetup(t)
	clusterName := fmt.Sprintf("%s-multi-region-serverless-%s", tfTestPrefix, GenerateRandomString(2))
	resource.Test(t, resource.TestCase{
		IsUnitTest:               false,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			provisionedMultiRegionClusterWithLimitStep(clusterName, "STANDARD"),
			provisionedMultiRegionClusterUpdatedStep(clusterName, defaultPlanType),
		},
	})
}

// TestIntegrationServerlessClusterResource attempts to create, check, and destroy a
// cluster, but uses a mocked API service.
func TestIntegrationServerlessClusterResource(t *testing.T) {
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	boolPtr := func(val bool) *bool { return &val }
	int64Ptr := func(val int64) *int64 { return &val }
	clusterName := fmt.Sprintf("%s-serverless-%s", tfTestPrefix, GenerateRandomString(2))

	singleRegionClusterWithUnlimited := func(planType client.PlanType) client.Cluster {
		return client.Cluster{
			Id:               uuid.Nil.String(),
			Name:             clusterName,
			CockroachVersion: latestClusterPatchVersion,
			CloudProvider:    "GCP",
			State:            "CREATED",
			Plan:             ptr(planType),
			Config: client.ClusterConfig{
				Serverless: &client.ServerlessClusterConfig{
					RoutingId:   "routing-id",
					UpgradeType: client.UPGRADETYPETYPE_AUTOMATIC,
				},
			},
			Regions: []client.Region{
				{
					Name: testRegion,
				},
			},
		}
	}

	singleRegionClusterWithLimits := func(
		planType client.PlanType,
		ruLimit int64,
		storageLimit int64,
	) client.Cluster {
		return client.Cluster{
			Id:               uuid.Nil.String(),
			Name:             clusterName,
			CockroachVersion: latestClusterPatchVersion,
			CloudProvider:    "GCP",
			State:            "CREATED",
			Plan:             ptr(planType),
			Config: client.ClusterConfig{
				Serverless: &client.ServerlessClusterConfig{
					UpgradeType: client.UPGRADETYPETYPE_AUTOMATIC,
					UsageLimits: &client.UsageLimits{
						RequestUnitLimit: int64Ptr(ruLimit),
						StorageMibLimit:  int64Ptr(storageLimit),
					},
					RoutingId: "routing-id",
				},
			},
			Regions: []client.Region{
				{
					Name: testRegion,
				},
			},
		}
	}

	provisionedSingleRegionCluster := func(planType client.PlanType, provisionedVirtualCpus int64) client.Cluster {
		return client.Cluster{
			Id:               uuid.Nil.String(),
			Name:             clusterName,
			CockroachVersion: latestClusterPatchVersion,
			CloudProvider:    "GCP",
			State:            "CREATED",
			Plan:             ptr(planType),
			Config: client.ClusterConfig{
				Serverless: &client.ServerlessClusterConfig{
					UpgradeType: client.UPGRADETYPETYPE_AUTOMATIC,
					UsageLimits: &client.UsageLimits{
						ProvisionedVirtualCpus: int64Ptr(provisionedVirtualCpus),
					},
					RoutingId: "routing-id",
				},
			},
			Regions: []client.Region{
				{
					Name: testRegion,
				},
			},
		}
	}

	standardClusterWithVersion := func(version string) client.Cluster {
		cluster := provisionedSingleRegionCluster(client.PLANTYPE_STANDARD, 6)
		cluster.Config.Serverless.UpgradeType = client.UPGRADETYPETYPE_MANUAL
		cluster.CockroachVersion = version
		return cluster
	}

	provisionedMultiRegionCluster := func(provisionedVirtualCpus int64, primaryIndex int) client.Cluster {
		cluster := client.Cluster{
			Id:               uuid.Nil.String(),
			Name:             clusterName,
			CockroachVersion: latestClusterPatchVersion,
			CloudProvider:    "GCP",
			State:            "CREATED",
			Plan:             ptr(client.PLANTYPE_STANDARD),
			Config: client.ClusterConfig{
				Serverless: &client.ServerlessClusterConfig{
					UpgradeType: client.UPGRADETYPETYPE_AUTOMATIC,
					UsageLimits: &client.UsageLimits{
						ProvisionedVirtualCpus: int64Ptr(provisionedVirtualCpus),
					},
					RoutingId: "routing-id",
				},
			},
			Regions: []client.Region{
				{
					Name: "europe-west1",
				},
				{
					Name: "us-east1",
				},
				{
					Name: "us-west2",
				},
			},
		}
		cluster.Regions[primaryIndex].Primary = boolPtr(true)
		return cluster
	}

	cases := []struct {
		name              string
		createStep        func() resource.TestStep
		validateCreate    func(req *client.CreateClusterRequest) error
		initialCluster    client.Cluster
		updateStep        func() resource.TestStep
		validateUpdate    func(spec *client.UpdateClusterSpecification) error
		finalCluster      client.Cluster
		ignoreImportPaths []string
	}{
		{
			name: "serverless rejects BYOC in Create",
			createStep: func() resource.TestStep {
				return resource.TestStep{
					Config: fmt.Sprintf(`
                        resource "cockroach_cluster" "test" {
                            name           = "%s"
                            cloud_provider = "GCP"
                            serverless = {}
                            regions = [{ name = "`+testRegion+`" }]
                            customer_cloud_account = { gcp = { service_account_email = "sa@example.iam.gserviceaccount.com" } }
                        }
                    `, clusterName),
					ExpectError: regexp.MustCompile(`These attributes cannot be configured together:\s\[serverless,customer_cloud_account\]`),
				}
			},
		},
		{
			name: "STANDARD clusters must not have a node_count",
			createStep: func() resource.TestStep {
				return resource.TestStep{
					Config: fmt.Sprintf(`
						resource "cockroach_cluster" "test" {
							name           = "%s"
							cloud_provider = "GCP"
							serverless = {}
							regions = [
								{
									name = "`+testRegion+`"
								},
								{
									name = "`+testRegion+`"
									node_count = 1
								},
							]
						}
					`, clusterName),
					ExpectError: regexp.MustCompile("node_count is supported for ADVANCED clusters only"),
				}
			},
		},
		{
			name: "single-region serverless BASIC cluster converted to unlimited resources",
			createStep: func() resource.TestStep {
				return onDemandSingleRegionClusterWithLimitsStep(clusterName, "BASIC", 1_000_000, 1024)
			},
			validateCreate: func(req *client.CreateClusterRequest) error {
				// Ensure that provider passes the plan type to Create.
				if req.Spec.Plan == nil || *req.Spec.Plan != client.PLANTYPE_BASIC {
					return fmt.Errorf("unexpected plan type in create request: %v", req.Spec.Plan)
				}
				return nil
			},
			initialCluster: singleRegionClusterWithLimits("BASIC", 1_000_000, 1024),
			updateStep: func() resource.TestStep {
				return onDemandSingleRegionClusterWithUnlimitedStep(clusterName, "BASIC")
			},
			validateUpdate: func(spec *client.UpdateClusterSpecification) error {
				// Ensure that provider passes the plan type to Update.
				if spec.Plan == nil || *spec.Plan != client.PLANTYPE_BASIC {
					return fmt.Errorf("unexpected plan type in update request: %v", spec.Plan)
				}
				return nil
			},
			finalCluster: singleRegionClusterWithUnlimited("BASIC"),
			// When testing import, skip validating the usage limits, because the
			// server returns usage_limits = null for "unlimited", whereas the
			// TF state contains usage_limits = {}. This is a spurious failure,
			// as the two formulations are equivalent.
			ignoreImportPaths: []string{"serverless.usage_limits.%"},
		},
		{
			name: "single-region serverless BASIC cluster converted to no limit resources",
			createStep: func() resource.TestStep {
				return onDemandSingleRegionClusterWithLimitsStep(clusterName, defaultPlanType, 1_000_000, 1024)
			},
			initialCluster: singleRegionClusterWithLimits("BASIC", 1_000_000, 1024),
			updateStep: func() resource.TestStep {
				return onDemandSingleRegionClusterNoLimitsStep(clusterName, defaultPlanType)
			},
			finalCluster: singleRegionClusterWithUnlimited("BASIC"),
			// When testing import, skip validating the usage limits, because the
			// server returns usage_limits = null for "unlimited", whereas the
			// TF state contains usage_limits = {}. This is a spurious failure,
			// as the two formulations are equivalent.
			ignoreImportPaths: []string{"serverless.usage_limits.%"},
		},
		{
			name: "single-region serverless BASIC cluster converted from unlimited resources",
			createStep: func() resource.TestStep {
				return onDemandSingleRegionClusterWithUnlimitedStep(clusterName, defaultPlanType)
			},
			initialCluster: singleRegionClusterWithUnlimited("BASIC"),
			updateStep: func() resource.TestStep {
				return onDemandSingleRegionClusterWithLimitsStep(clusterName, "BASIC", 1_000_000, 1024)
			},
			finalCluster: singleRegionClusterWithLimits("BASIC", 1_000_000, 1024),
		},
		{
			name: "single-region serverless BASIC cluster converted from no limit resources",
			createStep: func() resource.TestStep {
				return onDemandSingleRegionClusterNoLimitsStep(clusterName, "BASIC")
			},
			initialCluster: singleRegionClusterWithUnlimited("BASIC"),
			updateStep: func() resource.TestStep {
				return onDemandSingleRegionClusterWithLimitsStep(clusterName, defaultPlanType, 1_000_000, 1024)
			},
			finalCluster: singleRegionClusterWithLimits("BASIC", 1_000_000, 1024),
		},
		{
			name: "single-region serverless BASIC cluster with updated resource limits",
			createStep: func() resource.TestStep {
				return onDemandSingleRegionClusterWithLimitsStep(clusterName, defaultPlanType, 1_000_000, 1024)
			},
			initialCluster: singleRegionClusterWithLimits("BASIC", 1_000_000, 1024),
			updateStep: func() resource.TestStep {
				return onDemandSingleRegionClusterWithLimitsStep(clusterName, "BASIC", 10_000_000_000, 102_400)
			},
			finalCluster: singleRegionClusterWithLimits("BASIC", 10_000_000_000, 102_400),
		},
		{
			name: "single-region serverless BASIC cluster upgraded to STANDARD",
			createStep: func() resource.TestStep {
				return onDemandSingleRegionClusterWithUnlimitedStep(clusterName, defaultPlanType)
			},
			initialCluster: singleRegionClusterWithUnlimited("BASIC"),
			updateStep: func() resource.TestStep {
				return provisionedSingleRegionClusterStep(clusterName, "STANDARD", 10)
			},
			validateUpdate: func(spec *client.UpdateClusterSpecification) error {
				// Ensure that provider passes the new plan type to Update.
				if spec.Plan == nil || *spec.Plan != client.PLANTYPE_STANDARD {
					return fmt.Errorf("unexpected plan type in update request: %v", spec.Plan)
				}
				return nil
			},
			finalCluster: provisionedSingleRegionCluster("STANDARD", 10),
		},
		{
			name: "single-region serverless STANDARD cluster downgraded to BASIC",
			createStep: func() resource.TestStep {
				return provisionedSingleRegionClusterStep(clusterName, defaultPlanType, 10)
			},
			initialCluster: provisionedSingleRegionCluster("STANDARD", 10),
			updateStep: func() resource.TestStep {
				return onDemandSingleRegionClusterWithLimitsStep(clusterName, "BASIC", 10_000_000_000, 102_400)
			},
			validateUpdate: func(spec *client.UpdateClusterSpecification) error {
				// Ensure that provider passes the new plan type to Update.
				if spec.Plan == nil || *spec.Plan != client.PLANTYPE_BASIC {
					return fmt.Errorf("unexpected plan type in update request: %v", spec.Plan)
				}
				return nil
			},
			finalCluster: singleRegionClusterWithLimits("BASIC", 10_000_000_000, 102_400),
		},
		{
			name: "multi-region serverless STANDARD cluster with provisioned limit",
			createStep: func() resource.TestStep {
				return provisionedMultiRegionClusterWithLimitStep(clusterName, defaultPlanType)
			},
			initialCluster: provisionedMultiRegionCluster(6, 1),
			updateStep: func() resource.TestStep {
				return provisionedMultiRegionClusterUpdatedStep(clusterName, "STANDARD")
			},
			finalCluster: provisionedMultiRegionCluster(8, 0),
		},
		{
			name: "legacy serverless cluster from spend limit to higher spend limit",
			createStep: func() resource.TestStep {
				return legacyServerlessClusterWithSpendLimitStep(clusterName, 10_00)
			},
			initialCluster: singleRegionClusterWithLimits("BASIC", 40_000_000, 4096),
			updateStep: func() resource.TestStep {
				return legacyServerlessClusterWithSpendLimitStep(clusterName, 20_00)
			},
			finalCluster: singleRegionClusterWithLimits("BASIC", 80_000_000, 8192),
			// When testing import, skip validating the configs, because the test
			// framework compares what's returned by the server (resource limits)
			// with what was previously in the TF state (spend limit).
			ignoreImportPaths: []string{
				"serverless.usage_limits.%",
				"serverless.usage_limits.request_unit_limit",
				"serverless.usage_limits.storage_mib_limit",
				"serverless.spend_limit",
			},
		},
		{
			name: "update legacy Serverless cluster with spend limit to use resource limits",
			createStep: func() resource.TestStep {
				return legacyServerlessClusterWithSpendLimitStep(clusterName, 10_00)
			},
			initialCluster: singleRegionClusterWithLimits("BASIC", 40_000_000, 4096),
			updateStep: func() resource.TestStep {
				return onDemandSingleRegionClusterWithLimitsStep(clusterName, "BASIC", 80_000_000, 8192)
			},
			finalCluster: singleRegionClusterWithLimits("BASIC", 80_000_000, 8192),
		},
		{
			name: "clear spend limit in legacy Serverless cluster",
			createStep: func() resource.TestStep {
				return legacyServerlessClusterWithSpendLimitStep(clusterName, 10_00)
			},
			initialCluster: singleRegionClusterWithLimits("BASIC", 40_000_000, 4096),
			updateStep: func() resource.TestStep {
				return onDemandSingleRegionClusterNoLimitsStep(clusterName, "BASIC")
			},
			finalCluster: singleRegionClusterWithUnlimited("BASIC"),
			// When testing import, skip validating the usage limits, because the
			// server returns usage_limits = null for "unlimited", whereas the
			// TF state contains usage_limits = {}. This is a spurious failure,
			// as the two formulations are equivalent.
			ignoreImportPaths: []string{"serverless.usage_limits.%"},
		},
		{
			name: "upgrade cockroach_version for STANDARD cluster",
			createStep: func() resource.TestStep {
				return serverlessClusterStep(clusterName, client.PLANTYPE_STANDARD, slsConfig{vcpus: ptr(6), upgradeType: ptr(client.UPGRADETYPETYPE_MANUAL)})
			},
			initialCluster: standardClusterWithVersion(minSupportedClusterPatchVersion),
			updateStep: func() resource.TestStep {
				return serverlessClusterStep(clusterName, client.PLANTYPE_STANDARD, slsConfig{vcpus: ptr(6), upgradeType: ptr(client.UPGRADETYPETYPE_MANUAL), version: ptr(latestClusterMajorVersion)})
			},
			finalCluster: standardClusterWithVersion(latestClusterPatchVersion),
		},
		{
			name: "attempt to update name",
			createStep: func() resource.TestStep {
				return onDemandSingleRegionClusterNoLimitsStep(clusterName, defaultPlanType)
			},
			initialCluster: singleRegionClusterWithUnlimited("BASIC"),
			updateStep: func() resource.TestStep {
				step := onDemandSingleRegionClusterNoLimitsStep("new-name", "BASIC")
				step.ExpectError = regexp.MustCompile("Cannot update cluster name")
				return step
			},
		},
		{
			name: "attempt to update cloud provider",
			createStep: func() resource.TestStep {
				return onDemandSingleRegionClusterNoLimitsStep(clusterName, "BASIC")
			},
			initialCluster: singleRegionClusterWithUnlimited("BASIC"),
			updateStep: func() resource.TestStep {
				step := onDemandSingleRegionClusterNoLimitsStep(clusterName, defaultPlanType)
				step.Config = strings.ReplaceAll(step.Config, "GCP", "AWS")
				step.ExpectError = regexp.MustCompile("Cannot update cluster cloud provider")
				return step
			},
		},
		{
			name: "attempt to update plan type",
			createStep: func() resource.TestStep {
				return onDemandSingleRegionClusterNoLimitsStep(clusterName, defaultPlanType)
			},
			initialCluster: singleRegionClusterWithUnlimited("BASIC"),
			updateStep: func() resource.TestStep {
				return resource.TestStep{
					Config:      getTestDedicatedClusterResourceConfig(clusterName, latestClusterMajorVersion, false, 4, nil, false),
					ExpectError: regexp.MustCompile("Cannot update cluster plan type"),
				}
			},
		},
		{
			name: "request unit limit and request unit rate limit both specified",
			createStep: func() resource.TestStep {
				return resource.TestStep{
					Config: `
						resource "cockroach_cluster" "test" {
							name = "foo"
							cloud_provider = "GCP"
							serverless = {
								usage_limits = {
									request_unit_limit = 1000000
									provisioned_virtual_cpus = 2
								}
							}
							regions = [{
								name = "` + testRegion + `"
							}]
						}`,
					ExpectError: regexp.MustCompile("Invalid Attribute Combination"),
				}
			},
		},
		{
			name: "storage limit and request unit rate limit both specified",
			createStep: func() resource.TestStep {
				return resource.TestStep{
					Config: `
						resource "cockroach_cluster" "test" {
							name = "foo"
							cloud_provider = "GCP"
							serverless = {
								usage_limits = {
									storage_mib_limit = 1024
									provisioned_virtual_cpus = 2
								}
							}
							regions = [{
								name = "` + testRegion + `"
							}]
						}`,
					ExpectError: regexp.MustCompile("Invalid Attribute Combination"),
				}
			},
		},
		{
			name: "use serverless primary region on dedicated cluster",
			createStep: func() resource.TestStep {
				config := getTestDedicatedClusterResourceConfig(clusterName, latestClusterMajorVersion, false, 4, nil, false)
				config = strings.ReplaceAll(config, "node_count: 1", "primary: true")
				return resource.TestStep{
					Config:      config,
					ExpectError: regexp.MustCompile("Dedicated clusters do not support the primary attribute on regions."),
				}
			},
		},
		{
			name: "invalid plan name",
			createStep: func() resource.TestStep {
				return resource.TestStep{
					Config: `
						resource "cockroach_cluster" "test" {
							name = "foo"
							cloud_provider = "GCP"
							plan = "SERVERLESS"
							serverless = {}
							regions = [{
								name = "` + testRegion + `"
							}]
						}`,
					ExpectError: regexp.MustCompile("Invalid Attribute Value Match"),
				}
			},
		},
		{
			name: "setting cockroach_version to empty string on basic cluster creation",
			createStep: func() resource.TestStep {
				config := serverlessClusterStep(clusterName, client.PLANTYPE_BASIC, slsConfig{vcpus: ptr(6), version: ptr("")}).Config
				return resource.TestStep{
					Config:      config,
					ExpectError: regexp.MustCompile("cockroach_version is not supported for BASIC clusters"),
				}
			},
		},
		{
			name: "setting cockroach_version on basic cluster creation",
			createStep: func() resource.TestStep {
				config := serverlessClusterStep(clusterName, client.PLANTYPE_BASIC, slsConfig{vcpus: ptr(6), version: ptr("23.1")}).Config
				return resource.TestStep{
					Config:      config,
					ExpectError: regexp.MustCompile("cockroach_version is not supported for BASIC clusters"),
				}
			},
		},
		{
			name: "setting cockroach_version to empty string on standard cluster creation",
			createStep: func() resource.TestStep {
				config := serverlessClusterStep(clusterName, client.PLANTYPE_STANDARD, slsConfig{vcpus: ptr(6), version: ptr("")}).Config
				return resource.TestStep{
					Config:      config,
					ExpectError: regexp.MustCompile(`(?s)cockroach_version is not supported during cluster creation for STANDARD`),
				}
			},
		},
		{
			name: "setting cockroach_version on standard cluster creation",
			createStep: func() resource.TestStep {
				config := serverlessClusterStep(clusterName, client.PLANTYPE_STANDARD, slsConfig{vcpus: ptr(6), version: ptr("23.1")}).Config
				return resource.TestStep{
					Config:      config,
					ExpectError: regexp.MustCompile(`(?s)cockroach_version is not supported during cluster creation for STANDARD`),
				}
			},
		},
		{
			name: "setting cockroach_version to empty string on basic cluster update",
			createStep: func() resource.TestStep {
				return serverlessClusterStep(clusterName, client.PLANTYPE_BASIC, slsConfig{vcpus: ptr(6)})
			},
			initialCluster: provisionedSingleRegionCluster("BASIC", 6),
			updateStep: func() resource.TestStep {
				config := serverlessClusterStep(clusterName, client.PLANTYPE_BASIC, slsConfig{vcpus: ptr(6), version: ptr("")}).Config
				return resource.TestStep{
					Config:      config,
					ExpectError: regexp.MustCompile(`(?s)cockroach_version is not supported for BASIC clusters`),
				}
			},
		},
		{
			name: "setting cockroach_version on basic cluster update",
			createStep: func() resource.TestStep {
				return serverlessClusterStep(clusterName, client.PLANTYPE_BASIC, slsConfig{vcpus: ptr(6)})
			},
			initialCluster: provisionedSingleRegionCluster(client.PLANTYPE_BASIC, 6),
			updateStep: func() resource.TestStep {
				config := serverlessClusterStep(clusterName, client.PLANTYPE_BASIC, slsConfig{vcpus: ptr(6), version: ptr("23.1")}).Config
				return resource.TestStep{
					Config:      config,
					ExpectError: regexp.MustCompile(`(?s)cockroach_version is not supported for BASIC clusters`),
				}
			},
		},
		{
			name: "setting cockroach_version to empty string on basic cluster update to standard in same step",
			createStep: func() resource.TestStep {
				return serverlessClusterStep(clusterName, client.PLANTYPE_BASIC, slsConfig{vcpus: ptr(6)})
			},
			initialCluster: provisionedSingleRegionCluster("BASIC", 6),
			updateStep: func() resource.TestStep {
				config := serverlessClusterStep(clusterName, client.PLANTYPE_STANDARD, slsConfig{vcpus: ptr(6), version: ptr("")}).Config
				return resource.TestStep{
					Config:      config,
					ExpectError: regexp.MustCompile(`(?s)plan and version must not be changed during the same terraform plan`),
				}
			},
		},
		{
			name: "setting cockroach_version on basic cluster update to standard in same step",
			createStep: func() resource.TestStep {
				return serverlessClusterStep(clusterName, client.PLANTYPE_BASIC, slsConfig{vcpus: ptr(6)})
			},
			initialCluster: provisionedSingleRegionCluster(client.PLANTYPE_BASIC, 6),
			updateStep: func() resource.TestStep {
				config := serverlessClusterStep(clusterName, client.PLANTYPE_STANDARD, slsConfig{vcpus: ptr(6), version: ptr("23.1")}).Config
				return resource.TestStep{
					Config:      config,
					ExpectError: regexp.MustCompile(`(?s)plan and version must not be changed during the same terraform plan`),
				}
			},
		},
		{
			name: "setting cockroach_version to empty string for standard cluster with automatic upgrade_type",
			createStep: func() resource.TestStep {
				return serverlessClusterStep(clusterName, client.PLANTYPE_STANDARD, slsConfig{vcpus: ptr(6), upgradeType: ptr(client.UPGRADETYPETYPE_AUTOMATIC)})
			},
			initialCluster: provisionedSingleRegionCluster(client.PLANTYPE_STANDARD, 6),
			updateStep: func() resource.TestStep {
				config := serverlessClusterStep(clusterName, client.PLANTYPE_STANDARD, slsConfig{vcpus: ptr(6), upgradeType: ptr(client.UPGRADETYPETYPE_AUTOMATIC), version: ptr("")}).Config
				return resource.TestStep{
					Config:      config,
					ExpectError: regexp.MustCompile(`(?s)upgrade_type must be set to MANUAL before setting cockroach_version`),
				}
			},
		},
		{
			name: "setting cockroach_version for standard cluster with automatic upgrade_type",
			createStep: func() resource.TestStep {
				return serverlessClusterStep(clusterName, client.PLANTYPE_STANDARD, slsConfig{vcpus: ptr(6), upgradeType: ptr(client.UPGRADETYPETYPE_AUTOMATIC)})
			},
			initialCluster: provisionedSingleRegionCluster(client.PLANTYPE_STANDARD, 6),
			updateStep: func() resource.TestStep {
				config := serverlessClusterStep(clusterName, client.PLANTYPE_STANDARD, slsConfig{vcpus: ptr(6), upgradeType: ptr(client.UPGRADETYPETYPE_AUTOMATIC), version: ptr("23.1")}).Config
				return resource.TestStep{
					Config:      config,
					ExpectError: regexp.MustCompile(`(?s)upgrade_type must be set to MANUAL before setting cockroach_version`),
				}
			},
		},
		{
			name: "setting cockroach_version to empty string for standard cluster while setting upgrade_type to MANUAL in same step",
			createStep: func() resource.TestStep {
				return serverlessClusterStep(clusterName, client.PLANTYPE_STANDARD, slsConfig{vcpus: ptr(6), upgradeType: ptr(client.UPGRADETYPETYPE_AUTOMATIC)})
			},
			initialCluster: provisionedSingleRegionCluster(client.PLANTYPE_STANDARD, 6),
			updateStep: func() resource.TestStep {
				config := serverlessClusterStep(clusterName, client.PLANTYPE_STANDARD, slsConfig{vcpus: ptr(6), upgradeType: ptr(client.UPGRADETYPETYPE_MANUAL), version: ptr("")}).Config
				return resource.TestStep{
					Config:      config,
					ExpectError: regexp.MustCompile(`(?s)upgrade_type and version must not be changed during the same terraform plan`),
				}
			},
		},
		{
			name: "setting cockroach_version for standard cluster while setting upgrade_type to MANUAL in same step",
			createStep: func() resource.TestStep {
				return serverlessClusterStep(clusterName, client.PLANTYPE_STANDARD, slsConfig{vcpus: ptr(6), upgradeType: ptr(client.UPGRADETYPETYPE_AUTOMATIC)})
			},
			initialCluster: provisionedSingleRegionCluster(client.PLANTYPE_STANDARD, 6),
			updateStep: func() resource.TestStep {
				config := serverlessClusterStep(clusterName, client.PLANTYPE_STANDARD, slsConfig{vcpus: ptr(6), upgradeType: ptr(client.UPGRADETYPETYPE_MANUAL), version: ptr("23.1")}).Config
				return resource.TestStep{
					Config:      config,
					ExpectError: regexp.MustCompile(`(?s)upgrade_type and version must not be changed during the same terraform plan`),
				}
			},
		},
		{
			name: "attempt to update an advanced cluster to a standard cluster in place",
			createStep: func() resource.TestStep {
				return resource.TestStep{
					Config: getTestDedicatedClusterResourceConfig(clusterName, latestClusterMajorVersion, false, 4, nil, false),
				}
			},
			initialCluster: client.Cluster{
				Id:               uuid.Nil.String(),
				Name:             clusterName,
				CloudProvider:    "GCP",
				CockroachVersion: latestClusterMajorVersion,
				Config: client.ClusterConfig{
					Dedicated: &client.DedicatedHardwareConfig{
						NumVirtualCpus: 4,
						StorageGib:     15,
					},
				},
				Plan:      ptr(client.PLANTYPE_ADVANCED),
				State:     client.CLUSTERSTATETYPE_CREATED,
				CidrRange: "172.28.0.0/16",
				Regions:   []client.Region{{Name: testRegion, NodeCount: 1}},
			},
			updateStep: func() resource.TestStep {
				config := serverlessClusterStep(clusterName, client.PLANTYPE_STANDARD, slsConfig{vcpus: ptr(6), version: ptr(latestClusterMajorVersion)}).Config
				return resource.TestStep{
					Config:      config,
					ExpectError: regexp.MustCompile(`Cannot update cluster plan type`),
				}
			},
		},
		{
			name: "serverless cluster with empty ip allowlist",
			createStep: func() resource.TestStep {
				return serverlessClusterStep(clusterName, "BASIC", slsConfig{
					withEmptyIpAllowlist: ptr(true),
				})
			},
			validateCreate: func(req *client.CreateClusterRequest) error {
				serverless := req.Spec.Serverless
				if serverless == nil || serverless.WithEmptyIpAllowlist == nil || !*serverless.WithEmptyIpAllowlist {
					return fmt.Errorf("expected with_empty_ip_allowlist to be true in create request")
				}
				return nil
			},
			initialCluster: singleRegionClusterWithUnlimited("BASIC"),
			updateStep: func() resource.TestStep {
				return serverlessClusterStep(clusterName, "BASIC", slsConfig{
					requestUnitLimit:     ptr(int64(1_000_000)),
					storageMibLimit:      ptr(int64(1024)),
					withEmptyIpAllowlist: ptr(true),
				})
			},
			finalCluster:      singleRegionClusterWithLimits("BASIC", 1_000_000, 1024),
			ignoreImportPaths: []string{"serverless.with_empty_ip_allowlist"},
		},
		{
			name: "attempt to add with_empty_ip_allowlist after creation",
			createStep: func() resource.TestStep {
				return serverlessClusterStep(clusterName, "BASIC", slsConfig{})
			},
			initialCluster: singleRegionClusterWithUnlimited("BASIC"),
			updateStep: func() resource.TestStep {
				step := serverlessClusterStep(clusterName, "BASIC", slsConfig{
					withEmptyIpAllowlist: ptr(true),
				})
				step.ExpectError = regexp.MustCompile("Cannot update with_empty_ip_allowlist")
				return step
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			s := mock_client.NewMockService(ctrl)
			defer HookGlobal(&NewService, func(c *client.Client) client.Service {
				return s
			})()

			// Return the initial cluster until Update is called, after which point
			// return the final cluster.
			var updateCalled bool
			var versionUpdateCalled bool
			s.EXPECT().
				GetCluster(gomock.Any(), c.initialCluster.Id).
				DoAndReturn(func(context.Context, string) (*client.Cluster, *http.Response, error) {
					cluster := &c.initialCluster
					if updateCalled {
						cluster = &c.finalCluster
					} else if versionUpdateCalled {
						updatedVersionCluster := c.initialCluster
						updatedVersionCluster.CockroachVersion = c.finalCluster.CockroachVersion
						updatedVersionCluster.State = client.CLUSTERSTATETYPE_CREATED
						return ptr(updatedVersionCluster), nil, nil
					}
					return cluster, &http.Response{Status: http.StatusText(http.StatusOK)}, nil
				}).AnyTimes()
			s.EXPECT().GetBackupConfiguration(gomock.Any(), c.initialCluster.Id).
				Return(initialBackupConfig, httpOk, nil).AnyTimes()
			// Only a dedicated cluster has security settings to read. With no
			// expectation, a read for a serverless one fails the test.
			if c.initialCluster.Config.Dedicated != nil {
				s.EXPECT().GetClusterSecuritySettings(gomock.Any(), c.initialCluster.Id).
					Return(initialSecuritySettings, httpOk, nil).AnyTimes()
			}

			var steps []resource.TestStep
			createStep := c.createStep()
			steps = append(steps, createStep)

			if createStep.ExpectError == nil {
				// Use DoAndReturn so that it's easy to set break points.
				s.EXPECT().
					CreateCluster(gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, req *client.CreateClusterRequest) (*client.Cluster, *http.Response, error) {
						if c.validateCreate != nil {
							if err := c.validateCreate(req); err != nil {
								return nil, nil, err
							}
						}
						return &c.initialCluster, nil, nil
					})
				s.EXPECT().
					DeleteCluster(gomock.Any(), c.initialCluster.Id).
					DoAndReturn(func(context.Context, string) (*client.Cluster, *http.Response, error) {
						return &c.finalCluster, nil, nil
					})

				updateStep := c.updateStep()
				steps = append(steps, updateStep)

				if updateStep.ExpectError == nil {

					// Update version happens in a separate call prior to the main update
					if c.initialCluster.CockroachVersion != c.finalCluster.CockroachVersion {
						majorVersion := simplifyClusterVersion(c.finalCluster.CockroachVersion, false)
						s.EXPECT().
							UpdateCluster(gomock.Any(), c.initialCluster.Id, &client.UpdateClusterSpecification{
								CockroachVersion: ptr(majorVersion),
							}).
							DoAndReturn(func(_ context.Context, _ string, spec *client.UpdateClusterSpecification) (*client.Cluster, *http.Response, error) {
								versionUpdateCalled = true
								// This isn't what is actually returned but the
								// existing code only relies on the ID being in
								// the returned cluster. The version update is
								// expected to come back in the following
								// GetCluster calls
								return ptr(client.Cluster{Id: c.initialCluster.Id}), nil, nil
							})
					}

					s.EXPECT().
						UpdateCluster(gomock.Any(), gomock.Any(), gomock.Any()).
						DoAndReturn(func(_ context.Context, _ string, spec *client.UpdateClusterSpecification) (*client.Cluster, *http.Response, error) {
							if c.validateUpdate != nil {
								if err := c.validateUpdate(spec); err != nil {
									return nil, nil, err
								}
							}
							updateCalled = true
							return &c.finalCluster, nil, nil
						})

					// Test import and refresh.
					steps = append(steps, resource.TestStep{
						ResourceName:            "cockroach_cluster.test",
						ImportState:             true,
						ImportStateVerify:       true,
						ImportStateVerifyIgnore: c.ignoreImportPaths,
					}, resource.TestStep{
						RefreshState: true,
					})
				}
			}

			resource.Test(t, resource.TestCase{
				IsUnitTest:               true,
				PreCheck:                 func() { testAccPreCheck(t) },
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps:                    steps,
			})
		})
	}
}
func onDemandSingleRegionClusterNoLimitsStep(
	clusterName string, planType client.PlanType,
) resource.TestStep {
	return serverlessClusterStep(clusterName, planType, slsConfig{})
}

func onDemandSingleRegionClusterWithLimitsStep(
	clusterName string, planType client.PlanType, requestUnitLimit int64, storageMibLimit int64,
) resource.TestStep {
	return serverlessClusterStep(clusterName, planType, slsConfig{
		requestUnitLimit: ptr(requestUnitLimit),
		storageMibLimit:  ptr(storageMibLimit),
	})
}

func onDemandSingleRegionClusterWithUnlimitedStep(
	clusterName string, planType client.PlanType,
) resource.TestStep {
	return serverlessClusterStep(clusterName, planType, slsConfig{})
}

func provisionedSingleRegionClusterStep(
	clusterName string, planType client.PlanType, provisionedVirtualCpus int,
) resource.TestStep {
	return serverlessClusterStep(clusterName, planType, slsConfig{vcpus: ptr(provisionedVirtualCpus)})
}

type slsConfig struct {
	vcpus                *int
	requestUnitLimit     *int64
	storageMibLimit      *int64
	upgradeType          *client.UpgradeTypeType
	version              *string
	withEmptyIpAllowlist *bool
}

func serverlessClusterStep(
	clusterName string, planType client.PlanType, config slsConfig,
) resource.TestStep {
	testCheckFuncs := []resource.TestCheckFunc{
		resource.TestCheckResourceAttr(serverlessResourceName, "delete_protection", "false"),
		resource.TestCheckResourceAttr(serverlessDataSourceName, "delete_protection", "false"),
	}

	var planConfig string
	if planType != "" {
		planConfig = fmt.Sprintf("plan = \"%s\"", planType)
	}

	var provisionedVirtualCpusConfig string
	if config.vcpus != nil {
		provisionedVirtualCpusConfig = fmt.Sprintf("provisioned_virtual_cpus = %d", *config.vcpus)
		testCheckFuncs = append(
			testCheckFuncs,
			resource.TestCheckResourceAttr(serverlessResourceName, "serverless.usage_limits.provisioned_virtual_cpus", strconv.Itoa(*config.vcpus)),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "serverless.usage_limits.provisioned_virtual_cpus", strconv.Itoa(*config.vcpus)),
		)
	} else {
		testCheckFuncs = append(
			testCheckFuncs,
			resource.TestCheckNoResourceAttr(serverlessResourceName, "serverless.usage_limits.provisioned_virtual_cpus"),
			resource.TestCheckNoResourceAttr(serverlessDataSourceName, "serverless.usage_limits.provisioned_virtual_cpus"),
		)
	}

	var storageMibLimitConfig string
	if config.storageMibLimit != nil {
		storageMibLimitConfig = fmt.Sprintf("storage_mib_limit = %d", *config.storageMibLimit)
		testCheckFuncs = append(
			testCheckFuncs,
			resource.TestCheckResourceAttr(serverlessResourceName, "serverless.usage_limits.storage_mib_limit", strconv.Itoa(int(*config.storageMibLimit))),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "serverless.usage_limits.storage_mib_limit", strconv.Itoa(int(*config.storageMibLimit))),
		)
	} else {
		testCheckFuncs = append(
			testCheckFuncs,
			resource.TestCheckNoResourceAttr(serverlessResourceName, "serverless.usage_limits.storage_mib_limit"),
			resource.TestCheckNoResourceAttr(serverlessDataSourceName, "serverless.usage_limits.storage_mib_limit"),
		)
	}

	var requestUnitLimitConfig string
	if config.requestUnitLimit != nil {
		requestUnitLimitConfig = fmt.Sprintf("request_unit_limit = %d", *config.requestUnitLimit)
		testCheckFuncs = append(
			testCheckFuncs,
			resource.TestCheckResourceAttr(serverlessResourceName, "serverless.usage_limits.request_unit_limit", strconv.Itoa(int(*config.requestUnitLimit))),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "serverless.usage_limits.request_unit_limit", strconv.Itoa(int(*config.requestUnitLimit))),
		)
	} else {
		testCheckFuncs = append(
			testCheckFuncs,
			resource.TestCheckNoResourceAttr(serverlessResourceName, "serverless.usage_limits.request_unit_limit"),
			resource.TestCheckNoResourceAttr(serverlessDataSourceName, "serverless.usage_limits.request_unit_limit"),
		)
	}

	var upgradeTypeConfig string
	if config.upgradeType != nil {
		upgradeTypeConfig = fmt.Sprintf("upgrade_type = \"%s\"", *config.upgradeType)
		testCheckFuncs = append(
			testCheckFuncs,
			resource.TestCheckResourceAttr(serverlessResourceName, "serverless.upgrade_type", string(*config.upgradeType)),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "serverless.upgrade_type", string(*config.upgradeType)),
		)
	}

	var withEmptyIpAllowlistConfig string
	if config.withEmptyIpAllowlist != nil {
		withEmptyIpAllowlistConfig = fmt.Sprintf("with_empty_ip_allowlist = %t", *config.withEmptyIpAllowlist)
		testCheckFuncs = append(
			testCheckFuncs,
			resource.TestCheckResourceAttr(serverlessResourceName, "serverless.with_empty_ip_allowlist", strconv.FormatBool(*config.withEmptyIpAllowlist)),
		)
	}

	var versionConfig string
	if config.version != nil {

		version := *config.version
		startsWithVersionRE := regexp.MustCompile(fmt.Sprintf("^%s", version))
		versionConfig = fmt.Sprintf("cockroach_version = %q", version)
		testCheckFuncs = append(
			testCheckFuncs,
			resource.TestCheckResourceAttr(serverlessResourceName, "cockroach_version", version),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "cockroach_version", version),

			// If we check for a specific version, also check that full_version
			// starts with that version
			resource.TestMatchResourceAttr(serverlessResourceName, "full_version", startsWithVersionRE),
			resource.TestMatchResourceAttr(serverlessDataSourceName, "full_version", startsWithVersionRE),
		)
	} else {
		testCheckFuncs = append(
			testCheckFuncs,
			resource.TestCheckResourceAttrSet(serverlessResourceName, "full_version"),
		)
	}

	var usageLimitsConfig string
	if provisionedVirtualCpusConfig != "" || storageMibLimitConfig != "" || requestUnitLimitConfig != "" {
		usageLimitsConfig = fmt.Sprintf(`
					usage_limits = {
						%s
						%s
						%s
					}`, provisionedVirtualCpusConfig, requestUnitLimitConfig, storageMibLimitConfig)
	} else {
		usageLimitsConfig = `
						usage_limits = {}`
		testCheckFuncs = append(
			testCheckFuncs,
			resource.TestCheckResourceAttr(serverlessResourceName, "serverless.usage_limits.#", "0"),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "serverless.usage_limits.#", "0"),
		)
	}

	return resource.TestStep{
		// Serverless cluster with provisioned resources.
		Config: fmt.Sprintf(`
			resource "cockroach_cluster" "test" {
				name           = "%s"
				cloud_provider = "GCP"
				%s
				serverless = {
					%s
					%s
					%s
				}
				regions = [{
					name = "`+testRegion+`"
				}]
				%s
			}

			data "cockroach_cluster" "test" {
				id = cockroach_cluster.test.id
			}
			`, clusterName, planConfig, usageLimitsConfig, upgradeTypeConfig, withEmptyIpAllowlistConfig, versionConfig),
		Check: resource.ComposeTestCheckFunc(testCheckFuncs...),
	}
}

func provisionedMultiRegionClusterWithLimitStep(
	clusterName string, planType client.PlanType,
) resource.TestStep {
	var plan string
	if planType != "" {
		plan = fmt.Sprintf("plan = \"%s\"", planType)
	}

	return resource.TestStep{
		Config: fmt.Sprintf(`
			resource "cockroach_cluster" "test" {
				name           = "%s"
				cloud_provider = "GCP"
				%s
				serverless = {
					usage_limits = {
						provisioned_virtual_cpus = 6
					}
				}
				regions = [
					{
						name = "europe-west1"
					},
					{
						name = "us-east1"
						primary = true
					},
					{
						name = "us-west2"
						primary = false
					},
				]
			}

			data "cockroach_cluster" "test" {
				id = cockroach_cluster.test.id
			}
			`, clusterName, plan),
		Check: resource.ComposeTestCheckFunc(
			makeDefaultServerlessResourceChecks(clusterName, "STANDARD"),
			resource.TestCheckResourceAttr(serverlessResourceName, "regions.#", "3"),
			resource.TestCheckResourceAttr(serverlessResourceName, "regions.0.name", "europe-west1"),
			resource.TestCheckResourceAttr(serverlessResourceName, "regions.0.primary", "false"),
			resource.TestCheckResourceAttr(serverlessResourceName, "regions.1.name", "us-east1"),
			resource.TestCheckResourceAttr(serverlessResourceName, "regions.1.primary", "true"),
			resource.TestCheckResourceAttr(serverlessResourceName, "regions.2.name", "us-west2"),
			resource.TestCheckResourceAttr(serverlessResourceName, "regions.2.primary", "false"),
			resource.TestCheckResourceAttr(serverlessResourceName, "serverless.usage_limits.provisioned_virtual_cpus", "6"),
			resource.TestCheckNoResourceAttr(serverlessResourceName, "serverless.usage_limits.request_unit_limit"),
			resource.TestCheckNoResourceAttr(serverlessResourceName, "serverless.usage_limits.storage_mib_limit"),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "regions.#", "3"),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "regions.0.name", "europe-west1"),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "regions.0.primary", "false"),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "regions.1.name", "us-east1"),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "regions.1.primary", "true"),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "regions.2.name", "us-west2"),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "regions.2.primary", "false"),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "serverless.usage_limits.provisioned_virtual_cpus", "6"),
			resource.TestCheckNoResourceAttr(serverlessDataSourceName, "serverless.usage_limits.request_unit_limit"),
			resource.TestCheckNoResourceAttr(serverlessDataSourceName, "serverless.usage_limits.storage_mib_limit"),
		),
	}
}

// provisionedMultiRegionClusterUpdatedStep updates some of the fields in
// provisionedMultiRegionClusterWithLimitStep.
func provisionedMultiRegionClusterUpdatedStep(
	clusterName string, planType client.PlanType,
) resource.TestStep {
	var plan string
	if planType != "" {
		plan = fmt.Sprintf("plan = \"%s\"", planType)
	}

	return resource.TestStep{
		Config: fmt.Sprintf(`
			resource "cockroach_cluster" "test" {
				name           = "%s"
				cloud_provider = "GCP"
				%s
				serverless = {
					usage_limits = {
						provisioned_virtual_cpus = 8
					}
				}
				regions = [
					{
						name = "europe-west1"
						primary = true
					},
					{
						name = "us-east1"
					},
					{
						name = "us-west2"
					},
				]
			}

			data "cockroach_cluster" "test" {
				id = cockroach_cluster.test.id
			}
			`, clusterName, plan),
		Check: resource.ComposeTestCheckFunc(
			makeDefaultServerlessResourceChecks(clusterName, "STANDARD"),
			resource.TestCheckResourceAttr(serverlessResourceName, "regions.#", "3"),
			resource.TestCheckResourceAttr(serverlessResourceName, "regions.0.name", "europe-west1"),
			resource.TestCheckResourceAttr(serverlessResourceName, "regions.0.primary", "true"),
			resource.TestCheckResourceAttr(serverlessResourceName, "regions.1.name", "us-east1"),
			resource.TestCheckResourceAttr(serverlessResourceName, "regions.1.primary", "false"),
			resource.TestCheckResourceAttr(serverlessResourceName, "regions.2.name", "us-west2"),
			resource.TestCheckResourceAttr(serverlessResourceName, "regions.2.primary", "false"),
			resource.TestCheckResourceAttr(serverlessResourceName, "serverless.usage_limits.provisioned_virtual_cpus", "8"),
			resource.TestCheckNoResourceAttr(serverlessResourceName, "serverless.usage_limits.request_unit_limit"),
			resource.TestCheckNoResourceAttr(serverlessResourceName, "serverless.usage_limits.storage_mib_limit"),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "regions.#", "3"),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "regions.0.name", "europe-west1"),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "regions.0.primary", "true"),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "regions.1.name", "us-east1"),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "regions.1.primary", "false"),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "regions.2.name", "us-west2"),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "regions.2.primary", "false"),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "serverless.usage_limits.provisioned_virtual_cpus", "8"),
			resource.TestCheckNoResourceAttr(serverlessDataSourceName, "serverless.usage_limits.request_unit_limit"),
			resource.TestCheckNoResourceAttr(serverlessDataSourceName, "serverless.usage_limits.storage_mib_limit"),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "delete_protection", "false"),
		),
	}
}

func legacyServerlessClusterWithSpendLimitStep(
	clusterName string, spendLimit int64,
) resource.TestStep {
	return resource.TestStep{
		// Serverless cluster with spend limit.
		Config: fmt.Sprintf(`
			resource "cockroach_cluster" "test" {
				name           = "%s"
				cloud_provider = "GCP"
				serverless = {
					spend_limit = %d
				}
				regions = [{
					name = "`+testRegion+`"
				}]
			}

			data "cockroach_cluster" "test" {
				id = cockroach_cluster.test.id
			}
			`, clusterName, spendLimit),
		Check: resource.ComposeTestCheckFunc(
			testCheckCockroachClusterExists(serverlessResourceName),
			makeDefaultServerlessResourceChecks(clusterName, "BASIC"),
			resource.TestCheckResourceAttr(serverlessResourceName, "regions.#", "1"),
			resource.TestCheckResourceAttr(serverlessResourceName, "serverless.#", "0"),
			resource.TestCheckResourceAttr(serverlessResourceName, "serverless.spend_limit", strconv.Itoa(int(spendLimit))),
			resource.TestCheckNoResourceAttr(serverlessResourceName, "serverless.usage_limits"),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "regions.#", "1"),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "serverless.#", "0"),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "serverless.usage_limits.request_unit_limit", strconv.Itoa(int(spendLimit*5_000_000*8/10/100))),
			resource.TestCheckResourceAttr(serverlessDataSourceName, "serverless.usage_limits.storage_mib_limit", strconv.Itoa(int(spendLimit*2*1024*2/10/100))),
			resource.TestCheckNoResourceAttr(serverlessDataSourceName, "serverless.usage_limits.provisioned_virtual_cpus"),
		),
	}
}

func makeDefaultServerlessResourceChecks(
	clusterName string, planType client.PlanType,
) resource.TestCheckFunc {
	return resource.ComposeTestCheckFunc(
		resource.TestCheckResourceAttr(serverlessResourceName, "name", clusterName),
		resource.TestCheckResourceAttrSet(serverlessResourceName, "cloud_provider"),
		resource.TestCheckResourceAttrSet(serverlessResourceName, "cockroach_version"),
		resource.TestCheckResourceAttr(serverlessResourceName, "plan", string(planType)),
		resource.TestCheckResourceAttr(serverlessResourceName, "state", string(client.CLUSTERSTATETYPE_CREATED)),
		resource.TestCheckResourceAttr(serverlessDataSourceName, "name", clusterName),
		resource.TestCheckResourceAttrSet(serverlessDataSourceName, "cloud_provider"),
		resource.TestCheckResourceAttrSet(serverlessDataSourceName, "cockroach_version"),
		resource.TestCheckResourceAttr(serverlessDataSourceName, "plan", string(planType)),
		resource.TestCheckResourceAttr(serverlessDataSourceName, "state", string(client.CLUSTERSTATETYPE_CREATED)),
	)
}

func TestAccDedicatedClusterResource(t *testing.T) {
	accTestSetup(t)
	clusterName := fmt.Sprintf("%s-dedicated-%s", tfTestPrefix, GenerateRandomString(3))
	testDedicatedClusterResource(t, clusterName, false)
}

func TestIntegrationDedicatedClusterResource(t *testing.T) {
	clusterName := fmt.Sprintf("%s-dedicated-%s", tfTestPrefix, GenerateRandomString(3))
	clusterID := uuid.Nil.String()
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	initialCluster := client.Cluster{
		Id:               clusterID,
		Name:             clusterName,
		CockroachVersion: minSupportedClusterPatchVersion,
		Plan:             ptr(client.PLANTYPE_ADVANCED),
		CloudProvider:    client.CLOUDPROVIDERTYPE_GCP,
		State:            client.CLUSTERSTATETYPE_CREATED,
		UpgradeStatus:    client.CLUSTERUPGRADESTATUSTYPE_UPGRADE_AVAILABLE,
		Config: client.ClusterConfig{
			Dedicated: &client.DedicatedHardwareConfig{
				NumVirtualCpus: 4,
				StorageGib:     15,
				MemoryGib:      8,
			},
		},
		Regions: []client.Region{
			{
				Name:               testRegion,
				NodeCount:          1,
				PrivateEndpointDns: "test-private-endpoint-dns.gcp-us-central1.crdb-test.io",
			},
		},
		CidrRange: "172.28.0.0/16",
	}

	upgradingCluster := initialCluster
	upgradingCluster.CockroachVersion = latestClusterPatchVersion
	upgradingCluster.UpgradeStatus = client.CLUSTERUPGRADESTATUSTYPE_MAJOR_UPGRADE_RUNNING

	pendingCluster := upgradingCluster
	pendingCluster.UpgradeStatus = client.CLUSTERUPGRADESTATUSTYPE_PENDING_FINALIZATION

	finalizedCluster := pendingCluster
	finalizedCluster.UpgradeStatus = client.CLUSTERUPGRADESTATUSTYPE_FINALIZED

	firstUpdateCluster := finalizedCluster
	firstUpdateCluster.DeleteProtection = ptr(client.DELETEPROTECTIONSTATETYPE_ENABLED)

	secondUpdateCluster := firstUpdateCluster
	secondUpdateCluster.DeleteProtection = ptr(client.DELETEPROTECTIONSTATETYPE_DISABLED)

	scaledCluster := secondUpdateCluster
	scaledCluster.Config.Dedicated = &client.DedicatedHardwareConfig{}
	*scaledCluster.Config.Dedicated = *secondUpdateCluster.Config.Dedicated
	scaledCluster.Config.Dedicated.NumVirtualCpus = 8

	// Creation

	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).
		Return(&initialCluster, nil, nil)
	// This test doesn't modify BackupConfiguration, so we just allow the mocked
	// to be called AnyTimes for simplicity.
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).
		Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().GetClusterSecuritySettings(gomock.Any(), clusterID).
		Return(initialSecuritySettings, httpOk, nil).AnyTimes()
	s.EXPECT().GetCluster(gomock.Any(), clusterID).
		Return(&initialCluster, httpOk, nil).Times(7)

	// Private endpoint services

	privateEndpointServices := client.PrivateEndpointServices{
		Services: []client.PrivateEndpointService{
			{RegionName: testRegion, Status: client.PRIVATEENDPOINTSERVICESTATUSTYPE_AVAILABLE},
		},
	}
	s.EXPECT().CreatePrivateEndpointServices(gomock.Any(), clusterID).
		Return(&privateEndpointServices, nil, nil)
	s.EXPECT().GetCluster(gomock.Any(), clusterID).
		Return(&initialCluster, httpOk, nil)
	s.EXPECT().ListPrivateEndpointServices(gomock.Any(), clusterID).
		Return(&privateEndpointServices, nil, nil).AnyTimes()

	// Upgrade

	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, &client.UpdateClusterSpecification{
		CockroachVersion: ptr(latestClusterMajorVersion),
	}).DoAndReturn(
		func(context.Context, string, *client.UpdateClusterSpecification,
		) (*client.Cluster, *http.Response, error) {
			return &upgradingCluster, httpOk, nil
		},
	)

	s.EXPECT().GetCluster(gomock.Any(), clusterID).
		Return(&upgradingCluster, httpOk, nil)

	// Scale (no-op)

	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).
		DoAndReturn(func(context.Context, string, *client.UpdateClusterSpecification,
		) (*client.Cluster, *http.Response, error) {
			return &pendingCluster, httpOk, nil
		})

	s.EXPECT().GetCluster(gomock.Any(), clusterID).
		Return(&pendingCluster, httpOk, nil).Times(3)

	// Finalize

	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, &client.UpdateClusterSpecification{
		UpgradeStatus: ptr(client.CLUSTERUPGRADESTATUSTYPE_FINALIZED),
	}).DoAndReturn(func(context.Context, string, *client.UpdateClusterSpecification,
	) (*client.Cluster, *http.Response, error) {
		return &finalizedCluster, httpOk, nil
	})

	s.EXPECT().GetCluster(gomock.Any(), clusterID).
		Return(&finalizedCluster, httpOk, nil).Times(6)

	// Import state happens here

	// First Update

	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).
		DoAndReturn(func(context.Context, string, *client.UpdateClusterSpecification,
		) (*client.Cluster, *http.Response, error) {
			currentCluster := &firstUpdateCluster
			return currentCluster, httpOk, nil
		})

	s.EXPECT().GetCluster(gomock.Any(), clusterID).
		Return(&firstUpdateCluster, httpOk, nil).Times(7)

	// Failed Delete Attempt

	// Second Update

	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).
		DoAndReturn(func(context.Context, string, *client.UpdateClusterSpecification,
		) (*client.Cluster, *http.Response, error) {
			currentCluster := &secondUpdateCluster
			return currentCluster, httpOk, nil
		})

	s.EXPECT().GetCluster(gomock.Any(), clusterID).
		Return(&secondUpdateCluster, httpOk, nil).Times(6)

	// Scale

	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).
		DoAndReturn(func(context.Context, string, *client.UpdateClusterSpecification,
		) (*client.Cluster, *http.Response, error) {
			currentCluster := &scaledCluster
			return currentCluster, httpOk, nil
		})

	s.EXPECT().GetCluster(gomock.Any(), clusterID).
		Return(&scaledCluster, httpOk, nil).AnyTimes()

	// Deletion

	s.EXPECT().DeleteCluster(gomock.Any(), clusterID)

	scaleStep := resource.TestStep{
		PreConfig: func() {
			traceMessageStep("Scale the cluster")
		},
		Config: getTestDedicatedClusterResourceConfig(clusterName, latestClusterMajorVersion, false, 8, nil, true),
		Check:  resource.TestCheckResourceAttr("cockroach_cluster.test", "dedicated.num_virtual_cpus", "8"),
	}

	testDedicatedClusterResource(t, clusterName, true, scaleStep)
}

// TestIntegrationDedicatedClusterMachineTypeMigration validates that when the
// server converts instance families with the same vCPU count, the provider
// preserves the user's configured value in state rather than showing drift.
func TestIntegrationDedicatedClusterMachineTypeMigration(t *testing.T) {
	// The API returns a different instance family than what the user configured.
	migratedCluster := client.Cluster{
		Id:               uuid.Nil.String(),
		Name:             "test-cluster",
		CockroachVersion: minSupportedClusterPatchVersion,
		Plan:             ptr(client.PLANTYPE_ADVANCED),
		CloudProvider:    client.CLOUDPROVIDERTYPE_AWS,
		State:            client.CLUSTERSTATETYPE_CREATED,
		Config: client.ClusterConfig{
			Dedicated: &client.DedicatedHardwareConfig{
				MachineType:    "m7g.xlarge",
				NumVirtualCpus: 4,
				StorageGib:     15,
				MemoryGib:      8,
			},
		},
		Regions: []client.Region{
			{
				Name:      "us-east-1",
				NodeCount: 1,
			},
		},
	}

	t.Run("drift suppressed when vCPU count matches", func(t *testing.T) {
		clusterName := fmt.Sprintf("%s-dedicated-mt-%s", tfTestPrefix, GenerateRandomString(3))
		clusterID := migratedCluster.Id
		migratedCluster.Name = clusterName
		if os.Getenv(CockroachAPIKey) == "" {
			os.Setenv(CockroachAPIKey, "fake")
		}

		ctrl := gomock.NewController(t)
		s := mock_client.NewMockService(ctrl)
		defer HookGlobal(&NewService, func(c *client.Client) client.Service {
			return s
		})()

		const resourceName = "cockroach_cluster.test"

		s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).
			Return(&migratedCluster, nil, nil)
		s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).
			Return(initialBackupConfig, httpOk, nil).AnyTimes()
		s.EXPECT().GetClusterSecuritySettings(gomock.Any(), clusterID).
			Return(initialSecuritySettings, httpOk, nil).AnyTimes()
		s.EXPECT().GetCluster(gomock.Any(), clusterID).
			Return(&migratedCluster, httpOk, nil).AnyTimes()
		s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).
			Return(&migratedCluster, httpOk, nil)

		// Deletion
		s.EXPECT().DeleteCluster(gomock.Any(), clusterID).
			Return(nil, httpOk, nil)

		configWithMachineType := func(machineType string) string {
			return fmt.Sprintf(`
resource "cockroach_cluster" "test" {
    name           = "%s"
    cloud_provider = "AWS"
    cockroach_version = "%s"
    dedicated = {
        machine_type = "%s"
        storage_gib  = 15
    }
    regions = [{
        name       = "us-east-1"
        node_count = 1
    }]
}
`, clusterName, minSupportedClusterMajorVersion, machineType)
		}

		resource.Test(t, resource.TestCase{
			IsUnitTest:               true,
			PreCheck:                 func() { testAccPreCheck(t) },
			ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
			Steps: []resource.TestStep{
				{
					PreConfig: func() {
						traceMessageStep("create with m6i.xlarge, server returns m7g.xlarge")
					},
					Config: configWithMachineType("m6i.xlarge"),
					Check: resource.ComposeTestCheckFunc(
						resource.TestCheckResourceAttr(resourceName, "dedicated.machine_type", "m6i.xlarge"),
						resource.TestCheckResourceAttr(resourceName, "dedicated.num_virtual_cpus", "4"),
					),
				},
				{
					PreConfig: func() {
						traceMessageStep("re-apply same config, no changes expected")
					},
					Config: configWithMachineType("m6i.xlarge"),
					Check: resource.ComposeTestCheckFunc(
						resource.TestCheckResourceAttr(resourceName, "dedicated.machine_type", "m6i.xlarge"),
					),
				},
				{
					PreConfig: func() {
						traceMessageStep("user updates config to m7g.xlarge")
					},
					Config: configWithMachineType("m7g.xlarge"),
					Check: resource.ComposeTestCheckFunc(
						resource.TestCheckResourceAttr(resourceName, "dedicated.machine_type", "m7g.xlarge"),
						resource.TestCheckResourceAttr(resourceName, "dedicated.num_virtual_cpus", "4"),
					),
				},
			},
		})

		// Verify the warning diagnostic directly. The terraform test framework
		// doesn't expose warnings, so we call loadClusterToTerraformState
		// to check the content.
		ctx := context.Background()
		plan := &CockroachCluster{
			DedicatedConfig: &DedicatedClusterConfig{
				MachineType: types.StringValue("m6i.xlarge"),
			},
		}
		var state CockroachCluster
		diags := loadClusterToTerraformState(ctx, &migratedCluster, nil, nil, &state, plan)

		require.False(t, diags.HasError(), "expected no errors, got: %v", diags.Errors())
		require.True(t, diags.WarningsCount() > 0, "expected a warning diagnostic for machine type drift")

		found := false
		for _, d := range diags {
			if d.Summary() == "Machine type converted by server" {
				found = true
				require.Contains(t, d.Detail(), "m7g.xlarge")
				require.Contains(t, d.Detail(), "m6i.xlarge")
				require.Contains(t, d.Detail(), "same vCPU count: 4")
				break
			}
		}
		require.True(t, found, "expected warning with summary 'Machine type converted by server'")
		require.Equal(t, "m6i.xlarge", state.DedicatedConfig.MachineType.ValueString())
	})

	t.Run("drift not suppressed when vCPU counts differ", func(t *testing.T) {
		clusterName := fmt.Sprintf("%s-dedicated-mt-err-%s", tfTestPrefix, GenerateRandomString(3))
		clusterID := migratedCluster.Id
		if os.Getenv(CockroachAPIKey) == "" {
			os.Setenv(CockroachAPIKey, "fake")
		}

		ctrl := gomock.NewController(t)
		s := mock_client.NewMockService(ctrl)
		defer HookGlobal(&NewService, func(c *client.Client) client.Service {
			return s
		})()

		// Server returns a different vCPU count than configured.
		differentVCPUCluster := client.Cluster{
			Id:               clusterID,
			Name:             clusterName,
			CockroachVersion: minSupportedClusterPatchVersion,
			Plan:             ptr(client.PLANTYPE_ADVANCED),
			CloudProvider:    client.CLOUDPROVIDERTYPE_AWS,
			State:            client.CLUSTERSTATETYPE_CREATED,
			Config: client.ClusterConfig{
				Dedicated: &client.DedicatedHardwareConfig{
					MachineType:    "m7g.2xlarge",
					NumVirtualCpus: 8,
					StorageGib:     15,
					MemoryGib:      16,
				},
			},
			Regions: []client.Region{
				{
					Name:      "us-east-1",
					NodeCount: 1,
				},
			},
		}

		s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).
			Return(&differentVCPUCluster, nil, nil)
		s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).
			Return(initialBackupConfig, httpOk, nil).AnyTimes()
		s.EXPECT().GetClusterSecuritySettings(gomock.Any(), clusterID).
			Return(initialSecuritySettings, httpOk, nil).AnyTimes()
		s.EXPECT().GetCluster(gomock.Any(), clusterID).
			Return(&differentVCPUCluster, httpOk, nil).AnyTimes()
		s.EXPECT().DeleteCluster(gomock.Any(), clusterID).
			Return(nil, httpOk, nil)

		resource.Test(t, resource.TestCase{
			IsUnitTest:               true,
			PreCheck:                 func() { testAccPreCheck(t) },
			ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
			Steps: []resource.TestStep{
				{
					PreConfig: func() {
						traceMessageStep("create with m6i.xlarge, server returns m7g.2xlarge (different vCPUs)")
					},
					Config: fmt.Sprintf(`
resource "cockroach_cluster" "test" {
    name           = "%s"
    cloud_provider = "AWS"
    cockroach_version = "%s"
    dedicated = {
        machine_type = "m6i.xlarge"
        storage_gib  = 15
    }
    regions = [{
        name       = "us-east-1"
        node_count = 1
    }]
}
`, clusterName, minSupportedClusterMajorVersion),
					ExpectError: regexp.MustCompile(`Provider produced inconsistent result after apply`),
				},
			},
		})
	})
}

// TestAccDedicatedAWSClusterS3VpcEndpointId is an acceptance test that creates
// a real AWS Advanced cluster and verifies that s3_vpc_endpoint_id is populated.
func TestAccDedicatedAWSClusterS3VpcEndpointId(t *testing.T) {
	accTestSetup(t)
	clusterName := fmt.Sprintf("%s-aws-vpce-%s", tfTestPrefix, GenerateRandomString(3))

	cfg := fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name           = "%s"
  cloud_provider = "AWS"
  plan           = "ADVANCED"
  dedicated = {
    storage_gib      = 35
    num_virtual_cpus = 4
  }
  regions = [{
    name       = "us-east-1"
    node_count = 3
  }]
}

data "cockroach_cluster" "test" {
  id = cockroach_cluster.test.id
}
`, clusterName)

	resource.Test(t, resource.TestCase{
		IsUnitTest:               false,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeTestCheckFunc(
					testCheckCockroachClusterExists("cockroach_cluster.test"),
					resource.TestMatchResourceAttr("cockroach_cluster.test", "regions.0.s3_vpc_endpoint_id", regexp.MustCompile(`^vpce-`)),
					resource.TestMatchResourceAttr("data.cockroach_cluster.test", "regions.0.s3_vpc_endpoint_id", regexp.MustCompile(`^vpce-`)),
				),
			},
		},
	})
}

// TestIntegrationDedicatedAWSClusterS3VpcEndpointId validates that
// s3_vpc_endpoint_id is populated for AWS Advanced clusters and
// accessible on both the resource and data source.
func TestIntegrationDedicatedAWSClusterS3VpcEndpointId(t *testing.T) {
	clusterName := fmt.Sprintf("%s-aws-vpce-%s", tfTestPrefix, GenerateRandomString(3))
	clusterID := uuid.Nil.String()
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	cluster := client.Cluster{
		Id:               clusterID,
		Name:             clusterName,
		CockroachVersion: minSupportedClusterPatchVersion,
		Plan:             ptr(client.PLANTYPE_ADVANCED),
		CloudProvider:    client.CLOUDPROVIDERTYPE_AWS,
		State:            client.CLUSTERSTATETYPE_CREATED,
		Config: client.ClusterConfig{
			Dedicated: &client.DedicatedHardwareConfig{
				NumVirtualCpus: 4,
				StorageGib:     35,
				MemoryGib:      16,
			},
		},
		Regions: []client.Region{
			{
				Name:            "us-east-1",
				SqlDns:          "test.aws-us-east-1.crdb.io",
				UiDns:           "admin-test.aws-us-east-1.crdb.io",
				InternalDns:     "internal-test.aws-us-east-1.crdb.io",
				NodeCount:       3,
				S3VpcEndpointId: ptr("vpce-0abc123def456"),
			},
		},
	}

	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).
		Return(&cluster, nil, nil)
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).
		Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().GetClusterSecuritySettings(gomock.Any(), clusterID).
		Return(initialSecuritySettings, httpOk, nil).AnyTimes()
	s.EXPECT().GetCluster(gomock.Any(), clusterID).
		Return(&cluster, httpOk, nil).AnyTimes()
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID)

	cfg := fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name           = "%s"
  cloud_provider = "AWS"
  plan           = "ADVANCED"
  dedicated = {
    storage_gib     = 35
    num_virtual_cpus = 4
  }
  regions = [{
    name       = "us-east-1"
    node_count = 3
  }]
}

data "cockroach_cluster" "test" {
  id = cockroach_cluster.test.id
}
`, clusterName)

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.0.s3_vpc_endpoint_id", "vpce-0abc123def456"),
					resource.TestCheckResourceAttr("data.cockroach_cluster.test", "regions.0.s3_vpc_endpoint_id", "vpce-0abc123def456"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "cloud_provider", "AWS"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "plan", "ADVANCED"),
				),
			},
		},
	})
}

// TestIntegrationDedicatedClusterBYOC validates that BYOC details are passed in
// the create request and are reflected in state.
func TestIntegrationDedicatedClusterBYOC(t *testing.T) {
	clusterName := fmt.Sprintf("%s-dedicated-byoc-%s", tfTestPrefix, GenerateRandomString(3))
	clusterID := uuid.Nil.String()
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	arn := "arn:aws:iam::123456789012:role/CRDB_Test"

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	initialCluster := client.Cluster{
		Id:               clusterID,
		Name:             clusterName,
		CockroachVersion: minSupportedClusterPatchVersion,
		Plan:             ptr(client.PLANTYPE_ADVANCED),
		CloudProvider:    client.CLOUDPROVIDERTYPE_AWS,
		State:            client.CLUSTERSTATETYPE_CREATED,
		Config: client.ClusterConfig{
			Dedicated: &client.DedicatedHardwareConfig{
				NumVirtualCpus: 4,
				StorageGib:     15,
				MemoryGib:      8,
			},
		},
		Regions: []client.Region{{Name: "us-east-1", NodeCount: 1}},
		CustomerCloudAccount: &client.CustomerCloudAccount{
			Aws: &client.AwsCustomerCloudAccount{Arn: arn},
		},
	}

	// Validate CreateCluster receives BYOC details
	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, req *client.CreateClusterRequest) (*client.Cluster, *http.Response, error) {
			if req.Spec.CustomerCloudAccount == nil || req.Spec.CustomerCloudAccount.Aws == nil {
				return nil, nil, fmt.Errorf("missing BYOC details in create request")
			}
			if req.Spec.CustomerCloudAccount.Aws.Arn != arn {
				return nil, nil, fmt.Errorf("unexpected arn: %s", req.Spec.CustomerCloudAccount.Aws.Arn)
			}
			return &initialCluster, httpOk, nil
		},
	)
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).
		Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().GetClusterSecuritySettings(gomock.Any(), clusterID).
		Return(initialSecuritySettings, httpOk, nil).AnyTimes()
	s.EXPECT().GetCluster(gomock.Any(), clusterID).
		Return(&initialCluster, httpOk, nil).AnyTimes()
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID)

	cfg := `
resource "cockroach_cluster" "test" {
  name           = "%s"
  cloud_provider = "AWS"
  dedicated = {
    storage_gib = 15
    num_virtual_cpus = 4
  }
  regions = [{
    name = "us-east-1"
    node_count = 1
  }]
  customer_cloud_account = {
    %s
  }
}

data "cockroach_cluster" "test" {
  id = cockroach_cluster.test.id
}
`

	// Test that a spec with multiple clouds is rejected.
	multipleCloudsSpec := fmt.Sprintf(`
	aws = { arn = "%s" }
	gcp = { service_account_email = "%s" }
`, arn, "test@example.com")
	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      fmt.Sprintf(cfg, clusterName, multipleCloudsSpec),
				ExpectError: regexp.MustCompile(`These attributes cannot be configured together:\s\[customer_cloud_account.aws,customer_cloud_account.gcp\]`),
			},
		},
	})

	// Test that a spec with one cloud is accepted.
	oneCloudSpec := fmt.Sprintf(`aws = { arn = "%s" }`, arn)
	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: fmt.Sprintf(cfg, clusterName, oneCloudSpec),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "customer_cloud_account.aws.arn", arn),
					resource.TestCheckResourceAttr("data.cockroach_cluster.test", "customer_cloud_account.aws.arn", arn),
				),
			},
		},
	})
}

// skipUnlessHeterogeneousEnabled skips heterogeneous machine type acceptance tests
// unless COCKROACH_HETEROGENEOUS_ENABLED is set, since the feature is limited-access
// and only usable in a flag-enabled organization.
func skipUnlessHeterogeneousEnabled(t *testing.T) {
	if os.Getenv(CockroachHeterogeneousEnabled) == "" {
		t.Skip("COCKROACH_HETEROGENEOUS_ENABLED is not set; skipping heterogeneous machine type acceptance test")
	}
}

// TestAccDedicatedClusterHeterogeneous creates a heterogeneous Advanced cluster
// (per-region num_virtual_cpus) against the real API and verifies the values
// round-trip with no drift on re-plan.
func TestAccDedicatedClusterHeterogeneous(t *testing.T) {
	// Runs before the gate below so a replay skips with a catalogued reason
	// rather than looking like an unset flag.
	unrecordedAccTestSetup(t)
	skipUnlessHeterogeneousEnabled(t)
	clusterName := fmt.Sprintf("%s-hetero-%s", tfTestPrefix, GenerateRandomString(3))

	cfg := fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name           = "%s"
  cloud_provider = "GCP"
  plan           = "ADVANCED"
  dedicated = {
    storage_gib = 15
  }
  regions = [
    { name = "`+testRegion+`", node_count = 3, num_virtual_cpus = 4 },
    { name = "`+testSecondRegion+`", node_count = 3, num_virtual_cpus = 8 },
    { name = "`+testThirdRegion+`", node_count = 3, num_virtual_cpus = 8 },
  ]
}

data "cockroach_cluster" "test" {
  id = cockroach_cluster.test.id
}
`, clusterName)

	resource.Test(t, resource.TestCase{
		IsUnitTest:               false,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeTestCheckFunc(
					testCheckCockroachClusterExists("cockroach_cluster.test"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.0.num_virtual_cpus", "4"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.1.num_virtual_cpus", "8"),
					// machine_type is derived and populated from the API even though
					// the user configured only num_virtual_cpus.
					resource.TestCheckResourceAttrSet("cockroach_cluster.test", "regions.0.machine_type"),
					resource.TestCheckResourceAttr("data.cockroach_cluster.test", "regions.0.num_virtual_cpus", "4"),
				),
			},
		},
	})
}

// TestAccDedicatedClusterHomogeneousToHeterogeneous creates a homogeneous Advanced
// cluster and then switches it to per-region (heterogeneous) sizing, exercising the
// real resize path where the cluster-wide num_virtual_cpus/machine_type aggregates
// shift.
func TestAccDedicatedClusterHomogeneousToHeterogeneous(t *testing.T) {
	unrecordedAccTestSetup(t)
	skipUnlessHeterogeneousEnabled(t)
	clusterName := fmt.Sprintf("%s-homo2het-%s", tfTestPrefix, GenerateRandomString(3))

	homogeneousCfg := fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name           = "%s"
  cloud_provider = "GCP"
  plan           = "ADVANCED"
  dedicated = {
    storage_gib      = 15
    num_virtual_cpus = 4
  }
  regions = [
    { name = "`+testRegion+`", node_count = 3 },
    { name = "`+testSecondRegion+`", node_count = 3 },
    { name = "`+testThirdRegion+`", node_count = 3 },
  ]
}
`, clusterName)

	heterogeneousCfg := fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name           = "%s"
  cloud_provider = "GCP"
  plan           = "ADVANCED"
  dedicated = {
    storage_gib = 15
  }
  regions = [
    { name = "`+testRegion+`", node_count = 3, num_virtual_cpus = 4 },
    { name = "`+testSecondRegion+`", node_count = 3, num_virtual_cpus = 8 },
    { name = "`+testThirdRegion+`", node_count = 3, num_virtual_cpus = 8 },
  ]
}
`, clusterName)

	resource.Test(t, resource.TestCase{
		IsUnitTest:               false,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: homogeneousCfg,
				Check: resource.ComposeTestCheckFunc(
					testCheckCockroachClusterExists("cockroach_cluster.test"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "dedicated.num_virtual_cpus", "4"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.#", "3"),
				),
			},
			{
				Config: heterogeneousCfg,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.1.num_virtual_cpus", "8"),
					resource.TestCheckResourceAttrSet("cockroach_cluster.test", "regions.1.machine_type"),
				),
			},
		},
	})
}

// TestIntegrationDedicatedClusterPerRegionMachineType validates that a
// heterogeneous Advanced cluster sends per-region machine specs
// (region_machine_specs) in the create request and omits the cluster-wide
// hardware.machine_spec, and that the per-region values round-trip into state.
func TestIntegrationDedicatedClusterPerRegionMachineType(t *testing.T) {
	clusterName := fmt.Sprintf("%s-dedicated-hetero-%s", tfTestPrefix, GenerateRandomString(3))
	clusterID := uuid.Nil.String()
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	vcpu4 := int32(4)
	vcpu8 := int32(8)
	// The API echoes a machine_type per region (as a real heterogeneous cluster
	// does), even though the user only configured num_virtual_cpus.
	mtSmall := "m6i.xlarge"
	mtLarge := "m6i.2xlarge"
	cluster := client.Cluster{
		Id:               clusterID,
		Name:             clusterName,
		CockroachVersion: minSupportedClusterPatchVersion,
		Plan:             ptr(client.PLANTYPE_ADVANCED),
		CloudProvider:    client.CLOUDPROVIDERTYPE_AWS,
		State:            client.CLUSTERSTATETYPE_CREATED,
		Config: client.ClusterConfig{
			Dedicated: &client.DedicatedHardwareConfig{
				NumVirtualCpus: 4,
				StorageGib:     15,
				MemoryGib:      8,
			},
		},
		Regions: []client.Region{
			{Name: "us-east-1", NodeCount: 1, NumVirtualCpus: &vcpu4, MachineType: &mtSmall},
			{Name: "us-east-2", NodeCount: 1, NumVirtualCpus: &vcpu8, MachineType: &mtLarge},
			{Name: "us-west-2", NodeCount: 1, NumVirtualCpus: &vcpu8, MachineType: &mtLarge},
		},
	}

	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, req *client.CreateClusterRequest) (*client.Cluster, *http.Response, error) {
			ded := req.Spec.Dedicated
			if ded == nil {
				return nil, nil, fmt.Errorf("missing dedicated spec")
			}
			if ded.RegionMachineSpecs == nil {
				return nil, nil, fmt.Errorf("expected region_machine_specs to be set")
			}
			specs := *ded.RegionMachineSpecs
			if specs["us-east-1"].NumVirtualCpus == nil || *specs["us-east-1"].NumVirtualCpus != 4 {
				return nil, nil, fmt.Errorf("unexpected us-east-1 spec: %+v", specs["us-east-1"])
			}
			if specs["us-west-2"].NumVirtualCpus == nil || *specs["us-west-2"].NumVirtualCpus != 8 {
				return nil, nil, fmt.Errorf("unexpected us-west-2 spec: %+v", specs["us-west-2"])
			}
			if len(specs) != 3 {
				return nil, nil, fmt.Errorf("expected 3 region specs, got %d", len(specs))
			}
			if ded.Hardware.MachineSpec != nil {
				return nil, nil, fmt.Errorf("expected hardware.machine_spec to be nil in heterogeneous mode")
			}
			return &cluster, httpOk, nil
		},
	)
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).
		Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().GetClusterSecuritySettings(gomock.Any(), clusterID).
		Return(initialSecuritySettings, httpOk, nil).AnyTimes()
	s.EXPECT().GetCluster(gomock.Any(), clusterID).
		Return(&cluster, httpOk, nil).AnyTimes()
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID).Return(nil, httpOk, nil)

	cfg := fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name              = "%s"
  cloud_provider    = "AWS"
  cockroach_version = "%s"
  dedicated = {
    storage_gib = 15
  }
  regions = [
    { name = "us-east-1", node_count = 1, num_virtual_cpus = 4 },
    { name = "us-east-2", node_count = 1, num_virtual_cpus = 8 },
    { name = "us-west-2", node_count = 1, num_virtual_cpus = 8 },
  ]
}
`, clusterName, minSupportedClusterMajorVersion)

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.0.num_virtual_cpus", "4"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.1.num_virtual_cpus", "8"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.2.num_virtual_cpus", "8"),
					// machine_type is populated from the API even though the user
					// only set num_virtual_cpus, mirroring the cluster-wide path.
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.0.machine_type", "m6i.xlarge"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.1.machine_type", "m6i.2xlarge"),
				),
			},
			{
				// Re-applying the identical config must produce an empty plan. This
				// guards against the per-region machine_type showing a perpetual
				// "(known after apply)" for num_virtual_cpus users.
				Config:   cfg,
				PlanOnly: true,
			},
		},
	})
}

// TestIntegrationDedicatedClusterHeterogeneousToHomogeneous switches a
// heterogeneous Advanced cluster back to cluster-wide (homogeneous) sizing and
// asserts the resulting update request.
func TestIntegrationDedicatedClusterHeterogeneousToHomogeneous(t *testing.T) {
	clusterName := fmt.Sprintf("%s-het2homo-%s", tfTestPrefix, GenerateRandomString(3))
	clusterID := uuid.Nil.String()
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	vcpu4 := int32(4)
	vcpu8 := int32(8)
	mtSmall := "m6i.xlarge"
	mtLarge := "m6i.2xlarge"

	// Heterogeneous starting point: per-region specs, with the API reporting a
	// cluster-wide aggregate (the most common per-region value) in Config.Dedicated.
	heteroCluster := client.Cluster{
		Id:               clusterID,
		Name:             clusterName,
		CockroachVersion: minSupportedClusterPatchVersion,
		Plan:             ptr(client.PLANTYPE_ADVANCED),
		CloudProvider:    client.CLOUDPROVIDERTYPE_AWS,
		State:            client.CLUSTERSTATETYPE_CREATED,
		Config: client.ClusterConfig{
			Dedicated: &client.DedicatedHardwareConfig{NumVirtualCpus: 8, StorageGib: 15, MemoryGib: 16},
		},
		Regions: []client.Region{
			{Name: "us-east-1", NodeCount: 1, NumVirtualCpus: &vcpu4, MachineType: &mtSmall},
			{Name: "us-east-2", NodeCount: 1, NumVirtualCpus: &vcpu8, MachineType: &mtLarge},
			{Name: "us-west-2", NodeCount: 1, NumVirtualCpus: &vcpu8, MachineType: &mtLarge},
		},
	}

	// After switching to cluster-wide 8 vCPU sizing the whole cluster is uniform.
	homoCluster := heteroCluster
	homoCluster.Config.Dedicated = &client.DedicatedHardwareConfig{NumVirtualCpus: 8, StorageGib: 15, MemoryGib: 16}
	homoCluster.Regions = []client.Region{
		{Name: "us-east-1", NodeCount: 1, NumVirtualCpus: &vcpu8, MachineType: &mtLarge},
		{Name: "us-east-2", NodeCount: 1, NumVirtualCpus: &vcpu8, MachineType: &mtLarge},
		{Name: "us-west-2", NodeCount: 1, NumVirtualCpus: &vcpu8, MachineType: &mtLarge},
	}

	// current tracks what GetCluster returns; UpdateCluster flips it to homogeneous.
	current := heteroCluster
	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).Return(&heteroCluster, nil, nil)
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).
		Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().GetClusterSecuritySettings(gomock.Any(), clusterID).
		Return(initialSecuritySettings, httpOk, nil).AnyTimes()
	s.EXPECT().GetCluster(gomock.Any(), clusterID).
		DoAndReturn(func(context.Context, string) (*client.Cluster, *http.Response, error) {
			c := current
			return &c, httpOk, nil
		}).AnyTimes()

	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, spec *client.UpdateClusterSpecification) (*client.Cluster, *http.Response, error) {
			ded := spec.Dedicated
			if ded == nil {
				return nil, nil, fmt.Errorf("expected a dedicated update spec")
			}
			// The switch-back must not carry forward per-region specs from state.
			if ded.RegionMachineSpecs != nil {
				return nil, nil, fmt.Errorf("expected no region_machine_specs when switching to homogeneous, got %+v", *ded.RegionMachineSpecs)
			}
			if ded.Hardware == nil || ded.Hardware.MachineSpec == nil {
				return nil, nil, fmt.Errorf("expected a cluster-wide hardware.machine_spec")
			}
			ms := ded.Hardware.MachineSpec
			if ms.NumVirtualCpus == nil || *ms.NumVirtualCpus != 8 {
				return nil, nil, fmt.Errorf("expected cluster-wide machine_spec of 8 vCPUs, got %+v", *ms)
			}
			current = homoCluster
			return &homoCluster, httpOk, nil
		})
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID).Return(nil, httpOk, nil)

	heteroCfg := fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name              = "%s"
  cloud_provider    = "AWS"
  cockroach_version = "%s"
  dedicated = {
    storage_gib = 15
  }
  regions = [
    { name = "us-east-1", node_count = 1, num_virtual_cpus = 4 },
    { name = "us-east-2", node_count = 1, num_virtual_cpus = 8 },
    { name = "us-west-2", node_count = 1, num_virtual_cpus = 8 },
  ]
}
`, clusterName, minSupportedClusterMajorVersion)

	homoCfg := fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name              = "%s"
  cloud_provider    = "AWS"
  cockroach_version = "%s"
  dedicated = {
    storage_gib      = 15
    num_virtual_cpus = 8
  }
  regions = [
    { name = "us-east-1", node_count = 1 },
    { name = "us-east-2", node_count = 1 },
    { name = "us-west-2", node_count = 1 },
  ]
}
`, clusterName, minSupportedClusterMajorVersion)

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: heteroCfg,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.0.num_virtual_cpus", "4"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.1.num_virtual_cpus", "8"),
				),
			},
			{
				Config: homoCfg,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "dedicated.num_virtual_cpus", "8"),
					// The per-region machine fields must clear on the switch-back.
					resource.TestCheckNoResourceAttr("cockroach_cluster.test", "regions.0.num_virtual_cpus"),
				),
			},
		},
	})
}

// TestIntegrationDedicatedClusterPerRegionUnknownValue verifies that the
// all-or-none validation does not fire falsely when a per-region machine value is
// an unresolved reference at plan time (unknown, not null). Here one region's
// num_virtual_cpus comes from a terraform_data output, which is unknown until
// apply.
func TestIntegrationDedicatedClusterPerRegionUnknownValue(t *testing.T) {
	clusterName := fmt.Sprintf("%s-hetero-unknown-%s", tfTestPrefix, GenerateRandomString(3))
	clusterID := uuid.Nil.String()
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	vcpu4 := int32(4)
	vcpu8 := int32(8)
	cluster := client.Cluster{
		Id:               clusterID,
		Name:             clusterName,
		CockroachVersion: minSupportedClusterPatchVersion,
		Plan:             ptr(client.PLANTYPE_ADVANCED),
		CloudProvider:    client.CLOUDPROVIDERTYPE_AWS,
		State:            client.CLUSTERSTATETYPE_CREATED,
		Config: client.ClusterConfig{
			Dedicated: &client.DedicatedHardwareConfig{NumVirtualCpus: 4, StorageGib: 15, MemoryGib: 8},
		},
		Regions: []client.Region{
			{Name: "us-east-1", NodeCount: 1, NumVirtualCpus: &vcpu4},
			{Name: "us-east-2", NodeCount: 1, NumVirtualCpus: &vcpu8},
			{Name: "us-west-2", NodeCount: 1, NumVirtualCpus: &vcpu8},
		},
	}

	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).Return(&cluster, nil, nil)
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).
		Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().GetClusterSecuritySettings(gomock.Any(), clusterID).
		Return(initialSecuritySettings, httpOk, nil).AnyTimes()
	s.EXPECT().GetCluster(gomock.Any(), clusterID).
		Return(&cluster, httpOk, nil).AnyTimes()
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID).Return(nil, httpOk, nil)

	// terraform_data.cpus.output is unknown at plan time (the resource doesn't
	// exist yet), so regions[1].num_virtual_cpus is unknown during validation.
	cfg := fmt.Sprintf(`
resource "terraform_data" "cpus" {
  input = 8
}
resource "cockroach_cluster" "test" {
  name              = "%s"
  cloud_provider    = "AWS"
  cockroach_version = "%s"
  dedicated = { storage_gib = 15 }
  regions = [
    { name = "us-east-1", node_count = 1, num_virtual_cpus = 4 },
    { name = "us-east-2", node_count = 1, num_virtual_cpus = terraform_data.cpus.output },
    { name = "us-west-2", node_count = 1, num_virtual_cpus = 8 },
  ]
}
`, clusterName, minSupportedClusterMajorVersion)

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.1.num_virtual_cpus", "8"),
				),
			},
		},
	})
}

// TestIntegrationDedicatedClusterPerRegionMachineTypeValidation validates the
// mutual-exclusivity and all-or-none rules for per-region machine types. These
// fail during plan/validation, before any API call.
func TestIntegrationDedicatedClusterPerRegionMachineTypeValidation(t *testing.T) {
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	clusterName := fmt.Sprintf("%s-hetero-val-%s", tfTestPrefix, GenerateRandomString(3))

	cases := []struct {
		name        string
		config      string
		expectError *regexp.Regexp
	}{
		{
			name: "both num_virtual_cpus and machine_type in a region",
			config: fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name           = "%s"
  cloud_provider = "AWS"
  dedicated = { storage_gib = 15 }
  regions = [
    { name = "us-east-1", node_count = 1, num_virtual_cpus = 4, machine_type = "m6i.xlarge" },
  ]
}
`, clusterName),
			expectError: regexp.MustCompile(`mutually exclusive within a region`),
		},
		{
			name: "mixing cluster-wide and per-region",
			config: fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name           = "%s"
  cloud_provider = "AWS"
  dedicated = { storage_gib = 15, num_virtual_cpus = 4 }
  regions = [
    { name = "us-east-1", node_count = 1, num_virtual_cpus = 4 },
  ]
}
`, clusterName),
			expectError: regexp.MustCompile(`not both`),
		},
		{
			name: "partial per-region violates all-or-none",
			config: fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name           = "%s"
  cloud_provider = "AWS"
  dedicated = { storage_gib = 15 }
  regions = [
    { name = "us-east-1", node_count = 1, num_virtual_cpus = 4 },
    { name = "us-east-2", node_count = 1, num_virtual_cpus = 8 },
    { name = "us-west-2", node_count = 1 },
  ]
}
`, clusterName),
			expectError: regexp.MustCompile(`every region must`),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resource.Test(t, resource.TestCase{
				IsUnitTest:               true,
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{
					{
						Config:      tc.config,
						ExpectError: tc.expectError,
					},
				},
			})
		})
	}
}

// TestIntegrationDedicatedClusterPerRegionToClusterWide is a regression test for
// the case where a heterogeneous cluster is switched back to cluster-wide sizing.
// Plan modifiers carry the prior per-region values forward into the plan even
// after the user removes them from config, so the switch must be decided from
// config: the update must send the cluster-wide hardware.machine_spec (not stale
// region_machine_specs), and the post-apply read must not resurrect per-region
// values (which would cause an "inconsistent result after apply" error).
func TestIntegrationDedicatedClusterPerRegionToClusterWide(t *testing.T) {
	clusterName := fmt.Sprintf("%s-hetero-switch-%s", tfTestPrefix, GenerateRandomString(3))
	clusterID := uuid.Nil.String()
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	vcpu4 := int32(4)
	vcpu8 := int32(8)
	heteroCluster := client.Cluster{
		Id:               clusterID,
		Name:             clusterName,
		CockroachVersion: minSupportedClusterPatchVersion,
		Plan:             ptr(client.PLANTYPE_ADVANCED),
		CloudProvider:    client.CLOUDPROVIDERTYPE_AWS,
		State:            client.CLUSTERSTATETYPE_CREATED,
		Config: client.ClusterConfig{
			Dedicated: &client.DedicatedHardwareConfig{NumVirtualCpus: 4, StorageGib: 15, MemoryGib: 8},
		},
		Regions: []client.Region{
			{Name: "us-east-1", NodeCount: 1, NumVirtualCpus: &vcpu4},
			{Name: "us-east-2", NodeCount: 1, NumVirtualCpus: &vcpu8},
			{Name: "us-west-2", NodeCount: 1, NumVirtualCpus: &vcpu8},
		},
	}
	// After the switch, the cluster is homogeneous at 8 vCPUs. The API still
	// reports per-region num_virtual_cpus (all equal), which must NOT leak into
	// state because the user is no longer managing them per region.
	homoCluster := client.Cluster{
		Id:               clusterID,
		Name:             clusterName,
		CockroachVersion: minSupportedClusterPatchVersion,
		Plan:             ptr(client.PLANTYPE_ADVANCED),
		CloudProvider:    client.CLOUDPROVIDERTYPE_AWS,
		State:            client.CLUSTERSTATETYPE_CREATED,
		Config: client.ClusterConfig{
			Dedicated: &client.DedicatedHardwareConfig{NumVirtualCpus: 8, StorageGib: 15, MemoryGib: 16},
		},
		Regions: []client.Region{
			{Name: "us-east-1", NodeCount: 1, NumVirtualCpus: &vcpu8},
			{Name: "us-east-2", NodeCount: 1, NumVirtualCpus: &vcpu8},
			{Name: "us-west-2", NodeCount: 1, NumVirtualCpus: &vcpu8},
		},
	}
	current := &heteroCluster

	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).Return(&heteroCluster, nil, nil)
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).
		Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().GetClusterSecuritySettings(gomock.Any(), clusterID).
		Return(initialSecuritySettings, httpOk, nil).AnyTimes()
	s.EXPECT().GetCluster(gomock.Any(), clusterID).DoAndReturn(
		func(_ context.Context, _ string) (*client.Cluster, *http.Response, error) {
			return current, httpOk, nil
		}).AnyTimes()
	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, spec *client.UpdateClusterSpecification) (*client.Cluster, *http.Response, error) {
			ded := spec.Dedicated
			if ded == nil || ded.Hardware == nil {
				return nil, nil, fmt.Errorf("missing dedicated/hardware in update")
			}
			if ded.RegionMachineSpecs != nil {
				return nil, nil, fmt.Errorf("expected region_machine_specs to be nil when switching to cluster-wide, got %+v", *ded.RegionMachineSpecs)
			}
			if ded.Hardware.MachineSpec == nil || ded.Hardware.MachineSpec.NumVirtualCpus == nil || *ded.Hardware.MachineSpec.NumVirtualCpus != 8 {
				return nil, nil, fmt.Errorf("expected cluster-wide machine_spec num_virtual_cpus=8, got %+v", ded.Hardware.MachineSpec)
			}
			current = &homoCluster
			return &homoCluster, httpOk, nil
		})
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID).Return(nil, httpOk, nil)

	heteroCfg := fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name              = "%s"
  cloud_provider    = "AWS"
  cockroach_version = "%s"
  dedicated = { storage_gib = 15 }
  regions = [
    { name = "us-east-1", node_count = 1, num_virtual_cpus = 4 },
    { name = "us-east-2", node_count = 1, num_virtual_cpus = 8 },
    { name = "us-west-2", node_count = 1, num_virtual_cpus = 8 },
  ]
}
`, clusterName, minSupportedClusterMajorVersion)

	homoCfg := fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name              = "%s"
  cloud_provider    = "AWS"
  cockroach_version = "%s"
  dedicated = { storage_gib = 15, num_virtual_cpus = 8 }
  regions = [
    { name = "us-east-1", node_count = 1 },
    { name = "us-east-2", node_count = 1 },
    { name = "us-west-2", node_count = 1 },
  ]
}
`, clusterName, minSupportedClusterMajorVersion)

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: heteroCfg,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.0.num_virtual_cpus", "4"),
				),
			},
			{
				Config: homoCfg,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "dedicated.num_virtual_cpus", "8"),
					resource.TestCheckNoResourceAttr("cockroach_cluster.test", "regions.0.num_virtual_cpus"),
				),
			},
		},
	})
}

// TestIntegrationDedicatedClusterPerRegionResize is the regression test for the
// resize inconsistency: changing one region's num_virtual_cpus must not leave a
// stale machine_type in the plan (carried by SuppressMachineTypeDrift) that the
// resize invalidates, which would produce "Provider produced inconsistent result
// after apply".
func TestIntegrationDedicatedClusterPerRegionResize(t *testing.T) {
	clusterName := fmt.Sprintf("%s-hetero-resize-%s", tfTestPrefix, GenerateRandomString(3))
	clusterID := uuid.Nil.String()
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	vcpu4 := int32(4)
	vcpu8 := int32(8)
	mtSmall := "m6i.xlarge"
	mtLarge := "m6i.2xlarge"
	baseCluster := func(eastVCPUs int32, eastMT string) client.Cluster {
		e := eastVCPUs
		return client.Cluster{
			Id:               clusterID,
			Name:             clusterName,
			CockroachVersion: minSupportedClusterPatchVersion,
			Plan:             ptr(client.PLANTYPE_ADVANCED),
			CloudProvider:    client.CLOUDPROVIDERTYPE_AWS,
			State:            client.CLUSTERSTATETYPE_CREATED,
			Config: client.ClusterConfig{
				Dedicated: &client.DedicatedHardwareConfig{NumVirtualCpus: eastVCPUs, StorageGib: 15, MemoryGib: 8},
			},
			Regions: []client.Region{
				{Name: "us-east-1", NodeCount: 1, NumVirtualCpus: &e, MachineType: &eastMT},
				{Name: "us-east-2", NodeCount: 1, NumVirtualCpus: &vcpu8, MachineType: &mtLarge},
				{Name: "us-west-2", NodeCount: 1, NumVirtualCpus: &vcpu8, MachineType: &mtLarge},
			},
		}
	}
	hetero := baseCluster(vcpu4, mtSmall)
	resized := baseCluster(vcpu8, mtLarge)
	// The resize changes the cluster-wide derived memory too.
	resized.Config.Dedicated.MemoryGib = 16
	current := &hetero

	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).Return(&hetero, nil, nil)
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).
		Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().GetClusterSecuritySettings(gomock.Any(), clusterID).
		Return(initialSecuritySettings, httpOk, nil).AnyTimes()
	s.EXPECT().GetCluster(gomock.Any(), clusterID).DoAndReturn(
		func(_ context.Context, _ string) (*client.Cluster, *http.Response, error) {
			return current, httpOk, nil
		}).AnyTimes()
	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, spec *client.UpdateClusterSpecification) (*client.Cluster, *http.Response, error) {
			ded := spec.Dedicated
			if ded == nil || ded.RegionMachineSpecs == nil {
				return nil, nil, fmt.Errorf("expected region_machine_specs on resize")
			}
			specs := *ded.RegionMachineSpecs
			if specs["us-east-1"].NumVirtualCpus == nil || *specs["us-east-1"].NumVirtualCpus != 8 {
				return nil, nil, fmt.Errorf("expected us-east-1 resized to 8 vCPUs, got %+v", specs["us-east-1"])
			}
			current = &resized
			return &resized, httpOk, nil
		})
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID).Return(nil, httpOk, nil)

	cfg := func(eastVCPUs int) string {
		return fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name              = "%s"
  cloud_provider    = "AWS"
  cockroach_version = "%s"
  dedicated = { storage_gib = 15 }
  regions = [
    { name = "us-east-1", node_count = 1, num_virtual_cpus = %d },
    { name = "us-east-2", node_count = 1, num_virtual_cpus = 8 },
    { name = "us-west-2", node_count = 1, num_virtual_cpus = 8 },
  ]
}
`, clusterName, minSupportedClusterMajorVersion, eastVCPUs)
	}

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg(4),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.0.num_virtual_cpus", "4"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.0.machine_type", "m6i.xlarge"),
				),
			},
			{
				// Resize us-east-1 4 -> 8. Must apply cleanly (no inconsistent
				// result) and land the new machine_type in state.
				Config: cfg(8),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.0.num_virtual_cpus", "8"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.0.machine_type", "m6i.2xlarge"),
				),
			},
		},
	})
}

// TestIntegrationDedicatedClusterPerRegionRemove is the regression test for the
// region-removal path: the CC API reports the cluster-wide num_virtual_cpus/
// machine_type as the most common per-region value, so removing a region can shift
// that aggregate. ModifyPlan must treat a removal as a resize and mark the
// cluster-wide derived fields unknown, or apply fails with "inconsistent result
// after apply". Starts at 4 regions so the removal leaves 3 (never a 2-region
// cluster).
func TestIntegrationDedicatedClusterPerRegionRemove(t *testing.T) {
	clusterName := fmt.Sprintf("%s-hetero-remove-%s", tfTestPrefix, GenerateRandomString(3))
	clusterID := uuid.Nil.String()
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	vcpu4 := int32(4)
	vcpu8 := int32(8)
	mtSmall := "m6i.xlarge"
	mtLarge := "m6i.2xlarge"
	// Initial cluster: two 8-vCPU and two 4-vCPU regions; the API reports the
	// cluster-wide aggregate as 8 / m6i.2xlarge / 16 GiB.
	base := client.Cluster{
		Id:               clusterID,
		Name:             clusterName,
		CockroachVersion: minSupportedClusterPatchVersion,
		Plan:             ptr(client.PLANTYPE_ADVANCED),
		CloudProvider:    client.CLOUDPROVIDERTYPE_AWS,
		State:            client.CLUSTERSTATETYPE_CREATED,
		Config: client.ClusterConfig{
			Dedicated: &client.DedicatedHardwareConfig{MachineType: mtLarge, NumVirtualCpus: 8, StorageGib: 15, MemoryGib: 16},
		},
		Regions: []client.Region{
			{Name: "us-east-1", NodeCount: 3, NumVirtualCpus: &vcpu8, MachineType: &mtLarge},
			{Name: "us-east-2", NodeCount: 3, NumVirtualCpus: &vcpu8, MachineType: &mtLarge},
			{Name: "us-west-1", NodeCount: 3, NumVirtualCpus: &vcpu4, MachineType: &mtSmall},
			{Name: "us-west-2", NodeCount: 3, NumVirtualCpus: &vcpu4, MachineType: &mtSmall},
		},
	}
	// After removing us-east-1 (an 8-vCPU region), the plurality flips to 4, so the
	// API's reported cluster-wide aggregate shifts to 4 / m6i.xlarge / 8 GiB.
	afterRemoval := client.Cluster{
		Id:               clusterID,
		Name:             clusterName,
		CockroachVersion: minSupportedClusterPatchVersion,
		Plan:             ptr(client.PLANTYPE_ADVANCED),
		CloudProvider:    client.CLOUDPROVIDERTYPE_AWS,
		State:            client.CLUSTERSTATETYPE_CREATED,
		Config: client.ClusterConfig{
			Dedicated: &client.DedicatedHardwareConfig{MachineType: mtSmall, NumVirtualCpus: 4, StorageGib: 15, MemoryGib: 8},
		},
		Regions: []client.Region{
			{Name: "us-east-2", NodeCount: 3, NumVirtualCpus: &vcpu8, MachineType: &mtLarge},
			{Name: "us-west-1", NodeCount: 3, NumVirtualCpus: &vcpu4, MachineType: &mtSmall},
			{Name: "us-west-2", NodeCount: 3, NumVirtualCpus: &vcpu4, MachineType: &mtSmall},
		},
	}
	current := &base

	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).Return(&base, nil, nil)
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).
		Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().GetClusterSecuritySettings(gomock.Any(), clusterID).
		Return(initialSecuritySettings, httpOk, nil).AnyTimes()
	s.EXPECT().GetCluster(gomock.Any(), clusterID).DoAndReturn(
		func(_ context.Context, _ string) (*client.Cluster, *http.Response, error) {
			return current, httpOk, nil
		}).AnyTimes()
	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, spec *client.UpdateClusterSpecification) (*client.Cluster, *http.Response, error) {
			ded := spec.Dedicated
			if ded == nil || ded.RegionNodes == nil {
				return nil, nil, fmt.Errorf("expected region_nodes on region removal")
			}
			if _, ok := (*ded.RegionNodes)["us-east-1"]; ok {
				return nil, nil, fmt.Errorf("expected region_nodes to omit the removed region us-east-1, got %v", *ded.RegionNodes)
			}
			current = &afterRemoval
			return &afterRemoval, httpOk, nil
		})
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID).Return(nil, httpOk, nil)

	fourRegions := fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name              = "%s"
  cloud_provider    = "AWS"
  cockroach_version = "%s"
  dedicated = { storage_gib = 15 }
  regions = [
    { name = "us-east-1", node_count = 3, num_virtual_cpus = 8 },
    { name = "us-east-2", node_count = 3, num_virtual_cpus = 8 },
    { name = "us-west-1", node_count = 3, num_virtual_cpus = 4 },
    { name = "us-west-2", node_count = 3, num_virtual_cpus = 4 },
  ]
}
`, clusterName, minSupportedClusterMajorVersion)
	threeRegions := fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name              = "%s"
  cloud_provider    = "AWS"
  cockroach_version = "%s"
  dedicated = { storage_gib = 15 }
  regions = [
    { name = "us-east-2", node_count = 3, num_virtual_cpus = 8 },
    { name = "us-west-1", node_count = 3, num_virtual_cpus = 4 },
    { name = "us-west-2", node_count = 3, num_virtual_cpus = 4 },
  ]
}
`, clusterName, minSupportedClusterMajorVersion)

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: fourRegions,
				Check:  resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.#", "4"),
			},
			{
				// Removing us-east-1 shifts the cluster-wide aggregate; the apply
				// must succeed (no inconsistent result) and land 3 regions.
				Config: threeRegions,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.#", "3"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.0.num_virtual_cpus", "8"),
				),
			},
		},
	})
}

// TestIntegrationDedicatedClusterClusterWideResize guards the same inconsistency
// on the cluster-wide path: a num_virtual_cpus resize must recompute the
// cluster-wide machine_type rather than carry the stale value forward.
func TestIntegrationDedicatedClusterClusterWideResize(t *testing.T) {
	clusterName := fmt.Sprintf("%s-homo-resize-%s", tfTestPrefix, GenerateRandomString(3))
	clusterID := uuid.Nil.String()
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	homo := func(vcpus int32, mt string) client.Cluster {
		return client.Cluster{
			Id:               clusterID,
			Name:             clusterName,
			CockroachVersion: minSupportedClusterPatchVersion,
			Plan:             ptr(client.PLANTYPE_ADVANCED),
			CloudProvider:    client.CLOUDPROVIDERTYPE_AWS,
			State:            client.CLUSTERSTATETYPE_CREATED,
			Config: client.ClusterConfig{
				Dedicated: &client.DedicatedHardwareConfig{MachineType: mt, NumVirtualCpus: vcpus, StorageGib: 15, MemoryGib: 8},
			},
			Regions: []client.Region{{Name: "us-east-1", NodeCount: 1}},
		}
	}
	small := homo(4, "m6i.xlarge")
	large := homo(8, "m6i.2xlarge")
	large.Config.Dedicated.MemoryGib = 16
	current := &small

	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).Return(&small, nil, nil)
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).
		Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().GetClusterSecuritySettings(gomock.Any(), clusterID).
		Return(initialSecuritySettings, httpOk, nil).AnyTimes()
	s.EXPECT().GetCluster(gomock.Any(), clusterID).DoAndReturn(
		func(_ context.Context, _ string) (*client.Cluster, *http.Response, error) {
			return current, httpOk, nil
		}).AnyTimes()
	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, spec *client.UpdateClusterSpecification) (*client.Cluster, *http.Response, error) {
			ded := spec.Dedicated
			if ded == nil || ded.Hardware == nil || ded.Hardware.MachineSpec == nil {
				return nil, nil, fmt.Errorf("expected cluster-wide machine_spec on resize")
			}
			if ded.Hardware.MachineSpec.NumVirtualCpus == nil || *ded.Hardware.MachineSpec.NumVirtualCpus != 8 {
				return nil, nil, fmt.Errorf("expected cluster-wide resize to 8 vCPUs, got %+v", ded.Hardware.MachineSpec)
			}
			current = &large
			return &large, httpOk, nil
		})
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID).Return(nil, httpOk, nil)

	cfg := func(vcpus int) string {
		return fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name              = "%s"
  cloud_provider    = "AWS"
  cockroach_version = "%s"
  dedicated = { storage_gib = 15, num_virtual_cpus = %d }
  regions = [{ name = "us-east-1", node_count = 1 }]
}
`, clusterName, minSupportedClusterMajorVersion, vcpus)
	}

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg(4),
				Check:  resource.TestCheckResourceAttr("cockroach_cluster.test", "dedicated.machine_type", "m6i.xlarge"),
			},
			{
				Config: cfg(8),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "dedicated.num_virtual_cpus", "8"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "dedicated.machine_type", "m6i.2xlarge"),
				),
			},
		},
	})
}

// TestIntegrationDedicatedClusterHeterogeneousWithCMEKRegion verifies that when a
// region managed by a separate resource (e.g. CMEK) is present on the cluster but
// not in this resource's config, an update sends region_machine_specs covering only
// the config regions while region_nodes includes the externally-managed region. The
// API contract (SDK: "unnamed regions retain their current machine type") makes the
// partial map safe.
func TestIntegrationDedicatedClusterHeterogeneousWithCMEKRegion(t *testing.T) {
	clusterName := fmt.Sprintf("%s-hetero-cmek-%s", tfTestPrefix, GenerateRandomString(3))
	clusterID := uuid.Nil.String()
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	vcpu4 := int32(4)
	vcpu8 := int32(8)
	mtSmall := "m6i.xlarge"
	mtLarge := "m6i.2xlarge"
	// The cluster has three config-managed regions plus us-central-1, which is
	// managed externally (CMEK) and never appears in this resource's config.
	mkCluster := func(eastNodes int32) client.Cluster {
		e := eastNodes
		return client.Cluster{
			Id:               clusterID,
			Name:             clusterName,
			CockroachVersion: minSupportedClusterPatchVersion,
			Plan:             ptr(client.PLANTYPE_ADVANCED),
			CloudProvider:    client.CLOUDPROVIDERTYPE_AWS,
			State:            client.CLUSTERSTATETYPE_CREATED,
			Config: client.ClusterConfig{
				Dedicated: &client.DedicatedHardwareConfig{NumVirtualCpus: 4, StorageGib: 15, MemoryGib: 8},
			},
			Regions: []client.Region{
				{Name: "us-east-1", NodeCount: e, NumVirtualCpus: &vcpu4, MachineType: &mtSmall},
				{Name: "us-east-2", NodeCount: 3, NumVirtualCpus: &vcpu8, MachineType: &mtLarge},
				{Name: "us-west-2", NodeCount: 3, NumVirtualCpus: &vcpu8, MachineType: &mtLarge},
				{Name: "us-central-1", NodeCount: 3, NumVirtualCpus: &vcpu8, MachineType: &mtLarge},
			},
		}
	}
	base := mkCluster(3)
	resized := mkCluster(4)
	current := &base

	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).Return(&base, nil, nil)
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).
		Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().GetClusterSecuritySettings(gomock.Any(), clusterID).
		Return(initialSecuritySettings, httpOk, nil).AnyTimes()
	s.EXPECT().GetCluster(gomock.Any(), clusterID).DoAndReturn(
		func(_ context.Context, _ string) (*client.Cluster, *http.Response, error) {
			return current, httpOk, nil
		}).AnyTimes()
	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, spec *client.UpdateClusterSpecification) (*client.Cluster, *http.Response, error) {
			ded := spec.Dedicated
			if ded == nil || ded.RegionNodes == nil || ded.RegionMachineSpecs == nil {
				return nil, nil, fmt.Errorf("expected region_nodes and region_machine_specs to be set")
			}
			nodes := *ded.RegionNodes
			specs := *ded.RegionMachineSpecs
			if _, ok := nodes["us-central-1"]; !ok {
				return nil, nil, fmt.Errorf("expected region_nodes to include the CMEK region us-central-1, got %v", nodes)
			}
			if _, ok := specs["us-central-1"]; ok {
				return nil, nil, fmt.Errorf("expected region_machine_specs to omit the CMEK region us-central-1, got %v", specs)
			}
			if len(specs) != 3 {
				return nil, nil, fmt.Errorf("expected 3 region_machine_specs (config regions only), got %d", len(specs))
			}
			current = &resized
			return &resized, httpOk, nil
		})
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID).Return(nil, httpOk, nil)

	cfg := func(eastNodes int) string {
		return fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name              = "%s"
  cloud_provider    = "AWS"
  cockroach_version = "%s"
  dedicated = { storage_gib = 15 }
  regions = [
    { name = "us-east-1", node_count = %d, num_virtual_cpus = 4 },
    { name = "us-east-2", node_count = 3, num_virtual_cpus = 8 },
    { name = "us-west-2", node_count = 3, num_virtual_cpus = 8 },
  ]
}
`, clusterName, minSupportedClusterMajorVersion, eastNodes)
	}

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg(3),
				Check: resource.ComposeTestCheckFunc(
					// The externally-managed region is filtered out of this
					// resource's state.
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.#", "3"),
				),
			},
			{
				// Change us-east-1 node_count to force a region update; the CMEK
				// region flows into region_nodes but not region_machine_specs.
				Config: cfg(4),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.0.node_count", "4"),
				),
			},
		},
	})
}

func testDedicatedClusterResource(
	t *testing.T, clusterName string, useMock bool, additionalSteps ...resource.TestStep,
) {
	const (
		resourceName   = "cockroach_cluster.test"
		dataSourceName = "data.cockroach_cluster.test"
	)

	// We can't easily check the exact patch version here because the patch
	// version for real clusters changes too often.
	startsWithMinSupportedMajorVersionRE := regexp.MustCompile(fmt.Sprintf("^%s", minSupportedClusterMajorVersion))
	startsWithLatestMajorVersionRE := regexp.MustCompile(fmt.Sprintf("^%s", latestClusterMajorVersion))
	testSteps := []resource.TestStep{
		{
			PreConfig: func() {
				traceMessageStep("create a cluster")
			},
			Config: getTestDedicatedClusterResourceConfig(clusterName, minSupportedClusterMajorVersion, false, 4, nil, true),
			Check: resource.ComposeTestCheckFunc(
				testCheckCockroachClusterExists(resourceName),
				resource.TestCheckResourceAttr(resourceName, "name", clusterName),
				resource.TestCheckResourceAttrSet(resourceName, "cloud_provider"),
				resource.TestCheckResourceAttrSet(resourceName, "cockroach_version"),
				resource.TestCheckResourceAttr(resourceName, "plan", "ADVANCED"),
				resource.TestCheckResourceAttr(resourceName, "dedicated.cidr_range", "172.28.0.0/16"),
				resource.TestMatchResourceAttr(resourceName, "full_version", startsWithMinSupportedMajorVersionRE),
				resource.TestCheckResourceAttr(resourceName, "dedicated.supports_cluster_virtualization", "true"),
				resource.TestCheckResourceAttr(dataSourceName, "name", clusterName),
				resource.TestCheckResourceAttrSet(dataSourceName, "cloud_provider"),
				resource.TestCheckResourceAttrSet(dataSourceName, "cockroach_version"),
				resource.TestCheckResourceAttr(dataSourceName, "plan", "ADVANCED"),
				resource.TestCheckResourceAttr(dataSourceName, "dedicated.cidr_range", "172.28.0.0/16"),
				resource.TestMatchResourceAttr(dataSourceName, "full_version", startsWithMinSupportedMajorVersionRE),
				resource.TestCheckResourceAttrSet(dataSourceName, "regions.0.private_endpoint_dns"),
			),
		},
		{
			PreConfig: func() {
				traceMessageStep("update the version")
			},
			Config: getTestDedicatedClusterResourceConfig(clusterName, latestClusterMajorVersion, true, 4, nil, true),
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr(resourceName, "cockroach_version", latestClusterMajorVersion),
				resource.TestCheckResourceAttr(dataSourceName, "cockroach_version", latestClusterMajorVersion),
				resource.TestMatchResourceAttr(resourceName, "full_version", startsWithLatestMajorVersionRE),
				resource.TestMatchResourceAttr(dataSourceName, "full_version", startsWithLatestMajorVersionRE),

				// We check for private_endpoint_dns here because it's not available during initial cluster
				// creation. The private_endpoint_dns field is only populated after a PrivateEndpointService
				// resource is created.
				// Note: The data source check is done in the previous test step since the data source
				// has a dependency on cockroach_private_endpoint_services.test, so the read operation
				// won't happen until after the PrivateEndpointService resource is created.
				resource.TestCheckResourceAttrSet(resourceName, "regions.0.private_endpoint_dns"),
			),
		},
		{
			PreConfig: func() {
				traceMessageStep("test import")
			},
			ResourceName: resourceName,
			ImportState:  true,
			// ImportStateVerify used to work with sdkv2 but after the update to
			// terraform-plugin-testing, it no longer works.
			// There is an error:
			//     map[string]string{
			//	 -   "upgrade_status": "PENDING_FINALIZATION",
			//	 +   "upgrade_status": "FINALIZED",
			//	   }
			// My hunch is that this is related to having a separate resource
			// for finalize_version_upgrade which keeps its own state. I've
			// traced through the code and I see the state for the cluster being
			// correctly updated to FINALIZED before the Import is called and it
			// remains so after so I'm unclear why this is failing.  For now its
			// turned off due to this reason.
			ImportStateVerify: false,
		},
		{
			PreConfig: func() {
				traceMessageStep("enable delete protection")
			},
			Config: getTestDedicatedClusterResourceConfig(clusterName, latestClusterMajorVersion, false, 4, ptr(true), true),
			Check:  resource.TestCheckResourceAttr(resourceName, "delete_protection", "true"),
		},
		{
			// Delete step that fails since delete protection is enabled.
			PreConfig: func() {
				traceMessageStep("check failure due to delete protection being enabled")
			},
			Config:      " ",
			Destroy:     true,
			ExpectError: regexp.MustCompile(".*Cannot destroy cluster with delete protection enabled*"),
		},
		{
			PreConfig: func() {
				traceMessageStep("Unset delete protection")
			},
			Config: getTestDedicatedClusterResourceConfig(clusterName, latestClusterMajorVersion, false, 4, ptr(false), true),
			Check:  resource.TestCheckResourceAttr(resourceName, "delete_protection", "false"),
		},
	}
	testSteps = append(testSteps, additionalSteps...)

	resource.Test(t, resource.TestCase{
		IsUnitTest:               useMock,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps:                    testSteps,
	})
}

func testCheckCockroachClusterExists(resourceName string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[resourceName]
		if !ok {
			return fmt.Errorf("not found: %s", resourceName)
		}

		if rs.Primary.ID == "" {
			return fmt.Errorf("no ID is set")
		}

		id := rs.Primary.Attributes["id"]
		log.Printf("[DEBUG] projectID: %s, name %s", rs.Primary.Attributes["id"], rs.Primary.Attributes["name"])

		traceAPICall("GetCluster")
		if _, _, err := testClusterService(id).GetCluster(context.Background(), id); err == nil {
			return nil
		}

		return fmt.Errorf("cluster(%s:%s) does not exist", rs.Primary.Attributes["id"], rs.Primary.ID)
	}
}

func getTestDedicatedClusterResourceConfig(
	name, version string,
	finalize bool,
	vcpus int,
	deleteProtectionEnabled *bool,
	privateEndpointServicesEnabled bool,
) string {
	var deleteProtectionConfig string
	if deleteProtectionEnabled != nil {
		deleteProtectionConfig = fmt.Sprintf("\ndelete_protection = %t\n", *deleteProtectionEnabled)
	}

	var privateEndpointServicesResource string
	var dataSourceDependsOn string
	if privateEndpointServicesEnabled {
		privateEndpointServicesResource =
			`resource "cockroach_private_endpoint_services" "test" {
				cluster_id = cockroach_cluster.test.id
			}`
		dataSourceDependsOn = "depends_on = [cockroach_private_endpoint_services.test]\n"
	}

	config := fmt.Sprintf(`
resource "cockroach_cluster" "test" {
    name           = "%s"
    cloud_provider = "GCP"
    cockroach_version = "%s"
    dedicated = {
	  storage_gib = 15
	  num_virtual_cpus = %d
	  cidr_range = "172.28.0.0/16"
	  supports_cluster_virtualization = true
    }
	regions = [{
		name: "`+testRegion+`"
		node_count: 1
	}]
	%s
}

%s

data "cockroach_cluster" "test" {
    id = cockroach_cluster.test.id
	%s
}
`, name, version, vcpus, deleteProtectionConfig, privateEndpointServicesResource, dataSourceDependsOn)

	if finalize {
		config += fmt.Sprintf(`
resource "cockroach_finalize_version_upgrade" "test" {
	id = cockroach_cluster.test.id
	cockroach_version = "%s"
}
`, version)
	}

	return config
}

type backupCreateConfig struct {
	includeBackupConfig bool
	enabled             *bool
	retention           *int32
	frequency           *int32
}

func getTestClusterWithBackupConfig(clusterName string, config backupCreateConfig) string {

	backupConfigString := ""
	if config.includeBackupConfig {
		backupConfigOptions := ""

		if config.enabled != nil {
			backupConfigOptions = backupConfigOptions + fmt.Sprintf(`
    enabled = %t
`, *config.enabled)
		}
		if config.frequency != nil {
			backupConfigOptions = backupConfigOptions + fmt.Sprintf(`
    frequency_minutes = %d
`, *config.frequency)
		}
		if config.retention != nil {
			backupConfigOptions = backupConfigOptions + fmt.Sprintf(`
    retention_days = %d
`, *config.retention)
		}

		backupConfigString = fmt.Sprintf(`
  backup_config = {%s}
`, backupConfigOptions)
	}

	return fmt.Sprintf(`
	resource "cockroach_cluster" "test" {
		name           = "%s"
		cloud_provider = "GCP"
		plan = "STANDARD"
		serverless = {
			usage_limits = {
				provisioned_virtual_cpus = 2
			}
		}
		regions = [{
			name = "`+testRegion+`"
		}] %s
	}
	`, clusterName, backupConfigString)
}

type parentIDTestConfig struct {
	folderID   *string
	folderName *string
}

func getTestClusterWithParentFolder(clusterName string, config parentIDTestConfig) string {

	parentConfigString := ""
	parentIDString := ""
	if config.folderID != nil {
		parentIDString = fmt.Sprintf(`
	parent_id = "%s"
`, *config.folderID)
	} else if config.folderName != nil {
		parentConfigString = fmt.Sprintf(`
	resource "cockroach_folder" "parent" {
		name = "%s"
		parent_id = "root"
	}
`, *config.folderName)
		parentIDString = `
	parent_id = cockroach_folder.parent.id
`
	}

	return fmt.Sprintf(`%s
	resource "cockroach_cluster" "test" {
		name           = "%s"
		cloud_provider = "GCP"
		plan = "STANDARD"
		serverless = {
			usage_limits = {
				provisioned_virtual_cpus = 2
			}
		}
		regions = [{
			name = "`+testRegion+`"
		}] %s
	}
	`, parentConfigString, clusterName, parentIDString)
}

func TestSortRegionsByPlan(t *testing.T) {
	t.Run("Plan matches cluster", func(t *testing.T) {
		regions := []client.Region{
			{Name: "us-central1"},
			{Name: "us-east1"},
			{Name: "us-west2"},
		}
		plan := []Region{
			{Name: types.StringValue("us-west2")},
			{Name: types.StringValue("us-central1")},
			{Name: types.StringValue("us-east1")},
		}
		sortRegionsByPlan(&regions, plan)
		for i, region := range regions {
			require.Equal(t, plan[i].Name.ValueString(), region.Name)
		}
	})

	t.Run("More regions in cluster than plan", func(t *testing.T) {
		regions := []client.Region{
			{Name: "us-central1"},
			{Name: "us-east1"},
			{Name: "us-west2"},
		}
		plan := []Region{
			{Name: types.StringValue("us-west2")},
			{Name: types.StringValue("us-central1")},
		}
		sortRegionsByPlan(&regions, plan)
		// Planned regions come first in plan order; the plan-absent region
		// (us-east1) sorts to the end rather than colliding at ordinal 0.
		got := []string{}
		for _, r := range regions {
			got = append(got, r.Name)
		}
		require.Equal(t, []string{"us-west2", "us-central1", "us-east1"}, got)
	})

	t.Run("More regions in plan than cluster", func(t *testing.T) {
		regions := []client.Region{
			{Name: "us-central1"},
			{Name: "us-east1"},
		}
		plan := []Region{
			{Name: types.StringValue("us-west2")},
			{Name: types.StringValue("us-central1")},
			{Name: types.StringValue("us-east1")},
		}
		// We really just want to make sure it doesn't panic here.
		sortRegionsByPlan(&regions, plan)
	})
}

func TestGetManagedRegionsS3VpcEndpointId(t *testing.T) {
	t.Run("AWS cluster with s3_vpc_endpoint_id", func(t *testing.T) {
		vpceid := "vpce-0abc123def456"
		regions := []client.Region{
			{
				Name:               "us-east-1",
				SqlDns:             "test.aws-us-east-1.crdb.io",
				UiDns:              "admin-test.aws-us-east-1.crdb.io",
				InternalDns:        "internal-test.aws-us-east-1.crdb.io",
				PrivateEndpointDns: "",
				NodeCount:          3,
				S3VpcEndpointId:    &vpceid,
			},
		}
		plan := []Region{
			{Name: types.StringValue("us-east-1")},
		}
		var diags diag.Diagnostics
		result := getManagedRegions(&regions, plan, client.CLOUDPROVIDERTYPE_AWS, &diags)
		require.Len(t, result, 1)
		require.Equal(t, "vpce-0abc123def456", result[0].S3VpcEndpointId.ValueString())
	})

	t.Run("GCP cluster without s3_vpc_endpoint_id", func(t *testing.T) {
		regions := []client.Region{
			{
				Name:               "us-central1",
				SqlDns:             "test.gcp-us-central1.crdb.io",
				UiDns:              "admin-test.gcp-us-central1.crdb.io",
				PrivateEndpointDns: "private-test.crdb.io",
				NodeCount:          3,
			},
		}
		plan := []Region{
			{Name: types.StringValue("us-central1")},
		}
		var diags diag.Diagnostics
		result := getManagedRegions(&regions, plan, client.CLOUDPROVIDERTYPE_GCP, &diags)
		require.Len(t, result, 1)
		require.Equal(t, "", result[0].S3VpcEndpointId.ValueString())
	})

	t.Run("Data source import with no plan", func(t *testing.T) {
		vpceid := "vpce-0def456abc789"
		regions := []client.Region{
			{
				Name:            "us-west-2",
				NodeCount:       3,
				S3VpcEndpointId: &vpceid,
			},
		}
		var diags diag.Diagnostics
		result := getManagedRegions(&regions, nil, client.CLOUDPROVIDERTYPE_AWS, &diags)
		require.Len(t, result, 1)
		require.Equal(t, "vpce-0def456abc789", result[0].S3VpcEndpointId.ValueString())
	})
}

func TestBuildRegionMachineSpecs(t *testing.T) {
	t.Run("no per-region specs returns false", func(t *testing.T) {
		regions := []Region{
			{Name: types.StringValue("us-east-1")},
			{Name: types.StringValue("us-east-2")},
			{Name: types.StringValue("us-west-2")},
		}
		specs, ok := buildRegionMachineSpecs(regions)
		require.False(t, ok)
		require.Empty(t, specs)
	})

	t.Run("num_virtual_cpus per region", func(t *testing.T) {
		regions := []Region{
			{Name: types.StringValue("us-east-1"), NumVirtualCpus: types.Int64Value(4)},
			{Name: types.StringValue("us-east-2"), NumVirtualCpus: types.Int64Value(8)},
			{Name: types.StringValue("us-west-2"), NumVirtualCpus: types.Int64Value(8)},
		}
		specs, ok := buildRegionMachineSpecs(regions)
		require.True(t, ok)
		require.Len(t, specs, 3)
		require.Equal(t, int32(4), *specs["us-east-1"].NumVirtualCpus)
		require.Nil(t, specs["us-east-1"].MachineType)
		require.Equal(t, int32(8), *specs["us-west-2"].NumVirtualCpus)
	})

	t.Run("machine_type per region", func(t *testing.T) {
		regions := []Region{
			{Name: types.StringValue("us-east-1"), MachineType: types.StringValue("m6i.xlarge")},
			{Name: types.StringValue("us-east-2"), MachineType: types.StringValue("m6i.2xlarge")},
			{Name: types.StringValue("us-west-2"), MachineType: types.StringValue("m6i.2xlarge")},
		}
		specs, ok := buildRegionMachineSpecs(regions)
		require.True(t, ok)
		require.Len(t, specs, 3)
		require.Equal(t, "m6i.xlarge", *specs["us-east-1"].MachineType)
		require.Nil(t, specs["us-east-1"].NumVirtualCpus)
	})
}

func TestGetManagedRegionsMachineType(t *testing.T) {
	vcpu4 := int32(4)
	vcpu8 := int32(8)
	mtEast := "m6i.xlarge"
	mtWest := "m6i.2xlarge"
	apiRegions := func() []client.Region {
		return []client.Region{
			{Name: "us-east-1", NodeCount: 3, NumVirtualCpus: &vcpu4, MachineType: &mtEast},
			{Name: "us-east-2", NodeCount: 3, NumVirtualCpus: &vcpu8, MachineType: &mtWest},
			{Name: "us-west-2", NodeCount: 3, NumVirtualCpus: &vcpu8, MachineType: &mtWest},
		}
	}

	t.Run("num_virtual_cpus user gets machine_type populated from API", func(t *testing.T) {
		// The recommended path: user sets only num_virtual_cpus per region. Both
		// fields must be populated from the API (mirroring the cluster-wide path)
		// so machine_type isn't left null (which would show perpetual drift).
		plan := []Region{
			{Name: types.StringValue("us-east-1"), NumVirtualCpus: types.Int64Value(4)},
			{Name: types.StringValue("us-east-2"), NumVirtualCpus: types.Int64Value(8)},
			{Name: types.StringValue("us-west-2"), NumVirtualCpus: types.Int64Value(8)},
		}
		var diags diag.Diagnostics
		regions := apiRegions()
		result := getManagedRegions(&regions, plan, client.CLOUDPROVIDERTYPE_AWS, &diags)
		require.Len(t, result, 3)
		require.Equal(t, int64(4), result[0].NumVirtualCpus.ValueInt64())
		require.Equal(t, "m6i.xlarge", result[0].MachineType.ValueString())
		require.Equal(t, int64(8), result[1].NumVirtualCpus.ValueInt64())
		require.Equal(t, "m6i.2xlarge", result[1].MachineType.ValueString())
	})

	t.Run("falls back to plan value when API omits a field", func(t *testing.T) {
		// The server echoes nil for a per-region field the user set (e.g. on a
		// feature-flag/older-server edge). State must keep the planned value so we
		// don't produce an "inconsistent result after apply".
		regions := []client.Region{
			{Name: "us-east-1", NodeCount: 3}, // NumVirtualCpus/MachineType nil
		}
		plan := []Region{
			{Name: types.StringValue("us-east-1"), NumVirtualCpus: types.Int64Value(4)},
		}
		var diags diag.Diagnostics
		result := getManagedRegions(&regions, plan, client.CLOUDPROVIDERTYPE_AWS, &diags)
		require.Len(t, result, 1)
		require.Equal(t, int64(4), result[0].NumVirtualCpus.ValueInt64())
		require.True(t, result[0].MachineType.IsNull())
	})

	t.Run("null when plan does not use per-region (homogeneous)", func(t *testing.T) {
		plan := []Region{
			{Name: types.StringValue("us-east-1")},
			{Name: types.StringValue("us-east-2")},
			{Name: types.StringValue("us-west-2")},
		}
		var diags diag.Diagnostics
		regions := apiRegions()
		result := getManagedRegions(&regions, plan, client.CLOUDPROVIDERTYPE_AWS, &diags)
		require.Len(t, result, 3)
		require.True(t, result[0].NumVirtualCpus.IsNull())
		require.True(t, result[0].MachineType.IsNull())
	})

	t.Run("datasource/import populates from API", func(t *testing.T) {
		var diags diag.Diagnostics
		regions := apiRegions()
		result := getManagedRegions(&regions, nil, client.CLOUDPROVIDERTYPE_AWS, &diags)
		require.Len(t, result, 3)
		require.Equal(t, int64(4), result[0].NumVirtualCpus.ValueInt64())
		require.Equal(t, "m6i.xlarge", result[0].MachineType.ValueString())
	})

	t.Run("machine_type drift suppressed when vCPU count matches", func(t *testing.T) {
		converted := "m7g.xlarge" // same 4 vCPUs as configured m6i.xlarge
		regions := []client.Region{
			{Name: "us-east-1", NodeCount: 3, NumVirtualCpus: &vcpu4, MachineType: &converted},
		}
		plan := []Region{
			{Name: types.StringValue("us-east-1"), MachineType: types.StringValue("m6i.xlarge")},
		}
		var diags diag.Diagnostics
		result := getManagedRegions(&regions, plan, client.CLOUDPROVIDERTYPE_AWS, &diags)
		require.Len(t, result, 1)
		require.Equal(t, "m6i.xlarge", result[0].MachineType.ValueString())
		require.True(t, diags.WarningsCount() > 0)
	})
}

func TestResolveMachinePlan(t *testing.T) {
	v4 := types.Int64Value(4)
	v8 := types.Int64Value(8)
	mtA := types.StringValue("m6i.xlarge")
	mtB := types.StringValue("m6i.2xlarge")
	nullI := types.Int64Null()
	nullS := types.StringNull()

	t.Run("num_virtual_cpus drives, unchanged -> machine_type from state", func(t *testing.T) {
		outV, outM, rz := resolveMachinePlan(v4, nullS, v4, mtA, true)
		require.Equal(t, v4, outV)
		require.Equal(t, mtA, outM)
		require.False(t, rz)
	})

	t.Run("num_virtual_cpus drives, changed -> machine_type unknown", func(t *testing.T) {
		outV, outM, rz := resolveMachinePlan(v8, nullS, v4, mtA, true)
		require.Equal(t, v8, outV)
		require.True(t, outM.IsUnknown())
		require.True(t, rz)
	})

	t.Run("num_virtual_cpus drives, unchanged -> machine_type taken by name", func(t *testing.T) {
		// The state machine_type comes from the same-named region, so a reordered
		// list resolves to the correct value (mtB here), not a neighbor's.
		outV, outM, rz := resolveMachinePlan(v8, nullS, v8, mtB, true)
		require.Equal(t, v8, outV)
		require.Equal(t, mtB, outM)
		require.False(t, rz)
	})

	t.Run("machine_type drives, unchanged -> num_virtual_cpus from state", func(t *testing.T) {
		outV, outM, rz := resolveMachinePlan(nullI, mtA, v4, mtA, true)
		require.Equal(t, v4, outV)
		require.Equal(t, mtA, outM)
		require.False(t, rz)
	})

	t.Run("machine_type drives, changed -> num_virtual_cpus unknown", func(t *testing.T) {
		outV, outM, rz := resolveMachinePlan(nullI, mtB, v4, mtA, true)
		require.True(t, outV.IsUnknown())
		require.Equal(t, mtB, outM)
		require.True(t, rz)
	})

	t.Run("new region (no state) -> sibling unknown", func(t *testing.T) {
		outV, outM, rz := resolveMachinePlan(v4, nullS, nullI, nullS, false)
		require.Equal(t, v4, outV)
		require.True(t, outM.IsUnknown())
		require.True(t, rz)
	})

	t.Run("neither set in config -> keep state", func(t *testing.T) {
		outV, outM, rz := resolveMachinePlan(nullI, nullS, v4, mtA, true)
		require.Equal(t, v4, outV)
		require.Equal(t, mtA, outM)
		require.False(t, rz)
	})
}

func TestCoordinateDedicatedMachinePlan(t *testing.T) {
	v4 := types.Int64Value(4)
	v8 := types.Int64Value(8)
	mtSmall := types.StringValue("m6i.xlarge")
	mtLarge := types.StringValue("m6i.2xlarge")
	nullI := types.Int64Null()
	nullS := types.StringNull()

	region := func(name string, vcpus types.Int64, mt types.String) Region {
		return Region{Name: types.StringValue(name), NumVirtualCpus: vcpus, MachineType: mt}
	}
	ded := func(vcpus types.Int64, mt types.String, mem float64) *DedicatedClusterConfig {
		return &DedicatedClusterConfig{NumVirtualCpus: vcpus, MachineType: mt, MemoryGib: types.Float64Value(mem)}
	}

	t.Run("homogeneous resize recomputes machine_type and memory", func(t *testing.T) {
		config := &CockroachCluster{DedicatedConfig: ded(v8, nullS, 8), Regions: []Region{region("us-east-1", nullI, nullS)}}
		state := &CockroachCluster{DedicatedConfig: ded(v4, mtSmall, 8), Regions: []Region{region("us-east-1", nullI, nullS)}}
		plan := &CockroachCluster{DedicatedConfig: ded(v8, mtSmall, 8), Regions: []Region{region("us-east-1", nullI, nullS)}}

		require.True(t, coordinateMachinePlan(config, plan, state))
		require.Equal(t, int64(8), plan.DedicatedConfig.NumVirtualCpus.ValueInt64())
		require.True(t, plan.DedicatedConfig.MachineType.IsUnknown())
		require.True(t, plan.DedicatedConfig.MemoryGib.IsUnknown())
	})

	t.Run("homogeneous no-op leaves the plan untouched", func(t *testing.T) {
		config := &CockroachCluster{DedicatedConfig: ded(v4, nullS, 8), Regions: []Region{region("us-east-1", nullI, nullS)}}
		state := &CockroachCluster{DedicatedConfig: ded(v4, mtSmall, 8), Regions: []Region{region("us-east-1", nullI, nullS)}}
		plan := &CockroachCluster{DedicatedConfig: ded(v4, mtSmall, 8), Regions: []Region{region("us-east-1", nullI, nullS)}}

		require.False(t, coordinateMachinePlan(config, plan, state))
		require.Equal(t, mtSmall, plan.DedicatedConfig.MachineType)
		require.Equal(t, float64(8), plan.DedicatedConfig.MemoryGib.ValueFloat64())
	})

	t.Run("heterogeneous per-region resize recomputes sibling and aggregates", func(t *testing.T) {
		config := &CockroachCluster{DedicatedConfig: ded(nullI, nullS, 8), Regions: []Region{region("us-east-1", v8, nullS), region("us-east-2", v8, nullS)}}
		state := &CockroachCluster{DedicatedConfig: ded(v4, mtSmall, 8), Regions: []Region{region("us-east-1", v4, mtSmall), region("us-east-2", v8, mtLarge)}}
		plan := &CockroachCluster{DedicatedConfig: ded(v4, mtSmall, 8), Regions: []Region{region("us-east-1", v8, mtSmall), region("us-east-2", v8, mtLarge)}}

		require.True(t, coordinateMachinePlan(config, plan, state))
		require.True(t, plan.Regions[0].MachineType.IsUnknown()) // resized region's sibling
		require.Equal(t, mtLarge, plan.Regions[1].MachineType)   // unchanged region kept
		require.True(t, plan.DedicatedConfig.NumVirtualCpus.IsUnknown())
		require.True(t, plan.DedicatedConfig.MachineType.IsUnknown())
		require.True(t, plan.DedicatedConfig.MemoryGib.IsUnknown())
	})

	t.Run("heterogeneous reorder corrects machine_type by name", func(t *testing.T) {
		// Same region set, reordered. The index-wise plan modifiers carried the
		// neighbor's machine_type; coordination must correct each by name and NOT
		// treat this as a resize.
		config := &CockroachCluster{DedicatedConfig: ded(nullI, nullS, 8), Regions: []Region{region("us-east-2", v8, nullS), region("us-east-1", v4, nullS)}}
		state := &CockroachCluster{DedicatedConfig: ded(v4, mtSmall, 8), Regions: []Region{region("us-east-1", v4, mtSmall), region("us-east-2", v8, mtLarge)}}
		plan := &CockroachCluster{DedicatedConfig: ded(v4, mtSmall, 8), Regions: []Region{region("us-east-2", v8, mtSmall), region("us-east-1", v4, mtLarge)}}

		require.True(t, coordinateMachinePlan(config, plan, state))
		require.Equal(t, mtLarge, plan.Regions[0].MachineType)       // us-east-2 corrected
		require.Equal(t, mtSmall, plan.Regions[1].MachineType)       // us-east-1 corrected
		require.False(t, plan.DedicatedConfig.MemoryGib.IsUnknown()) // not a resize
	})

	t.Run("heterogeneous removal recomputes cluster-wide aggregates", func(t *testing.T) {
		config := &CockroachCluster{DedicatedConfig: ded(nullI, nullS, 8), Regions: []Region{region("us-east-2", v8, nullS), region("us-west-2", v4, nullS)}}
		state := &CockroachCluster{DedicatedConfig: ded(v8, mtLarge, 16), Regions: []Region{region("us-east-1", v8, mtLarge), region("us-east-2", v8, mtLarge), region("us-west-2", v4, mtSmall)}}
		plan := &CockroachCluster{DedicatedConfig: ded(v8, mtLarge, 16), Regions: []Region{region("us-east-2", v8, mtLarge), region("us-west-2", v4, mtSmall)}}

		require.True(t, coordinateMachinePlan(config, plan, state))
		require.True(t, plan.DedicatedConfig.NumVirtualCpus.IsUnknown())
		require.True(t, plan.DedicatedConfig.MachineType.IsUnknown())
		require.True(t, plan.DedicatedConfig.MemoryGib.IsUnknown())
	})

	t.Run("switch heterogeneous to cluster-wide clears per-region fields", func(t *testing.T) {
		config := &CockroachCluster{DedicatedConfig: ded(v8, nullS, 8), Regions: []Region{region("us-east-1", nullI, nullS), region("us-east-2", nullI, nullS)}}
		state := &CockroachCluster{DedicatedConfig: ded(v4, mtSmall, 8), Regions: []Region{region("us-east-1", v4, mtSmall), region("us-east-2", v8, mtLarge)}}
		plan := &CockroachCluster{DedicatedConfig: ded(v8, mtSmall, 8), Regions: []Region{region("us-east-1", v4, mtSmall), region("us-east-2", v8, mtLarge)}}

		require.True(t, coordinateMachinePlan(config, plan, state))
		require.True(t, plan.Regions[0].NumVirtualCpus.IsNull())
		require.True(t, plan.Regions[0].MachineType.IsNull())
		require.True(t, plan.Regions[1].NumVirtualCpus.IsNull())
		require.True(t, plan.Regions[1].MachineType.IsNull())
		require.Equal(t, int64(8), plan.DedicatedConfig.NumVirtualCpus.ValueInt64())
		require.True(t, plan.DedicatedConfig.MachineType.IsUnknown())
		require.True(t, plan.DedicatedConfig.MemoryGib.IsUnknown())
	})

	// disk_iops is derived from the machine type and the storage size. These
	// subtests cover the storage side. The machine-type side is already covered
	// by the resize subtests above.
	dedStorage := func(storage, iops types.Int64) *DedicatedClusterConfig {
		return &DedicatedClusterConfig{
			NumVirtualCpus: v4, MachineType: mtSmall, MemoryGib: types.Float64Value(8),
			StorageGib: storage, DiskIops: iops,
		}
	}
	storage15, storage100 := types.Int64Value(15), types.Int64Value(100)
	iops300 := types.Int64Value(300)
	// A fresh slice per use: coordinateMachinePlan mutates plan.Regions,
	// so config, state and plan must not share backing storage.
	regions := func() []Region { return []Region{region("us-east-1", nullI, nullS)} }

	t.Run("storage change recomputes disk_iops", func(t *testing.T) {
		config := &CockroachCluster{DedicatedConfig: dedStorage(storage100, nullI), Regions: regions()}
		state := &CockroachCluster{DedicatedConfig: dedStorage(storage15, iops300), Regions: regions()}
		plan := &CockroachCluster{DedicatedConfig: dedStorage(storage100, iops300), Regions: regions()}

		require.True(t, coordinateMachinePlan(config, plan, state))
		require.True(t, plan.DedicatedConfig.DiskIops.IsUnknown())
		// Not a machine resize, so memory_gib must stay known.
		require.False(t, plan.DedicatedConfig.MemoryGib.IsUnknown())
	})

	t.Run("unknown storage in config recomputes disk_iops", func(t *testing.T) {
		// storage_gib interpolated from a resource that has not been applied yet.
		// Storage may move, so a pinned disk_iops would risk a failed apply.
		unknownStorage := types.Int64Unknown()
		config := &CockroachCluster{DedicatedConfig: dedStorage(unknownStorage, nullI), Regions: regions()}
		state := &CockroachCluster{DedicatedConfig: dedStorage(storage15, iops300), Regions: regions()}
		plan := &CockroachCluster{DedicatedConfig: dedStorage(unknownStorage, iops300), Regions: regions()}

		require.True(t, coordinateMachinePlan(config, plan, state))
		require.True(t, plan.DedicatedConfig.DiskIops.IsUnknown())
	})

	t.Run("unchanged storage keeps disk_iops pinned", func(t *testing.T) {
		config := &CockroachCluster{DedicatedConfig: dedStorage(storage15, nullI), Regions: regions()}
		state := &CockroachCluster{DedicatedConfig: dedStorage(storage15, iops300), Regions: regions()}
		plan := &CockroachCluster{DedicatedConfig: dedStorage(storage15, iops300), Regions: regions()}

		require.False(t, coordinateMachinePlan(config, plan, state))
		require.Equal(t, int64(300), plan.DedicatedConfig.DiskIops.ValueInt64())
	})

	t.Run("disk_iops set in config is left alone across a storage change", func(t *testing.T) {
		iops500 := types.Int64Value(500)
		config := &CockroachCluster{DedicatedConfig: dedStorage(storage100, iops500), Regions: regions()}
		state := &CockroachCluster{DedicatedConfig: dedStorage(storage15, iops300), Regions: regions()}
		plan := &CockroachCluster{DedicatedConfig: dedStorage(storage100, iops500), Regions: regions()}

		require.False(t, coordinateMachinePlan(config, plan, state))
		require.Equal(t, int64(500), plan.DedicatedConfig.DiskIops.ValueInt64())
	})

	t.Run("host resize writes back to the host block", func(t *testing.T) {
		host := func(vcpus types.Int64, mem float64) *HostClusterConfig {
			return &HostClusterConfig{NumVirtualCpus: vcpus, MemoryGib: types.Float64Value(mem)}
		}
		config := &CockroachCluster{HostConfig: host(v8, 8), Regions: regions()}
		state := &CockroachCluster{HostConfig: host(v4, 8), Regions: regions()}
		plan := &CockroachCluster{HostConfig: host(v8, 8), Regions: regions()}

		require.True(t, coordinateMachinePlan(config, plan, state))
		require.Equal(t, int64(8), plan.HostConfig.NumVirtualCpus.ValueInt64())
		require.True(t, plan.HostConfig.MemoryGib.IsUnknown())
	})
}

func TestSimplifyClusterVersion(t *testing.T) {
	t.Run("Normal version", func(t *testing.T) {
		require.Equal(t, "v22.2", simplifyClusterVersion("v22.2.10", false))
	})
	t.Run("Normal version, plan uses preview", func(t *testing.T) {
		require.Equal(t, "v22.2", simplifyClusterVersion("v22.2.10", true))
	})
	t.Run("Preview version", func(t *testing.T) {
		require.Equal(t, "v23.1", simplifyClusterVersion("v23.1.0-beta1", false))
	})
	t.Run("Preview version, plan uses preview", func(t *testing.T) {
		require.Equal(t, "preview", simplifyClusterVersion("v23.1.0-beta1", true))
	})
}

// TestClusterSchemaInSync ensures that if an attribute gets added to the cluster resource,
// it also gets added to the datasource, and vice versa. The attribute properties can be different,
// but the schemas should otherwise be the same.
func TestClusterSchemaInSync(t *testing.T) {
	r := NewClusterResource()
	d := NewClusterDataSource()
	var rSchema framework_resource.SchemaResponse
	var dSchema datasource.SchemaResponse
	r.Schema(context.Background(), framework_resource.SchemaRequest{}, &rSchema)
	d.Schema(context.Background(), datasource.SchemaRequest{}, &dSchema)

	rAttrs := rSchema.Schema.Attributes
	dAttrs := dSchema.Schema.Attributes
	CheckSchemaAttributesMatch(t, rAttrs, dAttrs)
}

func TestIsUpgrade(t *testing.T) {
	_, err := isUpgrade("v22.2", "foo")
	require.Error(t, err)

	upgrade, err := isUpgrade("v24.1", "v24.2")
	require.NoError(t, err)
	require.True(t, upgrade)

	upgrade, err = isUpgrade("v24.1", "v24.3")
	require.NoError(t, err)
	require.True(t, upgrade)

	upgrade, err = isUpgrade("v23.2", "v24.1")
	require.NoError(t, err)
	require.True(t, upgrade)

	upgrade, err = isUpgrade("v24.2", "v24.2")
	require.NoError(t, err)
	require.False(t, upgrade)

	upgrade, err = isUpgrade("v24.2", "v24.1")
	require.NoError(t, err)
	require.False(t, upgrade)

	upgrade, err = isUpgrade("v24.2", "v23.2")
	require.NoError(t, err)
	require.False(t, upgrade)
}

func TestIsDowngrade(t *testing.T) {
	_, err := isDowngrade("v22.2", "foo")
	require.Error(t, err)

	upgrade, err := isDowngrade("v24.2", "v24.1")
	require.NoError(t, err)
	require.True(t, upgrade)

	upgrade, err = isDowngrade("v24.2", "v23.2")
	require.NoError(t, err)
	require.True(t, upgrade)

	upgrade, err = isDowngrade("v24.2", "v24.2")
	require.NoError(t, err)
	require.False(t, upgrade)

	upgrade, err = isDowngrade("v24.1", "v24.2")
	require.NoError(t, err)
	require.False(t, upgrade)

	upgrade, err = isDowngrade("v24.1", "v24.3")
	require.NoError(t, err)
	require.False(t, upgrade)

	upgrade, err = isDowngrade("v23.2", "v24.1")
	require.NoError(t, err)
	require.False(t, upgrade)
}
func TestDerivePlanType(t *testing.T) {
	tests := []struct {
		name     string
		cluster  CockroachCluster
		expected client.PlanType
		err      error
	}{
		{
			name: "Explicit Plan: Advanced",
			cluster: CockroachCluster{
				Plan: types.StringValue("ADVANCED"),
			},
			expected: client.PLANTYPE_ADVANCED,
			err:      nil,
		},
		{
			name: "Explicit Plan: Standard",
			cluster: CockroachCluster{
				Plan: types.StringValue("STANDARD"),
			},
			expected: client.PLANTYPE_STANDARD,
			err:      nil,
		},
		{
			name: "Explicit Plan: BASIC",
			cluster: CockroachCluster{
				Plan: types.StringValue("BASIC"),
			},
			expected: client.PLANTYPE_BASIC,
			err:      nil,
		},
		{
			name: "Explicit Plan: Invalid",
			cluster: CockroachCluster{
				Plan: types.StringValue("asdf"),
			},
			expected: "",
			err:      fmt.Errorf(`invalid plan type "asdf"`),
		},
		{
			name: "Dedicated Config",
			cluster: CockroachCluster{
				DedicatedConfig: &DedicatedClusterConfig{},
			},
			expected: client.PLANTYPE_ADVANCED,
			err:      nil,
		},
		{
			name: "Host Config",
			cluster: CockroachCluster{
				HostConfig: &HostClusterConfig{},
			},
			expected: client.PLANTYPE_ADVANCED,
			err:      nil,
		},
		{
			name: "Serverless Config with Provisioned Resources",
			cluster: CockroachCluster{
				ServerlessConfig: &ServerlessClusterConfig{
					UsageLimits: &UsageLimits{
						ProvisionedVirtualCpus: types.Int64Value(4),
					},
				},
			},
			expected: client.PLANTYPE_STANDARD,
			err:      nil,
		},
		{
			name: "Serverless Config without Provisioned Resources",
			cluster: CockroachCluster{
				ServerlessConfig: &ServerlessClusterConfig{
					UsageLimits: &UsageLimits{},
				},
			},
			expected: client.PLANTYPE_BASIC,
			err:      nil,
		},
		{
			name:     "Underivable Plan",
			cluster:  CockroachCluster{},
			expected: "",
			err:      fmt.Errorf("could not derive plan type, plan must contain either a ServerlessConfig or a DedicatedConfig"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			planType, err := derivePlanType(&tt.cluster)
			if tt.err != nil {
				require.Equal(t, tt.err, err)
			} else {
				require.Equal(t, tt.expected, planType)
			}
		})
	}
}

// TestAccClusterWithLabels is an acceptance test focused only on testing
// the labels parameter. It will be skipped if TF_ACC isn't set.
func TestAccClusterWithLabels(t *testing.T) {
	accTestSetup(t)
	clusterName := fmt.Sprintf("%s-serverless-%s", tfTestPrefix, GenerateRandomString(2))
	folderName := fmt.Sprintf("%s-parent-f-%s", tfTestPrefix, GenerateRandomString(2))
	labels := map[string]string{
		"environment": "test",
		"cost_center": "12345",
		"status":      "active",
	}
	newLabels := map[string]string{
		"environment": "test",
		"cost_center": "23456",
		"status":      "inactive",
	}
	invalidLabels := map[string]string{
		"234environment": "prod",
		"status":         "<>!",
	}
	labelsAboveLimit := make(map[string]string)
	for i := 0; i < validators.ResourceLabelLimit+1; i++ {
		labelsAboveLimit[fmt.Sprintf("key%d", i)] = "value"
	}
	testClusterWithLabels(t, folderName, clusterName, labelsAboveLimit, invalidLabels, labels, newLabels, false /* useMock */)
}

// TestIntegrationClusterWithLabels is an integration test focused only on
// testing the labels parameter.
func TestIntegrationClusterWithLabels(t *testing.T) {
	clusterID := uuid.Nil.String()
	clusterName := fmt.Sprintf("%s-serverless-%s", tfTestPrefix, GenerateRandomString(2))
	labels := map[string]string{
		"environment": "test",
		"cost_center": "12345",
		"status":      "active",
	}
	newLabels := map[string]string{
		"environment": "test",
		"cost_center": "23456",
		"status":      "inactive",
	}
	invalidLabels := map[string]string{
		"234environment": "prod",
		"status":         "<>!",
	}
	labelsAboveLimit := make(map[string]string)
	for i := 0; i < validators.ResourceLabelLimit+1; i++ {
		labelsAboveLimit[fmt.Sprintf("key%d", i)] = "value"
	}

	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	cluster := client.Cluster{
		Id:               clusterID,
		Name:             clusterName,
		CockroachVersion: latestClusterPatchVersion,
		CloudProvider:    "GCP",
		State:            "CREATED",
		Plan:             ptr(client.PLANTYPE_STANDARD),
		Config: client.ClusterConfig{
			Serverless: &client.ServerlessClusterConfig{
				UpgradeType: client.UPGRADETYPETYPE_AUTOMATIC,
				UsageLimits: &client.UsageLimits{
					ProvisionedVirtualCpus: ptr(int64(2)),
				},
				RoutingId: "routing-id",
			},
		},
		Regions: []client.Region{
			{
				Name: testRegion,
			},
		},
		Labels: labels,
	}

	folder := client.FolderResource{
		Name:         "folder987",
		ResourceId:   "00000000-0000-0000-0000-000000000001",
		ParentId:     "root",
		ResourceType: client.FOLDERRESOURCETYPETYPE_FOLDER,
	}

	var regions []string
	for _, region := range cluster.Regions {
		regions = append(regions, region.Name)
	}
	primaryRegion := ""

	// Create folder. Cluster will get moved to this folder at the end of the test.
	s.EXPECT().CreateFolder(gomock.Any(), gomock.Any()).Return(&folder, httpOk, nil)

	// Create cluster with labels.
	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).Return(&cluster, nil, nil)
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).Return(initialBackupConfig, httpOk, nil).AnyTimes()

	// Clear cluster labels.
	s.EXPECT().GetFolder(gomock.Any(), folder.ResourceId).Return(&folder, httpOk, nil).Times(2)
	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&cluster, httpOk, nil).Times(3)

	clusterWithNoLabels := cluster
	clusterWithNoLabels.Labels = map[string]string{}
	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&clusterWithNoLabels, httpOk, nil)
	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, &client.UpdateClusterSpecification{
		Plan:   cluster.Plan,
		Labels: &map[string]string{},
		Serverless: &client.ServerlessClusterUpdateSpecification{
			PrimaryRegion: &primaryRegion,
			Regions:       &regions,
			UsageLimits:   cluster.Config.Serverless.UsageLimits,
		},
	}).Return(&clusterWithNoLabels, httpOk, nil)

	// Add labels back to cluster.
	s.EXPECT().GetFolder(gomock.Any(), folder.ResourceId).Return(&folder, httpOk, nil).Times(2)
	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&clusterWithNoLabels, httpOk, nil).Times(2)

	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&cluster, httpOk, nil)
	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, &client.UpdateClusterSpecification{
		Plan:   cluster.Plan,
		Labels: &labels,
		Serverless: &client.ServerlessClusterUpdateSpecification{
			PrimaryRegion: &primaryRegion,
			Regions:       &regions,
			UsageLimits:   cluster.Config.Serverless.UsageLimits,
		},
	}).Return(&cluster, httpOk, nil)

	// Not passing in labels leaves labels unchanged.
	s.EXPECT().GetFolder(gomock.Any(), folder.ResourceId).Return(&folder, httpOk, nil).Times(2)
	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&cluster, httpOk, nil).Times(2)

	// Update cluster labels.
	s.EXPECT().GetFolder(gomock.Any(), folder.ResourceId).Return(&folder, httpOk, nil).Times(2)
	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&cluster, httpOk, nil).Times(2)

	clusterWithUpdatedLabels := cluster
	clusterWithUpdatedLabels.Labels = newLabels
	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&clusterWithUpdatedLabels, httpOk, nil)
	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, &client.UpdateClusterSpecification{
		Plan:   cluster.Plan,
		Labels: &newLabels,
		Serverless: &client.ServerlessClusterUpdateSpecification{
			PrimaryRegion: &primaryRegion,
			Regions:       &regions,
			UsageLimits:   cluster.Config.Serverless.UsageLimits,
		},
	}).Return(&clusterWithUpdatedLabels, httpOk, nil)

	// Move cluster and leave labels unchanged.
	s.EXPECT().GetFolder(gomock.Any(), folder.ResourceId).Return(&folder, httpOk, nil).Times(2)
	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&clusterWithUpdatedLabels, httpOk, nil).Times(2)

	clusterWithParent := clusterWithUpdatedLabels
	clusterWithParent.ParentId = &folder.ResourceId
	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&clusterWithParent, httpOk, nil)
	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, &client.UpdateClusterSpecification{
		Plan:   cluster.Plan,
		Labels: &newLabels,
		Serverless: &client.ServerlessClusterUpdateSpecification{
			PrimaryRegion: &primaryRegion,
			Regions:       &regions,
			UsageLimits:   cluster.Config.Serverless.UsageLimits,
		},
		ParentId: &folder.ResourceId,
	}).Return(&clusterWithParent, httpOk, nil)

	// Delete.
	s.EXPECT().GetFolder(gomock.Any(), folder.ResourceId).Return(&folder, httpOk, nil)
	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&clusterWithParent, httpOk, nil)

	s.EXPECT().DeleteFolder(gomock.Any(), folder.ResourceId).
		Return(httpOk, nil)
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID).
		Return(nil, httpOk, nil)

	testClusterWithLabels(t, folder.Name, clusterName, labelsAboveLimit, invalidLabels, labels, newLabels, true /* useMock */)
}

func testClusterWithLabels(
	t *testing.T,
	folderName, clusterName string,
	labelsAboveLimit, invalidLabels, labels, newLabels map[string]string,
	useMock bool,
) {
	resource.Test(t, resource.TestCase{
		IsUnitTest:               useMock,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				PreConfig: func() {
					traceMessageStep("create cluster with too many labels")
				},
				Config:      getTestClusterWithLabels(folderName, clusterName, &labelsAboveLimit, false /*moveToFolder*/),
				ExpectError: regexp.MustCompile("must contain at most 50 key-value pairs"),
			},
			{
				PreConfig: func() {
					traceMessageStep("create cluster with invalid labels")
				},
				Config:      getTestClusterWithLabels(folderName, clusterName, &invalidLabels, false /*moveToFolder*/),
				ExpectError: regexp.MustCompile("consist of pairs of keys and optional values"),
			},
			{
				PreConfig: func() {
					traceMessageStep("create cluster with labels")
				},
				Config: getTestClusterWithLabels(folderName, clusterName, &labels, false /*moveToFolder*/),
				Check:  testCheckLabels(serverlessResourceName, labels),
			},
			{
				PreConfig: func() {
					traceMessageStep("clear cluster labels")
				},
				Config: getTestClusterWithLabels(folderName, clusterName, &map[string]string{}, false /*moveToFolder*/),
				Check:  testCheckLabels(serverlessResourceName, nil),
			},
			{
				PreConfig: func() {
					traceMessageStep("add labels back to cluster")
				},
				Config: getTestClusterWithLabels(folderName, clusterName, &labels, false /*moveToFolder*/),
				Check:  testCheckLabels(serverlessResourceName, labels),
			},
			{
				PreConfig: func() {
					traceMessageStep("not passing labels leaves labels unchanged")
				},
				Config: getTestClusterWithLabels(folderName, clusterName, nil, false /*moveToFolder*/),
				Check:  testCheckLabels(serverlessResourceName, labels),
			},
			{
				PreConfig: func() {
					traceMessageStep("update cluster labels")
				},
				Config: getTestClusterWithLabels(folderName, clusterName, &newLabels, false /*moveToFolder*/),
				Check:  testCheckLabels(serverlessResourceName, newLabels),
			},
			{
				PreConfig: func() {
					traceMessageStep("move cluster and leave labels unchanged")
				},
				Config: getTestClusterWithLabels(folderName, clusterName, &newLabels, true /*moveToFolder*/),
				Check:  testCheckLabels(serverlessResourceName, newLabels),
			},
		},
	})
}

func getTestClusterWithLabels(
	folderName, clusterName string, labels *map[string]string, moveToFolder bool,
) string {
	labelsString := ""
	if labels != nil {
		var labelStrings []string
		for k, v := range *labels {
			labelStrings = append(labelStrings, fmt.Sprintf("\"%s\" = \"%s\"", k, v))
		}
		labelsString = fmt.Sprintf(`
		labels = {
			%s
		}
		`, strings.Join(labelStrings, "\n\t\t\t"))
	}

	parentString := ""
	if moveToFolder {
		parentString = "parent_id = cockroach_folder.test_folder.id"
	}

	return fmt.Sprintf(`
	resource "cockroach_folder" "test_folder" {
		name = "%s"
		parent_id = "root"
	}

	resource "cockroach_cluster" "test" {
		name           = "%s"
		cloud_provider = "GCP"
		plan = "STANDARD"
		serverless = {
			usage_limits = {
				provisioned_virtual_cpus = 2
			}
		}
		regions = [{
			name = "`+testRegion+`"
		}] %s%s
	}
	`, folderName, clusterName, labelsString, parentString)
}

// TestIntegrationClusterExternalStateChange tests that the cluster resource
// gracefully handles external state changes without throwing errors.
func TestIntegrationClusterExternalStateChange(t *testing.T) {
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	clusterName := fmt.Sprintf("%s-status-change-%s", tfTestPrefix, GenerateRandomString(4))
	clusterID := uuid.Nil.String()

	// Create initial cluster with CREATED status.
	initialCluster := &client.Cluster{
		Id:               clusterID,
		Name:             clusterName,
		CockroachVersion: latestClusterPatchVersion,
		CloudProvider:    "GCP",
		State:            client.CLUSTERSTATETYPE_CREATED,
		Plan:             ptr(client.PLANTYPE_STANDARD),
		Config: client.ClusterConfig{
			Serverless: &client.ServerlessClusterConfig{
				UpgradeType: client.UPGRADETYPETYPE_AUTOMATIC,
				UsageLimits: &client.UsageLimits{
					ProvisionedVirtualCpus: ptr(int64(2)),
				},
				RoutingId: "routing-id",
			},
		},
		Regions: []client.Region{
			{
				Name: testRegion,
			},
		},
	}

	// Create cluster with changed status (simulating external change).
	lockedCluster := *initialCluster
	lockedCluster.State = client.CLUSTERSTATETYPE_LOCKED

	// Update the cluster's region in the second test step. This simulates a Terraform
	// update that triggers a read on the resource, where a computed field has drifted
	// from the Terraform state. The test ensures no error is thrown in this scenario.
	updatedCluster := *initialCluster
	updatedCluster.Regions = []client.Region{
		{
			Name: testSecondRegion,
		},
	}

	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).Return(initialCluster, nil, nil)
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).Return(initialBackupConfig, httpOk, nil).AnyTimes()

	// First few calls return CREATED state, then return LOCKED state to simulate external change.
	// Eventually, the cluster is back to CREATED state.
	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(initialCluster, httpOk, nil).Times(2)
	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&lockedCluster, httpOk, nil)
	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(initialCluster, httpOk, nil).Times(2)

	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).Return(&updatedCluster, httpOk, nil)
	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&updatedCluster, httpOk, nil).AnyTimes()

	s.EXPECT().DeleteCluster(gomock.Any(), clusterID).Return(nil, nil, nil)

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				PreConfig: func() {
					traceMessageStep("create cluster with initial region")
				},
				Config: fmt.Sprintf(`
					resource "cockroach_cluster" "test" {
						name           = "%s"
						cloud_provider = "GCP"
						plan           = "STANDARD"
						serverless = {
							usage_limits = {
								provisioned_virtual_cpus = 2
							}
						}
						regions = [{
							name = "`+testRegion+`"
						}]
					}
				`, clusterName),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "name", clusterName),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.0.name", testRegion),
				),
			},
			{
				PreConfig: func() {
					traceMessageStep("update region to trigger read that detects external cluster status drift")
				},
				Config: fmt.Sprintf(`
					resource "cockroach_cluster" "test" {
						name           = "%s"
						cloud_provider = "GCP"
						plan           = "STANDARD"
						serverless = {
							usage_limits = {
								provisioned_virtual_cpus = 2
							}
						}
						regions = [{
							name = "`+testSecondRegion+`"
						}]
					}
				`, clusterName),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "name", clusterName),
					// Verify the region was successfully updated.
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.0.name", testSecondRegion),
				),
			},
		},
	})
}

func TestByocEqual(t *testing.T) {
	tests := []struct {
		name string
		a    *CustomerCloudAccount
		b    *CustomerCloudAccount
		want bool
	}{
		{
			name: "aws equal",
			a:    &CustomerCloudAccount{Aws: &AwsCustomerCloudAccount{Arn: types.StringValue("arn:aws:iam::123456789012:role/CRDB_Test")}},
			b:    &CustomerCloudAccount{Aws: &AwsCustomerCloudAccount{Arn: types.StringValue("arn:aws:iam::123456789012:role/CRDB_Test")}},
			want: true,
		},
		{
			name: "aws not equal",
			a:    &CustomerCloudAccount{Aws: &AwsCustomerCloudAccount{Arn: types.StringValue("arn:aws:iam::123456789012:role/CRDB_Test")}},
			b:    &CustomerCloudAccount{Aws: &AwsCustomerCloudAccount{Arn: types.StringValue("arn:aws:iam::123456789012:role/CRDB_Test2")}},
			want: false,
		},
		{
			name: "gcp equal",
			a:    &CustomerCloudAccount{Gcp: &GcpCustomerCloudAccount{ServiceAccountEmail: types.StringValue("test@example.com")}},
			b:    &CustomerCloudAccount{Gcp: &GcpCustomerCloudAccount{ServiceAccountEmail: types.StringValue("test@example.com")}},
			want: true,
		},
		{
			name: "gcp not equal",
			a:    &CustomerCloudAccount{Gcp: &GcpCustomerCloudAccount{ServiceAccountEmail: types.StringValue("test@example.com")}},
			b:    &CustomerCloudAccount{Gcp: &GcpCustomerCloudAccount{ServiceAccountEmail: types.StringValue("test@example.com2")}},
			want: false,
		},
		{
			name: "azure equal",
			a:    &CustomerCloudAccount{Azure: &AzureCustomerCloudAccount{SubscriptionId: types.StringValue("123456789012"), TenantId: types.StringValue("123456789012")}},
			b:    &CustomerCloudAccount{Azure: &AzureCustomerCloudAccount{SubscriptionId: types.StringValue("123456789012"), TenantId: types.StringValue("123456789012")}},
			want: true,
		},
		{
			name: "azure not equal",
			a:    &CustomerCloudAccount{Azure: &AzureCustomerCloudAccount{SubscriptionId: types.StringValue("123456789012"), TenantId: types.StringValue("123456789012")}},
			b:    &CustomerCloudAccount{Azure: &AzureCustomerCloudAccount{SubscriptionId: types.StringValue("123456789012"), TenantId: types.StringValue("1234567890122")}},
			want: false,
		},
		{
			name: "equal nil",
			a:    &CustomerCloudAccount{},
			b:    &CustomerCloudAccount{},
			want: true,
		},
		{
			name: "not equal nil",
			a:    &CustomerCloudAccount{},
			b:    &CustomerCloudAccount{Aws: &AwsCustomerCloudAccount{Arn: types.StringValue("arn:aws:iam::123456789012:role/CRDB_Test")}},
			want: false,
		},
		{
			name: "not equal different clouds",
			a:    &CustomerCloudAccount{Aws: &AwsCustomerCloudAccount{Arn: types.StringValue("arn:aws:iam::123456789012:role/CRDB_Test")}},
			b:    &CustomerCloudAccount{Gcp: &GcpCustomerCloudAccount{ServiceAccountEmail: types.StringValue("test@example.com")}},
			want: false,
		},
		{
			name: "both unset",
			a:    nil,
			b:    nil,
			want: true,
		},
		{
			name: "one unset",
			a:    nil,
			b:    &CustomerCloudAccount{Aws: &AwsCustomerCloudAccount{Arn: types.StringValue("arn:aws:iam::123456789012:role/CRDB_Test")}},
			want: false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			equal := byocEqual(test.a, test.b)
			require.Equal(t, test.want, equal)
		})
	}
}

// TestIntegrationClusterLabelOnlyPlanNoise validates that changing a single label
// does not report unrelated computed attributes as "known after apply". Every
// attribute asserted here is server-assigned but stable across an update.
func TestIntegrationClusterLabelOnlyPlanNoise(t *testing.T) {
	clusterName := fmt.Sprintf("%s-label-noise-%s", tfTestPrefix, GenerateRandomString(3))
	clusterID := uuid.Nil.String()
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	region := func(name string) client.Region {
		return client.Region{
			Name:            name,
			NodeCount:       3,
			SqlDns:          fmt.Sprintf("%s.sql.example.com", name),
			UiDns:           fmt.Sprintf("%s.ui.example.com", name),
			InternalDns:     fmt.Sprintf("%s.internal.example.com", name),
			S3VpcEndpointId: ptr(fmt.Sprintf("vpce-%s", name)),
		}
	}
	cluster := func(labels map[string]string) *client.Cluster {
		return &client.Cluster{
			Id:               clusterID,
			Name:             clusterName,
			CockroachVersion: minSupportedClusterPatchVersion,
			Plan:             ptr(client.PLANTYPE_ADVANCED),
			CloudProvider:    client.CLOUDPROVIDERTYPE_AWS,
			State:            client.CLUSTERSTATETYPE_CREATED,
			AccountId:        ptr("account-12345"),
			ParentId:         ptr("root"),
			DeleteProtection: ptr(client.DELETEPROTECTIONSTATETYPE_DISABLED),
			Labels:           labels,
			Config: client.ClusterConfig{
				Dedicated: &client.DedicatedHardwareConfig{
					MachineType: "m6i.xlarge", NumVirtualCpus: 4, StorageGib: 15, MemoryGib: 8,
				},
			},
			Regions: []client.Region{region("us-east-1"), region("us-west-2")},
		}
	}

	before := cluster(map[string]string{"environment": "staging"})
	after := cluster(map[string]string{"environment": "production"})
	current := before

	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).Return(before, nil, nil)
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).
		Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().GetClusterSecuritySettings(gomock.Any(), clusterID).
		Return(initialSecuritySettings, httpOk, nil).AnyTimes()
	s.EXPECT().GetCluster(gomock.Any(), clusterID).DoAndReturn(
		func(_ context.Context, _ string) (*client.Cluster, *http.Response, error) {
			return current, httpOk, nil
		}).AnyTimes()
	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, _ *client.UpdateClusterSpecification) (*client.Cluster, *http.Response, error) {
			current = after
			return after, httpOk, nil
		})
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID).Return(nil, httpOk, nil)

	cfg := func(env string) string {
		return fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name              = "%s"
  cloud_provider    = "AWS"
  cockroach_version = "%s"
  dedicated = { storage_gib = 15, num_virtual_cpus = 4 }
  regions = [
    { name = "us-east-1", node_count = 3 },
    { name = "us-west-2", node_count = 3 },
  ]
  labels = { environment = "%s" }
}
`, clusterName, minSupportedClusterMajorVersion, env)
	}

	// Attributes that must stay known in the plan for a label-only change.
	quietPaths := []tfjsonpath.Path{
		tfjsonpath.New("account_id"),
		tfjsonpath.New("parent_id"),
		tfjsonpath.New("delete_protection"),
		tfjsonpath.New("regions").AtSliceIndex(0).AtMapKey("sql_dns"),
		tfjsonpath.New("regions").AtSliceIndex(0).AtMapKey("ui_dns"),
		tfjsonpath.New("regions").AtSliceIndex(0).AtMapKey("internal_dns"),
		tfjsonpath.New("regions").AtSliceIndex(0).AtMapKey("private_endpoint_dns"),
		tfjsonpath.New("regions").AtSliceIndex(0).AtMapKey("s3_vpc_endpoint_id"),
		tfjsonpath.New("regions").AtSliceIndex(1).AtMapKey("sql_dns"),
		tfjsonpath.New("regions").AtSliceIndex(1).AtMapKey("ui_dns"),
		tfjsonpath.New("regions").AtSliceIndex(1).AtMapKey("internal_dns"),
		tfjsonpath.New("regions").AtSliceIndex(1).AtMapKey("private_endpoint_dns"),
		tfjsonpath.New("regions").AtSliceIndex(1).AtMapKey("s3_vpc_endpoint_id"),
	}
	quietChecks := make([]plancheck.PlanCheck, 0, len(quietPaths))
	for _, p := range quietPaths {
		quietChecks = append(quietChecks, plancheck.ExpectKnownValue("cockroach_cluster.test", p, knownvalue.NotNull()))
	}

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("staging")},
			{
				Config: cfg("production"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: quietChecks,
				},
			},
		},
	})
}

// TestIntegrationServerlessPlanTypeChangeAccountId validates that moving a
// serverless cluster between plan types marks account_id unknown. The hosting
// project differs per plan type, so a value pinned to prior state would fail
// the apply as an inconsistent result.
func TestIntegrationServerlessPlanTypeChangeAccountId(t *testing.T) {
	clusterName := fmt.Sprintf("%s-plan-acct-%s", tfTestPrefix, GenerateRandomString(3))
	clusterID := uuid.Nil.String()
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	cluster := func(planType client.PlanType, accountID string, usageLimits *client.UsageLimits) *client.Cluster {
		return &client.Cluster{
			Id:               clusterID,
			Name:             clusterName,
			CockroachVersion: latestClusterPatchVersion,
			CloudProvider:    "GCP",
			State:            client.CLUSTERSTATETYPE_CREATED,
			Plan:             ptr(planType),
			AccountId:        ptr(accountID),
			Config: client.ClusterConfig{
				Serverless: &client.ServerlessClusterConfig{
					RoutingId:   "routing-id",
					UpgradeType: client.UPGRADETYPETYPE_AUTOMATIC,
					UsageLimits: usageLimits,
				},
			},
			Regions: []client.Region{{Name: testRegion}},
		}
	}

	// BASIC clusters report an empty account_id. STANDARD clusters report the
	// shared serverless project.
	basic := cluster(client.PLANTYPE_BASIC, "", nil)
	standard := cluster(client.PLANTYPE_STANDARD, "crl-prod-p99", &client.UsageLimits{
		ProvisionedVirtualCpus: ptr(int64(6)),
	})
	current := basic

	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).Return(basic, nil, nil)
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).
		Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().GetCluster(gomock.Any(), clusterID).DoAndReturn(
		func(_ context.Context, _ string) (*client.Cluster, *http.Response, error) {
			return current, httpOk, nil
		}).AnyTimes()
	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, spec *client.UpdateClusterSpecification) (*client.Cluster, *http.Response, error) {
			if spec.Plan != nil && *spec.Plan == client.PLANTYPE_BASIC {
				current = basic
			} else {
				current = standard
			}
			return current, httpOk, nil
		}).AnyTimes()
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID).Return(nil, httpOk, nil)

	cfg := func(planAttr, serverless string) string {
		return fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name           = "%s"
  cloud_provider = "GCP"
  %s
  serverless     = %s
  regions        = [{ name = "`+testRegion+`" }]
}
`, clusterName, planAttr, serverless)
	}

	accountIDUnknown := resource.ConfigPlanChecks{
		PreApply: []plancheck.PlanCheck{
			plancheck.ExpectUnknownValue("cockroach_cluster.test", tfjsonpath.New("account_id")),
		},
	}

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("", "{}")},
			// Config leaves plan unset, so the plan type is implied by the
			// usage limits and both plan and account_id must go unknown.
			{
				Config: cfg("", "{ usage_limits = { provisioned_virtual_cpus = 6 } }"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: append(accountIDUnknown.PreApply,
						plancheck.ExpectUnknownValue("cockroach_cluster.test", tfjsonpath.New("plan")),
					),
				},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "account_id", "crl-prod-p99"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "plan", "STANDARD"),
				),
			},
			// Config sets the plan explicitly, so only account_id goes unknown.
			{
				Config:           cfg(`plan = "BASIC"`, "{}"),
				ConfigPlanChecks: accountIDUnknown,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "account_id", ""),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "plan", "BASIC"),
				),
			},
		},
	})
}

// TestIntegrationDedicatedClusterStorageResizeDiskIops validates that growing
// storage_gib marks the server-derived disk_iops unknown, and that memory_gib,
// which is derived from the machine type alone, stays known.
func TestIntegrationDedicatedClusterStorageResizeDiskIops(t *testing.T) {
	clusterName := fmt.Sprintf("%s-storage-iops-%s", tfTestPrefix, GenerateRandomString(3))
	clusterID := uuid.Nil.String()
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	// Same machine type throughout, so memory_gib is stable. Only storage grows,
	// and the server-derived disk_iops grows with it.
	cluster := func(storageGib, diskIops int32) *client.Cluster {
		return &client.Cluster{
			Id:               clusterID,
			Name:             clusterName,
			CockroachVersion: minSupportedClusterPatchVersion,
			Plan:             ptr(client.PLANTYPE_ADVANCED),
			CloudProvider:    client.CLOUDPROVIDERTYPE_AWS,
			State:            client.CLUSTERSTATETYPE_CREATED,
			Config: client.ClusterConfig{
				Dedicated: &client.DedicatedHardwareConfig{
					MachineType:    "m6i.xlarge",
					NumVirtualCpus: 4,
					MemoryGib:      8,
					StorageGib:     storageGib,
					DiskIops:       diskIops,
				},
			},
			Regions: []client.Region{{Name: "us-east-1", NodeCount: 3}},
		}
	}

	before := cluster(15, 300)
	after := cluster(100, 3000)
	current := before

	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).Return(before, nil, nil)
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).
		Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().GetClusterSecuritySettings(gomock.Any(), clusterID).
		Return(initialSecuritySettings, httpOk, nil).AnyTimes()
	s.EXPECT().GetCluster(gomock.Any(), clusterID).DoAndReturn(
		func(_ context.Context, _ string) (*client.Cluster, *http.Response, error) {
			return current, httpOk, nil
		}).AnyTimes()
	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, _ *client.UpdateClusterSpecification) (*client.Cluster, *http.Response, error) {
			current = after
			return after, httpOk, nil
		})
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID).Return(nil, httpOk, nil)

	// disk_iops is deliberately absent from config so the server derives it.
	cfg := func(storageGib int) string {
		return fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name              = "%s"
  cloud_provider    = "AWS"
  cockroach_version = "%s"
  dedicated = { storage_gib = %d, num_virtual_cpus = 4 }
  regions = [{ name = "us-east-1", node_count = 3 }]
}
`, clusterName, minSupportedClusterMajorVersion, storageGib)
	}

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg(15),
				Check:  resource.TestCheckResourceAttr("cockroach_cluster.test", "dedicated.disk_iops", "300"),
			},
			{
				Config: cfg(100),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						// Derived from storage: must be recomputed.
						plancheck.ExpectUnknownValue("cockroach_cluster.test",
							tfjsonpath.New("dedicated").AtMapKey("disk_iops")),
						// Derived from the machine type only: must stay known.
						plancheck.ExpectKnownValue("cockroach_cluster.test",
							tfjsonpath.New("dedicated").AtMapKey("memory_gib"),
							knownvalue.Float64Exact(8)),
					},
				},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "dedicated.disk_iops", "3000"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "dedicated.storage_gib", "100"),
				),
			},
		},
	})
}

// TestLoadClusterToTerraformStateEditionPlanExclusivity verifies that the read
// path reports exactly one of plan or edition, keeping the other null so the
// unreported axis does not produce a perpetual diff.
func TestLoadClusterToTerraformStateEditionPlanExclusivity(t *testing.T) {
	ctx := context.Background()
	base := client.Cluster{
		Id:               uuid.Must(uuid.NewRandom()).String(),
		Name:             "exclusivity-test",
		CockroachVersion: minSupportedClusterPatchVersion,
		CloudProvider:    client.CLOUDPROVIDERTYPE_AWS,
		State:            client.CLUSTERSTATETYPE_CREATED,
	}

	t.Run("edition set reports edition, nulls plan", func(t *testing.T) {
		edition := client.EDITIONTYPE_STANDARD
		cluster := base
		cluster.Edition = &edition

		var state CockroachCluster
		diags := loadClusterToTerraformState(ctx, &cluster, nil, nil, &state, nil)
		require.False(t, diags.HasError(), "unexpected errors: %v", diags.Errors())
		require.Equal(t, string(client.EDITIONTYPE_STANDARD), state.Edition.ValueString())
		require.True(t, state.Plan.IsNull(), "plan should be null when edition is reported")
	})

	t.Run("no edition reports plan, nulls edition", func(t *testing.T) {
		cluster := base
		cluster.Plan = ptr(client.PLANTYPE_ADVANCED)

		var state CockroachCluster
		diags := loadClusterToTerraformState(ctx, &cluster, nil, nil, &state, nil)
		require.False(t, diags.HasError(), "unexpected errors: %v", diags.Errors())
		require.Equal(t, string(client.PLANTYPE_ADVANCED), state.Plan.ValueString())
		require.True(t, state.Edition.IsNull(), "edition should be null when plan is reported")
	})
}

// checkImportedClusterState accepts a settled cluster, or one locked for
// maintenance the cluster started on its own. The apply waits for the cluster to
// reach CREATED, but its state can change after that without an API call, so
// ImportStateVerify can't compare state and operation_status against what the
// apply recorded. Every other combination follows an API call these tests don't
// make.
func checkImportedClusterState(s []*terraform.InstanceState) error {
	if len(s) != 1 {
		return fmt.Errorf("expected 1 imported instance, got %d", len(s))
	}
	state := s[0].Attributes["state"]
	status := s[0].Attributes["operation_status"]
	settled := state == string(client.CLUSTERSTATETYPE_CREATED) &&
		status == string(client.CLUSTERSTATUSTYPE_UNSPECIFIED)
	maintenance := state == string(client.CLUSTERSTATETYPE_LOCKED) &&
		status == string(client.CLUSTERSTATUSTYPE_MAINTENANCE_RUNNING)
	if !settled && !maintenance {
		return fmt.Errorf("imported cluster is state=%q operation_status=%q", state, status)
	}
	return nil
}

// TestAccHostClusterResource creates a host cluster against the real API, scales
// it, and verifies that import and the data source round-trip the host block.
// The host block is Continuum-only, so recording this needs
// COCKROACH_CONTINUUM_API_KEY for the Continuum organization.
func TestAccHostClusterResource(t *testing.T) {
	accTestSetup(t)
	clusterName := fmt.Sprintf("%s-host-%s", tfTestPrefix, GenerateRandomString(3))

	cfg := func(storage, nodes int) string {
		return fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name           = "%s"
  cloud_provider = "GCP"
  edition        = "MISSION_CRITICAL"
  host = {
    storage_gib      = %d
    num_virtual_cpus = 4
  }
  regions = [
    { name = "`+testRegion+`", node_count = %d },
  ]
}

data "cockroach_cluster" "test" {
  id = cockroach_cluster.test.id
}
`, clusterName, storage, nodes)
	}

	resource.Test(t, resource.TestCase{
		IsUnitTest:               false,
		PreCheck:                 func() { testAccContinuumPreCheck(t) },
		ProtoV6ProviderFactories: continuumProviderFactories(),
		Steps: []resource.TestStep{
			{
				Config: cfg(15, 3),
				Check: resource.ComposeTestCheckFunc(
					testCheckCockroachClusterExists("cockroach_cluster.test"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "host.num_virtual_cpus", "4"),
					resource.TestCheckNoResourceAttr("cockroach_cluster.test", "dedicated.machine_type"),
					resource.TestCheckResourceAttr("data.cockroach_cluster.test", "host.num_virtual_cpus", "4"),
				),
			},
			{
				Config: cfg(35, 6),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "host.storage_gib", "35"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.0.node_count", "6"),
				),
			},
			{
				ResourceName:      "cockroach_cluster.test",
				ImportState:       true,
				ImportStateVerify: true,
				// Import has no plan to compare against, so it surfaces the
				// per-region vCPU count the server reports. A cluster sized
				// through the cluster-wide host block leaves that field null.
				// See CC-37253.
				ImportStateVerifyIgnore: []string{
					"regions.0.num_virtual_cpus",
					"state",
					"operation_status",
				},
				ImportStateCheck: checkImportedClusterState,
			},
		},
	})
}

// TestAccHostClusterWarmSQLPods sets, imports and resets warm_sql_pods. The
// Continuum test org lacks HostWarmPoolConfigEnabled, so it isn't recorded.
func TestAccHostClusterWarmSQLPods(t *testing.T) {
	unrecordedAccTestSetup(t)
	if os.Getenv(CockroachHostWarmPoolEnabled) == "" {
		t.Skipf("%s is not set; skipping warm_sql_pods acceptance test", CockroachHostWarmPoolEnabled)
	}
	clusterName := fmt.Sprintf("%s-host-warm-%s", tfTestPrefix, GenerateRandomString(3))

	step := func(warm string, check string) resource.TestStep {
		return resource.TestStep{
			Config: warmPoolHostConfig(clusterName, 15, warm, "") + warmPoolDataSource,
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr("cockroach_cluster.test", "host.warm_sql_pods", check),
				resource.TestCheckResourceAttr("data.cockroach_cluster.test", "host.warm_sql_pods", check),
			),
		}
	}
	resource.Test(t, resource.TestCase{
		IsUnitTest:               false,
		PreCheck:                 func() { testAccContinuumPreCheck(t) },
		ProtoV6ProviderFactories: continuumProviderFactories(),
		Steps: []resource.TestStep{
			step("warm_sql_pods = 3", "3"),
			step("warm_sql_pods = 4", "4"),
			{
				ResourceName:      "cockroach_cluster.test",
				ImportState:       true,
				ImportStateVerify: true,
				// Import has no plan to compare against, so it surfaces the
				// per-region vCPU count the server reports. See CC-37253.
				ImportStateVerifyIgnore: []string{
					"regions.0.num_virtual_cpus",
					"state",
					"operation_status",
				},
				ImportStateCheck: checkImportedClusterState,
			},
			step("warm_sql_pods = 0", "0"),
		},
	})
}

// TestIntegrationHostClusterResource verifies that a host cluster is created and
// updated through the host specification rather than the dedicated one.
func TestIntegrationHostClusterResource(t *testing.T) {
	clusterName := fmt.Sprintf("%s-host-%s", tfTestPrefix, GenerateRandomString(3))
	clusterID := uuid.Nil.String()
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	edition := client.EDITIONTYPE_MISSION_CRITICAL
	visibility := client.NETWORKVISIBILITYTYPE_PRIVATE
	hostCluster := func(storage int32) client.Cluster {
		return client.Cluster{
			Id:                clusterID,
			Name:              clusterName,
			CockroachVersion:  minSupportedClusterPatchVersion,
			CloudProvider:     client.CLOUDPROVIDERTYPE_GCP,
			State:             client.CLUSTERSTATETYPE_CREATED,
			Edition:           &edition,
			NetworkVisibility: &visibility,
			Config: client.ClusterConfig{
				Host: &client.HostClusterConfig{
					MachineType: "n2-standard-4", NumVirtualCpus: 4, StorageGib: storage, MemoryGib: 16,
				},
			},
			Regions: []client.Region{{Name: testRegion, NodeCount: 3}},
		}
	}
	initial := hostCluster(15)
	resized := hostCluster(100)
	current := &initial

	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, req *client.CreateClusterRequest) (*client.Cluster, *http.Response, error) {
			if req.Spec.Dedicated != nil {
				return nil, nil, fmt.Errorf("expected a host spec, got a dedicated one")
			}
			host := req.Spec.Host
			if host == nil {
				return nil, nil, fmt.Errorf("expected a host spec")
			}
			if host.Hardware.MachineSpec == nil || host.Hardware.MachineSpec.NumVirtualCpus == nil ||
				*host.Hardware.MachineSpec.NumVirtualCpus != 4 {
				return nil, nil, fmt.Errorf("expected a cluster-wide 4 vCPU machine spec, got %+v", host.Hardware.MachineSpec)
			}
			if host.RegionNodes[testRegion] != 3 {
				return nil, nil, fmt.Errorf("expected 3 nodes in %s, got %+v", testRegion, host.RegionNodes)
			}
			if host.NetworkVisibility != nil {
				return nil, nil, fmt.Errorf("expected the server to decide network visibility, got %v", *host.NetworkVisibility)
			}
			return &initial, nil, nil
		})
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).
		Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().GetCluster(gomock.Any(), clusterID).DoAndReturn(
		func(_ context.Context, _ string) (*client.Cluster, *http.Response, error) {
			return current, httpOk, nil
		}).AnyTimes()
	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, spec *client.UpdateClusterSpecification) (*client.Cluster, *http.Response, error) {
			if spec.Dedicated != nil {
				return nil, nil, fmt.Errorf("expected a host spec, got a dedicated one")
			}
			host := spec.Host
			if host == nil || host.Hardware == nil || host.Hardware.StorageGib == nil {
				return nil, nil, fmt.Errorf("expected a host hardware update, got %+v", host)
			}
			if *host.Hardware.StorageGib != 100 {
				return nil, nil, fmt.Errorf("expected a resize to 100 GiB, got %d", *host.Hardware.StorageGib)
			}
			current = &resized
			return &resized, httpOk, nil
		})
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID).Return(nil, httpOk, nil)

	cfg := func(storage int) string {
		return fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name           = "%s"
  cloud_provider = "GCP"
  edition        = "MISSION_CRITICAL"
  host = {
    num_virtual_cpus = 4
    storage_gib      = %d
  }
  regions = [{ name = "`+testRegion+`", node_count = 3 }]
}
`, clusterName, storage)
	}

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg(15),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "host.num_virtual_cpus", "4"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "host.memory_gib", "16"),
					resource.TestCheckNoResourceAttr("cockroach_cluster.test", "dedicated.machine_type"),
					resource.TestCheckNoResourceAttr("cockroach_cluster.test", "plan"),
				),
			},
			{
				Config: cfg(100),
				Check:  resource.TestCheckResourceAttr("cockroach_cluster.test", "host.storage_gib", "100"),
			},
			{
				ResourceName:      "cockroach_cluster.test",
				ImportState:       true,
				ImportStateVerify: true,
			},
		},
	})
}

// TestIntegrationHostClusterPerRegionSizing verifies that per-region sizing on a
// host cluster is sent as region_machine_specs and that the machine type the API
// reports is not read back.
func TestIntegrationHostClusterPerRegionSizing(t *testing.T) {
	clusterName := fmt.Sprintf("%s-host-hetero-%s", tfTestPrefix, GenerateRandomString(3))
	clusterID := uuid.Nil.String()
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	edition := client.EDITIONTYPE_MISSION_CRITICAL
	visibility := client.NETWORKVISIBILITYTYPE_PRIVATE
	cluster := client.Cluster{
		Id:                clusterID,
		Name:              clusterName,
		CockroachVersion:  minSupportedClusterPatchVersion,
		CloudProvider:     client.CLOUDPROVIDERTYPE_GCP,
		State:             client.CLUSTERSTATETYPE_CREATED,
		Edition:           &edition,
		NetworkVisibility: &visibility,
		Config: client.ClusterConfig{
			Host: &client.HostClusterConfig{
				MachineType: "n2-standard-4", NumVirtualCpus: 4, StorageGib: 15, MemoryGib: 16,
			},
		},
		Regions: []client.Region{
			{Name: "us-east1", NodeCount: 3, NumVirtualCpus: ptr(int32(4)), MachineType: ptr("n2-standard-4")},
			{Name: "us-west2", NodeCount: 3, NumVirtualCpus: ptr(int32(8)), MachineType: ptr("n2-standard-8")},
		},
	}

	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, req *client.CreateClusterRequest) (*client.Cluster, *http.Response, error) {
			host := req.Spec.Host
			if host == nil || host.RegionMachineSpecs == nil {
				return nil, nil, fmt.Errorf("expected region_machine_specs on the host spec, got %+v", host)
			}
			specs := *host.RegionMachineSpecs
			if len(specs) != 2 || *specs["us-east1"].NumVirtualCpus != 4 || *specs["us-west2"].NumVirtualCpus != 8 {
				return nil, nil, fmt.Errorf("unexpected region_machine_specs: %+v", specs)
			}
			if host.Hardware.MachineSpec != nil {
				return nil, nil, fmt.Errorf("cluster-wide machine_spec must not be sent alongside region_machine_specs")
			}
			return &cluster, nil, nil
		})
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).
		Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&cluster, httpOk, nil).AnyTimes()
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID).Return(nil, httpOk, nil)

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name           = "%s"
  cloud_provider = "GCP"
  edition        = "MISSION_CRITICAL"
  host           = { storage_gib = 15 }
  regions = [
    { name = "us-east1", node_count = 3, num_virtual_cpus = 4 },
    { name = "us-west2", node_count = 3, num_virtual_cpus = 8 },
  ]
}
`, clusterName),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.0.num_virtual_cpus", "4"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "regions.1.num_virtual_cpus", "8"),
					resource.TestCheckNoResourceAttr("cockroach_cluster.test", "regions.0.machine_type"),
					resource.TestCheckNoResourceAttr("cockroach_cluster.test", "regions.1.machine_type"),
				),
			},
		},
	})
}

// TestLoadClusterToTerraformStateHost verifies the read path populates the host
// block and leaves the dedicated block nil.
func TestLoadClusterToTerraformStateHost(t *testing.T) {
	ctx := context.Background()
	edition := client.EDITIONTYPE_MISSION_CRITICAL
	visibility := client.NETWORKVISIBILITYTYPE_PRIVATE
	cluster := client.Cluster{
		Id:                uuid.Must(uuid.NewRandom()).String(),
		Name:              "host-read-test",
		CockroachVersion:  minSupportedClusterPatchVersion,
		CloudProvider:     client.CLOUDPROVIDERTYPE_GCP,
		State:             client.CLUSTERSTATETYPE_CREATED,
		Edition:           &edition,
		NetworkVisibility: &visibility,
		Regions: []client.Region{{
			Name: testRegion, NodeCount: 3,
			NumVirtualCpus: ptr(int32(4)), MachineType: ptr("n2-standard-4"),
		}},
	}
	cluster.Config.Host = &client.HostClusterConfig{
		MachineType:    "n2-standard-4",
		NumVirtualCpus: 4,
		StorageGib:     15,
		MemoryGib:      16,
		DiskIops:       450,
	}

	t.Run("populates the host block", func(t *testing.T) {
		var state CockroachCluster
		diags := loadClusterToTerraformState(ctx, &cluster, nil, nil, &state, nil)
		require.False(t, diags.HasError(), "unexpected errors: %v", diags.Errors())
		require.Nil(t, state.DedicatedConfig)
		require.NotNil(t, state.HostConfig)
		require.Equal(t, int64(4), state.HostConfig.NumVirtualCpus.ValueInt64())
		require.Equal(t, int64(15), state.HostConfig.StorageGib.ValueInt64())
		require.Equal(t, float64(16), state.HostConfig.MemoryGib.ValueFloat64())
		require.Equal(t, int64(450), state.HostConfig.DiskIops.ValueInt64())
		require.True(t, state.Plan.IsNull())
		require.Len(t, state.Regions, 1)
		require.True(t, state.Regions[0].MachineType.IsNull())
		require.Equal(t, int64(4), state.Regions[0].NumVirtualCpus.ValueInt64())
	})

	t.Run("maps configured warm SQL pods", func(t *testing.T) {
		withPool := cluster
		host := *cluster.Config.Host
		host.WarmPool = &client.HostWarmPool{CountPerRegion: 30, RegionTargets: map[string]int32{testRegion: 30}}
		withPool.Config.Host = &host
		var state CockroachCluster
		diags := loadClusterToTerraformState(ctx, &withPool, nil, nil, &state, nil)
		require.False(t, diags.HasError(), "unexpected errors: %v", diags.Errors())
		require.Equal(t, types.Int64Value(30), state.HostConfig.WarmSqlPods)
	})

	t.Run("keeps the prior value when warm_pool is null", func(t *testing.T) {
		prior := CockroachCluster{HostConfig: &HostClusterConfig{WarmSqlPods: types.Int64Value(40)}}
		var state CockroachCluster
		diags := loadClusterToTerraformState(ctx, &cluster, nil, nil, &state, &prior)
		require.False(t, diags.HasError(), "unexpected errors: %v", diags.Errors())
		require.Equal(t, types.Int64Value(40), state.HostConfig.WarmSqlPods)
	})

	t.Run("null without warm_pool or a prior value", func(t *testing.T) {
		var state CockroachCluster
		diags := loadClusterToTerraformState(ctx, &cluster, nil, nil, &state, nil)
		require.False(t, diags.HasError(), "unexpected errors: %v", diags.Errors())
		require.True(t, state.HostConfig.WarmSqlPods.IsNull())
	})
}

func TestWarmSQLPodsFromAPI(t *testing.T) {
	prior := &HostClusterConfig{WarmSqlPods: types.Int64Value(30)}
	require.Equal(t, types.Int64Value(50), warmSQLPodsFromAPI(&client.HostWarmPool{CountPerRegion: 50}, prior))
	require.Equal(t, types.Int64Value(0), warmSQLPodsFromAPI(&client.HostWarmPool{CountPerRegion: 0}, prior))
	require.Equal(t, types.Int64Value(30), warmSQLPodsFromAPI(nil, prior))
	require.True(t, warmSQLPodsFromAPI(nil, nil).IsNull())
	require.True(t, warmSQLPodsFromAPI(nil, &HostClusterConfig{WarmSqlPods: types.Int64Unknown()}).IsNull())
}

// TestIntegrationHostClusterConfigValidation verifies the host block's
// configuration rules are enforced at plan time.
func TestIntegrationHostClusterConfigValidation(t *testing.T) {
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	hostConfig := func(extraCluster, extraHost string) string {
		return fmt.Sprintf(`
resource "cockroach_cluster" "test" {
    name           = "host-validation"
    cloud_provider = "GCP"
    %s
    host = {
        num_virtual_cpus = 4
        storage_gib      = 15
        %s
    }
    regions = [{
        name       = "`+testRegion+`"
        node_count = 3
    }]
}
`, extraCluster, extraHost)
	}

	for _, tc := range []struct {
		name        string
		config      string
		expectError *regexp.Regexp
	}{
		{
			name:        "warm_sql_pods 1",
			config:      hostConfig(`edition = "MISSION_CRITICAL"`, "warm_sql_pods = 1"),
			expectError: regexp.MustCompile(`(?s)Attribute host.warm_sql_pods value must be`),
		},
		{
			name:        "warm_sql_pods 2",
			config:      hostConfig(`edition = "MISSION_CRITICAL"`, "warm_sql_pods = 2"),
			expectError: regexp.MustCompile(`(?s)Attribute host.warm_sql_pods value must be`),
		},
		{
			name:        "warm_sql_pods 501",
			config:      hostConfig(`edition = "MISSION_CRITICAL"`, "warm_sql_pods = 501"),
			expectError: regexp.MustCompile(`(?s)Attribute host.warm_sql_pods value must be`),
		},
		{
			name:        "warm_sql_pods 0",
			config:      hostConfig(`edition = "MISSION_CRITICAL"`, "warm_sql_pods = 0"),
			expectError: nil,
		},
		{
			name:        "warm_sql_pods 3",
			config:      hostConfig(`edition = "MISSION_CRITICAL"`, "warm_sql_pods = 3"),
			expectError: nil,
		},
		{
			name:        "warm_sql_pods 500",
			config:      hostConfig(`edition = "MISSION_CRITICAL"`, "warm_sql_pods = 500"),
			expectError: nil,
		},
		{
			name:        "standard edition",
			config:      hostConfig(`edition = "STANDARD"`, ""),
			expectError: regexp.MustCompile(`(?s)Host clusters require the MISSION_CRITICAL edition`),
		},
		{
			name:        "no edition",
			config:      hostConfig("", ""),
			expectError: regexp.MustCompile(`(?s)Host clusters require edition to be set to MISSION_CRITICAL`),
		},
		{
			name:        "host with plan",
			config:      hostConfig(`plan = "ADVANCED"`, ""),
			expectError: regexp.MustCompile(`(?s)Invalid Attribute Combination`),
		},
		{
			name: "host with dedicated",
			config: `
resource "cockroach_cluster" "test" {
    name           = "host-validation"
    cloud_provider = "GCP"
    edition        = "MISSION_CRITICAL"
    host      = { num_virtual_cpus = 4, storage_gib = 15 }
    dedicated = { num_virtual_cpus = 4, storage_gib = 15 }
    regions = [{
        name       = "` + testRegion + `"
        node_count = 3
    }]
}
`,
			expectError: regexp.MustCompile(`(?s)Invalid Attribute Combination`),
		},
		{
			name: "per-region machine types with cluster-wide sizing",
			config: `
resource "cockroach_cluster" "test" {
    name           = "host-validation"
    cloud_provider = "GCP"
    edition        = "MISSION_CRITICAL"
    host = { num_virtual_cpus = 4, storage_gib = 15 }
    regions = [{
        name             = "` + testRegion + `"
        node_count       = 3
        num_virtual_cpus = 4
    }]
}
`,
			expectError: regexp.MustCompile(`(?s)cluster-wide via\s+host\.num_virtual_cpus`),
		},
		{
			name: "per-region machine type",
			config: `
resource "cockroach_cluster" "test" {
    name           = "host-validation"
    cloud_provider = "GCP"
    edition        = "MISSION_CRITICAL"
    host = { storage_gib = 15 }
    regions = [{
        name         = "` + testRegion + `"
        node_count   = 3
        machine_type = "n2-standard-4"
    }]
}
`,
			expectError: regexp.MustCompile(`(?s)Host clusters are sized with num_virtual_cpus`),
		},
		{
			name: "no sizing",
			config: `
resource "cockroach_cluster" "test" {
    name           = "host-validation"
    cloud_provider = "GCP"
    edition        = "MISSION_CRITICAL"
    host = { storage_gib = 15 }
    regions = [{
        name       = "` + testRegion + `"
        node_count = 3
    }]
}
`,
			expectError: regexp.MustCompile(`(?s)Set num_virtual_cpus either cluster-wide`),
		},
		{
			name: "dedicated mission critical with public network visibility",
			config: `
resource "cockroach_cluster" "test" {
    name           = "host-validation"
    cloud_provider = "GCP"
    edition        = "MISSION_CRITICAL"
    dedicated = {
        num_virtual_cpus           = 4
        storage_gib                = 15
        private_network_visibility = false
    }
    regions = [{
        name       = "` + testRegion + `"
        node_count = 3
    }]
}
`,
			expectError: regexp.MustCompile(`(?s)Mission Critical clusters use private IP addresses`),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			s := mock_client.NewMockService(ctrl)
			defer HookGlobal(&NewService, func(c *client.Client) client.Service {
				return s
			})()

			resource.Test(t, resource.TestCase{
				IsUnitTest:               true,
				PreCheck:                 func() { testAccPreCheck(t) },
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{
					{
						Config:      tc.config,
						ExpectError: tc.expectError,
						// Plan only, so a regression fails fast rather than
						// applying against a mock with no expectations.
						PlanOnly:           true,
						ExpectNonEmptyPlan: tc.expectError == nil,
					},
				},
			})
		})
	}
}

// editionClusterConfig builds a config whose shape matches the edition:
// Mission Critical is dedicated hardware, Standard is serverless. Pairing them
// the other way is refused before the request is sent.
func editionClusterConfig(clusterName string, edition client.EditionType) string {
	if edition == client.EDITIONTYPE_MISSION_CRITICAL {
		return fmt.Sprintf(`
resource "cockroach_cluster" "test" {
    name           = "%s"
    cloud_provider = "GCP"
    edition        = "%s"
    dedicated = {
        machine_type = "n2-standard-2"
        storage_gib  = 15
    }
    regions = [{
        name       = "`+testRegion+`"
        node_count = 1
    }]
}
`, clusterName, edition)
	}
	return fmt.Sprintf(`
resource "cockroach_cluster" "test" {
    name           = "%s"
    cloud_provider = "GCP"
    edition        = "%s"
    serverless = {
        usage_limits = {
            provisioned_virtual_cpus = 2
        }
    }
    regions = [{ name = "`+testRegion+`" }]
}
`, clusterName, edition)
}

func editionCluster(clusterName string, edition client.EditionType) client.Cluster {
	e := edition
	cluster := client.Cluster{
		Id:               uuid.Nil.String(),
		Name:             clusterName,
		CockroachVersion: latestClusterPatchVersion,
		CloudProvider:    "GCP",
		State:            client.CLUSTERSTATETYPE_CREATED,
		Edition:          &e,
		Regions:          []client.Region{{Name: testRegion}},
	}
	if edition == client.EDITIONTYPE_MISSION_CRITICAL {
		cluster.Config.Dedicated = &client.DedicatedHardwareConfig{
			MachineType:    "n2-standard-2",
			NumVirtualCpus: 2,
			StorageGib:     15,
			MemoryGib:      8,
		}
		cluster.Regions[0].NodeCount = 1
		return cluster
	}
	cluster.Config.Serverless = &client.ServerlessClusterConfig{
		UpgradeType: client.UPGRADETYPETYPE_AUTOMATIC,
		UsageLimits: &client.UsageLimits{
			ProvisionedVirtualCpus: ptr(int64(2)),
		},
		RoutingId: "routing-id",
	}
	return cluster
}

// TestIntegrationClusterEditionShapeValidation verifies that an edition paired
// with the wrong cluster shape is rejected at plan time rather than reaching
// the API.
func TestIntegrationClusterEditionShapeValidation(t *testing.T) {
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	for _, tc := range []struct {
		name        string
		config      string
		expectError *regexp.Regexp
	}{
		{
			name: "mission critical with serverless",
			config: `
resource "cockroach_cluster" "test" {
    name           = "edition-shape-mc"
    cloud_provider = "GCP"
    edition        = "MISSION_CRITICAL"
    serverless = {
        usage_limits = {
            provisioned_virtual_cpus = 2
        }
    }
    regions = [{ name = "` + testRegion + `" }]
}
`,
			expectError: regexp.MustCompile(`(?s)Mission Critical edition clusters run on dedicated hardware`),
		},
		{
			name: "standard with dedicated",
			config: `
resource "cockroach_cluster" "test" {
    name           = "edition-shape-std"
    cloud_provider = "GCP"
    edition        = "STANDARD"
    dedicated = {
        machine_type = "n2-standard-2"
        storage_gib  = 15
    }
    regions = [{
        name       = "` + testRegion + `"
        node_count = 1
    }]
}
`,
			expectError: regexp.MustCompile(`(?s)Standard edition clusters run on shared infrastructure`),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			s := mock_client.NewMockService(ctrl)
			defer HookGlobal(&NewService, func(c *client.Client) client.Service {
				return s
			})()

			resource.Test(t, resource.TestCase{
				IsUnitTest:               true,
				PreCheck:                 func() { testAccPreCheck(t) },
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{
					{
						Config:      tc.config,
						ExpectError: tc.expectError,
					},
				},
			})
		})
	}
}

// TestIntegrationClusterEditionNotEnabled verifies that the enrollment message
// reports the enrollment-specific diagnostic, while any other create failure
// falls through to the generic error.
func TestIntegrationClusterEditionNotEnabled(t *testing.T) {
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	for _, tc := range []struct {
		name        string
		apiMessage  string
		expectError *regexp.Regexp
	}{
		{
			name:        "enrollment",
			apiMessage:  editionNotEnabledAPIMessage,
			expectError: regexp.MustCompile(`(?s)Edition not enabled for this organization`),
		},
		{
			name:        "unrelated permission error",
			apiMessage:  "insufficient permissions to create a cluster",
			expectError: regexp.MustCompile(`(?s)Error creating cluster`),
		},
		{
			// Mentions editions but isn't the enrollment message, so it must not
			// be reported as an enrollment problem.
			name:        "edition shape mismatch",
			apiMessage:  "invalid argument: Mission Critical edition clusters require dedicated hardware",
			expectError: regexp.MustCompile(`(?s)Error creating cluster`),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clusterName := fmt.Sprintf("%s-edition-err-%s", tfTestPrefix, GenerateRandomString(2))

			ctrl := gomock.NewController(t)
			s := mock_client.NewMockService(ctrl)
			defer HookGlobal(&NewService, func(c *client.Client) client.Service {
				return s
			})()

			s.EXPECT().
				CreateCluster(gomock.Any(), gomock.Any()).
				Return(nil, &http.Response{StatusCode: http.StatusForbidden}, errors.New(tc.apiMessage)).
				AnyTimes()

			resource.Test(t, resource.TestCase{
				IsUnitTest:               true,
				PreCheck:                 func() { testAccPreCheck(t) },
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{
					{
						Config:      editionClusterConfig(clusterName, client.EDITIONTYPE_STANDARD),
						ExpectError: tc.expectError,
					},
				},
			})
		})
	}
}

// TestAccClusterEditionNotEnabled pins the API message that Create matches on.
// The acceptance organization is not on Continuum, so the create is rejected
// and no cluster is billed. If the server reworded the message, Create would
// fall through to the generic error and this test would fail.
func TestAccClusterEditionNotEnabled(t *testing.T) {
	accTestSetup(t)
	clusterName := fmt.Sprintf("%s-edition-noncont-%s", tfTestPrefix, GenerateRandomString(2))
	resource.Test(t, resource.TestCase{
		IsUnitTest:               false,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      editionClusterConfig(clusterName, client.EDITIONTYPE_STANDARD),
				ExpectError: regexp.MustCompile(`(?s)Edition not enabled for this organization`),
			},
		},
	})
}

// TestIntegrationClusterEditionRoundTrip verifies that creating a cluster with
// an edition succeeds and the value round-trips into state for each edition,
// with plan staying null.
func TestIntegrationClusterEditionRoundTrip(t *testing.T) {
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	for _, edition := range client.AllowedEditionTypeEnumValues {
		t.Run(string(edition), func(t *testing.T) {
			clusterName := fmt.Sprintf("%s-edition-%s", tfTestPrefix, GenerateRandomString(2))
			cluster := editionCluster(clusterName, edition)

			ctrl := gomock.NewController(t)
			s := mock_client.NewMockService(ctrl)
			defer HookGlobal(&NewService, func(c *client.Client) client.Service {
				return s
			})()

			s.EXPECT().
				CreateCluster(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, req *client.CreateClusterRequest) (*client.Cluster, *http.Response, error) {
					if req.Spec.Edition == nil || *req.Spec.Edition != edition {
						return nil, nil, fmt.Errorf("expected edition %q in create request, got %v", edition, req.Spec.Edition)
					}
					if req.Spec.Plan != nil {
						return nil, nil, fmt.Errorf("expected no plan in create request, got %v", *req.Spec.Plan)
					}
					return &cluster, httpOk, nil
				})
			s.EXPECT().GetCluster(gomock.Any(), cluster.Id).Return(&cluster, httpOk, nil).AnyTimes()
			s.EXPECT().GetBackupConfiguration(gomock.Any(), cluster.Id).Return(initialBackupConfig, httpOk, nil).AnyTimes()
			// Only a dedicated cluster has security settings. Any read for the
			// serverless one fails the test, since it has no expectation.
			settingsPlan := plancheck.ExpectKnownValue(serverlessResourceName,
				tfjsonpath.New("security_settings"), knownvalue.Null())
			if cluster.Config.Dedicated != nil {
				s.EXPECT().GetClusterSecuritySettings(gomock.Any(), cluster.Id).
					Return(initialSecuritySettings, httpOk, nil).MinTimes(1)
				settingsPlan = plancheck.ExpectUnknownValue(serverlessResourceName, tfjsonpath.New("security_settings"))
			}
			s.EXPECT().DeleteCluster(gomock.Any(), cluster.Id).Return(&cluster, httpOk, nil).AnyTimes()

			resource.Test(t, resource.TestCase{
				IsUnitTest:               true,
				PreCheck:                 func() { testAccPreCheck(t) },
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{
					{
						Config: editionClusterConfig(clusterName, edition),
						ConfigPlanChecks: resource.ConfigPlanChecks{
							PreApply: []plancheck.PlanCheck{settingsPlan},
						},
						Check: resource.ComposeTestCheckFunc(
							resource.TestCheckResourceAttr(serverlessResourceName, "edition", string(edition)),
							resource.TestCheckNoResourceAttr(serverlessResourceName, "plan"),
						),
					},
				},
			})
		})
	}
}

// TestIntegrationClusterEditionImmutable verifies that changing edition on an
// existing cluster is refused at plan time rather than silently replacing the
// cluster, which would destroy its data.
func TestIntegrationClusterEditionImmutable(t *testing.T) {
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	clusterName := fmt.Sprintf("%s-edition-immutable-%s", tfTestPrefix, GenerateRandomString(2))
	standardCluster := editionCluster(clusterName, client.EDITIONTYPE_STANDARD)

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).Return(&standardCluster, httpOk, nil)
	s.EXPECT().GetCluster(gomock.Any(), standardCluster.Id).Return(&standardCluster, httpOk, nil).AnyTimes()
	s.EXPECT().GetBackupConfiguration(gomock.Any(), standardCluster.Id).Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().DeleteCluster(gomock.Any(), standardCluster.Id).Return(&standardCluster, httpOk, nil).AnyTimes()

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: editionClusterConfig(clusterName, client.EDITIONTYPE_STANDARD),
				Check:  resource.TestCheckResourceAttr(serverlessResourceName, "edition", string(client.EDITIONTYPE_STANDARD)),
			},
			{
				Config:      editionClusterConfig(clusterName, client.EDITIONTYPE_MISSION_CRITICAL),
				ExpectError: regexp.MustCompile("Cannot update cluster edition"),
			},
		},
	})
}

// TestAccClusterWithTimeouts verifies that a configured `timeouts` block on
// cockroach_cluster is accepted and round-trips into state against the live API.
func TestAccClusterWithTimeouts(t *testing.T) {
	accTestSetup(t)
	clusterName := fmt.Sprintf("%s-serverless-%s", tfTestPrefix, GenerateRandomString(2))
	testClusterWithTimeouts(t, clusterName, false)
}

// TestIntegrationClusterWithTimeouts verifies the same behavior with the mocked
// API client. Behavior under the default (no block) is exercised by every other
// TestIntegration* case above.
func TestIntegrationClusterWithTimeouts(t *testing.T) {
	clusterName := fmt.Sprintf("%s-serverless-%s", tfTestPrefix, GenerateRandomString(2))
	clusterID := uuid.Nil.String()
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	cluster := client.Cluster{
		Id:               clusterID,
		Name:             clusterName,
		CockroachVersion: latestClusterPatchVersion,
		CloudProvider:    "GCP",
		State:            "CREATED",
		Plan:             ptr(client.PLANTYPE_STANDARD),
		Config: client.ClusterConfig{
			Serverless: &client.ServerlessClusterConfig{
				UpgradeType: client.UPGRADETYPETYPE_AUTOMATIC,
				UsageLimits: &client.UsageLimits{
					ProvisionedVirtualCpus: ptr(int64(2)),
				},
				RoutingId: "routing-id",
			},
		},
		Regions: []client.Region{{Name: "us-central1"}},
	}
	updatedCluster := cluster
	updatedServerless := *cluster.Config.Serverless
	updatedUsageLimits := *cluster.Config.Serverless.UsageLimits
	updatedProvisionedVCPUs := int64(4)
	updatedUsageLimits.ProvisionedVirtualCpus = &updatedProvisionedVCPUs
	updatedServerless.UsageLimits = &updatedUsageLimits
	updatedCluster.Config.Serverless = &updatedServerless

	currentCluster := cluster
	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).Return(&cluster, nil, nil)
	s.EXPECT().GetCluster(gomock.Any(), clusterID).DoAndReturn(
		func(ctx context.Context, _ string) (*client.Cluster, *http.Response, error) {
			return &currentCluster, httpOk, nil
		},
	).AnyTimes()
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ string, _ *client.UpdateClusterSpecification) (*client.Cluster, *http.Response, error) {
			currentCluster = updatedCluster
			return &updatedCluster, httpOk, nil
		},
	)
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID)

	testClusterWithTimeouts(t, clusterName, true)
}

func testClusterWithTimeouts(t *testing.T, clusterName string, useMock bool) {
	config := func(provisionedVCPUs int64, createTimeout, updateTimeout string) string {
		return fmt.Sprintf(`
resource "cockroach_cluster" "test" {
    name           = "%s"
    cloud_provider = "GCP"
    plan           = "STANDARD"
    serverless = {
        usage_limits = {
            provisioned_virtual_cpus = %d
        }
    }
    regions = [{
        name = "us-central1"
    }]
    timeouts {
        create = "%s"
        update = "%s"
    }
}
`, clusterName, provisionedVCPUs, createTimeout, updateTimeout)
	}

	resource.Test(t, resource.TestCase{
		IsUnitTest:               useMock,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: config(2, "2h", "3h"),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "serverless.usage_limits.provisioned_virtual_cpus", "2"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "timeouts.create", "2h"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "timeouts.update", "3h"),
				),
			},
			{
				Config: config(4, "2h", "3h"),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("cockroach_cluster.test", "serverless.usage_limits.provisioned_virtual_cpus", "4"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "timeouts.create", "2h"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "timeouts.update", "3h"),
				),
			},
		},
	})
}

// TestIntegrationClusterUpdateDeadlineOptIn verifies the opt-in end-to-end
// deadline: the context passed to UpdateCluster carries a deadline only when
// timeouts.update is explicitly configured. Without it, the legacy per-phase
// behavior is preserved (no end-to-end deadline).
func TestIntegrationClusterUpdateDeadlineOptIn(t *testing.T) {
	t.Run("with timeouts", func(t *testing.T) {
		runClusterUpdateDeadlineCase(t, true)
	})
	t.Run("without timeouts", func(t *testing.T) {
		runClusterUpdateDeadlineCase(t, false)
	})
}

func runClusterUpdateDeadlineCase(t *testing.T, withTimeouts bool) {
	clusterName := fmt.Sprintf("%s-serverless-%s", tfTestPrefix, GenerateRandomString(2))
	clusterID := uuid.Nil.String()
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	cluster := client.Cluster{
		Id:               clusterID,
		Name:             clusterName,
		CockroachVersion: latestClusterPatchVersion,
		CloudProvider:    "GCP",
		State:            "CREATED",
		Plan:             ptr(client.PLANTYPE_STANDARD),
		Config: client.ClusterConfig{
			Serverless: &client.ServerlessClusterConfig{
				UpgradeType: client.UPGRADETYPETYPE_AUTOMATIC,
				UsageLimits: &client.UsageLimits{
					ProvisionedVirtualCpus: ptr(int64(2)),
				},
				RoutingId: "routing-id",
			},
		},
		Regions: []client.Region{{Name: "us-central1"}},
	}
	updatedCluster := cluster
	updatedServerless := *cluster.Config.Serverless
	updatedUsageLimits := *cluster.Config.Serverless.UsageLimits
	updatedProvisionedVCPUs := int64(4)
	updatedUsageLimits.ProvisionedVirtualCpus = &updatedProvisionedVCPUs
	updatedServerless.UsageLimits = &updatedUsageLimits
	updatedCluster.Config.Serverless = &updatedServerless

	currentCluster := cluster
	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).Return(&cluster, nil, nil)
	s.EXPECT().GetCluster(gomock.Any(), clusterID).DoAndReturn(
		func(ctx context.Context, _ string) (*client.Cluster, *http.Response, error) {
			return &currentCluster, httpOk, nil
		},
	).AnyTimes()
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ string, _ *client.UpdateClusterSpecification) (*client.Cluster, *http.Response, error) {
			deadline, hasDeadline := ctx.Deadline()
			if hasDeadline != withTimeouts {
				t.Errorf("UpdateCluster ctx deadline present=%v, want %v", hasDeadline, withTimeouts)
			}
			if withTimeouts && hasDeadline {
				// Configured update is 3h; the shared deadline should be ~3h out.
				if remaining := time.Until(deadline); remaining < 2*time.Hour || remaining > 3*time.Hour+time.Minute {
					t.Errorf("UpdateCluster ctx deadline remaining=%s, want ~3h", remaining)
				}
			}
			currentCluster = updatedCluster
			return &updatedCluster, httpOk, nil
		},
	)
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID)

	config := func(provisionedVCPUs int64) string {
		timeoutsBlock := ""
		if withTimeouts {
			timeoutsBlock = `
    timeouts {
        update = "3h"
    }`
		}
		return fmt.Sprintf(`
resource "cockroach_cluster" "test" {
    name           = "%s"
    cloud_provider = "GCP"
    plan           = "STANDARD"
    serverless = {
        usage_limits = {
            provisioned_virtual_cpus = %d
        }
    }
    regions = [{
        name = "us-central1"
    }]%s
}
`, clusterName, provisionedVCPUs, timeoutsBlock)
	}

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: config(2)},
			{Config: config(4)},
		},
	})
}

// TestIntegrationClusterTimeoutsBelowDefault verifies that timeout values
// shorter than the operation's default budget (1h create / 2h update) are
// rejected during validation, before any API call.
func TestIntegrationClusterTimeoutsBelowDefault(t *testing.T) {
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}
	clusterName := fmt.Sprintf("%s-serverless-%s", tfTestPrefix, GenerateRandomString(2))
	config := func(createTimeout, updateTimeout string) string {
		return fmt.Sprintf(`
resource "cockroach_cluster" "test" {
    name           = "%s"
    cloud_provider = "GCP"
    plan           = "STANDARD"
    serverless = {
        usage_limits = {
            provisioned_virtual_cpus = 2
        }
    }
    regions = [{
        name = "us-central1"
    }]
    timeouts {
        create = "%s"
        update = "%s"
    }
}
`, clusterName, createTimeout, updateTimeout)
	}

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      config("30m", "2h"),
				ExpectError: regexp.MustCompile(`must be at least 1h`),
			},
			{
				Config:      config("1h", "1h"),
				ExpectError: regexp.MustCompile(`must be at least 2h`),
			},
		},
	})
}

// continuumStandardConfig builds a STANDARD edition (serverless) cluster plus a
// data source that reads it back. The provisioned vCPU limit is parameterized so
// an update step can change it in place.
func continuumStandardConfig(clusterName string, provisionedVCPUs int) string {
	return fmt.Sprintf(`
resource "cockroach_cluster" "test" {
    name           = "%s"
    cloud_provider = "GCP"
    edition        = "STANDARD"
    serverless = {
        usage_limits = {
            provisioned_virtual_cpus = %d
        }
    }
    regions = [{ name = "`+testRegion+`" }]
}

data "cockroach_cluster" "test" {
    id = cockroach_cluster.test.id
}
`, clusterName, provisionedVCPUs)
}

// continuumMissionCriticalConfig builds a MISSION_CRITICAL edition (dedicated)
// cluster plus a data source that reads it back. Storage is parameterized so an
// update step can change it in place.
func continuumMissionCriticalConfig(clusterName string, storageGib int) string {
	return fmt.Sprintf(`
resource "cockroach_cluster" "test" {
    name           = "%s"
    cloud_provider = "GCP"
    edition        = "MISSION_CRITICAL"
    dedicated = {
        num_virtual_cpus = 4
        storage_gib      = %d
    }
    regions = [{
        name       = "`+testRegion+`"
        node_count = 3
    }]
}

data "cockroach_cluster" "test" {
    id = cockroach_cluster.test.id
}
`, clusterName, storageGib)
}

// TestAccStandardEditionClusterResource creates, reads, updates, imports, and
// destroys a real STANDARD edition (serverless) cluster in a Cockroach Continuum
// organization. Recording it needs COCKROACH_CONTINUUM_API_KEY. This is the
// Continuum edition counterpart to TestAccServerlessClusterResource, which only
// exercises the legacy plan flow.
func TestAccStandardEditionClusterResource(t *testing.T) {
	accTestSetup(t)
	clusterName := fmt.Sprintf("%s-std-edition-%s", tfTestPrefix, GenerateRandomString(2))
	resource.Test(t, resource.TestCase{
		IsUnitTest:               false,
		PreCheck:                 func() { testAccContinuumPreCheck(t) },
		ProtoV6ProviderFactories: continuumProviderFactories(),
		Steps: []resource.TestStep{
			// Create with edition STANDARD and verify it round-trips into state
			// with plan left null. The data source reports both axes: it
			// derives the plan from the edition regardless of compatibility mode.
			{
				Config: continuumStandardConfig(clusterName, 2),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(serverlessResourceName, "name", clusterName),
					resource.TestCheckResourceAttr(serverlessResourceName, "edition", string(client.EDITIONTYPE_STANDARD)),
					resource.TestCheckNoResourceAttr(serverlessResourceName, "plan"),
					resource.TestCheckResourceAttr(serverlessResourceName, "serverless.usage_limits.provisioned_virtual_cpus", "2"),
					resource.TestCheckResourceAttr(serverlessDataSourceName, "edition", string(client.EDITIONTYPE_STANDARD)),
					resource.TestCheckResourceAttr(serverlessDataSourceName, "plan", string(client.PLANTYPE_STANDARD)),
				),
			},
			// In-place update: raise the provisioned vCPU usage limit.
			{
				Config: continuumStandardConfig(clusterName, 4),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(serverlessResourceName, "edition", string(client.EDITIONTYPE_STANDARD)),
					resource.TestCheckNoResourceAttr(serverlessResourceName, "plan"),
					resource.TestCheckResourceAttr(serverlessResourceName, "serverless.usage_limits.provisioned_virtual_cpus", "4"),
				),
			},
			// Import and verify the round trip, including that edition survives.
			{
				ResourceName:      serverlessResourceName,
				ImportState:       true,
				ImportStateVerify: true,
				// On import, serverless regions come back with machine_type=""
				// and num_virtual_cpus=0 (zero values), while the managed state
				// leaves them null, so ImportStateVerify would flag a diff.
				ImportStateVerifyIgnore: []string{
					"regions.0.machine_type",
					"regions.0.num_virtual_cpus",
				},
			},
		},
	})
}

// TestAccMissionCriticalEditionClusterResource creates, reads, updates, imports,
// and destroys a real MISSION_CRITICAL edition (dedicated) cluster in a Cockroach
// Continuum organization. Recording it needs COCKROACH_CONTINUUM_API_KEY. This is
// the Continuum edition counterpart to TestAccDedicatedClusterResource, which
// only exercises the legacy plan flow.
func TestAccMissionCriticalEditionClusterResource(t *testing.T) {
	accTestSetup(t)
	clusterName := fmt.Sprintf("%s-mc-edition-%s", tfTestPrefix, GenerateRandomString(2))
	resource.Test(t, resource.TestCase{
		IsUnitTest:               false,
		PreCheck:                 func() { testAccContinuumPreCheck(t) },
		ProtoV6ProviderFactories: continuumProviderFactories(),
		Steps: []resource.TestStep{
			// Create with edition MISSION_CRITICAL and verify it round-trips into
			// state with plan left null. The data source reports both axes: it
			// derives the plan from the edition regardless of compatibility mode.
			{
				Config: continuumMissionCriticalConfig(clusterName, 15),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(serverlessResourceName, "name", clusterName),
					resource.TestCheckResourceAttr(serverlessResourceName, "edition", string(client.EDITIONTYPE_MISSION_CRITICAL)),
					resource.TestCheckNoResourceAttr(serverlessResourceName, "plan"),
					resource.TestCheckResourceAttr(serverlessResourceName, "dedicated.storage_gib", "15"),
					resource.TestCheckResourceAttr(serverlessDataSourceName, "edition", string(client.EDITIONTYPE_MISSION_CRITICAL)),
					resource.TestCheckResourceAttr(serverlessDataSourceName, "plan", string(client.PLANTYPE_ADVANCED)),
					// A Continuum cluster runs on private nodes but has no legacy
					// security add-on, which is what the compat view derives
					// visibility from, so only a plain read reports true.
					resource.TestCheckResourceAttr(serverlessDataSourceName, "dedicated.private_network_visibility", "true"),
				),
			},
			// In-place update: grow dedicated storage.
			{
				Config: continuumMissionCriticalConfig(clusterName, 30),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(serverlessResourceName, "edition", string(client.EDITIONTYPE_MISSION_CRITICAL)),
					resource.TestCheckNoResourceAttr(serverlessResourceName, "plan"),
					resource.TestCheckResourceAttr(serverlessResourceName, "dedicated.storage_gib", "30"),
				),
			},
			// Import and verify the round trip, including that edition survives.
			{
				ResourceName:      serverlessResourceName,
				ImportState:       true,
				ImportStateVerify: true,
				// Per-region sizing is server-computed on import; the config sizes
				// the cluster cluster-wide, so there's nothing to compare against.
				ImportStateVerifyIgnore: []string{
					"regions.0.num_virtual_cpus",
					"regions.0.machine_type",
					"state",
					"operation_status",
				},
				ImportStateCheck: checkImportedClusterState,
			},
			// Turn compatibility mode off and verify the data source still
			// reports both axes, since continuum_compat governs resources only.
			// Last, so the earlier steps keep reading the way an unmigrated
			// configuration does.
			{
				Config: `
provider "cockroach" {
    continuum_compat = false
}
` + continuumMissionCriticalConfig(clusterName, 30),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(serverlessDataSourceName, "edition", string(client.EDITIONTYPE_MISSION_CRITICAL)),
					resource.TestCheckResourceAttr(serverlessDataSourceName, "plan", string(client.PLANTYPE_ADVANCED)),
				),
			},
		},
	})
}

// warmPoolHostCluster returns a host cluster with the given warm pool.
func warmPoolHostCluster(id, name string, storage int32, pool *client.HostWarmPool) client.Cluster {
	edition := client.EDITIONTYPE_MISSION_CRITICAL
	visibility := client.NETWORKVISIBILITYTYPE_PRIVATE
	return client.Cluster{
		Id:                id,
		Name:              name,
		CockroachVersion:  minSupportedClusterPatchVersion,
		CloudProvider:     client.CLOUDPROVIDERTYPE_GCP,
		State:             client.CLUSTERSTATETYPE_CREATED,
		Edition:           &edition,
		NetworkVisibility: &visibility,
		Config: client.ClusterConfig{
			Host: &client.HostClusterConfig{
				MachineType: "n2-standard-4", NumVirtualCpus: 4, StorageGib: storage, MemoryGib: 16,
				WarmPool: pool,
			},
		},
		Regions: []client.Region{{Name: testRegion, NodeCount: 3}},
	}
}

// warmPoolDataSource reads the cluster warmPoolHostConfig renders.
const warmPoolDataSource = `
data "cockroach_cluster" "test" {
  id = cockroach_cluster.test.id
}
`

// warmPoolHostConfig renders a host cluster config. extraHost goes inside the
// host block and extraCluster at the top level.
func warmPoolHostConfig(name string, storage int, extraHost, extraCluster string) string {
	return fmt.Sprintf(`
resource "cockroach_cluster" "test" {
  name           = "%s"
  cloud_provider = "GCP"
  edition        = "MISSION_CRITICAL"
  host = {
    num_virtual_cpus = 4
    storage_gib      = %d
    %s
  }
  regions = [{ name = "`+testRegion+`", node_count = 3 }]
  %s
}
`, name, storage, extraHost, extraCluster)
}

// TestIntegrationHostClusterImportWithoutWarmPool verifies that with the flag
// off, import gives null and a config without the attribute plans no change.
func TestIntegrationHostClusterImportWithoutWarmPool(t *testing.T) {
	clusterName := fmt.Sprintf("%s-host-nowarm-%s", tfTestPrefix, GenerateRandomString(3))
	clusterID := uuid.Nil.String()
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	cluster := warmPoolHostCluster(clusterID, clusterName, 15, nil)
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).
		Return(initialBackupConfig, httpOk, nil).AnyTimes()
	s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&cluster, httpOk, nil).AnyTimes()
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID).Return(nil, httpOk, nil)

	config := warmPoolHostConfig(clusterName, 15, "", "")
	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				// Persisted, so the next step plans against it.
				Config:             config,
				ResourceName:       "cockroach_cluster.test",
				ImportState:        true,
				ImportStateId:      clusterID,
				ImportStatePersist: true,
				ImportStateCheck: func(states []*terraform.InstanceState) error {
					if v, ok := states[0].Attributes["host.warm_sql_pods"]; ok && v != "" {
						return fmt.Errorf("expected host.warm_sql_pods to be null after import, got %q", v)
					}
					return nil
				},
			},
			{
				Config:   config,
				PlanOnly: true,
			},
		},
	})
}

// TestIntegrationHostClusterCreateWarmSQLPods verifies that create sends only
// values above 0.
func TestIntegrationHostClusterCreateWarmSQLPods(t *testing.T) {
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}

	for _, tc := range []struct {
		name      string
		extraHost string
		wantSent  *int32
		pool      *client.HostWarmPool
		check     resource.TestCheckFunc
	}{
		{
			name:      "set",
			extraHost: "warm_sql_pods = 30",
			wantSent:  ptr(int32(30)),
			pool:      &client.HostWarmPool{CountPerRegion: 30},
			check:     resource.TestCheckResourceAttr("cockroach_cluster.test", "host.warm_sql_pods", "30"),
		},
		{
			name:      "zero",
			extraHost: "warm_sql_pods = 0",
			pool:      &client.HostWarmPool{CountPerRegion: 0},
			check:     resource.TestCheckResourceAttr("cockroach_cluster.test", "host.warm_sql_pods", "0"),
		},
		{
			name:  "omitted",
			check: resource.TestCheckNoResourceAttr("cockroach_cluster.test", "host.warm_sql_pods"),
		},
		{
			// With the flag on, the API reports 0 when no value was set.
			name:  "omitted with the feature on",
			pool:  &client.HostWarmPool{CountPerRegion: 0},
			check: resource.TestCheckResourceAttr("cockroach_cluster.test", "host.warm_sql_pods", "0"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clusterName := fmt.Sprintf("%s-host-warm-%s", tfTestPrefix, GenerateRandomString(3))
			clusterID := uuid.Nil.String()
			ctrl := gomock.NewController(t)
			s := mock_client.NewMockService(ctrl)
			defer HookGlobal(&NewService, func(c *client.Client) client.Service {
				return s
			})()

			cluster := warmPoolHostCluster(clusterID, clusterName, 15, tc.pool)
			s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ context.Context, req *client.CreateClusterRequest) (*client.Cluster, *http.Response, error) {
					got := req.Spec.Host.WarmSqlPods
					switch {
					case tc.wantSent == nil && got != nil:
						return nil, nil, fmt.Errorf("expected no warm_sql_pods, got %d", *got)
					case tc.wantSent != nil && (got == nil || *got != *tc.wantSent):
						return nil, nil, fmt.Errorf("expected warm_sql_pods %d, got %v", *tc.wantSent, got)
					}
					return withoutWarmPool(cluster), nil, nil
				})
			s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).
				Return(initialBackupConfig, httpOk, nil).AnyTimes()
			s.EXPECT().GetCluster(gomock.Any(), clusterID).Return(&cluster, httpOk, nil).AnyTimes()
			s.EXPECT().DeleteCluster(gomock.Any(), clusterID).Return(nil, httpOk, nil)

			resource.Test(t, resource.TestCase{
				IsUnitTest:               true,
				PreCheck:                 func() { testAccPreCheck(t) },
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config: warmPoolHostConfig(clusterName, 15, tc.extraHost, ""),
					Check:  tc.check,
				}},
			})
		})
	}
}

func TestWarmSQLPodsUpdate(t *testing.T) {
	v := func(n int64) *HostClusterConfig { return &HostClusterConfig{WarmSqlPods: types.Int64Value(n)} }
	null := &HostClusterConfig{WarmSqlPods: types.Int64Null()}
	unknown := &HostClusterConfig{WarmSqlPods: types.Int64Unknown()}
	pool := func(n int32) *client.HostWarmPool { return &client.HostWarmPool{CountPerRegion: n} }
	for _, tc := range []struct {
		name           string
		planned, state *HostClusterConfig
		current        *client.HostWarmPool
		want           int32
		wantSend       bool
	}{
		{name: "changed", planned: v(50), state: v(30), current: pool(30), want: 50, wantSend: true},
		{name: "back to the default", planned: v(0), state: v(30), current: pool(30), want: 0, wantSend: true},
		{name: "unchanged", planned: v(30), state: v(30), current: pool(30)},
		// A refresh put the outside value in state, so the plan changes it.
		{name: "changed outside Terraform", planned: v(30), state: v(45), current: pool(45), want: 30, wantSend: true},
		// With a stale state or ignore_changes, the plan changes nothing.
		{name: "stale state", planned: v(30), state: v(30), current: pool(45)},
		{name: "null state, API reports a value", planned: v(0), state: null, current: pool(30), want: 0, wantSend: true},
		{name: "null state, API agrees", planned: v(30), state: null, current: pool(30)},
		{name: "hidden, changed", planned: v(40), state: v(30), want: 40, wantSend: true},
		{name: "hidden, unchanged", planned: v(30), state: v(30)},
		{name: "hidden, null state", planned: v(30), state: null, want: 30, wantSend: true},
		// null and 0 both mean the default.
		{name: "hidden, null state to 0", planned: v(0), state: null},
		{name: "null plan", planned: null, state: v(30), current: pool(45)},
		{name: "unknown", planned: unknown, state: v(30), current: pool(45)},
		{name: "no host block", state: v(30), current: pool(45)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := warmSQLPodsUpdate(tc.planned, tc.state, tc.current)
			require.Equal(t, tc.wantSend, ok)
			if ok {
				require.Equal(t, tc.want, *got)
			}
		})
	}
}

// withoutWarmPool returns cluster as responses other than GetCluster report it.
func withoutWarmPool(cluster client.Cluster) *client.Cluster {
	if cluster.Config.Host != nil {
		host := *cluster.Config.Host
		host.WarmPool = nil
		cluster.Config.Host = &host
	}
	return &cluster
}

// isWarmOnlyUpdate reports whether spec changes only warm_sql_pods.
func isWarmOnlyUpdate(spec client.UpdateClusterSpecification) bool {
	h := spec.Host
	return h != nil && h.WarmSqlPods != nil && h.Hardware == nil && h.RegionNodes == nil &&
		h.RegionMachineSpecs == nil && h.CmekRegionSpecs == nil && spec.Labels == nil &&
		spec.DeleteProtection == nil && spec.CockroachVersion == nil && spec.ParentId == nil &&
		spec.Plan == nil && spec.Dedicated == nil && spec.Serverless == nil
}

// warmPoolFake is a mocked host cluster that applies and records each
// UpdateCluster.
type warmPoolFake struct {
	cluster client.Cluster
	calls   []client.UpdateClusterSpecification
	// warmErr fails warm-only requests with warmStatus (default 403).
	warmErr    error
	warmStatus int
	// hiddenCount is the count kept while setFlag(false) hides the pool.
	hiddenCount int32
	backup      client.BackupConfiguration
	// backupCalls records backup requests, and backupAfter how many
	// UpdateCluster requests preceded each.
	backupCalls []client.UpdateBackupConfigurationSpec
	backupAfter []int
	// onShape runs after a non-warm request, to change the cluster mid-apply
	// as a stale state would.
	onShape func()
}

func newWarmPoolFake(
	t *testing.T, clusterID, clusterName string, pool *client.HostWarmPool,
) (*warmPoolFake, func()) {
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}
	m := &warmPoolFake{
		cluster: warmPoolHostCluster(clusterID, clusterName, 15, pool),
		backup:  *initialBackupConfig,
	}
	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	restore := HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})

	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ *client.CreateClusterRequest) (*client.Cluster, *http.Response, error) {
			return withoutWarmPool(m.cluster), nil, nil
		})
	s.EXPECT().GetBackupConfiguration(gomock.Any(), clusterID).DoAndReturn(
		func(_ context.Context, _ string) (*client.BackupConfiguration, *http.Response, error) {
			b := m.backup
			return &b, httpOk, nil
		}).AnyTimes()
	s.EXPECT().UpdateBackupConfiguration(gomock.Any(), clusterID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, spec *client.UpdateBackupConfigurationSpec) (*client.BackupConfiguration, *http.Response, error) {
			m.backupCalls = append(m.backupCalls, *spec)
			m.backupAfter = append(m.backupAfter, len(m.calls))
			if spec.RetentionDays != nil {
				m.backup.RetentionDays = *spec.RetentionDays
			}
			b := m.backup
			return &b, httpOk, nil
		}).AnyTimes()
	s.EXPECT().GetCluster(gomock.Any(), clusterID).DoAndReturn(
		func(_ context.Context, _ string) (*client.Cluster, *http.Response, error) {
			c := m.cluster
			return &c, httpOk, nil
		}).AnyTimes()
	s.EXPECT().UpdateCluster(gomock.Any(), clusterID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, spec *client.UpdateClusterSpecification) (*client.Cluster, *http.Response, error) {
			m.calls = append(m.calls, *spec)
			if isWarmOnlyUpdate(*spec) {
				if m.warmErr != nil {
					status := m.warmStatus
					if status == 0 {
						status = http.StatusForbidden
					}
					return nil, &http.Response{StatusCode: status}, m.warmErr
				}
				// The response carries the new warm pool.
				host := *m.cluster.Config.Host
				host.WarmPool = &client.HostWarmPool{CountPerRegion: *spec.Host.WarmSqlPods}
				m.cluster.Config.Host = &host
				c := m.cluster
				return &c, httpOk, nil
			}
			if spec.Host != nil && spec.Host.WarmSqlPods != nil {
				return nil, &http.Response{StatusCode: http.StatusBadRequest},
					fmt.Errorf("warm SQL pod changes cannot be combined with other changes")
			}
			if spec.CockroachVersion != nil {
				m.cluster.CockroachVersion = *spec.CockroachVersion + ".0"
			}
			if spec.Host != nil && spec.Host.Hardware != nil && spec.Host.Hardware.StorageGib != nil {
				host := *m.cluster.Config.Host
				host.StorageGib = *spec.Host.Hardware.StorageGib
				m.cluster.Config.Host = &host
			}
			if spec.Labels != nil {
				m.cluster.Labels = *spec.Labels
			}
			if m.onShape != nil {
				m.onShape()
			}
			return withoutWarmPool(m.cluster), httpOk, nil
		}).AnyTimes()
	s.EXPECT().DeleteCluster(gomock.Any(), clusterID).Return(nil, httpOk, nil)
	return m, restore
}

// setFlag turns the feature on or off: off hides the pool and refuses warm
// requests with a 403.
func (m *warmPoolFake) setFlag(on bool) {
	host := *m.cluster.Config.Host
	if on {
		m.warmErr = nil
		if host.WarmPool == nil {
			host.WarmPool = &client.HostWarmPool{CountPerRegion: m.hiddenCount}
		}
	} else {
		m.warmErr = fmt.Errorf("configuring warm SQL pods is not enabled for this organization")
		m.warmStatus = http.StatusForbidden
		if host.WarmPool != nil {
			m.hiddenCount = host.WarmPool.CountPerRegion
		}
		host.WarmPool = nil
	}
	m.cluster.Config.Host = &host
}

// expectCalls checks the recorded UpdateCluster requests in order, then clears
// them.
func (m *warmPoolFake) expectCalls(
	want ...func(client.UpdateClusterSpecification) error,
) resource.TestCheckFunc {
	return func(*terraform.State) error {
		defer func() { m.calls = nil }()
		if len(m.calls) != len(want) {
			return fmt.Errorf("expected %d UpdateCluster requests, got %d: %+v", len(want), len(m.calls), m.calls)
		}
		for i, check := range want {
			if err := check(m.calls[i]); err != nil {
				return fmt.Errorf("request %d: %w", i, err)
			}
		}
		return nil
	}
}

func warmOnly(n int32) func(client.UpdateClusterSpecification) error {
	return func(spec client.UpdateClusterSpecification) error {
		if !isWarmOnlyUpdate(spec) || *spec.Host.WarmSqlPods != n {
			return fmt.Errorf("expected a warm-only request for %d, got %+v", n, spec)
		}
		return nil
	}
}

func shapeWithoutWarm(storage *int32) func(client.UpdateClusterSpecification) error {
	return func(spec client.UpdateClusterSpecification) error {
		if spec.Host == nil || spec.Host.WarmSqlPods != nil {
			return fmt.Errorf("expected a host shape request without warm_sql_pods, got %+v", spec.Host)
		}
		if storage != nil && (spec.Host.Hardware == nil || spec.Host.Hardware.StorageGib == nil ||
			*spec.Host.Hardware.StorageGib != *storage) {
			return fmt.Errorf("expected storage %d, got %+v", *storage, spec.Host.Hardware)
		}
		return nil
	}
}

func versionOnly(version string) func(client.UpdateClusterSpecification) error {
	return func(spec client.UpdateClusterSpecification) error {
		if spec.CockroachVersion == nil || *spec.CockroachVersion != version || spec.Host != nil {
			return fmt.Errorf("expected a version-only request for %s, got %+v", version, spec)
		}
		return nil
	}
}

// TestIntegrationHostClusterUpdateWarmSQLPods verifies that warm_sql_pods goes
// in its own request, last, and only when it changed.
func TestIntegrationHostClusterUpdateWarmSQLPods(t *testing.T) {
	clusterName := fmt.Sprintf("%s-host-warmupd-%s", tfTestPrefix, GenerateRandomString(3))
	m, restore := newWarmPoolFake(t, uuid.Nil.String(), clusterName, &client.HostWarmPool{CountPerRegion: 30})
	defer restore()

	const name = "cockroach_cluster.test"
	cfg := func(storage int, warm, cluster string) string {
		return warmPoolHostConfig(clusterName, storage, warm, cluster)
	}
	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg(15, "warm_sql_pods = 30", ""),
				Check: resource.ComposeTestCheckFunc(
					m.expectCalls(),
					resource.TestCheckResourceAttr(name, "host.warm_sql_pods", "30"),
				),
			},
			{
				Config: cfg(15, "warm_sql_pods = 50", "") + warmPoolDataSource,
				Check: resource.ComposeTestCheckFunc(
					m.expectCalls(shapeWithoutWarm(nil), warmOnly(50)),
					resource.TestCheckResourceAttr(name, "host.warm_sql_pods", "50"),
					resource.TestCheckResourceAttr("data.cockroach_cluster.test", "host.warm_sql_pods", "50"),
				),
			},
			{
				Config: cfg(100, "warm_sql_pods = 60", ""),
				Check: resource.ComposeTestCheckFunc(
					m.expectCalls(shapeWithoutWarm(ptr(int32(100))), warmOnly(60)),
					resource.TestCheckResourceAttr(name, "host.storage_gib", "100"),
					resource.TestCheckResourceAttr(name, "host.warm_sql_pods", "60"),
				),
			},
			{
				Config: cfg(120, "warm_sql_pods = 60", ""),
				Check: resource.ComposeTestCheckFunc(
					m.expectCalls(shapeWithoutWarm(ptr(int32(120)))),
					resource.TestCheckResourceAttr(name, "host.warm_sql_pods", "60"),
				),
			},
			{
				Config: cfg(120, "warm_sql_pods = 0", ""),
				Check: resource.ComposeTestCheckFunc(
					m.expectCalls(shapeWithoutWarm(nil), warmOnly(0)),
					resource.TestCheckResourceAttr(name, "host.warm_sql_pods", "0"),
				),
			},
			{
				Config: cfg(140, "warm_sql_pods = 70", `cockroach_version = "`+latestClusterMajorVersion+`"`),
				Check: resource.ComposeTestCheckFunc(
					m.expectCalls(versionOnly(latestClusterMajorVersion), shapeWithoutWarm(ptr(int32(140))), warmOnly(70)),
					resource.TestCheckResourceAttr(name, "host.warm_sql_pods", "70"),
				),
			},
			{
				// A value changed outside Terraform is set back.
				PreConfig: func() {
					host := *m.cluster.Config.Host
					host.WarmPool = &client.HostWarmPool{CountPerRegion: 99}
					m.cluster.Config.Host = &host
				},
				Config: cfg(140, "warm_sql_pods = 70", `cockroach_version = "`+latestClusterMajorVersion+`"`),
				Check: resource.ComposeTestCheckFunc(
					m.expectCalls(shapeWithoutWarm(ptr(int32(140))), warmOnly(70)),
					resource.TestCheckResourceAttr(name, "host.warm_sql_pods", "70"),
				),
			},
			{
				// Leaving the attribute out keeps the current value.
				Config:   cfg(140, "", `cockroach_version = "`+latestClusterMajorVersion+`"`),
				PlanOnly: true,
			},
			{
				// An unrelated change plans the current value and sends no
				// warm request.
				Config: cfg(160, "", `cockroach_version = "`+latestClusterMajorVersion+`"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectKnownValue(name, tfjsonpath.New("host").AtMapKey("warm_sql_pods"), knownvalue.Int64Exact(70)),
					},
				},
				Check: resource.ComposeTestCheckFunc(
					m.expectCalls(shapeWithoutWarm(ptr(int32(160)))),
					resource.TestCheckResourceAttr(name, "host.warm_sql_pods", "70"),
				),
			},
			{
				// Import with the feature on reads the API's value.
				ResourceName:      name,
				ImportState:       true,
				ImportStateVerify: true,
			},
		},
	})
}

// TestIntegrationHostClusterLabelsOnlyNoWarmCall verifies that an apply that
// doesn't change warm_sql_pods never sends it.
func TestIntegrationHostClusterLabelsOnlyNoWarmCall(t *testing.T) {
	clusterName := fmt.Sprintf("%s-host-labels-%s", tfTestPrefix, GenerateRandomString(3))
	m, restore := newWarmPoolFake(t, uuid.Nil.String(), clusterName, nil)
	defer restore()

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: warmPoolHostConfig(clusterName, 15, "", ""),
				Check:  m.expectCalls(),
			},
			{
				Config: warmPoolHostConfig(clusterName, 15, "", `labels = { team = "db" }`),
				Check: resource.ComposeTestCheckFunc(
					m.expectCalls(shapeWithoutWarm(nil)),
					resource.TestCheckNoResourceAttr("cockroach_cluster.test", "host.warm_sql_pods"),
				),
			},
			{
				// Writing the default explicitly sends nothing.
				Config: warmPoolHostConfig(clusterName, 15, "warm_sql_pods = 0", `labels = { team = "db" }`),
				Check: resource.ComposeTestCheckFunc(
					m.expectCalls(shapeWithoutWarm(nil)),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "host.warm_sql_pods", "0"),
				),
			},
		},
	})
}

// TestIntegrationHostClusterWarmCallServerError verifies that a 500 fails the
// apply, earlier changes are saved, and re-applying converges.
func TestIntegrationHostClusterWarmCallServerError(t *testing.T) {
	clusterName := fmt.Sprintf("%s-host-5xx-%s", tfTestPrefix, GenerateRandomString(3))
	m, restore := newWarmPoolFake(t, uuid.Nil.String(), clusterName, &client.HostWarmPool{CountPerRegion: 30})
	defer restore()

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: warmPoolHostConfig(clusterName, 15, "warm_sql_pods = 30", "")},
			{
				PreConfig: func() {
					m.calls = nil
					m.warmErr = fmt.Errorf("internal error")
					m.warmStatus = http.StatusInternalServerError
				},
				Config:      warmPoolHostConfig(clusterName, 100, "warm_sql_pods = 45", ""),
				ExpectError: regexp.MustCompile(`(?s)Could not update warm SQL pods.*internal error`),
			},
			{
				// Storage 100 was saved; warm kept 30.
				PreConfig: func() {
					if err := m.expectCalls(shapeWithoutWarm(ptr(int32(100))), warmOnly(45))(nil); err != nil {
						t.Errorf("failed apply: %v", err)
					}
				},
				Config:   warmPoolHostConfig(clusterName, 100, "warm_sql_pods = 30", ""),
				PlanOnly: true,
			},
			{
				PreConfig: func() { m.warmErr = nil },
				Config:    warmPoolHostConfig(clusterName, 100, "warm_sql_pods = 45", ""),
				Check: resource.ComposeTestCheckFunc(
					m.expectCalls(shapeWithoutWarm(ptr(int32(100))), warmOnly(45)),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "host.warm_sql_pods", "45"),
				),
			},
		},
	})
}

// TestIntegrationHostClusterWarmCall403 verifies that a 403 fails the apply,
// earlier changes are saved, and re-applying with the flag on converges.
func TestIntegrationHostClusterWarmCall403(t *testing.T) {
	clusterName := fmt.Sprintf("%s-host-403-%s", tfTestPrefix, GenerateRandomString(3))
	m, restore := newWarmPoolFake(t, uuid.Nil.String(), clusterName, &client.HostWarmPool{CountPerRegion: 30})
	defer restore()

	config := warmPoolHostConfig(clusterName, 100, "warm_sql_pods = 50", "")
	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: warmPoolHostConfig(clusterName, 15, "warm_sql_pods = 30", "")},
			{
				PreConfig: func() {
					m.calls = nil
					m.setFlag(false)
				},
				Config:      config,
				ExpectError: regexp.MustCompile(`(?s)Could not update warm SQL pods.*not\s+enabled\s+for\s+this\s+organization`),
			},
			{
				// Storage 100 was saved; warm kept 30.
				PreConfig: func() {
					if err := m.expectCalls(shapeWithoutWarm(ptr(int32(100))), warmOnly(50))(nil); err != nil {
						t.Errorf("failed apply: %v", err)
					}
				},
				Config:   warmPoolHostConfig(clusterName, 100, "warm_sql_pods = 30", ""),
				PlanOnly: true,
			},
			{
				PreConfig: func() { m.setFlag(true) },
				Config:    config,
				Check: resource.ComposeTestCheckFunc(
					m.expectCalls(shapeWithoutWarm(ptr(int32(100))), warmOnly(50)),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "host.storage_gib", "100"),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "host.warm_sql_pods", "50"),
				),
			},
		},
	})
}

// TestIntegrationHostClusterWarmPoolHiddenAfterSet verifies that once the API
// hides the pool, state keeps the value and never resends it.
func TestIntegrationHostClusterWarmPoolHiddenAfterSet(t *testing.T) {
	clusterName := fmt.Sprintf("%s-host-hidden-%s", tfTestPrefix, GenerateRandomString(3))
	m, restore := newWarmPoolFake(t, uuid.Nil.String(), clusterName, &client.HostWarmPool{CountPerRegion: 30})
	defer restore()

	hide := func() {
		host := *m.cluster.Config.Host
		host.WarmPool = nil
		m.cluster.Config.Host = &host
		m.calls = nil
	}
	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: warmPoolHostConfig(clusterName, 15, "warm_sql_pods = 30", "")},
			{
				PreConfig: hide,
				Config:    warmPoolHostConfig(clusterName, 15, "warm_sql_pods = 30", ""),
				PlanOnly:  true,
			},
			{
				Config: warmPoolHostConfig(clusterName, 15, "warm_sql_pods = 30", `labels = { team = "db" }`) +
					warmPoolDataSource,
				Check: resource.ComposeTestCheckFunc(
					m.expectCalls(shapeWithoutWarm(nil)),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "host.warm_sql_pods", "30"),
					resource.TestCheckNoResourceAttr("data.cockroach_cluster.test", "host.warm_sql_pods"),
				),
			},
			{
				// A change while hidden is sent and refused.
				PreConfig: func() {
					m.warmErr = fmt.Errorf("configuring warm SQL pods is not enabled for this organization")
				},
				Config:      warmPoolHostConfig(clusterName, 15, "warm_sql_pods = 40", `labels = { team = "db" }`),
				ExpectError: regexp.MustCompile(`(?s)Could not update warm SQL pods.*not\s+enabled\s+for\s+this\s+organization`),
			},
			{
				PreConfig: func() {
					if err := m.expectCalls(shapeWithoutWarm(nil), warmOnly(40))(nil); err != nil {
						t.Errorf("refused apply: %v", err)
					}
				},
				Config:   warmPoolHostConfig(clusterName, 15, "warm_sql_pods = 30", `labels = { team = "db" }`),
				PlanOnly: true,
			},
		},
	})
}

// TestIntegrationHostClusterWarmCallFailureKeepsBackupUpdate verifies that a
// refused warm request doesn't stop the backup change in the same apply.
func TestIntegrationHostClusterWarmCallFailureKeepsBackupUpdate(t *testing.T) {
	clusterName := fmt.Sprintf("%s-host-backup-%s", tfTestPrefix, GenerateRandomString(3))
	m, restore := newWarmPoolFake(t, uuid.Nil.String(), clusterName, &client.HostWarmPool{CountPerRegion: 30})
	defer restore()

	backup := func(days int) string {
		return fmt.Sprintf(`backup_config = { enabled = true, retention_days = %d, frequency_minutes = 60 }`, days)
	}
	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: warmPoolHostConfig(clusterName, 15, "warm_sql_pods = 30", backup(30))},
			{
				PreConfig: func() {
					m.calls = nil
					m.backupCalls = nil
					m.backupAfter = nil
					m.setFlag(false)
				},
				Config:      warmPoolHostConfig(clusterName, 100, "warm_sql_pods = 50", backup(7)),
				ExpectError: regexp.MustCompile(`(?s)Could not update warm SQL pods.*not\s+enabled\s+for\s+this\s+organization`),
			},
			{
				PreConfig: func() {
					if len(m.backupCalls) != 1 || m.backupCalls[0].RetentionDays == nil || *m.backupCalls[0].RetentionDays != 7 {
						t.Errorf("expected one backup update to 7 days, got %+v", m.backupCalls)
					}
					// Backup runs between the shape and warm requests.
					if len(m.backupAfter) != 1 || m.backupAfter[0] != 1 {
						t.Errorf("expected the backup update after the shape request only, got %v", m.backupAfter)
					}
					if err := m.expectCalls(shapeWithoutWarm(ptr(int32(100))), warmOnly(50))(nil); err != nil {
						t.Errorf("refused apply: %v", err)
					}
				},
				Config:   warmPoolHostConfig(clusterName, 100, "warm_sql_pods = 30", backup(7)),
				PlanOnly: true,
			},
		},
	})
}

// TestIntegrationHostClusterWarmSQLPodsIgnoreChanges verifies that with
// ignore_changes, an unrelated change doesn't overwrite an outside change.
func TestIntegrationHostClusterWarmSQLPodsIgnoreChanges(t *testing.T) {
	clusterName := fmt.Sprintf("%s-host-ignore-%s", tfTestPrefix, GenerateRandomString(3))
	m, restore := newWarmPoolFake(t, uuid.Nil.String(), clusterName, &client.HostWarmPool{CountPerRegion: 30})
	defer restore()

	const lifecycle = `lifecycle { ignore_changes = [host.warm_sql_pods] }`
	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: warmPoolHostConfig(clusterName, 15, "warm_sql_pods = 30", lifecycle)},
			{
				PreConfig: func() {
					m.calls = nil
					host := *m.cluster.Config.Host
					host.WarmPool = &client.HostWarmPool{CountPerRegion: 50}
					m.cluster.Config.Host = &host
				},
				Config: warmPoolHostConfig(clusterName, 100, "warm_sql_pods = 30", lifecycle),
				Check: resource.ComposeTestCheckFunc(
					m.expectCalls(shapeWithoutWarm(ptr(int32(100)))),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "host.warm_sql_pods", "50"),
				),
			},
			{
				// Changed again after the refresh, as under -refresh=false:
				// the newer 70 isn't overwritten.
				PreConfig: func() {
					m.onShape = func() {
						host := *m.cluster.Config.Host
						host.WarmPool = &client.HostWarmPool{CountPerRegion: 70}
						m.cluster.Config.Host = &host
						m.onShape = nil
					}
				},
				Config: warmPoolHostConfig(clusterName, 120, "warm_sql_pods = 30", lifecycle),
				Check:  m.expectCalls(shapeWithoutWarm(ptr(int32(120)))),
			},
		},
	})
}

// TestIntegrationHostClusterWarmSQLPodsStaleState verifies that dropping the
// attribute while the value moved after the refresh sends nothing and stays
// consistent.
func TestIntegrationHostClusterWarmSQLPodsStaleState(t *testing.T) {
	clusterName := fmt.Sprintf("%s-host-stale-%s", tfTestPrefix, GenerateRandomString(3))
	m, restore := newWarmPoolFake(t, uuid.Nil.String(), clusterName, &client.HostWarmPool{CountPerRegion: 30})
	defer restore()

	setPool := func(n int32) func() {
		return func() {
			host := *m.cluster.Config.Host
			host.WarmPool = &client.HostWarmPool{CountPerRegion: n}
			m.cluster.Config.Host = &host
			m.onShape = nil
		}
	}
	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: warmPoolHostConfig(clusterName, 15, "warm_sql_pods = 30", "")},
			{
				// The value moves to 50 mid-apply; state keeps the planned 30.
				PreConfig: func() {
					m.calls = nil
					m.onShape = setPool(50)
				},
				Config: warmPoolHostConfig(clusterName, 100, "", ""),
				Check:  m.expectCalls(shapeWithoutWarm(ptr(int32(100)))),
			},
		},
	})
}

// TestIntegrationHostClusterWarmSQLPodsNullStateFlagOn verifies that with a
// null state, a configured 0 is sent once the API reports a value.
func TestIntegrationHostClusterWarmSQLPodsNullStateFlagOn(t *testing.T) {
	clusterName := fmt.Sprintf("%s-host-nullon-%s", tfTestPrefix, GenerateRandomString(3))
	m, restore := newWarmPoolFake(t, uuid.Nil.String(), clusterName, nil)
	defer restore()
	m.setFlag(false)
	m.hiddenCount = 50

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: warmPoolHostConfig(clusterName, 15, "", ""),
				Check:  resource.TestCheckNoResourceAttr("cockroach_cluster.test", "host.warm_sql_pods"),
			},
			{
				// The flag turns on mid-apply; the API reports 50.
				PreConfig: func() {
					m.calls = nil
					m.onShape = func() {
						m.setFlag(true)
						m.onShape = nil
					}
				},
				Config: warmPoolHostConfig(clusterName, 100, "warm_sql_pods = 0", ""),
				Check: resource.ComposeTestCheckFunc(
					m.expectCalls(shapeWithoutWarm(ptr(int32(100))), warmOnly(0)),
					resource.TestCheckResourceAttr("cockroach_cluster.test", "host.warm_sql_pods", "0"),
				),
			},
		},
	})
}

// TestIntegrationHostClusterCreateWarmSQLPodsNotEnabled verifies that create
// with the flag off sends the value and fails with the API's message.
func TestIntegrationHostClusterCreateWarmSQLPodsNotEnabled(t *testing.T) {
	if os.Getenv(CockroachAPIKey) == "" {
		os.Setenv(CockroachAPIKey, "fake")
	}
	clusterName := fmt.Sprintf("%s-host-noflag-%s", tfTestPrefix, GenerateRandomString(3))
	ctrl := gomock.NewController(t)
	s := mock_client.NewMockService(ctrl)
	defer HookGlobal(&NewService, func(c *client.Client) client.Service {
		return s
	})()

	s.EXPECT().CreateCluster(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, req *client.CreateClusterRequest) (*client.Cluster, *http.Response, error) {
			if got := req.Spec.Host.WarmSqlPods; got == nil || *got != 30 {
				t.Errorf("expected warm_sql_pods 30 in the create request, got %v", got)
			}
			return nil, &http.Response{StatusCode: http.StatusForbidden},
				fmt.Errorf("configuring warm SQL pods is not enabled for this organization")
		})

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      warmPoolHostConfig(clusterName, 15, "warm_sql_pods = 30", ""),
			ExpectError: regexp.MustCompile(`not\s+enabled\s+for\s+this\s+organization`),
		}},
	})
}
