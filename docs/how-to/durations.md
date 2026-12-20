# Durations and batches

A run deals each suite's selected slices into batches, so that each batch
sets up once and the batches take about the same time. It deals by how long
each slice took before: from the trusted runs' own records (below), and for a
slice none has timed yet from the suite's durations file, checked in:

```json
{"version": 1, "files": {
  "e2e/editor.spec.ts": {"chromium": 35.0, "firefox": 31.5},
  "api/notes_test.go": 7.9
}}
```

A file's value is seconds, one number or a map per parameter set (the
browsers or screen types the suite runs with), which are summed. Paths are
from the repository's root. Name the file in the suite:

```yaml
suites:
  e2e:
    durations: ci/durations/e2e.json
    parallel: 3
```

## Times from the runs themselves

A trusted run (one of a branch, never a proposed change's) keeps each
passed slice's own time at its suite's end, beside its memory peak and
cores: the time its batch's journal gave that slice's own parts, which
leaves out the other slices of the batch. It keeps the last ten per slice,
with the run that took each. A run then deals by those:
a slice's time is the 90th percentile of its recent times in the same run,
else in every trusted run (a proposed change's run takes them from there),
and only a slice with none of them by the durations file. So the
durations follow what slices take now, busy workers included, after every
run of the branch, and the file is only the start for a slice no run has
timed yet.

## A batch's limit

A batch whose task has a timeout of its own names it as the suite's
`batch_limit`, in minutes:

```yaml
suites:
  e2e:
    batch_minutes: 6
    batch_limit: 25
```

The slices then go into at least as many batches as keep each within a
third of the limit by their times, whatever `batches` says: a batch a busy
worker slows to three times its time still ends in time.

## How batches are dealt

At most `parallel` batches (default 4). The longest slice goes first, each
into the batch with the least time so far; the same slices give the same
batches whatever order they come in. A file missing from the durations file
counts as the median of those that are there (as one second when none is),
so a new test file needs no entry to run. A missing durations file is an
empty one.

Three selected files and `parallel: 3` make three batches of one; one
selected file makes one batch and one setup.

## Keeping it current

`pipelinegen durations` reads `go test -json` output or Playwright's JSON
report and updates the file: measured files get their new times per
parameter set, others keep theirs, and files that no longer exist are
dropped. Times are rounded to a tenth of a second.

```sh
go test -json ./... > unit.json
pipelinegen durations --suite unit --go-json unit.json
npx playwright test --reporter=json > e2e.json
pipelinegen durations --suite e2e --playwright e2e.json
```

A run keeps each slice's time itself: its batches' journals time every
slice from its start to its end (the sum of its parts, process start-up
included), and the slice's state holds it. So the durations can come from
a full run without any report file:

```sh
pipelinegen durations --suite e2e --run nightly --change main --param chromium
```

Run it now and then from a full run's output and commit the result. Stale
times only make batches less even; they never change what runs.
