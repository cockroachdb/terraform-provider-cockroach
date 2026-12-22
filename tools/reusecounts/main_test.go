package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReuseCounts(t *testing.T) {
	read := func(path string, count int) *interaction {
		return &interaction{Method: "GET", Path: path, Status: 200, Count: count}
	}
	prior := []*interaction{
		{Method: "POST", Path: "/clusters", Status: 201, Count: 1},
		read("/clusters/1", 30),
		read("/clusters/1", 2),
		{Method: "PATCH", Path: "/clusters/1", Status: 200, Count: 3},
		read("/clusters/1", 7),
	}
	fresh := []*interaction{
		{Method: "POST", Path: "/clusters", Status: 201, Count: 1},
		read("/clusters/1", 16),
		read("/clusters/1", 2),
		{Method: "PATCH", Path: "/clusters/1", Status: 200, Count: 1},
		read("/clusters/1", 4),
		read("/clusters/2", 9),
	}

	require.Equal(t, 2, reuseCounts(prior, fresh))

	got := make([]int, len(fresh))
	for i, ix := range fresh {
		got[i] = ix.Count
	}
	// The mutation keeps its fresh count, and so does the read with no
	// counterpart in the previous recording.
	require.Equal(t, []int{1, 30, 2, 1, 7, 9}, got)
}

func TestRunPattern(t *testing.T) {
	require.Equal(t, "^TestAccFoo$", runPattern("TestAccFoo"))
	require.Equal(t, "^TestAccFoo$/^case$", runPattern("TestAccFoo__case"))
}

// The tool rewrites counts by re-encoding the recording it parsed, so its
// types have to round trip every committed recording byte for byte.
func TestEncodeRoundTrip(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("..", "..", recordingsDir, "*.json"))
	require.NoError(t, err)
	require.NotEmpty(t, paths)

	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			rec, err := decode(data)
			require.NoError(t, err)
			encoded, err := encode(rec)
			require.NoError(t, err)
			require.Equal(t, string(data), string(encoded))
		})
	}
}
