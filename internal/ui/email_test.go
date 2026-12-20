package ui_test

import (
	"context"
	"strings"
	"testing"

	"github.com/a-h/templ"

	"github.com/aaronl1011/letterbox/internal/ui"
)

// An email is in the brand's look, with the template's where the brand says
// nothing, and carries its body, button and small print.
func TestAnEmailIsInTheBrandsLook(t *testing.T) {
	b := ui.Brand{Name: "Acme", Email: ui.BrandEmail{Background: "#f9f4eb", Button: "#2f5d50", Heading: "Georgia, serif"}}
	parts := ui.EmailParts{Heading: templ.Raw("Hello"), Action: templ.Raw("Open"), Link: "https://acme.test/x", Note: templ.Raw("small print")}
	var out strings.Builder
	body := templ.WithChildren(context.Background(), templ.Raw("<p>the body</p>"))
	if err := ui.Email(b, parts).Render(body, &out); err != nil {
		t.Fatal(err)
	}
	html := out.String()
	for _, want := range []string{
		"background:#f9f4eb", "background:#2f5d50", "font-family:Georgia, serif", ">Acme<", "Hello", "<p>the body</p>",
		`href="https://acme.test/x"`, ">Open<", "small print", "color:" + ui.DefaultBrand.Email.ButtonText,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("missing %q in %s", want, html)
		}
	}
}
