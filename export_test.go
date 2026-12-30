package config

import (
	"sync/atomic"
	"time"
)

// SetWatchDebounceForTest mengubah jeda debounce watcher selama test dan
// mengembalikan fungsi untuk memulihkan nilai sebelumnya.
func SetWatchDebounceForTest(d time.Duration) func() {
	old := atomic.SwapInt64(&watchDebounce, int64(d))
	return func() { atomic.StoreInt64(&watchDebounce, old) }
}

// SetBeforeErrorCallbackHookForTest memasang hook yang dipanggil di goroutine watcher tepat
// sebelum callback OnError dijalankan.
func SetBeforeErrorCallbackHookForTest(h func()) func() {
	testHookBeforeErrorCallback.Store(h)
	return func() { testHookBeforeErrorCallback.Store(func() {}) }
}

// SetSymlinkPollForTest mengubah interval pemeriksaan ulang symlink untuk watcher yang dibuat
// setelahnya, dan mengembalikan fungsi untuk memulihkan nilai sebelumnya.
func SetSymlinkPollForTest(d time.Duration) func() {
	old := atomic.SwapInt64(&symlinkPollInterval, int64(d))
	return func() { atomic.StoreInt64(&symlinkPollInterval, old) }
}

// SetWatchErrorForTest membuat pembuatan/pembaruan watcher gagal dengan err (nil = normal).
func SetWatchErrorForTest(err error) func() {
	if err == nil {
		err = errNoInjectedWatchErr
	}
	testHookWatchErr.Store(err)
	return func() { testHookWatchErr.Store(errNoInjectedWatchErr) }
}

// WatchedPathsForTest mengembalikan path yang sedang di-watch fsnotify oleh watcher aktif.
func WatchedPathsForTest(c *Config) []string {
	c.mu.RLock()
	fw := c.watcher
	c.mu.RUnlock()
	if fw == nil {
		return nil
	}
	fw.mu.Lock()
	defer fw.mu.Unlock()
	out := make([]string, 0, len(fw.watched))
	for p := range fw.watched {
		out = append(out, p)
	}
	return out
}

// WatcherDoneForTest mengembalikan channel done milik watcher aktif (nil jika tidak ada).
func WatcherDoneForTest(c *Config) <-chan struct{} {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.watcher == nil {
		return nil
	}
	return c.watcher.done
}
