package testcerts_test

import (
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/internal/testcerts"
	pkigen "github.com/complytime-labs/crosscodex/pkg/tlsconfig/pki"
)

// generateWith builds a PKI with the given generator options so specs can
// produce sets that differ from testcerts.Generate (short validity, other SANs).
func generateWith(opts ...pkigen.Option) *testcerts.PKI {
	bundle, err := pkigen.GenerateDevPKI(opts...)
	Expect(err).NotTo(HaveOccurred())
	return &testcerts.PKI{
		CACert:     bundle.CA.CertPEM,
		CAKey:      bundle.CA.KeyPEM,
		ServerCert: bundle.Server.CertPEM,
		ServerKey:  bundle.Server.KeyPEM,
		ClientCert: bundle.Client.CertPEM,
		ClientKey:  bundle.Client.KeyPEM,
	}
}

// writeSet writes p plus its fingerprint into dir.
func writeSet(p *testcerts.PKI, dir string) {
	Expect(p.WriteToDir(dir)).To(Succeed())
	Expect(testcerts.WriteFingerprint(dir)).To(Succeed())
}

// strictOptions is what the integration generator requires of testcerts.Generate output.
var strictOptions = testcerts.VerifyOptions{
	DNSNames:           []string{"localhost", "db", "nats"},
	IPs:                []net.IP{net.IPv4(127, 0, 0, 1)},
	MinRemaining:       24 * time.Hour,
	RequireFingerprint: true,
}

var _ = Describe("VerifyDirWith", func() {
	var dir string

	BeforeEach(func() {
		dir = filepath.Join(GinkgoT().TempDir(), "certs")
		p, err := testcerts.Generate()
		Expect(err).NotTo(HaveOccurred())
		writeSet(p, dir)
	})

	It("accepts a fresh set that meets every requirement", func() {
		Expect(testcerts.VerifyDirWith(dir, strictOptions)).To(Succeed())
	})

	It("accepts Generate output under GenerateRequirements, which name every compose service SAN", func() {
		req := testcerts.GenerateRequirements()
		Expect(req.DNSNames).To(ConsistOf("localhost", "db", "nats", "storage", "authn-proxy", "grpc"))
		Expect(req.MinRemaining).To(BeNumerically(">=", 24*time.Hour))
		Expect(req.RequireFingerprint).To(BeTrue())
		Expect(testcerts.VerifyDirWith(dir, req)).To(Succeed())
	})

	DescribeTable("rejects a stale or inconsistent set with an error naming the problem and the fix",
		func(damage func(dir string), opts testcerts.VerifyOptions, wantSubstr string) {
			damage(dir)
			err := testcerts.VerifyDirWith(dir, opts)
			Expect(err).To(MatchError(ContainSubstring(wantSubstr)))
			Expect(err).To(MatchError(ContainSubstring("regenerate")))
		},
		Entry("the server key belongs to another certificate", func(dir string) {
			other, err := testcerts.Generate()
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(filepath.Join(dir, "server-key.pem"), other.ServerKey, 0o600)).To(Succeed())
		}, testcerts.VerifyOptions{}, "server-key.pem does not match server.pem"),
		Entry("the client key belongs to another certificate", func(dir string) {
			other, err := testcerts.Generate()
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(filepath.Join(dir, "client-key.pem"), other.ClientKey, 0o600)).To(Succeed())
		}, testcerts.VerifyOptions{}, "client-key.pem does not match client.pem"),
		Entry("the CA key belongs to another CA", func(dir string) {
			other, err := testcerts.Generate()
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(filepath.Join(dir, "ca-key.pem"), other.CAKey, 0o600)).To(Succeed())
		}, testcerts.VerifyOptions{}, "ca-key.pem does not match ca.pem"),
		Entry("the server cert lacks required DNS names and IPs, all named at once", func(string) {},
			testcerts.VerifyOptions{
				DNSNames: []string{"localhost", "praxis", "litellm"},
				IPs:      []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
			}, `server.pem does not cover required SANs: "praxis", "litellm", "::1"`),
		Entry("a certificate expires within the required margin", func(dir string) {
			writeSet(generateWith(pkigen.WithValidDuration(time.Hour)), dir)
		}, testcerts.VerifyOptions{MinRemaining: 24 * time.Hour}, "expires within 24h0m0s"),
		Entry("the fingerprint is missing", func(dir string) {
			Expect(os.Remove(filepath.Join(dir, ".fingerprint"))).To(Succeed())
		}, testcerts.VerifyOptions{RequireFingerprint: true}, ".fingerprint"),
		Entry("the fingerprint does not match the PEM files", func(dir string) {
			Expect(os.WriteFile(filepath.Join(dir, ".fingerprint"), []byte("deadbeef\n"), 0o644)).To(Succeed())
		}, testcerts.VerifyOptions{RequireFingerprint: true}, ".fingerprint does not match"),
		Entry("a caller-owned file check fails", func(string) {},
			testcerts.VerifyOptions{VerifyExtra: func(string) error { return errors.New("attestation-key.pem: missing") }},
			"attestation-key.pem: missing"),
		Entry("the server cert also permits client authentication", func(dir string) { writeSet(generateWith(), dir) },
			testcerts.VerifyOptions{ServerAuthOnly: true},
			"server.pem permits client authentication (extended key usage clientAuth), so any service holding server-key.pem can connect to the others as a client; it must be serverAuth-only"),
		Entry("the server cert permits any extended key usage", func(dir string) {
			writeSet(generateWith(pkigen.WithExtKeyUsage(x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageAny)), dir)
		}, testcerts.VerifyOptions{ServerAuthOnly: true},
			"server.pem permits client authentication (extended key usage any)"),
		Entry("the server cert lists no extended key usage, which permits every use", func(dir string) {
			writeSet(generateWith(pkigen.WithExtKeyUsage()), dir)
		}, testcerts.VerifyOptions{ServerAuthOnly: true},
			"server.pem permits client authentication (no extended key usage, which permits every use)"),
		Entry("the server cert lists only an unrecognised extended key usage, so it does not assert serverAuth", resignServerWithUnknownEKU,
			testcerts.VerifyOptions{ServerAuthOnly: true}, "server.pem"),
	)

	It("accepts a serverAuth-only server cert under ServerAuthOnly while the client cert keeps clientAuth", func() {
		writeSet(generateWith(pkigen.WithExtKeyUsage(x509.ExtKeyUsageServerAuth)), dir)
		Expect(testcerts.VerifyDirWith(dir, testcerts.VerifyOptions{ServerAuthOnly: true, RequireFingerprint: true})).To(Succeed())
		Expect(readCertFile(dir, "server.pem").ExtKeyUsage).To(Equal([]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}))
		Expect(readCertFile(dir, "client.pem").ExtKeyUsage).To(Equal([]x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}))
	})

	It("accepts a dual-use server cert when ServerAuthOnly is not required", func() {
		writeSet(generateWith(), dir)
		Expect(readCertFile(dir, "server.pem").ExtKeyUsage).To(ContainElement(x509.ExtKeyUsageClientAuth))
		Expect(testcerts.VerifyDirWith(dir, testcerts.VerifyOptions{})).To(Succeed())
	})
})

// readCertFile parses the PEM certificate dir/name.
// resignServerWithUnknownEKU replaces dir/server.pem with a CA-signed cert for
// the same key whose only extended key usage is an OID Go does not recognise.
func resignServerWithUnknownEKU(dir string) {
	caCert := readCertFile(dir, "ca.pem")
	keyPEM, err := os.ReadFile(filepath.Join(dir, "ca-key.pem"))
	Expect(err).NotTo(HaveOccurred())
	block, _ := pem.Decode(keyPEM)
	Expect(block).NotTo(BeNil())
	caKey, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		caKey, err = x509.ParseECPrivateKey(block.Bytes)
	}
	Expect(err).NotTo(HaveOccurred())
	old := readCertFile(dir, "server.pem")
	ekuValue, err := asn1.Marshal([]asn1.ObjectIdentifier{{1, 3, 6, 1, 4, 1, 99999, 1}})
	Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber:    big.NewInt(4242),
		Subject:         old.Subject,
		NotBefore:       old.NotBefore,
		NotAfter:        old.NotAfter,
		KeyUsage:        old.KeyUsage,
		DNSNames:        old.DNSNames,
		IPAddresses:     old.IPAddresses,
		ExtraExtensions: []pkix.Extension{{Id: asn1.ObjectIdentifier{2, 5, 29, 37}, Value: ekuValue}},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, old.PublicKey, caKey)
	Expect(err).NotTo(HaveOccurred())
	Expect(os.WriteFile(filepath.Join(dir, "server.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)).To(Succeed())
	Expect(testcerts.WriteFingerprint(dir)).To(Succeed())
}

func readCertFile(dir, name string) *x509.Certificate {
	data, err := os.ReadFile(filepath.Join(dir, name))
	Expect(err).NotTo(HaveOccurred())
	return parseCert(data)
}

// ensureHelperDirEnv makes the suite binary run one Ensure against the named
// directory and exit (see TestTestCertsBDD), so specs can race real processes.
const ensureHelperDirEnv = "TESTCERTS_ENSURE_HELPER_DIR"

// strictEnsure regenerates with testcerts.Generate under strictOptions.
var strictEnsure = testcerts.EnsureOptions{Verify: strictOptions, Generate: testcerts.Generate}

// dirEntries lists the names in dir.
func dirEntries(dir string) []string {
	entries, err := os.ReadDir(dir)
	Expect(err).NotTo(HaveOccurred())
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// snapshotDir returns every file in dir by name (a subdirectory as nil), so
// specs can assert a set was not touched.
func snapshotDir(dir string) map[string][]byte {
	files := map[string][]byte{}
	for _, name := range dirEntries(dir) {
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil && info.IsDir() {
			files[name] = nil
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		Expect(err).NotTo(HaveOccurred())
		files[name] = data
	}
	return files
}

// storedFingerprint reads dir's .fingerprint, failing the spec if absent.
func storedFingerprint(dir string) string {
	fp, err := testcerts.ReadFingerprint(dir)
	Expect(err).NotTo(HaveOccurred())
	Expect(fp).NotTo(BeEmpty())
	return fp
}

var _ = Describe("Ensure", func() {
	var parent, dir string

	BeforeEach(func() {
		parent = GinkgoT().TempDir()
		dir = filepath.Join(parent, "nested", "certs")
	})

	It("generates a verifying set with a fingerprint, keeping the lock file outside the set", func() {
		generated, err := testcerts.Ensure(dir, strictEnsure)
		Expect(err).NotTo(HaveOccurred())
		Expect(generated).To(BeTrue())
		Expect(testcerts.VerifyDirWith(dir, strictOptions)).To(Succeed())
		Expect(dirEntries(dir)).To(ConsistOf(
			"ca.pem", "ca-key.pem", "server.pem", "server-key.pem", "client.pem", "client-key.pem", ".fingerprint"))
		Expect(dirEntries(filepath.Dir(dir))).To(ConsistOf("certs", ".certs.lock"))
	})

	It("leaves a valid set untouched", func() {
		_, err := testcerts.Ensure(dir, strictEnsure)
		Expect(err).NotTo(HaveOccurred())
		before := storedFingerprint(dir)

		generated, err := testcerts.Ensure(dir, strictEnsure)
		Expect(err).NotTo(HaveOccurred())
		Expect(generated).To(BeFalse())
		Expect(storedFingerprint(dir)).To(Equal(before))
	})

	DescribeTable("replaces a stale set with one that verifies",
		func(stale func(dir string), opts testcerts.EnsureOptions) {
			stale(dir)
			Expect(testcerts.VerifyDirWith(dir, opts.Verify)).NotTo(Succeed())
			oldCA, err := os.ReadFile(filepath.Join(dir, "ca.pem"))
			if err != nil {
				oldCA = nil
			}

			generated, err := testcerts.Ensure(dir, opts)
			Expect(err).NotTo(HaveOccurred())
			Expect(generated).To(BeTrue())
			Expect(testcerts.VerifyDirWith(dir, opts.Verify)).To(Succeed())
			Expect(os.ReadFile(filepath.Join(dir, "ca.pem"))).NotTo(Equal(oldCA))
		},
		Entry("a key from another run", func(dir string) {
			p, err := testcerts.Generate()
			Expect(err).NotTo(HaveOccurred())
			other, err := testcerts.Generate()
			Expect(err).NotTo(HaveOccurred())
			p.ServerKey = other.ServerKey
			writeSet(p, dir)
		}, strictEnsure),
		Entry("a server cert missing a newly required SAN", func(dir string) {
			p, err := testcerts.Generate()
			Expect(err).NotTo(HaveOccurred())
			writeSet(p, dir)
		}, testcerts.EnsureOptions{
			Verify: testcerts.VerifyOptions{DNSNames: []string{"praxis"}},
			Generate: func() (*testcerts.PKI, error) {
				return generateWith(pkigen.WithDNSNames("localhost", "praxis")), nil
			},
		}),
		Entry("certificates about to expire", func(dir string) {
			writeSet(generateWith(pkigen.WithValidDuration(time.Hour), pkigen.WithDNSNames("localhost", "db", "nats"),
				pkigen.WithIPs(net.IPv4(127, 0, 0, 1))), dir)
		}, strictEnsure),
		Entry("a partial set left by an interrupted in-place write", func(dir string) {
			p, err := testcerts.Generate()
			Expect(err).NotTo(HaveOccurred())
			Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(dir, "ca.pem"), p.CACert, 0o644)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(dir, "server.pem"), p.ServerCert[:len(p.ServerCert)/2], 0o644)).To(Succeed())
		}, strictEnsure),
	)

	It("removes staging and set-aside directories left by an interrupted Ensure", func() {
		_, err := testcerts.Ensure(dir, strictEnsure)
		Expect(err).NotTo(HaveOccurred())
		for _, leftover := range []string{".certs.new-123", ".certs.old-456"} {
			Expect(os.MkdirAll(filepath.Join(filepath.Dir(dir), leftover), 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(filepath.Dir(dir), leftover, "ca.pem"), []byte("partial"), 0o644)).To(Succeed())
		}

		_, err = testcerts.Ensure(dir, strictEnsure)
		Expect(err).NotTo(HaveOccurred())
		Expect(dirEntries(filepath.Dir(dir))).To(ConsistOf("certs", ".certs.lock"))
	})

	It("writes caller-owned files into the set and regenerates when they fail verification", func() {
		opts := strictEnsure
		opts.ExtraFiles = []string{"extra.pem"}
		opts.WriteExtra = func(d string) error {
			return os.WriteFile(filepath.Join(d, "extra.pem"), []byte("extra"), 0o600)
		}
		opts.Verify.VerifyExtra = func(d string) error {
			_, err := os.Stat(filepath.Join(d, "extra.pem"))
			return err
		}
		_, err := testcerts.Ensure(dir, opts)
		Expect(err).NotTo(HaveOccurred())
		info, err := os.Stat(filepath.Join(dir, "extra.pem"))
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o600)))
		before := storedFingerprint(dir)

		Expect(os.Remove(filepath.Join(dir, "extra.pem"))).To(Succeed())
		generated, err := testcerts.Ensure(dir, opts)
		Expect(err).NotTo(HaveOccurred())
		Expect(generated).To(BeTrue())
		Expect(filepath.Join(dir, "extra.pem")).To(BeAnExistingFile())
		Expect(storedFingerprint(dir)).NotTo(Equal(before))
	})

	It("refuses to install a generated set that fails the requirements and keeps the existing set", func() {
		p, err := testcerts.Generate()
		Expect(err).NotTo(HaveOccurred())
		writeSet(p, dir)
		before := storedFingerprint(dir)

		opts := strictEnsure
		opts.Verify.DNSNames = []string{"praxis"}
		_, err = testcerts.Ensure(dir, opts)
		Expect(err).To(MatchError(And(
			ContainSubstring(`does not cover required SANs: "praxis"`),
			ContainSubstring("fix the generator options"))))
		Expect(storedFingerprint(dir)).To(Equal(before))
		Expect(dirEntries(filepath.Dir(dir))).To(ConsistOf("certs", ".certs.lock"))
	})

	It("replaces a dual-use server cert with a serverAuth-only set when ServerAuthOnly is required", func() {
		writeSet(generateWith(pkigen.WithDNSNames("localhost", "db", "nats"), pkigen.WithIPs(net.IPv4(127, 0, 0, 1))), dir)
		before := storedFingerprint(dir)

		opts := strictEnsure
		opts.Verify.ServerAuthOnly = true
		opts.Generate = func() (*testcerts.PKI, error) {
			return generateWith(
				pkigen.WithDNSNames("localhost", "db", "nats"),
				pkigen.WithIPs(net.IPv4(127, 0, 0, 1)),
				pkigen.WithExtKeyUsage(x509.ExtKeyUsageServerAuth),
			), nil
		}
		generated, err := testcerts.Ensure(dir, opts)
		Expect(err).NotTo(HaveOccurred())
		Expect(generated).To(BeTrue())
		Expect(storedFingerprint(dir)).NotTo(Equal(before))
		Expect(testcerts.VerifyDirWith(dir, opts.Verify)).To(Succeed())
	})

	It("installs the directory with DirMode when set", func() {
		opts := strictEnsure
		opts.DirMode = 0o700
		_, err := testcerts.Ensure(dir, opts)
		Expect(err).NotTo(HaveOccurred())
		info, err := os.Stat(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o700)))
	})

	Describe("with KeepUnmanaged", func() {
		var opts testcerts.EnsureOptions

		BeforeEach(func() {
			opts = strictEnsure
			opts.KeepUnmanaged = true
		})

		It("keeps a valid set it did not generate, without adding a fingerprint", func() {
			p, err := testcerts.Generate()
			Expect(err).NotTo(HaveOccurred())
			Expect(p.WriteToDir(dir)).To(Succeed())
			before := snapshotDir(dir)

			generated, err := testcerts.Ensure(dir, opts)
			Expect(err).NotTo(HaveOccurred())
			Expect(generated).To(BeFalse())
			Expect(snapshotDir(dir)).To(Equal(before))
		})

		It("keeps a set it did not generate that is valid now but inside the renewal margin, since it cannot renew it", func() {
			writeOnly := generateWith(pkigen.WithValidDuration(time.Hour), pkigen.WithDNSNames("localhost", "db", "nats"),
				pkigen.WithIPs(net.IPv4(127, 0, 0, 1)))
			Expect(writeOnly.WriteToDir(dir)).To(Succeed())
			before := snapshotDir(dir)

			generated, err := testcerts.Ensure(dir, opts)
			Expect(err).NotTo(HaveOccurred())
			Expect(generated).To(BeFalse())
			Expect(snapshotDir(dir)).To(Equal(before))
		})

		It("keeps a supplied set whose server cert is dual-use even when ServerAuthOnly is required, since the certificate policy is the supplier's", func() {
			Expect(generateWith(pkigen.WithDNSNames("localhost", "db", "nats"), pkigen.WithIPs(net.IPv4(127, 0, 0, 1))).WriteToDir(dir)).To(Succeed())
			before := snapshotDir(dir)
			opts.Verify.ServerAuthOnly = true

			generated, err := testcerts.Ensure(dir, opts)
			Expect(err).NotTo(HaveOccurred())
			Expect(generated).To(BeFalse())
			Expect(snapshotDir(dir)).To(Equal(before))
		})

		It("refuses to replace an invalid set it did not generate and leaves it unchanged", func() {
			p, err := testcerts.Generate()
			Expect(err).NotTo(HaveOccurred())
			other, err := testcerts.Generate()
			Expect(err).NotTo(HaveOccurred())
			p.ServerKey = other.ServerKey
			Expect(p.WriteToDir(dir)).To(Succeed())
			before := snapshotDir(dir)

			_, err = testcerts.Ensure(dir, opts)
			Expect(err).To(MatchError(testcerts.ErrUnmanagedDir))
			Expect(err).To(MatchError(And(
				ContainSubstring("server-key.pem does not match server.pem"),
				ContainSubstring("remove the directory"))))
			Expect(snapshotDir(dir)).To(Equal(before))
		})

		It("still regenerates a set it generated that has gone stale", func() {
			_, err := testcerts.Ensure(dir, opts)
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(filepath.Join(dir, "ca.pem"), []byte("corrupted"), 0o644)).To(Succeed())

			generated, err := testcerts.Ensure(dir, opts)
			Expect(err).NotTo(HaveOccurred())
			Expect(generated).To(BeTrue())
			Expect(testcerts.VerifyDirWith(dir, strictOptions)).To(Succeed())
		})

		It("generates into an existing empty directory", func() {
			Expect(os.MkdirAll(dir, 0o700)).To(Succeed())
			generated, err := testcerts.Ensure(dir, opts)
			Expect(err).NotTo(HaveOccurred())
			Expect(generated).To(BeTrue())
		})
	})

	It("keeps a valid attestation keypair when it regenerates the certificates", func() {
		opts := strictEnsure
		opts.ExtraFiles = []string{testcerts.AttestationKeyFile, testcerts.AttestationPubFile}
		opts.WriteExtra = testcerts.KeepOrWriteAttestationKeypair(dir)
		opts.Verify.VerifyExtra = testcerts.VerifyAttestationKeypair
		_, err := testcerts.Ensure(dir, opts)
		Expect(err).NotTo(HaveOccurred())
		before := snapshotDir(dir)
		Expect(os.WriteFile(filepath.Join(dir, "ca.pem"), []byte("corrupted"), 0o644)).To(Succeed())

		generated, err := testcerts.Ensure(dir, opts)

		Expect(err).NotTo(HaveOccurred())
		Expect(generated).To(BeTrue())
		after := snapshotDir(dir)
		Expect(after["ca.pem"]).NotTo(Equal(before["ca.pem"]))
		Expect(after[testcerts.AttestationKeyFile]).To(Equal(before[testcerts.AttestationKeyFile]))
		Expect(after[testcerts.AttestationPubFile]).To(Equal(before[testcerts.AttestationPubFile]))
	})

	Describe("with files it does not manage in the directory", func() {
		DescribeTable("refuses, names every such file, and changes nothing",
			func(prepare func(dir string), foreign []string) {
				_, err := testcerts.Ensure(dir, strictEnsure)
				Expect(err).NotTo(HaveOccurred())
				prepare(dir)
				before := snapshotDir(dir)

				generated, err := testcerts.Ensure(dir, strictEnsure)

				Expect(err).To(MatchError(testcerts.ErrForeignFiles))
				for _, name := range foreign {
					Expect(err.Error()).To(ContainSubstring(name))
				}
				Expect(err.Error()).To(And(ContainSubstring("nothing was changed"), ContainSubstring("sibling directory")))
				Expect(generated).To(BeFalse())
				Expect(snapshotDir(dir)).To(Equal(before))
			},
			Entry("a client certificate and key saved next to a valid set", func(dir string) {
				Expect(os.WriteFile(filepath.Join(dir, "reviewer.pem"), []byte("cert"), 0o644)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(dir, "reviewer-key.pem"), []byte("key"), 0o600)).To(Succeed())
			}, []string{"reviewer.pem", "reviewer-key.pem"}),
			Entry("a note saved next to a set that has gone stale", func(dir string) {
				Expect(os.WriteFile(filepath.Join(dir, "ca.pem"), []byte("corrupted"), 0o644)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("mine"), 0o644)).To(Succeed())
			}, []string{"notes.txt"}),
			Entry("a subdirectory", func(dir string) {
				Expect(os.Mkdir(filepath.Join(dir, "clients"), 0o700)).To(Succeed())
			}, []string{"clients"}),
		)

		It("accepts the files ExtraFiles names", func() {
			opts := strictEnsure
			opts.ExtraFiles = []string{"extra.pem"}
			opts.WriteExtra = func(d string) error {
				return os.WriteFile(filepath.Join(d, "extra.pem"), []byte("extra"), 0o600)
			}
			_, err := testcerts.Ensure(dir, opts)
			Expect(err).NotTo(HaveOccurred())

			generated, err := testcerts.Ensure(dir, opts)
			Expect(err).NotTo(HaveOccurred())
			Expect(generated).To(BeFalse())
		})

		It("accepts the shared server files of earlier releases in a per-service set, so it can replace that layout", func() {
			services := []testcerts.ServiceIdentity{{Name: "db", DNSNames: []string{"db"}}}
			opts := testcerts.EnsureOptions{
				Verify: testcerts.VerifyOptions{Services: services, RequireFingerprint: true},
				Generate: func() (*testcerts.PKI, error) {
					return testcerts.GenerateServices("Test", 24*time.Hour*30, services)
				},
			}
			_, err := testcerts.Ensure(dir, strictEnsure)
			Expect(err).NotTo(HaveOccurred())

			generated, err := testcerts.Ensure(dir, opts)
			Expect(err).NotTo(HaveOccurred())
			Expect(generated).To(BeTrue())
			Expect(dirEntries(dir)).NotTo(ContainElement("server.pem"))
		})
	})

	Describe("with KeepExisting", func() {
		var opts testcerts.EnsureOptions

		BeforeEach(func() {
			opts = strictEnsure
			opts.KeepExisting = true
		})

		It("keeps a valid set", func() {
			_, err := testcerts.Ensure(dir, strictEnsure)
			Expect(err).NotTo(HaveOccurred())
			before := snapshotDir(dir)

			generated, err := testcerts.Ensure(dir, opts)
			Expect(err).NotTo(HaveOccurred())
			Expect(generated).To(BeFalse())
			Expect(snapshotDir(dir)).To(Equal(before))
		})

		It("refuses to replace a set that fails verification, says why, and changes nothing", func() {
			_, err := testcerts.Ensure(dir, strictEnsure)
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(filepath.Join(dir, "ca.pem"), []byte("corrupted"), 0o644)).To(Succeed())
			before := snapshotDir(dir)

			generated, err := testcerts.Ensure(dir, opts)

			Expect(err).To(MatchError(testcerts.ErrReplaceRefused))
			Expect(err.Error()).To(ContainSubstring("ca.pem"))
			Expect(generated).To(BeFalse())
			Expect(snapshotDir(dir)).To(Equal(before))
		})

		DescribeTable("generates where there is no set to lose",
			func(prepare func(dir string)) {
				prepare(dir)
				generated, err := testcerts.Ensure(dir, opts)
				Expect(err).NotTo(HaveOccurred())
				Expect(generated).To(BeTrue())
			},
			Entry("a missing directory", func(string) {}),
			Entry("an empty directory", func(dir string) { Expect(os.MkdirAll(dir, 0o700)).To(Succeed()) }),
		)
	})

	It("generates exactly once when many goroutines ensure the same directory", func() {
		const n = 8
		results := make(chan bool, n)
		errs := make(chan error, n)
		for range n {
			go func() {
				defer GinkgoRecover()
				generated, err := testcerts.Ensure(dir, strictEnsure)
				errs <- err
				results <- generated
			}()
		}
		generatedCount := 0
		for range n {
			Expect(<-errs).NotTo(HaveOccurred())
			if <-results {
				generatedCount++
			}
		}
		Expect(generatedCount).To(Equal(1))
		Expect(testcerts.VerifyDirWith(dir, strictOptions)).To(Succeed())
	})

	It("generates exactly once when many processes ensure the same directory", func() {
		const n = 4
		cmds := make([]*exec.Cmd, n)
		outs := make([]*strings.Builder, n)
		for i := range n {
			outs[i] = &strings.Builder{}
			cmds[i] = exec.Command(os.Args[0], "-test.run=^TestTestCertsBDD$")
			cmds[i].Env = append(os.Environ(), ensureHelperDirEnv+"="+dir)
			cmds[i].Stdout = outs[i]
			cmds[i].Stderr = GinkgoWriter
			Expect(cmds[i].Start()).To(Succeed())
		}
		generatedCount := 0
		for i := range n {
			Expect(cmds[i].Wait()).To(Succeed())
			if strings.Contains(outs[i].String(), "generated=true") {
				generatedCount++
			}
		}
		Expect(generatedCount).To(Equal(1))
		Expect(testcerts.VerifyDirWith(dir, strictOptions)).To(Succeed())
	})
})
