// Portions of this file (decoder, deep map merge, placeholder resolution, and
// value conversion/scanning semantics) are adapted from
// github.com/go-kratos/kratos/v3@v3.0.0/config (options.go, reader.go, merge.go,
// value.go), licensed under the MIT License:
//
// MIT License
//
// Copyright (c) 2020 go-kratos
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in all
// copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
// SOFTWARE.

package startup

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/go-kratos/kratos/v3/config"
	"github.com/go-kratos/kratos/v3/encoding"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

var (
	snapshotPlaceholderRegexp  = regexp.MustCompile(`\${(.*?)}`)
	errSnapshotNullPlaceholder = errors.New("config placeholder references null value")
)

type snapshotHandle interface {
	Load() error
	Scan(v any) error
	Close() error
}

// snapshotConfig loads Kratos config sources synchronously once without calling
// Watch, spawning background watcher goroutines, or emitting Kratos logs.
type snapshotConfig struct {
	sources []config.Source
	values  map[string]any
	data    []byte
	loaded  bool
	closed  bool
}

func newSnapshotConfig(sources ...config.Source) *snapshotConfig {
	return &snapshotConfig{sources: sources}
}

func (c *snapshotConfig) Load() error {
	c.values = nil
	c.data = nil
	c.loaded = false
	c.closed = false

	merged := make(map[string]any)
	for _, src := range c.sources {
		if src == nil {
			return errors.New("nil config source")
		}
		kvs, err := src.Load()
		if err != nil {
			return err
		}
		for _, kv := range kvs {
			if kv == nil {
				continue
			}
			next, err := decodeSnapshotKV(kv)
			if err != nil {
				return err
			}
			nextMap, ok := convertSnapshotMap(next).(map[string]any)
			if !ok {
				return fmt.Errorf("config source %q did not decode to an object", kv.Key)
			}
			mergeSnapshotMap(merged, nextMap)
		}
	}
	if err := resolveSnapshotMap(merged, merged); err != nil {
		return err
	}
	c.values = merged
	c.loaded = true
	return nil
}

func (c *snapshotConfig) Scan(v any) error {
	if c.closed {
		return errors.New("config snapshot closed")
	}
	if !c.loaded {
		return errors.New("config snapshot not loaded")
	}
	if c.data == nil {
		data, err := json.Marshal(c.values)
		if err != nil {
			return err
		}
		c.data = data
	}
	if pb, ok := v.(proto.Message); ok {
		return protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(c.data, pb)
	}
	return json.Unmarshal(c.data, v)
}

func (c *snapshotConfig) Close() error {
	c.values = nil
	c.data = nil
	c.loaded = false
	c.closed = true
	return nil
}

func decodeSnapshotKV(kv *config.KeyValue) (map[string]any, error) {
	target := make(map[string]any)
	if kv.Format == "" {
		keys := strings.Split(kv.Key, ".")
		cur := target
		for i, k := range keys {
			if i == len(keys)-1 {
				cur[k] = kv.Value
				continue
			}
			sub := make(map[string]any)
			cur[k] = sub
			cur = sub
		}
		return target, nil
	}
	codec := encoding.GetCodec(kv.Format)
	if codec == nil {
		return nil, fmt.Errorf("unsupported key: %s format: %s", kv.Key, kv.Format)
	}
	if err := codec.Unmarshal(kv.Value, &target); err != nil {
		return nil, err
	}
	return target, nil
}

func convertSnapshotMap(src any) any {
	switch m := src.(type) {
	case map[string]any:
		dst := make(map[string]any, len(m))
		for k, v := range m {
			dst[k] = convertSnapshotMap(v)
		}
		return dst
	case map[any]any:
		dst := make(map[string]any, len(m))
		for k, v := range m {
			dst[fmt.Sprint(k)] = convertSnapshotMap(v)
		}
		return dst
	case []any:
		dst := make([]any, len(m))
		for i, v := range m {
			dst[i] = convertSnapshotMap(v)
		}
		return dst
	case []byte:
		return string(m)
	default:
		return src
	}
}

func mergeSnapshotMap(dst, src map[string]any) {
	for key, srcVal := range src {
		if srcMap, ok := srcVal.(map[string]any); ok {
			if dstMap, ok := dst[key].(map[string]any); ok {
				mergeSnapshotMap(dstMap, srcMap)
				continue
			}
		}
		dst[key] = cloneSnapshotValue(srcVal)
	}
}

func cloneSnapshotValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		cloned := make(map[string]any, len(val))
		mergeSnapshotMap(cloned, val)
		return cloned
	case []any:
		cloned := make([]any, len(val))
		for i, item := range val {
			cloned[i] = cloneSnapshotValue(item)
		}
		return cloned
	default:
		return val
	}
}

func resolveSnapshotMap(sub, root map[string]any) error {
	for k, v := range sub {
		switch vt := v.(type) {
		case string:
			expanded, err := expandSnapshotString(vt, root)
			if err != nil {
				return err
			}
			sub[k] = expanded
		case map[string]any:
			if err := resolveSnapshotMap(vt, root); err != nil {
				return err
			}
		case []any:
			if err := resolveSnapshotSlice(vt, root); err != nil {
				return err
			}
		}
	}
	return nil
}

func resolveSnapshotSlice(items []any, root map[string]any) error {
	for i, item := range items {
		switch it := item.(type) {
		case string:
			expanded, err := expandSnapshotString(it, root)
			if err != nil {
				return err
			}
			items[i] = expanded
		case map[string]any:
			if err := resolveSnapshotMap(it, root); err != nil {
				return err
			}
		}
	}
	return nil
}

func expandSnapshotString(s string, root map[string]any) (string, error) {
	matches := snapshotPlaceholderRegexp.FindAllStringSubmatch(s, -1)
	for _, match := range matches {
		if len(match) != 2 {
			continue
		}
		replacement, err := lookupSnapshotPlaceholder(root, match[1])
		if err != nil {
			return "", err
		}
		s = strings.ReplaceAll(s, match[0], replacement)
	}
	return s, nil
}

func lookupSnapshotPlaceholder(root map[string]any, expr string) (string, error) {
	args := strings.SplitN(strings.TrimSpace(expr), ":", 2)
	if val, ok := readSnapshotValue(root, args[0]); ok {
		if val == nil {
			return "", errSnapshotNullPlaceholder
		}
		if s, ok := formatSnapshotScalar(val); ok {
			return s, nil
		}
		return "", nil
	}
	if len(args) > 1 {
		return args[1], nil
	}
	return "", nil
}

func readSnapshotValue(values map[string]any, path string) (any, bool) {
	next := values
	keys := strings.Split(path, ".")
	last := len(keys) - 1
	for idx, key := range keys {
		val, ok := next[key]
		if !ok {
			return nil, false
		}
		if idx == last {
			return val, true
		}
		sub, ok := val.(map[string]any)
		if !ok {
			return nil, false
		}
		next = sub
	}
	return nil, false
}

func formatSnapshotScalar(v any) (string, bool) {
	switch val := v.(type) {
	case string:
		return val, true
	case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return fmt.Sprint(val), true
	case []byte:
		return string(val), true
	case fmt.Stringer:
		return val.String(), true
	default:
		return "", false
	}
}
