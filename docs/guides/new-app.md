# Starting a new app

An app is generated from the template and owns its copy (0008, 0037). There's no framework dependency to
upgrade: the platform's code is yours.

## Generate it

Set `TEMPLATE_MODULE` to the published module path of the template you want to use:

```sh
TEMPLATE_MODULE=github.com/your-org/bootstrap-template
go run golang.org/x/tools/cmd/gonew@latest "$TEMPLATE_MODULE" example.com/acme
cd acme
make init
```

gonew copies the template and rewrites Go imports and `go.mod` to your module path. `make init` finishes the
job:

1. renames the module path everywhere gonew doesn't look (templ files, `sqlc.yaml`, `tools/tools.mod`, string
   constants; Markdown is left alone);
2. regenerates code (`make gen`) and formats it;
3. starts a git repository and stages everything (nothing is committed).

Then:

```sh
make dev                                   # http://localhost:8080
git commit -m "Start from bootstrap-template"
make ci                                    # everything CI runs (needs Node for check, Chrome for e2e)
```

Sign in through the dev mailbox at `/_dev/mail`, create a workspace, and open `/example`.

`go run ./cmd/rename new/path` renames the module again later, the same way.

**From an unpublished template** (a fork, or commits not yet pushed), gonew has no proxy to fetch from. Run
this in the template's checkout instead: it serves the working tree from a local module proxy, then runs
gonew and `make init` into the directory you name.

```sh
go run ./cmd/fresh -module example.com/acme -out ../acme -init-only
```

## Make it yours

- **Look.** Keep it in files the template never edits, so upgrades stay clean (0038):
  - **Name and colours:** the `kernel.Brand(ui.Brand{…})` line in `internal/app/app.go`. It names the shell,
    page titles, the manifest, emails and passkey prompts (`APP_NAME` still overrides the name).
  - **Styles:** `web/theme/tokens.css` overrides the template's tokens by name (`--hue`, `--font-sans`…), and
    `web/theme/app.css` holds your components. Fonts and images go beside them, referenced with `url()`.
  - **Client code:** `web/app/app.ts` imports your own Custom Elements and behaviours, after the
    platform's. It's bundled into `app.js` and counts in the same JavaScript budget. A component only some
    pages use can load when its element first appears instead: `lazy("my-thing", () =>
    import("./my-thing.ts"))` (`web/lib/lazy.ts`). It then counts in the "every lazy part" budget, not the
    first route's.
  - **Shell:** add `kernel.Shell(yourshell.Layout)` to replace the header and footer on every page, the
    template's own included. Render through `ui.Page`, and keep `ui.HeaderItems`, `ui.CommandPalette` and
    `<connection-status>`; `ui.DefaultShell` in `internal/ui/shell.templ` is the reference. To place the
    tenant switcher or the account menu yourself, take them with `ui.HeaderItem(ctx, "tenant")` and
    `"account"`, and skip them in `ui.HeaderItems(ctx, "tenant", "account")`.
  - **Wording:** `internal/app/overrides/<locale>.json` replaces platform messages by full key
    (`"tenancy.workspaces": "Teams"`). A key that no longer exists fails at boot.
  - **Icons:** `web/static/root/icon.svg`, plus `icon-192.png`, `icon-512.png`, `icon-maskable.png` and
    `apple-touch-icon.png` if you have them (the manifest lists what's there).
  - The home page is `internal/app/home`.
- **Docs.** `README.md` and `docs/` describe the template; rewrite the README for your app. `docs/decisions/`
  holds the template's decisions; add yours after them. `docs/backlog.md` lists the platform's known gaps.
- **Features.** `make new name=projects` scaffolds a module. See [adding a feature](adding-a-feature.md).
- **Batteries.** Each is one line in `internal/app/app.go`. See [batteries](batteries.md) for what removing
  one changes.
- **Licence.** The template is MIT. Keep its notice for the code you keep; license your app as you like.

## The example module

`internal/app/example` is a small notes list that uses every mechanism. It's the reference to copy from, and
it's the fixture the platform's own tests run against: the batteries' tests, `internal/app` and the browser
tests in `e2e/`.

**To take it out of your app,** delete its line in `internal/app/app.go` and the "Live example" link in
`internal/app/home/views.templ`, then `make gen` (the generated client follows the module list) and commit.
It's no longer served or built into the binary, and `make ci` still passes:
the tests add it back for themselves (`example.With`). The exception is the four offline browser tests: the
client's offline rules are generated from your module list, so without the example they skip, saying why.
`make fresh FRESH_FLAGS=-drop-example` proves the rest, in CI.

**To delete it entirely,** also delete the tests that use it as their fixture (`grep -rl app/example
--include=*_test.go .`, and `e2e/`), its entry in `sqlc.yaml`, then `make gen`. You lose those tests' coverage
of the platform, so replace them with tests against your own modules.

## Taking changes from the template

Your app doesn't share history with the template, and every import path differs, so changes are copied, not
merged. The platform (`internal/platform`, `internal/modules`, `web/lib`) is where they land, and it changes
slowly. To see what changed between two template versions in your own module path:

```sh
git clone "https://$TEMPLATE_MODULE" template && cd template
git worktree add ../old <old-version> && git worktree add ../new <new-version>
for d in ../old ../new; do (cd $d && go run ./cmd/rename example.com/acme); done
cd .. && git diff --no-index old new > template.patch        # paths start a/old/…, b/new/…
```

Read `template.patch`; `git apply -p2 --exclude=.git template.patch` in your app applies the parts that still
fit (`--reject` keeps the rest as `.rej` files). `cmd/rename` exists from M8 on.

Apply what you want by hand, then `make ci`.

Going the other way, anything your app needs that isn't about your domain (a mechanism, a component, a fix)
belongs upstream in the template, so the next app gets it.
