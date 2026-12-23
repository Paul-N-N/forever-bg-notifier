# Agent instructions — forever-bg-notifier

WoW Forever addon + PC companion that pings Discord when a battleground
queue pops. The addon paints an encoded strip into a screenshot (addons
have no network); the Go or Python companion decodes it and posts the
webhook @mention.

## Commands
- Go tests: `cd go-companion && go test ./...`
- Python self-test: `python3 python-companion/companion.py --self-test`
- Pico host tests: `python3 pico/tests/test_pico.py`
- Build Windows exe: `cd go-companion && GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -ldflags="-s -w" -o forever-bg-notifier-companion.exe .`
- Addon deploy (local install): copy `ForeverBGNotifier/` into
  `<WoW>/_forever_/Interface/AddOns/` — live-install step, ask first

## Testing
All suites must pass before declaring done: Go unit tests (fixtures incl.
scaled grid and the 11.25px-pitch seam regression; mock Discord and mock
Pico via httptest — never hit real Discord) and the Python `--self-test`,
plus the Pico host tests (mocked `machine`/display). In-game and
on-bench (Pico flash, OLED, WiFi) behaviour is manual-only (document in
commit/PR what was tested, windowed and fullscreen).

## Project structure
- `ForeverBGNotifier/` — addon (Core.lua: detection + strip encoding,
  Options.lua: settings panel, Media/)
- `go-companion/` — Go companion (main.go: watcher/Discord, codec.go:
  strip codec), `testdata/` fixtures, `QUICKSTART.txt`
- `python-companion/` — Python companion, full parity with the Go one
- `pico/` — Pico 2 W MicroPython firmware (main.py HTTP server, lib/
  display+state+http logic, wiring.md, secrets.example.json)
- `assets/` — screenshots used in README
- `SPEC.md` — behaviour + wire protocol source of truth; `README.md` —
  user setup

## Code style
Lua in WoW-addon idiom (no external libs); Go stdlib-only; Python stdlib
with Pillow optional; Pico MicroPython stdlib only (`socket`/`json` —
no TLS anywhere in the Pico link, LAN plain HTTP by design). **Wire-protocol parity is sacred:** any change to
the strip format, payload fields, or geometry updates
`Core.lua` + `go-companion/codec.go` + `python-companion/companion.py`
+ `SPEC.md` in the same change, and bumps the protocol version if the
format itself changes. Keep Discord secrets out of the addon — webhook
and user ID live only in the companion's `config.json`. Timestamps on
all `[warn]`/`[error]` lines: `[HH:MM:SS]`.

## Git workflow & boundaries (harness)

- **Commits:** [Conventional Commits](https://www.conventionalcommits.org/)
  `type(scope): imperative summary` — types: `feat fix docs style refactor
  perf test build ci chore revert`. Enable the gate once per clone:
  `git config core.hooksPath .githooks`. CI (`commit-check` workflow)
  re-validates every PR/push range; merge commits are exempt.
- Direct pushes to `main` are fine for small changes.
- **Specs before code:** behavioural changes update the spec first
  (see `SPEC.md`); implementation follows in small, reviewable commits.
- Releases: pushing a `v*` tag triggers the Windows-only release
  workflow (`.github/workflows/release.yml`); there is no Linux binary.

### ✅ Always
- Run both test suites (and the Windows build) before declaring done;
  keep diffs scoped to one concern
- Update docs/spec in the same change when behaviour changes

### ⚠️ Ask first
- New dependencies, CI changes, schema or infrastructure changes,
  force-pushes or history rewrites, tagging/releasing/publishing,
  reinstalling to a live WoW/Companion install

### 🚫 Never
- Commit secrets, tokens, real `config.json` values, `status.json`,
  SavedVariables (`WTF`), or the Pico's `secrets.json`; commit webhook
  URLs or the Pico token (local config only)
- Store the Discord webhook/user ID in the addon or its SavedVariables
- Edit generated/vendor directories by hand (`dist/` packaging output)
- Delete or skip a failing test to make CI pass
- Overwrite a user's live `config.json` when reinstalling the companion
