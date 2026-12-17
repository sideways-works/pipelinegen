# Narrowing

How to choose a repository's `narrowing` level; what narrowing is, is in
[concepts](../concepts/narrowing.md). Some changes reach every test the
same way: a CI task file, the build setup, the code that starts the
server, a migration, a dependency bump. Bound strictly, each runs a whole
suite. A narrowing is a narrower answer for one such cause. Each saves
runs and weakens the safety argument a little, and the nightly, which runs
everything, is the net under all of them.

Planning has the plugins' own narrowings, the sample, `seed-writes` and `sample-bound`,
and each plan says what every one of them left out. The design is in
[design.md](../design.md#what-used-to-run-everything-and-the-narrowing-ladder).

## The narrowings

The core declares these itself:

| Narrowing | What it does instead of running the whole suite | Off from level |
|---|---|---|
| `sample` | a change to code every slice ran the same way runs a sample of the suite | 3 |
| `seed-writes` | setup code whose constant SQL writes rows, and what it reached while the setup ran, also selects the slices that read those rows, beside the suite's sample | 3 |
| `sample-bound` | a change to what every slice reaches only through that code, or to what runs at start-up, runs a sample of the suite | 3 |
| `plugin-entry` | a changed plugin entry (a pin, a checksum, its config block) runs a sample of each suite it reaches; what it left out is named under it | 4 |
| `unobservable-edits` | a changed file whose sbom covers it whole, with every unit as it was, runs no slice of a recorded suite, only the checks that read its text | 4 |
| `linked-imports` | an import a package gains or loses runs only the slices that, tree by tree, link what the imported packages run at start-up (their inits, variables whose initialisers may act, the modules they bring) in one tree only, not every slice that links the importing package; past 64 such things the package changes whole | 4 |
| `passed-since` | on a `last_passed` run, a slice is compared from the newer of the run's base and the commit where it last passed in that run, so a change it passed with doesn't run it again while another slice keeps the run red; on a pull request, a slice that passed in its last build is carried over when nothing from the tree that build tested reaches it | 4 |
| `build-files-by-targets` | a BUILD or `.bzl` file a recorded slice's filegroups hold is no data file of it: a changed rule reaches the slice through that rule, a changed member list as files added or removed | 5 |

Each plugin declares its own narrowings, each with the level it is off
from, in its `describe` answer, and its README lists them in a section
called Narrowings. For example, go-correlator's `setup-split` (off from 3)
binds what a batch's setup ran to the suite's sample rather than to every
slice, and its `unreached-new` (off from 3) lets new code nothing reaches
select nothing by itself; pg-sbom's `rows-to-readers` (off from 2) binds a
row of seed data to the code that reads it rather than to every reader of
its table, and its `migrations-by-table` (off from 5) binds a migration to
the slices whose recorded statements touch its tables; openapi-sbom's
`document-units` (off from 2) binds an API contract per operation. The
[design](../design.md#the-ladder) gives the reason for each level.

## The levels

`narrowing: <level>`, from 1 to 5, sets how much is narrowed; a suite may
set its own, and the plan uses the highest level of the config and its
suites. Each level switches off every narrowing whose "off from" is at or
below it, and a narrowing that is off falls back to the wide rule.

- Level 1 narrows the most: the fewest runs.
- Level 2 gives up the narrowings that rest on data or reflection and
  keeps the structural ones, the setup split and the sample.
- Level 3, the default, also runs whole suites for setup-only code and for
  code every slice runs the same way, and lets new code nothing reaches
  yet select the slices that link it.
- Level 4 also switches off the plugins' narrowings marked off from 4,
  which each plugin's README lists.
- Level 5 binds by declaration and by file with the full closure, and
  follows dependents in every suite.

## Setting one narrowing's level

A narrowing's "off from" is its declarer's judgement for repositories in
general. When yours makes a narrowing safer or riskier than that, set its
level under `narrowings`, with a note that says why:

```yaml
narrowings:
  document-units: {off_at: 3, note: "every contract's readers and per_operation declared"}
```

`off_at` is from 1 to 5 and may raise or lower the declarer's level:
here `document-units`, off from 2 by openapi-sbom, stays on at level 2
too. Only a narrowing a configured plugin declares, or one of the core's
four, may be named; planning refuses any other name, and a note is
required. Every plan records the levels the config set, and the
narrowing's line in the plan, `pipelinegen why` for a slice it left out,
and the nightly's alarm all say it: `off from 3 by the config
(narrowings.document-units: every contract's readers and per_operation
declared); plugin openapi-sbom says 2`. A change to `narrowings` plans
under both configs and runs what either selects, as a change to
`narrowing` does, so lowering a level in a pull request never leaves out
that pull request's own tests.

## The sample

A sampled change runs `sample` slices of the suite (default its
`parallel`), spread over the report's groups, the same for a commit and
rotating across commits so every slice is sampled over time. Slices the
change selects on their own are always in it.

What samples: code every recorded slice of the suite ran (the server's
start, the request plumbing), code only the suite's setup ran while the
setup split is on, and with `sample-bound` what every slice reaches only
through that code or what runs at start-up (a configuration type the
start-up code reads, a variable whose initialiser runs when the package
loads). A suite needs two recorded slices before anything samples.
A changed plugin entry samples too, while `plugin-entry` is on (levels 1
to 3): each suite it reaches runs its sample, not every slice it reaches
(see [a plugin's entry](plugins.md)). Only one sample of a suite runs for
a change, whichever of these asks for it. From level 4 everything an
entry reaches runs, also when the config file is listed under
`sample_on`: those slices are the change's own, and `sample_on` samples
only the rest.
`sample_on` lists files whose change samples whatever the level;
`everything_on` still runs everything. The comment says how many slices
the sample left for the nightly, and `pipelinegen why` names the narrowing
for a slice the sample left out.

## Slices that passed since the base

A `compare: last_passed` run compares each commit with the newest earlier
one whose run passed whole. While one slice keeps failing, that base stays
where it was, and every change since then stays in the comparison: each
slice those changes reach would run again on every commit, though it has
passed with them since. While `passed-since` is on (levels 1 to 3), a
slice is compared from the newer of the run's base and the newest earlier
commit at which it passed in the same run with its tests run. The plan
works that out before the sample is drawn:

- It reads the slices' records of the runs since the base, kept as long as
  `keep.runs` keeps them. A pass counts when the slice's state is passed
  and its tests ran: a slice that ran no tests (`"tests": 0`) or was not
  run counts as no pass. A result says how many tests ran, not how many
  were skipped, so a pass in which some tests skipped still counts. Only the same run of the same branch
  counts, never a nightly or a pull request (a pull request carries over
  from its own last build, [below](#a-pull-requests-later-builds)).
- For each suite, the newest two commits at which a slice of it last
  passed (four at most over every suite, newest first), it plans what
  changed from there to the head, as it plans any change. A suite whose
  slices last passed further back than another suite's counts all the
  same: on a red branch, checks may pass on every commit while a browser
  suite's slices last passed days before. A slice
  that passed at one of them and that this change doesn't reach is left
  out, with the reason "compared from `<commit>`, where it last passed in
  run `<run>`: nothing from there to the head reaches it".
- A slice with no such pass, or whose pass is older than those commits,
  keeps the run's base. So do a suite whose checks of the whole suite
  would run, the sample's own targets, a plan of everything, and a commit
  after which the config changed, a new pipelinegen pinned included,
  since it runs the suites' steps.
- A suite whose setup's change runs it whole, with no checks of the whole
  suite, leaves out the slices that passed since too: a change to the
  setup from their pass to the head would have reached them. The slices
  that still run give the setup's target as their reason.

`pipelinegen why` names the narrowing and that commit for a slice it left
out. From level 4 every slice is compared from the run's base, as before,
and the plan reads no records for it. Each of the two plans costs about
what a plan of one commit costs, and less when that commit was planned on
the same machine, since its hashes are cached.

### A full run's recent passes

A run that selects every slice (`select: all`) runs them all every time:
it is what checks the narrowings, since it relies on no reach analysis.
A full run that follows every commit can opt out of part of that with
`passed_within: 24h`: a slice that passed in the same run within the
period, and that nothing from that commit to the head reaches, is left
out, with the same reason and narrowing as above. A slice that failed,
one whose pass is older, and every slice of a suite with whole-suite
checks run. So within the period the run checks the analysis only where a
slice's pass is old enough, and once a period every slice runs in full.
From level 4 the option does nothing.

### A pull request's later builds

A pull request's build compares the pull request merged into its target's
tip with that tip (`compare: merged_target`), so each push runs every
slice the whole pull request reaches, though most of them passed in the
build before. While `passed-since` is on, a build carries over what its
last build passed:

- The last build is the newest earlier build of the same run and the same
  pull request that has a result: a slice that ended, or one it carried
  over. A build of another pull request, or of a branch, never counts.
- The tree it tested is made again: its plan records the target's tip it
  merged into (`base`), the pull request's commit (`merged`) and the
  merge it tested (`head`), and the merge, made again the same way, must
  be that very commit. A plan written by 0.5.0 or earlier doesn't record
  the commit, so the first build after an upgrade carries nothing over.
  When the commit can't be fetched (a force-push
  dropped it and the host no longer serves it), the merge comes out
  different, or the build's records are gone (`keep.runs`) or can't be
  read whole, nothing is carried over, and the plan says why among its
  warnings. A build with unreadable records is never passed over for an
  older one.
- The plan finds what changed from that tree to the one this build tests,
  as it plans any change. That change holds what the pull request changed
  since and what the target gained in between, a rebase or a force-push
  included: the trees are compared, not the history.
- A slice is carried over when it passed in the last build with its tests
  run, or was carried over by it, and nothing in that change reaches it.
  The slices that failed, errored, didn't run or weren't selected there
  run, and so do those the change reaches. Like any narrowing, it only
  leaves out what the pull request's own change selects.
- A config that changed in between, a plan of everything either way, and
  a suite whose checks of the whole suite would run carry nothing over.

The plan names the narrowing and the build for each suite: "carried over
from `<commit>`, the last build of `<change>`, where it passed: nothing
from the tree that build tested (`<merge>`) to this one reaches it". The
suite's and the run's statuses say "`<n>` carried over from `<commit>`",
and `pipelinegen why` for a carried slice says the same, with how many
slices of its suite were carried. From level 4 every build runs what the
pull request reaches, and the plan reads no records for it; the level is
the higher of the pull request's config and its target's, so a pull
request that lowers `narrowing` doesn't switch the narrowing on for itself. Planning the
change since the last build costs about what a plan of one commit costs,
and less on the machine that planned the last build, since the hashes of
the tree it tested are cached.

## Files that changed nothing observable

A change that only reformats a file, or edits a comment no tool reads,
leaves every unit of it as it was. When the file's sbom also says that its
units cover the file whole (`complete` in its units answer: it parsed the
file without errors, and no comment in it is one a tool reads), the change
can't alter what a test running the file observes. While
`unobservable-edits` is on, such a file selects no slice of a suite bound
by recording, through whatever Bazel edge reaches the slice: a target that
holds it, `extra_deps`, a data line. The suites bound by the graph and the
tagged checks still run on it, since a format check or a lint reads its
text. Every other path the change touched still counts, however it
reaches a label: bazel-diff hashes the head's tree once more with the
base's copies of these files in place, and a label it still finds
impacted stays, a file a module extension reads included. Only a label
impacted through these files alone is left out. That is one more hashing
for each group of slices taking the same files (`label_groups` in the
plan), and none when nothing else changed. The plan's summary ends with "1 file changed without an observable change",
and `pipelinegen why` names the file, its sbom and the narrowing for a
slice it left out.

A test file's own `pipelinegen:data` lines are such a declaration
already: the labels they name stay whole for that test.

Some recorded tests read source files as text: a documentation check that
follows references in comments, a golden test over source files, a parser
run on fixtures an sbom also claims. For them a comment or a layout change
is observable. Declare them with the suite's `text_inputs` before taking a
release of an sbom that says `complete`: such a test keeps its edge to the
file, and `by_units` doesn't narrow the file for it either. `pipelinegen
why` says so for a slice kept that way.

```yaml
suites:
  go:
    text_inputs:
      - tests: ["internal/docscheck/*_test.go"]
        paths: ["**/*.go", "docs/**"]
```

## Files inside filegroups

A recorded slice's data is often a filegroup that holds a whole app or
stack: an e2e spec's owner names `//e2e:stack`, which holds the app's
shell, which holds the migrations. Planning opens such filegroups, and the
filegroups inside them, down to their files (an alias to what it names),
and judges each file on its own:

- a file whose sbom lists units for it, and whose claim names an anchor
  the slice's list holds, is replaced by the units the slice touched;
- such a file without an anchor is replaced in a suite whose recordings
  hold units its sbom lists for files of the same directory (a migrations
  directory, say);
- a `BUILD`, `BUILD.bazel` or `.bzl` file is no data file at all, while
  `build-files-by-targets` is on: a change to a rule it declares reaches
  the slice through that rule, and a change to a member list as files
  added or removed;
- every other file stays a label of its own: a down migration with no
  units, a font, a template.

Other rules (a genrule, a `js_library`), a filegroup with an
`output_group` or a `select()`, a generated file (as the rule that makes
it), another repository's label and a label in the test file's own
`pipelinegen:data` lines stay whole. A filegroup in which the slice gives
up nothing, in either tree, stays one label, as before. A reason names
the filegroups a file was found through, innermost first: "through
//db:migrations > //stack:stack".

A file with units added, removed or renamed in a filegroup is a change to
what the files say as a whole: which tables exist, in what order the
migrations run. Added or removed, it reaches the suite's setup part where
the setup list holds units its sbom lists for that directory and the
setup split is on, and the suite runs its sample; otherwise it stays a
label of every slice that holds it, so they all run. A file renamed (one
removed beside one added in the same directory) stays a label of every
slice that holds it.

A test that lists such a directory or reads its files as text sees what
units don't hold: declare it with `text_inputs` or a `pipelinegen:data`
line, which keeps the files whole for it.

## The alarm

Every plan records its level and what each narrowing dropped. The nightly
counts its failing slices that a narrowing dropped from the branch's runs
since the last nightly that passed; a slice that never ran (its batch ended
first) isn't one. When the count is above
`narrowing_alarm` (default 2), its report opens with those changes and
recommends raising the level to the narrowing's "off from" (or, when only
`sample_on`, which no level switches off, left them out, says to review
it), and, for a
narrowing whose level the config set, lowering its `narrowings` entry
instead. A slice that
several narrowings left out of one run is listed under each, and the
level it asks for is the lowest of theirs, the first that runs it. Nothing
changes until someone edits the config, and the report never recommends a
lower level.
