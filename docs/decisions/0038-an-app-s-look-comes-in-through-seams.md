# 0038. An app's look comes in through seams, not edits

Accepted (after M8, for the first generated app)

## Context

Apps own their copy of the template (0008), so an app *can* restyle by editing `web/styles`, `internal/ui`
and the manifest. But every edited template file is a conflict on the next template upgrade (0037), and the
template's name, colours and stack footer were hard-coded in the shell, the manifest and two batteries. The
first app (Tandem) needed a look of its own on every page, the template's sign-in and settings included.

## Decision

An app's look lives in files the template never edits, and comes in through five seams:

- **Styles:** `web/styles/app.css` declares a `theme` layer after `tokens` and an `app` layer after
  `components`, importing `web/theme/tokens.css` and `web/theme/app.css`. The template ships both as
  comments. Token overrides keep the template's names, so its components restyle for free. Fonts and images
  CSS refers to are copied to `media/` with content-hashed names, served immutable.
- **Client code:** `web/lib/app.ts` imports `web/app/app.ts` last, which the template ships empty. An
  app's own Custom Elements and behaviours start there, in the same bundle and budget.
- **Brand:** `kernel.Brand(ui.Brand{Name, ShortName, Mark, Colors})` in `app.go` names the shell, page
  titles ("Settings · Acme"), `theme-color`, the manifest (now generated, at `/app.webmanifest`), and the
  `APP_NAME` default for emails and passkey prompts. It applies before any module registers. A
  manifest has one theme and one background colour, read at install, and Android paints an installed app's
  navigation bar and splash screen with them in both schemes. So pages ask for the browser's scheme
  (`Accept-CH: Sec-CH-Prefers-Color-Scheme`, which Chrome then sends with the manifest fetch) and the
  manifest is served in it: `Colors.Dark` for "dark", `Colors.Light` otherwise. An app installed in dark
  mode keeps dark bars if the phone later switches, until Chrome next updates it from the manifest.
- **Shell:** `kernel.Shell(layout)` replaces the page frame. `ui.Shell` renders through it, so every page,
  the template's included, gets the app's frame. The default keeps the old header, without the stack footer.
- **Messages:** `kernel.Messages(fsys, dir)` overrides platform messages by full key
  (`internal/app/overrides/<locale>.json`). Each key must exist with the same placeholders and plural forms,
  so an upstream rename fails at boot.

## Consequences

- Restyling an app edits only `web/theme/`, `internal/app/` and the app's own shell package.
- An app shell must render through `ui.Page` and keep what the platform relies on: `ui.HeaderItems` (account
  and tenant menus), `ui.CommandPalette` and `<connection-status>`. `ui.DefaultShell` is the reference.
  Header items can be named (`ui.Named`), so a shell can place the batteries' "tenant" and "account" items
  itself.
- Overrides are per locale: a locale's own translation still wins over an override in another.
- Still open, as backlog items: PNG icons from one SVG, fonts in `make budget`, a branded email layout.
