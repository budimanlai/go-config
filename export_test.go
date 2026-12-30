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
