# kcls against text search

`go run ./bench/agent -root woocommerce-android`, 2026-12-22, at
woocommerce-android 1524665 (4,932 Kotlin files in its modules), 32 names, linux/amd64,
4 CPUs. Times are p50 / p95 over the names. *Before* is kcls 8942452.

`rg -nw` for the word took 21 / 25 ms in the run before and 26 / 30 ms
in the run after; `grep -rnw` 46 / 55 and 57 / 71 ms.

| kcls | before | after |
|---|---|---|
| **after the warm-up**, each name's first question (`-settle 75s`) | | |
| symbol | not measured | 14 / 22 ms |
| references | not measured | 15 / 34 ms |
| definition | not measured | 8 / 10 ms |
| implementation | not measured | 8 / 15 ms |
| **a second pass**, in a session that never paused | | |
| symbol | 105 / 123 ms | 12 / 41 ms |
| references | 103 ms / 10.91 s | 15 / 34 ms |
| definition | 12 / 23 ms | 7 / 20 ms |
| implementation | 12 / 207 ms | 7 / 20 ms |
| **the first pass**, from the server's start, without a pause | | |
| symbol | 112 / 217 ms | 13 / 63 ms |
| references | 176 ms / 10.67 s | 891 ms / 4.90 s |
| definition | 14 / 50 ms | 11 / 24 ms |
| implementation | 12 / 227 ms | 8 / 886 ms |
| **a new server's first answer**, from its process's start | | |
| symbol | 3.12 s | 154 ms |
| references | 14.57 s | 4.46 s |
| **references right after an edit** of the file (3 names) | | |
| a new function in it | 11.70 / 22.04 s | 0.85 / 1.31 s |
| the class declaration itself | out of memory | 4.32 / 7.36 s |
| **memory** | | |
| peak while answering | 5437 MB | 4153 MB |
| peak with the edits | 11.9 GB, then killed | 5161 MB |
| **median answer** | | |
| symbol | 40,739 bytes | 735 bytes |
| references | 22,273 bytes | 33,299 bytes |

The answers to references are longer because more were found (below).

- **Once warm, kcls answers sooner than `rg` finishes**, for every
  question at the median. References with about a thousand results or more
  take about as long or a little longer (34 ms).
- **The warm-up takes 38 s** when no request interrupts it, and longer
  beside requests. It is in memory, so each new server does it again.
- **Before that, `rg` is faster for references.** In a session that asks
  without a pause, the first pass's references took 37 s in all, against
  58 s before, but their median is worse: 0.9 s against 0.2 s. kcls used
  to analyze the whole module for the first question, 11 s, and had it for
  the next; now most questions analyze the files they need. The slowest,
  `SelectedSite`, asked third and used in 622 files, waited 12.4 s for the
  module's analysis (0.8 s before, when the first two had waited for it).
- **An edit of a declaration** costs a new look at the files that write
  its name, unless the agent pauses for a few seconds first.

The model is a `kcls.json` written by hand: the 35 modules with their
sources and dependencies, but only the standard library and four jars on
the class path. The machine had no Android SDK for a Gradle import. With
the project's own class path, analyses take longer and use more memory;
answers from memory should not take longer.

## What is found

References of the first declaration of each name, and symbols. The text
hits are lines; two references can be on one, and a name can have several
declarations.

| name | text hits | references before | after | symbols before | after |
|---|---|---|---|---|---|
| OrderDetailRepository | 83 | 83 | 83 | 35 | 2 |
| OrderDetailViewModel | 9 | 7 | 9 | 7 | 2 |
| SelectedSite | 1265 | 1235 | 1259 | 200 | 5 |
| WCOrderStore | 398 | 122 | 405 | 200 | 2 |
| MultiLiveEvent | 1799 | 288 | 1793 | 9 | 1 |
| ResourceProvider | 599 | 597 | 601 | 200 | 1 |
| BaseUnitTest | 897 | 19 | 19 | 94 | 2 |
| ScopedViewModel | 437 | 437 | 437 | 2 | 1 |
| OrderDetailFragment | 6 | 1 | 4 | 1 | 1 |
| ProductDetailViewModel | 164 | 32 | 163 | 8 | 4 |
| CustomAmountCard | 6 | 6 | 6 | 30 | 4 |
| fetchOrderById | 82 | 32 | 32 | 12 | 2 |
| triggerEvent | 1320 | 17 | 17 | 133 | 4 |
| AnalyticsTracker | 2188 | 321 | 2330 | 200 | 3 |
| CurrencyFormatter | 287 | 287 | 287 | 148 | 1 |
| SiteModel | 3210 | — | — | 200 | 3 |
| AccountAction | 62 | — | — | 113 | 1 |
| WooError | 621 | 601 | 618 | 200 | 3 |
| WooResult | 1483 | 1499 | 1500 | 200 | 1 |
| getOrderById | 281 | 86 | 86 | 55 | 8 |
| NetworkStatus | 140 | 140 | 140 | 121 | 2 |
| formatCurrency | 247 | 10 | 10 | 45 | 31 |
| WCProductModel | 295 | 222 | 260 | 41 | 2 |
| ProductType | 327 | 282 | 321 | 200 | 10 |
| CouponRepository | 18 | 18 | 18 | 13 | 2 |
| CardReaderManager | 118 | 3 in `androidTest`, 3 in names of tests, 1 in a comment, 2 in strings |
| AppPrefsWrapper | 336 | 332 | 336 | 108 | 1 |
| WooPosHomeViewModel | 22 | 22 | 22 | 4 | 2 |
| PaymentsFlowTracker | 89 | 89 | 89 | 32 | 3 |
| OrderStatusTag | 3 | 3 | 3 | 33 | 3 |
| DateUtils | 345 | 136 | 141 | 200 | 6 |
| fetchProducts | 158 | 2 | 2 | 200 | 27 |

Before, a class's references missed those where it is only a qualifier
(`MultiLiveEvent.Event`, `AnalyticsTracker.track(…)`), so a rename missed
them too. For six classes, every hit that isn't a reference was looked
at, with the references of all declarations of the name together:

| name | text hits | not references |
|---|---|---|
| MultiLiveEvent | 1799 | 6 in comments |
| AnalyticsTracker | 2188 | 4 in comments, 1 in a string |
| WCOrderStore | 398 | **6 in Java files**, 1 in a string |
| SelectedSite | 1265 | 6 in `androidTest`, which the model lacks |
| CardReaderManager | 118 | 3 in `androidTest`, 3 in names of tests, 1 in a comment, 2 in strings |
| BaseUnitTest | 897 | 1 in a comment |

References in Java files are missing because kc doesn't check Java code.

## Editors

`go run ./bench/lsp -check`, two runs of each build: start to first
diagnostics 3.07 and 3.03 s (before: 3.37 and 3.48 s; the budget is 3.00
s, for a faster machine), p95 of a body edit to its diagnostics 344 and
322 ms (332 and 326), of completion 258 and 287 ms (270 and 300).
Resident memory is 690 MB, 553 MB before: the references kept, and the
parsed sources, now for a client that doesn't watch files too.

## Claude Code

`go run ./bench/claude -root woocommerce-android` asks Claude Code eight
questions, three times each, with and without the plugin, and prints each
arm's score, time, turns, tokens, cost and use of the LSP tool. It hasn't
been run yet: it needs a machine of your own, as Claude Code's cloud
sessions don't offer the LSP tool.
