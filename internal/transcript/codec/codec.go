// Package codec preserves registered CCR material in execution checkpoints.
// Plain fields use encoding/json. Only tagged records need polymorphic values.
package codec

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
)

type Option struct {
	name        string
	typ, record reflect.Type
	encode      func(any) (any, error)
	decode      func(any) (any, error)
}
type handler[T, R any] interface {
	Encode(T) (R, error)
	Decode(R) (T, error)
}

func WithHandler[T, R any](name string, h handler[T, R]) Option {
	return Option{name, reflect.TypeFor[T](), reflect.TypeFor[R](), func(v any) (any, error) { return h.Encode(v.(T)) }, func(v any) (any, error) { return h.Decode(v.(R)) }}
}
func Type[T any](name string) Option {
	return Option{name: name, typ: reflect.TypeFor[T](), record: reflect.TypeFor[T]()}
}

type Codec interface {
	Marshal(any) ([]byte, error)
	Unmarshal([]byte, any) error
}
type registry struct {
	types map[reflect.Type]Option
	names map[string]Option
}

func New(options ...Option) (Codec, error) {
	c := &registry{map[reflect.Type]Option{}, map[string]Option{}}
	for _, o := range options {
		if _, ok := c.names[o.name]; ok {
			return nil, fmt.Errorf("duplicate checkpoint type %s", o.name)
		}
		c.names[o.name] = o
		c.types[o.typ] = o
	}
	return c, nil
}

type packet struct {
	Kind  string          `json:"kind"`
	Value json.RawMessage `json:"value"`
}

func (c *registry) Marshal(v any) ([]byte, error) { return c.write(reflect.ValueOf(v), true) }
func (c *registry) write(v reflect.Value, wrap bool) (json.RawMessage, error) {
	if !v.IsValid() {
		return []byte("null"), nil
	}
	t := v.Type()
	if t.Kind() == reflect.Interface {
		if v.IsNil() {
			return []byte("null"), nil
		}
		return c.write(v.Elem(), true)
	}
	if t.Kind() == reflect.Pointer && v.IsNil() {
		return []byte("null"), nil
	}
	if wrap {
		o, ok := c.types[t]
		if !ok && t.Kind() == reflect.Pointer {
			return c.write(v.Elem(), true)
		}
		if !ok {
			return nil, fmt.Errorf("unregistered checkpoint type %s", t)
		}
		value := v.Interface()
		if o.encode != nil {
			var err error
			value, err = o.encode(value)
			if err != nil {
				return nil, err
			}
		}
		raw, err := c.write(reflect.ValueOf(value), false)
		if err != nil {
			return nil, err
		}
		return json.Marshal(packet{o.name, raw})
	}
	if t.Kind() == reflect.Slice && t.Elem().Kind() != reflect.Uint8 {
		if v.IsNil() {
			return []byte("null"), nil
		}
		items := make([]json.RawMessage, v.Len())
		for i := range items {
			val := v.Index(i)
			_, registered := c.types[val.Type()]
			raw, err := c.write(val, registered)
			if err != nil {
				return nil, err
			}
			items[i] = raw
		}
		return json.Marshal(items)
	}
	if t.Kind() == reflect.Struct {
		fields := map[string]json.RawMessage{}
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			name := strings.Split(f.Tag.Get("codec"), ",")[0]
			if name == "" {
				continue
			}
			_, registered := c.types[f.Type]
			raw, err := c.write(v.Field(i), registered)
			if err != nil {
				return nil, err
			}
			fields[name] = raw
		}
		if len(fields) > 0 {
			return json.Marshal(fields)
		}
	}
	return json.Marshal(v.Interface())
}
func (c *registry) Unmarshal(data []byte, dest any) error {
	v := reflect.ValueOf(dest)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return fmt.Errorf("checkpoint requires a non-nil pointer")
	}
	return c.read(data, v.Elem(), true)
}
func (c *registry) read(data []byte, v reflect.Value, wrap bool) error {
	if string(data) == "null" {
		v.SetZero()
		return nil
	}
	t := v.Type()
	if wrap || t.Kind() == reflect.Interface {
		var p packet
		if err := json.Unmarshal(data, &p); err != nil {
			return err
		}
		o, ok := c.names[p.Kind]
		if !ok {
			return fmt.Errorf("unknown checkpoint type %q", p.Kind)
		}
		rec := reflect.New(o.record).Elem()
		if err := c.read(p.Value, rec, false); err != nil {
			return err
		}
		val := rec.Interface()
		if o.decode != nil {
			var err error
			val, err = o.decode(val)
			if err != nil {
				return err
			}
		}
		src := reflect.ValueOf(val)
		if !src.Type().AssignableTo(t) {
			return fmt.Errorf("checkpoint %s does not fit %s", p.Kind, t)
		}
		v.Set(src)
		return nil
	}
	if t.Kind() == reflect.Slice && t.Elem().Kind() != reflect.Uint8 {
		var items []json.RawMessage
		if err := json.Unmarshal(data, &items); err != nil {
			return err
		}
		v.Set(reflect.MakeSlice(t, len(items), len(items)))
		_, registered := c.types[t.Elem()]
		for i, item := range items {
			if err := c.read(item, v.Index(i), registered); err != nil {
				return err
			}
		}
		return nil
	}
	if t.Kind() == reflect.Struct {
		var fields map[string]json.RawMessage
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			name := strings.Split(f.Tag.Get("codec"), ",")[0]
			if name == "" {
				continue
			}
			if fields == nil {
				if err := json.Unmarshal(data, &fields); err != nil {
					return err
				}
			}
			if raw, ok := fields[name]; ok {
				_, registered := c.types[f.Type]
				if err := c.read(raw, v.Field(i), registered); err != nil {
					return err
				}
			}
		}
		if fields != nil {
			return nil
		}
	}
	return json.Unmarshal(data, v.Addr().Interface())
}
