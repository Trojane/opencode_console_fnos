// profile.go —— 保留键顺序的 JSON 对象读写。
//
// 官方 opencode 用 `JSON.stringify(manifest, null, 2)` 回写 profile 清单（package.json）；
// JavaScript 对象保留插入顺序，而 Go 的 map 会把键排序，直接 Marshal 会让整个
// package.json 的字段顺序被打乱。providers.go 改写 opencode.json 时同样需要这一点，
// 因此这里只保留最基础的 orderedObject 实现。
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// orderedObject 是一个保留键顺序的 JSON 对象。
//
// 只解析/回写需要改动的对象，其余字段按原始 JSON 片段保留，尽量让文件只发生
// 预期内的变化。
type orderedObject struct {
	keys []string
	vals map[string]json.RawMessage
}

func newOrderedObject() *orderedObject {
	return &orderedObject{vals: map[string]json.RawMessage{}}
}

// parseOrderedObject 解析一个 JSON 对象，保留键顺序与各值的原始片段。
func parseOrderedObject(raw []byte) (*orderedObject, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, fmt.Errorf("expected a JSON object")
	}
	obj := newOrderedObject()
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, fmt.Errorf("expected a JSON object key")
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		obj.set(key, value)
	}
	if _, err := dec.Token(); err != nil { // closing '}'
		return nil, err
	}
	return obj, nil
}

// set 更新一个键；已存在时保持原位置，否则追加到末尾。
func (o *orderedObject) set(key string, value []byte) {
	if _, ok := o.vals[key]; !ok {
		o.keys = append(o.keys, key)
	}
	o.vals[key] = append(json.RawMessage(nil), value...)
}

// object 读取一个子对象；键不存在或值为 null 时返回 (nil, false, nil)。
func (o *orderedObject) object(key string) (*orderedObject, bool, error) {
	raw, ok := o.vals[key]
	if !ok {
		return nil, false, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, false, nil
	}
	if trimmed[0] != '{' {
		return nil, false, fmt.Errorf("%s must be a JSON object", key)
	}
	parsed, err := parseOrderedObject(trimmed)
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", key, err)
	}
	return parsed, true, nil
}

// marshal 按保留的键顺序输出紧凑 JSON。
func (o *orderedObject) marshal() []byte {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, key := range o.keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		encodedKey, _ := json.Marshal(key)
		buf.Write(encodedKey)
		buf.WriteByte(':')
		buf.Write(o.vals[key])
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

// marshalIndent 输出与官方 `JSON.stringify(..., null, 2)` 相近的缩进 JSON。
func (o *orderedObject) marshalIndent() ([]byte, error) {
	var out bytes.Buffer
	if err := json.Indent(&out, o.marshal(), "", "  "); err != nil {
		return nil, err
	}
	out.WriteByte('\n')
	return out.Bytes(), nil
}
