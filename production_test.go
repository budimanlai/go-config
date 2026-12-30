package config_test

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Volta-Global/go-config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProductionFeatures(t *testing.T) {
	p := writeFile(t, t.TempDir(), "prod.json", `{
		"app": {"name": "prod-app", "version": "1.0"},
		"database": {"host": "localhost", "port": 5432}
	}`)

	cfg := openConfig(t, p)

	stats := cfg.GetStats()
	assert.Equal(t, 4, stats.StorageSize)
	assert.Equal(t, 1, stats.FilesWatched)
	assert.True(t, stats.IsWatching)

	type AppConfig struct {
		App struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"app"`
		Database struct {
			Host string `json:"host"`
			Port int    `json:"port"`
		} `json:"database"`
	}

	var config1, config2 AppConfig
	require.NoError(t, cfg.MapToStructNested(&config1))
	assert.Equal(t, 1, cfg.GetStats().CacheSize)
	require.NoError(t, cfg.MapToStructNested(&config2))
	assert.Equal(t, 1, cfg.GetStats().CacheSize, "second call must reuse cached type info")
	assert.Equal(t, config1, config2)
	assert.Equal(t, "prod-app", config1.App.Name)
	assert.Equal(t, "1.0", config1.App.Version)
	assert.Equal(t, 5432, config1.Database.Port)

	cfg.ClearCache()
	assert.Equal(t, 0, cfg.GetStats().CacheSize)
}

// Regression: Close() dulu return lebih awal sebelum membersihkan typeCache.
func TestCloseClearsCacheAndStopsWatching(t *testing.T) {
	p := writeFile(t, t.TempDir(), "close.json", `{"app": {"name": "x"}}`)
	cfg := &config.Config{}
	require.NoError(t, cfg.Open(p))

	var out struct {
		App struct {
			Name string `json:"name"`
		} `json:"app"`
	}
	require.NoError(t, cfg.MapToStructNested(&out))
	require.Equal(t, 1, cfg.GetStats().CacheSize)
	require.True(t, cfg.GetStats().IsWatching)

	require.NoError(t, cfg.Close()) // tanpa ClearCache() sebelumnya
	stats := cfg.GetStats()
	assert.Equal(t, 0, stats.CacheSize)
	assert.False(t, stats.IsWatching)

	// Close idempotent, dan config tetap bisa dibaca / dipetakan setelah Close.
	require.NoError(t, cfg.Close())
	assert.Equal(t, "x", cfg.GetString("app.name"))
	require.NoError(t, cfg.MapToStructNested(&out))
}

// Regression (klaim CHANGELOG v0.0.4 "memory leak di file watcher dan goroutine"):
// setelah Close, goroutine watcher harus berhenti dan perubahan file tidak lagi memicu reload.
func TestCloseStopsWatcherGoroutineAndReloads(t *testing.T) {
	defer config.SetWatchDebounceForTest(20 * time.Millisecond)()
	dir := t.TempDir()
	p := writeFile(t, dir, "leak.conf", "[main]\nval = 1\n")

	runtime.GC()
	before := runtime.NumGoroutine()

	const n = 5
	cfgs := make([]*config.Config, n)
	var calls int32
	for i := range cfgs {
		cfgs[i] = &config.Config{}
		require.NoError(t, cfgs[i].Open(p))
		cfgs[i].SetOnReload(func() { atomic.AddInt32(&calls, 1) })
	}
	assert.Greater(t, runtime.NumGoroutine(), before)

	for _, c := range cfgs {
		require.NoError(t, c.Close())
		assert.False(t, c.GetStats().IsWatching)
	}

	// Polling manual: assert.Eventually menjalankan kondisi di goroutine tambahan.
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	require.LessOrEqual(t, runtime.NumGoroutine(), before, "watcher goroutines leaked")

	writeFile(t, dir, "leak.conf", "[main]\nval = 2\n")
	time.Sleep(300 * time.Millisecond)
	assert.Equal(t, int32(0), atomic.LoadInt32(&calls), "closed config must not reload")
	for _, c := range cfgs {
		assert.Equal(t, 1, c.GetInt("main.val"))
	}
}

func TestMemoryEfficiency(t *testing.T) {
	p := writeFile(t, t.TempDir(), "large.json", `{
		"data": {
			"items": [
				{"id": "1", "name": "item1", "value": 100},
				{"id": "2", "name": "item2", "value": 200},
				{"id": "3", "name": "item3", "value": 300}
			]
		}
	}`)
	cfg := openConfig(t, p)

	type Item struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Value int    `json:"value"`
	}
	type DataConfig struct {
		Data struct {
			Items []Item `json:"items"`
		} `json:"data"`
	}
	for i := 0; i < 100; i++ {
		var c DataConfig
		require.NoError(t, cfg.MapToStructNested(&c))
		require.Len(t, c.Data.Items, 3)
		require.Equal(t, "3", c.Data.Items[2].ID)
	}
	assert.Equal(t, 1, cfg.GetStats().CacheSize) // Only one struct type cached
}

// Regression: data race di Open()/Reload() (storage ditulis tanpa lock) dan klaim CHANGELOG
// "race condition dalam concurrent access scenario". Wajib dijalankan dengan -race.
func TestConcurrentAccess(t *testing.T) {
	dir := t.TempDir()
	p1 := writeFile(t, dir, "concurrent.json", `{"shared": {"counter": 42, "name": "test"}}`)
	p2 := writeFile(t, dir, "concurrent2.json", `{"shared": {"counter": 42, "name": "test"}, "extra": 1}`)
	cfg := openConfig(t, p1)

	type SharedConfig struct {
		Shared struct {
			Counter int    `json:"counter"`
			Name    string `json:"name"`
		} `json:"shared"`
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	var failures int32

	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < 100; j++ {
				var c SharedConfig
				if err := cfg.MapToStructNested(&c); err != nil || c.Shared.Counter != 42 || c.Shared.Name != "test" {
					atomic.AddInt32(&failures, 1)
				}
				if cfg.GetInt("shared.counter") != 42 || cfg.GetString("shared.name") != "test" {
					atomic.AddInt32(&failures, 1)
				}
				_ = cfg.GetAll()
				_ = cfg.GetStats()
			}
		}()
	}
	wg.Add(3)
	go func() {
		defer wg.Done()
		<-start
		for j := 0; j < 20; j++ {
			if err := cfg.Reload(); err != nil {
				atomic.AddInt32(&failures, 1)
			}
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		for j := 0; j < 20; j++ {
			f := p1
			if j%2 == 0 {
				f = p2
			}
			if err := cfg.Open(f); err != nil {
				atomic.AddInt32(&failures, 1)
			}
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		for j := 0; j < 50; j++ {
			cfg.ClearCache()
			cfg.SetOnReload(func() {})
		}
	}()

	close(start)
	wg.Wait()
	assert.Equal(t, int32(0), atomic.LoadInt32(&failures))
	assert.Greater(t, cfg.GetStats().StorageSize, 0)
}
