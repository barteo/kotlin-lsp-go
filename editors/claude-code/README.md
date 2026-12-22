# kcls for Claude Code

This plugin gives Claude Code's LSP tool Kotlin code intelligence from
`kcls`, the Kotlin language server built on kc. Claude Code starts it
for `.kt` and `.kts` files and reads the errors it reports after each
edit.

## Install

Put `kcls` on `PATH`; the plugin runs it by name. A
[release](https://github.com/barteo/kotlin-lsp-go/releases)'s
archive for your platform has it, next to `kc`; or build it:

```sh
go install github.com/barteo/kotlin-lsp-go/cmd/kcls@latest
```

Then, in Claude Code, add this repository's marketplace and install the
plugin:

```
/plugin marketplace add barteo/kotlin-lsp-go
/plugin install kcls@kotlin-lsp-go
```

From a clone, `/plugin marketplace add ./` in its root does the same, and
`claude --plugin-dir ./editors/claude-code` loads the plugin for one
session.

## What it answers

kcls (see [docs/lsp.md](../../docs/lsp.md)) reports
type errors and warnings, and answers every request of the LSP tool:
hover, go to definition (into library sources too), find references,
document and workspace symbols, go to implementation, and incoming and
outgoing calls. kcls reads files Claude Code never opened from disk, and
reads them again when they change, so the answers follow the edits an
agent makes. It imports a Gradle build in the background the first time
and caches the model.

When it starts, kcls works out in the background who refers to what in
every module, in memory; it writes no index to disk. From then on it
usually answers sooner than `rg` searches the project
([numbers](../../bench/results/agent.md)). Until then, the first search for a
symbol takes a fraction of a second, and the first for references a few
seconds.

- To start from a name, ask for workspace symbols: the answer has the
  position the other requests take. Java types are in it too.
- A position on a declaration's line but beside its name counts as one on
  the name (`snapToDeclaration` in `.lsp.json`).
- References are those in Kotlin files. Comments, strings, resources and
  the code of Java files still take a text search.

## Without the LSP tool

Claude Code's cloud sessions don't offer the LSP tool. There, `kcls`
[answers from the command line](../../docs/lsp.md#ask-from-the-command-line).
Install it in the environment's setup script, and tell Claude about it in
the project's `CLAUDE.md`:

```markdown
- Kotlin: `kcls refs Cart.total` finds references, `kcls def
  File.kt:12:name` a declaration, `kcls callers`, `impl`, `hover` and
  `symbols` more (`kcls -h`). Prefer them to a text search, but for Java
  code, comments and strings.
- After an edit, run `kcls check` on the changed files, and on everything
  before the build.
```

In a large project, also set `KCLS_DAEMON=1` in the environment's
variables. The first command then starts
[a server that stays in memory](../../docs/lsp.md#the-daemon), and the next
ones take a fraction of a second instead of seconds. It takes memory, up to
3.5 GB for 400,000 lines, and lasts as long as the session's container, or
until 30 minutes pass without a command.

## If it doesn't start

If Claude Code can't start the server, `/plugin` shows
`Executable not found in $PATH: "kcls"`; `claude --debug` logs the
server's start and its stderr.
