# kcls against text search

`go run ./bench/agent`, 2026-12-22, on the generated module (1001 Kotlin
files), 32 names, linux/amd64, 4 CPUs. Times are p50 / p95 over the names.
*Before* is kcls 8942452.

`rg -nw` for the word took 8 to 10 ms at the median and 16 to 20 ms at
p95; `grep -rnw` 11 to 12 and 18 to 21 ms.

| kcls | before | after |
|---|---|---|
| **20 s after the start**, each name's first question (`-settle 20s`) | | |
| symbol | 36 / 276 ms | 3 / 6 ms |
| references | 20 / 687 ms | 2 / 60 ms |
| definition | 3 / 4 ms | 1 / 2 ms |
| implementation | 3 / 4 ms | 1 / 2 ms |
| **from the start, without a pause**, first pass | | |
| symbol | 36 / 282 ms | 3 / 23 ms |
| references | 19 / 718 ms | 2 ms / 3.54 s |
| definition | 3 / 4 ms | 1 / 2 ms |
| implementation | 3 / 5 ms | 1 / 3 ms |
| **a new server's first answer**, from its process's start | | |
| symbol | 3.24 s | 32 ms |
| references | 17.88 s | 3.36 s |
| **references right after an edit** of the file (3 names) | | |
| a new function in it | 1.22 / 1.28 s | 1.11 / 1.19 s |
| the declaration itself | 1.11 / 1.15 s | 2.18 / 2.33 s |
| **peak memory** | 3519 MB | 3763 MB |

- **Once warm, kcls answers sooner than `rg` finishes** at the median, for
  every question. References of a name that is in every file, like `score`,
  take longer than `rg`: up to 60 ms.
- **The warm-up takes 16 s** when no request interrupts it. It is in
  memory, so each new server does it again. Before that, `rg` is faster for
  references.
- **Right after an edit, `rg` is faster**, unless the agent pauses for a few
  seconds first. An edit of a declaration costs more than before.

## What is found

The generated files declare many of the same names, which a text search
can't tell apart. Some of the 32 names:

| name | text hits | references | symbols before | after |
|---|---|---|---|---|
| score | 6000 | 6 | 200 | 200 |
| label | 7000 | 4 | 200 | 200 |
| entries | 6000 | 5 | 200 | 200 |
| weight | 4000 | 2 | 200 | 200 |
| next | 4000 | 2 | 200 | 200 |
| value | 4000 | 3 | 200 | 200 |
| create | 2000 | 2 | 200 | 200 |
| iterator | 1000 | 1 | 200 | 200 |
| applyTwice193 | 4 | 4 | 1 | 1 |
| helper352 | 4 | 4 | 1 | 1 |
| compute51 | 4 | 4 | 28 | 11 |
| run588 | 2 | 2 | 2 | 1 |
| run13 | 2 | 2 | 56 | 11 |

References are those of the name's first declaration; 200 is the most
symbols an answer has.

References in Java files are missing, because kc doesn't check Java code,
and so are comments and strings.

## Editors

`go run ./bench/lsp -check`, two runs of each build: start to first
diagnostics 3.07 and 3.03 s (before: 3.37 and 3.48 s; the budget is 3.00
s, for a faster machine), p95 of a body edit to its diagnostics 344 and
322 ms (332 and 326), of completion 258 and 287 ms (270 and 300).
Resident memory is 690 MB, 553 MB before: the references kept, and the
parsed sources, now for a client that doesn't watch files too.

## Claude Code

`go run ./bench/claude -root dir -questions file.json` asks Claude Code
questions about a project, three times each, with and without the plugin,
and prints each arm's score, time, turns, tokens, cost and use of the LSP
tool. It hasn't been run yet: it needs a machine of your own, as Claude
Code's cloud sessions don't offer the LSP tool.
