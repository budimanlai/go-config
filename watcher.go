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

// fileWatcher memantau direktori induk dari file konfigurasi (bukan inode file),
// sehingga atomic save (write tmp + rename), editor, maupun swap symlink
// (mis. Kubernetes ConfigMap) tetap terdeteksi.
type fileWatcher struct {
	w    *fsnotify.Watcher
	done chan struct{}

	mu      sync.Mutex
	targets map[string]string   // path absolut file target -> path hasil resolve symlink terakhir
	dirs    map[string]struct{} // direktori yang sedang di-watch

	inCallback int32 // >0 saat goroutine watcher sedang menjalankan callback error user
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
func (fw *fileWatcher) setTargets(files []string) error {
	targets := make(map[string]string, len(files))
	dirs := make(map[string]struct{})
	for _, f := range files {
		abs, err := filepath.Abs(f)
		if err != nil {
			return fmt.Errorf("failed to get absolute path for %s: %w", f, err)
		}
		resolved, _ := filepath.EvalSymlinks(abs)
		targets[abs] = resolved
		dirs[filepath.Dir(abs)] = struct{}{}
	}

	fw.mu.Lock()
	defer fw.mu.Unlock()

	var added []string
	for d := range dirs {
		if _, ok := fw.dirs[d]; ok {
			continue
		}
		if err := fw.w.Add(d); err != nil {
			for _, a := range added {
				_ = fw.w.Remove(a)
			}
			return fmt.Errorf("failed to watch directory %s: %w", d, err)
		}
		added = append(added, d)
	}
	for d := range fw.dirs {
		if _, ok := dirs[d]; !ok {
			_ = fw.w.Remove(d)
		}
	}
	fw.dirs = dirs
	fw.targets = targets
	return nil
}

// relevant menentukan apakah event perlu memicu reload: event langsung pada file target,
// atau path resolve symlink salah satu target berubah.
func (fw *fileWatcher) relevant(ev fsnotify.Event) bool {
	if ev.Op == fsnotify.Chmod {
		return false
	}
	name := filepath.Clean(ev.Name)

	fw.mu.Lock()
	defer fw.mu.Unlock()
	hit := false
	if _, ok := fw.targets[name]; ok {
		hit = true
	}
	for abs, last := range fw.targets {
		resolved, _ := filepath.EvalSymlinks(abs)
		if resolved != last {
			fw.targets[abs] = resolved
			if resolved != "" {
				hit = true
			}
		}
	}
	return hit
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
		select {
		case ev, ok := <-fw.w.Events:
			if !ok {
				return
			}
			if fw.relevant(ev) {
				if timer != nil {
					timer.Stop()
				}
				timer = time.NewTimer(time.Duration(atomic.LoadInt64(&watchDebounce)))
				timerC = timer.C
			}
		case <-timerC:
			timerC = nil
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

// stopWatcherLocked menghentikan watcher aktif dan menunggu goroutine-nya selesai.
// Caller memegang c.watchMu.
func (c *Config) stopWatcherLocked() error {
	c.mu.Lock()
	fw := c.watcher
	c.watcher = nil
	c.mu.Unlock()
	if fw == nil {
		return nil
	}
	err := fw.w.Close()
	if errors.Is(err, fsnotify.ErrClosed) {
		err = nil
	}
	// Jangan menunggu bila dipanggil dari callback error yang berjalan di goroutine watcher itu sendiri.
	if atomic.LoadInt32(&fw.inCallback) == 0 {
		<-fw.done
	}
	return err
}

// notifyReload menjalankan callback onReload secara asynchronous, serial (tidak pernah paralel),
// dan coalesced: reload yang terjadi saat callback berjalan memicu tepat satu pemanggilan lagi,
// sehingga callback terakhir selalu melihat state konfigurasi terbaru.
func (c *Config) notifyReload() {
	c.cbMu.Lock()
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
