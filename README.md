# memci

Reports what a pull request did to your **benchmark allocations** and your
**binary size**, and nothing else. Rows that did not move are dropped, so an
empty report means nothing got worse. Below is an example memci comment on a PR (between the horizontal lines):

---

## [memci](https://github.com/soypat/memci) size/alloc report `add-json-encoding` vs. `main`

Binary size: `httpsrv` +258.44 KiB, `httpsrv-mem` +184.92 KiB. Allocations +1 allocs/op, +72 B/op across 1 benchmark.

**Totals**

| target | flags | base | head | Δ |  |
| --- | --- | ---: | ---: | ---: | ---: |
| `httpsrv` |  | 8.01 MiB | 8.26 MiB | +258.44 KiB | +3.2% |
| `httpsrv-mem` | `-mem` | 37.79 MiB | 37.97 MiB | +184.92 KiB | +0.5% |

_`-mem`: counts only the loadable image and `.bss`, usually used for firmware images._

<details>
<summary>Breakdown by package</summary>

**`httpsrv` — +258.44 KiB**

`go build -o httpsrv.elf .`

| package | base | head | Δ |  |
| --- | ---: | ---: | ---: | ---: |
| `[unattributed]` | 4.96 MiB | 5.11 MiB | +147.36 KiB | +2.9% |
| `encoding/json` | — | 57.71 KiB | +57.71 KiB | new |

_21 smaller change(s) not shown._

**`httpsrv-mem` — +184.92 KiB**

`go build -o mem.elf .`

| package | base | head | Δ |  |
| --- | ---: | ---: | ---: | ---: |
| `[unattributed]` | 2.49 MiB | 2.56 MiB | +73.67 KiB | +2.9% |
| `encoding/json` | — | 57.86 KiB | +57.86 KiB | new |

_21 smaller change(s) not shown._

</details>

**allocs/op**

| Package | Benchmark | base | head | Δ |  |
| --- | --- | ---: | ---: | ---: | ---: |
| `.` | `BenchmarkGreet` | 1 | 2 | +1 | +100.0% |

**B/op**

_Changes below 8 bytes or 1% are omitted as measurement noise._

| Package | Benchmark | base | head | Δ |  |
| --- | --- | ---: | ---: | ---: | ---: |
| `.` | `BenchmarkGreet` | 16 | 88 | +72 | +450.0% |

---

When nothing moved, that is the whole comment:

```
## [memci](https://github.com/soypat/memci) size/alloc report `add-json-encoding` vs. `main`

No change across 1 binary and 12 benchmarks.
```

The title, one sentence, then the numbers. What moved and by how much stays in
front of the fold; which package it came from is one click down, so a repo with
a dozen binaries still opens with an answer rather than with a wall of tables.

With several targets the totals sit next to each other, above the same fold.
So does the use of each memory region of a target with a [linker
script](#memory-regions), when it changed.

Every name in the report — of targets, symbols, packages, files, benchmarks,
branches, and the build commands — is shown as inline code, with each
punctuation character written as a character reference. The change being
measured chose those names, and the report is posted as the repository's bot,
so none of them can make it link, mention or format anything.

It deliberately does not report `ns/op`. Timings measure the runner; `B/op`,
`allocs/op` and binary bytes measure the code.

## How it measures

Both revisions are built and benchmarked **in the same job, on the same runner,
with the same toolchain**, by adding a `git worktree` for the base branch. There
is no stored baseline to expire, to be missing on a first run, or to have been
produced by a different Go version. On a pull request the base is the first
parent of GitHub's merge commit, so a re-run compares the same pair even after
the base branch has moved.

Each binary is read once, with [tinyboot](https://github.com/soypat/tinyboot)'s
ELF and WebAssembly readers, and every byte of it is attributed to a segment,
section, symbol, package, source file or line, as tinyboot's `bindiff` command
does; memci's tests hold the two to the same numbers.

## Targets

A target is a **build command** and the ELF it produces. The same command runs
in both checkouts, and the report quotes it verbatim under each table, so what
was measured is never in doubt:

```json
[
  {"name": "cli",
   "build": "go build -o cli.elf ./cmd/cli",
   "elf": "cli.elf"},
  {"name": "firmware",
   "build": "tinygo build -o fw.elf -target=pico -opt=z ./cmd/fw",
   "elf": "fw.elf",
   "mem": true}
]
```

Taking the command rather than a package pattern is what lets one repo measure
the same package twice — two toolchains, two tag sets, two optimization levels.
A change that is free in a host binary can be expensive on a microcontroller,
one interface method that drags a reflect path into the firmware, and no single
build stands in for both.

`-targets ./cmd/...` is shorthand for one host build per main package.

Every build runs with `GOFLAGS=-trimpath -buildvcs=false`, ahead of any
`GOFLAGS` already set, so the checkout path and stamped commit never show up as
a size change.

`mem` picks what a target counts. By default it is the **bytes of the file**,
which is what ships; a binary's `.bss` is a virtual reservation nobody pays for,
and the Go runtime alone reserves tens of megabytes of untouched `.noptrbss`
that would swamp the total and dilute every percentage in the table. With `mem`
it is the **loadable image plus `.bss`**, because on a device
that is the memory that has to exist. It is also the reproducible measure for a
toolchain without `-trimpath`, such as TinyGo: the checkout path reaches the
DWARF, so two builds of identical source differ by the length of the directory
they were built in, and none of those bytes are loadable. When targets disagree
about this, the totals table says which is which.

Benchmarks are a Go-only measurement, unaffected by the target list.

`B/op` is an average over iterations, so the default `-benchtime=1000x` pins
both sides to the same iteration count; with a duration the two runs average
over different counts and the column wobbles on its own. What wobble remains is
absorbed by `-tol-bytes` and `-tol-pct`. Allocation counts and binary sizes are
exact and have no tolerance applied.

## Use it

The measuring job runs PR code, so it gets no write permissions and no
secrets. It keeps what it measured as `memci.json`, in the `memci-report`
artifact. A second, privileged workflow reads that file, uploads
[MemBrowse](#membrowse) reports if given a key, and renders and posts the
comment. This is the standard split for `pull_request_target`-free commenting
and is why there are two files.

`.github/workflows/memci.yml`:

```yaml
name: memci
on:
  pull_request:
    branches: [main]
  # Optional: a push is compared with the tip it replaced, and is what records
  # main's history at MemBrowse.
  push:
    branches: [main]
permissions: read-all
jobs:
  memci:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v6
      - uses: actions/setup-go@v6
        with: { go-version: "1.26" }
      - uses: soypat/memci@v1
        with:
          args: -targets ./cmd/...
```

`.github/workflows/memci-publish.yml`:

```yaml
name: memci publish
on:
  workflow_run:
    workflows: [memci]
    types: [completed]
permissions: read-all
jobs:
  publish:
    runs-on: ubuntu-latest
    permissions:
      actions: read # Download the memci run's artifact.
      contents: read
      pull-requests: write
    steps:
      - uses: soypat/memci/publish@v1
        with:
          run-id: ${{ github.event.workflow_run.id }}
          # Optional: upload MemBrowse reports.
          membrowse-api-key: ${{ secrets.MEMBROWSE_API_KEY }}
```

It comments on pull requests, those from forks included, and uploads runs of
the repository's own branches. `upload-forks: true` uploads those of pull
requests from forks [too](#uploading). Drop the second file if the job summary is
enough; the first one writes the report there either way. memci/publish was
called memci/comment before it uploaded.

Keep both on the same release of memci. memci/publish reads the `memci.json`
of its own release only, and says so when a run's is of another.

### Action inputs

| input | default | |
|---|---|---|
| `args` | | Flags for memci, below. |
| `bindiff` | | Deprecated and ignored: memci sizes binaries itself. |
| `targets` | | The build list: a JSON array, or the path of a `.json` file in the repo holding one. Without one, every main package gets a host build. |

Those are the whole surface: `targets` says what to build, `args` says how memci
runs. A build command naming a toolchain — TinyGo, a cross-compiler, anything —
is the workflow's job to install, in a step before this one.

`targets` is an input of its own rather than part of `args` because `args` is
word-split by the shell, which a JSON document does not survive. An action input
is always a string, so an inline list needs a `|` block scalar.

A firmware repo's `.github/workflows/memci.yml`, sizing a host command and the
one that ships to the board:

```yaml
name: memci
on:
  pull_request:
    branches: [main]
permissions: read-all
jobs:
  memci:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v6
      - uses: actions/setup-go@v6
        with: { go-version: "1.26" }
      # Needed only because a build command below names tinygo. Keep the two
      # versions in step: TinyGo 0.45 builds with Go 1.26 and 1.27 and
      # refuses to run outside that window, in either direction.
      - uses: acifani/setup-tinygo@v3
        with:
          tinygo-version: "0.45.0"
      - uses: soypat/memci@v1
        with:
          args: -kind package -bench ./...
          targets: |
            [
              {"name": "cli",
               "build": "go build -o cli.elf ./cmd/cli",
               "elf": "cli.elf"},
              {"name": "firmware",
               "build": "tinygo build -o fw.elf -target=pico ./cmd/fw",
               "elf": "fw.elf",
               "mem": true}
            ]
```

| field | |
|---|---|
| `build` | Shell command, run from the root of each checkout. |
| `elf` | Where `build` leaves the binary, relative to the checkout unless absolute. |
| `name` | Label in the report. Defaults to the ELF's base name. |
| `mem` | Measure the loadable image plus `.bss` instead of the file. |
| `membrowse` | Make a [MemBrowse](#membrowse) report of the head build. |
| `ld`, `defsym` | Linker script and `--defsym` values; see [memory regions](#memory-regions). |
| `omit_regions` | Regions of `ld` left out of the report, with the sections placed in them, such as `["BOOT2_TEXT"]`. |
| `toolchain_command` | Shell command printing the toolchain's name for the MemBrowse report, one line, such as `echo zig-$(zig version)`. Run like `build`. Without it the name is read from the binary. |
| `upload_artifacts` | Files to keep; see [artifacts](#artifacts). |

Once that list grows past a couple of entries it reads better in a file, which
also lets a PR change what is measured in the same commit that needs it:

```yaml
        with:
          targets: .github/memci.json
```

The path resolves against the checkout under test. Watch for a blanket
`*.json` in `.gitignore`; the file has to be committed to exist in CI.

A file is also read from the base checkout, and a target the base's copy does
not list is built on the head alone: the report names it as new rather than
comparing it, and its build failing on a base that never had it is no error.
This is what lets the PR that adds a target, or the whole file, pass. An inline
list has no base copy, so every target in it is built on both sides.

The publish workflow above is unchanged: the run is one artifact either way.

### Artifacts

A target can keep files of its run in a second artifact, `memci-artifacts`,
with a directory per target:

```json
{"name": "firmware",
 "build": "tinygo build -o fw.elf -target=pico ./cmd/fw",
 "elf": "fw.elf",
 "upload_artifacts": ["elf"]}
```

| entry | files |
|---|---|
| `elf` | `base-fw.elf` and `head-fw.elf`, the binaries measured |

A target new in the PR's build list has no base build, so only its head binary
is kept.

They are built from PR code, like the report: data to inspect, not to run.

## Run it locally

```sh
git worktree add /tmp/base origin/main
go run github.com/soypat/memci@latest -base /tmp/base -targets ./cmd/...
```

| flag | default | |
|---|---|---|
| `-base` | | Checkout to compare against. Without it the head is measured alone, for a commit's MemBrowse reports: only targets with `"membrowse": true` are built, each benchmark runs once, and nothing is compared. |
| `-head` | `.` | Checkout under test. |
| `-targets` | | Package patterns to build with the host toolchain. Shorthand for one `go build` per main package. |
| `-targets-json` | | The build list: a JSON array, or the path of a `.json` file holding one. Combines with `-targets`. |
| `-bench` | `./...` | Package pattern to benchmark. Empty skips benchmarks. |
| `-kind` | `package` | Size granularity: `segment`, `section`, `symbol`, `package`, `file`, `line`. |
| `-count` | `5` | Benchmark runs; each metric is the median. |
| `-benchtime` | `1000x` | Fixed iteration counts keep `B/op` comparable. |
| `-tol-bytes` | `8` | Ignore `B/op` changes below this many bytes. |
| `-tol-pct` | `1` | Ignore `B/op` changes below this percentage. |
| `-top` | `25` | Rows per table, largest changes first. |
| `-fail-on-growth` | `-1` | Exit non-zero past this many bytes of growth, per target. |
| `-title` | | Report heading, instead of one naming both revisions. |
| `-marker` | `<!-- memci -->` | HTML comment the report starts with, which memci/publish finds its comment by: letters, digits, spaces and `-_.:/=`. |
| `-o` | | Write the report here instead of stdout. |
| `-data` | | Also write what was measured here, as JSON, for `-publish`. The action sets it. |
| `-artifacts-dir` | | Copy the files each target's `upload_artifacts` names here, a directory per target. The action sets it. |
| `-identical` | `false` | Mark every MemBrowse report identical to its parent's, for a commit no build depends on, such as a docs-only one: no analysis is sent, and MemBrowse reuses the parent's. Without `-base` nothing is built. |
| `-publish` | | Render the report of the run `-data` wrote to this file, and do nothing else. With `MEMBROWSE_API_KEY` set, first [upload](#uploading) the run and link the reports. |
| `-membrowse-url` | `https://api.membrowse.com` | MemBrowse origin for `-publish`. |

`-kind` is worth tuning to the binary. For firmware, `segment` is the flash
footprint and `package` explains it. For host binaries much of the file is
DWARF, which lands in the `[unattributed]` rows.

## MemBrowse

A target with `"membrowse": true` gets a [MemBrowse](https://membrowse.com)
report of its head build. memci keeps it in `memci.json`, and
[memci/publish uploads it](#uploading):

- A report for each such target: the memory regions, the sections
  placed in them, every function, data object and linker-defined symbol (such
  as `__isr_vector`), and the program headers. A symbol's address is its ELF
  value, odd for an ARM Thumb function, as the MemBrowse CLI reports it.
  It names the toolchain: what the target's `toolchain_command` prints, or else
  the one the binary records, TinyGo's version from `.comment`
  (`tinygo-0.45.0`) or Go's from `.go.buildinfo` (`go-1.26.0`).
  Functions carry the source file and line the DWARF line table gives them,
  named the same on every machine: relative to the checkout
  (`internal/jsonx/jsonx.go`), by import path for Go's and TinyGo's sources
  (`encoding/json/encode.go`, `runtime/gc_blocks.go`), by module path without
  the version for dependencies (`github.com/soypat/tinyboot/build/xelf/file.go`),
  and relative to TinyGo's root for its C libraries
  (`lib/compiler-rt-builtins/arm/aeabi_memcpy.S`). The report names the base
  memci compared against as the commit's parent, as the MemBrowse CLI does:
  the first parent of GitHub's merge on a pull request, the tip a push
  replaced. It carries the head build's analysis even when both builds have
  the same footprint: only `-identical` marks it `identical`. It also carries up to 200 commits of first-parent
  history from the commit it is filed under, the pull request's head on a
  pull request, which MemBrowse uses to compare past commits without a report.
  memci fetches that history into a shallow checkout.
- Each benchmark's median `B/op` and `allocs/op` as metrics of the first such
  target, 200 to a request.

### Memory regions

Regions come from the target's linker script, named by two more fields. The
report then has a table of the regions whose use changed, with each one's size,
and a MemBrowse report places the sections in them:

```json
{"name": "pico",
 "build": "tinygo build -o fw.elf -target=pico ./cmd/fw",
 "elf": "fw.elf",
 "membrowse": true,
 "ld": "$TINYGOROOT/targets/rp2040.ld",
 "defsym": ["__flash_size=2048K", "__num_stacks=2"]}
```

`ld` is relative to the checkout unless absolute, and environment variables in
it are expanded. An `INCLUDE` is looked for beside the script, in the directory
above it (where TinyGo's `targets/` live) and in the checkout. `defsym` defines
the symbols the script expects from the linker's command line. A target without
`ld`, such as a host binary, gets no regions table, and its MemBrowse report
infers regions from its loadable segments.

`omit_regions` leaves out regions nobody watches, like the RP2040's fixed
256-byte `BOOT2_TEXT`. Sections are placed first, so what an omitted region
holds drops out of the report rather than landing in another region. Its bytes
are no longer reported, so a change to them goes unseen.

`setup-tinygo` does not set `TINYGOROOT`; a step before memci's can:

```yaml
      - run: echo "TINYGOROOT=$(tinygo env TINYGOROOT)" >> "$GITHUB_ENV"
```

memci's own [workflow](.github/workflows/memci.yml) does this to report
[testdata/tinygo-main](testdata/tinygo-main), memci's core packages built for
the Pico, from [.github/memci.json](.github/memci.json), and
[memci-publish.yml](.github/workflows/memci-publish.yml) uploads it.

### Uploading

Add the project's MemBrowse API key as the repository secret
`MEMBROWSE_API_KEY` and pass it to memci/publish as [above](#use-it). Each run of
the memci workflow is then uploaded once it finishes: a push records its commit,
and a pull request is filed under its head commit, with that commit's message,
author and time, and with the base memci measured against as the parent, which
is how MemBrowse compares one.

The pull request's comment then ends with a link to each target's comparison
at MemBrowse:

> ✨ **MemBrowse:** [`pico`](https://membrowse.com/…/compare?head=…&base=…)

A target whose report exceeds a MemBrowse budget is followed by the budget's
name and the regions it exceeds, and the publish job logs a warning.

Nothing needs setting for it: the portal answers each upload with its link. A
link is used only if it leads to the portal's own domain. MemBrowse's own
actions take a `MEMBROWSE_API_URL` variable; that is the API server, which
memci's `-membrowse-url` sets, and is only needed for a portal other than
membrowse.com.

`memci.json` comes from a job that ran PR code, and the publish job holds the
key, so:

- The publish job never runs code from the run it publishes. It builds memci
  from the action's own source, and memci reads the key from its environment
  alone and never prints it.
- The key is not sent with a run from a fork. GitHub hands a `workflow_run` job
  secrets even when a fork started the run, so memci/publish withholds the key
  from such runs and memci refuses to send it as well. With `upload-forks: true`
  their reports are uploaded without one: MemBrowse asks GitHub whether the
  commit is of that pull request, and files the report under it alone. It takes
  these for open source projects only, and memci/publish skips them in a private
  repository. Otherwise pull requests from forks get the comment only.
- memci refuses a `memci.json` it would not have written: of another version,
  with a field it does not know, or past its bounds. It builds each request
  from the file's checked fields, and files it under the commit, branch,
  repository and pull request GitHub's event names rather than the ones the
  file claims. The parent is the file's: the event does not name the base the
  run measured against.

memci/publish builds memci with the runner's Go, which GitHub-hosted runners
have. Outside GitHub Actions, `MEMBROWSE_API_KEY=… memci -publish memci.json`
uploads a run as it was measured. Inside GitHub Actions memci uploads only
from a `workflow_run` job, so a measuring job cannot be made to send the key
along with what it measured.
