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
