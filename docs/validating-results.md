# Checking that your setup gives reasonable results

CrossCodex works with whatever models you point it at, and mapping quality depends on them. This guide shows how to check your own setup, what scores to expect, and what to change when they are low.

There are two checks, and they answer different questions:

| Check | Question it answers | What it needs |
|---|---|---|
| [1. Run the benchmark](#1-run-the-benchmark) | Do my models work about as well as the ones the project tested? | A running stack and a checkout of this repository. No judging by hand. |
| [2. Check a sample of your own results](#2-check-a-sample-of-your-own-results) | Can I trust the mappings for *my* catalogs? | A finished job and someone who knows the standards |

Do the first one when you set up or change models. Do the second before you rely on a crosswalk. A good benchmark score does not prove that your own catalogs map well.

## 1. Run the benchmark

The benchmark maps ten controls from a public NIST catalog onto SP 800-53 and scores the result. It needs `jq`, imports two catalogs and starts one job in your tenant, and can take hours on a local model server.

Against the local stack, running your own models:

```sh
task deploy:local OPENAI_COMPAT_HOST=<host:port>

task eval:crosswalk PROFILE=sp800-171r3-to-sp800-53r5 LABEL=mine-1 \
  EVAL_ENDPOINT=https://localhost:50251 \
  EVAL_CA=.local/crosscodex/pki/ca.pem \
  EVAL_CERT=.local/crosscodex/pki/client.pem \
  EVAL_KEY=.local/crosscodex/pki/client-key.pem
```

See [Panel aliases](../deploy/README.md#panel-aliases) and [Critic alias](../deploy/README.md#critic-alias) for choosing the models. Without `OPENAI_COMPAT_HOST` the stack runs a very small model that only proves the software works; expect poor scores from it.

Run the second profile, `ssdf-to-sp800-53r5`, the same way. It is the harder of the two, and a setup can do well on one and badly on the other.

### What to expect

The report is printed at the end and saved as `.test-output/eval/crosswalk/<profile>/<LABEL>/report.md`. These are the project's own scores with the default settings and [these models](../test/eval/crosswalk/results/2026-12-20-typed-judges-and-held-out-pair.md#models), one run per profile:

| Line in the report | What it tells you | SP 800-171r3 | SSDF |
|---|---|---|---|
| **Labelled precision**, the percentage | Of the mappings it accepted, how many are right | 92% | 89% |
| **Labelled precision**, the first number | How many right mappings it found | 92 | 16 |
| **Label coverage** | How many accepted mappings have a known answer. The two lines above ignore the rest. | 100% | 95% |
| **Reachable**, Base | Known references that reached the models at all | 25 of 28 | 22 of 36 |
| **Found**, Base | Known references it ended up accepting | 25 of 28 | 11 of 36 |

Read your own scores like this:

| Result | Meaning |
|---|---|
| Precision at least 80%, and a similar number of right mappings to ours | **In the expected range.** |
| Precision at least 80%, and clearly more right mappings than ours on both profiles | **Better than our setup.** Repeat the run before relying on it. |
| Precision at least 80%, but far fewer right mappings | **Safe but incomplete.** What it accepts is good, and a person has more left to find. |
| Precision below 80% | **Below the project's bar.** Fix this before using the results. |

80% is the project's [goal](../README.md#goals), not a guarantee. Always read precision together with the number of right mappings: a setup that accepts three mappings and gets them all right scores 100%.

### Allow for normal variation

Two runs of the same setup differ. In four repeats of the critic over the same 40 SSDF pairs, it kept between 14 and 17 right mappings, at 81% to 84% precision. Treat a difference of that size between two of your runs as noise.

- Run each setup at least twice before you compare. Add `NO_CACHE=1` and a new `LABEL`; without it, the second run reuses the first run's answers and always agrees with it.
- Change one thing at a time, and keep the model server's own settings the same throughout. Changing the quantization or inference settings can change the answers under the same model name.
- To compare two runs side by side, add `BASELINE=<path to the earlier report.json>`.

### If the scores are low

| What you see | Likely cause | Try |
|---|---|---|
| Reachable is well below ours | The right pairs never reach the models. This is retrieval, so changing the panel or critic cannot help. | A stronger embedding model, or more candidates per control (more calls) |
| Reachable is fine, Found is low | The panel or the critic turns down good pairs | Export with `--include-vetoed` (below) and read the critic's reasons. If good pairs are there, try another critic; if not, look at the panel. |
| Precision is low | The panel or the critic accepts too much | A stronger critic with its reasoning on, and three different model families in the panel |
| Label coverage is below about 90% | Your models accepted pairs we never judged, so precision covers only part of the output | Judge the report's "Unlabelled rows" yourself; see [Labels](../test/eval/crosswalk/README.md#labels) |
| Failed or truncated tasks in `run status` | Calls are failing, not answering badly | [Troubleshooting](../deploy/README.md#troubleshooting-1) |

### Limits of the benchmark

- It covers ten source controls per profile, all from NIST catalogs. It is a check on your setup, not a measure of quality everywhere.
- The known answers come from two stronger AI models judging independently, not from people.
- Those answers used a description of "related" close to the one in the default critic prompt. If you change that prompt, a better critic can score lower here, so rely on the second check instead.

## 2. Check a sample of your own results

This takes a person who knows both standards, and works for any catalogs. Do all three parts: the first shows whether accepted mappings are right, and the other two show what was missed.

### Are the accepted mappings right?

Export the job, then draw 50 random rows. Taking the first 50 would only test the first few controls.

```sh
crosscodex crosswalk --job <job-id> --format csv --output crosswalk.csv
```

Save this as `sample.py`:

```python
import csv, random, sys

rows = list(csv.DictReader(open(sys.argv[1], encoding="utf-8-sig", newline="")))
hide = {"relationship", "confidence", "other_verdicts", "review"}
keep = [c for c in rows[0] if c not in hide]
out = csv.DictWriter(sys.stdout, ["correct"] + keep, extrasaction="ignore")
out.writeheader()
for r in random.Random(1).sample(rows, min(50, len(rows))):
    out.writerow({"correct": "", **r})
```

```sh
python3 sample.py crosswalk.csv > sample.csv
```

The script leaves out the tool's verdict and confidence so they don't sway the reviewer. For each row, read both texts and fill in `correct` with yes or no: **would evidence that you meet the target requirement count toward the source requirement?** Being about the same topic is not enough.

Then count the yes answers:

| Right, out of 50 | Conclusion |
|---|---|
| 46 or more | Precision is very likely above 80% |
| 35 to 45 | Could be either side of 80%. Judge more rows if it matters. |
| 34 or fewer | Precision is very likely below 80%. Don't rely on these mappings without review. |

With 100 rows the cut-offs are 88 or more and 72 or fewer. If the job has fewer than 50 mappings, judge them all.

Rows the tool typed `COMPLEMENTS` mean "these belong together", not "one covers the other", so they can fail this question and still be useful. If you get many no answers, look those rows up in `crosswalk.csv` and count that type separately.

### What did the critic turn down?

Vetoed pairs are left out of the crosswalk but are kept with the critic's reason. Look at 20:

```sh
crosscodex results export <job-id> --stage analyzer --include-vetoed --format json --output all.json
jq -r '.mappings[] | select(.critique.vetoed) | [.sourceControlId, .targetControlId, .critique.reasons[0]] | @tsv' all.json | shuf -n 20
```

Expect some good mappings here: in our tests, between a fifth and two-fifths of vetoed pairs were right. If most of your 20 are right, the critic is too strict for your catalogs.

### What did it miss completely?

Pick ten source controls at random. **Before looking at the results**, write down the target requirements you would map each one to. Then compare your list with the crosswalk. For anything missing, check whether it was ever considered:

```sh
crosscodex results candidates <job-id> --control <control-id>
```

If it isn't listed, retrieval missed it. If it is, the panel or the critic turned it down. A control ID that is in neither catalog is an error, so a typo can't pass for a miss.

## When to check again

Repeat the benchmark after you change a model, its quantization or server settings, a prompt, or a threshold. After a change on the model server, also set a new `llm.model_revisions` label or use `NO_CACHE=1`, because the result cache can't see such changes.

Keep each `report.json`. It records the job, the hashes of the catalogs and known answers, and an identifier for each model deployment. It does not record model names, quantization or inference settings, so note those beside it if you need to show later what was tested.
