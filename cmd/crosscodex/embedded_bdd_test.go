package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	connectrpc "connectrpc.com/connect"
	"go.opentelemetry.io/otel"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	"github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1/crosscodexv1connect"
	"github.com/complytime-labs/crosscodex/internal/analysis"
	intanalyzer "github.com/complytime-labs/crosscodex/internal/analyzer"
	"github.com/complytime-labs/crosscodex/internal/gateway"
	"github.com/complytime-labs/crosscodex/internal/gateway/backend"
	"github.com/complytime-labs/crosscodex/internal/pipeline"
	"github.com/complytime-labs/crosscodex/internal/testcerts"
	"github.com/complytime-labs/crosscodex/internal/testspecs"
	"github.com/complytime-labs/crosscodex/pkg/attestation"
	"github.com/complytime-labs/crosscodex/pkg/authn"
	"github.com/complytime-labs/crosscodex/pkg/config"
	"github.com/complytime-labs/crosscodex/pkg/prompt"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
	pkigen "github.com/complytime-labs/crosscodex/pkg/tlsconfig/pki"
)

// ensurePKIHelperDirEnv makes the suite binary run ensurePKI on the named
// directory and exit (see TestMainBDD), so specs can race real processes.
const ensurePKIHelperDirEnv = "CROSSCODEX_ENSURE_PKI_HELPER_DIR"

var _ = Describe("ensurePKI", func() {
	It("generates a complete PKI in an empty directory", func() {
		dir := GinkgoT().TempDir()
		pkiDir := filepath.Join(dir, "pki")

		Expect(ensurePKI(pkiDir)).To(Succeed())

		// Directory must be 0700
		info, err := os.Stat(pkiDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o700)))

		// All 6 PEM files must exist
		for _, name := range []string{"ca.pem", "ca-key.pem", "server.pem", "server-key.pem", "client.pem", "client-key.pem"} {
			path := filepath.Join(pkiDir, name)
			_, err := os.Stat(path)
			Expect(err).NotTo(HaveOccurred(), "missing: "+name)
		}

		// Key files must be 0600
		for _, name := range []string{"ca-key.pem", "server-key.pem", "client-key.pem"} {
			info, err := os.Stat(filepath.Join(pkiDir, name))
			Expect(err).NotTo(HaveOccurred())
			Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o600)), name+" should be 0600")
		}

		// Fingerprint must exist
		_, err = os.Stat(filepath.Join(pkiDir, ".fingerprint"))
		Expect(err).NotTo(HaveOccurred())
	})

	It("issues a serverAuth-only server certificate and a clientAuth-only client certificate", func() {
		pkiDir := filepath.Join(GinkgoT().TempDir(), "pki")

		Expect(ensurePKI(pkiDir)).To(Succeed())

		for name, want := range map[string]x509.ExtKeyUsage{"server.pem": x509.ExtKeyUsageServerAuth, "client.pem": x509.ExtKeyUsageClientAuth} {
			data, err := os.ReadFile(filepath.Join(pkiDir, name))
			Expect(err).NotTo(HaveOccurred())
			block, _ := pem.Decode(data)
			Expect(block).NotTo(BeNil())
			cert, err := x509.ParseCertificate(block.Bytes)
			Expect(err).NotTo(HaveOccurred())
			Expect(cert.ExtKeyUsage).To(Equal([]x509.ExtKeyUsage{want}), name)
		}
	})

	It("regenerates a CLI-generated set whose server certificate also permits client authentication", func() {
		pkiDir := filepath.Join(GinkgoT().TempDir(), "pki")
		dualUse, err := pkigen.GenerateDevPKI(pkigen.WithOrganization("CrossCodex Embedded"))
		Expect(err).NotTo(HaveOccurred())
		Expect(testcerts.Ensure(pkiDir, testcerts.EnsureOptions{
			Verify:     testcerts.VerifyOptions{VerifyExtra: requireManagedAttestationKeys},
			WriteExtra: testcerts.WriteAttestationKeypair,
			Generate: func() (*testcerts.PKI, error) {
				return &testcerts.PKI{
					CACert: dualUse.CA.CertPEM, CAKey: dualUse.CA.KeyPEM,
					ServerCert: dualUse.Server.CertPEM, ServerKey: dualUse.Server.KeyPEM,
					ClientCert: dualUse.Client.CertPEM, ClientKey: dualUse.Client.KeyPEM,
				}, nil
			},
		})).To(BeTrue())
		oldCA, err := os.ReadFile(filepath.Join(pkiDir, "ca.pem"))
		Expect(err).NotTo(HaveOccurred())

		Expect(ensurePKI(pkiDir)).To(Succeed())

		newCA, err := os.ReadFile(filepath.Join(pkiDir, "ca.pem"))
		Expect(err).NotTo(HaveOccurred())
		Expect(newCA).NotTo(Equal(oldCA))
		serverPEM, err := os.ReadFile(filepath.Join(pkiDir, "server.pem"))
		Expect(err).NotTo(HaveOccurred())
		block, _ := pem.Decode(serverPEM)
		serverCert, err := x509.ParseCertificate(block.Bytes)
		Expect(err).NotTo(HaveOccurred())
		Expect(serverCert.ExtKeyUsage).To(Equal([]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}))
	})

	It("provisions a matching attestation key pair beside the TLS set", func() {
		pkiDir := filepath.Join(GinkgoT().TempDir(), "pki")

		Expect(ensurePKI(pkiDir)).To(Succeed())

		Expect(testcerts.VerifyAttestationKeypair(pkiDir)).To(Succeed())
		info, err := os.Stat(filepath.Join(pkiDir, testcerts.AttestationKeyFile))
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o600)))
	})

	It("regenerates a set generated before attestation keys existed", func() {
		pkiDir := filepath.Join(GinkgoT().TempDir(), "pki")
		Expect(ensurePKI(pkiDir)).To(Succeed())
		Expect(os.Remove(filepath.Join(pkiDir, testcerts.AttestationKeyFile))).To(Succeed())
		Expect(os.Remove(filepath.Join(pkiDir, testcerts.AttestationPubFile))).To(Succeed())

		Expect(ensurePKI(pkiDir)).To(Succeed())

		Expect(testcerts.VerifyAttestationKeypair(pkiDir)).To(Succeed())
	})

	It("keeps a user-supplied TLS-only set unchanged, without adding attestation keys", func() {
		pkiDir := filepath.Join(GinkgoT().TempDir(), "pki")
		Expect(ensurePKI(pkiDir)).To(Succeed())
		Expect(os.Remove(filepath.Join(pkiDir, ".fingerprint"))).To(Succeed())
		Expect(os.Remove(filepath.Join(pkiDir, testcerts.AttestationKeyFile))).To(Succeed())
		Expect(os.Remove(filepath.Join(pkiDir, testcerts.AttestationPubFile))).To(Succeed())

		Expect(ensurePKI(pkiDir)).To(Succeed())

		Expect(filepath.Join(pkiDir, testcerts.AttestationKeyFile)).NotTo(BeAnExistingFile())
		Expect(filepath.Join(pkiDir, ".fingerprint")).NotTo(BeAnExistingFile())
	})

	It("reuses existing valid certs", func() {
		dir := GinkgoT().TempDir()
		pkiDir := filepath.Join(dir, "pki")

		Expect(ensurePKI(pkiDir)).To(Succeed())

		// Record fingerprint
		fp1, err := os.ReadFile(filepath.Join(pkiDir, ".fingerprint"))
		Expect(err).NotTo(HaveOccurred())

		// Second call should reuse
		Expect(ensurePKI(pkiDir)).To(Succeed())

		fp2, err := os.ReadFile(filepath.Join(pkiDir, ".fingerprint"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(fp2)).To(Equal(string(fp1)))
	})

	It("regenerates when certs are corrupted", func() {
		dir := GinkgoT().TempDir()
		pkiDir := filepath.Join(dir, "pki")

		Expect(ensurePKI(pkiDir)).To(Succeed())

		fp1, err := os.ReadFile(filepath.Join(pkiDir, ".fingerprint"))
		Expect(err).NotTo(HaveOccurred())

		// Corrupt a cert file
		Expect(os.WriteFile(filepath.Join(pkiDir, "ca.pem"), []byte("corrupted"), 0o644)).To(Succeed())

		// Should regenerate
		Expect(ensurePKI(pkiDir)).To(Succeed())

		fp2, err := os.ReadFile(filepath.Join(pkiDir, ".fingerprint"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(fp2)).NotTo(Equal(string(fp1)))

		info, err := os.Stat(pkiDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o700)))
	})

	It("keeps the attestation key pair when it regenerates corrupted certs, so the result cache and earlier bundles stay verifiable", func() {
		pkiDir := filepath.Join(GinkgoT().TempDir(), "pki")
		Expect(ensurePKI(pkiDir)).To(Succeed())
		key, err := os.ReadFile(filepath.Join(pkiDir, testcerts.AttestationKeyFile))
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(pkiDir, "ca.pem"), []byte("corrupted"), 0o644)).To(Succeed())

		Expect(ensurePKI(pkiDir)).To(Succeed())

		Expect(os.ReadFile(filepath.Join(pkiDir, testcerts.AttestationKeyFile))).To(Equal(key))
		Expect(testcerts.VerifyDir(pkiDir)).To(Succeed())
	})

	It("refuses a generated set holding a file it does not manage, naming it, and changes nothing", func() {
		pkiDir := filepath.Join(GinkgoT().TempDir(), "pki")
		Expect(ensurePKI(pkiDir)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(pkiDir, "mine.pem"), []byte("mine"), 0o600)).To(Succeed())
		before, err := testcerts.ReadFingerprint(pkiDir)
		Expect(err).NotTo(HaveOccurred())

		err = ensurePKI(pkiDir)

		Expect(err).To(MatchError(testcerts.ErrForeignFiles))
		Expect(err.Error()).To(And(ContainSubstring("mine.pem"), ContainSubstring("sibling directory")))
		Expect(testcerts.ReadFingerprint(pkiDir)).To(Equal(before))
		Expect(os.ReadFile(filepath.Join(pkiDir, "mine.pem"))).To(Equal([]byte("mine")))
	})

	// expectOneBootstrappedSet asserts pkiDir holds one complete, verifying,
	// fingerprinted set and that no staging or set-aside dirs remain beside it.
	expectOneBootstrappedSet := func(pkiDir string) {
		Expect(testcerts.VerifyDir(pkiDir)).To(Succeed())
		stored, err := testcerts.ReadFingerprint(pkiDir)
		Expect(err).NotTo(HaveOccurred())
		computed, err := testcerts.ComputeFingerprint(pkiDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(stored).To(Equal(computed))
		entries, err := os.ReadDir(filepath.Dir(pkiDir))
		Expect(err).NotTo(HaveOccurred())
		names := []string{}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		Expect(names).To(ConsistOf("pki", ".pki.lock"))
	}

	It("yields one verifying set when many goroutines bootstrap the same directory", func() {
		pkiDir := filepath.Join(GinkgoT().TempDir(), "pki")
		const n = 8
		errs := make(chan error, n)
		for range n {
			go func() { errs <- ensurePKI(pkiDir) }()
		}
		for range n {
			Expect(<-errs).NotTo(HaveOccurred())
		}
		expectOneBootstrappedSet(pkiDir)
	})

	It("yields one verifying set when many CLI processes bootstrap the same directory", func() {
		pkiDir := filepath.Join(GinkgoT().TempDir(), "pki")
		const n = 4
		cmds := make([]*exec.Cmd, n)
		for i := range n {
			cmds[i] = exec.Command(os.Args[0], "-test.run=^TestMainBDD$")
			cmds[i].Env = append(os.Environ(), ensurePKIHelperDirEnv+"="+pkiDir)
			cmds[i].Stdout = GinkgoWriter
			cmds[i].Stderr = GinkgoWriter
			Expect(cmds[i].Start()).To(Succeed())
		}
		for _, cmd := range cmds {
			Expect(cmd.Wait()).To(Succeed())
		}
		expectOneBootstrappedSet(pkiDir)
	})

	Context("when the directory holds certificates the CLI did not generate", func() {
		var pkiDir string
		var before map[string][]byte

		// writeOperatorSet writes p without a .fingerprint, as an operator
		// supplying their own PKI would, and records the bytes on disk.
		writeOperatorSet := func(p *testcerts.PKI) {
			pkiDir = filepath.Join(GinkgoT().TempDir(), "pki")
			Expect(p.WriteToDir(pkiDir)).To(Succeed())
			before = map[string][]byte{}
			entries, err := os.ReadDir(pkiDir)
			Expect(err).NotTo(HaveOccurred())
			for _, e := range entries {
				data, err := os.ReadFile(filepath.Join(pkiDir, e.Name()))
				Expect(err).NotTo(HaveOccurred())
				before[e.Name()] = data
			}
		}

		expectUnchanged := func() {
			after := map[string][]byte{}
			entries, err := os.ReadDir(pkiDir)
			Expect(err).NotTo(HaveOccurred())
			for _, e := range entries {
				data, err := os.ReadFile(filepath.Join(pkiDir, e.Name()))
				Expect(err).NotTo(HaveOccurred())
				after[e.Name()] = data
			}
			Expect(after).To(Equal(before))
		}

		It("uses a valid set as is", func() {
			p, err := testcerts.Generate()
			Expect(err).NotTo(HaveOccurred())
			writeOperatorSet(p)

			Expect(ensurePKI(pkiDir)).To(Succeed())
			expectUnchanged()
		})

		It("refuses an invalid set with an actionable error and never replaces it", func() {
			p, err := testcerts.Generate()
			Expect(err).NotTo(HaveOccurred())
			other, err := testcerts.Generate()
			Expect(err).NotTo(HaveOccurred())
			p.ClientKey = other.ClientKey
			writeOperatorSet(p)

			err = ensurePKI(pkiDir)
			Expect(err).To(MatchError(testcerts.ErrUnmanagedDir))
			Expect(err).To(MatchError(And(
				ContainSubstring("client-key.pem does not match client.pem"),
				ContainSubstring("remove the directory"))))
			expectUnchanged()
		})
	})
})

var _ = Describe("connectClientWithTLS", func() {
	It("returns an error when cert files do not exist", func() {
		paths := embeddedTLSPaths{
			CACert:     "/nonexistent/ca.pem",
			ClientCert: "/nonexistent/client.pem",
			ClientKey:  "/nonexistent/client-key.pem",
			ServerCert: "/nonexistent/server.pem",
			ServerKey:  "/nonexistent/server-key.pem",
		}
		client, _, _, err := connectClientWithTLS("localhost:0", paths)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("read CA cert"))
		Expect(client).To(BeNil())
	})

	It("returns an error when CA cert is invalid PEM", func() {
		dir := GinkgoT().TempDir()
		pkiDir := filepath.Join(dir, "pki")
		Expect(ensurePKI(pkiDir)).To(Succeed())

		paths := pkiPaths(pkiDir)
		Expect(os.WriteFile(paths.CACert, []byte("not-valid-pem"), 0o644)).To(Succeed())

		client, _, _, err := connectClientWithTLS("localhost:0", paths)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("failed to parse CA cert"))
		Expect(client).To(BeNil())
	})

	It("returns an error when client cert/key pair is invalid", func() {
		dir := GinkgoT().TempDir()
		pkiDir := filepath.Join(dir, "pki")
		Expect(ensurePKI(pkiDir)).To(Succeed())

		paths := pkiPaths(pkiDir)
		Expect(os.WriteFile(paths.ClientCert, []byte("not-a-cert"), 0o644)).To(Succeed())

		client, _, _, err := connectClientWithTLS("localhost:0", paths)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("load client cert"))
		Expect(client).To(BeNil())
	})

	It("creates a non-nil client with valid certs", func() {
		dir := GinkgoT().TempDir()
		pkiDir := filepath.Join(dir, "pki")
		Expect(ensurePKI(pkiDir)).To(Succeed())

		paths := pkiPaths(pkiDir)
		client, _, _, err := connectClientWithTLS("localhost:0", paths)
		Expect(err).NotTo(HaveOccurred())
		Expect(client).NotTo(BeNil())
	})
})

// embeddedAuthRegistry grants admin only to the client certificate the CLI
// itself presents, matched by its exact subject read from that certificate.
// Any other certificate the embedded CA signed gets no identity.
var _ = Describe("embeddedAuthRegistry", func() {
	parsePEM := func(data []byte) *x509.Certificate {
		block, _ := pem.Decode(data)
		Expect(block).NotTo(BeNil())
		cert, err := x509.ParseCertificate(block.Bytes)
		Expect(err).NotTo(HaveOccurred())
		return cert
	}
	readCert := func(path string) *x509.Certificate {
		data, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		return parsePEM(data)
	}
	authenticate := func(registry *authn.Registry, leaf *x509.Certificate) (*authn.Identity, error) {
		return registry.Authenticate(context.Background(), &authn.Request{
			Method:   authn.AuthMethodMTLS,
			TLSState: &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}},
		})
	}
	// loadCA reads the CA pair a PKI directory holds, so specs can sign
	// further certificates with it.
	loadCA := func(pkiDir string) *pkigen.CertKeyPair {
		certPEM, err := os.ReadFile(filepath.Join(pkiDir, "ca.pem"))
		Expect(err).NotTo(HaveOccurred())
		keyPEM, err := os.ReadFile(filepath.Join(pkiDir, "ca-key.pem"))
		Expect(err).NotTo(HaveOccurred())
		return &pkigen.CertKeyPair{CertPEM: certPEM, KeyPEM: keyPEM, Cert: parsePEM(certPEM)}
	}

	It("authenticates the embedded CLI's own certificate as admin and reviewer", func() {
		pkiDir := filepath.Join(GinkgoT().TempDir(), "pki")
		Expect(ensurePKI(pkiDir)).To(Succeed())
		paths := pkiPaths(pkiDir)

		registry, err := embeddedAuthRegistry(paths.ClientCert)
		Expect(err).NotTo(HaveOccurred())

		identity, err := authenticate(registry, readCert(paths.ClientCert))
		Expect(err).NotTo(HaveOccurred())
		Expect(identity.TenantID).To(Equal(embeddedTenantID))
		Expect(identity.Roles).To(Equal([]string{authn.RoleAdmin, authn.RoleReviewer}))
		Expect(identity.Method).To(Equal(authn.AuthMethodMTLS))
	})

	DescribeTable("rejects another certificate signed by the embedded CA",
		func(cn, org string) {
			pkiDir := filepath.Join(GinkgoT().TempDir(), "pki")
			Expect(ensurePKI(pkiDir)).To(Succeed())
			paths := pkiPaths(pkiDir)
			client := readCert(paths.ClientCert)
			Expect(client.Subject.Organization).To(HaveLen(1))
			if org == "" {
				org = client.Subject.Organization[0]
			}
			other, err := pkigen.GenerateCert(loadCA(pkiDir), pkigen.WithOrganization(org), pkigen.WithDNSNames(cn),
				pkigen.WithExtKeyUsage(x509.ExtKeyUsageClientAuth))
			Expect(err).NotTo(HaveOccurred())

			registry, err := embeddedAuthRegistry(paths.ClientCert)
			Expect(err).NotTo(HaveOccurred())
			identity, err := authenticate(registry, other.Cert)
			Expect(identity).To(BeNil())
			Expect(err).To(MatchError(authn.ErrAuthenticationFailed))
		},
		Entry("another common name in the CLI's organization", "intruder", ""),
		Entry("the CLI's common name in another organization", "client", "Someone Else"),
		Entry("the server's common name in the CLI's organization", "localhost", ""),
	)

	// A supplied PKI set may carry any subject; glob characters in it are
	// matched literally, so a certificate named "*" is not a wildcard.
	It("matches a supplied client certificate's subject literally", func() {
		ca, err := pkigen.GenerateCA(pkigen.WithOrganization("Ops [lab]"))
		Expect(err).NotTo(HaveOccurred())
		mint := func(cn string) *pkigen.CertKeyPair {
			c, err := pkigen.GenerateCert(ca, pkigen.WithOrganization("Ops [lab]"), pkigen.WithDNSNames(cn),
				pkigen.WithExtKeyUsage(x509.ExtKeyUsageClientAuth))
			Expect(err).NotTo(HaveOccurred())
			return c
		}
		supplied := mint("*")
		clientPath := filepath.Join(GinkgoT().TempDir(), "client.pem")
		Expect(os.WriteFile(clientPath, supplied.CertPEM, 0o600)).To(Succeed())

		registry, err := embeddedAuthRegistry(clientPath)
		Expect(err).NotTo(HaveOccurred())

		identity, err := authenticate(registry, supplied.Cert)
		Expect(err).NotTo(HaveOccurred())
		Expect(identity.Roles).To(Equal([]string{authn.RoleAdmin, authn.RoleReviewer}))
		identity, err = authenticate(registry, mint("anyone").Cert)
		Expect(identity).To(BeNil())
		Expect(err).To(MatchError(authn.ErrAuthenticationFailed))
	})

	It("refuses a client certificate without a common name, naming the file and the remedy", func() {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		template := &x509.Certificate{
			SerialNumber: big.NewInt(1),
			Subject:      pkix.Name{Organization: []string{"CrossCodex Embedded"}},
			NotBefore:    time.Now(),
			NotAfter:     time.Now().Add(time.Hour),
		}
		der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
		Expect(err).NotTo(HaveOccurred())
		clientPath := filepath.Join(GinkgoT().TempDir(), "client.pem")
		Expect(os.WriteFile(clientPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)).To(Succeed())

		registry, err := embeddedAuthRegistry(clientPath)
		Expect(registry).To(BeNil())
		Expect(err).To(MatchError(And(ContainSubstring(clientPath), ContainSubstring("has no common name"),
			ContainSubstring("remove the PKI directory"))))
	})

	DescribeTable("refuses a client certificate it cannot read, naming the file",
		func(content []byte) {
			clientPath := filepath.Join(GinkgoT().TempDir(), "client.pem")
			if content != nil {
				Expect(os.WriteFile(clientPath, content, 0o600)).To(Succeed())
			}

			registry, err := embeddedAuthRegistry(clientPath)
			Expect(registry).To(BeNil())
			Expect(err).To(MatchError(ContainSubstring(clientPath)))
		},
		Entry("missing file", nil),
		Entry("not PEM", []byte("not-a-cert")),
		Entry("PEM that is not a certificate", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("junk")})),
	)
})

var _ = Describe("gateway.PoolAdminBackend", func() {
	It("implements gateway.AdminBackend", func() {
		var _ gateway.AdminBackend = (*gateway.PoolAdminBackend)(nil)
	})
})

var _ gateway.IngestionBackend = (*backend.PassthroughIngestion)(nil)
var _ gateway.PipelineBackend = (*localPipelineBackend)(nil)

// capturingJobStore records the job passed to CreateJob, so a spec can prove
// none was stored; every other pipeline.Store method is unused here and
// panics through the nil embed.
type capturingJobStore struct {
	pipeline.Store
	created *pipeline.Job
}

func (s *capturingJobStore) CreateJob(_ context.Context, job *pipeline.Job) error {
	s.created = job
	return nil
}

// tenantCatalogs answers CatalogSnapshot with the catalogs of each tenant
// ("<tenant>/<catalog>"); any other is pipeline.ErrCatalogNotFound, as RLS
// makes another tenant's catalog.
type tenantCatalogs map[string]bool

func (t tenantCatalogs) CatalogSnapshot(_ context.Context, tenantID, catalogID string) (*pb.CatalogSnapshot, error) {
	if !t[tenantID+"/"+catalogID] {
		return nil, fmt.Errorf("catalog %s: %w", catalogID, pipeline.ErrCatalogNotFound)
	}
	return &pb.CatalogSnapshot{CatalogId: catalogID}, nil
}

// fixedCatalogControls answers every Controls call with controls.
type fixedCatalogControls []*pb.Control

func (f fixedCatalogControls) Controls(context.Context, string, string) ([]*pb.Control, error) {
	return f, nil
}

var _ = Describe("localPipelineBackend.ListCatalogControls", func() {
	b := &localPipelineBackend{
		catalogNames:    tenantCatalogs{"embedded/cat-1": true, "other/cat-2": true},
		catalogControls: fixedCatalogControls{{ControlId: "cat-1/ac-2", Title: "Account Management", Statement: "The organization:"}},
		logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	request := func(catalogID string) *connectrpc.Request[pb.ListCatalogControlsRequest] {
		return connectrpc.NewRequest(&pb.ListCatalogControlsRequest{
			TenantContext: &pb.TenantContext{TenantId: "embedded"}, CatalogId: catalogID,
		})
	}
	var ctx context.Context
	BeforeEach(func() {
		var err error
		ctx, err = tenant.WithTenant(context.Background(), "embedded")
		Expect(err).NotTo(HaveOccurred())
	})

	It("lists the controls of a catalog of the caller's tenant", func() {
		resp, err := b.ListCatalogControls(ctx, request("cat-1"))
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Msg.GetControls()).To(HaveLen(1))
		Expect(resp.Msg.GetControls()[0].GetStatement()).To(Equal("The organization:"))
	})

	It("answers another tenant's catalog and an unknown one with the same NotFound", func() {
		_, theirs := b.ListCatalogControls(ctx, request("cat-2"))
		_, unknown := b.ListCatalogControls(ctx, request("cat-3"))
		Expect(connectrpc.CodeOf(theirs)).To(Equal(connectrpc.CodeNotFound))
		Expect(strings.ReplaceAll(theirs.Error(), "cat-2", "<id>")).To(Equal(strings.ReplaceAll(unknown.Error(), "cat-3", "<id>")))
	})
})

// brokenPromptConfig is a prompt configuration whose custom layer path is
// a file, not a directory, so prompt.NewRegistry refuses it.
func brokenPromptConfig() config.PromptConfig {
	file := filepath.Join(GinkgoT().TempDir(), "not-a-dir.yaml")
	Expect(os.WriteFile(file, []byte("name: x\n"), 0o600)).To(Succeed())
	return config.PromptConfig{LayerPaths: []string{file}, Layers: config.PromptLayerConfig{Enabled: true}}
}

// controlsByCatalog serves each catalog's controls by catalog ID.
type controlsByCatalog map[string][]*pb.Control

func (c controlsByCatalog) Controls(_ context.Context, _, catalogID string) ([]*pb.Control, error) {
	return c[catalogID], nil
}

// noJobsStore has no job: GetJob is pipeline.ErrNotFound; every other
// pipeline.Store method panics through the nil embed.
type noJobsStore struct{ pipeline.Store }

func (noJobsStore) GetJob(context.Context, string) (*pipeline.Job, error) {
	return nil, pipeline.ErrNotFound
}

var _ = Describe("localPipelineBackend.RenderPrompt", func() {
	var ctx context.Context
	var b *localPipelineBackend
	BeforeEach(func() {
		var err error
		ctx, err = tenant.WithTenant(context.Background(), "embedded")
		Expect(err).NotTo(HaveOccurred())
		prompts, err := prompt.NewRegistry(config.PromptConfig{Layers: config.PromptLayerConfig{Enabled: true}})
		Expect(err).NotTo(HaveOccurred())
		b = &localPipelineBackend{
			store:        noJobsStore{},
			catalogNames: tenantCatalogs{"embedded/cat-1": true, "embedded/cat-2": true, "other/cat-3": true},
			catalogControls: controlsByCatalog{
				"cat-1": {{ControlId: "cat-1/ac-2", CatalogId: "cat-1", Title: "Account Management", Statement: "Manage accounts."}},
				"cat-2": {{ControlId: "cat-2/po.1", CatalogId: "cat-2", Statement: "Define security requirements."}},
				"cat-3": {{ControlId: "cat-3/x", CatalogId: "cat-3", Statement: "Theirs."}},
			},
			prompts:  prompts,
			analysis: config.AnalysisConfig{Relationship: config.RelationshipConfig{MaxSourceChars: 1500, MaxTargetChars: 800}},
			logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		}
	})
	request := func(sourceCatalog, sourceControl, jobID string) *connectrpc.Request[pb.RenderPromptRequest] {
		return connectrpc.NewRequest(&pb.RenderPromptRequest{
			TenantContext: &pb.TenantContext{TenantId: "embedded"}, Analyzer: "relationship", JobId: jobID,
			SourceCatalogId: sourceCatalog, SourceControlId: sourceControl, TargetCatalogId: "cat-2", TargetControlId: "cat-2/po.1",
		})
	}

	It("renders a pair's prompt without the daemon, as the daemon's pipeline does", func() {
		resp, err := b.RenderPrompt(ctx, request("cat-1", "cat-1/ac-2", ""))
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Msg.GetPromptName()).To(Equal("relationship"))
		Expect(resp.Msg.GetMessages()).To(HaveLen(2))
		Expect(resp.Msg.GetMessages()[1].GetContent()).To(And(ContainSubstring("Manage accounts."), ContainSubstring("Define security requirements.")))
	})

	It("loads the prompt layers on first render, refusing then with the layer's error when they do not load", func() {
		b.prompts = nil
		b.promptCfg = brokenPromptConfig()
		_, err := b.RenderPrompt(ctx, request("cat-1", "cat-1/ac-2", ""))
		Expect(connectrpc.CodeOf(err)).To(Equal(connectrpc.CodeFailedPrecondition))
		Expect(err.Error()).To(And(ContainSubstring("loading layer"), ContainSubstring("crosscodex prompt layer")))
	})

	It("answers another tenant's control and an unknown job with the same NotFound", func() {
		_, theirs := b.RenderPrompt(ctx, request("cat-3", "cat-3/x", ""))
		_, unknownJob := b.RenderPrompt(ctx, request("", "cat-1/ac-2", "job-9"))
		Expect(connectrpc.CodeOf(theirs)).To(Equal(connectrpc.CodeNotFound))
		Expect(theirs.Error()).To(Equal(unknownJob.Error()))
	})
})

var _ = Describe("localPipelineBackend.CreateJob", func() {
	// Safety mechanism: embedded mode has no executor, so a stored job would
	// stay PENDING forever (#212).
	It("refuses with an actionable FailedPrecondition and stores no job", func() {
		ctx, err := tenant.WithTenant(context.Background(), "embedded")
		Expect(err).NotTo(HaveOccurred())
		ctx = tenant.WithUser(ctx, "alice@example.com")
		store := &capturingJobStore{}
		b := &localPipelineBackend{store: store}

		_, err = b.CreateJob(ctx, connectrpc.NewRequest(&pb.CreateJobRequest{
			JobType: pb.JobType_JOB_TYPE_FULL_ANALYSIS,
			Config:  &pb.JobConfig{CatalogId: "cat-1", TargetCatalogId: "cat-1"},
		}))
		Expect(connectrpc.CodeOf(err)).To(Equal(connectrpc.CodeFailedPrecondition))
		Expect(err.Error()).To(ContainSubstring("crosscodexd"))
		Expect(err.Error()).To(ContainSubstring("cli.endpoint"))
		Expect(store.created).To(BeNil())
	})
})

// cancelRecordingStore panics on every pipeline.Store method through the
// nil embed except UpdateJobStatus, which it records.
type cancelRecordingStore struct {
	pipeline.Store
	updates []pipeline.JobStatus
}

func (s *cancelRecordingStore) UpdateJobStatus(_ context.Context, _ string, status pipeline.JobStatus, _ error) error {
	s.updates = append(s.updates, status)
	return nil
}

var _ = Describe("localPipelineBackend.CancelJob", func() {
	// Embedded mode runs no job: a job that is still running is a daemon's,
	// which goes on executing whatever the database says. Writing CANCELLED
	// here would leave a daemon writing to a job recorded as cancelled.
	It("refuses with an actionable FailedPrecondition and writes nothing", func() {
		ctx, err := tenant.WithTenant(context.Background(), "embedded")
		Expect(err).NotTo(HaveOccurred())
		store := &cancelRecordingStore{}
		b := &localPipelineBackend{store: store}

		_, err = b.CancelJob(ctx, connectrpc.NewRequest(&pb.CancelJobRequest{JobId: "job-1"}))
		Expect(connectrpc.CodeOf(err)).To(Equal(connectrpc.CodeFailedPrecondition))
		Expect(err.Error()).To(And(ContainSubstring("crosscodexd"), ContainSubstring("cli.endpoint")))
		Expect(store.updates).To(BeEmpty())
	})
})

var _ = Describe("localPipelineBackend.RetryJob", func() {
	// A retried job would stay running forever, as a created one would stay
	// pending: embedded mode has no executor. The store is never touched
	// (its nil embed would panic).
	DescribeTable("refuses with an actionable FailedPrecondition and changes no job",
		func(fromFailure bool) {
			ctx, err := tenant.WithTenant(context.Background(), "embedded")
			Expect(err).NotTo(HaveOccurred())
			b := &localPipelineBackend{store: &capturingJobStore{}}

			_, err = b.RetryJob(ctx, connectrpc.NewRequest(&pb.RetryJobRequest{JobId: "job-1", RetryFromFailure: fromFailure}))
			Expect(connectrpc.CodeOf(err)).To(Equal(connectrpc.CodeFailedPrecondition))
			Expect(err.Error()).To(And(ContainSubstring("crosscodexd"), ContainSubstring("cli.endpoint")))
		},
		Entry("from its failure", true),
		Entry("as a new job", false),
	)
})

var _ = Describe("buildEmbeddedService", func() {
	It("returns an error when database DSN is empty", func() {
		cfg := &config.Config{}
		_, _, _, err := buildEmbeddedService(context.Background(), cfg, "", nil)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("database not configured"))
	})

	// Only prompt render reads the prompt layers: a layer that does not
	// load must not stop embedded mode serving run status and the rest.
	// The DSN is never reachable, so startup gets as far as the database.
	It("starts past a prompt layer that does not load", func() {
		cfg := &config.Config{}
		cfg.Database.DSN = "postgres://unused@127.0.0.1:1/unused?sslmode=disable"
		cfg.Prompt = brokenPromptConfig()
		_, _, _, err := buildEmbeddedService(context.Background(), cfg, "", nil)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).NotTo(ContainSubstring("prompt"))
		Expect(err.Error()).To(ContainSubstring("migrat"))
	})

	// The DSN is never dialled: the AdminService's retention policy is
	// checked before the database is touched.
	It("refuses an invalid retention tier before touching the database, naming the policy", func() {
		cfg := &config.Config{}
		cfg.Database.DSN = "postgres://unused@127.0.0.1:1/unused?sslmode=disable"
		cfg.Retention.Defaults.JobResults = "not-a-duration"
		svc, adminSvc, resources, err := buildEmbeddedService(context.Background(), cfg, "", nil)
		Expect(svc).To(BeNil())
		Expect(adminSvc).To(BeNil())
		Expect(resources).To(BeNil())
		Expect(err).To(MatchError(And(ContainSubstring("retention policy"), ContainSubstring("not-a-duration"))))
	})
})

var _ = Describe("defaultAttestationKeyPaths", func() {
	const pkiDir = "/state/pki"

	DescribeTable("applies the PKI-dir key pair only when attestation is on and no path is set",
		func(in config.AttestationConfig, wantPriv, wantPub string) {
			cfg := &config.Config{Attestation: in}

			defaultAttestationKeyPaths(cfg, pkiDir)

			Expect(cfg.Attestation.PrivateKeyPath).To(Equal(wantPriv))
			Expect(cfg.Attestation.PublicKeyPath).To(Equal(wantPub))
		},
		Entry("enabled with no paths gets the PKI-dir pair",
			config.AttestationConfig{Enabled: true},
			pkiDir+"/attestation-key.pem", pkiDir+"/attestation-pub.pem"),
		Entry("explicit paths are kept",
			config.AttestationConfig{Enabled: true, PrivateKeyPath: "/k/priv.pem", PublicKeyPath: "/k/pub.pem"},
			"/k/priv.pem", "/k/pub.pem"),
		Entry("a lone private path is kept so RequireKeys reports the missing half",
			config.AttestationConfig{Enabled: true, PrivateKeyPath: "/k/priv.pem"},
			"/k/priv.pem", ""),
		Entry("a lone public path is kept so RequireKeys reports the missing half",
			config.AttestationConfig{Enabled: true, PublicKeyPath: "/k/pub.pem"},
			"", "/k/pub.pem"),
		Entry("disabled attestation leaves the paths empty",
			config.AttestationConfig{Enabled: false}, "", ""),
	)

	It("yields a pair attestation.LoadFileKeys accepts after ensurePKI", func() {
		dir := filepath.Join(GinkgoT().TempDir(), "pki")
		Expect(ensurePKI(dir)).To(Succeed())
		cfg := &config.Config{Attestation: config.AttestationConfig{Enabled: true}}

		defaultAttestationKeyPaths(cfg, dir)

		Expect(cfg.Attestation.RequireKeys()).To(Succeed())
		_, err := attestation.LoadFileKeys(cfg.Attestation.PrivateKeyPath, cfg.Attestation.PublicKeyPath, false)
		Expect(err).NotTo(HaveOccurred())
	})
})

var _ = Describe("startEmbeddedDaemon telemetry initialization", func() {
	var stateDir string

	BeforeEach(func() {
		stateDir = GinkgoT().TempDir()
		DeferCleanup(testspecs.IsolateTelemetryGlobals())
	})

	It("initializes telemetry before building the embedded service", func() {
		state := &cliState{fullCfg: &config.Config{}}

		err := startEmbeddedDaemon(context.Background(), state, stateDir, filepath.Join(stateDir, "daemon.pid"))

		Expect(err).To(MatchError(ContainSubstring("database not configured")))
		Expect(otel.GetTextMapPropagator().Fields()).To(ContainElement("traceparent"),
			"telemetry.Init must run before the embedded gateway is built")
	})

	It("refuses to start with an actionable error when observability config is invalid", func() {
		cfg := &config.Config{}
		cfg.Observability.Endpoint = "localhost:4317"
		cfg.Observability.Tracing.Protocol = "carrier-pigeon"
		state := &cliState{fullCfg: cfg}

		err := startEmbeddedDaemon(context.Background(), state, stateDir, filepath.Join(stateDir, "daemon.pid"))

		Expect(err).To(MatchError(ContainSubstring("initialize telemetry")))
		Expect(err).To(MatchError(ContainSubstring(`unsupported tracing protocol "carrier-pigeon"`)))
		Expect(state.daemon).To(BeNil())
		Expect(filepath.Join(stateDir, "pki")).NotTo(BeADirectory(),
			"an invalid observability config must stop startup before PKI bootstrap")
		Expect(otel.GetTextMapPropagator().Fields()).To(BeEmpty())
	})
})

// The embedded daemon signs an ingest attestation for every catalog import,
// so a key pair that does not load stops startup before the database is
// touched (the DSN below is never dialled).
var _ = Describe("embedded attestation key guard", func() {
	const unusedDSN = "postgres://unused@127.0.0.1:1/unused?sslmode=disable"

	It("refuses an explicit attestation.private_key_path that does not exist, naming the setting and the file", func() {
		dir := GinkgoT().TempDir()
		missing := filepath.Join(dir, "absent-key.pem")
		cfg := &config.Config{}
		cfg.Database.DSN = unusedDSN
		cfg.Attestation = config.AttestationConfig{
			Enabled: true, PrivateKeyPath: missing, PublicKeyPath: filepath.Join(dir, "absent-pub.pem"),
		}

		svc, adminSvc, resources, err := buildEmbeddedService(context.Background(), cfg, "", nil)
		Expect(svc).To(BeNil())
		Expect(adminSvc).To(BeNil())
		Expect(resources).To(BeNil())
		Expect(err).To(MatchError(attestation.ErrKeyNotFound))
		Expect(err.Error()).To(And(ContainSubstring("attestation.private_key_path"), ContainSubstring(missing),
			ContainSubstring("attestation.enabled: false")))
	})

	It("refuses an operator-supplied PKI directory without a key pair, naming the defaulted path and both remedies", func() {
		DeferCleanup(testspecs.IsolateTelemetryGlobals())
		stateDir := GinkgoT().TempDir()
		pkiDir := filepath.Join(stateDir, "pki")
		Expect(ensurePKI(pkiDir)).To(Succeed())
		for _, name := range []string{".fingerprint", testcerts.AttestationKeyFile, testcerts.AttestationPubFile} {
			Expect(os.Remove(filepath.Join(pkiDir, name))).To(Succeed())
		}
		cfg := &config.Config{}
		cfg.Database.DSN = unusedDSN
		cfg.Attestation = config.AttestationConfig{Enabled: true}
		state := &cliState{fullCfg: cfg}

		err := startEmbeddedDaemon(context.Background(), state, stateDir, filepath.Join(stateDir, "daemon.pid"))
		Expect(err).To(MatchError(attestation.ErrKeyNotFound))
		Expect(err.Error()).To(And(
			ContainSubstring(filepath.Join(pkiDir, testcerts.AttestationKeyFile)),
			ContainSubstring("attestation.private_key_path"), ContainSubstring("Supply an ECDSA key pair at those paths"),
			ContainSubstring("attestation.enabled: false")))
		Expect(state.daemon).To(BeNil())
	})
})

// failedJobStore serves one job of tenant "embedded" with stages (none by
// default); every other pipeline.Store method panics through the nil embed.
type failedJobStore struct {
	pipeline.Store
	job      *pipeline.Job
	stages   []*pipeline.Stage
	progress map[string]pipeline.StageProgress
}

// GetStageProgress returns the stored progress (none by default); a fresh
// map each call, as the PGStore scans one.
func (s *failedJobStore) GetStageProgress(context.Context, string) (map[string]pipeline.StageProgress, error) {
	out := make(map[string]pipeline.StageProgress, len(s.progress))
	for name, p := range s.progress {
		out[name] = p
	}
	return out, nil
}

func (s *failedJobStore) GetJob(context.Context, string) (*pipeline.Job, error) { return s.job, nil }

func (s *failedJobStore) GetStages(context.Context, string) ([]*pipeline.Stage, error) {
	return s.stages, nil
}

// backendJobClient answers GetJob from an embedded localPipelineBackend, as
// the embedded gateway does for tenant "embedded"; every other
// GatewayServiceClient method panics through the nil embed.
type backendJobClient struct {
	crosscodexv1connect.GatewayServiceClient
	backend *localPipelineBackend
}

func (c *backendJobClient) GetJob(ctx context.Context, req *connectrpc.Request[pb.GetJobRequest]) (*connectrpc.Response[pb.GetJobResponse], error) {
	ctx, err := tenant.WithTenant(ctx, "embedded")
	if err != nil {
		return nil, err
	}
	return c.backend.GetJob(ctx, req)
}

var _ = Describe("run status in embedded mode", func() {
	// The stored message may be a raw one recorded before tenant messages,
	// so it holds an escape sequence and a line break.
	It("shows a failed job's error, cleaned, in text and in JSON", func() {
		store := &failedJobStore{job: &pipeline.Job{JobID: "job-1", TenantID: "embedded", Status: pipeline.JobStatusFailed,
			Config: []byte(`{}`), ErrorMessage: "job job-1 failed\x1b[2J\nfake line"}}
		statusOf := func(args ...string) string {
			cmd := newRunCmd(&cliState{client: &backendJobClient{backend: &localPipelineBackend{store: store}}, daemon: &embeddedDaemon{}})
			cmd.PersistentFlags().Bool("json", false, "output as JSON") // root-level in production
			out, _, err := execute(cmd, append([]string{"status", "job-1"}, args...)...)
			Expect(err).NotTo(HaveOccurred())
			return out
		}
		want := intanalyzer.CleanDisplay(store.job.ErrorMessage, maxJobErrorBytes)
		Expect(want).NotTo(ContainSubstring("\x1b"))

		Expect(statusOf()).To(ContainSubstring("Error: " + want + "\n"))
		var got map[string]any
		Expect(json.Unmarshal([]byte(statusOf("--json")), &got)).To(Succeed())
		Expect(got).To(HaveKeyWithValue("error", HaveKeyWithValue("message", want)))
	})
})

var _ = Describe("GetJob in embedded mode", func() {
	getJob := func(stages ...*pipeline.Stage) (*pb.PipelineJob, error) {
		store := &failedJobStore{
			job:    &pipeline.Job{JobID: "job-1", TenantID: "embedded", Status: pipeline.JobStatusCompleted, Config: []byte(`{}`)},
			stages: stages,
		}
		client := &backendJobClient{backend: &localPipelineBackend{store: store}}
		resp, err := client.GetJob(context.Background(), connectrpc.NewRequest(&pb.GetJobRequest{JobId: "job-1"}))
		if err != nil {
			return nil, err
		}
		return resp.Msg.GetJob(), nil
	}

	It("returns each stage's panel models from its stored record", func() {
		job, err := getJob(
			&pipeline.Stage{StageName: "relationship", PanelRecord: `{"independence":"independent","models":{"fast":"model-x"}}`},
			&pipeline.Stage{StageName: "synthesis"},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(job.GetStages()[0].GetPanel().GetModels()).To(HaveLen(1))
		Expect(job.GetStages()[0].GetPanel().GetModels()[0].GetAlias()).To(Equal("fast"))
		Expect(job.GetStages()[0].GetPanel().GetModels()[0].GetObservedModel()).To(Equal("model-x"))
		Expect(job.GetStages()[1].GetPanel()).To(BeNil())
	})

	It("returns each stage's stored task progress as the daemon does, and none for a stage without a row", func() {
		lastSuccess := time.Date(2026, 11, 24, 9, 30, 0, 0, time.UTC)
		store := &failedJobStore{
			job:    &pipeline.Job{JobID: "job-1", TenantID: "embedded", Status: pipeline.JobStatusRunning, Config: []byte(`{}`)},
			stages: []*pipeline.Stage{{StageName: "classify"}, {StageName: "relationship"}, {StageName: "synthesis"}, {StageName: "requires"}},
			progress: map[string]pipeline.StageProgress{
				"classify": {Total: 10, Done: 9, Succeeded: 8, Failed: 1, Retried: 3, CacheHits: 2, LastSuccessAt: &lastSuccess,
					Failures: map[analysis.FailureKey]int{{Reason: analysis.FailureTimeout}: 1}},
				"relationship": {Total: 4, Done: 3, Failed: 3, Failures: map[analysis.FailureKey]int{
					{Reason: analysis.FailureTimeout, Model: "panel-3"}: 1, {Reason: analysis.FailureTimeout, Model: "panel-2"}: 2}},
				"requires": {Total: 5, Done: 1, Failed: 1, FailuresUnavailable: true},
			},
		}
		embedded, err := (&backendJobClient{backend: &localPipelineBackend{store: store}}).
			GetJob(context.Background(), connectrpc.NewRequest(&pb.GetJobRequest{JobId: "job-1"}))
		Expect(err).NotTo(HaveOccurred())

		daemon := pipeline.New(store, nil, nil, nil, pipeline.Attestors{}, nil, nil, nil, config.PipelineConfig{}, nil)
		DeferCleanup(func() { Expect(daemon.Stop(context.Background())).To(Succeed()) })
		ctx, err := tenant.WithTenant(context.Background(), "embedded")
		Expect(err).NotTo(HaveOccurred())
		fromDaemon, err := daemon.GetJob(ctx, connectrpc.NewRequest(&pb.GetJobRequest{JobId: "job-1"}))
		Expect(err).NotTo(HaveOccurred())

		got, want := embedded.Msg.GetJob().GetStages(), fromDaemon.Msg.GetJob().GetStages()
		Expect(got).To(HaveLen(4))
		Expect(want).To(HaveLen(4))
		Expect(proto.Equal(got[0].GetProgress(), &pb.StageProgress{TasksTotal: 10, TasksDone: 9, TasksSucceeded: 8,
			TasksFailed: 1, TasksRetried: 3, TasksCacheHits: 2, LastSuccessAt: timestamppb.New(lastSuccess),
			Failures: []*pb.StageFailure{{Reason: "timeout", Count: 1}}})).
			To(BeTrue(), "classify: %v", got[0].GetProgress())
		Expect(proto.Equal(got[1].GetProgress(), &pb.StageProgress{TasksTotal: 4, TasksDone: 3, TasksFailed: 3,
			Failures: []*pb.StageFailure{{Reason: "timeout", Model: "panel-2", Count: 2}, {Reason: "timeout", Model: "panel-3", Count: 1}}})).
			To(BeTrue(), "relationship: %v", got[1].GetProgress())
		Expect(proto.Equal(got[3].GetProgress(), &pb.StageProgress{TasksTotal: 5, TasksDone: 1, TasksFailed: 1, FailuresUnavailable: true})).
			To(BeTrue(), "requires: %v", got[3].GetProgress())
		Expect(got[2].GetProgress()).To(BeNil())
		for i := range got {
			Expect(proto.Equal(got[i].GetProgress(), want[i].GetProgress())).To(BeTrue(),
				"stage %s: embedded %v, daemon %v", got[i].GetStageName(), got[i].GetProgress(), want[i].GetProgress())
		}
	})

	It("shows an unreadable stored record as not recorded, with no models, as the daemon does", func() {
		job, err := getJob(&pipeline.Stage{StageName: "relationship", PanelRecord: `{"independence":`})
		Expect(err).NotTo(HaveOccurred())
		Expect(job.GetStages()[0].GetPanel().GetIndependence()).To(Equal(pipeline.PanelNotRecorded))
		Expect(job.GetStages()[0].GetPanel().GetModels()).To(BeEmpty())
	})
})

var _ = Describe("localJobToProto", func() {
	It("counts completed, failed and cancelled stages apart", func() {
		stages := []*pipeline.Stage{
			{StageName: "classify", Status: pipeline.StageStatusCompleted},
			{StageName: "embedding", Status: pipeline.StageStatusFailed},
			{StageName: "synthesis", Status: pipeline.StageStatusCancelled},
			{StageName: "graph", Status: pipeline.StageStatusPending},
		}
		p := localJobToProto(&pipeline.Job{JobID: "job-1"}, stages).GetProgress()
		Expect([]int32{p.GetTotalSteps(), p.GetCompletedSteps(), p.GetFailedSteps(), p.GetCancelledSteps()}).
			To(Equal([]int32{4, 1, 1, 1}))
	})
})
