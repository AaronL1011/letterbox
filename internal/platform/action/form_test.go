package action

import (
	"net/url"
	"reflect"
	"testing"

	"github.com/aaronl1011/letterbox/internal/platform/id"
)

type formAction struct {
	ID    id.ID    `json:"id,omitzero"`
	Title string   `json:"title"`
	Done  bool     `json:"done"`
	Count int      `json:"count"`
	Tags  []string `json:"tags"`
	Skip  string   `json:"-"`
}

func TestFormToJSON(t *testing.T) {
	got, err := FormToJSON(reflect.TypeFor[formAction](), url.Values{
		"title": {"hi"}, "done": {"false", "on"}, "count": {"3"}, "tags": {"a", "b"}, "id": {""}, "_key": {"x"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"count":3,"done":true,"tags":["a","b"],"title":"hi"}`; string(got) != want {
		t.Fatalf("got %s", got)
	}
	for _, bad := range []url.Values{{"count": {"x"}}, {"done": {"maybe"}}, {"Skip": {"1"}}, {"other": {"1"}}} {
		if _, err := FormToJSON(reflect.TypeFor[formAction](), bad); err == nil {
			t.Errorf("%v: want error", bad)
		}
	}
}
