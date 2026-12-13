# memci

Reports what a pull request did to your **benchmark allocations** and your
**binary size**, and nothing else. Rows that did not move are dropped, so an
empty report means nothing got worse. Below is an example memci comment on a PR (between the horizontal lines):

---

## [memci](https://github.com/soypat/memci) size/alloc report `add-json-encoding` vs. `main`

Binary size: `httpsrv` +258.52 KiB, `httpsrv-mem` +184.92 KiB. Allocations +1 allocs/op, +72 B/op across 1 benchmark.

**Totals**

| target | flags | base | head | Δ |  |
| --- | --- | ---: | ---: | ---: | ---: |
| httpsrv |  | 8.01 MiB | 8.26 MiB | +258.52 KiB | +3.2% |
| httpsrv-mem | `-mem` | 37.79 MiB | 37.97 MiB | +184.92 KiB | +0.5% |

_`-mem`: counts only the loadable image and `.bss`, usually used for firmware images._

<details>
<summary>Breakdown by package</summary>

**httpsrv — +258.52 KiB**

`go build -trimpath -buildvcs=false -o httpsrv.elf .`

| package | base | head | Δ |  |
| --- | ---: | ---: | ---: | ---: |
| [unattributed] | 4.96 MiB | 5.11 MiB | +147.45 KiB | +2.9% |
| encoding/json | — | 57.71 KiB | +57.71 KiB | new |

_22 smaller change(s) not shown._

**httpsrv-mem — +184.92 KiB**

`go build -trimpath -buildvcs=false -o mem.elf .`

| package | base | head | Δ |  |
| --- | ---: | ---: | ---: | ---: |
| [unattributed] | 2.49 MiB | 2.56 MiB | +73.67 KiB | +2.9% |
| encoding/json | — | 57.86 KiB | +57.86 KiB | new |

_22 smaller change(s) not shown._

</details>

**allocs/op**

| Package | Benchmark | base | head | Δ |  |
| --- | --- | ---: | ---: | ---: | ---: |
| . | BenchmarkGreet | 1 | 2 | +1 | +100.0% |

**B/op**

_Changes below 8 bytes or 1% are omitted as measurement noise._

| Package | Benchmark | base | head | Δ |  |
| --- | --- | ---: | ---: | ---: | ---: |
| . | BenchmarkGreet | 16 | 88 | +72 | +450.0% |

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

It deliberately does not report `ns/op`. Timings measure the runner; `B/op`,
`allocs/op` and binary bytes measure the code.

## How it measures

Both revisions are built and benchmarked **in the same job, on the same runner,
with the same toolchain**, by adding a `git worktree` for the base branch. There
is no stored baseline to expire, to be missing on a first run, or to have been
produced by a different Go version. On a pull request the base is the first
parent of GitHub's merge commit, so a re-run compares the same pair even after
the base branch has moved.

Binary size comes from [`bindiff`](https://github.com/soypat/tinyboot), which
attributes every byte of an ELF to a segment, section, symbol, package, source
file or line.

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
it is the **loadable image plus `.bss`** (bindiff's `-mem`), because on a device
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
secrets. A second, privileged workflow posts the report and, if given a key,
uploads [MemBrowse](#membrowse) reports. This is the standard split for
`pull_request_target`-free commenting and is why there are two files.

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
the repository's own branches only. Drop the second file if the job summary is
enough; the first one writes the report there either way. memci/publish was
called memci/comment before it uploaded.

### Action inputs

| input | default | |
|---|---|---|
| `args` | | Flags for memci, below. |
| `bindiff` | `github.com/soypat/tinyboot/cmd/bindiff@latest` | Installed if it contains `@`, otherwise run as a command. |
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

The publish workflow above is unchanged: the report is one artifact either way.

### Artifacts

A target can keep files of its run in a second artifact, `memci-artifacts`,
with a directory per target:

```json
{"name": "firmware",
 "build": "tinygo build -o fw.elf -target=pico ./cmd/fw",
 "elf": "fw.elf",
 "upload_artifacts": ["elf", "bindiff"]}
```

| entry | files |
|---|---|
| `elf` | `base-fw.elf` and `head-fw.elf`, the binaries measured |
| `bindiff` | `bindiff.json`, bindiff's diff of them |
| `all` | both |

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
| `-base` | | Checkout to compare against. Required. |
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
| `-bindiff` | `bindiff` | Command to run; may include arguments, e.g. `go run ./cmd/bindiff`. |
| `-membrowse-dir` | | Also write [MemBrowse](#membrowse) upload bodies to this directory. The action sets it. |
| `-artifacts-dir` | | Copy the files each target's `upload_artifacts` names here, a directory per target. The action sets it. |
| `-membrowse-upload` | | Send the bodies `-membrowse-dir` wrote to this directory to MemBrowse, and do nothing else. The key is read from `MEMBROWSE_API_KEY`. |
| `-membrowse-url` | `https://api.membrowse.com` | MemBrowse origin for `-membrowse-upload`. |
| `-membrowse-comment` | | With `-membrowse-upload`, write the [MemBrowse comment](#the-membrowse-comment) of the uploaded commit to this file. |
| `-membrowse-comment-template` | | Go template for that comment's body. |
| `-membrowse-no-footer` | `false` | Leave the MemBrowse footer out of that comment. |
| `-membrowse-min-change` | | Mark that comment as only updating an existing one, by a `.update-only` file beside it, unless a region changed by at least this much or a budget is exceeded. |
| `-membrowse-fail-on-alerts` | `false` | With `-membrowse-upload`, exit with status 3 when a report exceeds a MemBrowse budget. |

`-kind` is worth tuning to the binary. For firmware, `segment` is the flash
footprint and `package` explains it. For host binaries much of the file is
DWARF, which lands in bindiff's `[unattributed]` rows.

Inside tinyboot itself, point `-bindiff` at the local copy rather than
installing one:

```sh
go run github.com/soypat/memci@latest -base /tmp/base -targets ./cmd/... \
  -bindiff "go run ./cmd/bindiff"
```

## MemBrowse

A target with `"membrowse": true` gets a [MemBrowse](https://membrowse.com)
report of its head build. memci writes the request bodies to
`-membrowse-dir DIR`, the action puts them in the `memci-report` artifact
beside the report, and [memci/publish uploads them](#uploading):

- `<target>.upload.json` for each such target: the memory regions, the sections
  placed in them, every function and data object, and the program headers.
  Functions carry the source file and line the DWARF line table gives them. When the base is the
  head's parent and both builds have the same footprint, the report is marked
  `identical` and carries no analysis.
- `metrics.json` with each benchmark's median `B/op` and `allocs/op`, attached
  to the first such target. More than 200 metrics spill into `metrics.2.json`
  and on.

Regions come from the target's linker script, named by two more fields:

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
`ld`, such as a host binary, gets regions inferred from its loadable segments.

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
and a pull request is filed under its head commit with its base as the parent,
which is how MemBrowse compares one.

The bodies come from a job that ran PR code, and the publish job holds the key,
so:

- The publish job never runs code from the run it publishes. It builds memci
  from the action's own source, and memci reads the key from its environment
  alone and never prints it.
- A run from a fork is not uploaded: its pull request gets the comment only.
  GitHub hands a `workflow_run` job secrets even when a fork started the run, so
  memci/publish skips such runs and memci refuses them as well.
- memci sends only the fields it writes itself, and files each body under the
  commit, branch, repository and pull request GitHub's event names rather than
  the ones the body claims.

memci/publish builds memci with the runner's Go, which GitHub-hosted runners
have. Outside GitHub Actions, `MEMBROWSE_API_KEY=… memci -membrowse-upload DIR`
sends a directory's bodies as they are. Inside GitHub Actions memci uploads only
from a `workflow_run` job, so a measuring job cannot be made to send the key
along with what it measured.

### The MemBrowse comment

On a pull request, memci/publish also posts the MemBrowse memory report: after
the uploads, memci asks MemBrowse for the summary of the head commit and writes
the comment the [membrowse](https://github.com/membrowse/membrowse-action) tool's
comment action posts, byte for byte, which memci/publish then posts or updates in
place. It is a comment of its own, beside memci's report, and it carries the
tool's marker, so either updates the comment the other posted. memci's own
report and comment are unchanged.

| Input | Default | |
|---|---|---|
| `membrowse-comment` | `true` | `false` skips the comment. |
| `membrowse-comment-template` | | Go `text/template` file for the comment's body, in place of the tool's default. |
| `membrowse-comment-footer` | `true` | `false` leaves out the MemBrowse footer. |
| `membrowse-min-change` | | Create a comment only when some region changed by at least this much, bytes (`512`, `2KB`, `1MB`) or percent of its previous use (`0.5%`), or a budget is exceeded. An existing comment is still updated. |
| `membrowse-fail-on-alerts` | `false` | Fail the job, with status 3 as the tool does, when an uploaded report exceeds a MemBrowse budget. Otherwise it is a warning. The comment is still posted. |

A custom template gets the data the tool's templates get, with Go names:
`.Targets`, `.HasAlerts`, `.FileChanges`, `.TargetsWithFileChanges` and
`.DashboardURL`; each target has `.Name`, `.ComparisonURL`, `.Regions`,
`.Sections`, `.SectionsByRegion`, `.Files`, `.Alerts`, `.HasChanges`,
`.HasAlerts` and `.HasFileChanges`; a region has `.Name`, `.UsedSize`,
`.LimitSize`, `.Delta`, `.DeltaStr`, `.DeltaPctStr` and `.UtilizationPct`.
[membrowse/comment.go](membrowse/comment.go) documents them all, and
[membrowse/comment.tmpl](membrowse/comment.tmpl) is the default as an example.
The functions `commas` (`1,024`), `signed` (`+1,024`) and `round` stand in for
the tool's Jinja2 filters; Jinja2 templates do not parse. Outside GitHub Actions
the same options are memci's `-membrowse-comment`,
`-membrowse-comment-template`, `-membrowse-no-footer`, `-membrowse-min-change`
and `-membrowse-fail-on-alerts` flags, with `-membrowse-upload`.
