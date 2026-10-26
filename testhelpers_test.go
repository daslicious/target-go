package target

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// The testdata files are synthetic: they follow the response shapes target.com sent in 2026, with
// made-up order numbers, receipt ids and amounts.

func loadJSON(t *testing.T, name string, out any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, out))
}
