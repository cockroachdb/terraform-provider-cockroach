// Command reusecounts puts back the poll counts a recording already had,
// wherever doing so changes neither the replay result nor the lines replay
// covers.
//
// A record run writes however many times the live API happened to be polled,
// so a test that saw 30 CREATING responses last year and 16 today produces a
// diff that carries no information. Run this after a record run and those
// counts go back to their previous values, leaving only the counts that replay
// actually depends on.
//
// The check is per recording and all-or-nothing: the test is replayed with the
// fresh counts and again with the previous ones, and the previous ones are
// kept only when both runs pass and cover the same blocks. Replay alone is not
// enough, because a count can decide which of two polling loops consumes a
// response and still leave every assertion passing.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const recordingsDir = "internal/provider/testdata/recordings"

type recording struct {
	Version      int               `json:"version"`
	Seed         uint64            `json:"seed"`
	Now          time.Time         `json:"now"`
	Vars         map[string]string `json:"vars,omitempty"`
	Interactions []*interaction    `json:"interactions"`
}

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
	return ix.Method + " " + ix.Path + "?" + ix.Query
}

func isRead(method string) bool {
	return method == "GET" || method == "HEAD"
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "reusecounts:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if os.Getenv("COCKROACH_TEST_RECORDING_FRESH") != "" {
		fmt.Println("COCKROACH_TEST_RECORDING_FRESH is set, keeping the fresh counts")
		return nil
	}
	root, err := repoRoot()
	if err != nil {
		return err
	}
	if err := os.Chdir(root); err != nil {
		return err
	}
	paths := args
	if len(paths) == 0 {
		paths, err = changedRecordings()
		if err != nil {
			return err
		}
	}
	if len(paths) == 0 {
		fmt.Println("no changed recordings")
		return nil
	}
	for _, path := range paths {
		if err := reuseFile(path); err != nil {
			fmt.Printf("%s: %v\n", filepath.Base(path), err)
		}
	}
	return nil
}

func reuseFile(path string) error {
	name := strings.TrimSuffix(filepath.Base(path), ".json")
	fresh, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	// A recording the provider just created has nothing to reuse.
	prior, err := gitShow("HEAD:" + path)
	if err != nil {
		fmt.Printf("%s: new recording, keeping its counts\n", name)
		return nil
	}
	// The counts are rewritten by re-encoding the parsed recording, so refuse
	// to touch a file the parse doesn't reproduce exactly.
	reused, err := decode(fresh)
	if err != nil {
		return err
	}
	if encoded, err := encode(reused); err != nil {
		return err
	} else if string(encoded) != string(fresh) {
		return fmt.Errorf("re-encoding changes the file, keeping its counts")
	}
	priorRec, err := decode(prior)
	if err != nil {
		return fmt.Errorf("reading the committed recording: %w", err)
	}

	n := reuseCounts(priorRec.Interactions, reused.Interactions)
	if n == 0 {
		return nil
	}
	reusedBytes, err := encode(reused)
	if err != nil {
		return err
	}

	freshRun, err := replay(name)
	if err != nil {
		return err
	}
	switch {
	case !freshRun.ran:
		return fmt.Errorf("no test matches %s, keeping its counts", runPattern(name))
	case freshRun.skipped:
		return fmt.Errorf("the test is skipped, keeping its counts")
	case !freshRun.passed:
		return fmt.Errorf("replay already fails with the fresh counts, keeping them")
	}
	if err := os.WriteFile(path, reusedBytes, 0o644); err != nil {
		return err
	}
	priorRun, err := replay(name)
	if err != nil {
		return err
	}
	var reason string
	switch {
	case !priorRun.passed:
		reason = "replay fails"
	case !sameBlocks(freshRun.covered, priorRun.covered):
		reason = "replay covers different lines"
	default:
		fmt.Printf("%s: reused %d previous read %s\n", name, n, plural(n, "count"))
		return nil
	}
	fmt.Printf("%s: kept %d fresh read %s, %s with the previous ones\n",
		name, n, plural(n, "count"), reason)
	return os.WriteFile(path, fresh, 0o644)
}

// reuseCounts copies the read counts of prior onto the matching interactions of
// fresh, and reports how many it changed. Interactions match by method, path
// and query, plus their position among the interactions sharing that key, so a
// test that gained or lost a request still lines up everywhere else.
func reuseCounts(prior, fresh []*interaction) int {
	counts := map[string]int{}
	for _, ix := range withOrdinals(prior) {
		counts[ix.id] = ix.Count
	}
	n := 0
	for _, ix := range withOrdinals(fresh) {
		count, ok := counts[ix.id]
		if !ok || !isRead(ix.Method) || count == ix.Count {
			continue
		}
		ix.Count = count
		n++
	}
	return n
}

type identified struct {
	*interaction
	id string
}

func withOrdinals(interactions []*interaction) []identified {
	seen := map[string]int{}
	out := make([]identified, 0, len(interactions))
	for _, ix := range interactions {
		seen[ix.key()]++
		out = append(out, identified{ix, fmt.Sprintf("%s#%d", ix.key(), seen[ix.key()])})
	}
	return out
}

// replay runs one recorded test offline and reports what happened.
func replay(name string) (*replayResult, error) {
	profile, err := os.CreateTemp("", "reusecounts-*.out")
	if err != nil {
		return nil, err
	}
	profile.Close()
	defer os.Remove(profile.Name())

	cmd := exec.Command("go", "test", "./internal/provider", "-count=1", "-v",
		"-run", runPattern(name), "-coverprofile", profile.Name(), "-timeout", "30m")
	cmd.Env = append(os.Environ(), "COCKROACH_TEST_RECORDING=replay")
	out, runErr := cmd.CombinedOutput()

	// A -run pattern matching nothing exits 0 and still writes a profile
	// covering package initialization, so the exit status alone can't tell a
	// passing test from one that never ran.
	testName := strings.ReplaceAll(name, "__", "/")
	res := &replayResult{passed: runErr == nil, covered: map[string]bool{}}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimRight(line, " \t\r") == "=== RUN   "+testName {
			res.ran = true
		}
		if strings.HasPrefix(line, "--- SKIP: "+testName+" ") {
			res.skipped = true
		}
	}

	data, err := os.ReadFile(profile.Name())
	if err != nil {
		return res, err
	}
	for _, line := range strings.Split(string(data), "\n")[1:] {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[2] != "0" {
			res.covered[fields[0]] = true
		}
	}
	return res, nil
}

type replayResult struct {
	ran     bool
	skipped bool
	passed  bool
	covered map[string]bool
}

// runPattern turns a recording's file name back into a -run pattern. A subtest
// is recorded as Parent__case, and -run takes one element per nesting level.
func runPattern(name string) string {
	parts := strings.Split(name, "__")
	for i, part := range parts {
		parts[i] = "^" + regexp.QuoteMeta(part) + "$"
	}
	return strings.Join(parts, "/")
}

func sameBlocks(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for block := range a {
		if !b[block] {
			return false
		}
	}
	return true
}

func decode(data []byte) (*recording, error) {
	var rec recording
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

// encode writes a recording the way the recorder's save does.
func encode(rec *recording) ([]byte, error) {
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(rec); err != nil {
		return nil, err
	}
	return []byte(buf.String()), nil
}

func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

func repoRoot() (string, error) {
	return gitOutput("rev-parse", "--show-toplevel")
}

func changedRecordings() ([]string, error) {
	out, err := gitOutput("diff", "--name-only", "HEAD", "--", recordingsDir)
	if err != nil {
		return nil, err
	}
	if out == "" {
		return nil, nil
	}
	return strings.Split(out, "\n"), nil
}

func gitShow(ref string) ([]byte, error) {
	out, err := exec.Command("git", "show", ref).Output()
	if err != nil {
		return nil, err
	}
	return out, nil
}

func gitOutput(args ...string) (string, error) {
	out, err := exec.Command("git", args...).Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out)), nil
}
