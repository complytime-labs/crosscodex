# Gemara (Unstructured Text) E2E Test - TODO

## Status

**NOT IMPLEMENTED** - Gemara import is not implemented in the service layer. The core has no structurer: unstructured text is structured by crosscodex-ingestion, and a Gemara path would import its output.

`ParseCatalog` (`internal/catalog/service.go`) rejects any document that is not
an OSCAL JSON catalog, including one declared as `CATALOG_FORMAT_GEMARA`, with
`InvalidArgument` "unsupported catalog format" (built by `unsupportedFormatError`).

## Test Fixture

- **Location**: `cmd/crosscodexd/testdata/gemara/e2e-minimal-unstructured.txt`
- **Format**: Plain text with section headers and control descriptions
- **Expected Controls**: 4 (AC-1, AC-2, AC-3, AT-1)

## When Gemara Support is Implemented

Create `test/e2e/ingest-gemara.venom.yml` following the pattern in `ingest-to-age.venom.yml`:

### Test Cases

1. **Submit Gemara catalog**
   - Base64 encode the fixture
   - POST to SubmitDocument with `catalogFormat: CATALOG_FORMAT_GEMARA`
   - Assert: catalogId returned

2. **Verify format persisted**
   - Query: `SELECT format FROM catalogs WHERE name='e2e-gemara'`
   - Assert: format = "gemara"

3. **Verify controls extracted**
   - Query: `SELECT count(*) FROM controls WHERE catalog_id IN (...)`
   - Assert: count = 4

4. **Verify catalog name extraction**
   - If the imported output carries a title, verify name field populated from content
   - Otherwise, verify provided catalog_name used

## Implementation Checklist

- [ ] Route unstructured text through crosscodex-ingestion (the core has no structurer)
- [ ] Wire the Gemara import into ParseCatalog service layer
- [ ] Create `ingest-gemara.venom.yml` test suite
- [ ] Run test and verify all assertions pass
- [ ] Document any Gemara-specific behavior or limitations
