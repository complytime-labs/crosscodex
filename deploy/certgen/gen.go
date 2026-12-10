//go:build ignore

// Command gen generates and verifies the production TLS PKI for the compose
// deployment: the CA, one server certificate and key per TLS service (db, nats,
// litellm, praxis, crosscodexd, ingestion), each naming only that service, one
// client certificate (clientAuth only), and the in-toto attestation signing
// keypair. Written as PEM files with a fingerprint.
//
// Usage:
//
//	go run ./deploy/certgen/gen.go [--replace] <output-dir>
//	go run ./deploy/certgen/gen.go --verify <output-dir>
//	go run ./deploy/certgen/gen.go --issue-client <output-dir> <client-dir> <name> <org-unit>
//
// Without --verify, keeps a set that already verifies. A missing or empty
// <output-dir> gets a new set. An existing set that fails verification (it
// expires within a day, is corrupt or mixed, lacks a service, or is in the
// shared-server-key layout of earlier releases) is replaced only with
// --replace: a replacement mints a new CA, so client certificates issued from
// the old one stop working. Without --replace the run exits 1, says why the
// set fails and what a replacement loses, and changes nothing. A replacement
// keeps a valid attestation signing keypair, so cached results and earlier
// attestation bundles stay verifiable. The new set replaces the whole
// directory atomically (see testcerts.Ensure), so concurrent and interrupted
// runs never leave a mixed or partial set. <output-dir> must hold only this
// material: a file it does not manage fails the run, unchanged, with the
// file named.
//
// With --verify, checks everything Ensure requires to keep a set: the TLS
// chain, key/cert matches, each service's own serverAuth-only certificate
// naming only that service, no key shared between files, no shared
// server.pem, the fingerprint, at least a day of validity left, and a matching
// attestation keypair. Exits 1 with the reason and the fix otherwise.
//
// With --issue-client, issues <client-dir>/<name>.pem and <name>-key.pem, a
// clientAuth-only certificate with CN <name>, O CrossCodex and OU <org-unit>,
// from the CA of a set that verifies (see testcerts.IssueClient). A valid pair
// already there is kept; one it cannot keep is never overwritten.
package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/complytime-labs/crosscodex/internal/testcerts"
)

var loopback = []net.IP{net.IPv4(127, 0, 0, 1)}

// services are the TLS servers in the compose stack, with the names their
// clients dial. A certificate names only its own service, so one service's key
// cannot impersonate another. localhost and 127.0.0.1 appear only where a host
// process dials the service: the gateway (the CLI, curl) and praxis (the smoke
// test's direct probes of its published port). Adding or changing a name makes
// --verify reject older sets, so the next deploy:certs replaces them.
var services = []testcerts.ServiceIdentity{
	{Name: "db", DNSNames: []string{"db"}},
	{Name: "nats", DNSNames: []string{"nats"}},
	{Name: "litellm", DNSNames: []string{"litellm"}},
	{Name: "praxis", DNSNames: []string{"praxis", "localhost"}, IPs: loopback},
	{Name: "crosscodexd", DNSNames: []string{"crosscodexd", "localhost"}, IPs: loopback},
	{Name: "ingestion", DNSNames: []string{"ingestion"}},
}

// clientValidity is how long an --issue-client certificate is valid.
const clientValidity = 365 * 24 * time.Hour

func main() {
	opts := testcerts.EnsureOptions{
		Verify: testcerts.VerifyOptions{
			Services:           services,
			MinRemaining:       24 * time.Hour,
			RequireFingerprint: true,
			VerifyExtra:        testcerts.VerifyAttestationKeypair,
		},
		Generate: func() (*testcerts.PKI, error) {
			return testcerts.GenerateServices("CrossCodex", 3650*24*time.Hour, services)
		},
		ExtraFiles:   []string{testcerts.AttestationKeyFile, testcerts.AttestationPubFile},
		KeepExisting: true,
	}

	args := os.Args[1:]
	switch {
	case len(args) == 2 && args[0] == "--verify":
		if err := testcerts.VerifyDirWith(args[1], opts.Verify); err != nil {
			fmt.Fprintf(os.Stderr, "verify certs: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Certificates in %s are valid\n", args[1])
	case len(args) == 5 && args[0] == "--issue-client":
		issueClient(opts.Verify, args[1], args[2], args[3], args[4])
	case len(args) == 2 && args[0] == "--replace":
		opts.KeepExisting = false
		ensure(opts, args[1])
	case len(args) == 1 && !strings.HasPrefix(args[0], "-"):
		ensure(opts, args[0])
	default:
		fmt.Fprintf(os.Stderr, "usage: %s [--replace] <output-dir>\n       %s --verify <output-dir>\n       %s --issue-client <output-dir> <client-dir> <name> <org-unit>\n",
			os.Args[0], os.Args[0], os.Args[0])
		os.Exit(1)
	}
}

// ensure keeps or (re)generates the set in dir.
func ensure(opts testcerts.EnsureOptions, dir string) {
	// Read before Ensure replaces the set: whether the attestation keypair
	// survives a replacement (KeepOrWriteAttestationKeypair keeps a valid one).
	attestationErr := testcerts.VerifyAttestationKeypair(dir)
	opts.WriteExtra = testcerts.KeepOrWriteAttestationKeypair(dir)
	if !opts.KeepExisting {
		// A notice, not a gate: it tells the operator why the CA changes.
		if err := testcerts.VerifyDirWith(dir, opts.Verify); errors.Is(err, testcerts.ErrSharedServerKey) {
			fmt.Fprintf(os.Stderr, "NOTICE: replacing %s: %v\n", dir, err)
		}
	}

	generated, err := testcerts.Ensure(dir, opts)
	if errors.Is(err, testcerts.ErrReplaceRefused) {
		fmt.Fprintf(os.Stderr, "ensure certs: %v\n\n%s\n", err, replacementCost(dir, attestationErr))
		os.Exit(1)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "ensure certs: %v\n", err)
		os.Exit(1)
	}
	if !generated {
		fmt.Printf("Certificates in %s are valid; kept\n", dir)
		return
	}
	fmt.Printf("Certificates written to %s\n", dir)
}

// replacementCost says what replacing the set in dir loses and how to accept
// or avoid it. attestationErr is why its attestation keypair cannot be kept
// (nil when it can).
func replacementCost(dir string, attestationErr error) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Nothing was changed. Replacing the set mints a new CA, new service certificates and a new client certificate (%s/client.pem). "+
		"Every client certificate issued from the old CA, including reviewer certificates, then stops working and must be issued again.\n", dir)
	if attestationErr == nil {
		b.WriteString("The attestation signing keypair is valid and is kept, so cached results and earlier attestation bundles stay verifiable.\n")
	} else {
		fmt.Fprintf(&b, "The attestation signing keypair cannot be kept (%v), so a new one is generated: "+
			"cached analysis results signed with the old key are recomputed, and attestation bundles signed with it verify only against the old public key. "+
			"If %s/%s exists, copy it out of the directory first to keep verifying those bundles.\n",
			attestationErr, dir, testcerts.AttestationPubFile)
	}
	fmt.Fprintf(&b, "To accept, rerun with --replace (for the deploy tasks: REPLACE_PKI=1, e.g. task deploy:local REPLACE_PKI=1). "+
		"To avoid it, restore %s from a backup if it was damaged.", dir)
	return b.String()
}

// issueClient issues a client certificate from the CA of the set in dir.
func issueClient(verify testcerts.VerifyOptions, dir, clientDir, name, orgUnit string) {
	if err := testcerts.VerifyDirWith(dir, verify); err != nil {
		fmt.Fprintf(os.Stderr, "issue client certificate: %v\n", err)
		os.Exit(1)
	}
	issued, err := testcerts.IssueClient(dir, clientDir, testcerts.ClientIdentity{
		Name: name, Organization: "CrossCodex", OrgUnit: orgUnit, Valid: clientValidity,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
	if issued {
		fmt.Printf("Client certificate written to %s/%s.pem\n", clientDir, name)
		return
	}
	fmt.Printf("Client certificate %s/%s.pem is valid; kept\n", clientDir, name)
}
