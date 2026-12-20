package action

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"sync"

	"github.com/aaronl1011/letterbox/internal/platform/blob"
	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
)

// MaxFiles bounds the files in one action.
const MaxFiles = 20

var fileType = reflect.TypeFor[blob.File]()

// fileField is an action field that takes a file (blob.File) or files ([]blob.File).
type fileField struct {
	index  []int
	name   string
	many   bool
	limits blob.Limits
}

var fileFieldCache sync.Map // reflect.Type → []fileField

// fileFields lists t's file fields, reading their accept and max tags.
func fileFields(t reflect.Type) ([]fileField, error) {
	if v, ok := fileFieldCache.Load(t); ok {
		return v.([]fileField), nil
	}
	var out []fileField
	if t.Kind() == reflect.Struct {
		for _, f := range reflect.VisibleFields(t) {
			many := f.Type.Kind() == reflect.Slice && f.Type.Elem() == fileType
			if f.Type != fileType && !many || !f.IsExported() {
				continue
			}
			name := JSONName(f)
			l, err := blob.ParseLimits(f.Tag.Get("accept"), f.Tag.Get("max"))
			if err != nil {
				return nil, fmt.Errorf("%s.%s: %w", t, f.Name, err)
			}
			out = append(out, fileField{index: f.Index, name: name, many: many, limits: l})
		}
	}
	fileFieldCache.Store(t, out)
	return out, nil
}

// CheckFileTags validates every action's file field tags (accept, max), so a typo
// fails at boot rather than on the first upload.
func (d *Dispatcher) CheckFileTags() error {
	for _, def := range d.cat.Actions() {
		if _, err := fileFields(def.Type); err != nil {
			return fmt.Errorf("action %s: %w", def.Name, err)
		}
	}
	return nil
}

func findField(ff []fileField, name string) *fileField {
	for i := range ff {
		if ff[i].name == name {
			return &ff[i]
		}
	}
	return nil
}

// checkFiles confirms each File in v is stored in the tenant and within its
// field's limits, replacing its size and type with what's stored (a client could
// claim anything).
func (d *Dispatcher) checkFiles(ctx context.Context, def *catalog.ActionDef, tenant string, v any) (any, error) {
	ff, err := fileFields(def.Type)
	if err != nil || len(ff) == 0 {
		return v, err
	}
	rv := reflect.New(def.Type).Elem()
	rv.Set(reflect.ValueOf(v))
	for _, f := range ff {
		fv := rv.FieldByIndex(f.index)
		check := func(x reflect.Value) error {
			file := x.Interface().(blob.File)
			if file.IsZero() {
				return nil
			}
			if d.Files == nil {
				return catalog.Invalid(f.name, "uploads aren't enabled")
			}
			got, err := d.Files.Check(ctx, tenant, file)
			if err == nil {
				err = f.limits.Allow(got)
			}
			if p := (*blob.Problem)(nil); errors.As(err, &p) {
				return catalog.Invalid(f.name, p.Msg)
			}
			if err != nil {
				return err
			}
			x.Set(reflect.ValueOf(got))
			return nil
		}
		if f.many {
			if fv.Len() > MaxFiles {
				return nil, catalog.Invalid(f.name, fmt.Sprintf("at most %d files", MaxFiles))
			}
			for i := range fv.Len() {
				if err := check(fv.Index(i)); err != nil {
					return nil, err
				}
			}
		} else if err := check(fv); err != nil {
			return nil, err
		}
	}
	return rv.Interface(), nil
}

// readMultipart streams a multipart form: file parts go straight into the file
// store (within their field's limits), other parts become form values.
func (d *Dispatcher) readMultipart(ctx context.Context, r *http.Request, def *catalog.ActionDef, who identity.Principal) (url.Values, map[string][]blob.File, error) {
	ff, err := fileFields(def.Type)
	if err != nil {
		return nil, nil, err
	}
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, nil, catalog.Invalid("", "unreadable body")
	}
	form, files := url.Values{}, map[string][]blob.File{}
	text, count := 0, 0
	for {
		p, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, tooLarge(err)
		}
		name := p.FormName()
		if name == "" {
			continue
		}
		if p.FileName() == "" { // a plain value (or a file input left empty)
			b, err := io.ReadAll(io.LimitReader(p, int64(MaxBody-text+1)))
			if err != nil {
				return nil, nil, tooLarge(err)
			}
			if text += len(b); text > MaxBody {
				return nil, nil, catalog.Invalid("", "payload too large")
			}
			form.Add(name, string(b))
			continue
		}
		f := findField(ff, name)
		switch {
		case f == nil:
			return nil, nil, catalog.Invalid(name, "doesn't take a file")
		case d.Files == nil:
			return nil, nil, catalog.Invalid(name, "uploads aren't enabled")
		case !f.many && len(files[name]) > 0:
			return nil, nil, catalog.Invalid(name, "takes one file")
		}
		if count++; count > MaxFiles {
			return nil, nil, catalog.Invalid(name, fmt.Sprintf("at most %d files", MaxFiles))
		}
		file, err := d.Files.Save(ctx, who.Tenant, p.FileName(), p, f.limits)
		var prob *blob.Problem
		if errors.As(err, &prob) {
			return nil, nil, catalog.Invalid(name, prob.Msg)
		}
		if err != nil {
			return nil, nil, tooLarge(err)
		}
		files[name] = append(files[name], file)
	}
	return form, files, nil
}

// uploadLimit is the body limit for an action: room for its files, if it takes any.
func (d *Dispatcher) uploadLimit(def *catalog.ActionDef) int64 {
	ff, _ := fileFields(def.Type)
	if len(ff) == 0 || d.Files == nil {
		return MaxBody
	}
	return MaxBody + MaxFiles*d.Files.Max
}
