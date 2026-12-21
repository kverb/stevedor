# Brief: two daemon fixes — media selection and scratch retention

Work in this worktree (~/repos/stevedor-media-select, branch media-select, base = stevedor main 497f6b2). Do NOT commit; leave changes in the working tree and write a summary to ~/stevedor-media-select-notes.txt.

## Fix 1: ambiguous_media refuses mainstream releases

Production evidence (2026-12-20): three unrelated grabs in one evening failed `ambiguous_media` — a KITSUNE WEB-DL episode, a Gilded Age episode, and a movie grabbed through the assistant. All three requests later completed through other attempts. The current selection logic (article.go) refuses an NZB when more than one plausible media file exists. Real-world NZBs routinely carry a second media file: a sample, a trailer, a small extra. NZBGet's post-processing picks the feature and ignores the rest; Stevedor must do the same or it will keep refusing a large class of good releases.

Change the selection contract:
- When the payload contains multiple media files, select the feature: the largest media file is the presumptive feature. Other media files are ignored (recorded in an event with their names and sizes) when they are clearly subordinate — name-marked as sample/trailer/extra, or smaller than 10% of the feature's size.
- Refuse with ambiguous_media only when two or more media files are genuinely comparable (each at least 10% of the largest, none name-marked subordinate) — a true season pack against a single-episode assignment, or a multi-part feature the profile cannot represent.
- Single-media NZBs behave exactly as today. All existing reason strings stay unchanged.

Tests: NZB with feature + sample.mkv completes with the feature; feature + trailer completes; two comparable features still refuse ambiguous_media; the ignored-files event is emitted.

## Fix 2: scratch retention is unbounded and filled the disk

Production evidence (2026-12-20): two failure loops (49 + 26 attempts of ~2 GB retained scratch each) filled the trial box's 79 GB disk to 99% (68 GB of scratch). The daemon's waiting_disk gate then stalled the worker: correct gate, fatal accumulation. Failed-job scratch is forensic data, but it cannot be allowed to eat the machine.

Add bounded retention, enforced by the daemon itself:
- After a job reaches a terminal state, and on daemon startup, prune scratch: keep the scratch of the most recent 5 terminal jobs AND cap total retained scratch at 8 GB, whichever binds first; delete the oldest beyond that. Never touch a live (non-terminal) job's scratch. Log each prune (job id, bytes freed) as an event/journal line.
- The numbers (5 jobs, 8 GB) are the starting policy, named constants in one place.

Tests: with fabricated scratch dirs, pruning keeps the newest 5, respects the byte cap, never deletes a live job's directory, and is idempotent.

## Gates

Full test suite, go vet, and -race on the touched packages must pass. No changes to the Rutter protocol, reason vocabulary (ambiguous_media keeps its meaning, it just fires far less), packaging, or upload.
