package config

import (
	"errors"
	"fmt"
	"log"
	"os"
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

// testHookBeforeErrorCallback (hanya di-set oleh test) dipanggil di goroutine dispatcher
// OnError tepat sebelum callback dijalankan, untuk mereproduksi race Close vs callback.
var testHookBeforeErrorCallback atomic.Value

// testHookWatchErr (hanya di-set oleh test) membuat pembuatan/pembaruan watcher gagal.
var testHookWatchErr atomic.Value

func injectedWatchErr() error {
	if e, ok := testHookWatchErr.Load().(error); ok && e != nil && e != errNoInjectedWatchErr {
		return e
	}
	return nil
}

var errNoInjectedWatchErr = errors.New("no injected watch error")

// maxErrorQueue membatasi antrean error yang menunggu callback OnError.
const maxErrorQueue = 64

// fileWatcher memantau direktori induk dari file konfigurasi (bukan inode file),
// sehingga atomic save (write tmp + rename), editor, maupun swap symlink
// (mis. Kubernetes ConfigMap) tetap terdeteksi.
type fileWatcher struct {
	w    *fsnotify.Watcher
	done chan struct{}

	mu       sync.Mutex
	targets  map[string]string      // path absolut file target -> path hasil resolve symlink terakhir
	linkDirs map[string]struct{}    // direktori induk path target (wajib bisa di-watch, atau fallback ke file)
	watched  map[string]struct{}    // path yang sedang di-watch fsnotify (direktori, atau file sebagai fallback)
	stats    map[string]os.FileInfo // stat terakhir tiap target (polling cadangan)

	stopped int32 // 1 setelah Close; goroutine watcher tidak lagi menjalankan reload
}

func newFileWatcher(files []string) (*fileWatcher, error) {
	if err := injectedWatchErr(); err != nil {
		return nil, err
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("failed to create file watcher: %w", err)
	}
	fw := &fileWatcher{
		w:       w,
		done:    make(chan struct{}),
		targets: make(map[string]string),
		watched: make(map[string]struct{}),
		stats:   make(map[string]os.FileInfo),
	}
	if err := fw.setTargets(files); err != nil {
		w.Close()
		return nil, err
	}
	return fw, nil
}

// setTargets mengganti daftar file yang dipantau dan menyesuaikan path yang di-watch.
// Selain direktori induk path file, direktori target symlink juga di-watch sehingga
// perubahan in-place pada file target symlink (pola symlink per file) tetap terdeteksi.
func (fw *fileWatcher) setTargets(files []string) error {
	if err := injectedWatchErr(); err != nil {
		return err
	}
	targets := make(map[string]string, len(files))
	linkDirs := make(map[string]struct{})
	stats := make(map[string]os.FileInfo, len(files))
	for _, f := range files {
		abs, err := filepath.Abs(f)
		if err != nil {
			return fmt.Errorf("failed to get absolute path for %s: %w", f, err)
		}
		resolved, _ := filepath.EvalSymlinks(abs)
		targets[abs] = resolved
		linkDirs[filepath.Dir(abs)] = struct{}{}
		if fi, err := os.Stat(abs); err == nil {
			stats[abs] = fi
		}
	}

	fw.mu.Lock()
	defer fw.mu.Unlock()
	oldTargets, oldLinkDirs, oldStats := fw.targets, fw.linkDirs, fw.stats
	fw.targets, fw.linkDirs, fw.stats = targets, linkDirs, stats
	if err := fw.syncWatchesLocked(); err != nil {
		fw.targets, fw.linkDirs, fw.stats = oldTargets, oldLinkDirs, oldStats
		return err
	}
	return nil
}

// syncWatchesLocked menyamakan path yang di-watch dengan linkDirs + direktori target symlink.
//
//   - Direktori dideduplikasi berdasarkan path kanonis: di macOS `/var/...` dan `/private/var/...`
//     adalah direktori yang sama, dan kqueue akan membuka FD untuk setiap entri dua kali.
//   - Jika direktori induk tidak bisa di-watch (mis. kqueue gagal karena ada symlink rusak di
//     direktori itu, atau kehabisan FD), file target di direktori tersebut di-watch langsung
//     sebagai fallback; perubahan yang tidak menghasilkan event tetap tertangkap polling stat.
//   - Gagal watch direktori target symlink diabaikan (best effort).
//
// Caller memegang fw.mu.
func (fw *fileWatcher) syncWatchesLocked() error {
	desired := make(map[string]struct{}, len(fw.linkDirs)+len(fw.targets))
	canonical := make(map[string]struct{}, len(fw.linkDirs)+len(fw.targets))
	var order []string
	for d := range fw.linkDirs {
		canon := d
		if c, err := filepath.EvalSymlinks(d); err == nil {
			canon = c
		}
		if _, dup := canonical[canon]; dup {
			continue
		}
		canonical[canon] = struct{}{}
		desired[d] = struct{}{}
		order = append(order, d)
	}
	for _, resolved := range fw.targets {
		if resolved == "" {
			continue
		}
		rd := filepath.Dir(resolved) // sudah kanonis (hasil EvalSymlinks)
		if _, dup := canonical[rd]; dup {
			continue
		}
		canonical[rd] = struct{}{}
		desired[rd] = struct{}{}
		order = append(order, rd)
	}

	var added []string
	rollback := func() {
		for _, a := range added {
			_ = fw.w.Remove(a)
		}
	}
	for _, d := range order {
		if _, ok := fw.watched[d]; ok {
			continue
		}
		err := fw.w.Add(d)
		if err == nil {
			added = append(added, d)
			continue
		}
		delete(desired, d)
		if _, required := fw.linkDirs[d]; !required {
			continue
		}
		// Fallback: watch file target di direktori ini secara langsung.
		for abs := range fw.targets {
			if filepath.Dir(abs) != d {
				continue
			}
			if _, ok := fw.watched[abs]; !ok {
				if ferr := fw.w.Add(abs); ferr != nil {
					rollback()
					return fmt.Errorf("failed to watch directory %s (%v) or file %s: %w", d, err, abs, ferr)
				}
				added = append(added, abs)
			}
			desired[abs] = struct{}{}
		}
	}
	for p := range fw.watched {
		if _, ok := desired[p]; !ok {
			_ = fw.w.Remove(p)
		}
	}
	fw.watched = desired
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

// checkStats membandingkan stat tiap target dengan stat terakhir (inode, ukuran, mtime).
// Mengembalikan true jika ada target yang berubah dan masih ada (siap di-reload).
func (fw *fileWatcher) checkStats() bool {
	fw.mu.Lock()
	defer fw.mu.Unlock()
	reload := false
	for abs := range fw.targets {
		prev := fw.stats[abs]
		fi, err := os.Stat(abs)
		if err != nil {
			delete(fw.stats, abs)
			continue
		}
		if prev == nil || !os.SameFile(prev, fi) || prev.Size() != fi.Size() || !prev.ModTime().Equal(fi.ModTime()) {
			fw.stats[abs] = fi
			reload = true
		}
	}
	return reload
}

// refreshStats menyimpan stat terkini tiap target (dipanggil sebelum reload, sehingga
// perubahan sesudahnya tetap terdeteksi polling).
func (fw *fileWatcher) refreshStats() {
	fw.mu.Lock()
	defer fw.mu.Unlock()
	for abs := range fw.targets {
		if fi, err := os.Stat(abs); err == nil {
			fw.stats[abs] = fi
		} else {
			delete(fw.stats, abs)
		}
	}
}

// resyncWatches menyinkronkan path yang di-watch. Dijalankan di goroutine terpisah:
// memanggil Add/Remove fsnotify dari goroutine yang membaca Events dapat deadlock.
func (fw *fileWatcher) resyncWatches() {
	fw.mu.Lock()
	defer fw.mu.Unlock()
	if atomic.LoadInt32(&fw.stopped) == 1 {
		return
	}
	_ = fw.syncWatchesLocked()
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
			go fw.resyncWatches()
		}
		return reload
	}

	defer func() {
		if r := recover(); r != nil {
			c.reportError(fmt.Errorf("config watcher panic recovered: %v", r))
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
			// Polling cadangan: swap symlink yang tidak menghasilkan event (kqueue), serta
			// perubahan file saat hanya fallback watch per file yang aktif.
			if checkSymlinks() || fw.checkStats() {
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
			fw.refreshStats()
			if err := c.safeReload(); err != nil {
				c.reportError(fmt.Errorf("config reload error: %w", err))
			}
		case err, ok := <-fw.w.Errors:
			if !ok {
				return
			}
			c.reportError(fmt.Errorf("config watcher error: %w", err))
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
// Callback TIDAK dijalankan di goroutine watcher (pembaca Events fsnotify), melainkan di
// dispatcher serial terpisah, sehingga callback boleh memanggil Open/WatchAndReload/Close
// tanpa memanggil Add/Remove fsnotify dari goroutine pembaca Events, dan Close selalu bisa
// menunggu goroutine watcher selesai.
func (c *Config) reportError(err error) {
	c.mu.RLock()
	fn := c.onError
	c.mu.RUnlock()
	if fn == nil {
		log.Printf("go-config: %v", err)
		return
	}

	c.errMu.Lock()
	if len(c.errQueue) >= maxErrorQueue {
		log.Printf("go-config: OnError queue full, dropping: %v", c.errQueue[0])
		c.errQueue = c.errQueue[1:]
	}
	c.errQueue = append(c.errQueue, err)
	if c.errRunning {
		c.errMu.Unlock()
		return
	}
	c.errRunning = true
	c.errMu.Unlock()
	go c.runErrorCallbacks()
}

func (c *Config) runErrorCallbacks() {
	for {
		c.errMu.Lock()
		if len(c.errQueue) == 0 {
			c.errRunning = false
			c.errMu.Unlock()
			return
		}
		err := c.errQueue[0]
		c.errQueue = c.errQueue[1:]
		c.errMu.Unlock()

		c.cbMu.Lock()
		closed := c.closed
		c.cbMu.Unlock()
		if closed {
			continue // setelah Close tidak ada callback baru yang di-dispatch
		}

		c.mu.RLock()
		fn := c.onError
		c.mu.RUnlock()
		if fn == nil {
			log.Printf("go-config: %v", err)
			continue
		}
		if h, ok := testHookBeforeErrorCallback.Load().(func()); ok && h != nil {
			h()
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("go-config: OnError callback panic recovered: %v", r)
				}
			}()
			fn(err)
		}()
	}
}

// detachWatcherLocked melepas watcher aktif dari Config, menandainya berhenti, dan menutup
// fsnotify. Caller memegang c.watchMu. Menunggu goroutine watcher dilakukan caller SETELAH
// c.watchMu dilepas (lihat waitWatcher).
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

// waitWatcher menunggu goroutine watcher selesai. Goroutine watcher tidak pernah menjalankan
// callback user (OnReload dan OnError punya dispatcher sendiri), sehingga penantian ini selalu
// selesai. Caller tidak boleh memegang lock Config apa pun.
func waitWatcher(fw *fileWatcher) {
	if fw == nil {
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
						c.reportError(fmt.Errorf("OnReload callback panic recovered: %v", r))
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
