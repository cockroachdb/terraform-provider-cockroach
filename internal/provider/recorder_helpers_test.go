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
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

const (
	// recordingModeEnvVar selects how acceptance tests that call
	// accTestSetup talk to the API. Unset means replay.
	recordingModeEnvVar = "COCKROACH_TEST_RECORDING"
	// recordingModeLive runs against the real API without recording.
	recordingModeLive = "live"
	// recordingModeRecord runs against the real API and saves the traffic.
	recordingModeRecord = "record"
	// recordingModeReplay serves the saved traffic and never calls the API.
	recordingModeReplay = "replay"

	recordingsDir = "testdata/recordings"
)

// pinnedTestVars are package vars that are read from the environment, so they
// are saved with a recording and restored on replay.
var pinnedTestVars = map[string]*string{
	"testRegion":       &testRegion,
	"testSecondRegion": &testSecondRegion,
	"testThirdRegion":  &testThirdRegion,
}

var (
	activeRecorderMu sync.Mutex
	activeRecorder   *recorder
)

// consumedRecordings holds the path of every recording a replay loaded, so
// TestMain can report ones that no test asked for.
var consumedRecordings sync.Map

func TestMain(m *testing.M) {
	code := m.Run()
	if n := pendingSkips.Load(); n > 0 {
		fmt.Fprintf(os.Stderr, "%d acceptance tests skipped for lack of a recording; see pendingRecordings\n", n)
	}
	if code == 0 {
		if err := checkRecordingsConsumed(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 1
		}
	}
	os.Exit(code)
}

// checkRecordingsConsumed reports recordings that belong to no test, which is
// what a renamed or deleted test leaves behind. A narrowed run can't tell the
// difference between an orphan and a test it didn't select, so it's exempt.
func checkRecordingsConsumed() error {
	if !replaying() {
		return nil
	}
	for _, name := range []string{"test.run", "test.skip"} {
		if f := flag.Lookup(name); f != nil && f.Value.String() != "" {
			return nil
		}
	}
	entries, err := os.ReadDir(recordingsDir)
	if err != nil {
		return err
	}
	var orphans []string
	for _, e := range entries {
		path := filepath.Join(recordingsDir, e.Name())
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		if _, ok := consumedRecordings.Load(path); !ok {
			orphans = append(orphans, path)
		}
	}
	if len(orphans) == 0 {
		return nil
	}
	return fmt.Errorf("no test replayed these recordings; delete them or restore the tests:\n\t%s",
		strings.Join(orphans, "\n\t"))
}

func recordingMode() string {
	if mode := os.Getenv(recordingModeEnvVar); mode != "" {
		return mode
	}
	return recordingModeReplay
}

// replaying reports whether tests are served from recordings rather than the
// API, which means they need no credentials and no feature flags.
func replaying() bool {
	return recordingMode() == recordingModeReplay
}

// installRecordingHooks routes the provider's HTTP traffic through
// recorderTransport when a recording mode is set.
func installRecordingHooks() {
	switch mode := recordingMode(); mode {
	case recordingModeLive:
		return
	case recordingModeRecord:
	case recordingModeReplay:
		retryContext = replayRetryContext
	default:
		panic(fmt.Sprintf("%s must be %q, %q, %q or unset, got %q",
			recordingModeEnvVar, recordingModeLive, recordingModeRecord, recordingModeReplay, mode))
	}
	wrapTransport = func(rt http.RoundTripper) http.RoundTripper {
		return recorderTransport{inner: rt}
	}
}

func currentRecorder() *recorder {
	activeRecorderMu.Lock()
	defer activeRecorderMu.Unlock()
	return activeRecorder
}

func recordingPath(testName string) string {
	return filepath.Join(recordingsDir, strings.ReplaceAll(testName, "/", "__")+".json")
}

func rerecordCommand(testName string) string {
	return fmt.Sprintf("make go-test-record RUN='^%s$'", testName)
}

// accTestSetup must be the first call in an acceptance test that supports
// recording. In live mode it marks the test parallel. In record and replay
// mode the test runs sequentially, because the provider and API client are
// shared package globals and traffic can only be attributed to one test at a
// time.
func accTestSetup(t *testing.T) {
	t.Helper()
	mode := recordingMode()
	if mode == recordingModeLive {
		t.Parallel()
		return
	}
	if mode == recordingModeRecord && os.Getenv(resource.EnvTfAcc) == "" {
		t.Skipf("%s=%s requires %s to be set", recordingModeEnvVar, mode, resource.EnvTfAcc)
	}

	path := recordingPath(t.Name())
	var r *recorder
	if mode == recordingModeReplay {
		_, pending := pendingRecordings[t.Name()]
		_, statErr := os.Stat(path)
		switch {
		case errors.Is(statErr, fs.ErrNotExist) && pending:
			pendingSkips.Add(1)
			t.Skipf("%s has no recording yet; record it with: %s (no API keys? ask a maintainer to run the Record Acceptance Test workflow)",
				t.Name(), rerecordCommand(t.Name()))
		case errors.Is(statErr, fs.ErrNotExist):
			t.Fatalf("no recording at %s; create one with: %s (no API keys? ask a maintainer to run the Record Acceptance Test workflow)",
				path, rerecordCommand(t.Name()))
		case pending:
			t.Fatalf("%s has a recording, so remove it from pendingRecordings", t.Name())
		}
		var err error
		if r, err = newReplayingRecorder(t, path); err != nil {
			t.Fatal(err)
		}
		consumedRecordings.Store(path, struct{}{})
		// A replay calls no API, so it supplies what the test framework and the
		// provider would otherwise demand from the environment.
		t.Setenv(resource.EnvTfAcc, "1")
		if os.Getenv(CockroachAPIKey) == "" && os.Getenv(CockroachAPIJWT) == "" {
			t.Setenv(CockroachAPIKey, "replay")
		}
	} else {
		r = newRecordingRecorder(t, path)
	}

	activeRecorderMu.Lock()
	if activeRecorder != nil {
		other := activeRecorder.name
		activeRecorderMu.Unlock()
		t.Fatalf("%s is already recording; tests can't run in parallel with %s set", other, recordingModeEnvVar)
	}
	activeRecorder = r
	activeRecorderMu.Unlock()

	restoreVars := pinTestVars(r)
	t.Cleanup(func() {
		activeRecorderMu.Lock()
		activeRecorder = nil
		activeRecorderMu.Unlock()
		restoreVars()
		r.finish()
	})
}

// pendingRecordings lists converted acceptance tests that haven't been recorded
// yet, so a replay skips them rather than failing. Recording one means deleting
// its line, and the list is meant to reach zero. A converted test that is
// neither recorded nor listed fails, so the suite can't quietly shrink.
var pendingRecordings = map[string]struct{}{
	"TestAccAPIKeyResource":                               {},
	"TestAccBackupsDataSource":                            {},
	"TestAccBlackoutWindowDataSource":                     {},
	"TestAccBlackoutWindowResource":                       {},
	"TestAccClientCACertResource":                         {},
	"TestAccClusterCertDataSource":                        {},
	"TestAccClusterEditionNotEnabled":                     {},
	"TestAccClusterRestoreResource":                       {},
	"TestAccClusterRuntimeScanningResource":               {},
	"TestAccClusterWithBackupConfig":                      {},
	"TestAccClusterWithLabels":                            {},
	"TestAccClusterWithParentID":                          {},
	"TestAccClusterWithTimeouts":                          {},
	"TestAccConnectionStringDataSource":                   {},
	"TestAccDatabaseResource":                             {},
	"TestAccDedicatedAWSClusterS3VpcEndpointId":           {},
	"TestAccDedicatedAllowlistEntryResource":              {},
	"TestAccDedicatedClusterHeterogeneous":                {},
	"TestAccDedicatedClusterHomogeneousToHeterogeneous":   {},
	"TestAccDedicatedPrivateEndpointServicesResource":     {},
	"TestAccDedicatedPrivateEndpointTrustedOwnerResource": {},
	"TestAccEgressPrivateEndpointResource":                {},
	"TestAccFolderDataSource":                             {},
	"TestAccHostClusterResource":                          {},
	"TestAccJWTIssuerResource":                            {},
	"TestAccMaintenanceWindowResource":                    {},
	"TestAccMetricExportPrometheusConfigResource":         {},
	"TestAccMissionCriticalEditionClusterResource":        {},
	"TestAccMultiRegionServerlessClusterResource":         {},
	"TestAccOrganizationDataSource":                       {},
	"TestAccPhysicalReplicationStreamResource":            {},
	"TestAccRestoresDataSource":                           {},
	"TestAccRoleGrantResource":                            {},
	"TestAccRoleGrantResourceWithNewUser":                 {},
	"TestAccRoleGrantsResource":                           {},
	"TestAccServerlessAllowlistEntryResource":             {},
	"TestAccServerlessPrivateEndpointServicesResource":    {},
	"TestAccServerlessUpgradeType":                        {},
	"TestAccServerlessWithEmptyIpAllowlist":               {},
	"TestAccServiceAccountAllowlistEntryResource":         {},
	"TestAccServiceAccountResource":                       {},
	"TestAccStandardEditionClusterResource":               {},
	"TestAccVersionDeferralResource":                      {},
}

// pendingSkips counts the tests a run skipped for lack of a recording, so the
// number shows up once instead of only as scattered skip lines.
var pendingSkips atomic.Int64

// unrecordedAccTests maps an acceptance test to what stops it from having a
// recording. Every one of these is blocked on a fixture or an org setting
// rather than on anything in the harness, so the entry is a to-do: once the
// blocker clears, drop the entry, call accTestSetup and record the test.
//
// Every other TestAcc test has to call accTestSetup, so a new test can't
// quietly opt out of replay and leave a green build that ran nothing.
var unrecordedAccTests = map[string]string{
	"TestAccCMEKResource":                                "needs an AWS KMS key fixture, or the AWS provider wired into the test",
	"TestAccLogExportConfigResource":                     "needs an AWS S3 bucket fixture, or the AWS provider wired into the test",
	"TestAccMetricExportCloudWatchConfigResource":        "needs an AWS CloudWatch fixture, or the AWS provider wired into the test",
	"TestAccMetricExportDatadogConfigResource":           "needs a Datadog API key fixture",
	"TestAccMetricExportOTLPConfigResource":              "needs an AWS IAM role that trusts the test organization, plus OTLP access for the org",
	"TestAccDedicatedPrivateEndpointConnectionResource":  "needs an AWS VPC endpoint fixture, or the AWS provider wired into the test",
	"TestAccServerlessPrivateEndpointConnectionResource": "needs an AWS VPC endpoint fixture, or the AWS provider wired into the test",
	// No OTLP receiver is needed to record this: the API stores the endpoint
	// and never connects to it, so any well-formed https URL works. The
	// blocker is that the API rejects OTLP log export unless the cluster has
	// the customer log pipeline enabled, which staging doesn't give new
	// clusters, and this test creates its own cluster.
	"TestAccOTLPLogExportConfigResource": "needs TF_VAR_otlp_endpoint, plus OTLP log export enabled for the org and the cluster",
}

// skipUnrecordedAccTest skips a test that unrecordedAccTests says can't run
// yet, so the reason lives in one place and a test can't skip without one.
func skipUnrecordedAccTest(t *testing.T) {
	t.Helper()
	reason, ok := unrecordedAccTests[t.Name()]
	if !ok {
		t.Fatalf("%s skips as unrecorded but isn't listed in unrecordedAccTests", t.Name())
	}
	t.Skipf("%s has no recording: %s", t.Name(), reason)
}

// requireRecorderActive fails an acceptance test that didn't call
// accTestSetup, so it can neither run live unrecorded nor fail against the
// replay transport. Tests in unrecordedAccTests skip instead.
func requireRecorderActive(t *testing.T) {
	t.Helper()
	if recordingMode() == recordingModeLive || !strings.HasPrefix(t.Name(), "TestAcc") {
		return
	}
	reason, unrecorded := unrecordedAccTests[t.Name()]
	r := currentRecorder()
	if r != nil && r.t == t {
		if unrecorded {
			t.Fatalf("%s calls accTestSetup, so remove it from unrecordedAccTests", t.Name())
		}
		return
	}
	if unrecorded {
		t.Skipf("%s has no recording: %s", t.Name(), reason)
	}
	t.Fatalf("%s must call accTestSetup(t) before anything else so it can be recorded and replayed. "+
		"If it can't be, add it to unrecordedAccTests with a reason.", t.Name())
}

// acc test guard calls that satisfy TestEveryAccTestCallsSetup. A test that
// calls none of these runs unrecorded: in replay mode resource.Test skips it
// for lack of TF_ACC before PreCheck (and so before requireRecorderActive)
// ever runs, so forgetting one of these doesn't fail, it just skips quietly.
var accTestGuardCalls = map[string]bool{
	"accTestSetup":          true,
	"skipUnrecordedAccTest": true,
	"requireRecorderActive": true,
}

// TestEveryAccTestCallsSetup statically checks that every TestAcc* function
// calls an entry in accTestGuardCalls as a direct statement, not nested
// inside a condition or closure where it might never run. A nested call,
// such as one inside PreCheck, only executes once resource.Test has already
// decided to run the test, which in replay mode depends on accTestSetup
// having run first, so it can't be what makes the test safe. Unlike runtime
// checks like requireRecorderActive, this test doesn't go through
// resource.Test, so it always runs.
func TestEveryAccTestCallsSetup(t *testing.T) {
	paths, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, path := range paths {
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Body == nil || !strings.HasPrefix(fn.Name.Name, "TestAcc") {
				continue
			}
			called := false
			for _, stmt := range fn.Body.List {
				exprStmt, ok := stmt.(*ast.ExprStmt)
				if !ok {
					continue
				}
				call, ok := exprStmt.X.(*ast.CallExpr)
				if !ok {
					continue
				}
				if ident, ok := call.Fun.(*ast.Ident); ok && accTestGuardCalls[ident.Name] {
					called = true
					break
				}
			}
			if !called {
				t.Errorf("%s at %s:%d must call accTestSetup(t), skipUnrecordedAccTest(t) or requireRecorderActive(t) "+
					"as a top-level statement", fn.Name.Name, path, fset.Position(fn.Pos()).Line)
			}
		}
	}
}

// pinTestVars saves pinnedTestVars to a new recording, or restores them from
// a replayed one.
func pinTestVars(r *recorder) (restore func()) {
	orig := map[string]string{}
	for name, ptr := range pinnedTestVars {
		orig[name] = *ptr
		if !r.replay {
			r.rec.Vars[name] = *ptr
		} else if v, ok := r.rec.Vars[name]; ok {
			*ptr = v
		}
	}
	return func() {
		for name, ptr := range pinnedTestVars {
			*ptr = orig[name]
		}
	}
}

// testNow returns the current time, or the recording's time when one is
// active, so time-based test inputs match on replay.
func testNow() time.Time {
	if r := currentRecorder(); r != nil {
		return r.rec.Now
	}
	return time.Now()
}
