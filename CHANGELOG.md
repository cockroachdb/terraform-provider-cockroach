# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [1.27.0] - 2026-12-18

### Added

- Added a record and replay mode for acceptance tests, so recorded tests run on
  every pull request without calling the CockroachDB Cloud API. Replay is the
  default for `make test`; `make testacc` still runs against the real API.
- Added support for `enable_sending_queue` on `OTLP_HTTP` log export groups in
  `cockroach_log_export_config`. As with the other export types, only one group
  can enable the sending queue, and the organization must have the sending
  queue enabled.
- Added the `cockroach_service_account_allow_list_entry` resource for
  managing service account IP allowlist entries. Requires a feature flag to be
  enabled on your organization.
- Added `security_settings.tls_policy` to `cockroach_cluster` for Advanced and
  Mission Critical clusters, to require TLS 1.3 for SQL, RPC and HTTP
  connections. Setting `TLS_1_3_ONLY` requires a feature flag to be enabled on
  your organization.
- Added `host.warm_sql_pods` to the `cockroach_cluster` resource and data source
  to set how many warm SQL pods each region of a host cluster keeps. Limited
  Access: requires a feature flag to be enabled on your organization.

### Changed

- Bumped version of cockroach-cloud-sdk-go from v10 to v11.
- Bumped version of cockroach-cloud-sdk-go from v11 to v12.

### Fixed

- Explicitly setting `enable_sending_queue = false` in a
  `cockroach_log_export_config` group no longer causes an inconsistent result
  after apply when the API omits the disabled flag. Omitted queue flags now
  default to `false` in Terraform state. Existing resources pick this up on the
  next refresh. A plan run with `-refresh=false` instead shows a one-time
  update that resubmits the unchanged configuration.

### Fixed

- Corrected the README paths for the Basic and Advanced examples and fixed
  the Basic example's `cluster_version` output.

## [1.26.1] - 2026-11-20

### Fixed

- A `cockroach_cluster` data source in a Cockroach Continuum organization now
  always reports the `plan` its `edition` came from, including when
  `continuum_compat = false`. The warning asking configurations to move data
  source `plan` references to `edition` has been removed. `continuum_compat`
  now governs `cockroach_cluster` resources only.

## [1.26.0] - 2026-11-13

### Added

- Added a compatibility mode for organizations migrating to Cockroach
  Continuum. Compatibility automatically kicks in for orgs on continuum
  that have not migrated their terraform configs.  A new `continuum_compat`
  provider attribute was added to manually disable this mode. See the
  [Migrating to Cockroach Continuum](https://registry.terraform.io/providers/cockroachdb/cockroach/latest/docs/guides/cockroach-continuum-migration)
  guide for more information.

## [1.25.0] - 2026-11-05

### Added

- Added `cockroach_metric_export_otlp_config` to manage OTLP metric export from
  dedicated clusters to Amazon CloudWatch, including IAM role, target region,
  external ID, deployment status, and import by cluster ID. Refresh warns when an
  export is missing or not deployed. Requires access to the limited-access Cloud
  API feature.

- Added `otlp_endpoint`, write-only `otlp_headers_wo`, and `otlp_headers_wo_version` attributes to
  `cockroach_log_export_config` for direct OTLP/HTTP log export. OTLP exports
  no longer require `auth_principal` and are accepted on AWS and GCP clusters.
  Header values are never stored in Terraform plan or state (Terraform CLI 1.11+
  required for write-only headers). Increment `otlp_headers_wo_version` to rotate
  credentials. Ordinary updates preserve the credentials stored by Cockroach Cloud.

### Changed

- Updated `cockroach-cloud-sdk-go` from `v10.0.0` to `v10.1.0`.

### Fixed

- Clearing all `additional_regions` from `cockroach_cmek` now preserves whether
  the attribute is omitted or explicitly empty in state instead of claiming
  every region in the cluster or returning an inconsistent result.

- `cockroach_physical_replication_stream` no longer fails to apply with
  "Provider returned invalid result object" when the stream does not yet report
  `replicated_time`, `replication_lag_seconds`, or `retained_time`. They are
  now recorded as null.

- `cockroach_physical_replication_stream` creation now finishes once the stream
  reports `INITIAL_SCAN` as well as `REPLICATING`. Newer Cloud API versions
  report `INITIAL_SCAN` for the whole initial scan, which can run longer than
  the one-hour create timeout.

- `cockroach_physical_replication_stream` is now recorded in state as soon as
  the API creates it. Previously, if the wait for the stream to start failed,
  the stream was left running but untracked, which blocked deleting both
  clusters. It is now marked tainted instead, so the next apply replaces it.

- `cockroach_physical_replication_stream` documentation now lists the values
  `status` can take, and the examples say failover is available once
  `replicated_time` is set rather than once the stream is replicating.

### Security

- Upgraded `google.golang.org/grpc`, `golang.org/x/net`, `golang.org/x/text`,
  and `github.com/cloudflare/circl` to versions that clear all advisories
  `govulncheck` reports as reachable, including CVE-2026-33186.

## [1.24.1] - 2026-10-21

### Added

- Added a `host` block to the `cockroach_cluster` resource and data source for
  creating host clusters, which provide dedicated hardware for virtual clusters.

- Added configurable `timeouts` blocks (`create` / `update`) to the `cockroach_cluster` and `cockroach_cmek` resources, for example `create = "3h"` and `update = "4h"`. A value shorter than the corresponding default is rejected during validation. Behavior depends on whether a value is set:
  - When the block (or a specific timeout) is omitted, behavior is unchanged from previous releases: the previously-hardcoded defaults apply (1h create / 2h update for `cockroach_cluster`; 2h for `cockroach_cmek`), and each internal wait phase of an operation receives that budget as before.
  - When a value is explicitly set, it is treated as the total end-to-end budget for that operation, so it can be sized to a CI/CD wall-clock limit rather than applied per phase.

### Changed

- Released binaries are now built with Go 1.26.10. Building the provider from
  source now requires Go 1.26.10 or later.

- Releases no longer include a 32-bit Windows ARM (`windows_arm`) binary, which
  Go 1.26 no longer supports. 64-bit Windows ARM (`windows_arm64`) is unaffected.

### Fixed

- Setting `private_network_visibility = false` on a `MISSION_CRITICAL` cluster is
  now rejected during planning. Those clusters are always private, so the
  configuration previously created the cluster and then failed the apply with
  "Provider produced inconsistent result after apply".

## [1.23.1] - 2026-09-15

### Changed

- Destroying a `cockroach_physical_replication_stream` that is still replicating
  now cancels the stream through the API instead of failing with "A PCR stream
  must be completed to be removable". Cancelling stops replication without
  promoting the standby cluster. An active stream blocks deletion of both the
  primary and standby clusters, so the old behavior left them behind.

### Fixed

- Fixed `cockroach_cluster` failing an apply with "Provider produced inconsistent
  result after apply" when a serverless cluster moves between the `BASIC` and
  `STANDARD` plans. `account_id` differs per plan type, and `plan` itself is
  affected when the configuration leaves it unset, so both are now marked unknown
  at plan time when the plan type changes.

## [1.23.0] - 2026-09-15

### Added

- Added an `edition` attribute to the `cockroach_cluster` resource and data source. Clusters in Cockroach Continuum organizations set an `edition`; clusters in organizations that are not on Continuum set a `plan` instead, so the two attributes cannot both be set. The edition must match the cluster's shape: `STANDARD` requires a `serverless` block and `MISSION_CRITICAL` requires a `dedicated` block. Changing the edition of an existing cluster is not currently supported and is refused at plan time.

- Added write-only `password_wo` and `password_wo_version` attributes to the `cockroach_sql_user` resource (requires Terraform CLI 1.11+). The password is sent on create and rotation but never persisted in Terraform state. Rotate by changing `password_wo` and incrementing `password_wo_version`.

- Added the `cockroach_cluster_runtime_scanning` resource to enable or disable per-cluster runtime scanning (HBTD, host-based threat detection) enforcement.

### Changed

- Bumped version of cockroach-cloud-sdk-go from v9 to v10.

- API requests now report the provider and Terraform CLI versions in the
  `User-Agent` header (for example `terraform-provider-cockroach/1.22.0
  terraform/1.9.5`) and set the `Cc-Client: terraform` header.

- Bumped version of cockroach-cloud-sdk-go from v8 to v9.

### Fixed

- Fixed a panic in the `cockroach_cmek` resource when the API returned more
  regions than Terraform state/plan tracked (e.g. after an out-of-band region
  addition). Read/plan/apply/destroy on the affected workspace no longer crash;
  regions are now matched by name, and a nil key URI is handled safely. A region
  that has CMEK enabled but is absent from `regions` is surfaced as drift on read
  (so a subsequent plan shows the difference) and blocks `apply` with an
  actionable error until it is added to the configuration.

- Reduced `cockroach_cluster` plan noise: `account_id`, `parent_id`,
  `delete_protection`, `dedicated.memory_gib`, `dedicated.disk_iops`, and the
  `regions` block's `ui_dns`, `private_endpoint_dns`, and `s3_vpc_endpoint_id` are
  no longer reported as "known after apply" on updates that don't change them.

## [1.22.0] - 2026-07-16

### Added

- Added `num_virtual_cpus` and `machine_type` attributes to the `regions` block on
  `cockroach_cluster`, enabling heterogeneous Advanced clusters whose regions use
  different machine types. These are mutually exclusive with the cluster-wide
  `dedicated.num_virtual_cpus`/`dedicated.machine_type` and with each other within a
  region, and must be set on every region when used. Requires a feature flag to be
  enabled on your organization.
- Added `enable_sending_queue` option to the `groups` block on
  `cockroach_log_export_config`. When enabled, logs in the group are buffered to a
  persistent disk-backed queue. Only one group per cluster can have this option
  enabled. Requires a feature flag to be enabled on your organization.

### Changed

- Bumped version of cockroach-cloud-sdk-go from v7 to v8.

### Deprecated

- Deprecated the `password` attribute on `cockroach_sql_user`; it persists the cleartext password in Terraform state. Migrate to `password_wo`. `password` will be removed in a future major release.

## [1.21.1] - 2026-05-29

### Fixed

- Fixed `with_empty_ip_allowlist` losing state when removed from configuration after cluster creation.
- Re-released v1.21.0 due to corrupted registry checksums caused by a post-release tag move.

## [1.21.0] - 2026-05-28

### Added

- Added `with_empty_ip_allowlist` option to the `serverless` block on `cockroach_cluster`. Set to `true` to create a serverless cluster with no default IP allowlist entries, requiring explicit allowlist configuration. This is a create-only field and cannot be changed after cluster creation.

## [1.20.0] - 2026-04-22

### Added

- Added `s3_vpc_endpoint_id` computed attribute to cluster regions, exposing the AWS S3 VPC gateway endpoint ID for configuring S3 bucket policies. Only populated for Advanced clusters on AWS.

### Fixed

- Fixed `cockroach_user_role_grants` resource drift on refresh after creation. The Create function now uses the API response to populate state, matching the Update function's behavior.
- Fixed `cockroach_user_role_grants` Read to use a direct user lookup instead of paginated full-org scan, preventing state removal on large orgs.
- Fixed `machine_type` drift detection when the server converts instance families
  with the same vCPU count. A warning is emitted advising users to update their
  configuration.

## [1.19.0] - 2026-04-15

### Changed

- Updated cockroach-cloud-sdk-go from v6 to v7.1.0.

## [1.18.0] - 2026-03-20

### Added

- Added new `cockroach_egress_traffic_policy` resource for managing the egress
  traffic policy on CockroachDB Cloud Advanced clusters. This allows explicitly
  setting the cluster's outbound traffic policy to allow all or deny by default.

- Added new `cockroach_egress_rule` resource for managing egress perimeter controls
  on CockroachDB Cloud Advanced clusters. This allows restricting outbound traffic
  to a defined set of external destinations using FQDN or CIDR rules with optional
  port restrictions.

### Fixed

- Added retry logic for cloud provider IAM eventual consistency issues when enabling
  CMEK and Log Export configurations. This fixes transient 400, 401, and 403 errors
  that can occur when newly created IAM roles or permissions haven't fully propagated.

## [1.17.0] - 2025-12-04

### Added
- Added new fields to `restore` resource and `restores` data source: `backup_end_time`,
`client_error_code`, `client_error_message`, `completed_at`, `crdb_job_id`,
`source_cluster_name`, `destination_cluster_name`, `objects`, `restore_opts`
- Added `SkipMissingViews` as a new restore option (`RestoreOpts`)

## [1.16.0] - 2025-10-30

### Added

- Added a new field `deferred_until` to show cluster eligibility for next patch to `cockroach_version_deferral` resource

- Added support for creating egress private endpoints domain names via
  the `cockroach_egress_private_endpoint_domain_names` resource.

- Added support for configurable 30, 60, or 90 day patch upgrade deferrals in
  `cockroach_version_deferral` resource.

- Added support for creating blackout windows via the
  `cockroach_blackout_window` resource.

- Added `cockroach_blackout_windows` data source for listing blackout windows
  for a cluster

## [1.15.2] - 2025-10-16

### Fixed
- Fixed `TABLE` and `DATABASE` restore operations that were failing due to field
  name capitalization in API requests. Users running `TABLE` or `DATABASE` restores
  must upgrade to this version.

## [1.15.1] - 2025-10-01

### Fixed

- Stopped using state for unknown `account_id` in the `Cluster` resource because
  it can change when swapping between basic and standard plans.

- Updated egress private endpoint resource to reflect changes to the
  underlying GET API.

## [1.15.0] - 2025-09-30

### Added

- Added acceptance test for cockroach_backups data source.

- Added support for the Bring Your Own Cloud feature in Private Preview. Users can specify
  a `customer_cloud_account` when creating a cluster to direct CockroachDB Cloud to
  create the cluster in an AWS account, GCP project, or Azure subscription that they own.

- Added `private_endpoint_dns` as a read-only attribute in the `cockroach_cluster` resource.

- Added support for creating egress private endpoints via the
  `cockroach_egress_private_endpoint` resource.

### Fixed

- Prevent errors when `status` field in cockroach_cluster resource drifts due to
  external changes.

## [1.14.0] - 2025-09-03

### Added

- Added cockroach_restore resource for starting restore jobs from a managed backup.
- Added cockroach_backups data source for listing backups on a specific cluster.
- Added cockroach_restores data source for listing restores on a specific cluster.

### Fixed
- Ensure all cluster regions are ready when waiting or private endpoint
  services.
- Fixed an issue where enabling log export configs did not account for lock errors.
- Exporting Cloudwatch metrics on a serverless Cluster no longer generates an error.
- Exporting Cloudwatch metrics while on the Basic plan now generates an error.

## [1.13.1]

### Fixed

- Improved PCR documentation example

## [1.13.0]

### Added

- Added support for creating and performing failover on physical
  replication streams.
- Added the supports_cluster_virtualization flag to the Cluster resource
  to allow creating clusters that support cluster virtualization and
  physical cluster replication streams.

## [1.12.2] - 2025-06-17

### Fixed

- Mark `internal_dns` and `sql_dns` fields in cluster resources as stable after creation.

## [1.12.1] - 2025-05-01

### Fixed

- Fixed an inconsistency error caused by user role grant resources referencing service
  accounts (managed by Terraform) that are deleted externally.

## [1.12.0] - 2025-04-25

### Added

- Added support for label management in the `cockroach_cluster` and
  `cockroach_folder` resources.

- Added `full_version` attribute to the cluster data source and resource for
  fetching the full version string. (e.g. v25.1.0)

- Added AWS external ID support for both CloudWatch metric export and log export configurations.

### Fixed

- Fixed an issue where fields, in metric/log export, incorrectly marked as
computed led to miscalculation of diffs when fields were commented out or
removed from the terraform config

## [1.11.2] - 2025-02-07

### Fixed

- Add name back to allowlist creations.

## [1.11.1] - 2025-01-16

### Fixed

- Fix a state consistency error that occurred when an allowlist was created
  without a name.

## [1.11.0] - 2024-12-09

### Changed

- Remove `machine_type` from examples and clear up in docs that this field
  requires a feature flag and is not recommended for use.

### Fixed

- Update docs to reflect that maintenance windows are for Advanced clusters
  only.

- Disallow 0 from being passed for `disk_iops` and update the docs to indicate
  that omitting the attribute is the correct way to get the default behavior.

- Validate that `node_count` is not passed in with serverless cluster regions.
  Also, clear up in the documentation that this is not allowed.

### Added

- Added support for manual version control of Standard tier clusters.

## [1.10.0] - 2024-11-15

### Fixed

- Added missing import.sh files to resource docs to better indicate support of
  the Import command.

## Changed

- Remove unnecessary api call to Folders endpoint to manually validate
  `cockroach_cluster.parent_id`.

- Allow removal (deletion) of locked clusters.  The api now supports deletion
  of locked clusters so we remove the wait prior to following through with the
  deletion.

### Added

- Added support for authentication via JWT.

- Setting and fetching of `cidr_range` is now available for GCP Advanced tier
  clusters.

- Management of cluster backup settings is now supported using the
  `backup_config` attribute on the `cockroach_cluster` resource.  For more
  information, refer to
  [Cluster Backups](https://www.cockroachlabs.com/docs/cockroachcloud/managed-backups).

## [1.9.0] - 2024-10-07

- Added support for skipping [Innovation
  Releases](https://www.cockroachlabs.com/docs/cockroachcloud/upgrade-policy#innovation-releases)
  when upgrading dedicated clusters.
- Clarify cluster.private_network_visibility attribute documentation.

## Changed

- Replaced `api_oidc_config` with `jwt_issuer` resource

## [1.8.0] - 2024-09-18

### Added

- `upgrade_type` was added as an attribute for serverless clusters.
- New `STANDARD` clusters with provisioned serverless capacity.
- Ability to upgrade from `BASIC` plan to `STANDARD` plan.

### Changed

- Renamed `SERVERLESS` plan type to `BASIC`.
- Renamed `DEDICATED` plan type to `ADVANCED`.

### Fixed

- Fixed error when the primary attribute was specified in multiple regions,
  even when false in all but one region.

### Deprecated

- Deprecated support for `spend_limit` attribute in `serverless` config. Users
  can instead enforce resource limits with `usage_limits`.

## Fixed

- Updated to version 2.0.1 of cockroach-cloud-sdk-go

## [1.7.7] - 2024-06-20

- Added warning about using private endpoints with old versions.

## Fixed

- Update the user_role_grants resource docs to indicate the requirement of ORG_MEMBER.

- Fixed private_endpoint_connection documentation issues

## Added

- Enable log export for serverless clusters.

- Add services_map to private_endpoint_services resource.

## [1.7.6] - 2024-06-10

## Fixed

- Update docs for allowlist resource to clear up with cidr_mask is

- Realign variables used in the cockroach_dedicated_cluster with the README

- Removed mention of Limited Access for Azure clusters in README

- Added some example values for clarity in README

- Fix bug when reading `cockroach_private_endpoint_services.#.aws.service_name`.

## [1.7.5] - 2024-06-06

## Fixed

- Pinned version of go-releaser to version 1

- Fixed apply churn when the optional name attribute in the allowlist resource was
  not included.

## [1.7.0] - 2024-05-17

## Added

- New `cockroach_metric_export_prometheus_config` resource allows user to configure prometheus metric
  export integration in AWS and GCP cloud providers.

## [1.6.0] - 2024-05-02

## Added

- The [cockroach_api_key](https://registry.terraform.io/providers/cockroachdb/cockroach/latest/docs/resources/api_key)
  resource was added.

- The [cockroach_service_account](https://registry.terraform.io/providers/cockroachdb/cockroach/latest/docs/resources/service_account)
  resource was added.

- Added `delete_protection` to the Cluster resource and data source. When set
  to true, attempts to delete the cluster will fail. Set to false to disable
  delete protection.

## [1.5.0] - 2024-04-26

- No changes.

## [1.4.1] - 2024-04-04

## Added

- Added `private_endpoint_connection` examples for AWS, Azure, GCP.

### Fixed

- Added any missing examples for data sources, resources and imports.

## [1.4.0] - 2024-03-22

### Added

- The
  [cockroach_folder](https://registry.terraform.io/providers/cockroachdb/cockroach/latest/docs/data-sources/folder)
  data source was added.

- The `user_role_grant` resource was added to allow management of a single role
  grant.  This resource will not affect other role grants. See
  [user_role_grants](https://registry.terraform.io/providers/cockroachdb/cockroach/latest/docs/resources/user_role_grant)
  for more information.

## [1.3.2] - 2024-03-15

### Changed

- The `private_endpoint_connection` resource can now be used to create private
  endpoint connections on every supported cloud-provider and cluster type,
  except Serverless clusters on Azure as that configuration is not yet
  available.

- Migrated the testing framework to
  https://github.com/hashicorp/terraform-plugin-testing.

- The `private_endpoint_services` resource can now be used to create private
  endpoint services on every supported cloud provider.

- Use CockroachDB v23.1 and v23.2 in tests.

### Fixed

- The `private_endpoint_services` resource could be created without populating
  the state file with the service information.

- Renamed example files to the correct name so they are automatically included
  in the docs.

## Added

- Allow the logging of requests to the cloud SDK by setting either TF_LOG or
  TF_LOG_PROVIDER envvars to either DEBUG or TRACE.

## [1.3.1] - 2023-12-01

### Fixed

- Fixed a nil pointer exception which could occur while retrying a certain
  class of api failures.
- Fixed a bug where the `log_export_config` would sometimes fail to detect changes to
  the group level `redact` field due to it being declared as a `computed` field.

## [1.3.0] - 2023-09-14

### Added

- New api_oidc_config resource allows users to configure an external JWT signer for API tokens.
  JWT API tokens are in [limited access](https://www.cockroachlabs.com/docs/v23.1/cockroachdb-feature-availability).

## [1.2.0] - 2023-08-29

### Added

- New cockroach_private_endpoint_connection resource allows users to configure
  trusted owner entries for private endpoints.

## [1.1.0] - 2023-08-15

### Added

- New folder resource and the new `parent_id` for clusters support users managing nested resources.
Folders is in [limited access](https://www.cockroachlabs.com/docs/v23.1/cockroachdb-feature-availability).

## [1.0.0] - 2023-08-10

### Notes

- The CockroachDB Cloud Terraform Provider is now generally available with semantic versioning compatibility promises.

### Changed

- connection_params field on the connection_string data source is now an object instead of a string map.

### Fixed

- Fixed an issue where changing `num_virtual_cpus` on a `cockroach_cluster` resource would fail to scale the cluster
  and would result in an inconsistent state error.
- Added validation to prevent multiple serverless regions from being marked as "primary", which could result in an
  inconsistent state error.
- Fixed "not a valid value" errors that occurred when reading recently added enum values, such as cluster status.

## [0.7.0] - 2023-07-13

### Added

- New cockroach_version_deferral resource allows users to defer automated minor version
  upgrades by a fix 60-day interval.
- Allowlists and AWS PrivateLink services are now supported for serverless clusters. PrivateLink for serverless clusters
  is in [limited access](https://www.cockroachlabs.com/docs/v23.1/cockroachdb-feature-availability).

### Fixed

- Fixed an issue where the provider could crash when importing a serverless cluster.
- Fixed an issue where usage limits weren't reported properly in cockroach_cluster data sources.

## [0.6.0] - 2023-06-21

### Added

- New cockroach_maintenance_window resource allows users to define a maintenance window in which dedicated clusters will
  apply patch updates.

### Changed

- Read operations are now automatically retried if the response is a 500-level error.

### Fixed

- Reading SQL User, IP Allowlist, Role Grant, and Database resources no longer results in an error if their
  pagination index is outside the default limit.
- Regions can no longer be marked as primary in dedicated clusters. Currently, primary regions are a serverless-only
  concept and attempting to set a dedicated region as primary would result in an inconsistent state error.
- Metric Export and Log Export resources now wait for pending cluster updates to finish before attempting Create and
  Update operations.

## [0.5.0] - 2023-05-12

### Added

- Updated Cockroach Cloud SDK to version 1.1.0 which incorporates Limited Access Features. Notably the ability to pass
  AZURE as a cloud provider is now possible.

### Fixed

- Updated cockroach_dedicated_cluster workflow example in the README to use the
current var names and add required values that were previously missing.
