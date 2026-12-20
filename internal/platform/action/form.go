package action

import (
	"encoding"
	"encoding/json"
	"net/url"
	"reflect"
	"strconv"
	"strings"

	"github.com/aaronl1011/letterbox/internal/platform/blob"
	"github.com/aaronl1011/letterbox/internal/platform/catalog"
)

var textUnmarshaler = reflect.TypeFor[encoding.TextUnmarshaler]()

// FormToJSON converts submitted form values into the JSON the action struct decodes,
// using the struct's json tags. That's how one struct serves forms (htmx, no-JS) and
// JSON (components, outbox, agent) alike.
//
// Keys starting with "_" are transport controls (_key, _next) and are ignored. Any
// other unknown key is rejected, as JSON rejects unknown fields.
func FormToJSON(t reflect.Type, form url.Values) ([]byte, error) { return formToJSON(t, form, nil) }

// formToJSON is FormToJSON with uploaded files for the struct's file fields.
func formToJSON(t reflect.Type, form url.Values, files map[string][]blob.File) ([]byte, error) {
	obj := map[string]any{}
	known := map[string]bool{}
	if err := formFields(t, form, obj, known); err != nil {
		return nil, err
	}
	ff, err := fileFields(t)
	if err != nil {
		return nil, err
	}
	for _, f := range ff {
		got := files[f.name]
		switch {
		case f.many && len(got) > 0:
			obj[f.name] = got
		case len(got) > 0:
			obj[f.name] = got[0]
		}
	}
	for k := range form {
		if !known[k] && !strings.HasPrefix(k, "_") {
			return nil, catalog.Invalid(k, "unknown field")
		}
	}
	return json.Marshal(obj)
}

func formFields(t reflect.Type, form url.Values, obj map[string]any, known map[string]bool) error {
	for i := range t.NumField() {
		f := t.Field(i)
		if f.Anonymous && f.Type.Kind() == reflect.Struct {
			if err := formFields(f.Type, form, obj, known); err != nil {
				return err
			}
			continue
		}
		if !f.IsExported() {
			continue
		}
		name := JSONName(f)
		if name == "" {
			continue
		}
		known[name] = true
		if f.Type == fileType || f.Type.Kind() == reflect.Slice && f.Type.Elem() == fileType {
			for _, v := range form[name] {
				if v != "" {
					return catalog.Invalid(name, "must be a file")
				}
			}
			continue // filled from the upload (formToJSON)
		}
		vals, ok := form[name]
		if !ok || len(vals) == 0 {
			continue
		}
		v, err := formValue(f.Type, vals)
		if err != nil {
			return catalog.Invalid(name, err.Error())
		}
		if v != nil {
			obj[name] = v
		}
	}
	return nil
}

func formValue(t reflect.Type, vals []string) (any, error) {
	last := vals[len(vals)-1] // with a hidden "false" before a checkbox, the last value wins
	if reflect.PointerTo(t).Implements(textUnmarshaler) {
		if last == "" {
			return nil, nil
		}
		return last, nil
	}
	switch t.Kind() {
	case reflect.String:
		return last, nil
	case reflect.Bool:
		switch strings.ToLower(last) {
		case "on", "true", "1", "yes":
			return true, nil
		case "", "off", "false", "0", "no":
			return false, nil
		}
		return nil, errNotA("boolean")
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		if strings.TrimSpace(last) == "" {
			return nil, nil
		}
		if _, err := strconv.ParseFloat(strings.TrimSpace(last), 64); err != nil {
			return nil, errNotA("number")
		}
		return json.Number(strings.TrimSpace(last)), nil
	case reflect.Slice:
		out := make([]any, 0, len(vals))
		for _, s := range vals {
			v, err := formValue(t.Elem(), []string{s})
			if err != nil {
				return nil, err
			}
			if v != nil {
				out = append(out, v)
			}
		}
		return out, nil
	case reflect.Pointer:
		return formValue(t.Elem(), vals)
	}
	return nil, errNotA("form-encodable value (send JSON)")
}

type formError string

func (e formError) Error() string { return string(e) }

func errNotA(what string) error { return formError("must be a " + what) }

// JSONName returns the JSON key for a struct field, or "" if it's skipped.
func JSONName(f reflect.StructField) string {
	tag := f.Tag.Get("json")
	if tag == "-" {
		return ""
	}
	name, _, _ := strings.Cut(tag, ",")
	if name == "" {
		return f.Name
	}
	return name
}
