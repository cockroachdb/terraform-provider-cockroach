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
	"fmt"
	"net/http"

	"github.com/cockroachdb/cockroach-cloud-sdk-go/v12/pkg/client"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type clusterDataSource struct {
	provider *provider
}

func (d *clusterDataSource) Schema(
	_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse,
) {
	resp.Schema = schema.Schema{
		Description: "CockroachDB Cloud cluster. Can be Dedicated, Host, or Serverless.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Required: true,
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Name of the cluster.",
				Computed:            true,
			},
			"cockroach_version": schema.StringAttribute{
				Computed:    true,
				Description: "The major version of CockroachDB running on the cluster. (e.g. v25.0)",
			},
			"full_version": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The full version string of CockroachDB running on the cluster. (e.g. v25.0.1)",
			},
			"plan": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "Denotes cluster plan type: 'BASIC' or 'STANDARD' or 'ADVANCED'. " +
					"For a cluster in a Cockroach Continuum organization this reports the plan the " +
					"cluster's `edition` came from. See [Migrating to Cockroach Continuum]" +
					"(https://registry.terraform.io/providers/cockroachdb/cockroach/latest/docs/guides/cockroach-continuum-migration).",
			},
			"edition": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "Denotes the cluster's edition. Set on clusters in Cockroach " +
					"Continuum organizations, and null elsewhere. Allowed values are:" +
					formatEnumMarkdownList(client.AllowedEditionTypeEnumValues),
			},
			"cloud_provider": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "Cloud provider used to host the cluster. Allowed values are:" +
					formatEnumMarkdownList(client.AllowedCloudProviderTypeEnumValues),
			},
			"account_id": schema.StringAttribute{
				Computed:    true,
				Description: "The cloud provider account ID that hosts the cluster. Needed for CMEK and other advanced features.",
			},
			"customer_cloud_account": schema.SingleNestedAttribute{
				Computed: true,
				MarkdownDescription: "Cloud-specific details required to host the cluster in your own cloud account." +
					" Returned value is one of: `aws`, `gcp`, or `azure`. This feature is available in" +
					" [Private Preview](https://www.cockroachlabs.com/docs/stable/cockroachdb-feature-availability)." +
					" Contact your Cockroach Labs account team to enable this feature.",
				Attributes: map[string]schema.Attribute{
					"aws": schema.SingleNestedAttribute{
						Computed: true,
						Attributes: map[string]schema.Attribute{
							"arn": schema.StringAttribute{
								Computed:            true,
								MarkdownDescription: "The AWS IAM Role ARN that CockroachDB Cloud will assume in your account.",
							},
						},
					},
					"gcp": schema.SingleNestedAttribute{
						Computed: true,
						Attributes: map[string]schema.Attribute{
							"service_account_email": schema.StringAttribute{
								Computed:            true,
								MarkdownDescription: "The customer-owned GCP service account email CockroachDB Cloud will impersonate.",
							},
						},
					},
					"azure": schema.SingleNestedAttribute{
						Computed: true,
						Attributes: map[string]schema.Attribute{
							"subscription_id": schema.StringAttribute{
								Computed:            true,
								MarkdownDescription: "The Azure subscription ID in the customer-owned tenant.",
							},
							"tenant_id": schema.StringAttribute{
								Computed:            true,
								MarkdownDescription: "The customer-owned Azure tenant ID that contains the subscription.",
							},
						},
					},
				},
			},
			"serverless": schema.SingleNestedAttribute{
				Computed: true,
				Attributes: map[string]schema.Attribute{
					"spend_limit": schema.Int64Attribute{
						DeprecationMessage:  "The `spend_limit` attribute is deprecated and will be removed in a future release of the provider. Configure 'usage_limits' instead.",
						Computed:            true,
						MarkdownDescription: "Spend limit in US cents.",
					},
					"usage_limits": schema.SingleNestedAttribute{
						Computed: true,
						Attributes: map[string]schema.Attribute{
							"request_unit_limit": schema.Int64Attribute{
								Computed:            true,
								MarkdownDescription: "Maximum number of Request Units that the cluster can consume during the month.",
							},
							"storage_mib_limit": schema.Int64Attribute{
								Computed:            true,
								MarkdownDescription: "Maximum amount of storage (in MiB) that the cluster can have at any time during the month.",
							},
							"provisioned_virtual_cpus": schema.Int64Attribute{
								Computed:            true,
								MarkdownDescription: "Maximum number of vCPUs that the cluster can use.",
							},
						},
					},
					"routing_id": schema.StringAttribute{
						Computed:    true,
						Description: "Cluster identifier in a connection string.",
					},
					"upgrade_type": schema.StringAttribute{
						Computed:    true,
						Description: "Dictates the behavior of CockroachDB major version upgrades.",
					},
					"with_empty_ip_allowlist": schema.BoolAttribute{
						Computed:    true,
						Description: "This field is set to null for internal reasons and can be safely ignored.",
					},
				},
			},
			"dedicated": schema.SingleNestedAttribute{
				Computed: true,
				Attributes: map[string]schema.Attribute{
					"machine_type": schema.StringAttribute{
						Computed:    true,
						Description: "Machine type identifier within the given cloud provider, ex. m6.xlarge, n2-standard-4.",
					},
					"num_virtual_cpus": schema.Int64Attribute{
						Computed:    true,
						Description: "Number of virtual CPUs per node in the cluster.",
					},
					"storage_gib": schema.Int64Attribute{
						Computed:    true,
						Description: "Storage amount per node in GiB.",
					},
					"memory_gib": schema.Float64Attribute{
						Computed:    true,
						Description: "Memory per node in GiB.",
					},
					"disk_iops": schema.Int64Attribute{
						Computed:    true,
						Description: "Number of disk I/O operations per second that are permitted on each node in the cluster. This value reflects the actual provisioned IOPS, which may differ from the value specified during cluster creation or update. A value of zero indicates the cloud provider-specific default.",
					},
					"private_network_visibility": schema.BoolAttribute{
						Computed:    true,
						Description: "Indicates whether private IP addresses are assigned to nodes. Required for CMEK and other advanced networking features.",
					},
					"cidr_range": schema.StringAttribute{
						Computed:    true,
						Description: "The IPv4 range in CIDR format that is in use by the cluster. It is only set on GCP clusters and is otherwise empty.",
					},
					"supports_cluster_virtualization": schema.BoolAttribute{
						Computed:            true,
						MarkdownDescription: "Specifies whether an Advanced cluster is started with a virtual cluster architecture.",
					},
				},
			},
			"host": schema.SingleNestedAttribute{
				Computed:    true,
				Description: "Hardware of a host cluster, which provides dedicated hardware for virtual clusters.",
				Attributes: map[string]schema.Attribute{
					"num_virtual_cpus": schema.Int64Attribute{
						Computed:    true,
						Description: "Number of virtual CPUs per node in the cluster.",
					},
					"storage_gib": schema.Int64Attribute{
						Computed:    true,
						Description: "Storage amount per node in GiB.",
					},
					"memory_gib": schema.Float64Attribute{
						Computed:    true,
						Description: "Memory per node in GiB.",
					},
					"disk_iops": schema.Int64Attribute{
						Computed:    true,
						Description: "Number of disk I/O operations per second that are permitted on each node in the cluster. This value reflects the actual provisioned IOPS, which may differ from the value specified during cluster creation or update. A value of zero indicates the cloud provider-specific default.",
					},
					"cidr_range": schema.StringAttribute{
						Computed:    true,
						Description: "The IPv4 range in CIDR format that is in use by the cluster. It is only set on GCP clusters and is otherwise empty.",
					},
					"warm_sql_pods": schema.Int64Attribute{
						Computed:    true,
						Description: "Number of warm SQL pods each region of the host cluster keeps. `0` means the default. Null when the feature flag is off for the organization.",
					},
				},
			},
			"regions": schema.ListNestedAttribute{
				Computed: true,
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"name": schema.StringAttribute{
							Computed:    true,
							Description: "Region code used by the cluster's cloud provider.",
						},
						"sql_dns": schema.StringAttribute{
							Computed:    true,
							Description: "DNS name of the cluster's SQL interface. Used to connect to the cluster with IP allowlisting.",
						},
						"ui_dns": schema.StringAttribute{
							Computed:    true,
							Description: "DNS name used when connecting to the DB Console for the cluster.",
						},
						"internal_dns": schema.StringAttribute{
							Computed:    true,
							Description: "Internal DNS name of the cluster within the cloud provider's network. Used to connect to the cluster with PrivateLink or VPC peering.",
						},
						"private_endpoint_dns": schema.StringAttribute{
							Computed:    true,
							Description: "Domain name of the cluster for the private endpoint connection. This DNS name is used by GCP Private Service Connect to connect to the cluster.",
						},
						"node_count": schema.Int64Attribute{
							Computed:    true,
							Description: "Number of nodes in the region. Will always be 0 for serverless clusters.",
						},
						"num_virtual_cpus": schema.Int64Attribute{
							Computed:    true,
							Description: "Number of virtual CPUs per node in this region. May differ across regions in a heterogeneous Advanced cluster. Only populated for Advanced clusters.",
						},
						"machine_type": schema.StringAttribute{
							Computed:    true,
							Description: "Machine type identifier per node in this region, e.g., m6.xlarge, n2-standard-4. May differ across regions in a heterogeneous Advanced cluster. Only populated for Advanced clusters.",
						},
						"primary": schema.BoolAttribute{
							Computed:    true,
							Description: "Denotes whether this is the primary region in a serverless cluster. Dedicated clusters don't have a primary region.",
						},
						"s3_vpc_endpoint_id": schema.StringAttribute{
							Computed:    true,
							Description: "The ID of the AWS S3 VPC gateway endpoint for this region. Used to configure S3 bucket policies that restrict access to traffic from this VPC endpoint. Only populated for Advanced clusters on AWS.",
						},
					},
				},
			},
			"state": schema.StringAttribute{
				Computed:    true,
				Description: "Describes whether the cluster is being created, updated, deleted, etc.",
			},
			"creator_id": schema.StringAttribute{
				Computed:    true,
				Description: "ID of the user who created the cluster.",
			},
			"operation_status": schema.StringAttribute{
				Computed:    true,
				Description: "Describes the current long-running operation, if any.",
			},
			"upgrade_status": schema.StringAttribute{
				Computed:    true,
				Description: "Describes the status of any in-progress CockroachDB upgrade or rollback.",
			},
			"parent_id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The ID of the cluster's parent folder. 'root' is used for a cluster at the root level.",
			},
			"delete_protection": schema.BoolAttribute{
				Computed:    true,
				Description: "Set to true to enable delete protection on the cluster.",
			},
			"backup_config": schema.SingleNestedAttribute{
				Computed: true,
				Attributes: map[string]schema.Attribute{
					"enabled": schema.BoolAttribute{
						Computed:    true,
						Description: "Indicates whether backups are enabled.",
					},
					"retention_days": schema.Int64Attribute{
						Computed:            true,
						MarkdownDescription: "The number of days to retain backups for.",
					},
					"frequency_minutes": schema.Int64Attribute{
						Computed:    true,
						Description: "The frequency of backups in minutes.",
					},
				},
			},
			"security_settings": schema.SingleNestedAttribute{
				Computed:            true,
				MarkdownDescription: "The security settings of the cluster. Null for Standard, Basic and host clusters.",
				Attributes: map[string]schema.Attribute{
					"tls_policy": schema.StringAttribute{
						Computed:            true,
						MarkdownDescription: "The TLS policy for SQL, RPC and HTTP connections to the cluster.",
					},
				},
			},
			"labels": schema.MapAttribute{
				Computed:    true,
				ElementType: types.StringType,
				Description: "Map of key-value pairs used to organize and categorize resources.",
			},
		},
	}
}

func (d *clusterDataSource) Metadata(
	_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse,
) {
	resp.TypeName = req.ProviderTypeName + "_cluster"
}

func (d *clusterDataSource) Configure(
	_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse,
) {
	if req.ProviderData == nil {
		return
	}
	var ok bool
	if d.provider, ok = req.ProviderData.(*provider); !ok {
		resp.Diagnostics.AddError("Internal provider error",
			fmt.Sprintf("Error in Configure: expected %T but got %T", provider{}, req.ProviderData))
	}
}

func (d *clusterDataSource) Read(
	ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse,
) {
	if d.provider == nil || !d.provider.configured {
		addConfigureProviderErr(&resp.Diagnostics)
		return
	}

	var state CockroachClusterDataSource
	diags := req.Config.Get(ctx, &state)

	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		resp.Diagnostics.AddWarning("Error loading the cluster", "")
		return
	}

	if state.ID.IsNull() {
		resp.Diagnostics.AddError(
			"ID can't be null",
			"The ID field is null, but it never should be. Please double check the value!",
		)
		return
	}
	clusterID := state.ID.ValueString()
	if !uuidRegex.MatchString(clusterID) {
		resp.Diagnostics.AddError(
			"Unexpected cluster ID format",
			fmt.Sprintf("'%s' is not a valid cluster ID format. Expected UUID.", clusterID),
		)
		return
	}

	traceAPICall("GetCluster")
	cockroachCluster, httpResp, err := d.provider.service.GetCluster(ctx, clusterID)
	if httpResp != nil && httpResp.StatusCode == http.StatusNotFound {
		resp.Diagnostics.AddError(
			"Cluster not found",
			fmt.Sprintf("Couldn't find a cluster with ID %s", clusterID))
		return
	}
	if err != nil {
		resp.Diagnostics.AddError(
			"Error getting cluster info",
			fmt.Sprintf("Unexpected error while retrieving cluster info: %v", formatAPIErrorMessage(err)))
		return
	}

	traceAPICall("GetBackupConfiguration")
	remoteBackupConfig, _, err := d.provider.service.GetBackupConfiguration(ctx, cockroachCluster.Id)
	if err != nil {
		resp.Diagnostics.AddError(
			"Error getting backup configuration",
			fmt.Sprintf("Could not get backup configuration: %s", formatAPIErrorMessage(err)),
		)
		return
	}

	securitySettings, diags := getClusterSecuritySettings(ctx, d.provider.service, cockroachCluster)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	// The concept of a plan doesn't apply to data sources.
	// Using a nil plan means we won't try to re-sort the region list.
	var newState CockroachCluster
	resp.Diagnostics.Append(
		loadClusterToTerraformState(ctx, cockroachCluster, remoteBackupConfig, securitySettings, &newState, nil)...,
	)
	continuumSynthesizePlan(&newState)
	// The data-source schema has no `timeouts` attribute; convert to the
	// data-source model so field-set matches the schema.
	dsState := cockroachClusterToDataSource(&newState)
	diags = resp.State.Set(ctx, dsState)
	resp.Diagnostics.Append(diags...)
}

// cockroachClusterToDataSource projects the shared resource model onto the
// data-source model, dropping the resource-only `timeouts` field.
func cockroachClusterToDataSource(c *CockroachCluster) CockroachClusterDataSource {
	return CockroachClusterDataSource{
		ID:                   c.ID,
		Name:                 c.Name,
		CloudProvider:        c.CloudProvider,
		AccountId:            c.AccountId,
		CustomerCloudAccount: c.CustomerCloudAccount,
		DedicatedConfig:      c.DedicatedConfig,
		ServerlessConfig:     c.ServerlessConfig,
		HostConfig:           c.HostConfig,
		Regions:              c.Regions,
		CockroachVersion:     c.CockroachVersion,
		FullVersion:          c.FullVersion,
		Plan:                 c.Plan,
		Edition:              c.Edition,
		State:                c.State,
		CreatorId:            c.CreatorId,
		OperationStatus:      c.OperationStatus,
		UpgradeStatus:        c.UpgradeStatus,
		ParentId:             c.ParentId,
		DeleteProtection:     c.DeleteProtection,
		BackupConfig:         c.BackupConfig,
		SecuritySettings:     c.SecuritySettings,
		Labels:               c.Labels,
	}
}

func NewClusterDataSource() datasource.DataSource {
	return &clusterDataSource{}
}
