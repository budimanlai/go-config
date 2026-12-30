package config_test

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Volta-Global/go-config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Review Major-2: Close() tidak boleh deadlock ketika callback OnError (di goroutine watcher)
// baru mulai berjalan setelah Close() memutuskan untuk menunggu, lalu memanggil method lifecycle.
func TestCloseDoesNotDeadlockWithErrorCallback(t *testing.T) {
	defer config.SetWatchDebounceForTest(20 * time.Millisecond)()
	dir := t.TempDir()
	p := writeFile(t, dir, "app.json", `{"v": 1}`)
	// Tanpa openConfig: jika regresi deadlock terjadi, cleanup Close() juga akan hang;
	// test harus gagal, bukan menggantung seluruh suite.
	cfg := &config.Config{}
	require.NoError(t, cfg.Open(p))

	entered := make(chan struct{})
	release := make(chan struct{})
	var once int32
	defer config.SetBeforeErrorCallbackHookForTest(func() {
		if atomic.CompareAndSwapInt32(&once, 0, 1) {
			close(entered)
			<-release // tahan goroutine watcher tepat sebelum callback dimulai
		}
	})()

	callbackDone := make(chan error, 1)
	cfg.SetOnError(func(error) {
		// Butuh watchMu: dulu deadlock jika Close menunggu goroutine ini sambil memegang watchMu.
		callbackDone <- cfg.WatchAndReload()
	})

	writeFile(t, dir, "app.json", `{"v": `) // reload gagal -> callback OnError
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		_ = cfg.Close()
		t.Fatal("reload error not reported")
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- cfg.Close() }()
	time.Sleep(100 * time.Millisecond) // Close kini menunggu goroutine watcher
	close(release)

	select {
	case err := <-closeDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Error("Close deadlocked with OnError callback")
		return
	}
	select {
	case err := <-callbackDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Error("OnError callback did not finish")
		return
	}
	require.NoError(t, cfg.Close()) // callback memulai watcher baru lewat WatchAndReload
}

// Review Minor-6: tidak ada callback OnReload setelah Close() kembali.
func TestNoReloadCallbackAfterClose(t *testing.T) {
	defer config.SetWatchDebounceForTest(20 * time.Millisecond)()
	dir := t.TempDir()
	p := writeFile(t, dir, "app.json", `{"v": 1}`)
	cfg := openConfig(t, p)

	var calls int32
	cfg.SetOnReload(func() { atomic.AddInt32(&calls, 1) })

	// Burst reload lalu Close segera: callback yang di-dispatch sesudah Close dilarang.
	for i := 0; i < 10; i++ {
		require.NoError(t, cfg.Reload())
	}
	require.NoError(t, cfg.Close())
	after := atomic.LoadInt32(&calls)

	writeFile(t, dir, "app.json", `{"v": 2}`)
	time.Sleep(300 * time.Millisecond)
	assert.Equal(t, 1, cfg.GetInt("v"), "closed config is no longer watched")
	require.NoError(t, cfg.Reload()) // reload manual setelah Close tetap jalan...
	assert.Equal(t, 2, cfg.GetInt("v"))
	// ...tetapi callback tidak lagi dipanggil (maksimal satu callback yang sudah berjalan saat Close).
	assert.LessOrEqual(t, atomic.LoadInt32(&calls), after+1)
	time.Sleep(100 * time.Millisecond)
	final := atomic.LoadInt32(&calls)
	require.NoError(t, cfg.Reload())
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, final, atomic.LoadInt32(&calls), "no OnReload after Close")

	// Open lagi mengaktifkan callback kembali.
	require.NoError(t, cfg.Open(p))
	require.NoError(t, cfg.Reload())
	require.Eventually(t, func() bool { return atomic.LoadInt32(&calls) > final }, 5*time.Second, 10*time.Millisecond)
}

// Review Minor-1: file INI utama berupa symlink; include di sebelah symlink maupun di sebelah
// targetnya diizinkan, include di luar keduanya tetap ditolak.
func TestIncludeWithSymlinkedMainFile(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "real/main.conf", "include common.conf\ninclude shared.conf\n[main]\nval = 1\n")
	writeFile(t, root, "real/shared.conf", "[shared]\nfrom = target-dir\n")
	writeFile(t, root, "etc/common.conf", "[common]\nfrom = link-dir\n")
	link := filepath.Join(root, "etc", "main.conf")
	if err := os.Symlink(filepath.Join(root, "real", "main.conf"), link); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	cfg := openConfig(t, link)
	assert.Equal(t, "link-dir", cfg.GetString("common.from"))
	assert.Equal(t, "target-dir", cfg.GetString("shared.from"))
	assert.Equal(t, 1, cfg.GetInt("main.val"))

	writeFile(t, root, "secret.conf", "api_key = x\n")
	writeFile(t, root, "real/main.conf", "include ../secret.conf\n")
	bad := &config.Config{}
	err := bad.Open(link)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "outside the allowed config directory")
	_ = bad.Close()
}

// Review Major-1: pesan error include harus menjelaskan sebab dan cara memperbaiki.
func TestIncludeOutsideErrorMessageIsActionable(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "shared.conf", "k = v\n")
	p := writeFile(t, root, "app/main.conf", "include ../shared.conf\n")
	cfg := &config.Config{}
	err := cfg.Open(p)
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, p, "names the main config file")
	assert.Contains(t, msg, `"../shared.conf"`, "names the include directive")
	assert.Contains(t, msg, "shared.conf", "names the resolved path")
	assert.Contains(t, msg, "move the file")
	_ = cfg.Close()
}

// Review Minor-2: JSON top-level null diterima sebagai config kosong (seperti versi lama).
func TestJSONTopLevelNullIsEmptyConfig(t *testing.T) {
	dir := t.TempDir()
	p := writeFile(t, dir, "null.json", "null\n")
	cfg := openConfig(t, p)
	assert.Empty(t, cfg.GetAll())

	base := writeFile(t, dir, "base.json", `{"a": "1"}`)
	cfg2 := openConfig(t, base, p)
	assert.Equal(t, "1", cfg2.GetString("a"), "null override file changes nothing")
}

// Review Minor-3: merge satu pass tetap menghapus subtree yang diganti (semua kedalaman).
func TestMergeReplacesDeepSubtrees(t *testing.T) {
	dir := t.TempDir()
	base := writeFile(t, dir, "base.json", `{"a": {"b": {"c": {"d": 1}, "e": 2}, "keep": 3}, "ab": 4}`)
	over := writeFile(t, dir, "over.json", `{"a": {"b": "flat"}}`)
	cfg := openConfig(t, base, over)
	assert.Equal(t, map[string]string{"a.b": "flat", "a.keep": "3", "ab": "4"}, cfg.GetAll())
}

// Review Minor-8: MapToStruct type-aware dan GetAllAsInterface tidak mengubah "t"/"f" menjadi bool.
func TestMapToStructTypeAwareAndInterfaceBools(t *testing.T) {
	p := writeFile(t, t.TempDir(), "m.conf", "[user]\nid = 123456\nphone = 0812\nactive = 1\nflag = t\nage = 30\n")
	cfg := openConfig(t, p)

	var out struct {
		ID     string `json:"user.id"`
		Phone  string `json:"user.phone"`
		Active bool   `json:"user.active"`
		Flag   string `json:"user.flag"`
		Age    int    `json:"user.age"`
	}
	require.NoError(t, cfg.MapToStruct(&out))
	assert.Equal(t, "123456", out.ID)
	assert.Equal(t, "0812", out.Phone)
	assert.True(t, out.Active)
	assert.Equal(t, "t", out.Flag)
	assert.Equal(t, 30, out.Age)

	all := cfg.GetAllAsInterface()
	assert.Equal(t, "t", all["user.flag"])
	assert.Equal(t, 1, all["user.active"])
	assert.Equal(t, 30, all["user.age"])
}

// Symlink per file (pola config lokal UFC): perubahan in-place pada file target symlink
// di direktori lain tetap memicu reload.
func TestWatcherDetectsInPlaceWriteToSymlinkTarget(t *testing.T) {
	defer config.SetWatchDebounceForTest(20 * time.Millisecond)()
	root := t.TempDir()
	target := writeFile(t, root, "shared/main.json", `{"v": 1}`)
	link := filepath.Join(root, "svc", "config", "main.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
	if err := os.Symlink(filepath.Join("..", "..", "shared", "main.json"), link); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	cfg := openConfig(t, link)
	require.Equal(t, 1, cfg.GetInt("v"))

	require.NoError(t, os.WriteFile(target, []byte(`{"v": 2}`), 0o644))
	require.Eventually(t, func() bool { return cfg.GetInt("v") == 2 }, 5*time.Second, 10*time.Millisecond)

	writeFileAtomic(t, target, `{"v": 3}`)
	require.Eventually(t, func() bool { return cfg.GetInt("v") == 3 }, 5*time.Second, 10*time.Millisecond)
}
