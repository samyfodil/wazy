package wasip3

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/samyfodil/wazy/component"
)

// table holds a host resource's objects, by rep: index plus one.
type table[T any] struct {
	items []T
	live  []bool
	free  []uint32
}

func (t *table[T]) add(v T) uint32 {
	if n := len(t.free); n > 0 {
		i := t.free[n-1]
		t.free = t.free[:n-1]
		t.items[i], t.live[i] = v, true
		return i + 1
	}
	t.items, t.live = append(t.items, v), append(t.live, true)
	return uint32(len(t.items))
}

func (t *table[T]) get(rep uint32) (T, bool) {
	if rep == 0 || int(rep) > len(t.items) || !t.live[rep-1] {
		var zero T
		return zero, false
	}
	return t.items[rep-1], true
}

func (t *table[T]) remove(rep uint32) (T, bool) {
	v, ok := t.get(rep)
	if ok {
		var zero T
		t.items[rep-1], t.live[rep-1] = zero, false
		t.free = append(t.free, rep-1)
	}
	return v, ok
}

// fields is wasi:http's fields: an ordered multimap of names, matched without
// regard to case, to byte values.
type fields struct {
	names     []string
	values    [][]byte
	immutable bool
}

// forbidden are the hop-by-hop fields a guest may not set: they describe one
// connection, which is the host's.
var forbidden = map[string]bool{
	"connection": true, "keep-alive": true, "proxy-authenticate": true, "proxy-authorization": true,
	"proxy-connection": true, "te": true, "transfer-encoding": true, "upgrade": true, "http2-settings": true,
}

func validName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			continue
		}
		if !strings.ContainsRune("!#$%&'*+-.^_`|~", rune(c)) {
			return false
		}
	}
	return true
}

func validValue(v []byte) bool {
	for _, c := range v {
		if c == '\r' || c == '\n' || c == 0 {
			return false
		}
	}
	return true
}

// check reports the header-error a change to name would be, or -1.
func (f *fields) check(name string, values ...[]byte) int64 {
	if f.immutable {
		return int64(headerImmutable)
	}
	if !validName(name) {
		return int64(headerInvalidSyntax)
	}
	for _, v := range values {
		if !validValue(v) {
			return int64(headerInvalidSyntax)
		}
	}
	if forbidden[strings.ToLower(name)] {
		return int64(headerForbidden)
	}
	return -1
}

func (f *fields) get(name string) []component.Value {
	out := []component.Value{}
	for i, n := range f.names {
		if strings.EqualFold(n, name) {
			out = append(out, f.values[i])
		}
	}
	return out
}

func (f *fields) delete(name string) {
	j := 0
	for i, n := range f.names {
		if !strings.EqualFold(n, name) {
			f.names[j], f.values[j] = n, f.values[i]
			j++
		}
	}
	f.names, f.values = f.names[:j], f.values[:j]
}

func (f *fields) add(name string, v []byte) {
	f.names = append(f.names, name)
	f.values = append(f.values, v)
}

func (f *fields) clone() *fields {
	c := &fields{names: append([]string(nil), f.names...), values: make([][]byte, len(f.values))}
	for i, v := range f.values {
		c.values[i] = append([]byte(nil), v...)
	}
	return c
}

// header is f as net/http's Header.
func (f *fields) header() http.Header {
	h := make(http.Header, len(f.names))
	for i, n := range f.names {
		h.Add(n, string(f.values[i]))
	}
	return h
}

// fieldsOf is h as fields, without the ones a guest could not have set.
func fieldsOf(h http.Header, immutable bool) *fields {
	f := &fields{immutable: immutable}
	for n, vs := range h {
		if forbidden[strings.ToLower(n)] {
			continue
		}
		for _, v := range vs {
			f.add(strings.ToLower(n), []byte(v))
		}
	}
	return f
}

func headerErr(code int64) component.ResultValue {
	return component.ResultValue{IsErr: true, Payload: variant(uint32(code), nil)}
}

func (x *httpHost) fieldsOf(rep component.Value) (*fields, error) {
	r, _ := rep.(uint32)
	f, ok := x.fields.get(r)
	if !ok {
		return nil, fmt.Errorf("wasi:http: fields %d is not live", r)
	}
	return f, nil
}

// fieldsOptions registers the fields resource's functions.
func (x *httpHost) fieldsOptions(types string) []component.Option {
	t := httpTypesOnce()
	str := t.str
	reg := func(name string, fn component.HostFunc, params []component.TypeRef, result component.TypeRef) component.Option {
		return component.WithImportCustom(types, name, fn, t.fn(params, result), t.tbl.Resolver())
	}
	errOnly := t.headerResult
	return []component.Option{
		reg("[constructor]fields", func(context.Context, []component.Value) ([]component.Value, error) {
			return []component.Value{x.fields.add(&fields{})}, nil
		}, nil, t.fields),
		reg("[static]fields.from-list", func(_ context.Context, args []component.Value) ([]component.Value, error) {
			entries, _ := args[0].([]component.Value)
			f := &fields{}
			for _, e := range entries {
				kv, _ := e.([]component.Value)
				if len(kv) != 2 {
					return nil, fmt.Errorf("fields.from-list: entry is %T", e)
				}
				name, _ := kv[0].(string)
				val, _ := kv[1].([]byte)
				if code := f.check(name, val); code >= 0 {
					return []component.Value{headerErr(code)}, nil
				}
				f.add(name, val)
			}
			return []component.Value{component.ResultValue{Payload: x.own(fieldsTag, x.fields.add(f))}}, nil
		}, refs(t.entries), t.fieldsRes),
		reg("[method]fields.get", func(_ context.Context, args []component.Value) ([]component.Value, error) {
			f, err := x.fieldsOf(args[0])
			if err != nil {
				return nil, err
			}
			name, _ := args[1].(string)
			return []component.Value{f.get(name)}, nil
		}, refs(t.bFields, str), t.values),
		reg("[method]fields.has", func(_ context.Context, args []component.Value) ([]component.Value, error) {
			f, err := x.fieldsOf(args[0])
			if err != nil {
				return nil, err
			}
			name, _ := args[1].(string)
			return []component.Value{len(f.get(name)) > 0}, nil
		}, refs(t.bFields, str), component.Prim("bool")),
		reg("[method]fields.set", func(_ context.Context, args []component.Value) ([]component.Value, error) {
			f, err := x.fieldsOf(args[0])
			if err != nil {
				return nil, err
			}
			name, _ := args[1].(string)
			list, _ := args[2].([]component.Value)
			vals := make([][]byte, len(list))
			for i, v := range list {
				vals[i], _ = v.([]byte)
			}
			if code := f.check(name, vals...); code >= 0 {
				return []component.Value{headerErr(code)}, nil
			}
			f.delete(name)
			for _, v := range vals {
				f.add(name, v)
			}
			return []component.Value{component.ResultValue{}}, nil
		}, refs(t.bFields, str, t.values), errOnly),
		reg("[method]fields.delete", func(_ context.Context, args []component.Value) ([]component.Value, error) {
			f, err := x.fieldsOf(args[0])
			if err != nil {
				return nil, err
			}
			name, _ := args[1].(string)
			if code := f.check(name); code >= 0 {
				return []component.Value{headerErr(code)}, nil
			}
			f.delete(name)
			return []component.Value{component.ResultValue{}}, nil
		}, refs(t.bFields, str), errOnly),
		reg("[method]fields.get-and-delete", func(_ context.Context, args []component.Value) ([]component.Value, error) {
			f, err := x.fieldsOf(args[0])
			if err != nil {
				return nil, err
			}
			name, _ := args[1].(string)
			if code := f.check(name); code >= 0 {
				return []component.Value{headerErr(code)}, nil
			}
			vals := f.get(name)
			f.delete(name)
			return []component.Value{component.ResultValue{Payload: vals}}, nil
		}, refs(t.bFields, str), t.valuesResult),
		reg("[method]fields.append", func(_ context.Context, args []component.Value) ([]component.Value, error) {
			f, err := x.fieldsOf(args[0])
			if err != nil {
				return nil, err
			}
			name, _ := args[1].(string)
			val, _ := args[2].([]byte)
			if code := f.check(name, val); code >= 0 {
				return []component.Value{headerErr(code)}, nil
			}
			f.add(name, val)
			return []component.Value{component.ResultValue{}}, nil
		}, refs(t.bFields, str, t.bytes), errOnly),
		reg("[method]fields.copy-all", func(_ context.Context, args []component.Value) ([]component.Value, error) {
			f, err := x.fieldsOf(args[0])
			if err != nil {
				return nil, err
			}
			out := make([]component.Value, len(f.names))
			for i, n := range f.names {
				out[i] = []component.Value{n, f.values[i]}
			}
			return []component.Value{out}, nil
		}, refs(t.bFields), t.entries),
		reg("[method]fields.clone", func(_ context.Context, args []component.Value) ([]component.Value, error) {
			f, err := x.fieldsOf(args[0])
			if err != nil {
				return nil, err
			}
			return []component.Value{x.fields.add(f.clone())}, nil
		}, refs(t.bFields), t.fields),
	}
}
