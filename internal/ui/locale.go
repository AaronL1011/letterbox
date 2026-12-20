package ui

import (
	"context"
	"io"

	"github.com/a-h/templ"

	"github.com/aaronl1011/letterbox/internal/platform/i18n"
)

// LocalePath is where the language picker posts.
const LocalePath = "/locale"

// t is a message's text in ctx's locale.
func t(ctx context.Context, m i18n.Msg) string { return i18n.T(ctx, m) }

// clientMessages embeds the browser's messages (web/messages) in the page's
// locale, for web/lib/i18n.ts. A JSON data block isn't a script, so the CSP
// doesn't stop it.
func clientMessages() templ.Component {
	return templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
		b := i18n.From(ctx).Client()
		if len(b) <= 2 {
			return nil
		}
		if _, err := io.WriteString(w, `<script type="application/json" id="messages">`); err != nil {
			return err
		}
		if _, err := w.Write(b); err != nil {
			return err
		}
		_, err := io.WriteString(w, `</script>`)
		return err
	})
}
