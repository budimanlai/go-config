package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
)

// Config menyimpan konfigurasi hasil parsing file .ini / .json dalam bentuk key flat
// (dot notation). Aman dipakai bersamaan dari banyak goroutine.
type Config struct {
	storage  map[string]string
	file     []string
	mu       sync.RWMutex // Thread safety untuk storage, file, callback, dan watcher
	onReload func()       // Callback yang akan dipanggil setelah reload
	onError  func(error)  // Callback untuk error dari watcher/reload otomatis

	loadMu  sync.Mutex   // Serialisasi Open/Reload agar hasil parse tidak saling menimpa
	watchMu sync.Mutex   // Serialisasi start/stop watcher
	watcher *fileWatcher // Watcher aktif (nil jika tidak sedang memantau)

	typeCache   map[reflect.Type]*typeNode // Cache reflection per tipe Go (bukan per nama tipe)
	typeCacheMu sync.RWMutex               // Mutex untuk type cache

	cbMu      sync.Mutex // State dispatcher callback onReload
	cbRunning bool
	cbPending bool
	closed    bool // true setelah Close (sampai Open berikutnya): callback onReload/onError tidak di-dispatch

	errMu      sync.Mutex // Antrean dispatcher callback onError
	errQueue   []error
	errRunning bool
}

// SetOnReload untuk mendaftarkan callback yang akan dipanggil setelah reload berhasil.
// Callback dijalankan asynchronous, tidak pernah paralel dengan dirinya sendiri, dan
// beberapa reload beruntun dapat digabung menjadi satu pemanggilan (selalu dengan state terbaru).
func (c *Config) SetOnReload(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onReload = fn
}

// SetOnError mendaftarkan callback untuk error yang terjadi di background (reload otomatis
// oleh watcher, error fsnotify, panic callback). Jika tidak di-set, error ditulis ke log standar.
// Callback dipanggil dari goroutine watcher; hindari operasi blocking yang lama di dalamnya.
func (c *Config) SetOnError(fn func(error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onError = fn
}

// Open membaca file config dan mulai memantau perubahannya.
// Semua file di-parse terlebih dahulu; storage hanya diganti jika seluruh file berhasil di-parse.
// Open boleh dipanggil ulang: storage diganti dan daftar file yang di-watch diperbarui.
func (c *Config) Open(file ...string) error {
	if len(file) == 0 {
		return errors.New("config file path cannot be empty")
	}
	files := append([]string(nil), file...)

	c.loadMu.Lock()
	defer c.loadMu.Unlock()
	next, err := loadFiles(files)
	if err != nil {
		return err
	}

	// Siapkan watcher untuk file baru SEBELUM mengganti storage/file: jika gagal, Open
	// mengembalikan error dan state lama (storage, file, watcher) tetap utuh.
	c.watchMu.Lock()
	c.mu.RLock()
	fw := c.watcher
	c.mu.RUnlock()
	var started *fileWatcher
	if fw != nil {
		err = fw.setTargets(files)
	} else {
		started, err = newFileWatcher(files)
	}
	if err != nil {
		c.watchMu.Unlock()
		return err
	}

	c.mu.Lock()
	c.storage = next
	c.file = files
	if started != nil {
		c.watcher = started
	}
	c.mu.Unlock()

	c.cbMu.Lock()
	c.closed = false
	c.cbMu.Unlock()

	if started != nil {
		go c.runWatcher(started)
	}
	c.watchMu.Unlock()

	c.typeCacheMu.Lock()
	if c.typeCache == nil {
		c.typeCache = make(map[reflect.Type]*typeNode)
	}
	c.typeCacheMu.Unlock()
	return nil
}

// GetString retrieves a string property from the configuration.
// If the property does not exist or is empty, it returns an empty string.
func (c *Config) GetString(name string) string {
	return c.GetStringOr(name, "")
}

// Read string property or retun defValue if property is not exists or empty
func (c *Config) GetStringOr(name string, defValue string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if val, ok := c.storage[name]; ok && val != "" {
		return val
	}
	return defValue
}

// Read integer property. If property is not exists or empty will return 0
func (c *Config) GetInt(name string) int {
	return c.GetIntOr(name, 0)
}

// Read integer property or return defValue if property is not exists or empty
func (c *Config) GetIntOr(name string, defValue int) int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if val, ok := c.storage[name]; ok {
		r, e := strconv.Atoi(val)
		if e != nil {
			return defValue
		}

		return r
	}
	return defValue
}

// Read boolean property. If property is not exists or empty will return false
func (c *Config) GetBool(name string) bool {
	return c.GetBoolOr(name, false)
}

// Read boolean property or return defValue if property is not exists or empty
func (c *Config) GetBoolOr(name string, defValue bool) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if val, ok := c.storage[name]; ok && val != "" {
		r, err := strconv.ParseBool(val)
		if err != nil {
			return defValue
		}
		return r
	}
	return defValue
}

// Read float32 property. If property is not exists or empty will return 0
func (c *Config) GetFloat32(name string) float32 {
	return c.GetFloat32Or(name, 0)
}

// Read float32 property or return defValue if property is not exists or empty
func (c *Config) GetFloat32Or(name string, defValue float32) float32 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if val, ok := c.storage[name]; ok && val != "" {
		r, err := strconv.ParseFloat(val, 32)
		if err != nil {
			return defValue
		}
		return float32(r)
	}
	return defValue
}

// Read float64 property. If property is not exists or empty will return 0
func (c *Config) GetFloat64(name string) float64 {
	return c.GetFloat64Or(name, 0)
}

// Read float64 property or return defValue if property is not exists or empty
func (c *Config) GetFloat64Or(name string, defValue float64) float64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if val, ok := c.storage[name]; ok && val != "" {
		r, err := strconv.ParseFloat(val, 64)
		if err != nil {
			return defValue
		}
		return r
	}
	return defValue
}

// Reload membaca ulang file config terakhir yang dibuka.
// File di-parse ke map baru di luar lock; storage aktif hanya diganti (swap atomik)
// jika seluruh file berhasil di-parse. Jika gagal, konfigurasi lama tetap dipakai.
func (c *Config) Reload() error {
	c.loadMu.Lock()
	c.mu.RLock()
	files := append([]string(nil), c.file...)
	c.mu.RUnlock()

	if len(files) == 0 {
		c.loadMu.Unlock()
		return errors.New("no config file to reload")
	}

	next, err := loadFiles(files)
	if err != nil {
		c.loadMu.Unlock()
		return err
	}
	c.mu.Lock()
	c.storage = next
	c.mu.Unlock()
	c.loadMu.Unlock()

	c.notifyReload()
	return nil
}

// WatchAndReload memonitor file config dan otomatis reload jika file berubah.
// Aman dipanggil berulang kali: jika watcher sudah aktif, daftar file yang dipantau
// disinkronkan dengan file terakhir yang dibuka.
func (c *Config) WatchAndReload() error {
	c.watchMu.Lock()
	defer c.watchMu.Unlock()

	c.mu.RLock()
	files := append([]string(nil), c.file...)
	fw := c.watcher
	c.mu.RUnlock()

	if len(files) == 0 {
		return errors.New("no config file to watch")
	}
	if fw != nil {
		return fw.setTargets(files)
	}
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

func (c *Config) GetArrayString(prefix string) []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var arr []string
	for i := 0; ; i++ {
		key := prefix + "." + strconv.Itoa(i)
		val, ok := c.storage[key]
		if !ok {
			break
		}
		arr = append(arr, val)
	}
	return arr
}

// GetArrayToStruct mengisi slice dari array yang sudah di-flatten, dengan konversi
// type-aware berdasarkan tipe elemen slice (string berisi angka tetap string) dan
// dukungan nested object di dalam elemen.
// Contoh: GetArrayToStruct("servers", &[]Server{})
func (c *Config) GetArrayToStruct(prefix string, out interface{}) error {
	c.mu.RLock()
	data := c.nestedFor(prefix+".", out)
	c.mu.RUnlock()

	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// GetArrayObject mengambil array of object dari config yang sudah di-flatten.
// Contoh: jika JSON berisi "servers": [{"host":"a"},{"host":"b"}],
// maka GetArrayObject("servers", []string{"host"}) akan mengembalikan:
// []map[string]string{ {"host":"a"}, {"host":"b"} }
// Contoh penggunaan:
// servers := cfg.GetArrayObject("servers", []string{"host", "port"})
// servers[0]["host"], servers[0]["port"], dst
func (c *Config) GetArrayObject(prefix string, fields []string) []map[string]string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var arr []map[string]string
	for i := 0; ; i++ {
		obj := make(map[string]string)
		found := false
		base := prefix + "." + strconv.Itoa(i) + "."
		for _, field := range fields {
			if val, ok := c.storage[base+field]; ok {
				obj[field] = val
				found = true
			}
		}
		if !found {
			break
		}
		arr = append(arr, obj)
	}
	return arr
}

// GetArrayObjectAuto mengambil array of object dari config yang sudah di-flatten
// tanpa perlu menentukan field-nya. Fungsi ini akan otomatis mencari semua field
// yang ada pada setiap objek berdasarkan prefix yang diberikan.
// Contoh: jika JSON berisi "servers": [{"host":"a"},{"host":"b"}],
// maka GetArrayObjectAuto("servers") akan mengembalikan:
// []map[string]interface{}{{"host":"a"}, {"host":"b"}}
func (c *Config) GetArrayObjectAuto(prefix string) []map[string]interface{} {
	c.mu.RLock()
	defer c.mu.RUnlock()

	// Satu pass O(M) atas storage, dikelompokkan per index.
	base := prefix + "."
	byIndex := make(map[int]map[string]interface{})
	for key, val := range c.storage {
		if !strings.HasPrefix(key, base) {
			continue
		}
		rest := key[len(base):]
		dot := strings.IndexByte(rest, '.')
		if dot <= 0 || dot == len(rest)-1 {
			continue
		}
		idx, err := strconv.Atoi(rest[:dot])
		if err != nil || idx < 0 || strconv.Itoa(idx) != rest[:dot] {
			continue
		}
		obj, ok := byIndex[idx]
		if !ok {
			obj = make(map[string]interface{})
			byIndex[idx] = obj
		}
		obj[rest[dot+1:]] = val
	}

	var arr []map[string]interface{}
	for i := 0; ; i++ {
		obj, ok := byIndex[i]
		if !ok {
			break
		}
		arr = append(arr, obj)
	}
	return arr
}

// GetAll mengembalikan copy dari semua setting yang sudah di-load.
// Mengembalikan map[string]string yang berisi semua key-value pairs.
func (c *Config) GetAll() map[string]string {
	c.mu.RLock()
	defer c.mu.RUnlock()

	// Buat copy dari storage untuk mencegah modifikasi dari luar
	result := make(map[string]string, len(c.storage))
	for key, value := range c.storage {
		result[key] = value
	}
	return result
}

// GetAllAsInterface mengembalikan copy dari semua setting yang sudah di-load
// dengan mencoba mengkonversi nilai ke tipe data yang sesuai (int, float64, bool, string).
// Mengembalikan map[string]interface{} yang berisi semua key-value pairs.
func (c *Config) GetAllAsInterface() map[string]interface{} {
	c.mu.RLock()
	defer c.mu.RUnlock()

	// Buat copy dari storage dengan konversi tipe data
	result := make(map[string]interface{}, len(c.storage))
	for key, value := range c.storage {
		// Coba konversi ke tipe data yang sesuai
		if ival, err := strconv.Atoi(value); err == nil {
			result[key] = ival
		} else if fval, ok := parseFiniteFloat(value); ok {
			result[key] = fval
		} else if strings.EqualFold(value, "true") {
			result[key] = true
		} else if strings.EqualFold(value, "false") {
			result[key] = false
		} else {
			result[key] = value
		}
	}
	return result
}

// GetAllAsJSON mengembalikan semua setting dalam format JSON string.
// Nilai akan dikonversi ke tipe data yang sesuai sebelum di-marshal ke JSON.
func (c *Config) GetAllAsJSON() (string, error) {
	data := c.GetAllAsInterface()
	jsonBytes, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return "", err
	}
	return string(jsonBytes), nil
}

// GetAllKeys mengembalikan slice yang berisi semua key yang tersedia di config.
func (c *Config) GetAllKeys() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()

	keys := make([]string, 0, len(c.storage))
	for key := range c.storage {
		keys = append(keys, key)
	}
	return keys
}

// MapToStruct memetakan semua setting ke struct flat yang diberikan.
// Fungsi ini menggunakan tag JSON berisi key config lengkap (dot notation);
// struct bertingkat tidak didukung (gunakan MapToStructNested).
// Contoh penggunaan:
//
//	type AppConfig struct {
//	    DatabaseHost string `json:"database.host"`
//	    DatabasePort int    `json:"database.port"`
//	    AppName      string `json:"app.name"`
//	    AppDebug     bool   `json:"app.debug"`
//	}
//	var config AppConfig
//	err := cfg.MapToStruct(&config)
func (c *Config) MapToStruct(out interface{}) error {
	// Konversi type-aware berdasarkan tipe field target (key flat = nama tag json),
	// sehingga string berisi angka tetap string untuk field string.
	node := c.typeNodeFor(out)
	c.mu.RLock()
	data := make(map[string]interface{}, len(c.storage))
	for key, value := range c.storage {
		var target *typeNode
		if node != nil {
			switch node.kind {
			case reflect.Struct:
				target = node.field(key)
			case reflect.Map:
				target = node.elem
			}
		}
		data[key] = convertLeaf(value, target)
	}
	c.mu.RUnlock()

	// Marshal ke JSON dulu
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("error marshaling config data: %w", err)
	}

	// Unmarshal ke struct
	if err := json.Unmarshal(jsonBytes, out); err != nil {
		return fmt.Errorf("error unmarshaling to struct: %w", err)
	}

	return nil
}

// MapToStructFlat memetakan semua setting ke struct dengan struktur flat.
// Fungsi ini cocok untuk struct yang field-nya langsung menggunakan key config sebagai tag JSON.
// Contoh penggunaan:
//
//	type FlatConfig struct {
//	    DatabaseHost string `json:"database.host"`
//	    DatabasePort int    `json:"database.port"`
//	    AppName      string `json:"app.name"`
//	    AppDebug     bool   `json:"app.debug"`
//	}
//	var config FlatConfig
//	err := cfg.MapToStructFlat(&config)
func (c *Config) MapToStructFlat(out interface{}) error {
	c.mu.RLock()
	defer c.mu.RUnlock()

	// Gunakan reflection untuk mengisi struct
	val := reflect.ValueOf(out)
	if val.Kind() != reflect.Ptr || val.Elem().Kind() != reflect.Struct {
		return errors.New("output must be a pointer to struct")
	}

	structVal := val.Elem()
	structType := structVal.Type()

	for i := 0; i < structVal.NumField(); i++ {
		field := structVal.Field(i)
		fieldType := structType.Field(i)

		// Skip field yang tidak bisa di-set
		if !field.CanSet() {
			continue
		}

		// Ambil tag JSON untuk mendapatkan key config
		jsonTag := fieldType.Tag.Get("json")
		if jsonTag == "" || jsonTag == "-" {
			continue
		}

		// Parse tag JSON (ambil bagian pertama sebelum koma)
		configKey := strings.Split(jsonTag, ",")[0]

		// Ambil nilai dari storage
		configValue, exists := c.storage[configKey]
		if !exists {
			continue
		}

		// Set nilai ke field berdasarkan tipe data
		if err := setFieldValue(field, configValue); err != nil {
			return fmt.Errorf("error setting field %s: %w", fieldType.Name, err)
		}
	}

	return nil
}

// numErr mengambil alasan error strconv tanpa menyertakan nilai mentah
// (nilai bisa berupa secret dan tidak boleh bocor ke log).
func numErr(err error) error {
	var ne *strconv.NumError
	if errors.As(err, &ne) {
		return ne.Err
	}
	return err
}

// Helper function untuk set nilai field berdasarkan tipe data.
// Parsing memakai ukuran bit field sehingga overflow dikembalikan sebagai error,
// bukan dipotong diam-diam.
func setFieldValue(field reflect.Value, value string) error {
	switch field.Kind() {
	case reflect.String:
		field.SetString(value)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		intVal, err := strconv.ParseInt(value, 10, field.Type().Bits())
		if err != nil {
			return fmt.Errorf("cannot convert value to %s: %w", field.Kind(), numErr(err))
		}
		field.SetInt(intVal)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		uintVal, err := strconv.ParseUint(value, 10, field.Type().Bits())
		if err != nil {
			return fmt.Errorf("cannot convert value to %s: %w", field.Kind(), numErr(err))
		}
		field.SetUint(uintVal)
	case reflect.Float32, reflect.Float64:
		floatVal, err := strconv.ParseFloat(value, field.Type().Bits())
		if err != nil {
			return fmt.Errorf("cannot convert value to %s: %w", field.Kind(), numErr(err))
		}
		field.SetFloat(floatVal)
	case reflect.Bool:
		boolVal, err := strconv.ParseBool(value)
		if err != nil {
			return fmt.Errorf("cannot convert value to bool: %w", numErr(err))
		}
		field.SetBool(boolVal)
	default:
		return fmt.Errorf("unsupported field type: %s", field.Kind())
	}
	return nil
}

// MapToStructNested memetakan semua setting ke struct dengan struktur nested/bertingkat.
// Konversi bersifat type-aware (berdasarkan tipe field target, termasuk slice/array bersarang,
// []*T, map[string]T, field tanpa tag json, dan embedded struct) dengan cache reflection per tipe.
func (c *Config) MapToStructNested(out interface{}) error {
	c.mu.RLock()
	nestedData := c.nestedFor("", out)
	c.mu.RUnlock()

	jsonBytes, err := json.Marshal(nestedData)
	if err != nil {
		return fmt.Errorf("error marshaling nested data: %w", err)
	}

	if err := json.Unmarshal(jsonBytes, out); err != nil {
		return fmt.Errorf("error unmarshaling to nested struct: %w", err)
	}

	return nil
}

// MapToStructAdvanced memetakan setting ke struct dengan dukungan untuk:
// 1. Nested struct dengan tag JSON
// 2. Flat mapping dengan dot notation
// 3. Array/slice/map mapping
// Fungsi ini otomatis mendeteksi apakah struct menggunakan nested atau flat mapping.
// Jika struct campuran (field nested dan field bertag dot notation), keduanya diisi.
func (c *Config) MapToStructAdvanced(out interface{}) error {
	val := reflect.ValueOf(out)
	if val.Kind() != reflect.Ptr || val.Elem().Kind() != reflect.Struct {
		return errors.New("output must be a pointer to struct")
	}

	structType := val.Elem().Type()
	useNested, hasFlat := c.detectNestedStructure(structType)
	if !useNested {
		return c.MapToStructFlat(out)
	}
	if err := c.MapToStructNested(out); err != nil {
		return err
	}
	if hasFlat {
		return c.MapToStructFlat(out)
	}
	return nil
}

// detectNestedStructure mendeteksi apakah struct membutuhkan mapping nested
// (field struct/slice/array/map atau pointer ke salah satunya, dengan tag tanpa titik)
// dan apakah struct juga memiliki field bertag dot notation (flat).
func (c *Config) detectNestedStructure(structType reflect.Type) (nested bool, flat bool) {
	for i := 0; i < structType.NumField(); i++ {
		field := structType.Field(i)
		if !field.IsExported() {
			continue
		}
		jsonTag := field.Tag.Get("json")
		if jsonTag == "-" {
			continue
		}
		name := strings.Split(jsonTag, ",")[0]
		if strings.Contains(name, ".") {
			flat = true
			continue
		}
		ft := field.Type
		for ft.Kind() == reflect.Ptr {
			ft = ft.Elem()
		}
		switch ft.Kind() {
		case reflect.Struct, reflect.Slice, reflect.Array, reflect.Map:
			nested = true
		}
	}
	return nested, flat
}

// Stats returns usage statistics for monitoring in production
type ConfigStats struct {
	StorageSize  int  `json:"storage_size"`
	FilesWatched int  `json:"files_watched"`
	CacheSize    int  `json:"cache_size"`
	IsWatching   bool `json:"is_watching"`
}

// GetStats returns current configuration statistics for monitoring
func (c *Config) GetStats() ConfigStats {
	c.mu.RLock()
	storageSize := len(c.storage)
	filesWatched := len(c.file)
	isWatching := c.watcher != nil
	c.mu.RUnlock()

	c.typeCacheMu.RLock()
	cacheSize := len(c.typeCache)
	c.typeCacheMu.RUnlock()

	return ConfigStats{
		StorageSize:  storageSize,
		FilesWatched: filesWatched,
		CacheSize:    cacheSize,
		IsWatching:   isWatching,
	}
}

// ClearCache clears the type reflection cache (useful for long-running processes)
func (c *Config) ClearCache() {
	c.typeCacheMu.Lock()
	defer c.typeCacheMu.Unlock()

	// Clear but don't nil - reuse the map
	for k := range c.typeCache {
		delete(c.typeCache, k)
	}
}

// Close menghentikan file watcher (menunggu goroutine-nya selesai) dan membersihkan
// type cache. Aman dipanggil berkali-kali, termasuk dari dalam callback OnReload/OnError.
// Setelah Close mulai berjalan, tidak ada callback OnReload baru yang di-dispatch (callback
// yang sudah berjalan sebelumnya dibiarkan selesai). Setelah Close, Open dapat dipanggil lagi.
func (c *Config) Close() error {
	c.cbMu.Lock()
	c.closed = true
	c.cbMu.Unlock()

	c.watchMu.Lock()
	fw, err := c.detachWatcherLocked()
	c.watchMu.Unlock()
	waitWatcher(fw) // di luar lock: callback di goroutine watcher boleh memanggil method Config

	c.typeCacheMu.Lock()
	c.typeCache = nil
	c.typeCacheMu.Unlock()

	return err
}
