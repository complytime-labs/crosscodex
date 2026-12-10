// Package callersafe lets a backend attach to an error a message it vouches
// is safe to return to the caller, separate from the cause it wraps.
//
// The gateway is the public boundary and withholds the text of every error
// whose code the caller cannot act on (Unavailable, DeadlineExceeded,
// Aborted, Internal, ...), because such text can carry driver messages,
// internal addresses or document content (CWE-209). That also withholds
// advice the caller could act on. A backend that has such advice wraps its
// cause with Wrap; the gateway's publicError reads it back with Message,
// returns that message with an error reference, and logs the full error.
//
// Trust model: the marker is a Go type, not anything on the wire. Only code
// linked into the process that applies the policy can attach it, so only
// in-process backends (in crosscodexd, the catalog service the gateway
// calls directly) can vouch. An error that crossed a Connect hop, from a
// split-role backend or from the untrusted ingestion service, arrives as
// code and text only, without the marker, and is withheld as before: the
// mechanism fails closed. A backend that put untrusted text into a message
// would leak it, exactly as it would by putting it in the message of a
// pass-through code such as InvalidArgument; Wrap's contract forbids both.
// Message also refuses a message that is not one printable line within
// MaxMessageBytes.
//
// The package has no I/O, so it carries no telemetry.
package callersafe
