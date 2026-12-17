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
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"time"

	"github.com/cockroachdb/cockroach-cloud-sdk-go/v12/pkg/client"
	"github.com/cockroachdb/terraform-provider-cockroach/internal/utils"
	"github.com/cockroachdb/terraform-provider-cockroach/internal/validators"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/resourcevalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/float64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/objectplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/retry"
)

const (
	clusterCreateTimeout = time.Hour
	clusterUpdateTimeout = time.Hour * 2

	clusterVersionPreview = "preview"

	// The message the API returns when a cluster create sets an edition in an
	// organization that is not on Cockroach Continuum.
	editionNotEnabledAPIMessage = "the requested edition is not enabled for this organization"
)

// iamPropagationTimeout is the max time to wait for IAM eventual consistency.
// This is a var (not const) to allow testing with shorter timeouts.
var iamPropagationTimeout = time.Minute * 10

type clusterResource struct {
	provider *provider
}

var AllowedUpgradeTypeTypeEnumValueStrings = func() []string {
	var strings []string
	for i := range client.AllowedUpgradeTypeTypeEnumValues {
		strings = append(strings, string(client.AllowedUpgradeTypeTypeEnumValues[i]))
	}
	return strings
}()

var AllowedEditionTypeEnumValueStrings = func() []string {
	var vals []string
	for i := range client.AllowedEditionTypeEnumValues {
		vals = append(vals, string(client.AllowedEditionTypeEnumValues[i]))
	}
	return vals
}()

var AllowedTLSPolicyTypeEnumValueStrings = func() []string {
	var vals []string
	for i := range client.AllowedTLSPolicyTypeEnumValues {
		vals = append(vals, string(client.AllowedTLSPolicyTypeEnumValues[i]))
	}
	return vals
}()

var regionSchema = schema.NestedAttributeObject{
	Attributes: map[string]schema.Attribute{
		"name": schema.StringAttribute{
			Required:    true,
			Description: "Name of the region. Should match the region code used by the cluster's cloud provider.",
		},
		"sql_dns": schema.StringAttribute{
			Computed:    true,
			Description: "DNS name of the cluster's SQL interface. Used to connect to the cluster with IP allowlisting.",
			PlanModifiers: []planmodifier.String{
				stringplanmodifier.UseStateForUnknown(),
			},
		},
		"ui_dns": schema.StringAttribute{
			Computed:    true,
			Description: "DNS name used when connecting to the DB Console for the cluster.",
			PlanModifiers: []planmodifier.String{
				stringplanmodifier.UseStateForUnknown(),
			},
		},
		"internal_dns": schema.StringAttribute{
			Computed:    true,
			Description: "Internal DNS name of the cluster within the cloud provider's network. Used to connect to the cluster with PrivateLink or VPC peering.",
			PlanModifiers: []planmodifier.String{
				stringplanmodifier.UseStateForUnknown(),
			},
		}, "private_endpoint_dns": schema.StringAttribute{
			Computed:    true,
			Description: "Domain name of the cluster for the private endpoint connection. This DNS name is used by GCP Private Service Connect to connect to the cluster.",
			PlanModifiers: []planmodifier.String{
				stringplanmodifier.UseStateForUnknown(),
			},
		},
		"node_count": schema.Int64Attribute{
			Optional: true,
			Computed: true,
			PlanModifiers: []planmodifier.Int64{
				int64planmodifier.UseStateForUnknown(),
			},
			Description: "Number of nodes in the region. Valid for Advanced clusters only.",
		},
		"num_virtual_cpus": schema.Int64Attribute{
			Optional: true,
			Computed: true,
			PlanModifiers: []planmodifier.Int64{
				int64planmodifier.UseStateForUnknown(),
			},
			MarkdownDescription: "Number of virtual CPUs per node in this region. Set this (or `machine_type`) on every region to create a heterogeneous Advanced cluster whose regions use different machine types. Mutually exclusive with the cluster-wide `dedicated.num_virtual_cpus`/`dedicated.machine_type` and with `machine_type` on the same region. Requires a feature flag to be enabled; valid for Advanced clusters only.",
		},
		"machine_type": schema.StringAttribute{
			Optional: true,
			Computed: true,
			PlanModifiers: []planmodifier.String{
				SuppressMachineTypeDrift(),
			},
			MarkdownDescription: "Machine type identifier per node in this region, e.g., m6.xlarge, n2-standard-4. Set this (or `num_virtual_cpus`) on every region to create a heterogeneous Advanced cluster. Mutually exclusive with the cluster-wide `dedicated.num_virtual_cpus`/`dedicated.machine_type` and with `num_virtual_cpus` on the same region. This attribute requires a feature flag to be enabled; it is recommended to use `num_virtual_cpus` instead. Valid for Advanced clusters only, and not supported on host clusters.",
		},
		"primary": schema.BoolAttribute{
			Optional: true,
			Computed: true,
			// No UseStateForUnknown: primary is coupled across regions. Marking one
			// region primary clears the flag on the others server-side, so a region
			// whose config omits primary can still change value at apply.
			Description: "Set to true to mark this region as the primary for a serverless cluster. Exactly one region must be primary. Dedicated clusters expect to have no primary region.",
		},
		"s3_vpc_endpoint_id": schema.StringAttribute{
			Computed:    true,
			Description: "The ID of the AWS S3 VPC gateway endpoint for this region. Used to configure S3 bucket policies that restrict access to traffic from this VPC endpoint. Only populated for Advanced clusters on AWS.",
			PlanModifiers: []planmodifier.String{
				stringplanmodifier.UseStateForUnknown(),
			},
		},
	},
}

func (r *clusterResource) Schema(
	ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse,
) {
	resp.Schema = schema.Schema{
		Description: "CockroachDB Cloud cluster.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Name of the cluster.",
				Required:            true,
			},
			"cockroach_version": schema.StringAttribute{
				Computed: true,
				Optional: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
				MarkdownDescription: "The major version of CockroachDB running on the cluster. This value can be used to orchestrate version upgrades. Supported for ADVANCED and STANDARD clusters (when `serverless.upgrade_type` set to 'MANUAL'). (e.g. v25.0)",
			},
			"full_version": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The full version string of CockroachDB running on the cluster. (e.g. v25.0.1)",
			},
			"account_id": schema.StringAttribute{
				Computed:    true,
				Description: "The cloud provider account ID that hosts the cluster. Needed for CMEK and other advanced features.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"customer_cloud_account": schema.SingleNestedAttribute{
				Optional: true,
				PlanModifiers: []planmodifier.Object{
					objectplanmodifier.UseStateForUnknown(),
				},
				MarkdownDescription: "Cloud-specific details required to host the cluster in your own cloud account." +
					" Only one of `aws`, `gcp`, or `azure` may be specified. This feature is available in" +
					" [Private Preview](https://www.cockroachlabs.com/docs/stable/cockroachdb-feature-availability)." +
					" Contact your Cockroach Labs account team to enable this feature.",
				Attributes: map[string]schema.Attribute{
					"aws": schema.SingleNestedAttribute{
						Optional: true,
						Attributes: map[string]schema.Attribute{
							"arn": schema.StringAttribute{
								Required:            true,
								MarkdownDescription: "The AWS IAM Role ARN that CockroachDB Cloud will assume in your account.",
							},
						},
					},
					"gcp": schema.SingleNestedAttribute{
						Optional: true,
						Attributes: map[string]schema.Attribute{
							"service_account_email": schema.StringAttribute{
								Required:            true,
								MarkdownDescription: "The customer-owned GCP service account email CockroachDB Cloud will impersonate.",
							},
						},
					},
					"azure": schema.SingleNestedAttribute{
						Optional: true,
						Attributes: map[string]schema.Attribute{
							"subscription_id": schema.StringAttribute{
								Required:            true,
								MarkdownDescription: "The Azure subscription ID in the customer-owned tenant.",
							},
							"tenant_id": schema.StringAttribute{
								Required:            true,
								MarkdownDescription: "The customer-owned Azure tenant ID that contains the subscription.",
							},
						},
					},
				},
			},
			"plan": schema.StringAttribute{
				Computed: true,
				Optional: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
				Validators: []validator.String{stringvalidator.OneOf("BASIC", "STANDARD", "ADVANCED")},
				MarkdownDescription: "Denotes cluster plan type: 'BASIC' or 'STANDARD' or 'ADVANCED'. " +
					"A plan applies only to clusters in organizations that are not on Cockroach " +
					"Continuum. Set `edition` instead for a cluster in a Continuum organization. " +
					"See [Migrating to Cockroach Continuum]" +
					"(https://registry.terraform.io/providers/cockroachdb/cockroach/latest/docs/guides/cockroach-continuum-migration) " +
					"for how to convert an existing configuration.",
			},
			"edition": schema.StringAttribute{
				Computed: true,
				Optional: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
				Validators: []validator.String{
					stringvalidator.OneOf(AllowedEditionTypeEnumValueStrings...),
				},
				MarkdownDescription: "Denotes the cluster's edition. Clusters in Cockroach Continuum " +
					"organizations set an `edition`; clusters in organizations that are not on " +
					"Continuum set a `plan` instead, so `edition` and `plan` cannot both be set. " +
					"`STANDARD` clusters require a `serverless` block and `MISSION_CRITICAL` clusters " +
					"require a `dedicated` or `host` block. Changing the edition of an existing cluster is not " +
					"currently supported. Allowed values are:" +
					formatEnumMarkdownList(client.AllowedEditionTypeEnumValues),
			},
			"cloud_provider": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Cloud provider used to host the cluster. Allowed values are:" +
					formatEnumMarkdownList(client.AllowedCloudProviderTypeEnumValues),
			},
			"serverless": schema.SingleNestedAttribute{
				Optional: true,
				PlanModifiers: []planmodifier.Object{
					objectplanmodifier.UseStateForUnknown(),
				},
				Attributes: map[string]schema.Attribute{
					"spend_limit": schema.Int64Attribute{
						DeprecationMessage:  "The `spend_limit` attribute is deprecated and will be removed in a future release of the provider. Configure 'usage_limits' instead.",
						Optional:            true,
						MarkdownDescription: "Spend limit in US cents.",
					},
					"usage_limits": schema.SingleNestedAttribute{
						Optional: true,
						Attributes: map[string]schema.Attribute{
							"request_unit_limit": schema.Int64Attribute{
								Optional: true,
								PlanModifiers: []planmodifier.Int64{
									int64planmodifier.UseStateForUnknown(),
								},
								MarkdownDescription: "Maximum number of Request Units that the cluster can consume during the month.",
							},
							"storage_mib_limit": schema.Int64Attribute{
								Optional: true,
								PlanModifiers: []planmodifier.Int64{
									int64planmodifier.UseStateForUnknown(),
								},
								MarkdownDescription: "Maximum amount of storage (in MiB) that the cluster can have at any time during the month.",
							},
							"provisioned_virtual_cpus": schema.Int64Attribute{
								Optional: true,
								PlanModifiers: []planmodifier.Int64{
									int64planmodifier.UseStateForUnknown(),
								},
								MarkdownDescription: "Maximum number of vCPUs that the cluster can use.",
							},
						},
					},
					"routing_id": schema.StringAttribute{
						Computed: true,
						PlanModifiers: []planmodifier.String{
							stringplanmodifier.UseStateForUnknown(),
						},
						Description: "Cluster identifier in a connection string.",
					},
					"upgrade_type": schema.StringAttribute{
						Computed: true,
						Optional: true,
						PlanModifiers: []planmodifier.String{
							stringplanmodifier.UseStateForUnknown(),
						},
						Validators: []validator.String{stringvalidator.OneOf(AllowedUpgradeTypeTypeEnumValueStrings...)},
						MarkdownDescription: "Dictates the behavior of CockroachDB major version upgrades. Manual upgrades are not supported on CockroachDB Basic. Manual or automatic upgrades are supported on CockroachDB Standard. If you omit the field, it defaults to `AUTOMATIC`. Allowed values are:" +
							formatEnumMarkdownList(AllowedUpgradeTypeTypeEnumValueStrings),
					},
					"with_empty_ip_allowlist": schema.BoolAttribute{
						Optional: true,
						Computed: true,
						PlanModifiers: []planmodifier.Bool{
							boolplanmodifier.UseStateForUnknown(),
						},
						Description: "Set to true to create the cluster with no default entries to the IP allowlist, blocking inbound connections until entries are added manually. This field is not used after cluster creation; to add new allowlist entries, configure your cluster as normal.",
					},
				},
			},
			"dedicated": schema.SingleNestedAttribute{
				Optional: true,
				PlanModifiers: []planmodifier.Object{
					objectplanmodifier.UseStateForUnknown(),
				},
				Attributes: map[string]schema.Attribute{
					"storage_gib": schema.Int64Attribute{
						Optional: true,
						Computed: true,
						PlanModifiers: []planmodifier.Int64{
							int64planmodifier.UseStateForUnknown(),
						},
						Description: "Storage amount per node in GiB.",
					},
					"disk_iops": schema.Int64Attribute{
						Optional: true,
						Computed: true,
						Validators: []validator.Int64{
							// If supplied this value must be non-zero. 0 is a
							// valid api value indicating the default being
							// returned but it causes a provider inconsistency.
							int64validator.AtLeast(1),
						},
						Description: "Number of disk I/O operations per second that are permitted on each node in the cluster. Only configurable for AWS clusters during creation. For GCP and Azure clusters, this value is ignored and the cloud provider default is used. Omit this attribute to use the server-side default based on machine type and storage size. The provisioned value may differ from the requested value.",
						// When omitted from config the server derives this from the
						// machine type and storage size. coordinateMachinePlan
						// resets it to unknown when either of those changes.
						PlanModifiers: []planmodifier.Int64{
							int64planmodifier.UseStateForUnknown(),
						},
					},
					"memory_gib": schema.Float64Attribute{
						Computed:    true,
						Description: "Memory per node in GiB.",
						// Derived from the machine type. coordinateMachinePlan
						// resets it to unknown when the plan implies a resize.
						PlanModifiers: []planmodifier.Float64{
							float64planmodifier.UseStateForUnknown(),
						},
					},
					"machine_type": schema.StringAttribute{
						Optional:            true,
						Computed:            true,
						MarkdownDescription: "Machine type identifier within the given cloud provider, e.g., m6.xlarge, n2-standard-4. This attribute requires a feature flag to be enabled. It is recommended to leave this empty and use `num_virtual_cpus` to control the machine type.",
						PlanModifiers: []planmodifier.String{
							SuppressMachineTypeDrift(),
						},
					},
					"num_virtual_cpus": schema.Int64Attribute{
						Optional: true,
						Computed: true,
						PlanModifiers: []planmodifier.Int64{
							int64planmodifier.UseStateForUnknown(),
						},
						Description: "Number of virtual CPUs per node in the cluster. Mutually exclusive with per-region `regions[].num_virtual_cpus`/`machine_type`.",
					},
					"private_network_visibility": schema.BoolAttribute{
						Optional:            true,
						Computed:            true,
						MarkdownDescription: "Set to true to assign private IP addresses to nodes. Required for CMEK and other advanced networking features. Clusters created with this flag will have advanced security features enabled.  This cannot be changed after cluster creation and incurs additional charges.  Mission Critical clusters use private IP addresses, so `false` is rejected. See [Create an Advanced Cluster](https://www.cockroachlabs.com/docs/cockroachcloud/create-an-advanced-cluster.html#step-6-configure-advanced-security-features) and [Pricing](https://www.cockroachlabs.com/pricing/) for more information.",
						PlanModifiers: []planmodifier.Bool{
							boolplanmodifier.UseStateForUnknown(),
						},
					},
					"cidr_range": schema.StringAttribute{
						Optional:    true,
						Computed:    true,
						Description: "The IPv4 range in CIDR format that will be used by the cluster. This is supported only on GCP, and must have a subnet mask no larger than /19. Defaults to \"172.28.0.0/14\". This cannot be changed after cluster creation.",
						PlanModifiers: []planmodifier.String{
							stringplanmodifier.UseStateForUnknown(),
						},
					},
					"supports_cluster_virtualization": schema.BoolAttribute{
						Optional: true,
						// This is false since our SDK does not currently provide
						// any indicator of whether a cluster supports PCR or not.
						Computed:            false,
						MarkdownDescription: "supports_cluster_virtualization specifies whether an Advanced cluster is started with a virtual cluster architecture. This field is restricted to Private Preview usage; see our documentation for details: https://www.cockroachlabs.com/docs/stable/cluster-virtualization-overview",
						PlanModifiers: []planmodifier.Bool{
							boolplanmodifier.UseStateForUnknown(),
						},
					},
				},
			},
			"host": schema.SingleNestedAttribute{
				Optional: true,
				MarkdownDescription: "Configures a host cluster, which provides dedicated hardware for " +
					"virtual clusters. Host clusters are available only in Cockroach Continuum " +
					"organizations.",
				PlanModifiers: []planmodifier.Object{
					objectplanmodifier.UseStateForUnknown(),
				},
				Attributes: map[string]schema.Attribute{
					"storage_gib": schema.Int64Attribute{
						Optional: true,
						Computed: true,
						PlanModifiers: []planmodifier.Int64{
							int64planmodifier.UseStateForUnknown(),
						},
						Description: "Storage amount per node in GiB.",
					},
					"disk_iops": schema.Int64Attribute{
						Optional: true,
						Computed: true,
						Validators: []validator.Int64{
							// If supplied this value must be non-zero. 0 is a
							// valid api value indicating the default being
							// returned but it causes a provider inconsistency.
							int64validator.AtLeast(1),
						},
						Description: "Number of disk I/O operations per second that are permitted on each node in the cluster. Only configurable for AWS clusters during creation. For GCP clusters, this value is ignored and the cloud provider default is used. Omit this attribute to use the server-side default based on machine type and storage size. The provisioned value may differ from the requested value.",
						PlanModifiers: []planmodifier.Int64{
							int64planmodifier.UseStateForUnknown(),
						},
					},
					"memory_gib": schema.Float64Attribute{
						Computed:    true,
						Description: "Memory per node in GiB.",
						PlanModifiers: []planmodifier.Float64{
							float64planmodifier.UseStateForUnknown(),
						},
					},
					"num_virtual_cpus": schema.Int64Attribute{
						Optional: true,
						Computed: true,
						PlanModifiers: []planmodifier.Int64{
							int64planmodifier.UseStateForUnknown(),
						},
						Description: "Number of virtual CPUs per node in the cluster. Must be at least 4. Mutually exclusive with per-region `regions[].num_virtual_cpus`. One of `num_virtual_cpus` or `regions[].num_virtual_cpus` is required.",
					},
					"cidr_range": schema.StringAttribute{
						Optional:    true,
						Computed:    true,
						Description: "The IPv4 range in CIDR format that will be used by the cluster. This is supported only on GCP, and must have a subnet mask no larger than /19. Defaults to \"172.28.0.0/14\". This cannot be changed after cluster creation.",
						PlanModifiers: []planmodifier.String{
							stringplanmodifier.UseStateForUnknown(),
						},
					},
					"warm_sql_pods": schema.Int64Attribute{
						Optional: true,
						Computed: true,
						Validators: []validator.Int64{
							int64validator.Any(int64validator.OneOf(0), int64validator.Between(3, 500)),
						},
						// A null state (value hidden) plans as known after apply.
						// Copying the null would fail the apply if the flag turns
						// on between plan and apply.
						PlanModifiers: []planmodifier.Int64{
							int64planmodifier.UseStateForUnknown(),
						},
						Description: "Limited Access: Number of warm SQL pods each region of the host cluster keeps, so a waking virtual cluster doesn't wait for a new pod. Each reserves about 1 GB of memory on the host's nodes; the host's capacity isn't checked. Omit to keep the current value, `0` for the default, otherwise `3` to `500`. Applied in the background. Cockroach Labs can override the count. Requires a feature flag on the organization; while it's off, the value is hidden and changes made outside Terraform aren't detected.",
					},
				},
			},
			"regions": schema.ListNestedAttribute{
				Required: true,
				PlanModifiers: []planmodifier.List{
					listplanmodifier.UseStateForUnknown(),
				},
				NestedObject: regionSchema,
			},
			"state": schema.StringAttribute{
				Computed:    true,
				Description: "Describes whether the cluster is being created, updated, deleted, etc.",
			},
			"creator_id": schema.StringAttribute{
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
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
				Optional:            true,
				MarkdownDescription: "The ID of the cluster's parent folder. 'root' is used for a cluster at the root level.",
				Validators: []validator.String{
					validators.FolderParentID(),
				},
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"delete_protection": schema.BoolAttribute{
				Computed:    true,
				Optional:    true,
				Description: "Set to true to enable delete protection on the cluster. If unset, the server chooses the value on cluster creation, and preserves the value on cluster update.",
				PlanModifiers: []planmodifier.Bool{
					boolplanmodifier.UseStateForUnknown(),
				},
			},
			"backup_config": schema.SingleNestedAttribute{
				Computed:            true,
				Optional:            true,
				MarkdownDescription: "The backup settings for a cluster.\n Each cluster has backup settings that determine if backups are enabled, how frequently they are taken, and how long they are retained for. Use this attribute to manage those settings.",
				PlanModifiers: []planmodifier.Object{
					objectplanmodifier.UseStateForUnknown(),
				},
				Attributes: map[string]schema.Attribute{
					"enabled": schema.BoolAttribute{
						Optional: true,
						Computed: true,
						PlanModifiers: []planmodifier.Bool{
							boolplanmodifier.UseStateForUnknown(),
						},
						Description: "Indicates whether backups are enabled. If set to false, no backups will be created.",
					},
					"retention_days": schema.Int64Attribute{
						Optional: true,
						Computed: true,
						PlanModifiers: []planmodifier.Int64{
							int64planmodifier.UseStateForUnknown(),
						},
						MarkdownDescription: "The number of days to retain backups for.  Valid values are [2, 7, 30, 90, 365]. Can only be set once, further changes require opening a support ticket. See [Updating backup retention](../guides/updating-backup-retention) for more information.",
					},
					"frequency_minutes": schema.Int64Attribute{
						Optional: true,
						Computed: true,
						PlanModifiers: []planmodifier.Int64{
							int64planmodifier.UseStateForUnknown(),
						},
						Description: "The frequency of backups in minutes.  Valid values are [5, 10, 15, 30, 60, 240, 1440]",
					},
				},
			},
			"security_settings": schema.SingleNestedAttribute{
				Computed: true,
				Optional: true,
				MarkdownDescription: "The security settings of the cluster. Only supported on Advanced and Mission Critical " +
					"(dedicated) clusters; null for Standard, Basic and host clusters. Removing this block leaves " +
					"the cluster's current settings unchanged.",
				PlanModifiers: []planmodifier.Object{
					objectplanmodifier.UseStateForUnknown(),
				},
				Attributes: map[string]schema.Attribute{
					// Optional+Computed rather than Required: Terraform proposes a
					// null Required nested value once the block is removed, which
					// would defeat UseStateForUnknown on the block.
					"tls_policy": schema.StringAttribute{
						Optional: true,
						Computed: true,
						PlanModifiers: []planmodifier.String{
							stringplanmodifier.UseStateForUnknown(),
						},
						Validators: []validator.String{
							stringvalidator.OneOf(AllowedTLSPolicyTypeEnumValueStrings...),
						},
						MarkdownDescription: "The TLS policy for SQL, RPC and HTTP connections to the cluster. " +
							"Changing it performs a rolling restart of every node. `TLS_1_3_ONLY` requires a " +
							"CockroachDB version that supports it and refuses connections that don't use TLS 1.3. " +
							"Setting `TLS_1_3_ONLY` is refused at plan time in the same apply as a " +
							"`cockroach_version` change or while a major version upgrade awaits finalization: " +
							"finalize the upgrade first, for example with `cockroach_finalize_version_upgrade`, " +
							"then set the policy in a later apply. To move a `TLS_1_3_ONLY` cluster to a version that doesn't " +
							"support it, set `DEFAULT` in the same apply; it is applied before the version change. " +
							"Allowed values are:" + formatEnumMarkdownList(client.AllowedTLSPolicyTypeEnumValues),
					},
				},
			},
			"labels": schema.MapAttribute{
				Computed:    true,
				Optional:    true,
				ElementType: types.StringType,
				Description: "Map of key-value pairs used to organize and categorize resources. If unset, labels will not be managed by Terraform. If set, labels defined in Terraform will overwrite any labels configured outside this platform.",
				Validators:  labelsValidator,
			},
		},
		Blocks: map[string]schema.Block{
			// Editing only timeouts runs Update (framework default; no fast path).
			// Timeout semantics: see resolveTimeout.
			"timeouts": timeoutsBlockWithMinimums(ctx, clusterCreateTimeout, clusterUpdateTimeout),
		},
	}
}

func (r *clusterResource) Metadata(
	_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse,
) {
	resp.TypeName = req.ProviderTypeName + "_cluster"
}

func (r *clusterResource) Configure(
	_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse,
) {
	if req.ProviderData == nil {
		return
	}
	var ok bool
	if r.provider, ok = req.ProviderData.(*provider); !ok {
		resp.Diagnostics.AddError("Internal provider error",
			fmt.Sprintf("Error in Configure: expected %T but got %T", provider{}, req.ProviderData))
	}
}

func (r *clusterResource) ConfigValidators(_ context.Context) []resource.ConfigValidator {
	return []resource.ConfigValidator{
		resourcevalidator.Conflicting(
			path.MatchRoot("dedicated"),
			path.MatchRoot("serverless"),
		),
		resourcevalidator.Conflicting(
			path.MatchRoot("host"),
			path.MatchRoot("dedicated"),
		),
		resourcevalidator.Conflicting(
			path.MatchRoot("host"),
			path.MatchRoot("serverless"),
		),
		// A cluster reports either a plan (legacy) or an edition (Continuum),
		// never both.
		resourcevalidator.Conflicting(
			path.MatchRoot("plan"),
			path.MatchRoot("edition"),
		),
		// Host clusters exist only in Continuum organizations, which do not use
		// the legacy plan.
		resourcevalidator.Conflicting(
			path.MatchRoot("host"),
			path.MatchRoot("plan"),
		),
		// Security settings are only supported on dedicated clusters.
		resourcevalidator.Conflicting(
			path.MatchRoot("serverless"),
			path.MatchRoot("security_settings"),
		),
		resourcevalidator.Conflicting(
			path.MatchRoot("host"),
			path.MatchRoot("security_settings"),
		),
		// BYOC is not supported on serverless clusters.
		resourcevalidator.Conflicting(
			path.MatchRoot("serverless"),
			path.MatchRoot("customer_cloud_account"),
		),
		// BYOC is not supported on host clusters.
		resourcevalidator.Conflicting(
			path.MatchRoot("host"),
			path.MatchRoot("customer_cloud_account"),
		),
		// Only one BYOC provider block may be configured at a time.
		resourcevalidator.Conflicting(
			path.MatchRoot("customer_cloud_account").AtName("aws"),
			path.MatchRoot("customer_cloud_account").AtName("gcp"),
		),
		resourcevalidator.Conflicting(
			path.MatchRoot("customer_cloud_account").AtName("aws"),
			path.MatchRoot("customer_cloud_account").AtName("azure"),
		),
		resourcevalidator.Conflicting(
			path.MatchRoot("customer_cloud_account").AtName("gcp"),
			path.MatchRoot("customer_cloud_account").AtName("azure"),
		),
		resourcevalidator.Conflicting(
			path.MatchRoot("dedicated").AtName("num_virtual_cpus"),
			path.MatchRoot("dedicated").AtName("machine_type"),
		),
		resourcevalidator.Conflicting(
			path.MatchRoot("serverless").AtName("spend_limit"),
			path.MatchRoot("serverless").AtName("usage_limits"),
		),
		resourcevalidator.Conflicting(
			path.MatchRoot("serverless").AtName("usage_limits").AtName("request_unit_limit"),
			path.MatchRoot("serverless").AtName("usage_limits").AtName("provisioned_virtual_cpus"),
		),
		resourcevalidator.Conflicting(
			path.MatchRoot("serverless").AtName("usage_limits").AtName("storage_mib_limit"),
			path.MatchRoot("serverless").AtName("usage_limits").AtName("provisioned_virtual_cpus"),
		),
	}
}

func (r *clusterResource) ValidateConfig(
	ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse,
) {
	// ValidateConfig seems to be called multiple times, once before any values
	// are known.  When all values are unknown we can't convert to our cluster
	// model because we use some custom fields such as Regions.  Wait until
	// things are defined before converting the config to our model.
	var regions types.List
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("regions"), &regions)...)
	if regions.IsUnknown() {
		return
	}

	var cluster CockroachCluster
	resp.Diagnostics.Append(req.Config.Get(ctx, &cluster)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Standard is serverless and Mission Critical is dedicated or host. The
	// server is authoritative; this only moves the rejection from apply to plan.
	if IsKnown(cluster.Edition) {
		switch client.EditionType(cluster.Edition.ValueString()) {
		case client.EDITIONTYPE_MISSION_CRITICAL:
			if cluster.DedicatedConfig == nil && cluster.HostConfig == nil {
				resp.Diagnostics.AddAttributeError(path.Root("edition"), "Invalid Attribute Combination",
					"Mission Critical edition clusters run on dedicated hardware and require a dedicated or host block.")
			}
		case client.EDITIONTYPE_STANDARD:
			if cluster.DedicatedConfig != nil {
				resp.Diagnostics.AddAttributeError(path.Root("edition"), "Invalid Attribute Combination",
					"Standard edition clusters run on shared infrastructure and require a serverless block, not dedicated.")
			}
			if cluster.HostConfig != nil {
				resp.Diagnostics.AddAttributeError(path.Root("edition"), "Invalid Attribute Combination",
					"Host clusters require the MISSION_CRITICAL edition.")
			}
		}
	} else if cluster.HostConfig != nil && cluster.Edition.IsNull() {
		resp.Diagnostics.AddAttributeError(path.Root("host"), "Missing Attribute",
			"Host clusters require edition to be set to MISSION_CRITICAL.")
	}

	plan, err := derivePlanType(&cluster)
	if err != nil {
		resp.Diagnostics.AddError("Invalid Configuration", err.Error())
		return
	}
	if plan != client.PLANTYPE_ADVANCED {
		for i, region := range cluster.Regions {
			if IsKnown(region.NodeCount) {
				resp.Diagnostics.AddAttributeError(path.Root("regions").AtListIndex(i), "Invalid Attribute", "node_count is supported for ADVANCED clusters only.")
			}
			if IsKnown(region.NumVirtualCpus) || IsKnown(region.MachineType) {
				resp.Diagnostics.AddAttributeError(path.Root("regions").AtListIndex(i), "Invalid Attribute", "Per-region num_virtual_cpus and machine_type are supported for ADVANCED clusters only.")
			}
		}
		return
	}

	// The cluster-wide dedicated/host num_virtual_cpus/machine_type and
	// the per-region regions[].num_virtual_cpus/machine_type are
	// mutually exclusive.
	hardware := cluster.hardwareConfig()
	clusterHasMachineType := hardware != nil &&
		(!hardware.NumVirtualCpus.IsNull() || !hardware.MachineType.IsNull())

	anyRegionHasMachineType := false
	allRegionsHaveMachineType := true
	for i, region := range cluster.Regions {
		if cluster.HostConfig != nil && !region.MachineType.IsNull() {
			resp.Diagnostics.AddAttributeError(path.Root("regions").AtListIndex(i).AtName("machine_type"),
				"Invalid Attribute", "Host clusters are sized with num_virtual_cpus. machine_type is not supported.")
		}
		if !region.NumVirtualCpus.IsNull() && !region.MachineType.IsNull() {
			resp.Diagnostics.AddAttributeError(path.Root("regions").AtListIndex(i), "Invalid Attribute Combination",
				"num_virtual_cpus and machine_type are mutually exclusive within a region.")
		}

		curHasMachineType := hasRegionMachineType(region)
		anyRegionHasMachineType = anyRegionHasMachineType || curHasMachineType
		allRegionsHaveMachineType = allRegionsHaveMachineType && curHasMachineType
	}

	if anyRegionHasMachineType && clusterHasMachineType {
		clusterWide, perRegion := "dedicated.num_virtual_cpus/machine_type", "regions[].num_virtual_cpus/machine_type"
		if cluster.HostConfig != nil {
			clusterWide, perRegion = "host.num_virtual_cpus", "regions[].num_virtual_cpus"
		}
		resp.Diagnostics.AddError("Invalid Attribute Combination",
			fmt.Sprintf("Specify machine types either cluster-wide via %s or per-region via %s, not both.", clusterWide, perRegion))
	}
	if anyRegionHasMachineType && !allRegionsHaveMachineType {
		resp.Diagnostics.AddError("Invalid Attribute Combination",
			"When any region specifies num_virtual_cpus or machine_type, every region must specify one.")
	}
	// A host cluster with no sizing anywhere is rejected by the server, so it is
	// caught here instead. An empty region list means the regions are unknown,
	// which leaves nothing to check.
	if cluster.HostConfig != nil && len(cluster.Regions) > 0 &&
		!clusterHasMachineType && !anyRegionHasMachineType {
		resp.Diagnostics.AddError("Missing Attribute Configuration",
			"Set num_virtual_cpus either cluster-wide via host.num_virtual_cpus or per-region via regions[].num_virtual_cpus.")
	}
}

// The target plan type comes from config rather than the plan, since the plan
// can carry a value that UseStateForUnknown pinned to the prior state.
func planTypeChanging(config, state *CockroachCluster) bool {
	if config == nil || state == nil {
		return false
	}
	if IsKnown(config.Plan) && IsKnown(state.Plan) {
		return !config.Plan.Equal(state.Plan)
	}
	// Without an explicit plan the serverless plan type follows the usage
	// limits: provisioned vCPUs mean STANDARD, their absence BASIC.
	if config.ServerlessConfig == nil || state.ServerlessConfig == nil {
		return false
	}
	return isProvisioned(config.ServerlessConfig) != isProvisioned(state.ServerlessConfig)
}

func isProvisioned(config *ServerlessClusterConfig) bool {
	return config.UsageLimits != nil && IsKnown(config.UsageLimits.ProvisionedVirtualCpus)
}

func derivePlanType(cluster *CockroachCluster) (client.PlanType, error) {
	var planType client.PlanType
	if IsKnown(cluster.Plan) {
		planType = client.PlanType(cluster.Plan.ValueString())
	} else if cluster.DedicatedConfig != nil || cluster.HostConfig != nil {
		planType = client.PLANTYPE_ADVANCED
	} else if cluster.ServerlessConfig != nil {
		if cluster.ServerlessConfig.UsageLimits != nil && IsKnown(cluster.ServerlessConfig.UsageLimits.ProvisionedVirtualCpus) {
			planType = client.PLANTYPE_STANDARD
		} else {
			planType = client.PLANTYPE_BASIC
		}
	} else {
		return "", fmt.Errorf("could not derive plan type, plan must contain either a ServerlessConfig or a DedicatedConfig")
	}
	if !planType.IsValid() {
		return "", fmt.Errorf("invalid plan type %q", cluster.Plan.ValueString())
	}
	return planType, nil
}

func (r *clusterResource) Create(
	ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse,
) {
	if r.provider == nil || !r.provider.configured {
		addConfigureProviderErr(&resp.Diagnostics)
		return
	}

	var plan CockroachCluster
	diags := req.Plan.Get(ctx, &plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	var config CockroachCluster
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Covers the readiness polling below too, so the created cluster is read
	// back on the same axis it was created on.
	ctx = continuumCompatIf(ctx, r.provider.sendCompatForWrite(&plan))

	// Create has a single wait phase, so the configured flag isn't needed here.
	createTimeout, _, diagsTimeout := resolveTimeout(ctx, plan.Timeouts, timeoutCreate, clusterCreateTimeout)
	resp.Diagnostics.Append(diagsTimeout...)
	if resp.Diagnostics.HasError() {
		return
	}

	clusterSpec := client.NewCreateClusterSpecification()

	if IsKnown(plan.Plan) {
		clusterSpec.SetPlan(client.PlanType(plan.Plan.ValueString()))
	}

	if IsKnown(plan.Edition) {
		clusterSpec.SetEdition(client.EditionType(plan.Edition.ValueString()))
	}

	if plan.ServerlessConfig != nil {
		var regions []string
		var primaryRegion string
		for _, region := range plan.Regions {
			if region.Primary.ValueBool() {
				if primaryRegion != "" {
					resp.Diagnostics.AddError("Too many primary regions",
						"Only one region may be marked primary when creating a multi-region serverless cluster.")
					return
				}
				primaryRegion = region.Name.ValueString()
			}
			regions = append(regions, region.Name.ValueString())
		}
		if len(regions) > 1 && primaryRegion == "" {
			resp.Diagnostics.AddError("Primary region missing",
				"One region must be marked primary when creating a multi-region serverless cluster.")
		}
		serverless := client.NewServerlessClusterCreateSpecification(regions)
		if primaryRegion != "" {
			serverless.PrimaryRegion = &primaryRegion
		}

		usageLimits := r.getUsageLimits(plan.ServerlessConfig)
		if usageLimits != nil {
			serverless.UsageLimits = client.NewUsageLimits()
			serverless.UsageLimits.RequestUnitLimit = usageLimits.RequestUnitLimit.ValueInt64Pointer()
			serverless.UsageLimits.StorageMibLimit = usageLimits.StorageMibLimit.ValueInt64Pointer()
			serverless.UsageLimits.ProvisionedVirtualCpus = usageLimits.ProvisionedVirtualCpus.ValueInt64Pointer()
		}

		upgradeTypeString := plan.ServerlessConfig.UpgradeType.ValueString()
		if upgradeTypeString != "" {
			upgradeType, err := client.NewUpgradeTypeTypeFromValue(upgradeTypeString)
			if err != nil {
				resp.Diagnostics.AddError("Invalid Upgrade Type", err.Error())
			} else {
				serverless.SetUpgradeType(*upgradeType)
			}
		}

		if plan.ServerlessConfig.WithEmptyIpAllowlist.ValueBool() {
			serverless.SetWithEmptyIpAllowlist(true)
		}

		if IsKnown(plan.CockroachVersion) {
			planType, err := derivePlanType(&plan)
			if err != nil {
				resp.Diagnostics.AddError("Invalid Configuration", err.Error())
				return
			}

			if planType == client.PLANTYPE_BASIC {
				resp.Diagnostics.AddError("Invalid Attribute Combination", "cockroach_version is not supported for BASIC clusters.")
			} else {
				resp.Diagnostics.AddError("Unsupported Attribute", "cockroach_version is not supported during cluster creation for STANDARD clusters. STANDARD clusters are automatically created using the latest available version.")
			}
		}

		clusterSpec.SetServerless(*serverless)
	} else if plan.DedicatedConfig != nil {
		dedicated := client.DedicatedClusterCreateSpecification{}
		if IsKnown(plan.CockroachVersion) {
			version := plan.CockroachVersion.ValueString()
			dedicated.CockroachVersion = &version
		}
		if plan.Regions != nil {
			regionNodes := make(map[string]int32, len(plan.Regions))
			for _, region := range plan.Regions {
				regionNodes[region.Name.ValueString()] = int32(region.NodeCount.ValueInt64())
				if IsKnown(region.Primary) {
					resp.Diagnostics.AddError("Invalid Attribute Combination",
						"Dedicated clusters do not support the primary attribute on regions.")
				}
			}
			dedicated.RegionNodes = regionNodes
		}
		hardware := client.DedicatedHardwareCreateSpecification{}
		if regionSpecs, ok := buildRegionMachineSpecs(config.Regions); ok {
			dedicated.RegionMachineSpecs = &regionSpecs
		} else {
			machineSpec := buildClusterWideMachineSpec(config.DedicatedConfig, plan.DedicatedConfig)
			hardware.MachineSpec = &machineSpec
		}

		cfg := plan.DedicatedConfig
		if IsKnown(cfg.StorageGib) {
			hardware.StorageGib = int32(cfg.StorageGib.ValueInt64())
		}
		if IsKnown(cfg.DiskIops) {
			diskiops := int32(cfg.DiskIops.ValueInt64())
			hardware.DiskIops = &diskiops
		}
		dedicated.Hardware = hardware
		if cfg.PrivateNetworkVisibility.ValueBool() {
			visibilityPrivate := client.NETWORKVISIBILITYTYPE_PRIVATE
			dedicated.NetworkVisibility = &visibilityPrivate
		}
		if cfg.CidrRange.ValueString() != "" {
			dedicated.CidrRange = ptr(cfg.CidrRange.ValueString())
		}
		dedicated.SupportsClusterVirtualization = ptr(cfg.SupportsClusterVirtualization.ValueBool())
		clusterSpec.SetDedicated(dedicated)
	} else if plan.HostConfig != nil {
		host := client.HostClusterCreateSpecification{}
		if IsKnown(plan.CockroachVersion) {
			version := plan.CockroachVersion.ValueString()
			host.CockroachVersion = &version
		}
		if plan.Regions != nil {
			regionNodes := make(map[string]int32, len(plan.Regions))
			for _, region := range plan.Regions {
				regionNodes[region.Name.ValueString()] = int32(region.NodeCount.ValueInt64())
				if IsKnown(region.Primary) {
					resp.Diagnostics.AddError("Invalid Attribute Combination",
						"Host clusters do not support the primary attribute on regions.")
				}
			}
			host.RegionNodes = regionNodes
		}
		hardware := client.DedicatedHardwareCreateSpecification{}
		if regionSpecs, ok := buildRegionMachineSpecs(config.Regions); ok {
			host.RegionMachineSpecs = &regionSpecs
		} else {
			machineSpec := buildClusterWideMachineSpec(config.HostConfig.hardware(), plan.HostConfig.hardware())
			hardware.MachineSpec = &machineSpec
		}

		cfg := plan.HostConfig
		if IsKnown(cfg.StorageGib) {
			hardware.StorageGib = int32(cfg.StorageGib.ValueInt64())
		}
		if IsKnown(cfg.DiskIops) {
			diskiops := int32(cfg.DiskIops.ValueInt64())
			hardware.DiskIops = &diskiops
		}
		host.Hardware = hardware
		// 0 and omitted both mean the default.
		if IsKnown(cfg.WarmSqlPods) && cfg.WarmSqlPods.ValueInt64() > 0 {
			host.WarmSqlPods = ptr(int32(cfg.WarmSqlPods.ValueInt64()))
		}
		// Network visibility is left to the server, which makes every host
		// cluster private.
		if cfg.CidrRange.ValueString() != "" {
			host.CidrRange = ptr(cfg.CidrRange.ValueString())
		}
		clusterSpec.SetHost(host)
	}

	// Customer Cloud Account for BYOC.
	if plan.CustomerCloudAccount != nil {
		// Ensure only one provider is set.
		providersSet := 0

		cca := client.NewCustomerCloudAccount()
		if plan.CustomerCloudAccount.Aws != nil && IsKnown(plan.CustomerCloudAccount.Aws.Arn) {
			providersSet++
			aws := client.NewAwsCustomerCloudAccount(plan.CustomerCloudAccount.Aws.Arn.ValueString())
			cca.SetAws(*aws)
		}
		if plan.CustomerCloudAccount.Gcp != nil && IsKnown(plan.CustomerCloudAccount.Gcp.ServiceAccountEmail) {
			providersSet++
			gcp := client.NewGcpCustomerCloudAccount(plan.CustomerCloudAccount.Gcp.ServiceAccountEmail.ValueString())
			cca.SetGcp(*gcp)
		}
		if plan.CustomerCloudAccount.Azure != nil &&
			IsKnown(plan.CustomerCloudAccount.Azure.SubscriptionId) &&
			IsKnown(plan.CustomerCloudAccount.Azure.TenantId) {
			providersSet++
			azure := client.NewAzureCustomerCloudAccount(
				plan.CustomerCloudAccount.Azure.SubscriptionId.ValueString(),
				plan.CustomerCloudAccount.Azure.TenantId.ValueString(),
			)
			cca.SetAzure(*azure)
		}

		if providersSet == 0 {
			resp.Diagnostics.AddAttributeError(
				path.Root("customer_cloud_account"),
				"Invalid Configuration",
				"customer_cloud_account must specify details for exactly one cloud provider, found none.",
			)
			return
		}

		if providersSet > 1 {
			resp.Diagnostics.AddAttributeError(
				path.Root("customer_cloud_account"),
				"Invalid Configuration",
				"customer_cloud_account must specify details for exactly one cloud provider, found multiple.",
			)
			return
		}

		clusterSpec.SetCustomerCloudAccount(*cca)
	}

	if resp.Diagnostics.HasError() {
		return
	}

	if IsKnown(plan.ParentId) {
		parentID := plan.ParentId.ValueString()
		clusterSpec.SetParentId(parentID)
	}

	if IsKnown(plan.Labels) {
		labels, err := utils.ToStringMap(plan.Labels)
		if err != nil {
			resp.Diagnostics.AddError(
				"Error processing cluster labels",
				fmt.Sprintf("Could not convert cluster labels: %v", err),
			)
		}
		clusterSpec.SetLabels(labels)
	}

	deleteProtection := client.DELETEPROTECTIONSTATETYPE_DISABLED
	if plan.DeleteProtection.ValueBool() {
		deleteProtection = client.DELETEPROTECTIONSTATETYPE_ENABLED
	}
	clusterSpec.SetDeleteProtection(deleteProtection)

	tlsPolicy, diags := securitySettingsTLSPolicy(ctx, plan.SecuritySettings)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if IsKnown(tlsPolicy) {
		clusterSpec.SetSecuritySettings(client.ClusterSecuritySettingsUpdate{
			TlsPolicy: ptr(client.TLSPolicyType(tlsPolicy.ValueString())),
		})
	}

	clusterReq := client.NewCreateClusterRequest(plan.Name.ValueString(), client.CloudProviderType(plan.CloudProvider.ValueString()), *clusterSpec)
	traceAPICall("CreateCluster")
	clusterObj, _, err := r.provider.service.CreateCluster(ctx, clusterReq)
	if err != nil {
		// Matched on the message rather than the status code, which is an
		// implementation detail the API may change. If the message changes, this
		// falls through to the generic error, which quotes it verbatim anyway.
		apiMessage := formatAPIErrorMessage(err)
		if IsKnown(plan.Edition) && apiMessage == editionNotEnabledAPIMessage {
			resp.Diagnostics.AddError(
				"Edition not enabled for this organization",
				fmt.Sprintf("Could not create cluster: %v\n\nThe edition attribute is only accepted in Cockroach "+
					"Continuum organizations. Organizations that are not on Continuum set a plan on every cluster "+
					"instead.", apiMessage),
			)
			return
		}
		resp.Diagnostics.AddError(
			"Error creating cluster",
			fmt.Sprintf("Could not create cluster: %v", formatAPIErrorMessage(err)),
		)
		return
	}

	err = retryContext(ctx, createTimeout,
		waitForClusterReadyFunc(ctx, clusterObj.Id, r.provider.service, clusterObj))
	if err != nil {
		resp.Diagnostics.AddError(
			"Cluster creation failed",
			fmt.Sprintf("Cluster is not ready: %s", formatAPIErrorMessage(err)),
		)
		return
	}

	// Persist the cluster in the state before we lookup the backup
	// configuration so it will be there no matter what in case of failure.
	// A failed backup configuration call still fails the create, which taints
	// the cluster.
	var newState CockroachCluster
	diags = loadClusterToTerraformState(ctx, clusterObj, nil, nil, &newState, &plan)
	resp.Diagnostics.Append(diags...)
	continuumKeepPlannedEdition(&newState, &plan)
	// Timeouts is a config-only attribute the API doesn't echo back; carry the
	// plan value through so it round-trips into state.
	newState.Timeouts = plan.Timeouts
	diags = resp.State.Set(ctx, newState)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Fetch the backup configuration either by sending an update or a get
	// depending on what is in the plan.
	var remoteBackupConfig *client.BackupConfiguration
	if IsKnown(plan.BackupConfig) {
		var planBackupConfig ClusterBackupConfig
		diags := plan.BackupConfig.As(ctx, &planBackupConfig, basetypes.ObjectAsOptions{})
		if diags.HasError() {
			resp.Diagnostics.Append(diags...)
		}

		backupUpdateRequest := client.UpdateBackupConfigurationSpec{}

		if IsKnown(planBackupConfig.Enabled) {
			backupUpdateRequest.Enabled = ptr(planBackupConfig.Enabled.ValueBool())
		}

		if IsKnown(planBackupConfig.RetentionDays) {
			backupUpdateRequest.RetentionDays = ptr(int32(planBackupConfig.RetentionDays.ValueInt64()))
		}

		if IsKnown(planBackupConfig.FrequencyMinutes) {
			backupUpdateRequest.FrequencyMinutes = ptr(int32(planBackupConfig.FrequencyMinutes.ValueInt64()))
		}

		if backupUpdateRequest != (client.UpdateBackupConfigurationSpec{}) {
			traceAPICall("UpdateBackupConfiguration")
			remoteBackupConfig, _, err = r.provider.service.UpdateBackupConfiguration(ctx, clusterObj.Id, &backupUpdateRequest)
			if err != nil {
				resp.Diagnostics.AddError(
					"Error updating backup configuration",
					fmt.Sprintf("Could not update backup configuration: %s", formatAPIErrorMessage(err)),
				)
				// Don't return early here so we can still persist the cluster in the state.
			}
		}
	}
	// If the above call didn't result in an update, fetch the existing backup
	// configuration so we can populate the state.
	if remoteBackupConfig == nil {
		traceAPICall("GetBackupConfiguration")
		remoteBackupConfig, _, err = r.provider.service.GetBackupConfiguration(ctx, clusterObj.Id)
		if err != nil {
			resp.Diagnostics.AddError(
				"Error getting backup configuration",
				fmt.Sprintf("Could not get backup configuration: %s", formatAPIErrorMessage(err)),
			)
			// Don't return early here so we can still persist the cluster in the state.
		}
	}

	securitySettings, diags := getClusterSecuritySettings(ctx, r.provider.service, clusterObj)
	settingsReadFailed := diags.HasError()
	if settingsReadFailed {
		// An error would make Terraform taint the new cluster and replace it on
		// the next apply, so warn instead. The create request carried any
		// planned policy, and the next refresh reads the real one.
		resp.Diagnostics.AddWarning("Could not read security settings",
			diags.Errors()[0].Detail()+" The cluster was created; the next refresh reads its security settings.")
		securitySettings = nil
		if planTLSPolicy, _ := securitySettingsTLSPolicy(ctx, plan.SecuritySettings); IsKnown(planTLSPolicy) {
			securitySettings = &client.ClusterSecuritySettings{TlsPolicy: client.TLSPolicyType(planTLSPolicy.ValueString())}
		}
	}

	diags = loadClusterToTerraformState(ctx, clusterObj, remoteBackupConfig, securitySettings, &newState, &plan)
	resp.Diagnostics.Append(diags...)
	// A configured block with no policy (security_settings = {}) plans a known
	// object, so after a failed read it records the object with a null policy.
	if settingsReadFailed && securitySettings == nil && IsKnown(plan.SecuritySettings) {
		newState.SecuritySettings = types.ObjectValueMust(securitySettingsElementTypes,
			map[string]attr.Value{"tls_policy": types.StringNull()})
	}
	continuumKeepPlannedEdition(&newState, &plan)
	newState.Timeouts = plan.Timeouts
	diags = resp.State.Set(ctx, newState)
	resp.Diagnostics.Append(diags...)
}

func (r *clusterResource) Read(
	ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse,
) {
	if r.provider == nil || !r.provider.configured {
		addConfigureProviderErr(&resp.Diagnostics)
		return
	}

	var state CockroachCluster
	diags := req.State.Get(ctx, &state)
	resp.Diagnostics.Append(diags...)

	if resp.Diagnostics.HasError() {
		return
	}

	if !IsKnown(state.ID) {
		return
	}
	clusterID := state.ID.ValueString()
	// In case this was an import, validate the ID format.
	if !uuidRegex.MatchString(clusterID) {
		resp.Diagnostics.AddError(
			"Unexpected cluster ID format",
			fmt.Sprintf("'%s' is not a valid cluster ID format. Expected UUID.", clusterID),
		)
		return
	}

	traceAPICall("GetCluster")
	clusterObj, httpResp, err := r.provider.service.GetCluster(
		continuumCompatIf(ctx, r.provider.sendCompatForRead(&state)), clusterID)
	if err != nil {
		if httpResp != nil && httpResp.StatusCode == http.StatusNotFound {
			resp.Diagnostics.AddWarning(
				"Cluster not found",
				fmt.Sprintf("Cluster with ID %s is not found. Removing from state.", clusterID))
			resp.State.RemoveResource(ctx)
		} else {
			resp.Diagnostics.AddError(
				"Error getting cluster info",
				fmt.Sprintf("Unexpected error retrieving cluster info: %s", formatAPIErrorMessage(err)))
		}
		return
	}

	if clusterObj.State == client.CLUSTERSTATETYPE_DELETED {
		resp.Diagnostics.AddWarning(
			"Cluster has been deleted",
			fmt.Sprintf("Cluster with ID %s has been externally deleted. Removing from state.", clusterID))
		resp.State.RemoveResource(ctx)
		return
	}

	traceAPICall("GetBackupConfiguration")
	remoteBackupConfig, _, err := r.provider.service.GetBackupConfiguration(ctx, clusterObj.Id)
	if err != nil {
		resp.Diagnostics.AddError(
			"Error getting backup configuration",
			fmt.Sprintf("Could not get backup configuration: %s", formatAPIErrorMessage(err)),
		)
		return
	}

	securitySettings, diags := getClusterSecuritySettings(ctx, r.provider.service, clusterObj)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	// We actually want to use the current state as the plan here, since we're
	// trying to see if it changed.
	var newState CockroachCluster
	diags = loadClusterToTerraformState(ctx, clusterObj, remoteBackupConfig, securitySettings, &newState, &state)
	resp.Diagnostics.Append(diags...)
	if continuumCompatApplied(httpResp) {
		continuumSynthesizeEdition(&newState)
	}
	newState.Timeouts = state.Timeouts
	diags = resp.State.Set(ctx, newState)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
}

func missionCriticalWantsPublicNodes(config, state *CockroachCluster) bool {
	if config == nil || config.DedicatedConfig == nil ||
		!IsKnown(config.Edition) ||
		client.EditionType(config.Edition.ValueString()) != client.EDITIONTYPE_MISSION_CRITICAL ||
		!IsKnown(config.DedicatedConfig.PrivateNetworkVisibility) ||
		config.DedicatedConfig.PrivateNetworkVisibility.ValueBool() {
		return false
	}
	return !stateProvesPublicNodes(state)
}

// A compat read reports network visibility from the security add-on rather than
// from the edition, and state holds a plan alongside an edition exactly when the
// read went through compat. Only an edition-axis read is evidence that a Mission
// Critical cluster runs on public nodes.
func stateProvesPublicNodes(state *CockroachCluster) bool {
	if state == nil || !state.Plan.IsNull() ||
		!IsKnown(state.Edition) ||
		client.EditionType(state.Edition.ValueString()) != client.EDITIONTYPE_MISSION_CRITICAL {
		return false
	}
	hardware := state.hardwareConfig()
	return hardware != nil &&
		IsKnown(hardware.PrivateNetworkVisibility) &&
		!hardware.PrivateNetworkVisibility.ValueBool()
}

// ModifyPlan is used to make sure the user isn't trying to modify an
// immutable attribute. We can't use `RequiresReplace` because that
// would destroy the cluster and all of its data.
func (r *clusterResource) ModifyPlan(
	ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse,
) {
	var config *CockroachCluster
	diags := req.Config.Get(ctx, &config)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Reported above the state check below so a cluster that doesn't exist yet
	// is covered too. Every resource still on plan surfaces in one run, which
	// is what makes continuum_compat = false a rehearsal for the migration.
	if r.provider != nil && r.provider.continuumCompatOff && config != nil && !config.Plan.IsNull() {
		resp.Diagnostics.AddAttributeError(path.Root("plan"),
			"Cluster still uses the legacy plan attribute",
			"continuum_compat is false, so compatibility mode is off. "+
				continuumPlanReplacementAdvice(config.Plan))
		if dedicated := config.DedicatedConfig; dedicated != nil &&
			client.PlanType(config.Plan.ValueString()) == client.PLANTYPE_ADVANCED &&
			IsKnown(dedicated.PrivateNetworkVisibility) &&
			!dedicated.PrivateNetworkVisibility.ValueBool() {
			resp.Diagnostics.AddAttributeError(path.Root("dedicated").AtName("private_network_visibility"),
				"Cluster sets private_network_visibility = false",
				"Mission Critical clusters use private IP addresses, so this cluster reports "+
					"private visibility once its organization is on Continuum. Remove "+
					"private_network_visibility.")
		}
	}

	var state *CockroachCluster
	diags = req.State.Get(ctx, &state)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Mission Critical clusters run with private IP addresses. The provider
	// sends network visibility only when it is private, so requesting public
	// would apply, read back as private, and fail as an inconsistent result.
	// Checked here rather than in ValidateConfig because only prior state can
	// show a cluster that really does run on public nodes, and ValidateConfig
	// has no state.
	if missionCriticalWantsPublicNodes(config, state) {
		resp.Diagnostics.AddAttributeError(path.Root("dedicated").AtName("private_network_visibility"),
			"Invalid Attribute Value",
			"Mission Critical clusters use private IP addresses. Omit private_network_visibility or set it to true.")
	}

	// Only dedicated clusters have security settings, so don't plan an unknown
	// value for the others that always reads back null. Above the state check
	// so a cluster being created is covered too.
	var planned *CockroachCluster
	resp.Diagnostics.Append(req.Plan.Get(ctx, &planned)...)
	if planned != nil && planned.DedicatedConfig == nil && planned.SecuritySettings.IsUnknown() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("security_settings"),
			types.ObjectNull(securitySettingsElementTypes))...)
	}

	if state == nil {
		return
	}

	// State holds both axes only for a cluster whose edition a compat read
	// translated away, so this warns the configurations with something to fix
	// and no others.
	if r.provider != nil && !r.provider.continuumCompatOff && config != nil &&
		!state.Plan.IsNull() && !state.Edition.IsNull() {
		switch {
		case IsKnown(config.Plan):
			resp.Diagnostics.AddAttributeWarning(path.Root("plan"), continuumCompatPlanSummary,
				continuumResourceCompatDetail(client.PlanType(config.Plan.ValueString())))
		case config.Plan.IsNull() && config.Edition.IsNull():
			resp.Diagnostics.AddWarning(continuumCompatSilentSummary,
				continuumSilentResourceCompatDetail(client.EditionType(state.Edition.ValueString())))
		}
	}

	// The response plan, not the request's, so it keeps the change above.
	var plan *CockroachCluster
	diags = resp.Plan.Get(ctx, &plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	if plan != nil {
		// The server refuses TLS_1_3_ONLY while a major upgrade awaits
		// finalization, so refuse it here rather than after the upgrade has run.
		if tlsPolicyTighteningDuringUpgrade(ctx, plan, state) {
			resp.Diagnostics.AddAttributeError(path.Root("security_settings").AtName("tls_policy"),
				"Cannot set TLS_1_3_ONLY during a major version upgrade",
				"TLS_1_3_ONLY can't be set in the same apply as a cockroach_version change, or while "+
					"a major version upgrade awaits finalization. Apply the version change and finalize "+
					"it, for example with cockroach_finalize_version_upgrade, then set tls_policy in a "+
					"later apply. Finalizing in the same apply doesn't help, even with depends_on, since "+
					"the check uses the upgrade status from before the apply.")
		}
		if plan.Name != state.Name {
			resp.Diagnostics.AddError("Cannot update cluster name",
				"To prevent accidental deletion of data, renaming clusters isn't allowed. "+
					"Please explicitly destroy this cluster before changing its name.")
		}
		if plan.CloudProvider != state.CloudProvider {
			resp.Diagnostics.AddError("Cannot update cluster cloud provider",
				"To prevent accidental deletion of data, changing a cluster's cloud provider "+
					"isn't allowed. Please explicitly destroy this cluster before changing its cloud provider.")
		}
		if IsKnown(plan.Edition) && plan.Edition != state.Edition {
			resp.Diagnostics.AddError("Cannot update cluster edition",
				"Changing the edition of an existing cluster isn't currently supported. Please "+
					"explicitly destroy this cluster before changing its edition.")
		}
		// BYOC details are immutable after creation.
		if !byocEqual(plan.CustomerCloudAccount, state.CustomerCloudAccount) {
			resp.Diagnostics.AddError("Cannot update customer_cloud_account_details",
				"Changing whether a cluster is hosted in a customer cloud account or modifying "+
					"its details is not allowed. Destroy and re-create the cluster to change "+
					"customer cloud account settings.")
		}
		if ((plan.DedicatedConfig == nil) != (state.DedicatedConfig == nil)) ||
			((plan.HostConfig == nil) != (state.HostConfig == nil)) ||
			((plan.ServerlessConfig == nil) != (state.ServerlessConfig == nil)) {
			resp.Diagnostics.AddError("Cannot update cluster plan type",
				"To prevent accidental deletion of data, changing a cluster's plan type "+
					"isn't allowed. Please explicitly destroy this cluster before changing between "+
					"dedicated, host and serverless plans.")
			return
		}
		planHW, stateHW := plan.hardwareConfig(), state.hardwareConfig()
		if planHW != nil && stateHW != nil && planHW.PrivateNetworkVisibility != stateHW.PrivateNetworkVisibility {
			// A compat read reports network visibility from the security add-on,
			// so an Advanced cluster without it reads false until the provider
			// stops making those reads, then flips to true with the edition.
			// Without this the practitioner gets the generic message below and no
			// hint of the cause.
			if plan.DedicatedConfig != nil &&
				client.EditionType(state.Edition.ValueString()) == client.EDITIONTYPE_MISSION_CRITICAL &&
				stateHW.PrivateNetworkVisibility.ValueBool() &&
				!planHW.PrivateNetworkVisibility.ValueBool() {
				resp.Diagnostics.AddAttributeError(
					path.Root("dedicated").AtName("private_network_visibility"),
					"Invalid Attribute Value",
					"This cluster now reports its edition rather than a legacy plan, so its network "+
						"visibility is private. Omit private_network_visibility or set it to true.")
			} else {
				resp.Diagnostics.AddError("Cannot update network visibility",
					"To prevent accidental deletion of data, changing a cluster's network "+
						"visibility isn't allowed. Please explicitly destroy this cluster before changing "+
						"network visibility.")
			}
		}
		if planHW != nil && stateHW != nil && planHW.CidrRange != stateHW.CidrRange {
			resp.Diagnostics.AddError("Cannot update cidr range",
				"To prevent accidental deletion of data, changing a cluster's cidr range "+
					"isn't allowed. Please explicitly destroy this cluster before changing "+
					"cidr range.")
		}
		if dedicated := plan.DedicatedConfig; dedicated != nil && dedicated.SupportsClusterVirtualization != state.DedicatedConfig.SupportsClusterVirtualization {
			resp.Diagnostics.AddError(
				"Cannot update whether a cluster supports cluster virtualization",
				"Changing the supports_cluster_virtualization field of a cluster is not allowed. Please explicitly destroy this cluster before changing this value.")
		}
		if serverless := plan.ServerlessConfig; serverless != nil &&
			state.ServerlessConfig != nil &&
			serverless.WithEmptyIpAllowlist.ValueBool() &&
			!state.ServerlessConfig.WithEmptyIpAllowlist.ValueBool() {
			resp.Diagnostics.AddError(
				"Cannot update with_empty_ip_allowlist",
				"The with_empty_ip_allowlist field can only be set during cluster creation. It cannot be enabled on an existing cluster.")
		}

		// Coordinate the dedicated machine plan so per-field plan modifiers don't
		// leave stale-but-known values that a resize/add/remove would invalidate.
		planChanged := coordinateMachinePlan(config, plan, state)

		// UseStateForUnknown pins plan and account_id to the prior state, but
		// both change with the plan type: BASIC has an empty account_id while
		// STANDARD has the shared serverless project. A stale pin fails the
		// apply as an inconsistent result. An explicit config plan is already
		// correct, so only an unset one is reset.
		if planTypeChanging(config, state) {
			if IsKnown(plan.AccountId) {
				plan.AccountId = types.StringUnknown()
				planChanged = true
			}
			if !IsKnown(config.Plan) && IsKnown(plan.Plan) {
				plan.Plan = types.StringUnknown()
				planChanged = true
			}
		}

		// A configuration that has moved to edition retires the plan
		// UseStateForUnknown would otherwise keep. Without this the write goes
		// out without compat, the API reports only the edition, and the apply
		// fails as an inconsistent result. The reverse is not symmetric: a
		// configuration still on plan keeps the edition a compat read
		// synthesized, which is what holds the two axes in agreement.
		if config != nil && !config.Edition.IsNull() && !plan.Plan.IsNull() {
			plan.Plan = types.StringNull()
			planChanged = true

			// Compatibility mode reports network visibility from the security
			// add-on rather than the cluster, so the two reads can disagree.
			// The write and every read after it stop using compatibility
			// mode, and UseStateForUnknown would pin what the compat read
			// reported, failing the apply as an inconsistent result. Released
			// rather than set to true, so a cluster that stays public reports
			// what it has.
			if dedicated, configDedicated := plan.DedicatedConfig, config.DedicatedConfig; dedicated != nil &&
				configDedicated != nil &&
				configDedicated.PrivateNetworkVisibility.IsNull() &&
				IsKnown(dedicated.PrivateNetworkVisibility) {
				dedicated.PrivateNetworkVisibility = types.BoolUnknown()
				planChanged = true
			}
		}

		if planChanged {
			resp.Diagnostics.Append(resp.Plan.Set(ctx, plan)...)
		}
	}

	if req.Plan.Raw.IsNull() {
		// This is a plan to destroy the cluster. We'll check if this cluster
		// has delete protection enabled and throw an error here if it does.
		// This causes the apply to fail _before_ taking any action, which
		// prevents _other_ resources peripheral to the cluster from being
		// destroyed as well.
		if state.DeleteProtection.ValueBool() {
			resp.Diagnostics.AddError("Cannot destroy cluster with delete protection enabled",
				"To prevent accidental deletion of data, destroying a cluster with delete protection "+
					"enabled isn't allowed. Please disable delete protection before destroying this cluster.")
		}
	}
}

// getUsageLimits tries to derive usage limits from the given Serverless config.
// If it already specifies limits, they are returned. If there is a spend limit,
// it is translated into usage limits. Otherwise, nil is returned.
func (r *clusterResource) getUsageLimits(config *ServerlessClusterConfig) *UsageLimits {
	const (
		// requestUnitsPerUSD is the number of request units that one dollar buys,
		// using May 1st prices for the original Serverless offering.
		requestUnitsPerUSD = 5_000_000
		// storageMiBMonthsPerUSD is the number of MiB that can be stored per month
		// for one dollar, using May 1st prices for the original Serverless offering.
		storageMiBMonthsPerUSD = 2 * 1024
	)

	if config.UsageLimits != nil {
		return config.UsageLimits
	}

	if !config.SpendLimit.IsNull() {
		spendLimit := config.SpendLimit.ValueInt64()
		return &UsageLimits{
			RequestUnitLimit: types.Int64Value(spendLimit * requestUnitsPerUSD * 8 / 10 / 100),
			StorageMibLimit:  types.Int64Value(spendLimit * storageMiBMonthsPerUSD * 2 / 10 / 100),
		}
	}

	return nil
}

func (r *clusterResource) Update(
	ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse,
) {
	// Get plan values
	var plan CockroachCluster
	diags := req.Plan.Get(ctx, &plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Get current state
	var state CockroachCluster
	diags = req.State.Get(ctx, &state)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	updateTimeout, updateTimeoutConfigured, diagsTimeout := resolveTimeout(ctx, plan.Timeouts, timeoutUpdate, clusterUpdateTimeout)
	resp.Diagnostics.Append(diagsTimeout...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Opt-in end-to-end deadline; see resolveTimeout.
	if updateTimeoutConfigured {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, updateTimeout)
		defer cancel()
	}

	// Machine-type mode is decided from config, not plan; see buildRegionMachineSpecs.
	var config CockroachCluster
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Covers the polling below too, so the cluster is read back on the same axis
	// it was updated on.
	ctx = continuumCompatIf(ctx, r.provider.sendCompatForWrite(&plan))

	waitForClusterLock(ctx, state, r.provider.service, updateTimeout, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	planTLSPolicy, diags := securitySettingsTLSPolicy(ctx, plan.SecuritySettings)
	resp.Diagnostics.Append(diags...)
	stateTLSPolicy, diags := securitySettingsTLSPolicy(ctx, state.SecuritySettings)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	// desired is the TLS policy the plan asks for, empty when the plan leaves
	// it unknown. securitySettings is what the cluster reports once set.
	var desired client.TLSPolicyType
	if IsKnown(planTLSPolicy) {
		desired = client.TLSPolicyType(planTLSPolicy.ValueString())
	}
	tlsPolicyChanged := desired != "" && !planTLSPolicy.Equal(stateTLSPolicy)
	// Only TLS_1_3_ONLY restricts what DEFAULT accepts, so any other value is
	// applied as a relaxation.
	tighteningTLS := tlsPolicyChanged && desired == client.TLSPOLICYTYPE_TLS_1_3_ONLY
	var securitySettings *client.ClusterSecuritySettings

	// Relaxing the TLS policy goes first, so it can't block a version change
	// to a CockroachDB version that doesn't support TLS_1_3_ONLY.
	if tlsPolicyChanged && !tighteningTLS {
		// The cluster refreshed while waiting for the restart is dropped:
		// the cluster update below reads it again.
		securitySettings = updateClusterSecuritySettings(ctx, r.provider.service, state.ID.ValueString(),
			desired, updateTimeout, &client.Cluster{}, &resp.Diagnostics)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	// CRDB Upgrades/Downgrades
	if IsKnown(plan.CockroachVersion) && plan.CockroachVersion != state.CockroachVersion {
		planVersion := plan.CockroachVersion.ValueString()

		// Unfortunately the update cluster api endpoint doesn't allow updating
		// the version and anything else in the same call. Since version may
		// rely on upgrade_type and plan, if they are updated at the same time
		// we need to fail out.
		// We could explore doing the version upgrade after the other updates to
		// avoid this 2 step apply requirement.

		if client.PlanType(state.Plan.ValueString()) == client.PLANTYPE_BASIC {
			if client.PlanType(plan.Plan.ValueString()) != client.PLANTYPE_BASIC {
				resp.Diagnostics.AddError("Error updating cluster", "plan and version must not be changed during the same terraform plan.")
			} else {
				resp.Diagnostics.AddError("Error updating cluster", "cockroach_version is not supported for BASIC clusters, please update plan before setting cockroach_version.")
			}
			return
		}

		if state.ServerlessConfig != nil {
			stateUpgradeTypeString := state.ServerlessConfig.UpgradeType.ValueString()
			planUpgradeTypeString := plan.ServerlessConfig.UpgradeType.ValueString()
			if stateUpgradeTypeString != planUpgradeTypeString {
				resp.Diagnostics.AddError("Error updating cluster", "upgrade_type and version must not be changed during the same terraform plan.")
				return
			}

			stateUpgradeTypePtr, err := client.NewUpgradeTypeTypeFromValue(stateUpgradeTypeString)
			if err != nil {
				resp.Diagnostics.AddError("Error updating cluster", err.Error())
				return
			}
			stateUpgradeType := *stateUpgradeTypePtr
			if stateUpgradeType != client.UPGRADETYPETYPE_MANUAL {
				resp.Diagnostics.AddError("Error updating cluster", "upgrade_type must be set to MANUAL before setting cockroach_version.")
				return
			}
		}

		// We rely on the server to validate that the upgrade version is
		// actually valid to update to.
		traceAPICall("UpdateCluster")
		clusterObj, _, err := r.provider.service.UpdateCluster(ctx, plan.ID.ValueString(), &client.UpdateClusterSpecification{
			CockroachVersion: &planVersion,
		})
		if err != nil {
			resp.Diagnostics.AddError("Error updating cluster", formatAPIErrorMessage(err))
			return
		}

		err = retryContext(ctx, updateTimeout,
			waitForClusterReadyFunc(ctx, clusterObj.Id, r.provider.service, clusterObj))
		if err != nil {
			resp.Diagnostics.AddError(
				"Cluster version update failed",
				formatAPIErrorMessage(err),
			)
			return
		}
	}

	clusterReq := client.NewUpdateClusterSpecification()
	if plan.ServerlessConfig != nil {
		serverless := client.NewServerlessClusterUpdateSpecification()

		if plan.Regions != nil {
			var regions []string
			var primaryRegion string
			for _, region := range plan.Regions {
				if region.Primary.ValueBool() {
					if primaryRegion != "" {
						resp.Diagnostics.AddError("Too many primary regions",
							"Only one region may be marked primary when creating a multi-region serverless cluster.")
						return
					}
					primaryRegion = region.Name.ValueString()
				}
				regions = append(regions, region.Name.ValueString())
			}
			if len(regions) > 1 && primaryRegion == "" {
				resp.Diagnostics.AddError("Primary region missing",
					"One region must be marked primary when updating a multi-region serverless cluster.")
				return
			}
			serverless.SetPrimaryRegion(primaryRegion)
			serverless.SetRegions(regions)
		}

		// If usage limits are nil in the plan, send empty usage limits to the
		// API server so that it will clear limits (i.e. "unlimited" case).
		serverless.UsageLimits = client.NewUsageLimits()
		usageLimits := r.getUsageLimits(plan.ServerlessConfig)
		if usageLimits != nil {
			serverless.UsageLimits.RequestUnitLimit = usageLimits.RequestUnitLimit.ValueInt64Pointer()
			serverless.UsageLimits.StorageMibLimit = usageLimits.StorageMibLimit.ValueInt64Pointer()
			serverless.UsageLimits.ProvisionedVirtualCpus = usageLimits.ProvisionedVirtualCpus.ValueInt64Pointer()
		}

		planUpgradeType := plan.ServerlessConfig.UpgradeType.ValueString()
		stateUpgradeType := state.ServerlessConfig.UpgradeType.ValueString()

		// Only add the upgrade_type if it changed.
		if planUpgradeType != "" && planUpgradeType != stateUpgradeType {

			upgradeTypePtr, err := client.NewUpgradeTypeTypeFromValue(plan.ServerlessConfig.UpgradeType.ValueString())
			if err != nil {
				resp.Diagnostics.AddError("Invalid value for upgrade_type", err.Error())
				return
			}
			upgradeType := *upgradeTypePtr

			// Check this combination explicitly to provide a better message
			// than the ccapi is currently returning for this case.
			if plan.Plan.ValueString() == string(client.PLANTYPE_BASIC) && upgradeType == client.UPGRADETYPETYPE_MANUAL {
				resp.Diagnostics.AddError("Invalid value for upgrade_type", "plan type BASIC does not allow upgrade_type MANUAL")
				return
			}

			serverless.SetUpgradeType(upgradeType)
		}

		clusterReq.SetServerless(*serverless)
	} else if cfg := plan.DedicatedConfig; cfg != nil {
		dedicated := client.NewDedicatedClusterUpdateSpecification()
		if plan.Regions != nil {
			dedicated.RegionNodes, diags = reconcileRegionUpdate(ctx, state.Regions, plan.Regions, state.ID.ValueString(), r.provider.service) //&regionNodes
			resp.Diagnostics.Append(diags...)
			if resp.Diagnostics.HasError() {
				return
			}
		}
		dedicated.Hardware = client.NewDedicatedHardwareUpdateSpecification()
		if IsKnown(plan.DedicatedConfig.StorageGib) {
			storage := int32(plan.DedicatedConfig.StorageGib.ValueInt64())
			dedicated.Hardware.StorageGib = &storage
		}
		if IsKnown(plan.DedicatedConfig.DiskIops) {
			diskiops := int32(plan.DedicatedConfig.DiskIops.ValueInt64())
			dedicated.Hardware.DiskIops = &diskiops
		}

		if regionSpecs, ok := buildRegionMachineSpecs(config.Regions); ok {
			dedicated.RegionMachineSpecs = &regionSpecs
		} else {
			machineSpec := buildClusterWideMachineSpec(config.DedicatedConfig, plan.DedicatedConfig)
			dedicated.Hardware.MachineSpec = &machineSpec
		}

		clusterReq.SetDedicated(*dedicated)
	} else if cfg := plan.HostConfig; cfg != nil {
		host := client.NewHostClusterUpdateSpecification()
		if plan.Regions != nil {
			regionNodes, diags := reconcileRegionUpdate(ctx, state.Regions, plan.Regions, state.ID.ValueString(), r.provider.service)
			resp.Diagnostics.Append(diags...)
			if resp.Diagnostics.HasError() {
				return
			}
			host.RegionNodes = regionNodes
		}
		host.Hardware = client.NewDedicatedHardwareUpdateSpecification()
		if IsKnown(cfg.StorageGib) {
			storage := int32(cfg.StorageGib.ValueInt64())
			host.Hardware.StorageGib = &storage
		}
		if IsKnown(cfg.DiskIops) {
			diskiops := int32(cfg.DiskIops.ValueInt64())
			host.Hardware.DiskIops = &diskiops
		}

		if regionSpecs, ok := buildRegionMachineSpecs(config.Regions); ok {
			host.RegionMachineSpecs = &regionSpecs
		} else {
			machineSpec := buildClusterWideMachineSpec(config.HostConfig.hardware(), cfg.hardware())
			host.Hardware.MachineSpec = &machineSpec
		}

		clusterReq.SetHost(*host)
	}

	// Parent Id
	if IsKnown(plan.ParentId) {
		parentID := plan.ParentId.ValueString()
		clusterReq.SetParentId(parentID)
	}

	if IsKnown(plan.DeleteProtection) &&
		plan.DeleteProtection.ValueBool() != state.DeleteProtection.ValueBool() {
		var deleteProtection client.DeleteProtectionStateType
		if plan.DeleteProtection.ValueBool() {
			deleteProtection = client.DELETEPROTECTIONSTATETYPE_ENABLED
		} else {
			deleteProtection = client.DELETEPROTECTIONSTATETYPE_DISABLED
		}
		clusterReq.SetDeleteProtection(deleteProtection)
	}

	// Plan
	if IsKnown(plan.Plan) {
		clusterReq.SetPlan(client.PlanType(plan.Plan.ValueString()))
	}

	if IsKnown(plan.Labels) {
		labels, err := utils.ToStringMap(plan.Labels)
		if err != nil {
			resp.Diagnostics.AddError(
				"Error processing cluster labels",
				fmt.Sprintf("Could not convert cluster labels: %v", err),
			)
		}
		clusterReq.SetLabels(labels)
	}

	traceAPICall("UpdateCluster")
	clusterObj, _, err := r.provider.service.UpdateCluster(ctx, state.ID.ValueString(), clusterReq)
	if err != nil {
		resp.Diagnostics.AddError(
			"Error updating cluster",
			fmt.Sprintf("Could not update cluster: %s", formatAPIErrorMessage(err)),
		)
		return
	}

	err = retryContext(ctx, updateTimeout,
		waitForClusterReadyFunc(ctx, clusterObj.Id, r.provider.service, clusterObj))
	if err != nil {
		resp.Diagnostics.AddError(
			"Cluster update failed",
			fmt.Sprintf("Cluster is not ready: %v", formatAPIErrorMessage(err)),
		)
		return
	}

	// Tightening the TLS policy goes last, after the cluster update. ModifyPlan
	// refuses to combine it with a major version upgrade, which the server
	// would reject while the upgrade awaits finalization.
	if tighteningTLS {
		securitySettings = updateClusterSecuritySettings(ctx, r.provider.service, clusterObj.Id,
			desired, updateTimeout, clusterObj, &resp.Diagnostics)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	// Without a change, the state takes the planned policy, or reads the
	// cluster's when the plan leaves it unknown or null.
	if securitySettings == nil {
		if desired != "" {
			securitySettings = &client.ClusterSecuritySettings{TlsPolicy: desired}
		} else {
			securitySettings, diags = getClusterSecuritySettings(ctx, r.provider.service, clusterObj)
			resp.Diagnostics.Append(diags...)
			if resp.Diagnostics.HasError() {
				return
			}
		}
	}

	// Handle any backup configuration updates
	var remoteBackupConfig *client.BackupConfiguration

	// If we no longer have a plan, carry over the previous values from the state
	if !IsKnown(plan.BackupConfig) {
		remoteBackupConfig, diags = providerBackupConfigToClientBackupConfig(ctx, state.BackupConfig)
		resp.Diagnostics.Append(diags...)
	} else {
		var planBackupConfig ClusterBackupConfig
		diags = plan.BackupConfig.As(ctx, &planBackupConfig, basetypes.ObjectAsOptions{})
		if diags.HasError() {
			resp.Diagnostics.Append(diags...)
		}
		var stateBackupConfig ClusterBackupConfig
		diags = state.BackupConfig.As(ctx, &stateBackupConfig, basetypes.ObjectAsOptions{})
		if diags.HasError() {
			resp.Diagnostics.Append(diags...)
		}

		backupUpdateRequest := client.UpdateBackupConfigurationSpec{}

		if IsKnown(planBackupConfig.Enabled) && !planBackupConfig.Enabled.Equal(stateBackupConfig.Enabled) {
			backupUpdateRequest.Enabled = ptr(planBackupConfig.Enabled.ValueBool())
		}

		if IsKnown(planBackupConfig.RetentionDays) && !planBackupConfig.RetentionDays.Equal(stateBackupConfig.RetentionDays) {
			backupUpdateRequest.RetentionDays = ptr(int32(planBackupConfig.RetentionDays.ValueInt64()))
		}

		if IsKnown(planBackupConfig.FrequencyMinutes) && !planBackupConfig.FrequencyMinutes.Equal(stateBackupConfig.FrequencyMinutes) {
			backupUpdateRequest.FrequencyMinutes = ptr(int32(planBackupConfig.FrequencyMinutes.ValueInt64()))
		}

		if backupUpdateRequest != (client.UpdateBackupConfigurationSpec{}) {
			traceAPICall("UpdateBackupConfiguration")
			remoteBackupConfig, _, err = r.provider.service.UpdateBackupConfiguration(ctx, clusterObj.Id, &backupUpdateRequest)
			if err != nil {
				resp.Diagnostics.AddError(
					"Error updating backup configuration",
					fmt.Sprintf("Could not update backup configuration: %s", formatAPIErrorMessage(err)),
				)
				// Don't return early here so we can still persist the cluster in the state.
			}
		} else {
			remoteBackupConfig, diags = providerBackupConfigToClientBackupConfig(ctx, state.BackupConfig)
			resp.Diagnostics.Append(diags...)
		}
	}

	// The API refuses warm_sql_pods with any other change, so it gets its own
	// request, last. It needs a CREATED cluster, which the wait above
	// confirmed, and takes no lock, so nothing waits after it.
	warmFailed, warmSent := false, false
	if warmSQLPods, ok := warmSQLPodsUpdate(plan.HostConfig, state.HostConfig, hostWarmPool(clusterObj)); ok {
		traceAPICall("UpdateCluster")
		warmCluster, _, err := r.provider.service.UpdateCluster(ctx, state.ID.ValueString(),
			&client.UpdateClusterSpecification{
				Host: &client.HostClusterUpdateSpecification{WarmSqlPods: warmSQLPods},
			})
		if err != nil {
			resp.Diagnostics.AddError(
				"Error updating cluster",
				fmt.Sprintf("Could not update warm SQL pods: %s\n\nChanges made earlier in this apply are saved in state.",
					formatAPIErrorMessage(err)),
			)
			// Don't return early here so the other changes are persisted.
			warmFailed = true
		} else {
			clusterObj = warmCluster
			warmSent = true
		}
	}

	// Set state.
	var newState CockroachCluster
	diags = loadClusterToTerraformState(ctx, clusterObj, remoteBackupConfig, securitySettings, &newState, &plan)
	resp.Diagnostics.Append(diags...)
	continuumKeepPlannedEdition(&newState, &plan)
	if newState.HostConfig != nil {
		switch {
		case warmFailed:
			// The value wasn't changed, so keep what the cluster has.
			newState.HostConfig.WarmSqlPods = warmSQLPodsFromAPI(hostWarmPool(clusterObj), state.HostConfig)
		case !warmSent && plan.HostConfig != nil && IsKnown(plan.HostConfig.WarmSqlPods):
			// Nothing was sent, so keep the planned value, as the TLS policy
			// does. It differs from the API's only for a stale state, which
			// the next refresh fixes.
			newState.HostConfig.WarmSqlPods = plan.HostConfig.WarmSqlPods
		}
	}

	newState.Timeouts = plan.Timeouts
	diags = resp.State.Set(ctx, newState)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
}

func (r *clusterResource) Delete(
	ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse,
) {
	var state CockroachCluster
	diags := req.State.Get(ctx, &state)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Get cluster ID from state
	if !IsKnown(state.ID) {
		return
	}
	clusterID := state.ID.ValueString()

	traceAPICall("DeleteCluster")
	_, httpResp, err := r.provider.service.DeleteCluster(ctx, clusterID)
	if err != nil {
		if httpResp != nil && httpResp.StatusCode == http.StatusNotFound {
			// Cluster is already gone. Swallow the error.
		} else {
			resp.Diagnostics.AddError(
				"Error deleting cluster",
				fmt.Sprintf("Could not delete cluster: %s", formatAPIErrorMessage(err)),
			)
		}
		return
	}

	// Remove resource from state
	resp.State.RemoveResource(ctx)
}

func (r *clusterResource) ImportState(
	ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse,
) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// versionRE is the regexp that is used to verify that a version string is
// of the form "vMAJOR.MINOR.PATCH[-PRERELEASE][+METADATA]". This
// conforms to https://semver.org/spec/v2.0.0.html
var versionRE = regexp.MustCompile(
	`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z-.]+)?(\+[0-9A-Za-z-.]+|)?$`,
	// ^major           ^minor           ^patch         ^preRelease       ^metadata
)

// simplifyClusterVersion returns the cluster's major version. If planSpecifiesPreviewString
// is true and the full cluster version has a preview component, returns the magic string
// "preview".
func simplifyClusterVersion(version string, planSpecifiesPreviewString bool) string {
	parts := versionRE.FindStringSubmatch(version)
	if parts == nil {
		return version
	}
	if planSpecifiesPreviewString && parts[4] != "" {
		return clusterVersionPreview
	}
	return fmt.Sprintf("v%s.%s", parts[1], parts[2])
}

var majorVersionRE = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

func parseMajorVersion(majorVersion string) (int, int, error) {
	parts := majorVersionRE.FindStringSubmatch(majorVersion)
	if len(parts) == 0 {
		return 0, 0, fmt.Errorf("'%s' is not a valid major CockroachDB version", majorVersion)
	}
	// regex guarantees we'll have parsable ints
	major, _ := strconv.Atoi(parts[1])
	minor, _ := strconv.Atoi(parts[2])
	return major, minor, nil
}

// isUpgrade returns true if toMajorVersion is newer than fromMajorVersion
func isUpgrade(fromMajorVersion, toMajorVersion string) (bool, error) {
	fromYear, fromOrdinal, err := parseMajorVersion(fromMajorVersion)
	if err != nil {
		return false, err
	}
	toYear, toOrdinal, err := parseMajorVersion(toMajorVersion)
	if err != nil {
		return false, err
	}
	return toYear > fromYear || (toYear == fromYear && toOrdinal > fromOrdinal), nil
}

// isDowngrade returns true if toMajorVersion is older than fromMajorVersion
func isDowngrade(fromMajorVersion, toMajorVersion string) (bool, error) {
	fromYear, fromOrdinal, err := parseMajorVersion(fromMajorVersion)
	if err != nil {
		return false, err
	}
	toYear, toOrdinal, err := parseMajorVersion(toMajorVersion)
	if err != nil {
		return false, err
	}
	return toYear < fromYear || (toYear == fromYear && toOrdinal < fromOrdinal), nil
}

// sortRegionsByPlan reorders the API's (name-sorted) regions to match plan
// order. Regions absent from the plan sort to the end.
func sortRegionsByPlan(regions *[]client.Region, plan []Region) {
	if regions == nil || plan == nil {
		return
	}
	regionOrdinals := make(map[string]int, len(plan))
	for i, region := range plan {
		regionOrdinals[region.Name.ValueString()] = i
	}
	ordinalFor := func(name string) int {
		if o, ok := regionOrdinals[name]; ok {
			return o
		}
		return len(plan)
	}
	sort.SliceStable(*regions, func(i, j int) bool {
		return ordinalFor((*regions)[i].Name) < ordinalFor((*regions)[j].Name)
	})
}

// warmSQLPodsUpdate returns the value to send and whether to send it. It
// sends only when the plan changes the state value, as the TLS policy does,
// so ignore_changes and -refresh=false never send a stale value. With a null
// state it compares the API's value; when that is hidden too, null to 0 isn't
// sent, since both mean the default and the API would refuse it. So after an
// import with the flag off, a configured 0 takes one apply that sends nothing.
func warmSQLPodsUpdate(
	planned, state *HostClusterConfig, current *client.HostWarmPool,
) (*int32, bool) {
	if planned == nil || !IsKnown(planned.WarmSqlPods) {
		return nil, false
	}
	want := planned.WarmSqlPods.ValueInt64()
	switch {
	case state != nil && IsKnown(state.WarmSqlPods):
		if state.WarmSqlPods.ValueInt64() == want {
			return nil, false
		}
	case current != nil:
		if int64(current.CountPerRegion) == want {
			return nil, false
		}
	case want == 0:
		return nil, false
	}
	return ptr(int32(want)), true
}

// hostWarmPool returns the warm pool the API reports for a host cluster, or nil.
func hostWarmPool(cluster *client.Cluster) *client.HostWarmPool {
	if cluster == nil || cluster.Config.Host == nil {
		return nil
	}
	return cluster.Config.Host.WarmPool
}

// warmSQLPodsFromAPI returns the state value. A null pool means the flag is
// off while the set value still applies, so the prior value is kept.
func warmSQLPodsFromAPI(pool *client.HostWarmPool, prior *HostClusterConfig) types.Int64 {
	if pool != nil {
		return types.Int64Value(int64(pool.CountPerRegion))
	}
	if prior != nil && IsKnown(prior.WarmSqlPods) {
		return prior.WarmSqlPods
	}
	return types.Int64Null()
}

// loadClusterToTerraformState translates the cluster from an API response into the
// TF provider model. It's used in both the cluster resource and data source. The plan,
// if available, is used to determine the sort order of the cluster's regions, as well as
// special formatting of certain attribute values (e.g. "preview" for `cockroach_version`).
// When reading a datasource or importing a resource, `plan` will be nil.
// For Read calls, the previous state is passed as `plan` so that machine_type
// drift can be detected and suppressed when the vCPU count is unchanged.
func loadClusterToTerraformState(
	ctx context.Context,
	clusterObj *client.Cluster,
	backupConfig *client.BackupConfiguration,
	securitySettings *client.ClusterSecuritySettings,
	state *CockroachCluster,
	plan *CockroachCluster,
) diag.Diagnostics {
	state.ID = types.StringValue(clusterObj.Id)
	state.Name = types.StringValue(clusterObj.Name)
	state.CloudProvider = types.StringValue(string(clusterObj.CloudProvider))
	planSpecifiesPreviewString := plan != nil && plan.CockroachVersion.ValueString() == clusterVersionPreview
	state.CockroachVersion = types.StringValue(simplifyClusterVersion(clusterObj.CockroachVersion, planSpecifiesPreviewString))
	state.FullVersion = types.StringValue(clusterObj.CockroachVersion)
	// A cluster reports either a plan or an edition, never both. Keep the
	// unreported axis null so it does not produce a perpetual diff.
	switch {
	case clusterObj.Edition != nil:
		state.Edition = types.StringValue(string(*clusterObj.Edition))
		state.Plan = types.StringNull()
	case clusterObj.Plan != nil:
		state.Edition = types.StringNull()
		state.Plan = types.StringValue(string(*clusterObj.Plan))
	default:
		state.Edition = types.StringNull()
		state.Plan = types.StringNull()
	}
	if clusterObj.AccountId == nil {
		state.AccountId = types.StringNull()
	} else {
		state.AccountId = types.StringValue(*clusterObj.AccountId)
	}
	state.State = types.StringValue(string(clusterObj.State))
	state.CreatorId = types.StringValue(clusterObj.CreatorId)
	state.OperationStatus = types.StringValue(string(clusterObj.OperationStatus))
	// BYOC details
	if clusterObj.CustomerCloudAccount != nil {
		cca := clusterObj.CustomerCloudAccount
		details := &CustomerCloudAccount{}
		if cca.Aws != nil {
			details.Aws = &AwsCustomerCloudAccount{Arn: types.StringValue(cca.Aws.Arn)}
		}
		if cca.Gcp != nil {
			details.Gcp = &GcpCustomerCloudAccount{ServiceAccountEmail: types.StringValue(cca.Gcp.ServiceAccountEmail)}
		}
		if cca.Azure != nil {
			details.Azure = &AzureCustomerCloudAccount{
				SubscriptionId: types.StringValue(cca.Azure.SubscriptionId),
				TenantId:       types.StringValue(cca.Azure.TenantId),
			}
		}
		state.CustomerCloudAccount = details
	} else {
		state.CustomerCloudAccount = nil
	}
	var allDiags diag.Diagnostics
	var planRegions []Region
	if plan != nil {
		planRegions = plan.Regions
	}
	state.Regions = getManagedRegions(&clusterObj.Regions, planRegions, clusterObj.CloudProvider, &allDiags)
	if clusterObj.Config.Host != nil {
		// Host clusters don't support machine_type, so the value the API reports
		// is dropped rather than surfaced as a field nobody can set.
		for i := range state.Regions {
			state.Regions[i].MachineType = types.StringNull()
		}
	}
	state.UpgradeStatus = types.StringValue(string(clusterObj.UpgradeStatus))

	if clusterObj.ParentId == nil {
		state.ParentId = types.StringNull()
	} else {
		state.ParentId = types.StringValue(*clusterObj.ParentId)
	}

	labels, diags := types.MapValueFrom(ctx, types.StringType, clusterObj.Labels)
	state.Labels = labels
	allDiags.Append(diags...)

	if clusterObj.DeleteProtection != nil &&
		*clusterObj.DeleteProtection == client.DELETEPROTECTIONSTATETYPE_ENABLED {
		state.DeleteProtection = types.BoolValue(true)
	} else {
		state.DeleteProtection = types.BoolValue(false)
	}

	if clusterObj.Config.Serverless != nil {
		serverlessConfig := &ServerlessClusterConfig{
			RoutingId:   types.StringValue(clusterObj.Config.Serverless.RoutingId),
			UpgradeType: types.StringValue(string(clusterObj.Config.Serverless.UpgradeType)),
		}

		if plan != nil && plan.ServerlessConfig != nil && IsKnown(plan.ServerlessConfig.SpendLimit) {
			// Map back to the spend limit if it was specified in the plan.
			serverlessConfig.SpendLimit = plan.ServerlessConfig.SpendLimit
		} else {
			usageLimits := clusterObj.Config.Serverless.UsageLimits
			if usageLimits != nil {
				serverlessConfig.UsageLimits = &UsageLimits{
					ProvisionedVirtualCpus: types.Int64PointerValue(usageLimits.ProvisionedVirtualCpus),
					RequestUnitLimit:       types.Int64PointerValue(usageLimits.RequestUnitLimit),
					StorageMibLimit:        types.Int64PointerValue(usageLimits.StorageMibLimit),
				}
			} else if plan != nil && plan.ServerlessConfig != nil && plan.ServerlessConfig.UsageLimits != nil {
				// There is no difference in behavior between UsageLimits = nil and
				// UsageLimits = &UsageLimits{}, but we need to match whichever form
				// the plan requested.
				serverlessConfig.UsageLimits = &UsageLimits{}
			}
		}

		// The API doesn't return with_empty_ip_allowlist, so we preserve it from the plan.
		// Guard with IsKnown: on initial create without the attribute, the Computed+UseStateForUnknown
		// combo produces an unknown plan value that must not leak into state.
		if plan != nil && plan.ServerlessConfig != nil && IsKnown(plan.ServerlessConfig.WithEmptyIpAllowlist) {
			serverlessConfig.WithEmptyIpAllowlist = plan.ServerlessConfig.WithEmptyIpAllowlist
		}

		state.ServerlessConfig = serverlessConfig
	} else if clusterObj.Config.Dedicated != nil {
		state.DedicatedConfig = &DedicatedClusterConfig{
			MachineType:              types.StringValue(clusterObj.Config.Dedicated.MachineType),
			NumVirtualCpus:           types.Int64Value(int64(clusterObj.Config.Dedicated.NumVirtualCpus)),
			StorageGib:               types.Int64Value(int64(clusterObj.Config.Dedicated.StorageGib)),
			MemoryGib:                types.Float64Value(float64(clusterObj.Config.Dedicated.MemoryGib)),
			DiskIops:                 types.Int64Value(int64(clusterObj.Config.Dedicated.DiskIops)),
			PrivateNetworkVisibility: types.BoolValue(clusterObj.GetNetworkVisibility() == client.NETWORKVISIBILITYTYPE_PRIVATE),
			CidrRange:                types.StringValue(clusterObj.CidrRange),
		}
		// As noted in the comment of this function, plan may be nil if we
		// are reading a datasource or importing a resource. In these cases,
		// since there is currently no indication from the SDK whether a
		// cluster supports PCR or not, we leave the field blank.
		if plan != nil && plan.DedicatedConfig != nil {
			// Otherwise, if we have explicitly specified this flag in the
			// plan, then we add it to the state. If it was null, we keep it
			// as null.
			state.DedicatedConfig.SupportsClusterVirtualization = plan.DedicatedConfig.SupportsClusterVirtualization

			// If the plan (or previous state during Read) had a
			// machine_type that differs from the API response but has
			// the same vCPU count (e.g., m6i→m7g), preserve
			// the previous value. A warning is emitted so users know
			// the server converted the type. If either machine type
			// couldn't be parsed, the API value remains in state so
			// unrecognized formats surface as normal Terraform drift.
			if IsKnown(plan.DedicatedConfig.MachineType) {
				state.DedicatedConfig.MachineType = suppressMachineTypeDrift(
					plan.DedicatedConfig.MachineType,
					clusterObj.Config.Dedicated.MachineType,
					"", // cluster-wide
					clusterObj.CloudProvider,
					&allDiags,
				)
			}
		}
	} else if clusterObj.Config.Host != nil {
		state.HostConfig = &HostClusterConfig{
			NumVirtualCpus: types.Int64Value(int64(clusterObj.Config.Host.NumVirtualCpus)),
			StorageGib:     types.Int64Value(int64(clusterObj.Config.Host.StorageGib)),
			MemoryGib:      types.Float64Value(float64(clusterObj.Config.Host.MemoryGib)),
			DiskIops:       types.Int64Value(int64(clusterObj.Config.Host.DiskIops)),
			CidrRange:      types.StringValue(clusterObj.CidrRange),
		}
		var priorHost *HostClusterConfig
		if plan != nil {
			priorHost = plan.HostConfig
		}
		state.HostConfig.WarmSqlPods = warmSQLPodsFromAPI(clusterObj.Config.Host.WarmPool, priorHost)
	}

	// If backupConfig is nil, consider it unknown and populate it as such.
	// This is useful because the api calls for fetching / updating backup
	// configs are separate from managing the cluster so we can end up with
	// partial success situations.
	if backupConfig != nil {
		stateBackupConfig, diags := clientBackupConfigToProviderBackupConfig(backupConfig)
		state.BackupConfig = stateBackupConfig
		allDiags.Append(diags...)
	} else {
		stateBackupConfig, diags := unknownBackupConfig()
		state.BackupConfig = stateBackupConfig
		allDiags.Append(diags...)
	}

	// Security settings are fetched separately. A dedicated cluster's are nil
	// only when they couldn't be read, and null keeps the state known after an
	// apply; the next refresh reads the real value.
	switch {
	case clusterObj.Config.Dedicated == nil, securitySettings == nil:
		state.SecuritySettings = types.ObjectNull(securitySettingsElementTypes)
	default:
		stateSecuritySettings, diags := types.ObjectValueFrom(ctx, securitySettingsElementTypes, ClusterSecuritySettings{
			TlsPolicy: types.StringValue(string(securitySettings.TlsPolicy)),
		})
		state.SecuritySettings = stateSecuritySettings
		allDiags.Append(diags...)
	}

	return allDiags
}

var securitySettingsElementTypes = map[string]attr.Type{
	"tls_policy": types.StringType,
}

// securitySettingsTLSPolicy returns the tls_policy of a security_settings
// value, or null when the value isn't known.
func securitySettingsTLSPolicy(ctx context.Context, obj types.Object) (types.String, diag.Diagnostics) {
	if !IsKnown(obj) {
		return types.StringNull(), nil
	}
	var settings ClusterSecuritySettings
	diags := obj.As(ctx, &settings, basetypes.ObjectAsOptions{})
	return settings.TlsPolicy, diags
}

// tlsPolicyTighteningDuringUpgrade reports whether the plan sets TLS_1_3_ONLY
// on a cluster that doesn't have it, while it also changes cockroach_version,
// or may (the planned version is unknown), or while the cluster's last major
// upgrade awaits finalization.
func tlsPolicyTighteningDuringUpgrade(ctx context.Context, plan, state *CockroachCluster) bool {
	planTLSPolicy, _ := securitySettingsTLSPolicy(ctx, plan.SecuritySettings)
	stateTLSPolicy, _ := securitySettingsTLSPolicy(ctx, state.SecuritySettings)
	if planTLSPolicy.ValueString() != string(client.TLSPOLICYTYPE_TLS_1_3_ONLY) ||
		stateTLSPolicy.ValueString() == string(client.TLSPOLICYTYPE_TLS_1_3_ONLY) {
		return false
	}
	// A version that is unknown at plan time comes from something not yet
	// applied, so it may be a change.
	versionChanging := plan.CockroachVersion.IsUnknown() ||
		(!plan.CockroachVersion.IsNull() && plan.CockroachVersion != state.CockroachVersion)
	pendingFinalization := state.UpgradeStatus.ValueString() == string(client.CLUSTERUPGRADESTATUSTYPE_PENDING_FINALIZATION)
	return versionChanging || pendingFinalization
}

// getClusterSecuritySettings reads the security settings of a dedicated
// cluster. Other clusters have none, so it returns nil without a call.
func getClusterSecuritySettings(
	ctx context.Context, s client.Service, clusterObj *client.Cluster,
) (*client.ClusterSecuritySettings, diag.Diagnostics) {
	var diags diag.Diagnostics
	if clusterObj.Config.Dedicated == nil {
		return nil, diags
	}
	traceAPICall("GetClusterSecuritySettings")
	settings, _, err := s.GetClusterSecuritySettings(ctx, clusterObj.Id)
	if err != nil {
		diags.AddError(
			"Error getting security settings",
			fmt.Sprintf("Could not get security settings: %s", formatAPIErrorMessage(err)),
		)
		return nil, diags
	}
	return settings, diags
}

// updateClusterSecuritySettings sets the cluster's TLS policy and waits for the
// rolling restart a change triggers, refreshing clusterObj.
func updateClusterSecuritySettings(
	ctx context.Context,
	s client.Service,
	clusterID string,
	tlsPolicy client.TLSPolicyType,
	timeout time.Duration,
	clusterObj *client.Cluster,
	diags *diag.Diagnostics,
) *client.ClusterSecuritySettings {
	traceAPICall("UpdateClusterSecuritySettings")
	settings, _, err := s.UpdateClusterSecuritySettings(ctx, clusterID,
		&client.ClusterSecuritySettingsUpdate{TlsPolicy: &tlsPolicy})
	if err != nil {
		diags.AddError("Error updating security settings",
			fmt.Sprintf("Could not update security settings: %s", formatAPIErrorMessage(err)))
		return nil
	}
	if settings == nil {
		settings = &client.ClusterSecuritySettings{TlsPolicy: tlsPolicy}
	}
	ready := waitForClusterReadyFunc(ctx, clusterID, s, clusterObj)
	err = retryContext(ctx, timeout, func() *retry.RetryError {
		if rerr := ready(); rerr != nil {
			return rerr
		}
		// The rolling restart is reported as this operation status, which a
		// created state alone doesn't rule out.
		if clusterObj.OperationStatus == client.CLUSTERSTATUSTYPE_SECURITY_SETTINGS_UPDATE_RUNNING {
			return retry.RetryableError(fmt.Errorf("security settings update is still running"))
		}
		return nil
	})
	if err != nil {
		diags.AddError("Security settings update failed",
			fmt.Sprintf("Cluster is not ready: %s. The rolling restart may still be running, "+
				"so check the cluster before retrying.", formatAPIErrorMessage(err)))
		return nil
	}
	return settings
}

var backupConfigElementTypes = map[string]attr.Type{
	"enabled":           types.BoolType,
	"frequency_minutes": types.Int64Type,
	"retention_days":    types.Int64Type,
}

func unknownBackupConfig() (basetypes.ObjectValue, diag.Diagnostics) {
	elements := map[string]attr.Value{
		"enabled":           types.BoolUnknown(),
		"frequency_minutes": types.Int64Unknown(),
		"retention_days":    types.Int64Unknown(),
	}
	objectValue, diags := types.ObjectValue(backupConfigElementTypes, elements)
	return objectValue, diags
}

func clientBackupConfigToProviderBackupConfig(
	apiBackupConfig *client.BackupConfiguration,
) (basetypes.ObjectValue, diag.Diagnostics) {
	elements := map[string]attr.Value{
		"enabled":           types.BoolValue(apiBackupConfig.GetEnabled()),
		"frequency_minutes": types.Int64Value(int64(apiBackupConfig.GetFrequencyMinutes())),
		"retention_days":    types.Int64Value(int64(apiBackupConfig.GetRetentionDays())),
	}
	objectValue, diags := types.ObjectValue(backupConfigElementTypes, elements)
	return objectValue, diags
}

func providerBackupConfigToClientBackupConfig(
	ctx context.Context, providerBackupConfig basetypes.ObjectValue,
) (*client.BackupConfiguration, diag.Diagnostics) {
	var planBackupConfig ClusterBackupConfig
	diags := providerBackupConfig.As(ctx, &planBackupConfig, basetypes.ObjectAsOptions{})
	if diags.HasError() {
		return nil, diags
	}

	backupUpdateRequest := &client.BackupConfiguration{
		Enabled:          planBackupConfig.Enabled.ValueBool(),
		RetentionDays:    int32(planBackupConfig.RetentionDays.ValueInt64()),
		FrequencyMinutes: int32(planBackupConfig.FrequencyMinutes.ValueInt64()),
	}
	return backupUpdateRequest, diags
}

// hasRegionMachineType reports whether a region specifies a per-region
// machine type.
func hasRegionMachineType(r Region) bool {
	return !r.NumVirtualCpus.IsNull() || !r.MachineType.IsNull()
}

// isHeterogeneous reports whether any region specifies a per-region machine type.
func isHeterogeneous(regions []Region) bool {
	for _, r := range regions {
		if hasRegionMachineType(r) {
			return true
		}
	}
	return false
}

// resolveMachinePlan computes the planned (num_virtual_cpus, machine_type) for a
// homogeneous cluster's dedicated block or a single heterogeneous region.
//
// The user-driven field (the one set in config) is authoritative. The computed
// sibling is taken from the prior state — matched BY NAME by the caller, so it is
// correct even when the region list is reordered (e.g. a region is removed and the
// remaining regions shift index, which would otherwise let the field-scoped plan
// modifiers carry a different region's value forward). The sibling is set unknown
// (recomputed from the API) when the driver changed vs state or there is no prior
// state (a new region). It returns changed=true when a value was set unknown, i.e.
// a resize/recompute is happening.
func resolveMachinePlan(
	configVCPUs types.Int64, configMT types.String,
	stateVCPUs types.Int64, stateMT types.String, hasState bool,
) (types.Int64, types.String, bool) {
	switch {
	case !configVCPUs.IsNull() && configMT.IsNull():
		// num_virtual_cpus drives, machine_type is computed.
		if hasState && IsKnown(configVCPUs) && configVCPUs.Equal(stateVCPUs) {
			return configVCPUs, stateMT, false
		}
		return configVCPUs, types.StringUnknown(), true
	case !configMT.IsNull() && configVCPUs.IsNull():
		// machine_type drives, num_virtual_cpus is computed.
		if hasState && IsKnown(configMT) && configMT.Equal(stateMT) {
			return stateVCPUs, configMT, false
		}
		return types.Int64Unknown(), configMT, true
	default:
		// Neither set in config (rely on computed values) — keep the prior state.
		return stateVCPUs, stateMT, false
	}
}

// coordinateMachinePlan runs coordinateHardwarePlan against whichever hardware
// block the plan carries.
func coordinateMachinePlan(config, plan, state *CockroachCluster) bool {
	if config == nil || plan == nil || state == nil {
		return false
	}
	if plan.DedicatedConfig != nil {
		return coordinateHardwarePlan(
			config.DedicatedConfig, plan.DedicatedConfig, state.DedicatedConfig,
			config.Regions, plan.Regions, state.Regions)
	}
	if plan.HostConfig == nil {
		return false
	}
	// The host block is a subset of the dedicated shape, so it coordinates
	// through a dedicated view that is written back afterwards.
	planHW := plan.HostConfig.hardware()
	changed := coordinateHardwarePlan(
		config.HostConfig.hardware(), planHW, state.HostConfig.hardware(),
		config.Regions, plan.Regions, state.Regions)
	plan.HostConfig.applyHardware(planHW)
	return changed
}

// coordinateHardwarePlan shapes the dedicated or host machine plan in a single
// region-diff-aware pass so the field-scoped plan modifiers
// (SuppressMachineTypeDrift / UseStateForUnknown) don't leave a stale-but-known
// value that a resize, region addition, or region removal would invalidate at
// apply time ("inconsistent result after apply"). It decides the mode from CONFIG
// (the plan can carry modifier-populated values that don't reflect intent) and
// mutates planHW and planRegions in place, returning whether anything changed.
//
// The per-region sibling-coordination rule lives in resolveMachinePlan; this
// function orchestrates it across all regions plus the cluster-wide block and the
// derived computed fields. It must be called during an update, where state exists.
func coordinateHardwarePlan(
	configHW, planHW, stateHW *DedicatedClusterConfig,
	configRegions, planRegions, stateRegions []Region,
) bool {
	if planHW == nil {
		return false
	}

	changed := false
	// resizing tracks whether a machine-spec change is happening (a sibling was
	// recomputed, or a region was added/removed). When it is, the cluster-wide
	// derived computed fields must be recomputed too.
	resizing := false
	heterogeneous := isHeterogeneous(configRegions)

	stateByName := make(map[string]Region, len(stateRegions))
	for _, r := range stateRegions {
		stateByName[r.Name.ValueString()] = r
	}
	configByName := make(map[string]Region, len(configRegions))
	for _, r := range configRegions {
		configByName[r.Name.ValueString()] = r
	}

	// Per-region pass. Homogeneous clusters must not carry per-region machine
	// values (clear them); heterogeneous clusters resolve each region BY NAME so
	// the computed sibling comes from the same-named state region (correct even
	// when the list is reordered) and is set unknown on a resize.
	for i := range planRegions {
		var newVCPUs types.Int64
		var newMT types.String
		if !heterogeneous {
			newVCPUs, newMT = types.Int64Null(), types.StringNull()
		} else {
			regionConfig, ok := configByName[planRegions[i].Name.ValueString()]
			if !ok {
				continue
			}
			regionState, hasState := stateByName[planRegions[i].Name.ValueString()]
			var stateVCPUs types.Int64
			var stateMT types.String
			if hasState {
				stateVCPUs, stateMT = regionState.NumVirtualCpus, regionState.MachineType
			}
			var regionChanged bool
			newVCPUs, newMT, regionChanged = resolveMachinePlan(regionConfig.NumVirtualCpus, regionConfig.MachineType, stateVCPUs, stateMT, hasState)
			resizing = resizing || regionChanged
		}
		if !newVCPUs.Equal(planRegions[i].NumVirtualCpus) {
			planRegions[i].NumVirtualCpus = newVCPUs
			changed = true
		}
		if !newMT.Equal(planRegions[i].MachineType) {
			planRegions[i].MachineType = newMT
			changed = true
		}
	}

	// A removed region (in state, absent from config) can shift a heterogeneous
	// cluster's cluster-wide aggregates (the API reports the most common per-region
	// value), so treat a removal as a resize. Additions are already handled above:
	// a new region has no state, so resolveMachinePlan sets resizing.
	if heterogeneous {
		for name := range stateByName {
			if _, ok := configByName[name]; !ok {
				resizing = true
				break
			}
		}
	}

	// Cluster-wide pass (homogeneous only; heterogeneous cluster-wide fields are
	// derived aggregates handled by the resizing block below).
	if !heterogeneous && stateHW != nil && configHW != nil {
		newVCPUs, newMT, clusterChanged := resolveMachinePlan(
			configHW.NumVirtualCpus, configHW.MachineType,
			stateHW.NumVirtualCpus, stateHW.MachineType, true,
		)
		if !newVCPUs.Equal(planHW.NumVirtualCpus) {
			planHW.NumVirtualCpus = newVCPUs
			changed = true
		}
		if !newMT.Equal(planHW.MachineType) {
			planHW.MachineType = newMT
			changed = true
		}
		resizing = resizing || clusterChanged
	}

	if resizing {
		// memory_gib is derived from the machine type and changes on resize.
		planHW.MemoryGib = types.Float64Unknown()
		if heterogeneous {
			// The cluster-wide num_virtual_cpus/machine_type are derived aggregates
			// for a heterogeneous cluster and may shift when any region changes.
			planHW.NumVirtualCpus = types.Int64Unknown()
			planHW.MachineType = types.StringUnknown()
		}
		changed = true
	}

	// disk_iops is Optional: a known value in config is the user's and must be
	// left alone. Otherwise the server derives it from the machine type and the
	// storage size, so it must be recomputed on a resize or a storage change.
	// storage_gib is compared config-to-state because the plan can carry a state
	// value forward via UseStateForUnknown. An unknown config value counts as a
	// change, since pinning disk_iops when storage may move risks a failed apply.
	if configHW != nil && !IsKnown(configHW.DiskIops) && stateHW != nil {
		storageChanged := configHW.StorageGib.IsUnknown() ||
			(IsKnown(configHW.StorageGib) && !configHW.StorageGib.Equal(stateHW.StorageGib))
		if (resizing || storageChanged) && !planHW.DiskIops.IsUnknown() {
			planHW.DiskIops = types.Int64Unknown()
			changed = true
		}
	}
	return changed
}

// machineSpecFrom builds a DedicatedMachineTypeSpecification from a
// (num_virtual_cpus, machine_type) pair, preferring num_virtual_cpus (the
// recommended field) when both are known. Returns an empty spec when neither is
// known.
func machineSpecFrom(numVCPUs types.Int64, machineType types.String) client.DedicatedMachineTypeSpecification {
	spec := client.DedicatedMachineTypeSpecification{}
	switch {
	case IsKnown(numVCPUs):
		cpus := int32(numVCPUs.ValueInt64())
		spec.NumVirtualCpus = &cpus
	case IsKnown(machineType):
		mt := machineType.ValueString()
		spec.MachineType = &mt
	}
	return spec
}

// buildRegionMachineSpecs builds the per-region machine type map for a
// heterogeneous Advanced cluster. It returns the map and true when at least one
// region specifies num_virtual_cpus or machine_type (validated all-or-none in
// ValidateConfig); otherwise it returns false and the caller should fall back to
// the cluster-wide hardware.machine_spec path.
//
// Callers must pass the regions from the raw CONFIG, not the plan. Plan modifiers
// (UseStateForUnknown/SuppressMachineTypeDrift) carry prior per-region values
// forward into the plan even after the user removes them from config; using the
// plan would make a switch back to cluster-wide sizing silently send stale
// per-region specs instead.
func buildRegionMachineSpecs(regions []Region) (map[string]client.DedicatedMachineTypeSpecification, bool) {
	specs := make(map[string]client.DedicatedMachineTypeSpecification, len(regions))
	found := false
	for _, region := range regions {
		if !hasRegionMachineType(region) {
			continue
		}
		specs[region.Name.ValueString()] = machineSpecFrom(region.NumVirtualCpus, region.MachineType)
		found = true
	}
	return specs, found
}

// buildClusterWideMachineSpec builds the cluster-wide machine type spec for a
// homogeneous Advanced cluster. It prefers what the user set in config so an
// explicit num_virtual_cpus/machine_type change is honored, and falls back to the
// plan's carried-forward value (e.g. SuppressMachineTypeDrift) when config
// specifies neither, so the current machine type is still sent. At create time
// config == plan, so this matches the create path as well.
func buildClusterWideMachineSpec(config, plan *DedicatedClusterConfig) client.DedicatedMachineTypeSpecification {
	if config != nil && (IsKnown(config.NumVirtualCpus) || IsKnown(config.MachineType)) {
		return machineSpecFrom(config.NumVirtualCpus, config.MachineType)
	}
	if plan != nil {
		return machineSpecFrom(plan.NumVirtualCpus, plan.MachineType)
	}
	return client.DedicatedMachineTypeSpecification{}
}

func getManagedRegions(
	apiRegions *[]client.Region,
	plan []Region,
	cloudProvider client.CloudProviderType,
	diags *diag.Diagnostics,
) []Region {
	if apiRegions == nil {
		return nil
	}
	regions := make([]Region, 0, len(*apiRegions))
	sortRegionsByPlan(apiRegions, plan)
	planRegions := make(map[string]*Region, len(plan))
	for i := range plan {
		planRegions[plan[i].Name.ValueString()] = &plan[i]
	}
	isDatasourceOrImport := len(plan) == 0
	for _, x := range *apiRegions {
		planRegion, managed := planRegions[x.Name]
		if !isDatasourceOrImport && !managed {
			continue
		}
		rg := Region{
			Name:               types.StringValue(x.Name),
			SqlDns:             types.StringValue(x.SqlDns),
			UiDns:              types.StringValue(x.UiDns),
			InternalDns:        types.StringValue(x.InternalDns),
			PrivateEndpointDns: types.StringValue(x.PrivateEndpointDns),
			NodeCount:          types.Int64Value(int64(x.NodeCount)),
			NumVirtualCpus:     types.Int64Null(),
			MachineType:        types.StringNull(),
			Primary:            types.BoolValue(x.GetPrimary()),
			S3VpcEndpointId:    types.StringValue(x.GetS3VpcEndpointId()),
		}

		// Per-region machine types are only surfaced when the user manages them
		// per region (heterogeneous cluster) or when importing / reading a data
		// source. For homogeneous clusters the machine type lives in the
		// cluster-wide dedicated block, so these fields stay null to avoid drift.
		if isDatasourceOrImport {
			if x.NumVirtualCpus != nil {
				rg.NumVirtualCpus = types.Int64Value(int64(*x.NumVirtualCpus))
			}
			if x.MachineType != nil {
				rg.MachineType = types.StringValue(*x.MachineType)
			}
		} else if IsKnown(planRegion.NumVirtualCpus) || IsKnown(planRegion.MachineType) {
			// The user manages this region per-region. Populate BOTH fields from
			// the API (mirroring the cluster-wide path) so the recommended
			// num_virtual_cpus-only path doesn't leave machine_type null, which
			// would show a perpetual "(known after apply)". When the server omits
			// a field, fall back to the planned value so state matches the plan
			// and we don't produce an inconsistent result after apply.
			if x.NumVirtualCpus != nil {
				rg.NumVirtualCpus = types.Int64Value(int64(*x.NumVirtualCpus))
			} else if IsKnown(planRegion.NumVirtualCpus) {
				rg.NumVirtualCpus = planRegion.NumVirtualCpus
			}
			if x.MachineType != nil {
				rg.MachineType = suppressMachineTypeDrift(
					planRegion.MachineType, *x.MachineType, x.Name, cloudProvider, diags)
			} else if IsKnown(planRegion.MachineType) {
				rg.MachineType = planRegion.MachineType
			}
		}

		regions = append(regions, rg)
	}
	return regions
}

// suppressMachineTypeDrift handles server-side machine type conversions: when the
// server has converted the instance family to one with the same vCPU count (e.g.
// m6i→m7g), the plan value is preserved and a warning is emitted; otherwise the API
// value is returned so genuine changes surface as normal drift. Passing a
// regionName produces a per-region warning; an empty regionName produces the
// cluster-wide warning.
func suppressMachineTypeDrift(
	planMachineType types.String,
	apiMachineType string,
	regionName string,
	cloudProvider client.CloudProviderType,
	diags *diag.Diagnostics,
) types.String {
	planMT := planMachineType.ValueString()
	if planMT == apiMachineType {
		return types.StringValue(apiMachineType)
	}
	planVCPUs, planOk := extractVCPUCount(cloudProvider, planMT)
	apiVCPUs, apiOk := extractVCPUCount(cloudProvider, apiMachineType)
	if planOk && apiOk && planVCPUs == apiVCPUs {
		if diags != nil {
			detail := fmt.Sprintf(
				"The server is running machine_type %q instead of %q (same vCPU count: %d). "+
					"Update your configuration to use %q to remove this warning.",
				apiMachineType, planMT, planVCPUs, apiMachineType,
			)
			if regionName != "" {
				detail = fmt.Sprintf("[Region %s]: %s", regionName, detail)
			}
			diags.AddWarning("Machine type converted by server", detail)
		}
		return planMachineType
	}
	return types.StringValue(apiMachineType)
}

func waitForClusterReadyFunc(
	ctx context.Context, id string, cl client.Service, cluster *client.Cluster,
) retry.RetryFunc {
	return func() *retry.RetryError {
		traceAPICall("GetCluster")
		apiCluster, httpResp, err := cl.GetCluster(ctx, id)
		if err != nil {
			if httpResp != nil && httpResp.StatusCode < http.StatusInternalServerError {
				return retry.NonRetryableError(fmt.Errorf("error getting cluster: %s", formatAPIErrorMessage(err)))
			} else {
				return retry.RetryableError(fmt.Errorf("encountered a server error while reading cluster status - trying again"))
			}
		}
		*cluster = *apiCluster
		if cluster.State == client.CLUSTERSTATETYPE_CREATED {
			return nil
		}
		if cluster.State == client.CLUSTERSTATETYPE_CREATION_FAILED {
			return retry.NonRetryableError(fmt.Errorf("cluster creation failed"))
		}
		if cluster.State == client.CLUSTERSTATETYPE_DELETED {
			return retry.NonRetryableError(fmt.Errorf("cluster was deleted"))
		}
		return retry.RetryableError(fmt.Errorf("cluster is not ready yet"))
	}
}

// waitForClusterLock checks to see if the cluster is locked by any sort of automatic job,
// and waits if necessary before proceeding.
func waitForClusterLock(
	ctx context.Context,
	state CockroachCluster,
	s client.Service,
	timeout time.Duration,
	diags *diag.Diagnostics,
) {
	if state.State.ValueString() == string(client.CLUSTERSTATETYPE_LOCKED) {
		tflog.Info(ctx, "Cluster is locked. Waiting for the operation to finish.")
		traceAPICall("GetCluster")
		clusterObj, _, err := s.GetCluster(ctx, state.ID.ValueString())
		if err != nil {
			diags.AddError("Couldn't retrieve cluster info", formatAPIErrorMessage(err))
			return
		}
		err = retryContext(ctx, timeout,
			waitForClusterReadyFunc(ctx, clusterObj.Id, s, clusterObj))
		if err != nil {
			diags.AddError("Cluster is not ready", err.Error())
		}
	}
}

// To build an update request, we need to reconcile three region lists:
// the current regions managed by this resource (state), the planned regions
// managed by this resource (plan), and the full list of regions in the
// cluster. We need to update the current resource's regions without impacting
// the regions managed by another resource.
//
// A nil return value means no region update is required.
func reconcileRegionUpdate(
	ctx context.Context, state, plan []Region, clusterID string, service client.Service,
) (*map[string]int32, diag.Diagnostics) {
	type regionInfo struct {
		inState   bool
		inPlan    bool
		nodeCount int64
	}
	var regionUpdateRequired bool
	regions := make(map[string]*regionInfo, len(state))
	for _, region := range state {
		regions[region.Name.ValueString()] = &regionInfo{true, false, region.NodeCount.ValueInt64()}
	}
	for _, planRegion := range plan {
		region, ok := regions[planRegion.Name.ValueString()]
		if !ok {
			regions[planRegion.Name.ValueString()] = &regionInfo{false, true, planRegion.NodeCount.ValueInt64()}
			regionUpdateRequired = true
		} else {
			region.inPlan = true
			if region.nodeCount != planRegion.NodeCount.ValueInt64() {
				region.nodeCount = planRegion.NodeCount.ValueInt64()
				regionUpdateRequired = true
			}
		}
	}
	for _, region := range regions {
		if !region.inPlan {
			regionUpdateRequired = true
		}
	}
	if regionUpdateRequired {
		traceAPICall("GetCluster")
		cluster, _, err := service.GetCluster(ctx, clusterID)
		if err != nil {
			diags := diag.Diagnostics{}
			diags.AddError("Error retrieving cluster info", formatAPIErrorMessage(err))
			return nil, diags
		}
		for _, region := range cluster.Regions {
			_, ok := regions[region.Name]
			if !ok {
				regions[region.Name] = &regionInfo{
					inState:   false,
					inPlan:    false,
					nodeCount: int64(region.NodeCount),
				}
			}
		}
		regionNodes := make(map[string]int32, len(regions))
		for name, info := range regions {
			// Omit regions that are in the state (meaning we had been managing them)
			// but not the plan. Everything else stays.
			if info.inState && !info.inPlan {
				continue
			}
			regionNodes[name] = int32(info.nodeCount)
		}
		return &regionNodes, nil
	}
	return nil, nil
}

func NewClusterResource() resource.Resource {
	return &clusterResource{}
}

func byocEqual(a *CustomerCloudAccount, b *CustomerCloudAccount) bool {
	return reflect.DeepEqual(a, b)
}
