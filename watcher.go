package config

import (
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
)

// watchDebounce adalah jeda setelah event terakhir sebelum reload dijalankan.
// Beberapa event beruntun (truncate+write, rename, dsb) digabung menjadi satu reload.
var watchDebounce int64 = int64(100 * time.Millisecond)

// symlinkPollInterval adalah interval pemeriksaan ulang path resolve symlink target. Fallback
// untuk backend kqueue (macOS/BSD) yang kadang tidak mengirim event sama sekali saat symlink
// ditimpa lewat rename (swap ..data ala Kubernetes ConfigMap). Biayanya hanya EvalSymlinks
// per file target per interval.
var symlinkPollInterval int64 = int64(time.Second)

// testHookBeforeErrorCallback (hanya di-set oleh test) dipanggil di goroutine watcher tepat
// sebelum callback OnError dijalankan, untuk mereproduksi race Close vs callback.
var testHookBeforeErrorCallback atomic.Value

// fileWatcher memantau direktori induk dari file konfigurasi (bukan inode file),
// sehingga atomic save (write tmp + rename), editor, maupun swap symlink
// (mis. Kubernetes ConfigMap) tetap terdeteksi.
type fileWatcher struct {
	w    *fsnotify.Watcher
	done chan struct{}

	mu       sync.Mutex
	targets  map[string]string   // path absolut file target -> path hasil resolve symlink terakhir
	linkDirs map[string]struct{} // direktori induk path target (wajib bisa di-watch)
	dirs     map[string]struct{} // direktori yang sedang di-watch (linkDirs + direktori target symlink)

	inCallback int32 // >0 saat goroutine watcher sedang menjalankan callback error user
	stopped    int32 // 1 setelah Close; goroutine watcher tidak lagi menjalankan reload
}

func newFileWatcher(files []string) (*fileWatcher, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("failed to create file watcher: %w", err)
	}
	fw := &fileWatcher{
		w:       w,
		done:    make(chan struct{}),
		targets: make(map[string]string),
		dirs:    make(map[string]struct{}),
	}
	if err := fw.setTargets(files); err != nil {
		w.Close()
		return nil, err
	}
	return fw, nil
}

// setTargets mengganti daftar file yang dipantau dan menyesuaikan direktori yang di-watch.
// Selain direktori induk path file, direktori target symlink juga di-watch sehingga
// perubahan in-place pada file target symlink (pola symlink per file) tetap terdeteksi.
func (fw *fileWatcher) setTargets(files []string) error {
	targets := make(map[string]string, len(files))
	linkDirs := make(map[string]struct{})
	for _, f := range files {
		abs, err := filepath.Abs(f)
		if err != nil {
			return fmt.Errorf("failed to get absolute path for %s: %w", f, err)
		}
		resolved, _ := filepath.EvalSymlinks(abs)
		targets[abs] = resolved
		linkDirs[filepath.Dir(abs)] = struct{}{}
	}

	fw.mu.Lock()
	defer fw.mu.Unlock()
	oldTargets, oldLinkDirs := fw.targets, fw.linkDirs
	fw.targets, fw.linkDirs = targets, linkDirs
	if err := fw.syncDirsLocked(); err != nil {
		fw.targets, fw.linkDirs = oldTargets, oldLinkDirs
		return err
	}
	return nil
}

// syncDirsLocked menyamakan direktori yang di-watch dengan linkDirs + direktori target symlink.
// Gagal watch linkDirs adalah error; gagal watch direktori target symlink diabaikan (best effort).
// Caller memegang fw.mu.
func (fw *fileWatcher) syncDirsLocked() error {
	desired := make(map[string]struct{}, len(fw.linkDirs)+len(fw.targets))
	for d := range fw.linkDirs {
		desired[d] = struct{}{}
	}
	for abs, resolved := range fw.targets {
		if resolved != "" && resolved != abs {
			desired[filepath.Dir(resolved)] = struct{}{}
		}
	}

	var added []string
	for d := range desired {
		if _, ok := fw.dirs[d]; ok {
			continue
		}
		if err := fw.w.Add(d); err != nil {
			if _, required := fw.linkDirs[d]; required {
				for _, a := range added {
					_ = fw.w.Remove(a)
				}
				return fmt.Errorf("failed to watch directory %s: %w", d, err)
			}
			delete(desired, d)
			continue
		}
		added = append(added, d)
	}
	for d := range fw.dirs {
		if _, ok := desired[d]; !ok {
			_ = fw.w.Remove(d)
		}
	}
	fw.dirs = desired
	return nil
}

// isTarget mengecek apakah path event adalah file target (path symlink maupun path targetnya).
func (fw *fileWatcher) isTarget(name string) bool {
	fw.mu.Lock()
	defer fw.mu.Unlock()
	for abs, last := range fw.targets {
		if name == abs || (last != "" && name == last) {
			return true
		}
	}
	return false
}

// checkResolved meng-update path resolve symlink setiap target. changed=true jika ada yang
// berubah (mis. swap symlink ..data ala Kubernetes); reload=true jika target baru ada.
func (fw *fileWatcher) checkResolved() (changed bool, reload bool) {
	fw.mu.Lock()
	defer fw.mu.Unlock()
	for abs, last := range fw.targets {
		resolved, _ := filepath.EvalSymlinks(abs)
		if resolved != last {
			fw.targets[abs] = resolved
			changed = true
			if resolved != "" {
				reload = true
			}
		}
	}
	return changed, reload
}

// resyncDirs menyinkronkan direktori yang di-watch. Dijalankan di goroutine terpisah:
// memanggil Add/Remove fsnotify dari goroutine yang membaca Events dapat deadlock.
func (fw *fileWatcher) resyncDirs() {
	fw.mu.Lock()
	defer fw.mu.Unlock()
	if atomic.LoadInt32(&fw.stopped) == 1 {
		return
	}
	_ = fw.syncDirsLocked()
}

// startWatcherLocked membuat watcher baru. Caller memegang c.watchMu.
func (c *Config) startWatcherLocked(files []string) error {
	fw, err := newFileWatcher(files)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.watcher = fw
	c.mu.Unlock()
	go c.runWatcher(fw)
	return nil
}

func (c *Config) runWatcher(fw *fileWatcher) {
	var timer *time.Timer
	var timerC <-chan time.Time
	pendingReload := false

	startTimer := func() {
		if timer != nil {
			timer.Stop()
		}
		timer = time.NewTimer(time.Duration(atomic.LoadInt64(&watchDebounce)))
		timerC = timer.C
	}
	poll := time.NewTicker(time.Duration(atomic.LoadInt64(&symlinkPollInterval)))
	defer poll.Stop()
	checkSymlinks := func() bool {
		changed, reload := fw.checkResolved()
		if changed {
			go fw.resyncDirs()
		}
		return reload
	}

	defer func() {
		if r := recover(); r != nil {
			c.reportError(fw, fmt.Errorf("config watcher panic recovered: %v", r))
		}
		if timer != nil {
			timer.Stop()
		}
		fw.w.Close()
		c.mu.Lock()
		if c.watcher == fw {
			c.watcher = nil
		}
		c.mu.Unlock()
		close(fw.done)
	}()

	for {
		if atomic.LoadInt32(&fw.stopped) == 1 {
			return
		}
		select {
		case ev, ok := <-fw.w.Events:
			if !ok {
				return
			}
			if ev.Op == fsnotify.Chmod {
				continue
			}
			if fw.isTarget(filepath.Clean(ev.Name)) || checkSymlinks() {
				// Event pada file target: debounce (timer di-reset setiap event).
				pendingReload = true
				startTimer()
			} else if timerC == nil {
				// Event lain di direktori yang di-watch (mis. pembuatan ..data_tmp): kqueue dapat
				// mengirim event ini SEBELUM rename symlink selesai dan tidak mengirim event lagi,
				// sehingga symlink diperiksa ulang saat timer berbunyi. Timer tidak di-reset oleh
				// event semacam ini agar direktori yang ramai tidak menunda reload tanpa batas.
				startTimer()
			}
		case <-poll.C:
			if checkSymlinks() {
				pendingReload = true
				startTimer()
			}
		case <-timerC:
			timerC = nil
			if atomic.LoadInt32(&fw.stopped) == 1 {
				return
			}
			if checkSymlinks() {
				pendingReload = true
			}
			if !pendingReload {
				continue
			}
			pendingReload = false
			if err := c.safeReload(); err != nil {
				c.reportError(fw, fmt.Errorf("config reload error: %w", err))
			}
		case err, ok := <-fw.w.Errors:
			if !ok {
				return
			}
			c.reportError(fw, fmt.Errorf("config watcher error: %w", err))
		}
	}
}

// safeReload menjalankan Reload dan mengubah panic menjadi error agar watcher tetap hidup.
func (c *Config) safeReload() (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic during reload: %v", r)
		}
	}()
	return c.Reload()
}

// reportError meneruskan error ke callback SetOnError jika ada, atau ke log standar.
func (c *Config) reportError(fw *fileWatcher, err error) {
	c.mu.RLock()
	fn := c.onError
	c.mu.RUnlock()
	if fn == nil {
		log.Printf("go-config: %v", err)
		return
	}
	if fw != nil {
		if h, ok := testHookBeforeErrorCallback.Load().(func()); ok && h != nil {
			h()
		}
		atomic.AddInt32(&fw.inCallback, 1)
		defer atomic.AddInt32(&fw.inCallback, -1)
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("go-config: OnError callback panic recovered: %v", r)
		}
	}()
	fn(err)
}

// detachWatcherLocked melepas watcher aktif dari Config, menandainya berhenti, dan menutup
// fsnotify. Caller memegang c.watchMu. Menunggu goroutine watcher dilakukan caller SETELAH
// c.watchMu dilepas (lihat waitWatcher), sehingga callback yang sedang berjalan di goroutine
// watcher tetap bisa memanggil Open/WatchAndReload/Close tanpa deadlock.
func (c *Config) detachWatcherLocked() (*fileWatcher, error) {
	c.mu.Lock()
	fw := c.watcher
	c.watcher = nil
	c.mu.Unlock()
	if fw == nil {
		return nil, nil
	}
	atomic.StoreInt32(&fw.stopped, 1)
	err := fw.w.Close()
	if errors.Is(err, fsnotify.ErrClosed) {
		err = nil
	}
	return fw, err
}

// waitWatcher menunggu goroutine watcher selesai. Tidak menunggu bila goroutine watcher sedang
// menjalankan callback error user (mis. Close dipanggil dari dalam callback itu sendiri);
// goroutine tersebut tetap berhenti tanpa reload lagi karena fw.stopped sudah di-set.
// Caller tidak boleh memegang lock Config apa pun.
func waitWatcher(fw *fileWatcher) {
	if fw == nil || atomic.LoadInt32(&fw.inCallback) != 0 {
		return
	}
	<-fw.done
}

// notifyReload menjalankan callback onReload secara asynchronous, serial (tidak pernah paralel),
// dan coalesced: reload yang terjadi saat callback berjalan memicu tepat satu pemanggilan lagi,
// sehingga callback terakhir selalu melihat state konfigurasi terbaru.
func (c *Config) notifyReload() {
	c.cbMu.Lock()
	if c.closed {
		c.cbMu.Unlock()
		return
	}
	if c.cbRunning {
		c.cbPending = true
		c.cbMu.Unlock()
		return
	}
	c.cbRunning = true
	c.cbMu.Unlock()
	go c.runReloadCallbacks()
}

func (c *Config) runReloadCallbacks() {
	for {
		// Pemeriksaan closed di bawah cbMu: setelah Close menandai closed, tidak ada
		// callback baru yang di-dispatch.
		c.cbMu.Lock()
		if c.closed {
			c.cbRunning, c.cbPending = false, false
			c.cbMu.Unlock()
			return
		}
		c.cbMu.Unlock()

		c.mu.RLock()
		fn := c.onReload
		c.mu.RUnlock()
		if fn != nil {
			func() {
				defer func() {
					if r := recover(); r != nil {
						c.reportError(nil, fmt.Errorf("OnReload callback panic recovered: %v", r))
					}
				}()
				fn()
			}()
		}

		c.cbMu.Lock()
		if !c.cbPending {
			c.cbRunning = false
			c.cbMu.Unlock()
			return
		}
		c.cbPending = false
		c.cbMu.Unlock()
	}
}
