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

We have two types of tests for each resource and data source: Integration tests and acceptance tests. Both
typically call into a shared test method where we specify a series of configs and checks for each step, then run them
with the Terraform acceptance testing framework. The difference is that the integration tests use a mocked API client
library, while the acceptance tests are live and create real resources. The integration test wrapper needs to set
expected mock calls before calling that common method.

Integration and unit tests are run on every commit, along with the acceptance tests that have a recording (see
[Recorded acceptance tests](#recorded-acceptance-tests)). A live acceptance run against the real API is only
automatic during the release process. Unit tests are great, but rare since TF provider methods don't usually
contain complex business logic.

A recorded acceptance test and an integration test that walk the same happy path assert close to the same
thing, so new work doesn't need both. Write the acceptance test, record it, and add an integration test for
what a recording can't hold: API errors, retries, timeouts, and anything else the live API won't produce on
request. No recording has a 5xx in it and none can, since the server has to be willing to send one.

**Run the acceptance tests your change affects before submitting a PR.** Recorded tests replay on every
commit, so a change that doesn't alter the provider's API traffic needs nothing extra from you. A replay only
proves the provider still sends the requests its recording captured and still handles those responses, so it
can't cover a change in what the provider asks the API for, or in how the API answers. Those need a live run.

A change that alters the provider's requests shows up as a replay failure on a mismatched body. Fixing it
means re-recording the affected tests, which is itself the live run, and the updated recording belongs in the
PR. To run a single test, pass its name as a `-run` regex: `make testreplay RUN='^TestAccFoo$'` replays it and
`make go-test-record RUN='^TestAccFoo$'` re-records it. Running one live instead, from the command line or an
IDE, needs `COCKROACH_TEST_RECORDING=live`, `TF_ACC=1`, `COCKROACH_SERVER` and `COCKROACH_API_KEY`. Please
ensure the service account associated with the provided `COCKROACH_API_KEY` has the necessary role/permissions
(Org Admin, Billing Coordinator, Cluster Admin, Folder Admin) to run the tests.

Getting the mock calls right for integration tests can be challenging. You may be surprised at how many read calls are
issued at each stage. Some optional logging has been enabled which can help
with this.  Enable it by setting the env var `TRACE_API_CALLS=1`. Running the matching acceptance test with
`TRACE_API_CALLS=1` prints the sequence of calls, which you can then turn into mock expectations. A replay prints the
same sequence as a live run, so this needs no credentials once the test has a recording.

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
`TestAccMissionCriticalEditionClusterResource`, `TestAccHostClusterResource`) create real `edition`
(STANDARD / MISSION_CRITICAL) clusters, which are only accepted by an organization that has Cockroach Continuum
enabled. These tests read `COCKROACH_CONTINUUM_API_KEY` and authenticate with it through a dedicated provider factory
(`continuumProviderFactories` in `internal/provider/provider_test.go`) rather than the `COCKROACH_API_KEY` the rest of
the suite uses, so the Continuum org stays isolated even when tests run in parallel. They are recorded, so replay
needs no key; recording one fails fast if the key is unset, and live mode skips. The key belongs to the
`Cloud API Terraform Testing - Continuum` org (ID `959e7472-db19-469f-bb9e-0cdf25ee25e9`, label `org-3bsq8`); like
`COCKROACH_API_KEY`, its service account needs the Org Admin, Billing Coordinator, Cluster Admin, and Folder Admin
roles. CI passes it from the `COCKROACH_CONTINUUM_API_KEY` secret.

A check that reads one of these clusters back outside the provider must get its service from `testClusterService`,
which returns the Continuum provider's own service for clusters that provider created. The shared `cl` authenticates
with `COCKROACH_API_KEY` and cannot see them.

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
COCKROACH_TEST_RECORDING=live TF_ACC=1 go test ./internal/provider -run '^TestAccMetricExportOTLPConfigResource$' -v -timeout 120m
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

### Cluster TLS policy acceptance test

`TestAccClusterWithSecuritySettings` sets `security_settings.tls_policy` on an
Advanced cluster. Setting `TLS_1_3_ONLY` needs the cluster TLS policy feature
flag on the organization of `COCKROACH_API_KEY` and a CockroachDB version that
supports it, which a new cluster on the latest version meets. A live or record
run therefore skips unless `COCKROACH_TLS_POLICY_ENABLED` is set to any
non-empty value. The acceptance workflows do not set it, so they skip the live
test; its recording replays in regular PR checks without the flag. To record it
again, use an organization with the flag:

```shell
COCKROACH_TLS_POLICY_ENABLED=1 make go-test-record RUN='^TestAccClusterWithSecuritySettings$'
```

The test creates one cluster and restarts it twice.

### Recorded acceptance tests

Acceptance tests that start with `accTestSetup(t)` instead of `t.Parallel()` can run from a recording of
their API traffic, which takes seconds instead of the minutes or hours a live run spends waiting on clusters.
Replaying is the default, so `make test` and a bare `go test ./...` run the recordings with no credentials and
no `TF_ACC`. The `COCKROACH_TEST_RECORDING` env var selects another mode:

- Unset or `replay`: the test is served from its recording and never calls the API. `make testreplay` runs only
  the acceptance tests, and `RUN` narrows them with a `go test -run` regex.
- `record`: the test runs live and sequentially, and if it passes, its traffic is saved to
  `internal/provider/testdata/recordings/<TestName>.json`. Run it with
  `make go-test-record RUN='^TestAccFoo$'`. It needs `COCKROACH_API_KEY` and creates real resources.
- `live`: the test runs against the real API in parallel, with no recording. This is what `make testacc` sets,
  so the release acceptance run still exercises the API.

Every acceptance test has to call `accTestSetup(t)`. Two lists in `recorder_helpers_test.go` cover the ones
that can't be replayed yet:

- `pendingRecordings` holds converted tests that have no recording yet. A replay skips them and prints how
  many it skipped. Recording one means deleting its line, and the list is meant to reach zero.
- `unrecordedAccTests` holds tests blocked on something outside the repo, such as an AWS fixture or an
  organization setting, each with its reason.

A test in neither list that has no recording fails, so the suite can't quietly stop covering anything.

Adding an acceptance test means recording it. Write the test with `accTestSetup(t)` as its first line, run it
live once with `make go-test-record RUN='^TestAccFoo$'` against the environment you point `COCKROACH_SERVER`
and `COCKROACH_API_KEY` at, and commit the recording with the test. Until the recording exists the test fails
instead of skipping, so the two can't get separated. Editing a test's config changes the requests it sends,
which makes replay fail on the mismatch; re-record it the same way and review the diff.

Without an API key for a test organization, record through the **Record Acceptance Test** workflow instead.
Dispatch it from your branch with a single test name and download the recording from the run's artifact. It
supplies the keys for both production test organizations, and the test picks the one it needs, so there's
nothing to choose. Recordings made this way are no different from local ones, so the artifact goes straight
into `internal/provider/testdata/recordings/`.

Replay matches each request by method, path and query. Reads (`GET`) are served in the order they were
recorded, and the last response keeps being served once they run out. Mutations also have to match the
recorded JSON body, but can arrive in any order. Identical consecutive responses are stored once with a
`count`, and replay retries poll loops without sleeping. A recording stores the seed for
`GenerateRandomString`, the time returned by `testNow()`, and the test regions, so a replay sends the same
names and times as the recording. Use `testNow()` instead of `time.Now()` for any time that ends up in a
config. Values of the `password`, `secret`, `api_key`, `azure_client_secret`, `azure_shared_key` and
`external_id` fields are redacted, as is every value nested under `otlp_headers`. Any `TF_VAR_*` environment
variable set when a test runs is also redacted if its value shows up in the recording. The `Authorization`
header is never stored.

**Read a new recording before you commit it.** This repository is public, and so are workflow run logs and
artifacts, so a recording is published either way. Redaction matches those field names exactly, so a
credential that the API returns under some other name is written out in full. Saving does refuse outright if
the file contains the value of `COCKROACH_API_KEY`, `COCKROACH_API_JWT` or `COCKROACH_CONTINUUM_API_KEY`, but
that catches only the keys you supplied, not anything the API generated. A test covering a resource with a new
credential field needs that field added to `redactedFields` in `recorder_test.go`. Mark the matching provider
schema attribute `Sensitive` as well, which is what keeps it out of the plan and state the test framework
prints on failure.

When a recording is saved, every UUID is replaced with a stable fake such as
`00000000-0000-4000-8000-000000000001`, numbered by first appearance, and cloud account identifiers such as
`account_id` and `gcp_auth_principal` become placeholders like `account-id-1`. Re-recording a test reuses the
seed of its existing recording, so the test creates resources with the same names. Together these keep a
re-recorded diff down to the lines that actually changed, and keep the test org's IDs out of the repo. Replay
still matches because every ID the provider sends came from a response that was rewritten the same way. UUIDs
starting with `00000000-0000-0000-0000-`, like `notFoundResourceId`, are left as they are, so tests can write
them into configs. Any other real UUID written into a config won't match its fake, so a test that does that
can't be recorded as-is.

Re-recording also keeps the hostnames, timestamps and `cockroach_version` values the previous recording had,
rather than writing the ones this run happened to get. The server picks these fresh every time, so without
this a re-record rewrites hundreds of lines that mean the same thing as before, and the one line that changed
for a real reason is lost in them. A value is only reused when both recordings agree on what it refers to: a
hostname needs the same labels apart from the suffix the server appends, a version needs the same series, and
a field's timestamps need the same count. Anything else is written fresh, and the test logs why. Values the
provider sends are never touched, since replay matches requests on them.

Poll counts churn the same way, but they can't be reused on sight: the `count` on a recorded read decides how
many requests see that response before replay moves to the next one, so a different count can send the
provider down a different path. `make go-test-record` therefore ends by running `make reuse-recorded-counts`
(`tools/reusecounts`), which replays each changed recording twice, once with the counts this run produced and
once with the counts the committed recording had, and keeps the previous counts only when both runs pass and
cover the same lines. Passing is not enough on its own: a read can be consumed by either of two polling
loops, and a count that hands it to the wrong one still satisfies every assertion while leaving a branch
untested. Run `make reuse-recorded-counts` by hand if a record run failed partway through.

Re-record a test whenever replay reports a request the recording doesn't have, which usually means the
provider now sends a different request. A recording can't catch changes in API behavior, so live runs are
still needed before a release.

Separately, re-record the whole suite about once a year with `make go-test-record-fresh`, which writes those
values fresh instead of reusing them. Replay keeps passing without it, so nothing forces the issue, but each
recording drifts from what the API now returns: server versions, response fields the provider ignores,
generated DNS names. A yearly sweep bounds how stale the suite is and keeps that drift out of the diffs for
unrelated changes, where
it hides the real edit.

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
