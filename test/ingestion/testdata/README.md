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
machine-readable release. The suite checks that the import carries exactly the oracle's IDs. The four PDF and oracle files are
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

### Expectations that follow the ingestion pin

The dropped entries, causes and content-loss verdict the suite expects describe the ingestion commit pinned in
`deploy/compose.ingestion.yaml` and must be rechecked when that pin changes. At the current pin,
`c811a27c0d236d744d35e732a1903b804d22950c` (schema 1.7), the `nist-sp800-53b-pdf` mapping reads all 54 oracle IDs
of the SP 800-53B excerpt. What it leaves out is three `furniture` entries (cause `page_furniture`) and one `row`
entry (cause `rejoin_header`): a second header row on page 1, which holds no control. Both causes are routine, so
the import's content-loss verdict is `not_reported`. No document in this suite now loses content, so the
`reported` verdict is covered only by the unit specs.

Up to pin `ad7b65f463207459a6a4b0baa1b118eafe2972d2` the mapping dropped the PM-1 to PM-27 table whole, and a
`nist-sp800-53b-mapping-excerpt.lost-ids.json` file here listed its 31 IDs. That file is removed. The captured
output of that pin, with the dropped table, stays in `internal/catalog/testdata/ingestion/` for the unit specs.
