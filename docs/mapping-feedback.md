# Mapping Feedback

Commands for reviewers: list the mappings of a completed job that need review, vote on them and record determinations. Design and tables: [Mapping Feedback](dev/feedback.md).

Reviewers vote on a completed job's mappings and, when a mapping is wrong, determine it invalid. A mapping is one synthesized verdict of the job; its `mapping_id` is the ID `results export` prints. The commands need the `reviewer` role (see [Key Configuration Examples](../README.md#key-configuration-examples)) and a completed job.

```sh
# List the job's mappings that need review. --filter is contested (the default: escalated,
# highly disputed or low-confidence), low-confidence, high-disagreement, escalated or unvoted.
crosscodex results review <job-id> --filter unvoted --page-size 20

# Vote: --vote is agree, disagree, refine or escalate. refine needs --suggest <relationship type>.
crosscodex results vote <job-id> <mapping-id> --vote refine --suggest SUBSET_OF \
  --rationale 'target is narrower' --evidence source=audit-2026

# Decide. Exactly one of --valid or --invalid, with a --rationale.
crosscodex results determine <job-id> <mapping-id> --invalid --rationale 'different scope' --evidence ticket=SEC-17
```

- **Votes are signals.** A reviewer's latest vote on a mapping is the one counted. `agreement_score` is agree votes over counted votes. A mapping `needs_escalation` with any `escalate` vote, or with at least one vote and an agreement score below `feedback.min_agreement`. `--rationale` is required except for `agree` (at most 4096 bytes); `--evidence key=value` may repeat (at most 32 entries).
- **The queue.** Items are ordered by (source, target). `review` prints the next page's command when more remain; `--page-size` is 1 to 1000 (default 50). `--filter` `low-confidence` lists mappings below `feedback.low_confidence`; `high-disagreement`, voted mappings below `feedback.min_agreement`; `unvoted`, mappings with no vote. Each item names why it is listed.
- **Determinations decide.** Votes alone never change a mapping. The rationale is required and permanent; the determination is signed (a `feedback.determination` in-toto link, which needs `attestation.private_key_path` and `attestation.public_key_path`) and recorded, then applied to the graph. `determine` prints the status and whether the graph changed. The caller must be an active registered reviewer (`crosscodexd admin reviewer add`), as for cleaning decisions.

| Review now             | `--invalid`                                                                                                   | `--valid`                                                                                                                  |
|------------------------|---------------------------------------------------------------------------------------------------------------|----------------------------------------------------------------------------------------------------------------------------|
| none, `valid`, `stale` | retires the mapping's live edges; refused when it has none (cleaning retired it, or its job's edges are gone) | recorded; no graph change                                                                                                  |
| `invalid`              | refused: already invalid, naming the determination                                                            | restores the retired edges; refused when a graph rebuild removed them (run `crosscodexd admin cleaning --reproject` first) |

A valid determination on an already restored mapping stores no edge IDs, so `results` stops showing it as `restored`; the restore stays in the audit record. Determinations never change a mapping's relationship type: to change it, record `--invalid` and re-run the analysis.

Mapping reads are tenant-wide: a reviewer can act on a mapping of a job another user started.

Where each call works:

| Shape               | Votes, queue                           | Determinations                                                                                                                   |
|---------------------|----------------------------------------|----------------------------------------------------------------------------------------------------------------------------------|
| role `all`          | in process                             | in process                                                                                                                       |
| `gateway` + `graph` | the gateway forwards to the graph role | same                                                                                                                             |
| embedded daemon     | in process                             | refused with `FailedPrecondition`: "mapping determinations need the crosscodexd daemon (role all, or gateway with a graph role)" |

Configuration (global only: a review threshold belongs to the deployment's review process, not to a tenant's data):

```yaml
feedback:
  min_agreement: 0.5    # [0, 1]; below this a voted mapping needs escalation and lists as high disagreement
  low_confidence: 0.5   # [0, 1]; the review queue lists a mapping below this confidence as low confidence
```

See [Mapping Feedback](dev/feedback.md) for the tables, transitions, write order and errors.
