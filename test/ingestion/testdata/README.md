# Ingestion end-to-end fixture

`nist-sp800-171r3-excerpt.pdf` is copied unchanged from crosscodex-ingestion
`tests/fixtures/documents/nist-sp800-171r3-excerpt.pdf` (last changed in
commit `fe7fcb52548687165c6f82255ba800afc684b301`). It is PDF pages 13-17 of
NIST SP 800-171 Rev. 3 (May 2024),
<https://nvlpubs.nist.gov/nistpubs/SpecialPublications/NIST.SP.800-171r3.pdf>,
retrieved 2026-11-19. US Government work, not subject to copyright in the US
(17 U.S.C. 105).

SHA-256: `61f5d194715293bb7debdc5d8efc8285ca9f9593a3e0abbba2799a231bbbb07b`

Its converted output is `internal/catalog/testdata/ingestion/nist-sp800-171r3-excerpt.json`;
crosscodex-ingestion structures it (schema 1.4 or later) and crosscodex imports it by its source IDs, with no LLM.

## Document-mapping fixtures

Two PDFs the suite imports through a document mapping, each with an oracle taken from the publisher's own
machine-readable release. The suite checks that the import carries exactly the oracle's IDs, less the IDs an entry lists as known not to
be read. The four PDF and oracle files in the table are
copied unchanged from crosscodex-ingestion commit `c5c2b57051b760d318ffd5983bcdf87dccfa98d2`; its
`tests/fixtures/documents/NOTICE` and `tests/fixtures/layout/PROVENANCE.md` say how they were made.

| File | Copied from (crosscodex-ingestion) | Imported with | SHA-256 |
| --- | --- | --- | --- |
| `nist-sp800-53b-mapping-excerpt.pdf` | `tests/fixtures/documents/nist-sp800-53b-mapping-excerpt.pdf` | `nist-sp800-53b-pdf` | `c161fa1b748650dc85bfe028e8788c765a375f6cb2acda42309964a52c406cf0` |
| `nist-sp800-53b-mapping-excerpt.oracle.json` | `tests/fixtures/layout/nist-sp800-53b-mapping-excerpt/oracle.json` | | `ab9eb18231ea2846d7a197f566b2a37d4b4cc9f1f8b87e421d98bba50f8f0521` |
| `owasp-asvs-5.0.0-mapping-excerpt.pdf` | `tests/fixtures/documents/owasp-asvs-5.0.0-mapping-excerpt.pdf` | `owasp-asvs-5.0.0-pdf` | `cdbdb77307a54b291ddda67c98ecd6e2bc3d8ea6942e542131de413f6c077ff6` |
| `owasp-asvs-5.0.0-mapping-excerpt.oracle.json` | `tests/fixtures/layout/owasp-asvs-5.0.0-mapping-excerpt/oracle.json` | | `fb74ea974ed765d8557f9d7077d4e7fdb161634f9924211fd817bcdc9c0152f8` |

**NIST SP 800-53B.** The PDF is pages 50-52 (families PL and PM) of NIST SP 800-53B, "Control Baselines for
Information Systems and Organizations" (October 2020),
<https://nvlpubs.nist.gov/nistpubs/SpecialPublications/NIST.SP.800-53B.pdf> (source SHA-256
`8a9dae903c2e4924d7b67c246faa32757d15f9731abb85922fad63f9ea0e02fa`), retrieved 2026-11-26. The oracle lists the 54
controls and enhancements of those families from NIST's
<https://csrc.nist.gov/files/pubs/sp/800/53/b/upd1/final/docs/sp800-53b-control-baselines.xlsx>. Both are US
Government works, not subject to copyright in the US (17 U.S.C. 105).

**OWASP ASVS 5.0.0.** The PDF is pages 33-38 (chapter V3) of the OWASP Application Security Verification Standard
5.0.0 (May 2025), by the OWASP Foundation and the ASVS project contributors,
<https://github.com/OWASP/ASVS/releases/download/v5.0.0_release/OWASP_Application_Security_Verification_Standard_5.0.0_en.pdf>
(source SHA-256 `f3e9a2f1098bc4af594578acb404121af69e3964aa4d90abd4b00607218d30c6`). The oracle lists chapter V3's
39 sections and requirements from the same release's JSON
(`OWASP_Application_Security_Verification_Standard_5.0.0_en.json`, SHA-256
`bcdbec214d70abcfad9284a31d4f9e5134305831d628aad3aa85d7e26626cb35`).

ASVS is licensed under the Creative Commons Attribution-ShareAlike 4.0 International licence (CC BY-SA 4.0),
<https://creativecommons.org/licenses/by-sa/4.0/>. The excerpt is a modified version (trimmed to those pages,
nothing else changed) and the oracle is derived from the release. Both ASVS files are shared here under CC BY-SA
4.0, not under this repository's Apache-2.0 licence.

### `nist-sp800-53b-loss-excerpt.pdf` and its oracle

Made for this repository (not copied), so the suite has one real document whose import loses content. The PDF is
pages 42, 43, 51 and 52 (families IA and PM) of the SP 800-53B PDF named above, the copy committed in
crosscodex-ingestion as `tests/fixtures/documents/nist-sp800-53b.pdf` (SHA-256
`8a9dae903c2e4924d7b67c246faa32757d15f9731abb85922fad63f9ea0e02fa`), trimmed with qpdf 11.8.0 and otherwise
unchanged:

```sh
qpdf --empty --pages nist-sp800-53b.pdf 42,43,51,52 -- nist-sp800-53b-loss-excerpt.pdf
```

qpdf writes a new document ID on each run, so a rebuilt excerpt has the same pages but another SHA-256. The oracle
lists the 107 controls and enhancements of families IA and PM from NIST's baselines xlsx named above (SHA-256
`0b6c2bfe0ffc9f3a7af9a5bad9375cf1b7ac5fb19402109a5bb41e3bba950335`), written by crosscodex-ingestion's
`tests/fixtures/layout/capture/make_oracle.py sp800-53b <xlsx> <oracle> IA PM` at commit
`c811a27c0d236d744d35e732a1903b804d22950c`. Both are US Government works (17 U.S.C. 105).

| File | SHA-256 |
| --- | --- |
| `nist-sp800-53b-loss-excerpt.pdf` | `8be117ddefab0fbc450df6115c4b71c2dc8e15d44a0277638b4001cb1c1a0210` |
| `nist-sp800-53b-loss-excerpt.oracle.json` | `31e00fa8c123a50317f120c43bd599a585777346996a2941098cfaa5b39dbabd` |

The converter places the ID of IA-2(6) outside the ID column, so the mapping cannot read that row. The import
carries the other 106 IDs, lists the row with the cause `unreadable`, and has the content-loss verdict `reported`.

### Expectations that follow the ingestion version

The dropped entries, causes and content-loss verdict the suite expects describe one ingestion build and must be
rechecked when the ingestion the suite runs changes (the release `deploy/compose.ingestion.yaml` names, or
`CROSSCODEX_INGESTION_SOURCE`). They were last checked against the published
ingestion release `v0.0.1` (commit `f5ee20e5ed221d6ea5c39c37d18cb7462c96d3cc`, schema 1.8). There the `nist-sp800-53b-pdf` mapping reads all 54 oracle IDs
of the SP 800-53B excerpt. What it leaves out is three `furniture` entries (cause `page_furniture`) and one `row`
entry (cause `rejoin_header`): a second header row on page 1, which holds no control. Both causes are routine, so
the import's content-loss verdict is `not_reported`. The loss excerpt above leaves out the same kinds of entry (four `furniture`, one `rejoin_header` row) and one
`unreadable` row, IA-2(6).

Up to ingestion commit `ad7b65f463207459a6a4b0baa1b118eafe2972d2` the mapping dropped the PM-1 to PM-27 table whole, and a
`nist-sp800-53b-mapping-excerpt.lost-ids.json` file here listed its 31 IDs. That file is removed. The captured
output of that commit, with the dropped table, stays in `internal/catalog/testdata/ingestion/` for the unit specs.
