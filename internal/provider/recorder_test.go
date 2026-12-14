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
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/retry"
)

const (
	recordingVersion = 1
	redactedValue    = "REDACTED"

	// replayMaxRetries bounds retry loops during replay. Without it, a
	// recording that no longer matches the provider's polling would spin
	// until the operation's timeout, which can be hours.
	replayMaxRetries = 10_000
)

// redactedFields are JSON fields whose string values are never written to a
// recording. Matching compares redacted bodies, so replay doesn't depend on
// them either.
var redactedFields = map[string]bool{
	"api_key":             true,
	"azure_client_secret": true,
	"azure_shared_key":    true,
	"external_id":         true,
	"password":            true,
	"secret":              true,
}

// redactedParents are JSON fields whose values are maps of arbitrary,
// caller-chosen keys to secrets, such as HTTP header names to header values.
// Every string value nested under them is redacted regardless of the key
// name, since the key names aren't known in advance.
var redactedParents = map[string]bool{
	"otlp_headers": true,
}

// normalizedFields hold cloud account identifiers that aren't UUIDs. Their
// values are replaced everywhere in a recording, along with every UUID.
var normalizedFields = map[string]bool{
	"account_id":                        true,
	"aws_account_id":                    true,
	"egress_private_endpoint_principal": true,
	"gcp_auth_principal":                true,
}

// minNormalizedLength keeps short values from being replaced inside unrelated
// strings.
const minNormalizedLength = 6

// placeholderUUIDPrefix marks UUIDs the API never issues, such as the nil UUID
// or notFoundResourceId. Tests write these into configs, so they're kept
// as-is to keep matching the requests they produce.
const placeholderUUIDPrefix = "00000000-0000-0000-0000-"

var uuidPattern = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)

// recording is the on-disk format of a golden file.
type recording struct {
	Version int `json:"version"`
	// Seed drives GenerateRandomString, so a replay sends the same resource
	// names that were sent while recording.
	Seed uint64 `json:"seed"`
	// Now is the time returned by testNow.
	Now          time.Time         `json:"now"`
	Vars         map[string]string `json:"vars,omitempty"`
	Interactions []*interaction    `json:"interactions"`
}

// interaction is one recorded request and its response. Count is the number of
// identical consecutive exchanges for the same method, path and query, which
// keeps polling loops compact.
type interaction struct {
	Method       string          `json:"method"`
	Path         string          `json:"path"`
	Query        string          `json:"query,omitempty"`
	RequestBody  json.RawMessage `json:"request_body,omitempty"`
	RequestText  string          `json:"request_text,omitempty"`
	Status       int             `json:"status"`
	ContentType  string          `json:"content_type,omitempty"`
	ResponseBody json.RawMessage `json:"response_body,omitempty"`
	ResponseText string          `json:"response_text,omitempty"`
	Count        int             `json:"count"`
}

func (ix *interaction) key() string {
	return interactionKey(ix.Method, ix.Path, ix.Query)
}

func (ix *interaction) sameExchange(o *interaction) bool {
	return ix.key() == o.key() &&
		bytes.Equal(ix.RequestBody, o.RequestBody) &&
		ix.RequestText == o.RequestText &&
		ix.Status == o.Status &&
		ix.ContentType == o.ContentType &&
		bytes.Equal(ix.ResponseBody, o.ResponseBody) &&
		ix.ResponseText == o.ResponseText
}

func interactionKey(method, path, query string) string {
	if query == "" {
		return method + " " + path
	}
	return method + " " + path + "?" + query
}

type replayEntry struct {
	ix        *interaction
	remaining int
}

// recorder records API traffic to a golden file, or replays it from one.
type recorder struct {
	t      testing.TB
	name   string
	path   string
	replay bool

	mu  sync.Mutex
	rec recording
	rng *rand.Rand

	// lastByKey holds the most recent interaction per key while recording.
	lastByKey map[string]*interaction
	// queues holds the interactions per key, in recorded order, while
	// replaying.
	queues map[string][]*replayEntry
}

// newRecordingRecorder reuses the seed of an existing recording at path, so a
// re-recorded test creates resources with the same names and its diff stays
// small.
func newRecordingRecorder(t testing.TB, path string) *recorder {
	seed, ok := existingSeed(path)
	if !ok {
		var seedBytes [8]byte
		if _, err := cryptorand.Read(seedBytes[:]); err != nil {
			t.Fatalf("generating recording seed: %v", err)
		}
		seed = binary.LittleEndian.Uint64(seedBytes[:])
	}
	r := &recorder{
		t:    t,
		name: t.Name(),
		path: path,
		rec: recording{
			Version: recordingVersion,
			Seed:    seed,
			Now:     time.Now().UTC().Truncate(time.Second),
			Vars:    map[string]string{},
		},
		lastByKey: map[string]*interaction{},
	}
	r.rng = rand.New(rand.NewPCG(r.rec.Seed, r.rec.Seed))
	return r
}

func existingSeed(path string) (uint64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	var rec recording
	if err := json.Unmarshal(data, &rec); err != nil || rec.Seed == 0 {
		return 0, false
	}
	return rec.Seed, true
}

func newReplayingRecorder(t testing.TB, path string) (*recorder, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	r := &recorder{
		t:      t,
		name:   t.Name(),
		path:   path,
		replay: true,
		queues: map[string][]*replayEntry{},
	}
	if err := json.Unmarshal(data, &r.rec); err != nil {
		return nil, fmt.Errorf("parsing recording %s: %w", path, err)
	}
	if r.rec.Version != recordingVersion {
		return nil, fmt.Errorf("recording %s has version %d, expected %d; re-record it with: %s",
			path, r.rec.Version, recordingVersion, rerecordCommand(r.name))
	}
	for _, ix := range r.rec.Interactions {
		count := max(ix.Count, 1)
		r.queues[ix.key()] = append(r.queues[ix.key()], &replayEntry{ix: ix, remaining: count})
	}
	r.rng = rand.New(rand.NewPCG(r.rec.Seed, r.rec.Seed))
	return r, nil
}

func (r *recorder) randomString(n int) string {
	const letters = "abcdefghijklmnopqrstuvwxyz"
	r.mu.Lock()
	defer r.mu.Unlock()
	b := make([]byte, n)
	for i := range b {
		b[i] = letters[r.rng.IntN(len(letters))]
	}
	return string(b)
}

// roundTrip records the exchange with inner, or serves it from the recording
// without touching the network.
func (r *recorder) roundTrip(req *http.Request, inner http.RoundTripper) (*http.Response, error) {
	var reqBody []byte
	if req.Body != nil {
		var err error
		reqBody, err = io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return nil, err
		}
	}
	if r.replay {
		return r.serve(req, reqBody)
	}

	outReq := req.Clone(req.Context())
	outReq.Body = io.NopCloser(bytes.NewReader(reqBody))
	resp, err := inner.RoundTrip(outReq)
	if err != nil {
		// Transport errors can't be replayed, so they aren't recorded.
		return nil, err
	}
	respBody, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(respBody))

	ix := &interaction{
		Method:      req.Method,
		Path:        req.URL.Path,
		Query:       normalizeQuery(req.URL.RawQuery),
		Status:      resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
		Count:       1,
	}
	ix.RequestBody, ix.RequestText = encodeBody(reqBody)
	ix.ResponseBody, ix.ResponseText = encodeBody(respBody)
	r.add(ix)
	return resp, nil
}

func (r *recorder) add(ix *interaction) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if last := r.lastByKey[ix.key()]; last != nil && last.sameExchange(ix) {
		last.Count++
		return
	}
	r.rec.Interactions = append(r.rec.Interactions, ix)
	r.lastByKey[ix.key()] = ix
}

func (r *recorder) serve(req *http.Request, reqBody []byte) (*http.Response, error) {
	key := interactionKey(req.Method, req.URL.Path, normalizeQuery(req.URL.RawQuery))

	r.mu.Lock()
	entry, err := r.match(key, req.Method, reqBody)
	r.mu.Unlock()
	if err != nil {
		r.t.Errorf("%v", err)
		return nil, err
	}

	ix := entry.ix
	var body []byte
	if len(ix.ResponseBody) > 0 {
		body = ix.ResponseBody
	} else {
		body = []byte(ix.ResponseText)
	}
	header := http.Header{}
	if ix.ContentType != "" {
		header.Set("Content-Type", ix.ContentType)
	}
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", ix.Status, http.StatusText(ix.Status)),
		StatusCode:    ix.Status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}, nil
}

// match finds the recorded interaction for a request. Reads are served in
// recorded order, and the last one keeps being served once they run out.
// Mutations are matched by body against any not-yet-served interaction for the
// same key, since Terraform may apply independent resources in either order.
func (r *recorder) match(key, method string, reqBody []byte) (*replayEntry, error) {
	queue := r.queues[key]
	if len(queue) == 0 {
		return nil, fmt.Errorf("replaying %s: no recorded interaction for %s\n"+
			"The provider made a request the recording doesn't have. If that's expected, re-record with: %s",
			r.name, key, rerecordCommand(r.name))
	}

	if isReadMethod(method) {
		for _, e := range queue {
			if e.remaining > 0 {
				e.remaining--
				return e, nil
			}
		}
		return queue[len(queue)-1], nil
	}

	var closest *replayEntry
	for _, e := range queue {
		if e.remaining == 0 {
			continue
		}
		if closest == nil {
			closest = e
		}
		if requestBodiesEqual(e.ix, reqBody) {
			e.remaining--
			return e, nil
		}
	}
	got, _ := encodeBody(reqBody)
	msg := fmt.Sprintf("replaying %s: no recorded %s with a matching body\n  sent:     %s", r.name, key, got)
	if closest != nil {
		msg += fmt.Sprintf("\n  expected: %s", closest.ix.RequestBody)
	} else {
		msg += "\n  every recorded request for this endpoint was already served"
	}
	return nil, fmt.Errorf("%s\nIf the change is expected, re-record with: %s", msg, rerecordCommand(r.name))
}

// finish saves a recording, or reports replayed mutations that were never
// requested.
func (r *recorder) finish() {
	if r.replay {
		r.reportUnconsumed()
		return
	}
	if r.t.Failed() {
		r.t.Logf("not saving recording %s because the test failed", r.path)
		return
	}
	if r.t.Skipped() {
		r.t.Errorf("not saving recording %s because the test skipped after accTestSetup. "+
			"Recording needs every credential and feature flag the test gates on; "+
			"a gate that can still skip has to run before accTestSetup", r.path)
		return
	}
	if err := r.save(); err != nil {
		r.t.Errorf("saving recording: %v", err)
		return
	}
	if _, pending := pendingRecordings[r.name]; pending {
		r.t.Logf("saved %s; now remove %q from pendingRecordings so replays run it", r.path, r.name)
	}
}

func (r *recorder) reportUnconsumed() {
	r.mu.Lock()
	defer r.mu.Unlock()
	unusedReads := 0
	for _, ix := range r.rec.Interactions {
		for _, e := range r.queues[ix.key()] {
			if e.ix != ix || e.remaining == 0 {
				continue
			}
			if isReadMethod(ix.Method) {
				unusedReads += e.remaining
				continue
			}
			r.t.Errorf("replaying %s: recorded %s was never requested (body: %s)\n"+
				"If the change is expected, re-record with: %s",
				r.name, ix.key(), ix.RequestBody, rerecordCommand(r.name))
		}
	}
	if unusedReads > 0 {
		r.t.Logf("replaying %s: %d recorded reads were never requested", r.name, unusedReads)
	}
}

func (r *recorder) save() error {
	r.mu.Lock()
	data, err := marshalJSON(r.rec, true)
	if err == nil {
		data = normalizeIdentifiers(r.rec.Interactions, data)
	}
	r.mu.Unlock()
	if err != nil {
		return err
	}
	for _, env := range []string{CockroachAPIKey, CockroachAPIJWT, cockroachContinuumAPIKey} {
		if secret := os.Getenv(env); secret != "" && bytes.Contains(data, []byte(secret)) {
			return fmt.Errorf("refusing to write %s because it contains the value of %s", r.path, env)
		}
	}
	// Acceptance test configs often pass secrets through TF_VAR_* so they
	// don't appear in Terraform config files; catch those too.
	for _, kv := range os.Environ() {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || !strings.HasPrefix(name, "TF_VAR_") || value == "" {
			continue
		}
		if bytes.Contains(data, []byte(value)) {
			return fmt.Errorf("refusing to write %s because it contains the value of %s", r.path, name)
		}
	}
	if err := os.MkdirAll(filepath.Dir(r.path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(r.path, append(data, '\n'), 0o644)
}

// normalizeIdentifiers replaces server-generated identifiers in a recording
// with stable fakes, numbered by first appearance. Re-recording a test then
// only changes the lines whose content actually changed, and the test org's
// IDs and cloud accounts stay out of the repo. Replay still matches because
// every identifier the provider sends came from a response that was rewritten
// the same way.
func normalizeIdentifiers(interactions []*interaction, data []byte) []byte {
	// Replace longer values first, since a principal contains the account ID.
	values := normalizedFieldValues(interactions)
	slices.SortStableFunc(values, func(a, b normalizedValue) int { return len(b.value) - len(a.value) })
	for _, v := range values {
		data = bytes.ReplaceAll(data, []byte(v.value), []byte(v.fake))
	}

	fakes := map[string]string{}
	return uuidPattern.ReplaceAllFunc(data, func(id []byte) []byte {
		key := strings.ToLower(string(id))
		if strings.HasPrefix(key, placeholderUUIDPrefix) {
			return id
		}
		fake, ok := fakes[key]
		if !ok {
			fake = fmt.Sprintf("00000000-0000-4000-8000-%012d", len(fakes)+1)
			fakes[key] = fake
		}
		return []byte(fake)
	})
}

type normalizedValue struct {
	value, fake string
}

// normalizedFieldValues returns the distinct values of normalizedFields in
// first-appearance order, each with a fake named after the field it was first
// seen in, such as "account-id-1".
func normalizedFieldValues(interactions []*interaction) []normalizedValue {
	var values []normalizedValue
	seen := map[string]bool{}
	perField := map[string]int{}
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for _, k := range slices.Sorted(maps.Keys(v)) {
				s, ok := v[k].(string)
				if !ok || !normalizedFields[k] || len(s) < minNormalizedLength || seen[s] {
					walk(v[k])
					continue
				}
				seen[s] = true
				perField[k]++
				fake := fmt.Sprintf("%s-%d", strings.ReplaceAll(k, "_", "-"), perField[k])
				values = append(values, normalizedValue{value: s, fake: fake})
			}
		case []any:
			for _, child := range v {
				walk(child)
			}
		}
	}
	for _, ix := range interactions {
		for _, body := range []json.RawMessage{ix.RequestBody, ix.ResponseBody} {
			if v, ok := decodeJSON(body); ok {
				walk(v)
			}
		}
	}
	return values
}

// recorderTransport routes requests through the active recorder. With no
// active recorder it calls inner, except in replay mode, where it never
// touches the network.
type recorderTransport struct {
	inner http.RoundTripper
}

func (rt recorderTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r := currentRecorder()
	if r == nil {
		if recordingMode() == recordingModeReplay {
			return nil, fmt.Errorf("%s=%s but no recording is active; refusing to call %s %s",
				recordingModeEnvVar, recordingModeReplay, req.Method, req.URL)
		}
		return rt.inner.RoundTrip(req)
	}
	return r.roundTrip(req, rt.inner)
}

// replayRetryContext behaves like retry.RetryContext without sleeping between
// attempts, since replayed responses are already in their final order.
func replayRetryContext(ctx context.Context, timeout time.Duration, f retry.RetryFunc) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var lastErr error
	for range replayMaxRetries {
		if err := ctx.Err(); err != nil {
			if lastErr != nil {
				return lastErr
			}
			return err
		}
		rerr := f()
		if rerr == nil {
			return nil
		}
		if !rerr.Retryable {
			return rerr.Err
		}
		lastErr = rerr.Err
	}
	return fmt.Errorf("gave up after %d attempts while replaying recorded API traffic; "+
		"the recording is likely out of date: %w", replayMaxRetries, lastErr)
}

func isReadMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead
}

func normalizeQuery(rawQuery string) string {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return rawQuery
	}
	return values.Encode()
}

// encodeBody returns a redacted, canonical JSON body, or the raw text when the
// body isn't JSON.
func encodeBody(body []byte) (json.RawMessage, string) {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, ""
	}
	v, ok := decodeJSON(body)
	if !ok {
		return nil, string(body)
	}
	data, err := marshalJSON(redact(v), false)
	if err != nil {
		return nil, string(body)
	}
	return data, ""
}

func requestBodiesEqual(ix *interaction, body []byte) bool {
	gotJSON, gotText := encodeBody(body)
	if gotText != "" || ix.RequestText != "" {
		return gotText == ix.RequestText
	}
	if len(gotJSON) == 0 || len(ix.RequestBody) == 0 {
		return len(gotJSON) == len(ix.RequestBody)
	}
	got, _ := decodeJSON(gotJSON)
	want, _ := decodeJSON(ix.RequestBody)
	return reflect.DeepEqual(got, want)
}

func decodeJSON(data []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	if dec.More() {
		return nil, false
	}
	return v, true
}

// redactedAPIKeySecret keeps the CCDB1_<id>_<suffix> shape the import ID
// round-trip requires, reusing the non-secret sibling api_key.id.
func redactedAPIKeySecret(parent map[string]any) string {
	if apiKey, ok := parent["api_key"].(map[string]any); ok {
		if id, ok := apiKey["id"].(string); ok && id != "" {
			return id + "_REDACTED1234"
		}
	}
	return redactedValue
}

func redact(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k, child := range v {
			if redactedParents[strings.ToLower(k)] {
				v[k] = redactAll(child)
				continue
			}
			if s, ok := child.(string); ok && s != "" && redactedFields[strings.ToLower(k)] {
				if strings.EqualFold(k, "secret") {
					v[k] = redactedAPIKeySecret(v)
				} else {
					v[k] = redactedValue
				}
				continue
			}
			v[k] = redact(child)
		}
		return v
	case []any:
		for i, child := range v {
			v[i] = redact(child)
		}
		return v
	default:
		return v
	}
}

// redactAll redacts every non-empty string value in v, recursively,
// regardless of key name.
func redactAll(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k, child := range v {
			v[k] = redactAll(child)
		}
		return v
	case []any:
		for i, child := range v {
			v[i] = redactAll(child)
		}
		return v
	case string:
		if v != "" {
			return redactedValue
		}
		return v
	default:
		return v
	}
}

// marshalJSON is json.Marshal without HTML escaping, so certificates and
// connection strings stay readable in recordings.
func marshalJSON(v any, indent bool) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if indent {
		enc.SetIndent("", "  ")
	}
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}
