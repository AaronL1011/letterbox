//go:build e2e

package e2e_test

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/aaronl1011/letterbox/e2e"
)

// A file chosen in the history dialog is posted as multipart by htmx, stored, and
// appears in the open dialog and the row; a second tab sees the row change live.
// Without JavaScript the same form works as a page.
func TestAttachAFileFromTheDialog(t *testing.T) {
	app := e2e.Start(t)
	p := app.Member(t, "alice@example.com", "Acme")
	addNotes(t, p, "Receipt")
	other := p.NewTab().Goto("/example").Live()
	p.Goto("/example").Live()

	pic := filepath.Join(t.TempDir(), "receipt.png")
	img := image.NewRGBA(image.Rect(0, 0, 120, 80))
	draw.Draw(img, img.Bounds(), &image.Uniform{color.RGBA{90, 110, 220, 255}}, image.Point{}, draw.Src)
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	if err := os.WriteFile(pic, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	p.MustElement(`li[data-title="Receipt"] a[aria-label="History"]`).MustClick()
	p.Wait("dialog", func() bool { return p.Count("#dialogs dialog[open] input[type=file]") == 1 })
	p.MustElement(`#dialogs dialog[open] input[type=file]`).MustSetFiles(pic)
	p.Click(`#dialogs dialog[open] form[action$="example.attach.v1"] button`)
	p.Wait("attached, in the dialog and the row", func() bool {
		return p.Count(`#dialogs dialog[open] img.attachment-preview`) == 1 &&
			p.Count(`li[data-title="Receipt"] a[aria-label="Attachment: receipt.png"]`) == 1
	})
	other.Wait("the other tab", func() bool {
		return other.Count(`li[data-title="Receipt"] a[aria-label="Attachment: receipt.png"]`) == 1
	})
	p.Wait("the image loads", func() bool {
		return p.JS(`() => document.querySelector("img.attachment-preview").naturalWidth`).Int() == 120
	})
	p.Shot("attached")
}
