package testcerts_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/internal/testcerts"
)

// issueOther issues a certificate for name from the CA into a fresh directory
// and returns that directory, so specs can plant it under another identity's
// file names.
func issueOther(caDir, name string, id testcerts.ClientIdentity) string {
	dir := filepath.Join(GinkgoT().TempDir(), "other")
	id.Name = name
	_, err := testcerts.IssueClient(caDir, dir, id)
	Expect(err).NotTo(HaveOccurred())
	return dir
}

// copyFile copies src over dst.
func copyFile(src, dst string) {
	data, err := os.ReadFile(src)
	Expect(err).NotTo(HaveOccurred())
	Expect(os.WriteFile(dst, data, 0o600)).To(Succeed())
}

// selfSignedCACert returns a PEM CA certificate with the given validity window.
func selfSignedCACert(notBefore, notAfter time.Time) []byte {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "expired test CA"},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	Expect(err).NotTo(HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

var _ = Describe("IssueClient", func() {
	var caDir, outDir string
	var id testcerts.ClientIdentity

	BeforeEach(func() {
		parent := GinkgoT().TempDir()
		caDir = filepath.Join(parent, "pki")
		outDir = filepath.Join(parent, "clients")
		_, err := testcerts.Ensure(caDir, strictEnsure)
		Expect(err).NotTo(HaveOccurred())
		id = testcerts.ClientIdentity{Name: "alice", Organization: "CrossCodex", OrgUnit: "reviewer", Valid: 24 * time.Hour * 30}
	})

	It("issues a clientAuth-only certificate from the CA naming the identity, with an owner-only key and directory", func() {
		issued, err := testcerts.IssueClient(caDir, outDir, id)
		Expect(err).NotTo(HaveOccurred())
		Expect(issued).To(BeTrue())

		cert := readCertFile(outDir, "alice.pem")
		Expect(cert.Subject.CommonName).To(Equal("alice"))
		Expect(cert.Subject.Organization).To(Equal([]string{"CrossCodex"}))
		Expect(cert.Subject.OrganizationalUnit).To(Equal([]string{"reviewer"}))
		Expect(cert.ExtKeyUsage).To(Equal([]x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}))
		pool := x509.NewCertPool()
		pool.AddCert(readCertFile(caDir, "ca.pem"))
		_, err = cert.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
		Expect(err).NotTo(HaveOccurred())

		key, err := os.Stat(filepath.Join(outDir, "alice-key.pem"))
		Expect(err).NotTo(HaveOccurred())
		Expect(key.Mode().Perm()).To(Equal(os.FileMode(0o600)))
		dir, err := os.Stat(outDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(dir.Mode().Perm()).To(Equal(os.FileMode(0o700)))
	})

	It("keeps a valid certificate it issued earlier, byte for byte", func() {
		_, err := testcerts.IssueClient(caDir, outDir, id)
		Expect(err).NotTo(HaveOccurred())
		before := snapshotDir(outDir)

		issued, err := testcerts.IssueClient(caDir, outDir, id)
		Expect(err).NotTo(HaveOccurred())
		Expect(issued).To(BeFalse())
		Expect(snapshotDir(outDir)).To(Equal(before))
	})

	DescribeTable("refuses to overwrite an existing certificate or key it cannot keep, and changes nothing",
		func(prepare func()) {
			_, err := testcerts.IssueClient(caDir, outDir, id)
			Expect(err).NotTo(HaveOccurred())
			prepare()
			before := snapshotDir(outDir)

			issued, err := testcerts.IssueClient(caDir, outDir, id)

			Expect(err).To(MatchError(testcerts.ErrClientConflict))
			Expect(err.Error()).To(And(ContainSubstring("alice.pem"), ContainSubstring("remove")))
			Expect(issued).To(BeFalse())
			Expect(snapshotDir(outDir)).To(Equal(before))
		},
		Entry("a certificate from a CA that has since been replaced", func() {
			Expect(os.RemoveAll(caDir)).To(Succeed())
			_, err := testcerts.Ensure(caDir, strictEnsure)
			Expect(err).NotTo(HaveOccurred())
		}),
		Entry("a key without its certificate", func() {
			Expect(os.Remove(filepath.Join(outDir, "alice.pem"))).To(Succeed())
		}),
		Entry("a certificate for another organizational unit", func() {
			id.OrgUnit = "auditor"
		}),
		Entry("a certificate for another organization", func() {
			id.Organization = "Elsewhere"
		}),
		Entry("a certificate for another common name", func() {
			other := issueOther(caDir, "bob", id)
			copyFile(filepath.Join(other, "bob.pem"), filepath.Join(outDir, "alice.pem"))
			copyFile(filepath.Join(other, "bob-key.pem"), filepath.Join(outDir, "alice-key.pem"))
		}),
		Entry("a certificate with less than a day left", func() {
			Expect(os.Remove(filepath.Join(outDir, "alice.pem"))).To(Succeed())
			Expect(os.Remove(filepath.Join(outDir, "alice-key.pem"))).To(Succeed())
			short := id
			short.Valid = time.Hour
			_, err := testcerts.IssueClient(caDir, outDir, short)
			Expect(err).NotTo(HaveOccurred())
		}),
		Entry("a key that does not belong to the certificate", func() {
			other := issueOther(caDir, "bob", id)
			copyFile(filepath.Join(other, "bob-key.pem"), filepath.Join(outDir, "alice-key.pem"))
		}),
	)

	DescribeTable("refuses a name that is not a plain lowercase ID or that the stack already uses, writing nothing",
		func(name, want string) {
			id.Name = name

			_, err := testcerts.IssueClient(caDir, outDir, id)

			Expect(err).To(MatchError(ContainSubstring(want)))
			Expect(outDir).NotTo(BeADirectory())
		},
		Entry("the admin client's name", "client", "reserved"),
		Entry("an upper-case name", "Alice", "invalid"),
		Entry("a path", "../alice", "invalid"),
		Entry("an empty name", "", "invalid"),
	)

	It("refuses to write into the CA's own directory, which must hold only the generated set", func() {
		before := snapshotDir(caDir)

		_, err := testcerts.IssueClient(caDir, caDir, id)

		Expect(err).To(MatchError(ContainSubstring("sibling directory")))
		Expect(snapshotDir(caDir)).To(Equal(before))
	})

	It("refuses a CA whose key does not match its certificate, writing nothing", func() {
		Expect(os.RemoveAll(caDir)).To(Succeed())
		p, err := testcerts.Generate()
		Expect(err).NotTo(HaveOccurred())
		other, err := testcerts.Generate()
		Expect(err).NotTo(HaveOccurred())
		p.CAKey = other.CAKey
		writeSet(p, caDir)

		_, err = testcerts.IssueClient(caDir, outDir, id)

		Expect(err).To(MatchError(ContainSubstring("ca-key.pem does not match ca.pem")))
		Expect(outDir).NotTo(BeADirectory())
	})

	DescribeTable("refuses a CA certificate it cannot sign from, writing nothing",
		func(replaceCA func() []byte, want string) {
			Expect(os.WriteFile(filepath.Join(caDir, "ca.pem"), replaceCA(), 0o644)).To(Succeed())
			before := snapshotDir(caDir)

			issued, err := testcerts.IssueClient(caDir, outDir, id)

			Expect(err).To(MatchError(ContainSubstring(want)))
			Expect(issued).To(BeFalse())
			Expect(outDir).NotTo(BeADirectory())
			Expect(snapshotDir(caDir)).To(Equal(before))
		},
		Entry("a ca.pem that is a leaf certificate", func() []byte {
			p, err := testcerts.Generate()
			Expect(err).NotTo(HaveOccurred())
			return p.ClientCert
		}, "ca.pem is not a CA certificate"),
		Entry("an expired ca.pem", func() []byte {
			return selfSignedCACert(time.Now().Add(-48*time.Hour), time.Now().Add(-24*time.Hour))
		}, "ca.pem: certificate not valid at current time"),
	)
})
