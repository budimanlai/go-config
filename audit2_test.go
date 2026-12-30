package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Volta-Global/go-config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Audit ulang [SEDANG] #1: fan-out DAG include ("billion laughs") harus dibatasi.
func TestIncludeFanOutIsBounded(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 10; i++ {
		line := "include f" + strconv.Itoa(i+1) + ".conf\n"
		writeFile(t, dir, "f"+strconv.Itoa(i)+".conf", strings.Repeat(line, 10)+"[l"+strconv.Itoa(i)+"]\nk = v\n")
	}
	writeFile(t, dir, "f10.conf", "[leaf]\nk = v\n")

	done := make(chan error, 1)
	var cfg *config.Config
	go func() {
		cfg = &config.Config{}
		done <- cfg.Open(filepath.Join(dir, "f0.conf"))
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
		defer cfg.Close()
		assert.Equal(t, "v", cfg.GetString("leaf.k"))
		assert.Equal(t, "v", cfg.GetString("l0.k"))
	case <-time.After(5 * time.Second):
		t.Fatal("include DAG fan-out is not bounded (10^10 file reads)")
	}
}

func TestIncludeTotalFileLimit(t *testing.T) {
	dir := t.TempDir()
	var main strings.Builder
	for i := 0; i < 300; i++ {
		name := "inc" + strconv.Itoa(i) + ".conf"
		writeFile(t, dir, name, "k"+strconv.Itoa(i)+" = v\n")
		main.WriteString("include " + name + "\n")
	}
	p := writeFile(t, dir, "main.conf", main.String())
	cfg := &config.Config{}
	err := cfg.Open(p)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "include file count exceeds limit")
	_ = cfg.Close()
}

func TestIncludeSameFileLoadedOnce(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "common.conf", "[c]\nv = common\n")
	writeFile(t, dir, "a.conf", "include common.conf\n")
	writeFile(t, dir, "b.conf", "include common.conf\n")
	p := writeFile(t, dir, "main.conf", "include a.conf\ninclude b.conf\n[c]\nv = main\n")
	cfg := openConfig(t, p)
	assert.Equal(t, "main", cfg.GetString("c.v"))
}

// Audit ulang [SEDANG] #2: direktori yang sama (mis. /var vs /private/var di macOS) tidak boleh
// di-watch dua kali.
func TestNoDuplicateWatchForSymlinkedAncestor(t *testing.T) {
	root := t.TempDir() // di macOS berada di bawah /var -> /private/var
	writeFile(t, root, "real/app.json", `{"v": 1}`)
	linkDir := filepath.Join(root, "link")
	if err := os.Symlink(filepath.Join(root, "real"), linkDir); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	for _, p := range []string{filepath.Join(root, "real", "app.json"), filepath.Join(linkDir, "app.json")} {
		cfg := openConfig(t, p)
		watched := config.WatchedPathsForTest(cfg)
		assert.Len(t, watched, 1, "watched paths for %s: %v", p, watched)
		require.NoError(t, cfg.Close())
	}

	// Symlink per file ke direktori lain: dua direktori berbeda tetap di-watch.
	writeFile(t, root, "shared/main.json", `{"v": 1}`)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "svc"), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(root, "shared", "main.json"), filepath.Join(root, "svc", "main.json")))
	cfg := openConfig(t, filepath.Join(root, "svc", "main.json"))
	watched := config.WatchedPathsForTest(cfg)
	sort.Strings(watched)
	assert.Len(t, watched, 2, "watched: %v", watched)
}

// Audit ulang [SEDANG] #2 (skenario 3): symlink rusak di direktori config membuat kqueue gagal
// watch direktori; Open tetap berhasil (fallback watch file + polling) dan reload tetap jalan.
func TestDanglingSymlinkInConfigDirDoesNotBreakOpen(t *testing.T) {
	defer config.SetWatchDebounceForTest(20 * time.Millisecond)()
	defer config.SetSymlinkPollForTest(50 * time.Millisecond)()
	dir := t.TempDir()
	p := writeFile(t, dir, "app.json", `{"v": 1}`)
	if err := os.Symlink(filepath.Join(dir, "does-not-exist"), filepath.Join(dir, "dangling")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	cfg := openConfig(t, p)
	require.True(t, cfg.GetStats().IsWatching)

	writeFile(t, dir, "app.json", `{"v": 2}`)
	require.Eventually(t, func() bool { return cfg.GetInt("v") == 2 }, 5*time.Second, 10*time.Millisecond)
	writeFileAtomic(t, p, `{"v": 3}`)
	require.Eventually(t, func() bool { return cfg.GetInt("v") == 3 }, 5*time.Second, 10*time.Millisecond)
}

// Audit ulang [SEDANG] #3: OnError tidak lagi berjalan di goroutine watcher, sehingga Close()
// paralel dengan callback yang sedang berjalan tetap menunggu goroutine watcher selesai.
func TestCloseWaitsForWatcherWhileErrorCallbackRuns(t *testing.T) {
	defer config.SetWatchDebounceForTest(20 * time.Millisecond)()
	dir := t.TempDir()
	p := writeFile(t, dir, "app.json", `{"v": 1}`)
	cfg := &config.Config{}
	require.NoError(t, cfg.Open(p))

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	cfg.SetOnError(func(error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	})
	defer close(release)

	done := config.WatcherDoneForTest(cfg)
	require.NotNil(t, done)

	writeFile(t, dir, "app.json", `{"v": `)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("reload error not reported")
	}

	closed := make(chan error, 1)
	go func() { closed <- cfg.Close() }()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Close blocked by a running OnError callback")
	}
	select {
	case <-done:
	default:
		t.Fatal("Close returned before the watcher goroutine finished")
	}
	assert.False(t, cfg.GetStats().IsWatching)
}

// OnError yang memanggil Open (Add/Remove fsnotify) tidak berjalan di goroutine pembaca Events.
func TestErrorCallbackCanReopen(t *testing.T) {
	defer config.SetWatchDebounceForTest(20 * time.Millisecond)()
	dir := t.TempDir()
	p := writeFile(t, dir, "app.json", `{"v": 1}`)
	fallback := writeFile(t, t.TempDir(), "fallback.json", `{"v": 100}`)
	cfg := openConfig(t, p)

	reopened := make(chan error, 1)
	cfg.SetOnError(func(error) {
		select {
		case reopened <- cfg.Open(fallback):
		default:
		}
	})
	writeFile(t, dir, "app.json", `{"v": `)
	select {
	case err := <-reopened:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("OnError did not run")
	}
	assert.Equal(t, 100, cfg.GetInt("v"))
	assert.True(t, cfg.GetStats().IsWatching)
}

// Audit ulang [RENDAH] #4: null di array of object tidak membuat mapping struct gagal.
func TestArrayOfStructWithNullElements(t *testing.T) {
	p := writeFile(t, t.TempDir(), "items.json", `{"items": [{"name": "a"}, null, {"name": "b"}]}`)
	cfg := openConfig(t, p)

	type Item struct {
		Name string `json:"name"`
	}
	var byValue struct {
		Items []Item `json:"items"`
	}
	require.NoError(t, cfg.MapToStructNested(&byValue))
	assert.Equal(t, []Item{{Name: "a"}, {}, {Name: "b"}}, byValue.Items)

	var byPtr struct {
		Items []*Item `json:"items"`
	}
	require.NoError(t, cfg.MapToStructNested(&byPtr))
	require.Len(t, byPtr.Items, 3)
	assert.Equal(t, "a", byPtr.Items[0].Name)
	assert.Nil(t, byPtr.Items[1])
	assert.Equal(t, "b", byPtr.Items[2].Name)

	var arr []Item
	require.NoError(t, cfg.GetArrayToStruct("items", &arr))
	assert.Equal(t, []Item{{Name: "a"}, {}, {Name: "b"}}, arr)
}

// Audit ulang [RENDAH] #5: Open yang gagal menyiapkan watcher tidak mengubah state.
func TestOpenWatchFailureKeepsState(t *testing.T) {
	dir := t.TempDir()
	a := writeFile(t, dir, "a.json", `{"src": "a"}`)
	b := writeFile(t, dir, "b.json", `{"src": "b"}`)

	// Watcher sudah ada: update target gagal.
	cfg := openConfig(t, a)
	restore := config.SetWatchErrorForTest(errors.New("injected watch failure"))
	err := cfg.Open(b)
	restore()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "injected watch failure")
	assert.Equal(t, "a", cfg.GetString("src"))
	require.NoError(t, cfg.Reload())
	assert.Equal(t, "a", cfg.GetString("src"), "file list must still point to a.json")

	// Belum ada watcher: pembuatan watcher gagal.
	fresh := &config.Config{}
	restore = config.SetWatchErrorForTest(errors.New("injected watch failure"))
	err = fresh.Open(a)
	restore()
	require.Error(t, err)
	assert.Empty(t, fresh.GetAll())
	assert.Equal(t, 0, fresh.GetStats().FilesWatched)
	assert.False(t, fresh.GetStats().IsWatching)
	require.NoError(t, fresh.Open(a))
	assert.Equal(t, "a", fresh.GetString("src"))
	require.NoError(t, fresh.Close())
}

// Review sebelumnya: symlink ke direktori utuh.
func TestIncludeThroughDirectorySymlinks(t *testing.T) {
	root := t.TempDir()

	// (a) Subdirektori symlink yang keluar dari direktori config ditolak.
	writeFile(t, root, "outside/conf.d/db.conf", "[db]\nhost = outside\n")
	app := filepath.Join(root, "app")
	require.NoError(t, os.MkdirAll(app, 0o755))
	if err := os.Symlink(filepath.Join(root, "outside", "conf.d"), filepath.Join(app, "conf.d")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	p := writeFile(t, app, "main.conf", "include conf.d/db.conf\n")
	bad := &config.Config{}
	err := bad.Open(p)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "outside the allowed config directory")
	_ = bad.Close()

	// (b) Subdirektori symlink yang tetap di dalam direktori config diizinkan.
	writeFile(t, root, "app2/shared/db.conf", "[db]\nhost = inside\n")
	require.NoError(t, os.Symlink(filepath.Join(root, "app2", "shared"), filepath.Join(root, "app2", "conf.d")))
	p2 := writeFile(t, root, "app2/main.conf", "include conf.d/db.conf\n")
	cfg := openConfig(t, p2)
	assert.Equal(t, "inside", cfg.GetString("db.host"))

	// (c) Direktori config utama adalah symlink ke direktori lain: include di sebelahnya diizinkan.
	writeFile(t, root, "real/common.conf", "[c]\nv = 1\n")
	writeFile(t, root, "real/main.conf", "include common.conf\n")
	require.NoError(t, os.Symlink(filepath.Join(root, "real"), filepath.Join(root, "etc")))
	cfg2 := openConfig(t, filepath.Join(root, "etc", "main.conf"))
	assert.Equal(t, 1, cfg2.GetInt("c.v"))
}
