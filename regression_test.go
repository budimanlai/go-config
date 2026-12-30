package config_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Volta-Global/go-config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// [KRITIS] INI include: path traversal, rekursi tak berujung
// ---------------------------------------------------------------------------

func TestIncludeWithinConfigDirectory(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "conf.d/db.conf", "[db]\nhost = dbhost\n")
	writeFile(t, dir, "conf.d/nested.conf", "include db.conf\n[app]\nname = nested\n")
	p := writeFile(t, dir, "main.conf", "include conf.d/nested.conf\ninclude_dir = keep\n[main]\nval = 1\n")

	cfg := openConfig(t, p)
	assert.Equal(t, "dbhost", cfg.GetString("db.host"), "include relative to including file")
	assert.Equal(t, "nested", cfg.GetString("app.name"))
	assert.Equal(t, "1", cfg.GetString("main.val"))
	assert.Equal(t, "keep", cfg.GetString("include_dir"), "key starting with 'include' is a normal key")
}

func TestIncludePathTraversalRejected(t *testing.T) {
	root := t.TempDir()
	secret := writeFile(t, root, "secret.env", "api_key = SUPERSECRET\n")
	dir := filepath.Join(root, "app")

	cases := map[string]string{
		"relative traversal": "include ../secret.env\n",
		"absolute outside":   "include " + secret + "\n",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			p := writeFile(t, dir, "main.conf", content)
			cfg := &config.Config{}
			err := cfg.Open(p)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "outside the allowed config directory")
			assert.Empty(t, cfg.GetString("api_key"))
			_ = cfg.Close()
		})
	}
}

func TestIncludeSymlinkEscapeRejected(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "outside/secret.conf", "api_key = SUPERSECRET\n")
	dir := filepath.Join(root, "app")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	if err := os.Symlink(filepath.Join(root, "outside", "secret.conf"), filepath.Join(dir, "link.conf")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	p := writeFile(t, dir, "main.conf", "include link.conf\n")

	cfg := &config.Config{}
	err := cfg.Open(p)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "outside the allowed config directory")
	_ = cfg.Close()
}

func TestIncludeCycleDetected(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "b.conf", "include c.conf\n")
	writeFile(t, dir, "c.conf", "include b.conf\n")
	p := writeFile(t, dir, "a.conf", "include b.conf\n")

	done := make(chan error, 1)
	go func() {
		cfg := &config.Config{}
		done <- cfg.Open(p)
		_ = cfg.Close()
	}()
	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "include cycle")
	case <-time.After(5 * time.Second):
		t.Fatal("include cycle caused unbounded recursion")
	}
}

func TestIncludeSelfIsSkipped(t *testing.T) {
	dir := t.TempDir()
	p := writeFile(t, dir, "a.conf", "include ./a.conf\n[x]\ny = 1\n")
	cfg := openConfig(t, p)
	assert.Equal(t, 1, cfg.GetInt("x.y"))
}

func TestIncludeDepthLimited(t *testing.T) {
	dir := t.TempDir()
	for i := 1; i <= 15; i++ {
		writeFile(t, dir, "f"+strconv.Itoa(i)+".conf", "include f"+strconv.Itoa(i+1)+".conf\n")
	}
	writeFile(t, dir, "f16.conf", "k = v\n")
	p := writeFile(t, dir, "f0.conf", "include f1.conf\n")

	cfg := &config.Config{}
	err := cfg.Open(p)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "include depth")
	_ = cfg.Close()
}

// ---------------------------------------------------------------------------
// [KRITIS] Panic slice [1:0] pada nilai INI berisi satu tanda kutip
// [SEDANG] Nilai quoted berisi `#` / `//` terpotong; section dengan _ - . diabaikan
// ---------------------------------------------------------------------------

func TestINISingleQuoteValueDoesNotPanic(t *testing.T) {
	p := writeFile(t, t.TempDir(), "q.conf", "[db]\npassword = \"\nempty = \"\"\n")
	cfg := openConfig(t, p)
	assert.Equal(t, `"`, cfg.GetString("db.password"))
	assert.Equal(t, "", cfg.GetString("db.empty"))
}

func TestINIQuotedValuesAndComments(t *testing.T) {
	p := writeFile(t, t.TempDir(), "c.conf", strings.Join([]string{
		`[main]`,
		`password = "abc #123"`,
		`note = "foo // bar"   # trailing comment`,
		`url = http://example.com/a#frag`,
		`plain = value # comment`,
		`slashes = value // comment`,
		`blank = # only comment`,
		`inner = "a"b"`,
		`dash-key = dashed`,
		``,
	}, "\n"))
	cfg := openConfig(t, p)
	assert.Equal(t, "abc #123", cfg.GetString("main.password"))
	assert.Equal(t, "foo // bar", cfg.GetString("main.note"))
	assert.Equal(t, "http://example.com/a#frag", cfg.GetString("main.url"))
	assert.Equal(t, "value", cfg.GetString("main.plain"))
	assert.Equal(t, "value", cfg.GetString("main.slashes"))
	assert.Equal(t, "", cfg.GetString("main.blank"))
	assert.Equal(t, `a"b`, cfg.GetString("main.inner"))
	assert.Equal(t, "dashed", cfg.GetString("main.dash-key"))
}

func TestINISectionNamesWithSeparators(t *testing.T) {
	p := writeFile(t, t.TempDir(), "s.conf", `
[database]
host = primary
[database_replica]
host = replica
[my-service]
port = 9000
[app.cache]
ttl = 60
`)
	cfg := openConfig(t, p)
	assert.Equal(t, "primary", cfg.GetString("database.host"), "section must not be overwritten by [database_replica]")
	assert.Equal(t, "replica", cfg.GetString("database_replica.host"))
	assert.Equal(t, 9000, cfg.GetInt("my-service.port"))
	assert.Equal(t, 60, cfg.GetInt("app.cache.ttl"))
}

// ---------------------------------------------------------------------------
// [KRITIS] Reload() mengosongkan storage sebelum parse berhasil
// ---------------------------------------------------------------------------

func TestReloadKeepsOldConfigOnParseError(t *testing.T) {
	dir := t.TempDir()
	p := writeFile(t, dir, "app.json", `{"db": {"host": "prod-db", "port": 5432}}`)
	cfg := openConfig(t, p)

	for name, broken := range map[string]string{
		"syntax error":  `{"db": {"host": "x",}}`,
		"empty file":    ``,
		"trailing data": `{"db": {"host": "x"}} {}`,
	} {
		t.Run(name, func(t *testing.T) {
			writeFile(t, dir, "app.json", broken)
			require.Error(t, cfg.Reload())
			assert.Equal(t, "prod-db", cfg.GetString("db.host"))
			assert.Equal(t, 5432, cfg.GetInt("db.port"))
		})
	}

	require.NoError(t, os.Remove(p))
	require.Error(t, cfg.Reload())
	assert.Equal(t, "prod-db", cfg.GetString("db.host"))
}

func TestOpenFailureKeepsPreviousConfig(t *testing.T) {
	dir := t.TempDir()
	good := writeFile(t, dir, "good.json", `{"a": "1"}`)
	bad := writeFile(t, dir, "bad.json", `{"a": `)
	cfg := openConfig(t, good)

	require.Error(t, cfg.Open(good, bad))
	assert.Equal(t, "1", cfg.GetString("a"))
	require.NoError(t, cfg.Reload(), "file list must not be replaced by a failed Open")
}

// ---------------------------------------------------------------------------
// [KRITIS] flattenJSON: angka >= 1e6 jadi notasi ilmiah, null -> "<nil>", nested array
// ---------------------------------------------------------------------------

func TestJSONLargeNumbersNullAndNestedArrays(t *testing.T) {
	p := writeFile(t, t.TempDir(), "n.json", `{
		"limits": {"max_bytes": 1048576, "timeout_ms": 3600000, "big": 9007199254740993, "ratio": 1.5, "whole": 2.0, "sci": 1e6},
		"db": {"password": null, "host": "h"},
		"matrix": [[1, 2], [3, 4]],
		"sparse": [1, null, 3]
	}`)
	cfg := openConfig(t, p)

	assert.Equal(t, "1048576", cfg.GetString("limits.max_bytes"))
	assert.Equal(t, 1048576, cfg.GetInt("limits.max_bytes"))
	assert.Equal(t, 3600000, cfg.GetInt("limits.timeout_ms"))
	assert.Equal(t, "9007199254740993", cfg.GetString("limits.big"), "int64 precision preserved")
	assert.Equal(t, "1.5", cfg.GetString("limits.ratio"))
	assert.Equal(t, "2", cfg.GetString("limits.whole"), "same formatting as before for whole floats")
	assert.Equal(t, 1000000, cfg.GetInt("limits.sci"))

	_, exists := cfg.GetAll()["db.password"]
	assert.False(t, exists, "null must not be stored as \"<nil>\"")
	assert.Equal(t, "default", cfg.GetStringOr("db.password", "default"))

	assert.Equal(t, "1", cfg.GetString("matrix.0.0"))
	assert.Equal(t, "4", cfg.GetString("matrix.1.1"))
	for k := range cfg.GetAll() {
		assert.NotContains(t, k, "..", "no empty key segments")
	}

	type Limits struct {
		MaxBytes  int64   `json:"max_bytes"`
		TimeoutMS int     `json:"timeout_ms"`
		Big       int64   `json:"big"`
		Ratio     float64 `json:"ratio"`
	}
	var out struct {
		Limits Limits `json:"limits"`
		DB     struct {
			Password *string `json:"password"`
			Host     string  `json:"host"`
		} `json:"db"`
		Matrix [][]int `json:"matrix"`
		Sparse []int   `json:"sparse"`
	}
	require.NoError(t, cfg.MapToStructNested(&out))
	assert.Equal(t, int64(1048576), out.Limits.MaxBytes)
	assert.Equal(t, 3600000, out.Limits.TimeoutMS)
	assert.Equal(t, int64(9007199254740993), out.Limits.Big)
	assert.Equal(t, 1.5, out.Limits.Ratio)
	assert.Nil(t, out.DB.Password)
	assert.Equal(t, "h", out.DB.Host)
	assert.Equal(t, [][]int{{1, 2}, {3, 4}}, out.Matrix)
	assert.Equal(t, []int{1, 0, 3}, out.Sparse)

	var flat struct {
		MaxBytes int `json:"limits.max_bytes"`
	}
	require.NoError(t, cfg.MapToStructFlat(&flat))
	assert.Equal(t, 1048576, flat.MaxBytes)
}

// ---------------------------------------------------------------------------
// [TINGGI] typeCache kolisi karena key structType.String()
// ---------------------------------------------------------------------------

func decodeStringID(cfg *config.Config) (string, error) {
	type Cfg struct {
		ID string `json:"id"`
	}
	var c Cfg
	err := cfg.MapToStructNested(&c)
	return c.ID, err
}

func decodeIntID(cfg *config.Config) (int, error) {
	type Cfg struct {
		ID int `json:"id"`
	}
	var c Cfg
	err := cfg.MapToStructNested(&c)
	return c.ID, err
}

func TestTypeCacheKeyedByType(t *testing.T) {
	p := writeFile(t, t.TempDir(), "id.json", `{"id": "123"}`)
	cfg := openConfig(t, p)

	s, err := decodeStringID(cfg)
	require.NoError(t, err)
	assert.Equal(t, "123", s)

	i, err := decodeIntID(cfg) // same reflect.Type.String() ("config_test.Cfg"), different type
	require.NoError(t, err)
	assert.Equal(t, 123, i)

	s, err = decodeStringID(cfg)
	require.NoError(t, err)
	assert.Equal(t, "123", s)
	assert.Equal(t, 2, cfg.GetStats().CacheSize)
}

// ---------------------------------------------------------------------------
// [TINGGI] convertStringToJSONType: ParseBool sebelum Atoi ("1" -> true)
// [SEDANG] type-aware mapping: []*Struct, []*int, map[string]T, untagged/embedded field
// ---------------------------------------------------------------------------

func TestNumericStringsNotConvertedToBool(t *testing.T) {
	p := writeFile(t, t.TempDir(), "r.json", `{
		"Retries": 1,
		"limits": {"max": 0, "min": 1},
		"extra": {"a": "1", "b": "t", "c": "true"}
	}`)
	cfg := openConfig(t, p)

	var out struct {
		Retries int                    // tanpa tag json
		Limits  map[string]int         `json:"limits"`
		Extra   map[string]interface{} `json:"extra"`
	}
	require.NoError(t, cfg.MapToStructNested(&out))
	assert.Equal(t, 1, out.Retries)
	assert.Equal(t, map[string]int{"max": 0, "min": 1}, out.Limits)
	assert.Equal(t, float64(1), out.Extra["a"])
	assert.Equal(t, "t", out.Extra["b"])
	assert.Equal(t, true, out.Extra["c"])
}

func TestTypeAwarePointersMapsAndEmbedded(t *testing.T) {
	p := writeFile(t, t.TempDir(), "t.json", `{
		"servers": [{"id": "123", "port": 80}, {"id": "007", "port": 81}],
		"ports": [42, 43],
		"shards": {"0": "us-east", "1": "eu-west"},
		"labels": {"0": "zero"},
		"name": "svc",
		"version": "10"
	}`)
	cfg := openConfig(t, p)

	type Server struct {
		ID   string `json:"id"`
		Port int    `json:"port"`
	}
	type Base struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	var out struct {
		Base
		Servers []*Server         `json:"servers"`
		Ports   []*int            `json:"ports"`
		Shards  map[string]string `json:"shards"`
		Labels  map[int]string    `json:"labels"`
	}
	require.NoError(t, cfg.MapToStructNested(&out))
	require.Len(t, out.Servers, 2)
	assert.Equal(t, "123", out.Servers[0].ID)
	assert.Equal(t, "007", out.Servers[1].ID)
	assert.Equal(t, 81, out.Servers[1].Port)
	require.Len(t, out.Ports, 2)
	assert.Equal(t, 42, *out.Ports[0])
	assert.Equal(t, map[string]string{"0": "us-east", "1": "eu-west"}, out.Shards)
	assert.Equal(t, map[int]string{0: "zero"}, out.Labels)
	assert.Equal(t, "svc", out.Name)
	assert.Equal(t, "10", out.Version)
}

func TestRecursiveTypeDoesNotOverflow(t *testing.T) {
	p := writeFile(t, t.TempDir(), "tree.json", `{"name": "root", "children": [{"name": "leaf", "children": []}]}`)
	cfg := openConfig(t, p)
	type Node struct {
		Name     string  `json:"name"`
		Children []*Node `json:"children"`
		Next     *Node   `json:"next"`
	}
	var n Node
	require.NoError(t, cfg.MapToStructNested(&n))
	assert.Equal(t, "root", n.Name)
	require.Len(t, n.Children, 1)
	assert.Equal(t, "leaf", n.Children[0].Name)
}

// ---------------------------------------------------------------------------
// [SEDANG] GetArrayToStruct tanpa type-aware conversion & nested object
// ---------------------------------------------------------------------------

func TestGetArrayToStructTypeAwareAndNested(t *testing.T) {
	p := writeFile(t, t.TempDir(), "a.json", `{
		"servers": [
			{"id": "123", "code": "t", "port": 8080, "tls": {"enabled": true, "min_version": "1.2"}},
			{"id": "456", "code": "true", "port": 8081, "tls": {"enabled": false, "min_version": "1.3"}}
		],
		"tags": ["a", "b"]
	}`)
	cfg := openConfig(t, p)

	type TLS struct {
		Enabled    bool   `json:"enabled"`
		MinVersion string `json:"min_version"`
	}
	type Server struct {
		ID   string `json:"id"`
		Code string `json:"code"`
		Port int    `json:"port"`
		TLS  TLS    `json:"tls"`
	}
	var servers []Server
	require.NoError(t, cfg.GetArrayToStruct("servers", &servers))
	require.Len(t, servers, 2)
	assert.Equal(t, Server{ID: "123", Code: "t", Port: 8080, TLS: TLS{Enabled: true, MinVersion: "1.2"}}, servers[0])
	assert.Equal(t, Server{ID: "456", Code: "true", Port: 8081, TLS: TLS{Enabled: false, MinVersion: "1.3"}}, servers[1])

	var tags []string
	require.NoError(t, cfg.GetArrayToStruct("tags", &tags))
	assert.Equal(t, []string{"a", "b"}, tags)

	var missing []Server
	require.NoError(t, cfg.GetArrayToStruct("nope", &missing))
	assert.Nil(t, missing)
}

// ---------------------------------------------------------------------------
// [SEDANG] MapToStructAdvanced gagal diam-diam pada struct slice / pointer
// ---------------------------------------------------------------------------

func TestMapToStructAdvancedSlicesAndPointers(t *testing.T) {
	p := writeFile(t, t.TempDir(), "adv.json", `{
		"name": "svc",
		"tags": ["a", "b"],
		"servers": [{"host": "h1"}],
		"db": {"host": "dbh", "port": 5432}
	}`)
	cfg := openConfig(t, p)

	type Server struct {
		Host string `json:"host"`
	}
	type DB struct {
		Host string `json:"host"`
		Port int    `json:"port"`
	}
	var out struct {
		Name    string   `json:"name"`
		Tags    []string `json:"tags"`
		Servers []Server `json:"servers"`
		DB      *DB      `json:"db"`
	}
	require.NoError(t, cfg.MapToStructAdvanced(&out))
	assert.Equal(t, "svc", out.Name)
	assert.Equal(t, []string{"a", "b"}, out.Tags)
	assert.Equal(t, []Server{{Host: "h1"}}, out.Servers)
	require.NotNil(t, out.DB)
	assert.Equal(t, 5432, out.DB.Port)

	// Struct campuran: field nested + field bertag dot notation keduanya terisi.
	var mixed struct {
		Tags   []string `json:"tags"`
		DBHost string   `json:"db.host"`
	}
	require.NoError(t, cfg.MapToStructAdvanced(&mixed))
	assert.Equal(t, []string{"a", "b"}, mixed.Tags)
	assert.Equal(t, "dbh", mixed.DBHost)
}

// ---------------------------------------------------------------------------
// [SEDANG] Overflow integer/float dipotong diam-diam di MapToStructFlat
// ---------------------------------------------------------------------------

func TestMapToStructFlatOverflowIsError(t *testing.T) {
	p := writeFile(t, t.TempDir(), "o.json", `{"server": {"port": 70000, "small": 1000, "huge": 1e300, "secret": "hunter2"}}`)
	cfg := openConfig(t, p)

	var u struct {
		Port uint16 `json:"server.port"`
	}
	err := cfg.MapToStructFlat(&u)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "out of range")

	var i struct {
		Small int8 `json:"server.small"`
	}
	require.Error(t, cfg.MapToStructFlat(&i))

	var f struct {
		Huge float32 `json:"server.huge"`
	}
	require.Error(t, cfg.MapToStructFlat(&f))

	var s struct {
		Secret int `json:"server.secret"`
	}
	err = cfg.MapToStructFlat(&s)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "hunter2", "raw value must not leak into error messages")

	var ok struct {
		Port uint32 `json:"server.port"`
	}
	require.NoError(t, cfg.MapToStructFlat(&ok))
	assert.Equal(t, uint32(70000), ok.Port)
}

// ---------------------------------------------------------------------------
// [RENDAH] Multi-file override & ekstensi .JSON case-insensitive
// ---------------------------------------------------------------------------

func TestMultiFileOverrideReplacesArraysAndScalars(t *testing.T) {
	dir := t.TempDir()
	base := writeFile(t, dir, "base.json", `{
		"servers": ["a", "b", "c"],
		"a": "scalar",
		"obj": {"x": 1, "y": 2},
		"secret": "base-secret"
	}`)
	env := writeFile(t, dir, "env.json", `{
		"servers": ["x"],
		"a": {"b": 1},
		"obj": {"y": 3},
		"secret": null
	}`)
	cfg := openConfig(t, base, env)

	assert.Equal(t, []string{"x"}, cfg.GetArrayString("servers"))
	_, hasScalar := cfg.GetAll()["a"]
	assert.False(t, hasScalar)
	assert.Equal(t, 1, cfg.GetInt("a.b"))
	assert.Equal(t, 1, cfg.GetInt("obj.x"), "objects are deep-merged")
	assert.Equal(t, 3, cfg.GetInt("obj.y"))
	assert.Equal(t, "", cfg.GetString("secret"), "null in override file unsets the key")
}

func TestUppercaseJSONExtension(t *testing.T) {
	p := writeFile(t, t.TempDir(), "CONFIG.JSON", `{"app": {"name": "upper"}}`)
	cfg := openConfig(t, p)
	assert.Equal(t, "upper", cfg.GetString("app.name"))
}

// ---------------------------------------------------------------------------
// [TINGGI] File watcher: atomic rename, debounce, callback serial, cleanup
// ---------------------------------------------------------------------------

func TestWatcherSurvivesAtomicRename(t *testing.T) {
	defer config.SetWatchDebounceForTest(20 * time.Millisecond)()
	dir := t.TempDir()
	p := writeFile(t, dir, "app.json", `{"v": 1}`)
	cfg := openConfig(t, p)

	for v := 2; v <= 4; v++ {
		want := v
		writeFileAtomic(t, p, `{"v": `+strconv.Itoa(v)+`}`)
		require.Eventually(t, func() bool { return cfg.GetInt("v") == want }, 5*time.Second, 10*time.Millisecond,
			"atomic save #%d not detected", v-1)
	}
	assert.True(t, cfg.GetStats().IsWatching)
}

func TestWatcherSymlinkSwap(t *testing.T) {
	defer config.SetWatchDebounceForTest(20 * time.Millisecond)()
	defer config.SetSymlinkPollForTest(50 * time.Millisecond)()
	dir := t.TempDir()
	writeFile(t, dir, "v1/app.json", `{"v": 1}`)
	writeFile(t, dir, "v2/app.json", `{"v": 2}`)
	if err := os.Symlink("v1", filepath.Join(dir, "..data")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	require.NoError(t, os.Symlink(filepath.Join("..data", "app.json"), filepath.Join(dir, "app.json")))
	cfg := openConfig(t, filepath.Join(dir, "app.json"))
	require.Equal(t, 1, cfg.GetInt("v"))

	// Pola Kubernetes ConfigMap: symlink ..data diganti secara atomik.
	require.NoError(t, os.Symlink("v2", filepath.Join(dir, "..data_tmp")))
	require.NoError(t, os.Rename(filepath.Join(dir, "..data_tmp"), filepath.Join(dir, "..data")))
	require.Eventually(t, func() bool { return cfg.GetInt("v") == 2 }, 5*time.Second, 10*time.Millisecond)
}

func TestWatcherDebouncesAndSerializesCallbacks(t *testing.T) {
	defer config.SetWatchDebounceForTest(50 * time.Millisecond)()
	dir := t.TempDir()
	p := writeFile(t, dir, "app.conf", "[main]\nval = 0\n")
	cfg := openConfig(t, p)

	var inFlight, maxInFlight, calls int32
	var lastSeen int32
	cfg.SetOnReload(func() {
		n := atomic.AddInt32(&inFlight, 1)
		for {
			m := atomic.LoadInt32(&maxInFlight)
			if n <= m || atomic.CompareAndSwapInt32(&maxInFlight, m, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		atomic.StoreInt32(&lastSeen, int32(cfg.GetInt("main.val")))
		atomic.AddInt32(&calls, 1)
		atomic.AddInt32(&inFlight, -1)
	})

	// Burst tulis cepat (truncate + write non-atomik) -> digabung oleh debounce.
	for i := 1; i <= 20; i++ {
		writeFile(t, dir, "app.conf", "[main]\nval = "+strconv.Itoa(i)+"\n")
		time.Sleep(2 * time.Millisecond)
	}
	require.Eventually(t, func() bool { return atomic.LoadInt32(&lastSeen) == 20 }, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, 20, cfg.GetInt("main.val"))

	// Reload manual paralel juga tidak boleh menjalankan callback bersamaan.
	done := make(chan struct{})
	for i := 0; i < 5; i++ {
		go func() { _ = cfg.Reload(); done <- struct{}{} }()
	}
	for i := 0; i < 5; i++ {
		<-done
	}
	time.Sleep(200 * time.Millisecond)

	assert.Equal(t, int32(1), atomic.LoadInt32(&maxInFlight), "onReload must never run concurrently")
	assert.Less(t, atomic.LoadInt32(&calls), int32(20), "events must be debounced/coalesced")
}

func TestWatcherReportsErrorsAndKeepsConfig(t *testing.T) {
	defer config.SetWatchDebounceForTest(20 * time.Millisecond)()
	dir := t.TempDir()
	p := writeFile(t, dir, "app.json", `{"v": 1}`)
	cfg := openConfig(t, p)

	errs := make(chan error, 16)
	cfg.SetOnError(func(err error) { errs <- err })

	writeFile(t, dir, "app.json", `{"v": `)
	select {
	case err := <-errs:
		assert.Contains(t, err.Error(), "reload")
	case <-time.After(5 * time.Second):
		t.Fatal("reload error not reported")
	}
	assert.Equal(t, 1, cfg.GetInt("v"))
	assert.True(t, cfg.GetStats().IsWatching, "watcher must survive a failed reload")

	writeFile(t, dir, "app.json", `{"v": 2}`)
	require.Eventually(t, func() bool { return cfg.GetInt("v") == 2 }, 5*time.Second, 10*time.Millisecond)
}

func TestReopenUpdatesWatchedFiles(t *testing.T) {
	defer config.SetWatchDebounceForTest(20 * time.Millisecond)()
	dirA, dirB := t.TempDir(), t.TempDir()
	a := writeFile(t, dirA, "a.json", `{"src": "a"}`)
	b := writeFile(t, dirB, "b.json", `{"src": "b"}`)
	cfg := openConfig(t, a)

	require.NoError(t, cfg.Open(b)) // Open kedua (pola go-cli) harus memantau file baru
	assert.Equal(t, "b", cfg.GetString("src"))

	writeFile(t, dirB, "b.json", `{"src": "b2"}`)
	require.Eventually(t, func() bool { return cfg.GetString("src") == "b2" }, 5*time.Second, 10*time.Millisecond)

	writeFile(t, dirA, "a.json", `{"src": "a2"}`)
	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, "b2", cfg.GetString("src"), "old file must no longer trigger reloads")
}

func TestOnReloadPanicDoesNotCrash(t *testing.T) {
	p := writeFile(t, t.TempDir(), "p.json", `{"v": 1}`)
	cfg := openConfig(t, p)
	errs := make(chan error, 4)
	cfg.SetOnError(func(err error) { errs <- err })
	cfg.SetOnReload(func() { panic("boom") })
	require.NoError(t, cfg.Reload())
	select {
	case err := <-errs:
		assert.Contains(t, err.Error(), "boom")
	case <-time.After(5 * time.Second):
		t.Fatal("callback panic not reported")
	}
}

// ---------------------------------------------------------------------------
// [SARAN] NaN/Inf tidak boleh membuat GetAllAsJSON / MapToStructNested gagal
// ---------------------------------------------------------------------------

func TestNaNStringsStayStrings(t *testing.T) {
	p := writeFile(t, t.TempDir(), "nan.conf", "[x]\na = nan\nb = Inf\n")
	cfg := openConfig(t, p)
	js, err := cfg.GetAllAsJSON()
	require.NoError(t, err)
	assert.Contains(t, js, `"x.a": "nan"`)

	var out struct {
		X map[string]interface{} `json:"x"`
	}
	require.NoError(t, cfg.MapToStructNested(&out))
	assert.Equal(t, "nan", out.X["a"])
}
