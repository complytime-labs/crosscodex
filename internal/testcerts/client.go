package testcerts

import (
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	pkigen "github.com/complytime-labs/crosscodex/pkg/tlsconfig/pki"
)

// ClientIdentity is a client certificate IssueClient issues from an existing
// CA, for a person rather than a service (e.g. a reviewer of a trial stack).
type ClientIdentity struct {
	// Name is the certificate's common name and the file stem: the cert is
	// <Name>.pem and the key <Name>-key.pem. The same rules as a service name
	// apply, so "client" (the stack's own admin identity) is refused.
	Name string
	// Organization and OrgUnit are the subject's O and OU, which
	// auth.x509_mappings match on.
	Organization string
	OrgUnit      string
	// Valid is how long the certificate is valid from now.
	Valid time.Duration
}

// ErrClientConflict reports that IssueClient found a certificate or key for
// the identity that it cannot keep. It never overwrites one.
var ErrClientConflict = errors.New("client certificate files already exist and cannot be kept")

// IssueClient makes outDir hold a clientAuth-only certificate and key for id,
// signed by the CA in caDir (ca.pem, ca-key.pem), and reports whether it
// issued one. A pair already there that chains to that CA, matches its key,
// names exactly id's subject and is valid for at least another day is kept.
// Anything else under those names (one file of the pair, a certificate from
// another CA or for another subject, an expiring one) fails with
// ErrClientConflict and is left as it is. outDir must not be caDir: a
// generated cert dir holds only the generated set (see ErrForeignFiles).
// outDir is created with mode 0700; the key is written 0600.
func IssueClient(caDir, outDir string, id ClientIdentity) (bool, error) {
	if slices.Contains(reservedServiceNames, id.Name) {
		return false, fmt.Errorf("issue client certificate: name %q is reserved: the generated set already uses it (client is the stack's own admin identity), so a certificate under that name could be mapped to its roles; choose another name", id.Name)
	}
	if err := validateServiceName(id.Name); err != nil {
		return false, fmt.Errorf("issue client certificate: %w", err)
	}
	absCA, err := filepath.Abs(caDir)
	if err != nil {
		return false, fmt.Errorf("issue client certificate: resolve %s: %w", caDir, err)
	}
	absOut, err := filepath.Abs(outDir)
	if err != nil {
		return false, fmt.Errorf("issue client certificate: resolve %s: %w", outDir, err)
	}
	if absCA == absOut {
		return false, fmt.Errorf("issue client certificate: %s is the CA's directory, which must hold only the generated set; write client certificates to a sibling directory", outDir)
	}

	caCert, err := readCert(caDir, "ca.pem")
	if err != nil {
		return false, fmt.Errorf("issue client certificate: %w", err)
	}
	if !caCert.IsCA {
		return false, fmt.Errorf("issue client certificate: %s/ca.pem is not a CA certificate", caDir)
	}
	if err := checkValidity("ca.pem", caCert, time.Now(), 0); err != nil {
		return false, fmt.Errorf("issue client certificate: %w", err)
	}
	if err := checkKeyMatches(caDir, "ca-key.pem", "ca.pem", caCert); err != nil {
		return false, fmt.Errorf("issue client certificate: %w", err)
	}

	certName, keyName := id.Name+".pem", id.Name+"-key.pem"
	certExists, err := exists(filepath.Join(outDir, certName))
	if err != nil {
		return false, err
	}
	keyExists, err := exists(filepath.Join(outDir, keyName))
	if err != nil {
		return false, err
	}
	if certExists || keyExists {
		if err := verifyClient(outDir, certName, keyName, caCert, id); err != nil {
			return false, fmt.Errorf("%w: %s/%s or %s: %w. Nothing was changed. To issue a new certificate, remove both files and rerun",
				ErrClientConflict, outDir, certName, keyName, err)
		}
		return false, nil
	}

	caKey, err := os.ReadFile(filepath.Join(caDir, "ca-key.pem"))
	if err != nil {
		return false, fmt.Errorf("issue client certificate: read ca-key.pem: %w", err)
	}
	leaf, err := pkigen.GenerateCert(&pkigen.CertKeyPair{Cert: caCert, KeyPEM: caKey},
		pkigen.WithOrganization(id.Organization),
		pkigen.WithOrgUnit(id.OrgUnit),
		pkigen.WithValidDuration(id.Valid),
		pkigen.WithDNSNames(id.Name), // GenerateCert takes the CN from the first DNS name
		pkigen.WithIPs(),
		pkigen.WithExtKeyUsage(x509.ExtKeyUsageClientAuth),
	)
	if err != nil {
		return false, fmt.Errorf("issue client certificate for %q: %w", id.Name, err)
	}
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return false, fmt.Errorf("issue client certificate: create %s: %w", outDir, err)
	}
	if err := writeNew(filepath.Join(outDir, keyName), leaf.KeyPEM, 0o600); err != nil {
		return false, err
	}
	if err := writeNew(filepath.Join(outDir, certName), leaf.CertPEM, 0o644); err != nil {
		return false, errors.Join(err, os.Remove(filepath.Join(outDir, keyName)))
	}
	return true, nil
}

// verifyClient checks an existing pair is one IssueClient would keep.
func verifyClient(dir, certName, keyName string, caCert *x509.Certificate, id ClientIdentity) error {
	cert, err := readCert(dir, certName)
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	if _, err := cert.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return fmt.Errorf("%s does not chain to the current CA as a client certificate (was the CA regenerated?): %w", certName, err)
	}
	if err := checkValidity(certName, cert, time.Now(), 24*time.Hour); err != nil {
		return err
	}
	if cert.Subject.CommonName != id.Name ||
		!slices.Equal(cert.Subject.Organization, []string{id.Organization}) ||
		!slices.Equal(cert.Subject.OrganizationalUnit, []string{id.OrgUnit}) {
		return fmt.Errorf("%s names %q, not CN=%s, O=%s, OU=%s", certName, cert.Subject.String(), id.Name, id.Organization, id.OrgUnit)
	}
	return checkKeyMatches(dir, keyName, certName, cert)
}

func exists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat %s: %w", path, err)
	}
	return true, nil
}

// writeNew creates path with data, failing if it already exists.
func writeNew(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	if _, err := f.Write(data); err != nil {
		return errors.Join(fmt.Errorf("write %s: %w", path, err), f.Close(), os.Remove(path))
	}
	if err := f.Sync(); err != nil {
		return errors.Join(fmt.Errorf("sync %s: %w", path, err), f.Close(), os.Remove(path))
	}
	if err := f.Close(); err != nil {
		return errors.Join(fmt.Errorf("close %s: %w", path, err), os.Remove(path))
	}
	return nil
}
