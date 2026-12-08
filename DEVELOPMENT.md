# Developing `terraform-provider-cockroach`

## Installation

1. In a terminal clone the `terraform-provider-cockroach` repository:

    ~~~ shell
    git clone https://github.com/cockroachdb/terraform-provider-cockroach.git
    ~~~

1. Navigate to the `terraform-provider-cockroach` directory.

    ~~~ shell
    cd terraform-provider-cockroach
    ~~~

1. Build the binary and copy it to your path.

    ~~~ shell
    make install
    ~~~

## Environment Variables

To override the hostname of the cockroach cloud api server used by the
terraform provider

~~~shell
# no trailing slash!
export COCKROACH_SERVER=https://apiserver.com
~~~

## Regenerating Docs

Documentation is generated based on the `Description` and `MarkdownDescription` fields in the schemas.

~~~shell
make generate
~~~

# Contributor Guide

## Suggested Reading

- [Providers](https://developer.hashicorp.com/terraform/language/providers)
- [Provider Framework](https://developer.hashicorp.com/terraform/plugin/framework)
- [Debugging](https://developer.hashicorp.com/terraform/plugin/debugging)
- [Testing](https://developer.hashicorp.com/terraform/plugin/testing)
- [Best practice design principles](https://developer.hashicorp.com/terraform/plugin/best-practices/hashicorp-provider-design-principles)

## Provider Philosophy

In a nutshell, a Terraform provider tells Terraform how to manage external resources and read from data sources.
Terraform users specify their desired state of the world in one or more [config files](https://developer.hashicorp.com/terraform/language/syntax/configuration).
Terraform then uses the appropriate providers to read the actual state of the world and attempts to use CRUD operations
to make the state match the plan.

## Editor Support

VSCode has a
[Terraform extension](https://marketplace.visualstudio.com/items?itemName=HashiCorp.terraform)
written by Hashicorp which I recommend.

Goland appears to also have an
[extension](https://plugins.jetbrains.com/plugin/7808-terraform-and-hcl)
although it has poor reviews.

## Debugging (VSCode)

Using a debugger to run the provider is fairly straightforward.  You can set up
a launch configuration like so:

    {
        "name": "Debug Terraform Provider",
        "type": "go",
        "request": "launch",
        "mode": "debug",
        "program": "${workspaceFolder}",
        "env": {
            "COCKROACH_SERVER": "https://apiserver.com",
            "TF_LOG_PROVIDER": "DEBUG",
        },
        "args": [
            "-debug",
        ]
    }

One caveat to be aware of while running the provider in a debugger is that the
provider needs to have access to the required environment variables.  They are
not passed through the cli. Note the setting of the COCKROACH_SERVER
var above.

You can additionally set the apikey within the provider block of the hcl that's
being executed.  For example:

    provider "cockroach" {
        apikey="myabikey123123123"
    }

After starting the provider debug process, a TF_REATTACH_PROVIDERS env
var execution line will be printed to the DEBUG CONSOLE tab. Export that variable in your shell. For example:

    export TF_REATTACH_PROVIDERS='{"registry.terraform.io/cockroachdb/cockroach":{"Protocol":"grpc","ProtocolVersion":6,"Pid":33120,"Test":true,"Addr":{"Network":"unix","String":"/var/folders/vy/ydj1pzwj42bg32lxy4dd49lh0000gq/T/plugin3119263782"}}}'

At this point you should be able to use the terraform CLI as normal.

### Asynchronous Operations

Terraform operations need to be fully blocking. We can't spin up a dedicated cluster and immediately declare the
resource as created, because that would signal to Terraform that it's ok to start creating dependent resources. Usually,
this means API polling. There are some good examples of how to do this in the cluster and CMEK resources.

## Testing

We have two types of required tests for each resource and data source: Integration tests and acceptance tests. Both
typically call into a shared test method where we specify a series of configs and checks for each step, then run them
with the Terraform acceptance testing framework. The difference is that the integration tests use a mocked API client
library, while the acceptance tests are live and create real resources. The integration test wrapper needs to set
expected mock calls before calling that common method.

Integration and unit tests are run on every commit, while acceptance tests are only automatically run during the release
process. Unit tests are great, but rare since TF provider methods don't usually contain complex business logic.

**It's generally a good idea to run acceptance tests affected by your change manually before submitting a PR.** If
you're using GoLand, you can run them individually, setting `TF_ACC=1` and setting `COCKROACH_SERVER` and
`COCKROACH_API_KEY` to appropriate values. Please ensure the service account associated with the provided
`COCKROACH_API_KEY` has the necessary role/permissions (Org Admin, Billing Coordinator, Cluster Admin, Folder Admin) to
run the tests.

Getting the mock calls right for integration tests can be challenging. You may be surprised at how many read calls are
issued at each stage. Some optional logging has been enabled which can help
with this.  Enable it by setting the env var `TRACE_API_CALLS=1`. If you first
run an acceptance test that performs the real operations, ie `TF_ACC=1
TRACE_API_CALLS=1`, you can then use this record to determine the mock calls.

example output:

    CC API Call: CreateServiceAccount (github.com/cockroachdb/terraform-provider-cockroach/internal/provider.(*serviceAccountResource).Create)
    CC API Call: GetServiceAccount (github.com/cockroachdb/terraform-provider-cockroach/internal/provider.testServiceAccountResource.testServiceAccountExists.func4)
    CC API Call: GetServiceAccount (github.com/cockroachdb/terraform-provider-cockroach/internal/provider.(*serviceAccountResource).Read)
    CC API Call: GetServiceAccount (github.com/cockroachdb/terraform-provider-cockroach/internal/provider.(*serviceAccountResource).Read)

Tests should generally cover all of a resource's CRUD operations, plus `import`. That generally means at least three
test steps. Data sources can either have their own simple test method or, if convenient, be dropped into an existing
resource test.

There are currently no permanent fixtures for acceptance tests to use. Each test needs to create the resources it
depends on. Prefer using serverless clusters in tests when possible, since they're way quicker to create.

Tests that create GCP clusters get their regions from `testRegion`, `testSecondRegion` and `testThirdRegion` in
`internal/provider/utils_test.go`. The defaults are `us-east1`, `us-east4` and `us-west1`, and each can be overridden
with the matching env var (`COCKROACH_TEST_REGION`, `COCKROACH_TEST_SECOND_REGION`, `COCKROACH_TEST_THIRD_REGION`) when
a region runs short on capacity. New tests should use these instead of hardcoding a region.

Note that `us-east4` and `us-west1` are only available to Advanced clusters, so `testSecondRegion` and
`testThirdRegion` can't be used in a Basic or Standard config. GCP serverless is limited to a short list of regions;
`GET /api/v1/clusters/available-regions?provider=GCP&serverless=true` returns the current one.

A few acceptance tests (`TestAccStandardEditionClusterResource`,
`TestAccMissionCriticalEditionClusterResource`) create real `edition`
(STANDARD / MISSION_CRITICAL) clusters, which are only accepted by an organization that has Cockroach Continuum
enabled. These tests read `COCKROACH_CONTINUUM_API_KEY` and authenticate with it through a dedicated provider factory
(`continuumProviderFactories` in `internal/provider/provider_test.go`) rather than the `COCKROACH_API_KEY` the rest of
the suite uses, so the Continuum org stays isolated even when tests run in parallel. The tests skip cleanly when the key
is unset. The key belongs to the `Cloud API Terraform Testing - Continuum` org (ID
`959e7472-db19-469f-bb9e-0cdf25ee25e9`, label `org-3bsq8`); like `COCKROACH_API_KEY`, its service account needs the Org
Admin, Billing Coordinator, Cluster Admin, and Folder Admin roles. CI passes it from the `COCKROACH_CONTINUUM_API_KEY`
secret.

### OTLP metric export acceptance test

`TestAccMetricExportOTLPConfigResource` creates an AWS dedicated cluster and
exports its metrics to CloudWatch using OTLP. The test organization must have
access to the limited-access OTLP metric export API. In addition to
`COCKROACH_API_KEY`, configure:

- `COCKROACH_OTLP_METRICS_ROLE_ARN`: an existing IAM role whose trust policy
  allows the cluster's AWS account to assume it, and whose permissions grant
  `cloudwatch:PutMetricData` (required).
- `COCKROACH_OTLP_METRICS_TARGET_REGION`: an AWS region supporting CloudWatch
  OTLP ingestion and PromQL (defaults to `us-east-1`). The cluster is created in
  this region so both the default destination and explicit destination are valid.
- `COCKROACH_OTLP_METRICS_EXTERNAL_ID`: the external ID required by the role's
  trust policy, if any.

The test does not provision or update AWS IAM resources. The AWS account assigned
to a newly created cluster can vary between runs, so a fixed role ARN alone does
not ensure access: the role's trust policy must allow the actual cluster account.
The acceptance workflows do not configure this role, so the live OTLP test is
not automatically exercised in CI. Its mocked counterpart runs in regular PR
checks.

```shell
TF_ACC=1 go test ./internal/provider -run '^TestAccMetricExportOTLPConfigResource$' -v -timeout 120m
```

The test exercises create, update, import, removing an optional destination
region, and delete. It skips when the role is not configured. It creates real
resources and incurs cloud charges. The mocked counterpart runs with
`go test ./internal/provider -run '^TestIntegrationMetricExportOTLPConfigResource$'`
without creating cloud resources.

### Service account IP allowlist acceptance test

`TestAccServiceAccountAllowlistEntryResource` creates a service account and
manages `cockroach_service_account_allow_list_entry` entries on it. The
organization of `COCKROACH_API_KEY` must have the service account IP allowlist
feature enabled, so the test also needs `COCKROACH_SA_IP_ALLOWLIST_ENABLED` set
to any non-empty value and skips without it. The acceptance workflows do not set
it, so CI does not run this test; its mocked counterparts run in regular PR
checks.

```shell
TF_ACC=1 COCKROACH_SA_IP_ALLOWLIST_ENABLED=1 go test ./internal/provider -run '^TestAccServiceAccountAllowlistEntryResource$' -v
```

The entries go on the new service account, not the one `COCKROACH_API_KEY`
belongs to, so the test cannot lock its own credentials out. It creates no
clusters.

## Releasing

The release process is documented in [RELEASE.md](RELEASE.md).

## FAQs
**Q: What's the difference between the plan and the config in create/update requests?**

A: The config is the raw set of attributes that are explicitly set in the user's config file(s). Terraform takes this
config and uses it to generate a plan, sometimes using something called a plan modifier. It's technically more correct
to use the plan in most cases, but as of this writing, we make fairly light and simple use of plan modifiers, and the
config is generally easier to work with since you only need to check for `Null`, not `Unknown`.

**Q: When and why do we need both a TF resource and data source for the same CC resource?**

A: Sometimes a preexisting CC resource is valuable as a source of data that other resources rely on, but users might not
want to use Terraform to manage it. An obvious example would be a single production cluster environment. Users may want
to manage users and network configuration in Terraform, and simply read the cluster's ID or AWS account ID without
importing it as a resource.

## Questions?

If you're a CRL employee, feel free to reach out to the Console team or hop into #_cc-terraform.

If you're an external contributor, first of all, thank you! The best way to contact us is with a GitHub issue. Any and
all feedback is welcome.
