package ui_test

import (
	"context"
	"strings"
	"testing"

	"github.com/a-h/templ"

	"github.com/aaronl1011/letterbox/internal/ui"
)

func render(t *testing.T, c templ.Component) string {
	t.Helper()
	var b strings.Builder
	if err := c.Render(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestRefs(t *testing.T) {
	if got := render(t, ui.Ref("list", "01a2", "Car <jobs>")); got != `<span data-ref="list:01a2">Car &lt;jobs&gt;</span>` {
		t.Errorf("Ref = %s", got)
	}
	want := `<hx-partial hx-target="[data-ref=&#34;list:01a2&#34;]" hx-swap="textContent">Car jobs</hx-partial>`
	if got := render(t, ui.Renamed("list", "01a2", "Car jobs")); got != want {
		t.Errorf("Renamed = %s", got)
	}
	// Nothing in a key can break out of the selector.
	if got := render(t, ui.Ref(`li"st`, `x"] , body [y`, "t")); !strings.Contains(got, `data-ref="list:xbodyy"`) {
		t.Errorf("unsafe key = %s", got)
	}
}
