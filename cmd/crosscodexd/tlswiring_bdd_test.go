//go:build !integration

package main

import (
	"context"
	"net/http"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/internal/testcerts"
	"github.com/complytime-labs/crosscodex/pkg/config"
	"github.com/complytime-labs/crosscodex/pkg/llmclient"
)

var (
	testTLSWiringCAPath         string
	testTLSWiringClientCertPath string
	testTLSWiringClientKeyPath  string
)

var _ = BeforeSuite(func() {
	certDir := GinkgoT().TempDir()
	pki, err := testcerts.Generate()
	Expect(err).NotTo(HaveOccurred(), "generate test PKI")
	Expect(pki.WriteToDir(certDir)).To(Succeed(), "write test PKI")
	testTLSWiringCAPath = filepath.Join(certDir, "ca.pem")
	testTLSWiringClientCertPath = filepath.Join(certDir, "client.pem")
	testTLSWiringClientKeyPath = filepath.Join(certDir, "client-key.pem")
})

var _ = Describe("llmHTTPClient", func() {
	var cfg *config.Config

	BeforeEach(func() {
		cfg = &config.Config{}
		cfg.TLS = config.TLSConfig{
			Mode: "mutual",
			CA:   testTLSWiringCAPath,
			Cert: testTLSWiringClientCertPath,
			Key:  testTLSWiringClientKeyPath,
		}
		cfg.LLM.Timeout = 30
	})

	When("the gateway URL is https", func() {
		It("returns a client with an mTLS transport", func() {
			cfg.LLM.GatewayURL = "https://litellm:4443"
			c, err := llmHTTPClient(context.Background(), cfg)
			Expect(err).NotTo(HaveOccurred())
			Expect(c).NotTo(BeNil())
			tr, ok := c.Transport.(*http.Transport)
			Expect(ok).To(BeTrue())
			Expect(tr.TLSClientConfig).NotTo(BeNil())
			Expect(tr.TLSClientConfig.RootCAs).NotTo(BeNil())
			Expect(tr.TLSClientConfig.GetClientCertificate).NotTo(BeNil())
		})
	})

	DescribeTable("bounds every https request by a timeout",
		func(configured int, want time.Duration) {
			cfg.LLM.GatewayURL = "https://litellm:4443"
			cfg.LLM.Timeout = configured
			c, err := llmHTTPClient(context.Background(), cfg)
			Expect(err).NotTo(HaveOccurred())
			Expect(c.Timeout).To(Equal(want))
		},
		Entry("zero falls back to llmclient.DefaultTimeout", 0, llmclient.DefaultTimeout),
		Entry("a configured value is used in seconds", 45, 45*time.Second),
	)

	It("closes an idle https connection before the gateway's 5 s keep-alive limit does", func() {
		cfg.LLM.GatewayURL = "https://litellm:4443"
		c, err := llmHTTPClient(context.Background(), cfg)
		Expect(err).NotTo(HaveOccurred())
		tr, ok := c.Transport.(*http.Transport)
		Expect(ok).To(BeTrue())
		Expect(tr.IdleConnTimeout).To(And(BeNumerically(">", 0), BeNumerically("<", 5*time.Second)))
	})

	When("the gateway URL is http", func() {
		It("returns nil so the default plaintext client is used", func() {
			cfg.LLM.GatewayURL = "http://litellm:4000"
			c, err := llmHTTPClient(context.Background(), cfg)
			Expect(err).NotTo(HaveOccurred())
			Expect(c).To(BeNil())
		})
	})

	When("the TLS material cannot be loaded", func() {
		It("returns the wrapped build error", func() {
			cfg.LLM.GatewayURL = "https://litellm:4443"
			cfg.TLS.Cert = filepath.Join(filepath.Dir(testTLSWiringClientCertPath), "missing.pem")
			c, err := llmHTTPClient(context.Background(), cfg)
			Expect(err).To(HaveOccurred())
			Expect(c).To(BeNil())
			Expect(err.Error()).To(ContainSubstring("build LLM TLS config"))
		})
	})
})

var _ = Describe("natsTLSConfig", func() {
	var cfg *config.Config

	BeforeEach(func() {
		cfg = &config.Config{}
		cfg.TLS = config.TLSConfig{
			Mode: "mutual",
			CA:   testTLSWiringCAPath,
			Cert: testTLSWiringClientCertPath,
			Key:  testTLSWiringClientKeyPath,
		}
	})

	When("NATS is external with TLS enabled", func() {
		It("returns an mTLS config", func() {
			cfg.NATS.URL = "tls://nats:4222"
			cfg.NATS.TLS = true
			c, err := natsTLSConfig(context.Background(), cfg)
			Expect(err).NotTo(HaveOccurred())
			Expect(c).NotTo(BeNil())
			Expect(c.RootCAs).NotTo(BeNil())
			Expect(c.GetClientCertificate).NotTo(BeNil())
		})
	})

	When("NATS is embedded (empty URL)", func() {
		It("returns nil", func() {
			cfg.NATS.URL = ""
			cfg.NATS.TLS = true
			c, err := natsTLSConfig(context.Background(), cfg)
			Expect(err).NotTo(HaveOccurred())
			Expect(c).To(BeNil())
		})
	})

	When("NATS TLS is disabled", func() {
		It("returns nil", func() {
			cfg.NATS.URL = "nats://nats:4222"
			cfg.NATS.TLS = false
			c, err := natsTLSConfig(context.Background(), cfg)
			Expect(err).NotTo(HaveOccurred())
			Expect(c).To(BeNil())
		})
	})

	When("the TLS material cannot be loaded", func() {
		It("returns the wrapped build error", func() {
			cfg.NATS.URL = "tls://nats:4222"
			cfg.NATS.TLS = true
			cfg.TLS.Cert = filepath.Join(filepath.Dir(testTLSWiringClientCertPath), "missing.pem")
			c, err := natsTLSConfig(context.Background(), cfg)
			Expect(err).To(HaveOccurred())
			Expect(c).To(BeNil())
			Expect(err.Error()).To(ContainSubstring("build NATS TLS config"))
		})
	})
})
