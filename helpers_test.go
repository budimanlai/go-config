package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Volta-Global/go-config"
	"github.com/stretchr/testify/require"
)

// writeFile menulis file di dir (biasanya t.TempDir()) dan mengembalikan path-nya.
func writeFile(tb testing.TB, dir, name, content string) string {
	tb.Helper()
	path := filepath.Join(dir, name)
	require.NoError(tb, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(tb, os.WriteFile(path, []byte(content), 0o644))
	return path
}

// writeFileAtomic menulis file lewat file sementara + rename (pola atomic save editor/deploy).
func writeFileAtomic(tb testing.TB, path, content string) {
	tb.Helper()
	tmp := path + ".tmp"
	require.NoError(tb, os.WriteFile(tmp, []byte(content), 0o644))
	require.NoError(tb, os.Rename(tmp, path))
}

// openConfig membuka file config, gagal jika error, dan memastikan Close dipanggil.
func openConfig(tb testing.TB, files ...string) *config.Config {
	tb.Helper()
	cfg := &config.Config{}
	require.NoError(tb, cfg.Open(files...))
	tb.Cleanup(func() { _ = cfg.Close() })
	return cfg
}
