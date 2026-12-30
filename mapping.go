package config

import (
	"math"
	"reflect"
	"strconv"
	"strings"
)

// typeNode mendeskripsikan bentuk tipe Go target (hasil reflection, di-cache per reflect.Type)
// yang dipakai untuk konversi nilai string storage secara type-aware.
type typeNode struct {
	kind   reflect.Kind
	fields map[string]*typeNode // struct: nama field JSON -> node
	folded map[string]*typeNode // struct: nama field lower-case -> node (json case-insensitive)
	elem   *typeNode            // slice/array/map: node elemen
}

// field mencari node field struct dengan aturan yang sama seperti encoding/json:
// exact match diutamakan, lalu case-insensitive.
func (n *typeNode) field(name string) *typeNode {
	if n == nil || n.kind != reflect.Struct {
		return nil
	}
	if f, ok := n.fields[name]; ok {
		return f
	}
	return n.folded[strings.ToLower(name)]
}

// buildTypeNode membangun typeNode untuk t. memo mencegah rekursi tak berujung pada tipe rekursif.
func buildTypeNode(t reflect.Type, memo map[reflect.Type]*typeNode) *typeNode {
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if n, ok := memo[t]; ok {
		return n
	}
	n := &typeNode{kind: t.Kind()}
	memo[t] = n

	switch t.Kind() {
	case reflect.Struct:
		n.fields = make(map[string]*typeNode)
		n.folded = make(map[string]*typeNode)
		collectStructFields(t, n, memo, 0)
	case reflect.Slice, reflect.Array, reflect.Map:
		n.elem = buildTypeNode(t.Elem(), memo)
	}
	return n
}

// collectStructFields mengisi field node struct, termasuk field exported tanpa tag json
// (nama field Go) dan field dari embedded struct (dipromosikan seperti encoding/json).
func collectStructFields(t reflect.Type, n *typeNode, memo map[reflect.Type]*typeNode, depth int) {
	if depth > 10 {
		return
	}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name := strings.Split(tag, ",")[0]

		ft := f.Type
		for ft.Kind() == reflect.Ptr {
			ft = ft.Elem()
		}
		if f.Anonymous && name == "" && ft.Kind() == reflect.Struct {
			collectStructFields(ft, n, memo, depth+1)
			continue
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		if _, exists := n.fields[name]; exists {
			continue // field di level lebih dangkal menang (seperti encoding/json)
		}
		child := buildTypeNode(f.Type, memo)
		n.fields[name] = child
		lower := strings.ToLower(name)
		if _, exists := n.folded[lower]; !exists {
			n.folded[lower] = child
		}
	}
}

// typeNodeFor mengembalikan typeNode untuk tipe out (pointer), memakai cache per reflect.Type.
func (c *Config) typeNodeFor(out interface{}) *typeNode {
	t := reflect.TypeOf(out)
	if t == nil {
		return nil
	}
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
	}

	c.typeCacheMu.RLock()
	if n, ok := c.typeCache[t]; ok {
		c.typeCacheMu.RUnlock()
		return n
	}
	c.typeCacheMu.RUnlock()

	n := buildTypeNode(t, make(map[reflect.Type]*typeNode))

	c.typeCacheMu.Lock()
	if c.typeCache == nil {
		c.typeCache = make(map[reflect.Type]*typeNode)
	}
	c.typeCache[t] = n
	c.typeCacheMu.Unlock()
	return n
}

// buildNested mengubah key flat (setelah prefix dibuang) menjadi map bertingkat berisi string.
// Konflik scalar vs object diselesaikan deterministik: object (lebih spesifik) menang.
func buildNested(storage map[string]string, prefix string) map[string]interface{} {
	result := make(map[string]interface{}, len(storage)/3+1)
	for key, value := range storage {
		if prefix != "" {
			if !strings.HasPrefix(key, prefix) {
				continue
			}
			key = key[len(prefix):]
			if key == "" {
				continue
			}
		}
		current := result
		for {
			idx := strings.IndexByte(key, '.')
			if idx < 0 {
				if _, isMap := current[key].(map[string]interface{}); !isMap {
					current[key] = value
				}
				break
			}
			part := key[:idx]
			key = key[idx+1:]
			next, ok := current[part].(map[string]interface{})
			if !ok {
				next = make(map[string]interface{}, 4)
				current[part] = next
			}
			current = next
		}
	}
	return result
}

// convertNested mengubah map bertingkat berisi string menjadi nilai siap di-marshal JSON,
// menggunakan node tipe target (boleh nil = tidak diketahui, pakai auto-detect).
func convertNested(data interface{}, node *typeNode) interface{} {
	switch v := data.(type) {
	case map[string]interface{}:
		kind := reflect.Invalid
		if node != nil {
			kind = node.kind
		}
		switch kind {
		case reflect.Slice, reflect.Array:
			if arr, ok := mapToSlice(v, node.elem); ok {
				return arr
			}
		case reflect.Map:
			out := make(map[string]interface{}, len(v))
			for k, item := range v {
				out[k] = convertNested(item, node.elem)
			}
			return out
		case reflect.Struct:
			out := make(map[string]interface{}, len(v))
			for k, item := range v {
				out[k] = convertNested(item, node.field(k))
			}
			return out
		default:
			if isNumericArrayMap(v) {
				arr, _ := mapToSlice(v, nil)
				return arr
			}
		}
		out := make(map[string]interface{}, len(v))
		for k, item := range v {
			out[k] = convertNested(item, nil)
		}
		return out
	case string:
		return convertLeaf(v, node)
	default:
		return data
	}
}

// mapToSlice mengubah map berkey index numerik menjadi slice (index yang hilang menjadi null).
func mapToSlice(m map[string]interface{}, elem *typeNode) ([]interface{}, bool) {
	maxIdx := -1
	for k := range m {
		i, err := strconv.Atoi(k)
		if err != nil || i < 0 || strconv.Itoa(i) != k {
			return nil, false
		}
		if i > maxIdx {
			maxIdx = i
		}
	}
	// Batasi ukuran agar index yang sangat besar tidak memicu alokasi raksasa.
	if maxIdx >= 4*len(m)+1024 {
		return nil, false
	}
	arr := make([]interface{}, maxIdx+1)
	for k, item := range m {
		i, _ := strconv.Atoi(k)
		arr[i] = convertNested(item, elem)
	}
	return arr, true
}

// isNumericArrayMap mengecek apakah map memiliki key berupa angka berurutan mulai dari 0.
func isNumericArrayMap(m map[string]interface{}) bool {
	if len(m) == 0 {
		return false
	}
	for i := 0; i < len(m); i++ {
		if _, exists := m[strconv.Itoa(i)]; !exists {
			return false
		}
	}
	return true
}

// convertLeaf mengkonversi nilai string berdasarkan tipe target.
func convertLeaf(value string, node *typeNode) interface{} {
	if node == nil {
		return convertStringToJSONType(value)
	}
	switch node.kind {
	case reflect.String:
		return value
	case reflect.Interface:
		return convertStringToJSONType(value)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if value == "" {
			return nil
		}
		if v, err := strconv.ParseInt(value, 10, 64); err == nil {
			return v
		}
		return value
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if value == "" {
			return nil
		}
		if v, err := strconv.ParseUint(value, 10, 64); err == nil {
			return v
		}
		return value
	case reflect.Float32, reflect.Float64:
		if value == "" {
			return nil
		}
		if v, ok := parseFiniteFloat(value); ok {
			return v
		}
		return value
	case reflect.Bool:
		if value == "" {
			return nil
		}
		if v, err := strconv.ParseBool(value); err == nil {
			return v
		}
		return value
	case reflect.Struct, reflect.Slice, reflect.Array, reflect.Map:
		// "" = null JSON di dalam array (mis. [{"a":1}, null]) -> zero value / nil pointer.
		if value == "" {
			return nil
		}
		return value
	default:
		return value
	}
}

// convertStringToJSONType adalah fallback auto-detect ketika tipe target tidak diketahui.
// Urutan: integer, float, lalu boolean literal "true"/"false" saja; sehingga "0"/"1"
// tetap angka dan "t"/"f" tetap string.
func convertStringToJSONType(value string) interface{} {
	if v, err := strconv.ParseInt(value, 10, 64); err == nil {
		return v
	}
	if v, ok := parseFiniteFloat(value); ok {
		return v
	}
	if strings.EqualFold(value, "true") {
		return true
	}
	if strings.EqualFold(value, "false") {
		return false
	}
	return value
}

// parseFiniteFloat mem-parse float dan menolak NaN/Inf (tidak bisa di-marshal ke JSON).
func parseFiniteFloat(value string) (float64, bool) {
	f, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// nestedFor menyiapkan data bertingkat type-aware dari storage (subtree prefix, "" = semua)
// untuk di-marshal lalu di-unmarshal ke out. Caller wajib memegang c.mu (read lock).
func (c *Config) nestedFor(prefix string, out interface{}) interface{} {
	node := c.typeNodeFor(out)
	nested := buildNested(c.storage, prefix)
	if prefix != "" && len(nested) == 0 {
		return nil
	}
	return convertNested(nested, node)
}
