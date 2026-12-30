# Changelog

Semua perubahan penting dalam proyek ini akan didokumentasikan dalam file ini.

Format berdasarkan [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
dan proyek ini mengikuti [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [0.0.6] - Belum dirilis

Rilis perbaikan keamanan & bug hasil audit (code review & security audit 2026-12-30).
API publik tetap kompatibel; perubahan perilaku dicatat di bagian "Perubahan Perilaku".

### 🔒 Keamanan
- **Kritis**: Direktif `include` INI kini dibatasi ke direktori file INI utama (path dikanonisasi dengan `filepath.Abs` + `EvalSymlinks`); traversal (`include ../../.env`, path absolut di luar direktori, symlink keluar direktori) ditolak dengan error.
- **Kritis**: Rekursi `include` tak berujung dicegah: deteksi siklus berbasis path kanonis dan batas kedalaman 10 level. Include ke file top-level yang sudah dibuka tetap di-skip seperti sebelumnya.
- Regex `include` kini mewajibkan whitespace setelah `include` (`include_dir = x` tidak lagi dianggap include).
- Pesan error `MapToStructFlat` tidak lagi menyertakan nilai mentah (mencegah kebocoran secret ke log).

### 🐛 Diperbaiki
- **Kritis**: Panic `slice bounds out of range [1:0]` pada nilai INI berisi satu tanda kutip (`password = "`).
- **Kritis**: `Reload()` tidak lagi mengosongkan konfigurasi sebelum parsing berhasil. Semua file di-parse ke map baru di luar lock lalu di-swap atomik; jika gagal, konfigurasi lama tetap dipakai.
- **Kritis**: Angka JSON >= 1.000.000 tidak lagi menjadi notasi ilmiah (`1.048576e+06`); integer disimpan persis (termasuk int64 > 2^53) via `json.Decoder.UseNumber`.
- **Kritis**: JSON `null` tidak lagi disimpan sebagai string `"<nil>"`; nested array (`[[1,2],[3,4]]`) di-flatten menjadi `matrix.0.0` (bukan `matrix.0..0`) dan dapat dipetakan ke `[][]T`.
- **Tinggi**: Data race / `fatal error: concurrent map read and map write` di `Open()`; `Open` dan `Reload` kini diserialisasi dan storage diganti atomik di bawah lock.
- **Tinggi**: Kolisi cache reflection: `typeCache` kini di-key dengan `reflect.Type` (bukan `Type.String()`), sehingga dua tipe bernama sama dari paket/fungsi berbeda tidak saling menimpa.
- **Tinggi**: Fallback auto-detect tipe memeriksa integer/float sebelum boolean dan hanya menerima literal `true`/`false`, sehingga `"0"`/`"1"` tetap angka dan `"t"`/`"f"` tetap string.
- **Tinggi**: File watcher tidak lagi mati setelah atomic save/`rename`: watcher memantau direktori induk dan memfilter file target, serta mendeteksi swap symlink (Kubernetes ConfigMap). Event di-debounce, callback `onReload` diserialisasi, `IsWatching` di-reset saat watcher berhenti, dan panic saat reload tidak mematikan watcher.
- **Sedang**: `Close()` kini selalu membersihkan type cache dan menunggu goroutine watcher selesai (sebelumnya return lebih awal).
- **Sedang**: `MapToStructAdvanced` mendeteksi field slice/array/map/pointer sebagai nested; struct campuran (nested + tag dot notation) diisi keduanya.
- **Sedang**: `MapToStructFlat` mengembalikan error saat overflow (mis. `uint16` = 70000) alih-alih memotong nilai diam-diam.
- **Sedang**: Parser INI menerima nama section/key dengan `_`, `-`, `.` (sebelumnya `[database_replica]` diabaikan dan menimpa `[database]`), dan nilai quoted berisi `#`/`//` tidak lagi terpotong.
- **Sedang**: Mapping type-aware mendukung `[]*T`, `[]*int`, `map[string]T`, field exported tanpa tag `json`, embedded struct, tipe rekursif, dan tidak lagi mengubah map berkey numerik (`map[string]string{"0": ...}`) menjadi array.
- **Sedang**: `GetArrayToStruct` kini type-aware (string berisi angka tetap string) dan mendukung nested object di dalam elemen array.
- **Rendah**: Override multi-file kini deep-merge: array/scalar/null di file berikutnya menggantikan nilai lama secara utuh (tidak ada sisa elemen array lama), konflik scalar vs object deterministik.
- **Rendah**: Deteksi ekstensi `.json` case-insensitive (`CONFIG.JSON`).
- String `nan`/`inf` tidak lagi membuat `GetAllAsJSON`/`MapToStructNested` gagal.

### ✨ Ditambahkan
- `SetOnError(func(error))` untuk menerima error reload otomatis / watcher (default tetap ke `log`).

### 🔧 Diubah
- Regex INI dikompilasi sekali di level package; debug print `Skippp.. already read` dihapus.
- `GetArrayObjectAuto` dan `GetArrayToStruct` kini satu pass atas storage (sebelumnya O(N×M)).
- `Open()` boleh dipanggil ulang: daftar file yang di-watch ikut diperbarui. Setelah `Close()`, `Open()` dapat memulai watcher baru.

### ⚠️ Perubahan Perilaku
- `include` ke file di luar direktori file INI utama, siklus include, atau kedalaman > 10 kini mengembalikan **error** (sebelumnya dibaca/rekursi tanpa batas). Path relatif dicari relatif terhadap file yang meng-include terlebih dahulu, lalu working directory.
- Jika `Open()`/`Reload()` gagal, storage dan daftar file **tidak berubah** (sebelumnya storage terlanjur dikosongkan/terisi sebagian).
- `null` JSON pada field object tidak membuat key (getter mengembalikan default, `GetAll` tidak memuat key tersebut); `null` di dalam array disimpan sebagai string kosong agar index tetap berurutan.
- Pada `MapToStructNested`/`GetArrayToStruct`, nilai kosong (`""`) untuk field numerik/bool kini menghasilkan zero value (sebelumnya error unmarshal).
- Bilangan JSON non-integer diformat tanpa notasi ilmiah (`1e6` → `"1000000"`, `1e-7` → `"0.0000001"`); bilangan bulat ditulis persis seperti di file.
- Callback `onReload` tidak lagi dijalankan sebagai goroutine baru per reload: dijalankan serial dan reload beruntun dapat digabung (jumlah pemanggilan bisa lebih sedikit dari jumlah reload). Panic di callback di-recover dan dilaporkan via `SetOnError`/`log`.
- Pesan error `MapToStructFlat` berubah format (`cannot convert value to int: value out of range`) tanpa menyertakan nilai.
- Key/section INI yang mengandung `-` sekarang di-parse (sebelumnya diabaikan diam-diam).
- Fallback auto-detect (`interface{}` / tipe tidak diketahui) tidak lagi mengubah `"t"`, `"f"`, `"T"`, `"F"` menjadi boolean.

### 🧪 Testing
- Test dummy/laporan tanpa assertion dihapus (`TestBenchmarkComparison`, `TestProductionReadinessChecklist`, `TestDebugArrayStructure`, `TestMemoryEfficiencyCheck`, `TestDetailedPerformanceReport`); `TestFlatToNested` kini benar-benar menguji `MapToStructNested` 3 level.
- Regression test untuk setiap temuan audit, termasuk klaim v0.0.4: goroutine watcher berhenti setelah `Close()` (`runtime.NumGoroutine`), `IsWatching`/`CacheSize` pasca-`Close()`, dan concurrent `Open`/`Reload`/`ClearCache`/`SetOnReload` vs reader dengan start barrier di bawah `-race`.
- Test memakai `t.TempDir()`, memeriksa error `Open()`, selalu `Close()`, dan tidak lagi memakai assertion wall-clock; folder `testdata/` hasil generate test dihapus.

## [0.0.5] - 2026-12-23

### 🔄 Diubah
- Repository dipindahkan ke https://github.com/Volta-Global/go-config
- Path module diganti dari `github.com/budimanlai/go-config` menjadi `github.com/Volta-Global/go-config`
- Untuk upgrade, ganti import path dan jalankan `go get github.com/Volta-Global/go-config@v0.0.5`

## [0.0.4] - 2025-07-15

### 🚀 Fitur Utama
- **Konversi Type-Aware**: Konversi tipe cerdas berdasarkan tipe field struct
- **Performance Caching**: Peningkatan kecepatan 6.45x dengan reflection result caching
- **Production Monitoring**: Built-in statistics dan monitoring APIs (`GetStats()`)
- **Resource Management**: Cleanup yang proper dengan method `Close()`
- **Memory Optimization**: Pengurangan 84% pada alokasi, 80% pengurangan penggunaan memory

### ✨ Ditambahkan
- Method `Close()` untuk resource cleanup yang proper
- Method `GetStats()` untuk production monitoring
- Method `ClearCache()` untuk cache management
- Type-aware struct mapping di `MapToStructNested()`
- Reflection result caching untuk performa
- Pre-allocated memory pools untuk optimasi
- Enhanced concurrent access safety dengan RWMutex
- Production-ready error handling dan recovery

### 🐛 Diperbaiki
- **Kritis**: String field yang berisi angka salah di-parse sebagai integer
- **Kritis**: Array element type mapping hanya bekerja untuk index `.0`
- Memory leak di file watcher dan goroutine
- Race condition dalam concurrent access scenario
- Operasi string yang tidak efisien menyebabkan performance bottleneck

### 🔧 Diubah
- Enhanced `MapToStructNested()` dengan type-aware conversion
- Improved array/slice processing untuk ukuran index apapun
- Optimasi memory allocation di hot code path
- Error message yang lebih baik dengan informasi kontekstual
- Thread-safe operation untuk semua public method

### ⚠️ Breaking Changes
- **Resource Management**: Method `Close()` harus dipanggil untuk cleanup yang proper
- Enhanced error handling mungkin mengubah format error message

### 📈 Performa
- **MapToStruct (cold)**: ~57µs → 8.9µs (6.4x lebih cepat)
- **MapToStruct (cached)**: ~57µs → 1.3µs (43.8x lebih cepat)
- **Memory allocation**: 183/op → 29/op (pengurangan 84%)
- **Memory usage**: 10,113B → 2,065B (pengurangan 80%)
- **Concurrent access**: 0.620µs/op dengan skalabilitas excellent

### 🧪 Testing
- Ditambahkan 6 production feature test baru
- Comprehensive benchmark suite dengan memory profiling
- Concurrent access testing dengan multiple goroutine
- Large dataset performance validation (1000+ item)
- Memory leak dan resource cleanup verification

## [0.0.3] - Release Sebelumnya
- Basic configuration reading
- Hot reload functionality
- Array dan object support
- Thread-safe operation

## [0.0.2] - Release Sebelumnya
- JSON format support
- Nested configuration key
- Basic struct mapping

## [0.0.1] - Initial Release
- INI format support
- Basic key-value reading
- File watching capabilities
