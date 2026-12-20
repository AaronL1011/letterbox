# Rich text

A field for formatted text: bold, italics, code, links and line breaks. Use it where people write a
sentence or a paragraph (a note, a comment, a description), not for names or titles.

| Piece | Where | Does |
|-------|-------|------|
| `richtext` | `internal/platform/richtext` | the stored form: `Parse`, `HTML`, `Plain`, `Len` |
| `ui.RichText(name, value, attrs)` | `internal/ui/richtext.templ` | the field, rendered on the server |
| `ui.RichHTML(value)` | the same file | rich text that isn't edited |
| `<rich-text>` | `web/components/rich-text.ts` | the editor, loaded on pages that have one |
| `web/lib/richtext.ts` | | the stored form in the browser: the Go package, line for line |

## The stored form

A strict subset of Markdown, so it reads well as plain text (in an email, in an agent's context, in
the database):

| Written | Shows | Rule |
|---------|-------|------|
| `**bold**` | **bold** | |
| `_italic_` | _italic_ | at word boundaries only, so `snake_case` stays text |
| `` `code` `` | `code` | holds no other mark |
| `[text](https://…)` | a link | `http`, `https`, `mailto` and `tel` only |
| a newline | a line break | Shift+Enter in the editor |
| `\` before `\ * _ ` [ ]` | the character itself | |

Bold, italics and links nest. A bare `https://…` address is linked when shown, not when stored.

`richtext.Parse` returns the canonical form of any input, and never refuses one: what it can't read
as a mark stays text. Store what it returns, and two writers of the same text store the same bytes:

```go
func (a SetBody) Validate(c *catalog.Check) {
	if richtext.Len(a.Body) > 4000 { // the text people see, not its marks
		c.Add("body", "is too long")
	}
	c.MaxLen("body", a.Body, 16000) // and a bound on what's stored
}

// In the handler: store the canonical form, and skip an edit to the same text.
body := richtext.Parse(a.Body)
if body == note.Body {
	return nil
}
```

- `richtext.HTML(s)` is safe to put in a page: everything is escaped, links get
  `rel="noopener nofollow"` and `target="_blank"`, and other schemes (`javascript:`) stay text.
- `richtext.Plain(s)` is the text without marks, for search, notifications and previews.
- `richtext.Len(s)` counts the characters of `Plain(s)`, which is what a limit should count.

## The field

```templ
@ui.ActionForm("notes.set_body.v1", templ.Attributes{"hx-trigger": "change"})
	<input type="hidden" name="note_id" value={ n.ID.String() }/>
	@ui.RichText("body", n.Body, templ.Attributes{
		"class": "input", "aria-label": i18n.T(ctx, msg.Body()), "data-placeholder": i18n.T(ctx, msg.BodyHint()),
		"data-bind": "value:body",
	})
	<noscript><button class="btn">Save</button></noscript>
}
```

It behaves like a `<textarea>`. It posts its value under its name (it's form-associated), has
`value` and `defaultValue`, follows a form's reset, and raises `input` as you type and `change`
when you leave it having changed it. So an `ActionForm` that saves on `change` saves it, offline
too: the overlay (`data-bind="value:…"`) and the outbox treat it as an input.

The server renders it formatted, so it reads right before its script loads; the script loads only
on a page that has one (`lazy()` in `web/lib/app.ts`). Without JavaScript it's a textarea of the
stored form; give its form a Save button then.

The bare element has no frame; add `class="input"` for one. The format bar is styled by `.rich-bar`.

### Typing

- ⌘B bold, ⌘I italics, ⌘E code, ⌘K a link (on the selection, or the link the caret is in; an empty
  address removes it). With nothing selected, a mark applies to what's typed next.
- A format bar shows above the focused field (at the top of the screen on a phone, clear of the
  keyboard). A page adds buttons with `<template data-rich-bar>`; a button with
  `data-rich-command="x"` raises `rich:command` with `{command: "x"}` on the field.
- ⌘Z and ⇧⌘Z undo and redo within the field.
- Paste keeps bold, italics, code and links and drops the rest. Pasting an address onto a
  selection links it.
- A link opens in a new tab when the field isn't being edited (or with ⌘ when it is).
- Marks the browser adds itself (an underline, a `<div>`) are put back into the allowed ones after
  each input, keeping the caret. An input method's composition is left alone until it ends.

### Events

Each is cancelable. Cancel it to take over; otherwise the field does the default.

| Event | When | `detail` | Default |
|-------|------|----------|---------|
| `rich:split` | Enter | `{before, after}`: the stored text either side of the selection | a line break |
| `rich:merge` | Backspace at the start | | nothing |
| `rich:leave` | an arrow key at the first or last line | `{direction: "up" \| "down"}` | the caret moves |
| `rich:paste` | a paste of several paragraphs | `{texts}` | joined with line breaks |
| `rich:remote` | the server's text arrived while you type | `{value}` | (see below) |

A page of blocks (one field per paragraph) cancels `split` to make a new block and `merge` to join
two, using `focusAt(offset)` and `textLength` to place the caret. A comment box uses none of them.

### Never overwritten while you type

A live partial that morphs the page, or the offline overlay, may bring a new `value` while someone
is typing in the field. It waits: the field raises `rich:remote`, and takes the new text when it's
left, unless it was changed since, when the typing wins (and is saved, as a change). Not focused, it
takes it at once.

This works through a convention any component can use: an element with a
`morphWith(next: Element)` method is handed the morph's new version, and htmx leaves it and its
children alone (`web/lib/stream.ts`).

## Tests

The Go package and its browser copy run the same cases: `internal/platform/richtext/testdata/cases.json`
(written by hand, each with why) and `random.json` (generated: `go test -update ./internal/platform/richtext`).
`e2e/richtext_test.go` checks the browser gives what Go does for every one. Change one, change the
other, and add a case. `go test -fuzz FuzzParse ./internal/platform/richtext` looks for an input whose
canonical form isn't stable, that loses text, or that `HTML` doesn't escape.

The component is 6.9 KB gzip, its own lazy file; `make budget` holds the largest lazy part to 7 KB.
