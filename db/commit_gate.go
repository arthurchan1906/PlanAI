package db

// VerifiedCommitWhere is the done-gate predicate for a commit row (expects
// table alias `c`): committed/merged, approved, tested, and carrying a real,
// syncable full git hash (40/64 lowercase hex).
//
// Empty hashes cannot be traced to a git object. Short / non-hex hashes are
// local-only (the M3 sync filter excludes them), so accepting them for the
// gate would let a task become done locally and propagate status=done to
// peers without any commit evidence there (2026-12-29 cross-device done-gate
// hardening, task-20261229-111925-aca634).
//
// This is the single source of truth shared by store.verifiedCountSQL (local
// write gate) and sync's cross-device recheck — keep them in lockstep.
const VerifiedCommitWhere = `c.status IN ('committed','merged')
  AND c.review_status IN ('approved','auto')
  AND c.test_status IN ('passed','auto')
  AND c.commit_hash IS NOT NULL AND c.commit_hash != ''
  AND length(c.commit_hash) IN (40,64)
  AND c.commit_hash NOT GLOB '*[^0-9a-f]*'`
