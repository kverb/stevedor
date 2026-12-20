# Brief: send progress with stage reports to Rutter

Repo: ~/repos/stevedor (the Phase 2 polling client, commit 9410c58).
The Rutter side is gaining a `progress` column and dashboard
rendering in parallel; this brief is the daemon side only.

## The change

Stage reports (the POST /api/agent/report bodies the polling
client already sends) gain an optional integer field:

    "progress": 43

Semantics: percent complete WITHIN the current stage, 0-100.
The Worker stores it per stage (monotonic within a stage, reset
when the stage advances) and the dashboard renders
"downloading · 43%". A report may omit the field; the Worker
then keeps the last stored value.

Per stage, compute it from data the daemon already tracks:

- download: decoded (or fetched) bytes over the NZB's total
  content bytes (sum of file sizes in the NZB).
- verify / par2: files verified over total files. During PAR2
  repair, blocks recovered over blocks needed is acceptable if
  it is already tracked; otherwise files-done is fine.
- extract: files extracted over total files.
- package: segments written over the expected segment count
  (duration / 6s) — an estimate is fine; clamp at 99 until the
  stage actually completes.
- upload: uploaded bytes over total package bytes (the daemon
  knows both exactly).

Rules:

- Integer 0-100, clamped. Never report 100 for a stage that has
  not finished; the stage transition itself signals completion.
- Monotonic within a stage: never send a lower value than the
  last value sent for that stage (track it with the existing
  reached/sent watermarks in rutter_attempts if that fits; a
  small in-memory guard per attempt is acceptable, but a restart
  must not cause a backwards jump the Worker would reject —
  the Worker stores max() within a stage, so a restart re-send
  from a lower value is tolerated, not fatal).
- Throttle: send a progress-bearing report at most every ~10
  seconds per attempt, and always on a stage change. Progress
  reporting must never delay the pipeline and never fail the
  job: a failed report is retried by the existing backoff rules
  like any other report.
- Local (non-Rutter) mode is unchanged: no reports exist there.
  The simulator's fake Worker should accept and record the
  field so tests can assert it.

## Tests

- Fake-Worker loop test asserts: reports for a multi-stage job
  carry progress values that are within 0-100, monotonic per
  stage, present for download and upload, and a stage change is
  always accompanied by a report.
- A test where a stage cannot compute progress (omit-field
  path) still completes the loop.
- Existing suite stays green; go vet clean; race clean.

## Out of scope

- No change to the report shape otherwise (stage names, commit
  payload, fencing rules all unchanged).
- No overall cross-stage percent: the Worker renders
  per-stage progress next to the stage name; blending stages
  into one number is deliberately not attempted.
