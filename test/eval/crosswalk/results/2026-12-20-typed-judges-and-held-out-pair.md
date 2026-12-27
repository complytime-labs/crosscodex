# 2026-12-20: typed judges and a held-out catalog pair

A dated record of one measurement, kept so later runs have a baseline. It is
the source of the v0.0.1 column in the README's Goals table.

This record differs from the earlier ones in two ways. The pairs were judged
again by two independent models that were given only the product's relationship
type definitions and named one type per pair. And a third catalog pair, never
used for tuning, was added. The scores below are therefore not comparable with
the labelled precision in earlier records, which use `labels/` as committed.

## Catalog pairs

| Pair | Source controls | Status |
|---|---|---|
| SSDF → SP 800-53r5 | profile `ssdf-to-sp800-53r5` | used for tuning |
| SP 800-171r3 → SP 800-53r5 | profile `sp800-171r3-to-sp800-53r5` | used for tuning |
| Cisco CCF v3.0 → SP 800-171r3 | `ccf-1`, `ccf-33`, `ccf-49`, `ccf-69`, `ccf-97`, `ccf-113`, `ccf-184`, `ccf-233`, `ccf-299`, `ccf-330` | held out |

The held-out catalog and its publisher's mapping are not in this repository:
they carry the publisher's copyright and no licence. Both are in the CISO
Assistant community library,
<https://github.com/intuitem/ciso-assistant-community>, under
`backend/library/libraries/`, at commit
`a7fcfc1fa868a55dac36a70f62d534db49a1c5f4`:

| File | SHA-256 |
|---|---|
| `cisco-ccf-v3.0.yaml` | `9b5477b724d48965a842c36e380d336a84acef497a4b41a13eb775813e99f980` |
| `mapping-cisco-ccf-v3.0-and-nist-800-171-rev3.yaml` | `5a5ddd05db2d352f57b168e2cd76c9d872b70e22e3ecf33e4fa6c6716dcef2ec` |

The catalog was converted to OSCAL by a reader written for this evaluation,
and the mapping supplied the profile's references. The converted catalog, the
judges' outputs and every file that holds control text are kept outside this
repository.

## Method

- One job per pair with the shipped defaults (`deploy/config.yaml`): three
  panel models, one reasoning critic that vetoes.
- Two judges typed 433 pairs: every pair the panel accepted, plus pairs the
  first round of judging had called related or disputed.
- A pair is **coverage** when a judge names `EQUIVALENT`, `SUPERSET_OF`,
  `SUBSET_OF` or `CONTRIBUTES_TO`, **associated** for `COMPLEMENTS` or
  `CONFLICTS_WITH`, and **not related** for `PARTIAL` or `NO_RELATIONSHIP`.
- Scores count only pairs where both judges land in the same bucket.
- No judgement here is a human's.

## Models

What the figures were measured with, for anyone choosing models of their own.
These are what we tested, not requirements.

| Gateway alias | Model | Weights | Reasoning | Answer budget (`max_tokens`) |
|---|---|---|---|---|
| `panel-1`, `default` | Qwen4 35B-A3B | Q8_0 | off | 4096 for the pair panels |
| `panel-2` | Inkling 2 Mini 26B-A3B | UD-Q4_K_XL | off or low | 4096 |
| `panel-3` | Qwen3.8 27B (dense) | UD-Q6_K_XL | off or low | 4096 |
| `critic` | Qwen3.8 27B (dense) | UD-Q6_K_XL | on, the model's default | 8192 |
| `embed` | Qwen3-Embedding 8B | Q8_0 | n/a | n/a |

Every model ran from GGUF weights on a self-hosted, OpenAI-compatible server,
with one sample per model at temperature 0. "Off or low" means the gateway sent
both `enable_thinking: false` and `reasoning_effort: "low"`, and the model's
chat template used whichever it knows.

The job records name the models. The quantizations were read from the server on
2026-12-23, after these runs, and are assumed to be the same.

## Judge agreement

| Pair | Pairs | Same type | Same real-or-not |
|---|---|---|---|
| SSDF → SP 800-53r5 | 53 | 53% | 68% |
| SP 800-171r3 → SP 800-53r5 | 280 | 78% | 93% |
| Cisco CCF → SP 800-171r3 | 100 | 58% | 80% |

## Results: shipped defaults

Panel-accepted rows the judges agree on. For SP 800-171r3 this is a seeded
sample of 100 of the panel's accepted rows; the other two pairs use all of
them. One run per pair.

| Pair | Rows | Coverage rows | Kept by the critic | Kept rows that are coverage | Coverage rows kept |
|---|---|---|---|---|---|
| SSDF → SP 800-53r5 | 30 | 23 | 13 | 100% (13/13) | 57% (13/23) |
| SP 800-171r3 → SP 800-53r5 | 85 | 47 | 41 | 88% (36/41) | 77% (36/47) |
| Cisco CCF → SP 800-171r3 | 31 | 24 | 8 | 100% (8/8) | 33% (8/24) |

"Coverage rows kept" is measured against what the panel accepted, not against
every real mapping between the two catalogs: a pair the candidate stage never
proposed is not counted. It overstates the share of all real mappings found.

On the held-out pair the publisher's mapping cites 45 pairs at the control
level; the job produced a row for 2 of them, and 20 were reachable from the
candidates.

## Tried and not adopted

On the rows above, with the default critic model. One run each. The "Shipped"
row is the in-product result from the table above; the two variants ran
offline. The offline runs left out each control's hierarchy context and used
bare control IDs, both of which the product sends, so part of the difference
between the rows may come from the inputs and not from the prompt.

| Critic | SSDF | SP 800-171r3 | Cisco CCF |
|---|---|---|---|
| Shipped | 13/23 kept, 100% | 36/47 kept, 88% | 8/24 kept, 100% |
| Prompt built from the type definitions, uphold or reject | 21/23, 81% | 45/47, 69% | 21/24, 88% |
| The same with an evidence test, answering coverage, associated or none | 20/23, 80% | 40/47, 77% | 20/24, 87% |

Each cell is coverage rows kept, then the share of kept rows that are
coverage. Both variants recover most of the coverage rows the shipped critic
vetoes, and both fall below 80% on SP 800-171r3, where they call associated
pairs coverage. The three-way variant placed 16 of 27 associated pairs
correctly there; it also returned no parsable answer for 9 of 183 rows.

On the held-out pair's 49 panel-accepted rows (first-round labels: 23 related,
20 unrelated, 6 disputed), the shipped critic kept 8 related rows in the product
and 14 in each of two offline runs, which each also kept one row that is
unrelated or disputed. The two offline runs agreed on 47 of the 49 rows. The
product rejected 6 related rows that both offline runs kept and kept none that
either rejected. Keeping the rows two of the three runs agree on gave 14 related
and none unrelated or disputed, which here mostly restates the two offline runs.
A vote across three model families, two of them offline, gave 9.

A check on 2026-12-23 repeated the shipped critic offline on the same 49 rows.
With the original offline inputs it kept 11 and 10 related rows, not 14. With
the inputs the product sends it kept 9, close to the product's 8. The model
server's settings may have changed between the two dates, under the same model
name. So the inputs explain at most part of the gap, and results from different
days or server setups are not directly comparable, even at temperature 0.

## Reading these numbers

- Small samples: ten source controls per pair.
- Single runs, apart from the critic runs on the held-out pair above. Earlier
  repeats of the shipped critic moved precision by a few points.
- The two tuning pairs shaped the prompts; only the held-out pair is a clean
  test, and it is the one where the critic keeps the least.
