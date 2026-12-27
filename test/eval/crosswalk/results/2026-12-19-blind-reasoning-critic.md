# 2026-12-19: one blind, reasoning critic that vetoes

A dated record of one measurement, kept so later runs have a baseline. Each
run is one job per profile, scored with `crosswalk-eval score` and the labelled
samples in `labels/` as committed with this record. Numbers from a later
labels file are not comparable without rescoring these runs.

## Runs

| Run | Relationship / requires panel | Critique |
|---|---|---|
| E | `panel-1..3`, one sample each: Qwen4 35B-A3B, Inkling 2 mini and Qwen3.8 27B, reasoning off | prompt 1.x, the three panel aliases, `veto: false` |
| F | as E (results reused from E's cache) | prompt `critique` 2.0.0, one `critic` alias (Qwen3.8 27B, reasoning on), `veto: true` |

E is the configuration shipped before the critique change; F is the shipped
default after it. Both ran on locally served open-weight models with the
settings in `deploy/config.yaml`.

## Results

"Correct" is the number of produced rows labelled `related`. Recall is out of
the profile's reference pairs (SSDF 36, SP 800-171r3 28). Labelled precision
leaves out disputed and unlabelled rows. F's LLM calls are the critique's
alone; a run from scratch adds the panel calls.

### SSDF → SP 800-53r5

| Run | Recall exact | Recall base | Rows | Labelled precision | Correct | Critique calls |
|---|---|---|---|---|---|---|
| E | 10/36 | 15/36 | 43 | 65.0% (26/40) | 26 | – |
| F | 6/36 | 11/36 | 19 | 88.9% (16/18) | 16 | 86 |

The retrieval ceiling is unchanged: 12/36 exact and 22/36 base references
are among the candidates.

### SP 800-171r3 → SP 800-53r5

| Run | Recall exact | Recall base | Rows | Labelled precision | Correct | Critique calls |
|---|---|---|---|---|---|---|
| E | 24/28 | 25/28 | 276 | 47.1% (129/274) | 129 | – |
| F | 24/28 | 25/28 | 100 | 92.0% (92/100) | 92 | 309 |

Two of F's 309 critique calls ended with the answer truncated. The stage
completed, because that is under `analysis.engine.max_truncated_rate`.

## Reading the numbers

- The critic lifts labelled precision above 85% on both profiles. It costs
  correct rows: 10 of 26 on SSDF and 37 of 129 on SP 800-171r3. No cited
  reference was lost on SP 800-171r3; four were on SSDF.
- Vetoed rows stay available: `crosscodex results export <job> --stage
  analyzer --include-vetoed` lists them with the critic's reason.
- Each figure is one run. SSDF's precision rests on 18 labelled rows, so it
  is uncertain by more than ten points either way; SP 800-171r3's is firmer.
- The labels are judgements by two stronger models, not by people. On the 30
  SSDF pairs labelled for this record they disagreed on three, which are
  recorded as `disputed`.
- The critique prompt's rule about neighbouring process steps was written
  after reading some of E's wrong SP 800-171r3 rows. SSDF is the profile that
  rule was not written against.

## Tried and not adopted

Measured outside the product on the labelled rows of E, not as jobs:

- **Telling the model whether a requirement is a leaf.** Nearly every
  candidate is one, and precision did not differ between the two groups.
- **More candidates per source.** On SSDF the exact references among the top
  10, 20, 50 and 100 embedding candidates were 12, 16, 23 and 26 of 36. The
  panel cost grows in step, so the default stays.
- **A reranker as a filter or to restore vetoed rows.** Keeping a row when
  either the critic or a high reranker score accepted it kept 22 of 26
  correct SSDF rows at 91.7%, but on SP 800-171r3 the same rule fell to
  62.7%. The score does not separate related from unrelated pairs there.
- **Other critics.** Smaller or faster models were less precise than
  Qwen3.8 27B with the same prompt. A two-of-three vote across three model
  families kept more correct rows at a little over 80% precision; it is a
  configuration change (`analysis.critique.models` and
  `consensus_threshold`) for a deployment that can serve all three.
