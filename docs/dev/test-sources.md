# Sources of Test Material

Catalogs, PDFs and HTML that evals, smoke runs and exploration use but the repo does not ship. They live in gitignored directories (`catalogs/*.json`, `.test-output/`), so this file is the only record of where they came from. Trimmed excerpts that are shipped (`pkg/oscal/testdata/tree/`) are documented in [that directory's README](../../pkg/oscal/testdata/tree/README.md); it holds their per-excerpt detail and URLs, which are not repeated here.

All rows were verified on 2026-11-11 by downloading the listed URL into an empty scratch directory and comparing SHA-256 with the local copy. The SHA-256 column is of the copy used by the runs. "Retrieved" is when the local copy was fetched: for `sweep/` the time in `sweep/FETCHED_AT`, otherwise the file's mtime (labelled `mtime`). "Version" is the catalog's `metadata.version` unless the row says otherwise.

GitHub URLs are pinned to the commit that last changed the file as of 2026-11-11 (`raw.githubusercontent.com/<repo>/<commit>/<path>`); each pinned URL was downloaded and its SHA-256 matches the recorded one. No row needed to fall back to `main`.

"Why not shipped": none of these documents is a trimmed fixture; the entry gives the file size and the licence of the hosting repository as reported by the GitHub API on 2026-11-11, or "licence not checked". The licence is that of the repository, not a statement about the document, and no redistribution decision was made from it.

## Eval inputs: `catalogs/`

Fetched by `task fetch:oscal-docs` (`scripts/fetch-oscal-docs.sh`, list in [`catalogs/oscal-sources.yaml`](../../catalogs/oscal-sources.yaml), which fetches from `main`, so a re-fetch may differ from the pinned URLs and hashes below); `test/eval/crosswalk/profiles/*.yaml` name them as `catalogs/<file>`. Hosting repo licence: usnistgov/oscal-content reports `NOASSERTION` (see its `LICENSE.md`), so the licence is not established.

| Local path | Pinned URL | Version | Retrieved (mtime) | SHA-256 | Why not shipped |
| --- | --- | --- | --- | --- | --- |
| `catalogs/NIST_SP-800-53_rev5_catalog.json` | <https://raw.githubusercontent.com/usnistgov/oscal-content/5006f18c8047643eaa70e35dd0d20a58bcc41856/nist.gov/SP800-53/rev5/json/NIST_SP-800-53_rev5_catalog.json> | 5.2.0 (SP 800-53 Rev 5.2.0) | 2026-10-30 | `64ca6b4161de51ab6af098a7d101d326f14c95e1abf721396cd8a049e8115eeb` | full document, 10.4 MB; licence not established |
| `catalogs/NIST_SP800-171_rev3_catalog.json` | <https://raw.githubusercontent.com/usnistgov/oscal-content/5006f18c8047643eaa70e35dd0d20a58bcc41856/nist.gov/SP800-171/rev3/json/NIST_SP800-171_rev3_catalog.json> | 1.1.0 (SP 800-171 Rev 3) | 2026-10-30 | `fd68bad4c1fee98dd1b2511884b585fb1f14265d4c5693d0492a25dd66e73dde` | full document, 0.9 MB; licence not established |
| `catalogs/NIST_CSF_v2.0_catalog.json` | <https://raw.githubusercontent.com/usnistgov/oscal-content/5006f18c8047643eaa70e35dd0d20a58bcc41856/nist.gov/CSF/v2.0/json/NIST_CSF_v2.0_catalog.json> | 1.2.1 (CSF 2.0) | 2026-10-30 | `0ac12904a4bcd877ec91be8e7ddc27278c88b0088c7db77d60ee24918e2563e2` | full document, 0.3 MB; licence not established |
| `catalogs/NIST_SP800-218_ver1_catalog.json` | <https://raw.githubusercontent.com/usnistgov/oscal-content/5006f18c8047643eaa70e35dd0d20a58bcc41856/nist.gov/SP800-218/ver1/json/NIST_SP800-218_ver1_catalog.json> | 1.0.0 (SSDF ver1) | 2026-11-08 | `fb864f27ccfe2c501737455180db91d8c05285a2ebb3fe1bdf1e193b06081634` | full document, 0.3 MB; licence not established |

## Exploration sources: `.test-output/explore/sources/`

| Local path (under `.test-output/explore/sources/`) | Canonical URL | Version | Retrieved | SHA-256 | Why not shipped | Upstream 2026-11-11 |
| --- | --- | --- | --- | --- | --- | --- |
| `asvs/asvs-5.0.0.pdf` | <https://github.com/OWASP/ASVS/releases/download/v5.0.0_release/OWASP_Application_Security_Verification_Standard_5.0.0_en.pdf> | OWASP ASVS 5.0.0 (tag `v5.0.0_release`) | 2026-11-08 (mtime) | `f3e9a2f1098bc4af594578acb404121af69e3964aa4d90abd4b00607218d30c6` | full document, 0.5 MB; repo licence CC-BY-SA-4.0 | matches |
| `asvs/release-5.0.0/OWASP_Application_Security_Verification_Standard_5.0.0_en.json` | <https://github.com/OWASP/ASVS/releases/download/v5.0.0_release/OWASP_Application_Security_Verification_Standard_5.0.0_en.json> | OWASP ASVS 5.0.0 (same release) | 2026-11-10 (mtime) | `bcdbec214d70abcfad9284a31d4f9e5134305831d628aad3aa85d7e26626cb35` | full document, 0.1 MB; repo licence CC-BY-SA-4.0 | matches |
| `cpg/cpg-2.0.pdf` | <https://www.cisa.gov/sites/default/files/2025-12/CPG_Report_2.0_508c.pdf> (landing page: <https://www.cisa.gov/resources-tools/resources/cpg-20-report>) | CISA Cross-Sector CPGs, Version 2.0 | 2026-11-08 (mtime) | `44ace92a275468d1946868855c44cb9d914ef0ce3d6656ebca5c9b9fa879f85e` | full document, 3.7 MB; licence not checked | matches |
| `cra/cra.html` | <https://eur-lex.europa.eu/legal-content/EN/TXT/HTML/?uri=OJ:L_202402847> (the `?uri=CELEX:32024R2847` form serves the same document) | Regulation (EU) 2024/2847 (Cyber Resilience Act), English OJ text; CELEX `32024R2847`; ELI `http://data.europa.eu/eli/reg/2024/2847/oj` | 2026-11-08 (mtime) | `e2d9d036896363bc55d17b47b4199d43c08dd3c3a4ad5b46b22e3f76ed6f93b0` | full document, 0.7 MB; licence not checked | text equal, bytes differ (see below) |
| `ism/ISM_catalog.json` | <https://raw.githubusercontent.com/AustralianCyberSecurityCentre/ism-oscal/v2026.09.4/ISM_catalog.json> | 2026.09.4 (release tag `v2026.09.4`) | 2026-11-08 (mtime) | `237ea09362b8449ed5c5ee85de4725a0468ee73d13af7cf61c26d4e6ac47f12d` | full document, 2.7 MB; licence not checked (repo reports no licence file) | matches |
| `ism/ISM_E8_ML1-baseline-resolved-profile_catalog.json` | <https://raw.githubusercontent.com/AustralianCyberSecurityCentre/ism-oscal/v2026.09.4/ISM_E8_ML1-baseline-resolved-profile_catalog.json> | 2026.09.4 (release tag `v2026.09.4`) | 2026-11-08 (mtime) | `11ecf7897a2a50cc1a9986b79bbba33f1a0be2c1ca83b0fa99f7033c5f04a4c0` | full document, 0.15 MB; licence not checked (see above) | matches |

`cra.html`: the check is text equality, not byte equality. The EUR-Lex page served on 2026-11-11 (SHA-256 `804b06b29c4821b0cd4558206b60c949c60944723925716b7500f9e236bb51b9`) differs from the local copy by one tag: the local copy has an injected monitoring `<script>` where the new copy has a stylesheet `<link>`. With `<script>`, `<style>` and `<link>` elements removed, tags stripped, entities decoded and whitespace collapsed, both reduce to the same 347,795 characters. EUR-Lex wrapper markup is not stable, so expect a different hash on every re-download; the SHA-256 listed is of the copy used. Use the `OJ:`/`CELEX:` URL: the ELI URL (`https://eur-lex.europa.eu/eli/reg/2024/2847/oj/eng`) returned a different page (355,339 characters after the same reduction).

### Sweep catalogs: `sweep/<name>/catalog.json`

Nine OSCAL catalogs fetched together at `2026-11-10T22:18:12Z` (`sweep/FETCHED_AT`); `sweep/SHA256SUMS` holds the same sums as below. All match upstream on 2026-11-11. Hosting repo licences: ComplianceAsCode/oscal-content `Apache-2.0`; usnistgov/oscal-content `NOASSERTION` (licence not established); BSI-Bund/Stand-der-Technik-Bibliothek `CC-BY-SA-4.0`.

| `sweep/` dir | Pinned URL | Catalog | Version | SHA-256 | Why not shipped |
| --- | --- | --- | --- | --- | --- |
| `csf2` | <https://raw.githubusercontent.com/usnistgov/oscal-content/5006f18c8047643eaa70e35dd0d20a58bcc41856/nist.gov/CSF/v2.0/json/NIST_CSF_v2.0_catalog.json> | NIST CSF 2.0 | 1.2.1 | `0ac12904a4bcd877ec91be8e7ddc27278c88b0088c7db77d60ee24918e2563e2` | full document, 0.3 MB; licence not established |
| `ai-rmf` | <https://raw.githubusercontent.com/usnistgov/oscal-content/5006f18c8047643eaa70e35dd0d20a58bcc41856/nist.gov/AI100-1/ver1/json/NIST_AI-RMF_v1_catalog.json> | NIST AI RMF 1.0 | 1.0.0 | `09de09ecd15f861c4ec05aa192872dc2faafc3bef41c4bc57e19247e84f92545` | full document, 0.8 MB; licence not established |
| `sp800-172` | <https://raw.githubusercontent.com/usnistgov/oscal-content/5006f18c8047643eaa70e35dd0d20a58bcc41856/nist.gov/SP800-172/rev3/json/NIST_SP800-172_rev3_catalog.json> | NIST SP 800-172 Rev 3 | 1.0.1 | `694a5a3ea7bf1f78af112f5634af33fca9c22f6044c2bc824565876e5126e893` | full document, 1.0 MB; licence not established |
| `pcidss_4` | <https://raw.githubusercontent.com/ComplianceAsCode/oscal-content/a7721a0567087d7454a4ccaef6b7e40d8401a88c/catalogs/pcidss_4/catalog.json> | PCI DSS 4 | 1.0 | `c9d03b78609bbb883cd2ea8de19f48f6e8c824ef5436ce94d090efe72627568b` | full document, 0.2 MB; repo licence Apache-2.0 |
| `hipaa` | <https://raw.githubusercontent.com/ComplianceAsCode/oscal-content/a7721a0567087d7454a4ccaef6b7e40d8401a88c/catalogs/hipaa/catalog.json> | HIPAA | 1.0 | `6f9f40ba9451843b605451a457c15f8c010e85c5819e57c82105595a2c92c544` | full document, 0.05 MB; repo licence Apache-2.0 |
| `anssi` | <https://raw.githubusercontent.com/ComplianceAsCode/oscal-content/a7721a0567087d7454a4ccaef6b7e40d8401a88c/catalogs/anssi/catalog.json> | ANSSI | 1.0 | `153afebb9338f3c03d60686e91b3d90ef9bcd73b90981281e761470f8fb8972c` | full document, 0.05 MB; repo licence Apache-2.0 |
| `cis_rhel9` | <https://raw.githubusercontent.com/ComplianceAsCode/oscal-content/df2f241f6561594c5163cd2b3cbc8d4917dff5f7/catalogs/cis_rhel9/catalog.json> | CIS RHEL 9 | 1.0 | `51d3d77139a95592d11f475abcdac662c00113354cce5b20b9142d9a1205ca0c` | full document, 0.2 MB; repo licence Apache-2.0 |
| `bsi_app_4_4` | <https://raw.githubusercontent.com/ComplianceAsCode/oscal-content/a0b4e40513c78995d3cb8f8fc76f5c1f2764e558/catalogs/bsi_app_4_4/catalog.json> | BSI APP.4.4 | 1.0 | `fdfd7ab8631d515ca80107b25186553c466e04f9b12950377121dc0fe1b187ea` | full document, 0.03 MB; repo licence Apache-2.0 |
| `grundschutz` | <https://raw.githubusercontent.com/BSI-Bund/Stand-der-Technik-Bibliothek/10f3c22898a4b15eb95fa228d78654cff32208e4/control_layer/Grundschutz%2B%2B/Grundschutz%2B%2B-resolved_catalog.json> | "Anwenderkatalog Grundschutz++" | `metadata.version` is a timestamp, 2026-10-29T08:03:12Z | `592410c513691c18631402db3982dda6a4530dd6f2960868a6999017d311fa28` | full document, 5.4 MB; repo licence CC-BY-SA-4.0 |

## Shipped ingestion output: `internal/catalog/testdata/ingestion/`

Untrimmed crosscodex-ingestion output (schema 1.2) for two document excerpts that crosscodex-ingestion ships as its own fixtures; the converter version, inputs and their hashes are in [that directory's README](../../internal/catalog/testdata/ingestion/README.md). These 1.2 fixtures carry no element roles, so the import refuses them; they are kept as role-less refusal fixtures and content-hash pins.

| File | Canonical URL of the original | Version | Retrieved | SHA-256 of the fixture |
| --- | --- | --- | --- | --- |
| `nist-sp800-171r3-excerpt.json` | <https://nvlpubs.nist.gov/nistpubs/SpecialPublications/NIST.SP.800-171r3.pdf> | NIST SP 800-171 Rev. 3 (May 2024), PDF pages 13-17; converted 2026-11-24 | 2026-11-19 | `8c46190030db1fd57c126a363bda03b3a01f7b69e8fa59bf21f660f14da00751` |
| `eurlex-nis2-32022L2555.json` | <https://eur-lex.europa.eu/legal-content/EN/TXT/HTML/?uri=CELEX:32022L2555> | Directive (EU) 2022/2555 (NIS2), English OJ HTML, CELEX `32022L2555`, excerpt; converted 2026-11-24 | 2026-11-18 | `8d42c92842e44c9ee76560c77fbd83a705fb88e420dadefe522c1db1bf3f0060` |

### Structured-source excerpts (schema 1.3)

Trimmed crosscodex-ingestion (`d68ecb0`) output for two release files; trim rule and counts are in the README above. The release files themselves are not shipped.

| File | Canonical URL of the original | Version | Retrieved | Release SHA-256 | SHA-256 of the fixture | Licence |
| --- | --- | --- | --- | --- | --- | --- |
| `owasp-asvs-5.0.0-excerpt.json` | <https://github.com/OWASP/ASVS/releases/download/v5.0.0_release/OWASP_Application_Security_Verification_Standard_5.0.0_en.json> | ASVS 5.0.0, chapters V1 and V5 | 2026-11-25 (converted) | `bcdbec214d70abcfad9284a31d4f9e5134305831d628aad3aa85d7e26626cb35` | `b04c41c86467c72b67869b3df5414f4b011be3c85539cfe6edacafe403ab4654` | CC-BY-SA-4.0 |
| `nist-sp800-53r5-excerpt.json` | <https://csrc.nist.gov/files/pubs/sp/800/53/r5/upd1/final/docs/sp800-53r5-control-catalog.xlsx> | SP 800-53 Rev. 5 (update 1) control catalog, AC-1 to AC-3 | 2026-11-25 (converted) | `1777ed6f839bccd55516e6e703bfe75e3cf63efb2ec80bb9309ed960af2c9ea4` | `73e22a48c4de0aacf411b4777c70eb08b458ec77379061ade8c0e83a200baa39` | US Government work, not subject to copyright in the US (17 U.S.C. 105) |

### Ingestion 1.6 contract example

`contract-1.6-heading.json` is the first JSON block of crosscodex-ingestion `docs/usage/output-format.md` at commit `c5c2b57051b760d318ffd5983bcdf87dccfa98d2`, copied unchanged with the owner's approval (2026-11-28). File SHA-256 `28a1bfb479daeb281cecbe15d9a98f6a9a032c1a8249c7d09b04059da7a43ade`; content hash `28b29a6536598cf93736255a3a6b932df05b3a1638122359c1764e30a430a26d`. Coverage limit: no `metadata.source` of kind `document`. Extraction command and details are in the README above.

The `*-mapping-excerpt-1.6.json` files are the converted output of the two mapping PDFs below, captured unchanged from `task test:integration:ingestion` (crosscodex-ingestion `c5c2b57051b760d318ffd5983bcdf87dccfa98d2`; they differ between runs only in `metadata.processing_time_ms`). `nist-sp800-53b-mapping-excerpt-1.6.json` (mapping `nist-sp800-53b-pdf`, input SHA-256 `c161fa1b748650dc85bfe028e8788c765a375f6cb2acda42309964a52c406cf0`, file SHA-256 `39940eeec0fc3c3f7fd296f3d99b3e4db0027ce8e0948b8fc6d7880aaebfc86e`): `dropped` holds 3 `furniture`, 1 `row` and 1 `table`, warnings `mapping_rows_dropped`. `owasp-asvs-5.0.0-mapping-excerpt-1.6.json` (mapping `owasp-asvs-5.0.0-pdf`, input SHA-256 `cdbdb77307a54b291ddda67c98ecd6e2bc3d8ea6942e542131de413f6c077ff6`, file SHA-256 `c96242267fb5179be8abdf4377f15d98eaba6320f4bcad7e190c211fd6d2912b`): `dropped` holds 3 `row`, warnings `table_rejoined`; it is derived from OWASP ASVS and is CC BY-SA 4.0. Details in the README above.

## Shipped ingestion input: `test/ingestion/testdata/`

The files the ingestion end-to-end suite (`task test:integration:ingestion`) imports. `nist-sp800-171r3-excerpt.pdf` is the input of `nist-sp800-171r3-excerpt.json` above. The two `-mapping-excerpt` PDFs are imported through a document mapping and checked against their `.oracle.json`, the same nodes from the publisher's own release. The OWASP ASVS files are CC BY-SA 4.0, not Apache-2.0. Details in [that directory's README](../../test/ingestion/testdata/README.md).

| File | Canonical URL of the original | Version | Retrieved | SHA-256 of the fixture |
| --- | --- | --- | --- | --- |
| `nist-sp800-171r3-excerpt.pdf` | <https://nvlpubs.nist.gov/nistpubs/SpecialPublications/NIST.SP.800-171r3.pdf> | NIST SP 800-171 Rev. 3 (May 2024), PDF pages 13-17, copied unchanged from crosscodex-ingestion `tests/fixtures/documents/` | 2026-11-19 | `61f5d194715293bb7debdc5d8efc8285ca9f9593a3e0abbba2799a231bbbb07b` |
| `nist-sp800-53b-mapping-excerpt.pdf` | <https://nvlpubs.nist.gov/nistpubs/SpecialPublications/NIST.SP.800-53B.pdf> | NIST SP 800-53B (October 2020), PDF pages 50-52, copied unchanged from crosscodex-ingestion `tests/fixtures/documents/` at `c5c2b57` | 2026-11-26 | `c161fa1b748650dc85bfe028e8788c765a375f6cb2acda42309964a52c406cf0` |
| `nist-sp800-53b-mapping-excerpt.oracle.json` | <https://csrc.nist.gov/files/pubs/sp/800/53/b/upd1/final/docs/sp800-53b-control-baselines.xlsx> | Families PL and PM of the SP 800-53B baselines xlsx, copied unchanged from crosscodex-ingestion `tests/fixtures/layout/nist-sp800-53b-mapping-excerpt/oracle.json` at `c5c2b57` | 2026-11-27 | `ab9eb18231ea2846d7a197f566b2a37d4b4cc9f1f8b87e421d98bba50f8f0521` |
| `nist-sp800-53b-mapping-excerpt.lost-ids.json` | Written for this repository: the 31 `PM-` oracle IDs the `nist-sp800-53b-pdf` mapping does not read (equals the `PM-` members of `NIST53B_LOST_IDS` in crosscodex-ingestion `tests/fixtures/layout/mapping_expectations.py` at `c5c2b57051b760d318ffd5983bcdf87dccfa98d2`); revise when the ingestion pin changes | n/a | 2026-11-30 | `cc9c8b0997b920596c9a30e18b52d76d047eb819e276b157328521f8eb091da4` |
| `owasp-asvs-5.0.0-mapping-excerpt.pdf` | <https://github.com/OWASP/ASVS/releases/download/v5.0.0_release/OWASP_Application_Security_Verification_Standard_5.0.0_en.pdf> | OWASP ASVS 5.0.0 (May 2025), PDF pages 33-38, copied unchanged from crosscodex-ingestion `tests/fixtures/documents/` at `c5c2b57` | not recorded upstream; the source SHA-256 is in the directory's README | `cdbdb77307a54b291ddda67c98ecd6e2bc3d8ea6942e542131de413f6c077ff6` |
| `owasp-asvs-5.0.0-mapping-excerpt.oracle.json` | <https://github.com/OWASP/ASVS/releases/download/v5.0.0_release/OWASP_Application_Security_Verification_Standard_5.0.0_en.json> | Chapter V3 of the ASVS 5.0.0 JSON release, copied unchanged from crosscodex-ingestion `tests/fixtures/layout/owasp-asvs-5.0.0-mapping-excerpt/oracle.json` at `c5c2b57` | not recorded upstream; the source SHA-256 is in the directory's README | `fb74ea974ed765d8557f9d7077d4e7fdb161634f9924211fd817bcdc9c0152f8` |

## Adding a source

When you download material for a test, eval or smoke run, add its row here in the same change: canonical URL (a release or tag URL where the publisher has one, else a commit-pinned URL), version, retrieval date, SHA-256 of the file as used, why it is not shipped, and licence if you checked it. Verify the URL by re-downloading into an empty directory and comparing hashes. Keep the material out of git unless its licence permits redistribution and it is a trimmed fixture; trimmed fixtures go under `testdata/` with their origin recorded as in the [tree fixtures README](../../pkg/oscal/testdata/tree/README.md).
