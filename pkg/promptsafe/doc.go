// Package promptsafe hardens untrusted text before it reaches a prompt, a
// terminal or a stored result.
//
// Catalog names, control statements, titles and document text come from
// outside the trust boundary and can carry terminal escapes, bidi overrides,
// invisible tag characters, look-alike brackets and attempts to close the
// tag a prompt wraps them in. The package offers three levels:
//   - Display makes text safe to show as one line in a terminal or log; it
//     shows the text as stored, without normalizing it;
//   - Value and Text additionally apply NFKC normalization and
//     entity-escape &, < and >, so the result cannot close a prompt tag;
//     Value bounds a short value in bytes, Text bounds long text in
//     characters;
//   - Clean makes text storable in PostgreSQL text and jsonb and caps it in
//     bytes; it does not touch control or format characters.
//
// Every function is total: any input, including invalid UTF-8, yields a
// valid result within its bound. The package has no I/O, so it carries no
// telemetry.
package promptsafe
