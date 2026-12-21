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
	cryptorand "crypto/rand"
	"math/big"
	"net/http"
	"os"
	"sync"
	"testing"

	"github.com/cockroachdb/cockroach-cloud-sdk-go/v12/pkg/client"
	mock_client "github.com/cockroachdb/terraform-provider-cockroach/mock"
	"github.com/golang/mock/gomock"
	tf_provider "github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/stretchr/testify/require"
)

var testAccProvider tf_provider.Provider
var cl *client.Client

func init() {
	apiKey := os.Getenv(CockroachAPIKey)
	apiJWT := os.Getenv(CockroachAPIJWT)

	cfg := getClientConfiguration(apiKey, apiJWT, "test", "")
	cfg.HTTPClient = &http.Client{Transport: recorderTransport{inner: http.DefaultTransport}}

	cl = client.NewClient(cfg)
	testAccProvider = New("test")()
	installRecordingHooks()
}

// testAccProtoV6ProviderFactories are used to instantiate a provider during
// acceptance testing. The factory function will be invoked for every Terraform
// CLI command executed to create a provider server to which the CLI can
// reattach.
var testAccProtoV6ProviderFactories = map[string]func() (tfprotov6.ProviderServer, error){
	"cockroach": providerserver.NewProtocol6WithError(New("test")()),
}

func testAccPreCheck(t *testing.T) {
	requireRecorderActive(t)
	if os.Getenv(CockroachAPIKey) == "" && os.Getenv(CockroachAPIJWT) == "" {
		t.Fatalf(
			"%s or %s must be set for acceptance testing",
			CockroachAPIKey,
			CockroachAPIJWT,
		)
	}
}

func testAccContinuumPreCheck(t *testing.T) {
	requireRecorderActive(t)
	if continuumAPIKey() == "" {
		if recordingMode() == recordingModeRecord {
			t.Fatalf("%s must be set to record Continuum acceptance tests", cockroachContinuumAPIKey)
		}
		t.Skipf("%s must be set to run Continuum acceptance tests", cockroachContinuumAPIKey)
	}
}

// continuumAPIKey returns the key for the Continuum test org, or a placeholder
// when replaying, where the recording stands in for the API.
func continuumAPIKey() string {
	if key := os.Getenv(cockroachContinuumAPIKey); key != "" {
		return key
	}
	if replaying() {
		return "replay"
	}
	return ""
}

// continuumProvider authenticates against a Continuum-enabled org using a fixed
// API key. Each continuumProviderFactories call builds its own instance, so a
// parallel Continuum test can't leak its credential into a sibling test's
// provider the way sharing testAccProtoV6ProviderFactories would.
type continuumProvider struct {
	*provider
	apiKey string
}

func (p *continuumProvider) Configure(
	ctx context.Context, req tf_provider.ConfigureRequest, resp *tf_provider.ConfigureResponse,
) {
	// Inject the key into the config rather than the HCL so it never lands in
	// the config file the test framework writes to disk.
	var attrs map[string]tftypes.Value
	if err := req.Config.Raw.As(&attrs); err != nil {
		resp.Diagnostics.AddError("continuum test provider", err.Error())
		return
	}
	attrs["apikey"] = tftypes.NewValue(tftypes.String, p.apiKey)
	req.Config.Raw = tftypes.NewValue(req.Config.Raw.Type(), attrs)
	p.provider.Configure(ctx, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	p.service = &continuumService{Service: p.service}
}

// continuumService notes every cluster it creates, so that testClusterService
// can hand a check the credentials the cluster was created with.
type continuumService struct {
	client.Service
}

func (s *continuumService) CreateCluster(
	ctx context.Context, req *client.CreateClusterRequest,
) (*client.Cluster, *http.Response, error) {
	cluster, httpResp, err := s.Service.CreateCluster(ctx, req)
	if cluster != nil {
		continuumClusters.Store(cluster.Id, s.Service)
	}
	return cluster, httpResp, err
}

// continuumClusters maps a cluster ID to the service that created it.
var continuumClusters sync.Map

// testClusterService returns a service that can read the given cluster. A check
// runs outside the provider, so it can't reuse the provider's own service; the
// shared cl authenticates with COCKROACH_API_KEY, which can't see clusters a
// Continuum test created in the Continuum org.
func testClusterService(clusterID string) client.Service {
	if svc, ok := continuumClusters.Load(clusterID); ok {
		return svc.(client.Service)
	}
	return NewService(cl)
}

func continuumProviderFactories() map[string]func() (tfprotov6.ProviderServer, error) {
	p := &continuumProvider{
		provider: New("test")().(*provider),
		apiKey:   continuumAPIKey(),
	}
	return map[string]func() (tfprotov6.ProviderServer, error){
		"cockroach": providerserver.NewProtocol6WithError(p),
	}
}

func TestUserAgent(t *testing.T) {
	require.Equal(t,
		"terraform-provider-cockroach/1.22.0 terraform/1.9.5",
		userAgent("1.22.0", "1.9.5"),
	)
	require.Equal(t,
		"terraform-provider-cockroach/dev",
		userAgent("dev", ""),
	)
}

func TestClientConfigurationSetsCcClientHeader(t *testing.T) {
	cfg := getClientConfiguration("key", "", "1.22.0", "1.9.5")
	require.Equal(t, "terraform", cfg.DefaultHeader["Cc-Client"])
}

// TestContinuumClusterServiceRouting pins the behaviour replay can't check:
// recordings store no headers, so only the choice of service, not the key it
// sends, is observable offline.
func TestContinuumClusterServiceRouting(t *testing.T) {
	const continuumClusterID = "00000000-0000-4000-8000-0000000000c1"
	const otherClusterID = "00000000-0000-4000-8000-0000000000c2"

	ctrl := gomock.NewController(t)
	continuumSvc := mock_client.NewMockService(ctrl)
	continuumSvc.EXPECT().
		CreateCluster(gomock.Any(), gomock.Any()).
		Return(&client.Cluster{Id: continuumClusterID}, nil, nil)

	ctx := context.Background()
	p := &continuumProvider{provider: New("test")().(*provider), apiKey: "continuum-key"}
	var resp tf_provider.ConfigureResponse
	func() {
		defer HookGlobal(&NewService, func(*client.Client) client.Service { return continuumSvc })()
		p.Configure(ctx, tf_provider.ConfigureRequest{Config: nullProviderConfig(ctx, t, p.provider)}, &resp)
	}()
	require.False(t, resp.Diagnostics.HasError(), resp.Diagnostics.Errors())

	_, _, err := p.service.CreateCluster(ctx, &client.CreateClusterRequest{})
	require.NoError(t, err)
	t.Cleanup(func() { continuumClusters.Delete(continuumClusterID) })

	require.Same(t, continuumSvc, testClusterService(continuumClusterID))
	require.NotSame(t, continuumSvc, testClusterService(otherClusterID))
}

// nullProviderConfig builds a provider config with every attribute null, which
// is what Terraform passes for an empty provider block.
func nullProviderConfig(ctx context.Context, t *testing.T, p *provider) tfsdk.Config {
	t.Helper()
	var schemaResp tf_provider.SchemaResponse
	p.Schema(ctx, tf_provider.SchemaRequest{}, &schemaResp)
	objType, ok := schemaResp.Schema.Type().TerraformType(ctx).(tftypes.Object)
	require.True(t, ok)

	attrs := make(map[string]tftypes.Value, len(objType.AttributeTypes))
	for name, attrType := range objType.AttributeTypes {
		attrs[name] = tftypes.NewValue(attrType, nil)
	}
	return tfsdk.Config{Schema: schemaResp.Schema, Raw: tftypes.NewValue(objType, attrs)}
}

// GenerateRandomString returns n random lowercase letters. While a test is
// recording or replaying, the letters come from the recording's seed.
func GenerateRandomString(n int) string {
	if r := currentRecorder(); r != nil {
		return r.randomString(n)
	}
	letters := "abcdefghijklmnopqrstuvwxyz"
	letterRunes := []rune(letters)
	b := make([]rune, n)
	for i := range b {
		randNum, _ := cryptorand.Int(cryptorand.Reader, big.NewInt(int64(len(letterRunes))))
		b[i] = letterRunes[randNum.Int64()]
	}
	return string(b)
}
