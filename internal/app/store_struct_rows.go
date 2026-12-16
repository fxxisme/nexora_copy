package app

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
)

// SQL columns follow the public field names. Only maps, lists and polymorphic
// fields use JSON; account identity, credentials, quota and state are columns.
// This small codec keeps SQLite and PostgreSQL on the same explicit schema.
type structSQLField struct {
	index            int
	name, definition string
	json             bool
}
type structSQLCodec[T any] struct{ fields []structSQLField }

func newStructSQLCodec[T any](excluded ...string) structSQLCodec[T] {
	t := reflect.TypeFor[T]()
	codec := structSQLCodec[T]{}
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		name := strings.Split(field.Tag.Get("json"), ",")[0]
		if field.PkgPath != "" || name == "" || name == "-" || field.Tag.Get("db") == "-" {
			continue
		}
		skip := false
		for _, value := range excluded {
			if name == value {
				skip = true
			}
		}
		if skip {
			continue
		}
		f := structSQLField{index: i, name: name}
		kind := field.Type.Kind()
		nullable := kind == reflect.Pointer
		if nullable {
			kind = field.Type.Elem().Kind()
		}
		switch kind {
		case reflect.String:
			f.definition = "TEXT"
		case reflect.Int, reflect.Int64:
			f.definition = "BIGINT"
		case reflect.Bool:
			f.definition = "BOOLEAN"
		default:
			f.definition, f.json = "TEXT", true
		}
		if !nullable {
			switch {
			case f.json:
				f.definition += " NOT NULL DEFAULT 'null'"
			case kind == reflect.String:
				f.definition += " NOT NULL DEFAULT ''"
			case kind == reflect.Bool:
				f.definition += " NOT NULL DEFAULT FALSE"
			default:
				f.definition += " NOT NULL DEFAULT 0"
			}
		}
		codec.fields = append(codec.fields, f)
	}
	return codec
}
func (c structSQLCodec[T]) definitions() []string {
	out := make([]string, 0, len(c.fields))
	for _, f := range c.fields {
		out = append(out, f.name+" "+f.definition)
	}
	return out
}
func (c structSQLCodec[T]) columns() string {
	out := make([]string, 0, len(c.fields))
	for _, f := range c.fields {
		out = append(out, f.name)
	}
	return strings.Join(out, ",")
}
func (c structSQLCodec[T]) values(item T) ([]any, error) {
	v := reflect.ValueOf(item)
	out := make([]any, 0, len(c.fields))
	for _, f := range c.fields {
		value := v.Field(f.index).Interface()
		if f.json {
			data, err := json.Marshal(value)
			if err != nil {
				return nil, fmt.Errorf("encode %s: %w", f.name, err)
			}
			value = string(data)
		}
		out = append(out, value)
	}
	return out, nil
}

type sqlScanner interface{ Scan(...any) error }

func (c structSQLCodec[T]) scan(row sqlScanner, extra ...any) (T, error) {
	var item T
	v := reflect.ValueOf(&item).Elem()
	args := append([]any{}, extra...)
	texts := make([]sql.NullString, len(c.fields))
	for i, f := range c.fields {
		if f.json {
			args = append(args, &texts[i])
		} else {
			args = append(args, v.Field(f.index).Addr().Interface())
		}
	}
	if err := row.Scan(args...); err != nil {
		return item, err
	}
	for i, f := range c.fields {
		if f.json && texts[i].Valid && texts[i].String != "" {
			if err := json.Unmarshal([]byte(texts[i].String), v.Field(f.index).Addr().Interface()); err != nil {
				return item, fmt.Errorf("decode %s: %w", f.name, err)
			}
		}
	}
	return item, nil
}
func (s *Store) placeholders(n, start int) string {
	out := make([]string, n)
	for i := range out {
		out[i] = s.bind(start + i)
	}
	return strings.Join(out, ",")
}

// A callback may edit a map or a pointed-to value in place. Preserve the
// before-image so field-diff writes cannot silently discard such mutations.
func cloneSQLRecord[T any](item T) (T, error) {
	data, err := json.Marshal(item)
	if err != nil {
		return item, err
	}
	var copy T
	err = json.Unmarshal(data, &copy)
	return copy, err
}
