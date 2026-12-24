package clashapi

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExternalUIArchivePaths(t *testing.T) {
	s := &Server{ctx: t.Context()}
	for _, name := range []string{"index.html", "ui/index.html", "ui/../outside"} {
		var archive bytes.Buffer
		w := zip.NewWriter(&archive)
		f, err := w.Create(name)
		require.NoError(t, err)
		_, err = f.Write([]byte("ok"))
		require.NoError(t, err)
		require.NoError(t, w.Close())
		dir := t.TempDir()
		out := filepath.Join(dir, "site")
		err = s.downloadZIP(&archive, out)
		if name == "ui/../outside" {
			require.Error(t, err)
			require.NoFileExists(t, filepath.Join(dir, "outside"))
		} else {
			require.NoError(t, err)
			data, err := os.ReadFile(filepath.Join(out, "index.html"))
			require.NoError(t, err)
			require.Equal(t, "ok", string(data))
		}
	}
}
