# Brief: Phase 2 — the Rutter polling client

Repo: ~/repos/stevedor (commit 08b0015). The Rutter side is LIVE:
Phase 1 shipped 2026-12-20 (rutter commit 775dfbd, migration 0074).
The Worker contract below is the spec; its implementation is
src/stevedor.ts in kverb/rutter, and its tests
(tests/stevedor-phase1.test.ts) show the exact request/response
shapes. Read them before writing the client.

## The contract (already deployed at https://kenflix.tv)

Auth on every call: header X-Rutter-Agent-Token with the agent token
(a Worker secret; the value reaches the daemon via env, see below).
401 on mismatch.

- GET /api/agent/assignments -> 200 {"assignments":[{attempt_id,
  request_id, generation, nzb_name, nzb_xml}]}. Only pending attempts
  with a stored payload are offered. Read-only; polling it changes
  nothing.
- POST /api/agent/claim {attempt_id, generation} -> pending becomes
  claimed. A stale generation is refused (409). Claim BEFORE doing
  any work on an assignment.
- POST /api/agent/report {attempt_id, generation, state?, reason?,
  commit?}:
  - Stage reports move the attempt monotonically through
    claimed -> downloading -> verifying -> packaging -> uploading ->
    committing. Equal state is idempotent; a backwards report is
    refused (409). Reports for a terminal attempt are ignored.
  - {state:"failed", reason:"<precise reason>"} ends the attempt
    with that reason recorded. Use the daemon's existing failure
    reason vocabulary (invalid_nzb, unsupported_video_codec,
    par2_unsupported, download_incomplete, ...).
  - The commit form {commit:{prefix, manifest:{files:[{path, size,
    digest}], probe, sidecars, format?, source_bytes?, size_bytes?}}}
    publishes the package: the Worker wins the finalize boundary,
    upserts stream_packages (source_key "stevedor/<attempt_id>",
    attempt_token = attempt id, verified_at stamped, probe_json =
    manifest.probe) and completes the request. A duplicate commit at
    the same generation returns {ok:true, replay:true} and rewrites
    nothing — safe to retry a commit whose response was lost.

## What to build

A Rutter mode for the daemon, off unless configured:

- New env: RUTTER_URL (e.g. https://kenflix.tv) and
  RUTTER_AGENT_TOKEN. Both set -> the polling loop runs alongside the
  existing local control. Neither set -> today's behaviour, byte for
  byte (the lab simulator path is untouched).
- Poll every 30 s (env-tunable, floor 10 s). For each offered
  assignment: claim it, then run the EXISTING pipeline with the
  assignment's NZB as the job payload. Map identity carefully: the
  local job's acquisition/attempt identity derives from the Rutter
  attempt_id so a daemon restart mid-job resumes the same local job
  and never double-claims; a re-offered assignment for an attempt the
  daemon already holds is claimed again harmlessly or skipped per
  the local state (choose, and test the choice).
- Report stage transitions as the pipeline crosses them, and commit
  at the end with the manifest mapped from the sealed package:
  files with sizes and digests from package.json, probe = the
  normalized probe the package probe already produces (real codecs,
  no canonical rewrites), sidecars = the sidecar inventory, prefix =
  the S3 prefix the package was uploaded under.
- Uploads keep using the existing S3 configuration. In production the
  bucket is champagne-video and the prefix convention is the one the
  Worker records; the commit carries whatever prefix was used, so no
  prefix logic changes are needed in the daemon beyond passing it
  through.
- Failure handling: a pipeline failure reports state failed with the
  precise reason. A network failure talking to Rutter retries with
  backoff and never fails the local job for a reporting error alone;
  the commit is retried until acknowledged or the attempt is
  superseded (a 409 means stop reporting for that attempt).
- The local simulator gains a mode that plays the Worker: serve one
  assignment, accept claim/report/commit, so the whole loop is
  testable offline.

## Tests

Against an httptest fake Worker implementing the contract:
- Full loop: assignment -> claim -> stage reports in order -> commit
  body asserted field by field (files, digests, probe codecs,
  sidecars, prefix).
- Lost commit response -> retried -> replay accepted, job completes.
- 409 on a stale generation stops reporting for that attempt.
- Rutter unreachable at poll time -> no local job is created or
  harmed; polling resumes.
- Unconfigured daemon: existing suite unchanged and green.
All existing tests stay green, including -race. Vet clean; both dist
binaries build. Update README/PLAN (the M3 section can now point at
the live contract).

## Out of scope

- No changes to the pipeline, parity, codec, or packaging code.
- No production credentials or endpoints in code or tests; env only.
- The admin switch and everything Worker-side already exist.
