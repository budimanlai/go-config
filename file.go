package config

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// File merepresentasikan satu file konfigurasi (.ini atau .json).
type File struct {
	filename string
}

const (
	strRootLine = `^(?i)\s*-?\[([a-z0-9_.-]+)\].*$`
	strLine     = `^(?i)\s*([a-z0-9_.-]+)\s*=\s*(.*)$`
	strInclude  = `^\s*include\s+(.+)$`

	// maxIncludeDepth membatasi kedalaman direktif `include` INI bersarang.
	maxIncludeDepth = 10
	// maxIncludeFiles membatasi jumlah total file INI (termasuk file utama) yang dimuat
	// dalam satu operasi load sebuah file top-level.
	maxIncludeFiles = 256
)

// Regex dikompilasi sekali di level package (bukan setiap pemanggilan ReadIni).
var (
	regexLine    = regexp.MustCompile(strLine)
	regexRoot    = regexp.MustCompile(strRootLine)
	regexInclude = regexp.MustCompile(strInclude)
)

// NewFile membuat File untuk path yang diberikan.
func NewFile(name string) File {
	return File{
		filename: name,
	}
}

// flatData menampung hasil parsing satu file konfigurasi sebelum di-merge ke storage.
//
// replace berisi path yang subtree lamanya (key itu sendiri dan semua key "path.*")
// harus dihapus dari hasil file sebelumnya saat merge (array, scalar, dan null JSON).
// objects berisi path object JSON; hanya key scalar lama dengan nama persis sama yang dihapus.
type flatData struct {
	values  map[string]string
	replace []string
	objects []string
}

func newFlatData() *flatData {
	return &flatData{values: make(map[string]string)}
}

// mergeInto menerapkan d ke dst dengan semantik deep-merge:
// object digabung, sedangkan array/scalar/null menggantikan seluruh nilai lama.
func (d *flatData) mergeInto(dst map[string]string) {
	if len(dst) > 0 {
		for _, p := range d.objects {
			delete(dst, p)
		}
		if len(d.replace) > 0 {
			// Satu pass atas dst: O(N x kedalaman key), bukan O(P x N).
			rs := make(map[string]struct{}, len(d.replace))
			for _, p := range d.replace {
				rs[p] = struct{}{}
			}
			for k := range dst {
				if _, ok := rs[k]; ok {
					delete(dst, k)
					continue
				}
				for i := 0; i < len(k); i++ {
					if k[i] != '.' {
						continue
					}
					if _, ok := rs[k[:i]]; ok {
						delete(dst, k)
						break
					}
				}
			}
		}
	}
	for k, v := range d.values {
		dst[k] = v
	}
}

// isJSONFile mengecek ekstensi .json secara case-insensitive.
func isJSONFile(path string) bool {
	return strings.EqualFold(filepath.Ext(path), ".json")
}

// loadFiles mem-parse seluruh file ke map baru. Storage aktif tidak disentuh,
// sehingga caller dapat melakukan swap atomik hanya jika semua file berhasil.
func loadFiles(files []string) (map[string]string, error) {
	topLevel := make(map[string]struct{}, len(files))
	for _, f := range files {
		if canon, err := canonicalPath(f); err == nil {
			topLevel[canon] = struct{}{}
		}
	}

	storage := make(map[string]string)
	for _, f := range files {
		d := newFlatData()
		var err error
		if isJSONFile(f) {
			err = readJSONFile(f, d)
		} else {
			err = readIniTop(f, topLevel, d)
		}
		if err != nil {
			return nil, fmt.Errorf("failed to read config file %s: %w", f, err)
		}
		d.mergeInto(storage)
	}
	return storage, nil
}

// ReadIni membaca file INI dan menggabungkan hasilnya ke storage Config.
// Storage hanya diubah jika seluruh file (termasuk include) berhasil di-parse.
func (f *File) ReadIni(c *Config) error {
	c.mu.RLock()
	files := append([]string(nil), c.file...)
	c.mu.RUnlock()

	topLevel := make(map[string]struct{}, len(files))
	for _, p := range files {
		if canon, err := canonicalPath(p); err == nil {
			topLevel[canon] = struct{}{}
		}
	}

	d := newFlatData()
	if err := readIniTop(f.filename, topLevel, d); err != nil {
		return err
	}
	c.mergeStorage(d)
	return nil
}

// ReadJSON membaca file JSON dan menggabungkan hasil flatten ke storage Config.
// Storage hanya diubah jika file berhasil di-parse.
func (f *File) ReadJSON(c *Config) error {
	d := newFlatData()
	if err := readJSONFile(f.filename, d); err != nil {
		return err
	}
	c.mergeStorage(d)
	return nil
}

func (c *Config) mergeStorage(d *flatData) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.storage == nil {
		c.storage = make(map[string]string)
	}
	d.mergeInto(c.storage)
}

// canonicalPath mengembalikan path absolut dengan symlink sudah di-resolve.
func canonicalPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// iniLoadCtx menyimpan state parsing satu file INI top-level beserta include-nya.
type iniLoadCtx struct {
	roots    []string            // direktori yang diizinkan untuk include (kanonis): direktori file INI utama dan, bila file utama symlink, direktori targetnya
	stack    []string            // path kanonis file yang sedang di-parse (deteksi siklus)
	topLevel map[string]struct{} // path kanonis file top-level (include ke file ini di-skip)
	loaded   map[string]struct{} // path kanonis file yang sudah dimuat; setiap file hanya dimuat sekali
}

func readIniTop(path string, topLevel map[string]struct{}, out *flatData) error {
	ctx := &iniLoadCtx{topLevel: topLevel}
	return readIniFile(path, ctx, out)
}

func readIniFile(path string, ctx *iniLoadCtx, out *flatData) error {
	fi, err := os.Open(path)
	if err != nil {
		return err
	}
	defer fi.Close()

	canon, err := canonicalPath(path)
	if err != nil {
		return err
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if ctx.roots == nil {
		ctx.roots = []string{filepath.Dir(canon)}
		if linkDir, err := filepath.EvalSymlinks(filepath.Dir(absPath)); err == nil && linkDir != ctx.roots[0] {
			ctx.roots = append(ctx.roots, linkDir)
		}
	}
	for _, s := range ctx.stack {
		if s == canon {
			return fmt.Errorf("include cycle detected at %s", path)
		}
	}
	if len(ctx.stack) > maxIncludeDepth {
		return fmt.Errorf("include depth exceeds limit of %d at %s", maxIncludeDepth, path)
	}
	// Setiap file hanya dimuat sekali per load: mencegah ledakan fan-out pada DAG include
	// (mis. 10 file yang masing-masing meng-include file berikutnya 10 kali = 10^10 pembacaan).
	if ctx.loaded == nil {
		ctx.loaded = make(map[string]struct{})
	}
	if _, done := ctx.loaded[canon]; done {
		return nil
	}
	if len(ctx.loaded) >= maxIncludeFiles {
		return fmt.Errorf("include file count exceeds limit of %d at %s", maxIncludeFiles, path)
	}
	ctx.loaded[canon] = struct{}{}
	ctx.stack = append(ctx.stack, canon)
	defer func() { ctx.stack = ctx.stack[:len(ctx.stack)-1] }()

	curDir := filepath.Dir(absPath)
	canonDir := filepath.Dir(canon)

	scanner := bufio.NewScanner(fi)
	root := ``
	for scanner.Scan() {
		line := scanner.Text()

		if matches := regexLine.FindStringSubmatch(line); matches != nil {
			key := strings.TrimSpace(matches[1])
			val := parseIniValue(matches[2])
			keyPath := key
			if root != "" {
				keyPath = root + "." + key
			}
			out.values[keyPath] = val
		} else if matches := regexRoot.FindStringSubmatch(line); matches != nil {
			root = matches[1]
		} else if matches := regexInclude.FindStringSubmatch(line); matches != nil {
			target, err := resolveInclude(unquote(strings.TrimSpace(matches[1])), curDir, canonDir, ctx)
			if err != nil {
				return err
			}
			if target == "" {
				continue // file top-level, sudah dibaca terpisah
			}
			if err := readIniFile(target, ctx, out); err != nil {
				return err
			}
		}
	}
	return scanner.Err()
}

// resolveInclude memvalidasi path include. Path relatif dicari berturut-turut relatif terhadap
// direktori file yang meng-include, direktori target symlink-nya (bila file itu symlink), lalu
// (kompatibilitas) working directory. Path hasil resolve (setelah symlink) wajib berada di dalam
// salah satu direktori yang diizinkan (direktori file INI utama atau direktori target symlink-nya).
// Mengembalikan "" jika target adalah file top-level yang sudah dibaca terpisah.
func resolveInclude(p, curDir, canonDir string, ctx *iniLoadCtx) (string, error) {
	if p == "" {
		return "", errors.New("include directive without path")
	}
	var candidates []string
	if filepath.IsAbs(p) {
		candidates = []string{p}
	} else {
		candidates = []string{filepath.Join(curDir, p)}
		if canonDir != curDir {
			candidates = append(candidates, filepath.Join(canonDir, p))
		}
		candidates = append(candidates, p)
	}

	var chosen string
	for _, cand := range candidates {
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			chosen = cand
			break
		}
	}
	if chosen == "" {
		return "", fmt.Errorf("include file %q not found", p)
	}

	canon, err := canonicalPath(chosen)
	if err != nil {
		return "", err
	}
	if !withinAny(canon, ctx.roots) {
		return "", fmt.Errorf("include %q is not allowed: it resolves to %s, outside the allowed config directory (%s); "+
			"since go-config v0.0.6 included files must live inside the directory of the main INI file "+
			"(or of its symlink target): move the file there", p, canon, strings.Join(ctx.roots, ", "))
	}
	if _, ok := ctx.topLevel[canon]; ok {
		return "", nil
	}
	return chosen, nil
}

func withinAny(path string, roots []string) bool {
	for _, root := range roots {
		rel, err := filepath.Rel(root, path)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			return true
		}
	}
	return false
}

func unquote(s string) string {
	if len(s) >= 2 && (s[0] == '"' && s[len(s)-1] == '"' || s[0] == '\'' && s[len(s)-1] == '\'') {
		return s[1 : len(s)-1]
	}
	return s
}

// parseIniValue memproses bagian kanan `key = value`:
//   - nilai dalam tanda kutip ganda dipertahankan utuh (termasuk `#` atau `//` di dalamnya),
//   - komentar inline (`#` atau `//` yang didahului whitespace) dibuang untuk nilai tanpa kutip.
func parseIniValue(raw string) string {
	val := strings.TrimSpace(raw)
	if len(val) >= 2 && val[0] == '"' {
		for j := 1; j < len(val); j++ {
			if val[j] != '"' {
				continue
			}
			rest := val[j+1:]
			trimmed := strings.TrimLeft(rest, " \t")
			if trimmed == "" || (len(trimmed) < len(rest) && isCommentStart(trimmed)) {
				return val[1:j]
			}
		}
	}
	if isCommentStart(val) {
		return ""
	}
	for i := 0; i < len(val); i++ {
		if (val[i] == ' ' || val[i] == '\t') && isCommentStart(strings.TrimLeft(val[i:], " \t")) {
			return strings.TrimSpace(val[:i])
		}
	}
	return val
}

func isCommentStart(s string) bool {
	return strings.HasPrefix(s, "#") || strings.HasPrefix(s, "//")
}

// readJSONFile membaca file JSON dengan json.Number agar angka tidak berubah
// menjadi notasi ilmiah / kehilangan presisi.
func readJSONFile(path string, out *flatData) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var m map[string]interface{}
	if err := dec.Decode(&m); err != nil {
		if err == io.EOF {
			return errors.New("empty JSON document")
		}
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("invalid JSON: unexpected data after top-level value")
	}
	if m == nil {
		return nil // top-level null: config kosong (kompatibel dengan perilaku lama)
	}

	flattenJSONInto("", m, out)
	return nil
}

func flattenJSONInto(prefix string, m map[string]interface{}, out *flatData) {
	for k, v := range m {
		key := k
		if prefix != "" {
			key = prefix + "." + k
		}
		flattenJSONValue(key, v, out, false)
	}
}

// flattenJSONValue mem-flatten satu nilai JSON ke key `key`.
// Nilai null pada field object dihapus (dianggap tidak di-set); null di dalam array
// disimpan sebagai string kosong agar index elemen tetap berurutan.
func flattenJSONValue(key string, v interface{}, out *flatData, inArray bool) {
	switch val := v.(type) {
	case map[string]interface{}:
		out.objects = append(out.objects, key)
		flattenJSONInto(key, val, out)
	case []interface{}:
		out.replace = append(out.replace, key)
		for i, item := range val {
			flattenJSONValue(key+"."+strconv.Itoa(i), item, out, true)
		}
	case nil:
		out.replace = append(out.replace, key)
		if inArray {
			out.values[key] = ""
		}
	default:
		out.replace = append(out.replace, key)
		out.values[key] = jsonScalarString(val)
	}
}

// jsonScalarString mengubah scalar JSON ke string tanpa notasi ilmiah.
func jsonScalarString(v interface{}) string {
	switch val := v.(type) {
	case string:
		return val
	case bool:
		return strconv.FormatBool(val)
	case json.Number:
		s := val.String()
		if !strings.ContainsAny(s, ".eE") {
			return s // integer literal: simpan persis (tanpa kehilangan presisi)
		}
		if f, err := val.Float64(); err == nil {
			return strconv.FormatFloat(f, 'f', -1, 64)
		}
		return s
	case float64:
		return strconv.FormatFloat(val, 'f', -1, 64)
	default:
		return fmt.Sprintf("%v", val)
	}
}
